package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"relay/internal/acp"
	"relay/internal/contracts"
	"relay/internal/session"
)

// acpTurnDriver 实现 acp.TurnDriver：复用内核 RunIngressEventLoop 执行
// turn，自身作为 egress sink 把内核事件翻译为 ACP session/update。
//
// 架构（容器 0007 Plan 02）：
//   - prompt/cancel/configure 经 input channel 推送 IngressEvent（FIFO 保证
//     cancel 先于其后的新 prompt 被处理；内核自带 busy 检测兜底）
//   - 内核 egress 帧按 request id 关联到等待中的调用（result/error/busy/ready）
//   - 消息 chunk 缓冲策略：assistant/user 消息以落盘 record 为源发出
//     （messageId = record id，与 load 重放严格一致）；stream_event 不转发
type acpTurnDriver struct {
	engine    *session.KernelEngine
	conn      *acp.Conn
	input     chan session.IngressResult
	sessionID string

	reqSeq atomic.Int64

	mu            sync.Mutex
	prompting     bool
	reqKey        string
	done          chan turnOutcome
	openToolCalls map[string]bool
	lastStop      string
	contextWindow int

	configMu     sync.Mutex
	configReqKey string
	configDone   chan turnOutcome
	trajHook     func(map[string]any) bool
}

type turnOutcome struct {
	kind    string // "success" | "aborted" | "error" | "busy"
	message string
}

func newACPTurnDriver(engine *session.KernelEngine, conn *acp.Conn) *acpTurnDriver {
	d := &acpTurnDriver{
		engine:    engine,
		conn:      conn,
		input:     make(chan session.IngressResult, 16),
		sessionID: engine.EventLog.SessionID(),
	}
	d.refreshContextWindow()
	go engine.RunIngressEventLoop(d, d.input)
	return d
}

// stop 关闭 input channel，内核事件循环随之退出。
func (d *acpTurnDriver) stop() { close(d.input) }

// Flush 实现 contracts.EgressSink（无缓冲需要冲刷）。
func (d *acpTurnDriver) Flush() {}

// refreshContextWindow 按当前有效模型刷新上下文窗口缓存（usage_update 的 size）。
func (d *acpTurnDriver) refreshContextWindow() {
	cfg := d.engine.EventLog.RuntimeState(d.engine.Model.ModelConfig())
	if metadata, err := d.engine.Model.ModelMetadata(cfg.Model); err == nil && metadata.ContextWindow > 0 {
		d.contextWindow = metadata.ContextWindow
		return
	}
	if cfg.Compaction.ContextWindow > 0 {
		d.contextWindow = cfg.Compaction.ContextWindow
	}
}

// --- acp.TurnDriver ---

func (d *acpTurnDriver) Prompt(ctx context.Context, content string) (string, any, *acp.ErrorObj) {
	d.mu.Lock()
	if d.prompting {
		d.mu.Unlock()
		return "", nil, &acp.ErrorObj{Code: -32003, Message: "busy: turn already running"}
	}
	d.prompting = true
	d.reqKey = fmt.Sprintf("acp-prompt-%d", d.reqSeq.Add(1))
	d.done = make(chan turnOutcome, 1)
	d.openToolCalls = make(map[string]bool)
	d.lastStop = ""
	done := d.done
	reqKey := d.reqKey
	d.mu.Unlock()

	defer func() {
		d.mu.Lock()
		d.prompting = false
		d.mu.Unlock()
	}()

	d.input <- session.IngressResult{Event: &contracts.IngressEvent{
		ID: reqKey, Type: contracts.IngressTypePrompt, Content: content,
	}}

	select {
	case outcome := <-done:
		switch outcome.kind {
		case "busy":
			return "", nil, &acp.ErrorObj{Code: -32003, Message: "busy: " + outcome.message}
		case "aborted":
			// 收到 cancel 时必须以 cancelled 收尾，即使底层操作抛错（§7）。
			return "cancelled", nil, nil
		case "error":
			return "", outcome.message, nil
		default:
			d.mu.Lock()
			stop := d.lastStop
			d.mu.Unlock()
			if stop == "" {
				stop = "end_turn"
			}
			return stop, nil, nil
		}
	case <-ctx.Done():
		return "", nil, &acp.ErrorObj{Code: -32603, Message: "prompt wait canceled: " + ctx.Err().Error()}
	}
}

func (d *acpTurnDriver) Cancel() {
	d.mu.Lock()
	if !d.prompting {
		d.mu.Unlock()
		return
	}
	reqKey := d.reqKey
	d.mu.Unlock()
	d.input <- session.IngressResult{Event: &contracts.IngressEvent{
		ID: reqKey + "/cancel", Type: contracts.IngressTypeAbort,
	}}
}

func (d *acpTurnDriver) SetConfig(configID, value string) ([]any, *acp.ErrorObj) {
	evt := &contracts.IngressEvent{
		ID:   fmt.Sprintf("acp-config-%d", d.reqSeq.Add(1)),
		Type: contracts.IngressTypeConfigure,
	}
	switch configID {
	case "model":
		evt.Model = value
	case "thought_level":
		evt.Options = contracts.ModelOptions{Reasoning: contracts.Reasoning{Effort: value}}
	default:
		return nil, &acp.ErrorObj{Code: -32602, Message: "unknown configId: " + configID}
	}

	d.configMu.Lock()
	d.configReqKey = evt.ID
	d.configDone = make(chan turnOutcome, 1)
	done := d.configDone
	d.configMu.Unlock()
	defer func() {
		d.configMu.Lock()
		d.configReqKey = ""
		d.configMu.Unlock()
	}()

	d.input <- session.IngressResult{Event: evt}

	select {
	case outcome := <-done:
		switch outcome.kind {
		case "busy":
			return nil, &acp.ErrorObj{Code: -32003, Message: "busy: " + outcome.message}
		case "error":
			return nil, &acp.ErrorObj{Code: -32603, Message: outcome.message}
		}
	case <-time.After(acpConfigTimeout):
		return nil, &acp.ErrorObj{Code: -32603, Message: "configure timed out"}
	}
	d.refreshContextWindow()
	return configOptions(d.engine, false), nil
}

const acpConfigTimeout = 10 * time.Second

// --- _relay/* 扩展方法（容器 0007 Plan 03） ---

func (d *acpTurnDriver) Rewind(ctx context.Context, targetID string, summarize bool) (any, *acp.ErrorObj) {
	d.mu.Lock()
	if d.prompting {
		d.mu.Unlock()
		return nil, &acp.ErrorObj{Code: -32003, Message: "busy: turn already running"}
	}
	d.mu.Unlock()
	return d.pushAndWait(ctx, &contracts.IngressEvent{
		ID:        fmt.Sprintf("acp-rewind-%d", d.reqSeq.Add(1)),
		Type:      contracts.IngressTypeRewind,
		TargetID:  targetID,
		EntryID:   targetID,
		Summarize: summarize,
	}, func() any {
		branch, recordID := d.engine.EventLog.Head()
		if recordID == "" && branch != "" {
			recordID = d.engine.EventLog.ActiveLeafID()
		}
		return map[string]any{"branch": branch, "recordId": recordID}
	})
}

func (d *acpTurnDriver) Navigate(ctx context.Context, targetID string) (any, *acp.ErrorObj) {
	d.mu.Lock()
	if d.prompting {
		d.mu.Unlock()
		return nil, &acp.ErrorObj{Code: -32003, Message: "busy: turn already running"}
	}
	d.mu.Unlock()
	return d.pushAndWait(ctx, &contracts.IngressEvent{
		ID:       fmt.Sprintf("acp-navigate-%d", d.reqSeq.Add(1)),
		Type:     contracts.IngressTypeNavigate,
		TargetID: targetID,
		EntryID:  targetID,
	}, func() any {
		branch, recordID := d.engine.EventLog.Head()
		if recordID == "" && branch != "" {
			recordID = d.engine.EventLog.ActiveLeafID()
		}
		return map[string]any{"branch": branch, "recordId": recordID}
	})
}

func (d *acpTurnDriver) Edit(ctx context.Context, targetID string) (any, any, *acp.ErrorObj) {
	d.mu.Lock()
	if d.prompting {
		d.mu.Unlock()
		return nil, nil, &acp.ErrorObj{Code: -32003, Message: "busy: turn already running"}
	}
	d.mu.Unlock()
	reqKey := fmt.Sprintf("acp-edit-%d", d.reqSeq.Add(1))
	var editContent any
	_, rpcErr := d.pushAndWaitWithResult(ctx, &contracts.IngressEvent{
		ID:       reqKey,
		Type:     contracts.IngressTypeEdit,
		TargetID: targetID,
		EntryID:  targetID,
	}, func(ev map[string]any) bool {
		// 捕获 edit 轨迹事件中的 content。
		if ev["type"] == "edit" && stringOf(ev, "id") == reqKey {
			editContent = ev["content"]
			return true
		}
		return false
	})
	if rpcErr != nil {
		return nil, nil, rpcErr
	}
	branch, recordID := d.engine.EventLog.Head()
	if recordID == "" && branch != "" {
		recordID = d.engine.EventLog.ActiveLeafID()
	}
	head := map[string]any{"branch": branch, "recordId": recordID}
	return editContent, head, nil
}

func (d *acpTurnDriver) Tree() any {
	branch, recordID := d.engine.EventLog.Head()
	if recordID == "" && branch != "" {
		recordID = d.engine.EventLog.ActiveLeafID()
	}
	return map[string]any{
		"activeLeafId": d.engine.EventLog.ActiveLeafID(),
		"nodes":        d.engine.EventLog.TreeNodes(),
	}
}

func (d *acpTurnDriver) Fork() (string, *acp.ErrorObj) {
	d.mu.Lock()
	if d.prompting {
		d.mu.Unlock()
		return "", &acp.ErrorObj{Code: -32003, Message: "busy: turn already running"}
	}
	d.mu.Unlock()
	reqKey := fmt.Sprintf("acp-fork-%d", d.reqSeq.Add(1))
	var newSessionID string
	_, rpcErr := d.pushAndWaitWithResult(context.Background(), &contracts.IngressEvent{
		ID:   reqKey,
		Type: contracts.IngressTypeFork,
	}, func(ev map[string]any) bool {
		// fork 轨迹事件带 newSessionId。
		if stringOf(ev, "id") == reqKey && ev["type"] == "fork" {
			if sid, _ := ev["newSessionId"].(string); sid != "" {
				newSessionID = sid
				return true
			}
		}
		return false
	})
	if rpcErr != nil {
		return "", rpcErr
	}
	return newSessionID, nil
}

func (d *acpTurnDriver) SetPermissionHook() {
	d.engine.Runner.PreToolHook = func(toolCall map[string]any) map[string]any {
			result, rpcErr := d.conn.SendClientRequest(context.Background(), "session/request_permission", map[string]any{
				"sessionId": d.sessionID,
				"toolCall": map[string]any{
					"toolCallId": toolCall["id"],
					"title":      toolCall["name"],
					"kind":       acp.ToolKind(stringOf(toolCall, "name")),
				},
				"options": []any{
					map[string]any{"optionId": "allow-once", "name": "Allow once", "kind": "allow_once"},
					map[string]any{"optionId": "reject-once", "name": "Reject", "kind": "reject_once"},
				},
			})
			if rpcErr != nil || result == nil {
				return map[string]any{"blocked": true, "reason": "permission request failed"}
			}
			var resp map[string]any
			if err := json.Unmarshal(result, &resp); err != nil {
				return map[string]any{"blocked": true, "reason": "invalid permission response"}
			}
			outcome, _ := resp["outcome"].(map[string]any)
			if outcome == nil {
				return map[string]any{"blocked": true, "reason": "invalid permission response"}
			}
			decision, _ := outcome["outcome"].(string)
			if decision == "selected" {
				return nil
			}
			reason := "rejected"
			if decision == "cancelled" {
				reason = "cancelled"
			}
			return map[string]any{"blocked": true, "reason": reason}
		}
}

// pushAndWait 推送一个 IngressEvent 到内核循环，等待 ready/error 帧，
// 成功时调 onSuccess 提取响应数据。ctx 超时/取消时返回 -32603。
func (d *acpTurnDriver) pushAndWait(ctx context.Context, evt *contracts.IngressEvent, onSuccess func() any) (any, *acp.ErrorObj) {
	reqKey := evt.ID
	done := make(chan turnOutcome, 1)
	d.configMu.Lock()
	d.configReqKey = reqKey
	d.configDone = done
	d.configMu.Unlock()
	defer func() {
		d.configMu.Lock()
		d.configReqKey = ""
		d.configMu.Unlock()
	}()

	d.input <- session.IngressResult{Event: evt}

	select {
	case outcome := <-done:
		switch outcome.kind {
		case "busy":
			return nil, &acp.ErrorObj{Code: -32003, Message: "busy: " + outcome.message}
		case "error":
			return nil, &acp.ErrorObj{Code: -32603, Message: outcome.message}
		}
		return onSuccess(), nil
	case <-ctx.Done():
		return nil, &acp.ErrorObj{Code: -32603, Message: "operation canceled: " + ctx.Err().Error()}
	}
}

// pushAndWaitWithResult 与 pushAndWait 相同，但额外通过 onTrajectory
// 回调捕获轨迹事件（返回 true 表示已提取所需数据）。成功返回 nil result。
func (d *acpTurnDriver) pushAndWaitWithResult(ctx context.Context, evt *contracts.IngressEvent, onTrajectory func(ev map[string]any) bool) (any, *acp.ErrorObj) {
	reqKey := evt.ID
	done := make(chan turnOutcome, 1)
	// 注册轨迹事件钩子：在 routeCompletion 之前，OnEvent 调用 onTrajectory。
	d.configMu.Lock()
	d.configReqKey = reqKey
	d.configDone = done
	d.trajHook = onTrajectory
	d.configMu.Unlock()
	defer func() {
		d.configMu.Lock()
		d.configReqKey = ""
		d.trajHook = nil
		d.configMu.Unlock()
	}()

	d.input <- session.IngressResult{Event: evt}

	select {
	case outcome := <-done:
		switch outcome.kind {
		case "busy":
			return nil, &acp.ErrorObj{Code: -32003, Message: "busy: " + outcome.message}
		case "error":
			return nil, &acp.ErrorObj{Code: -32603, Message: outcome.message}
		}
		return nil, nil
	case <-ctx.Done():
		return nil, &acp.ErrorObj{Code: -32603, Message: "operation canceled: " + ctx.Err().Error()}
	}
}

// --- egress sink：内核事件 → ACP notification / 调用完成 ---

// OnEvent 实现 contracts.EgressSink。内核事件循环的锁内调用（lockedEgressSink），
// 本方法不得阻塞。
func (d *acpTurnDriver) OnEvent(ev map[string]any) {
	d.configMu.Lock()
	hook := d.trajHook
	d.configMu.Unlock()
	if hook != nil {
		hook(ev)
	}
	eventType, _ := ev["type"].(string)
	switch eventType {
	case "message":
		d.onMessageEntry(ev)
	case "compaction":
		// §10.6：turn 内 compaction → _relay/compaction notification。
		_ = d.conn.Notify("_relay/compaction", map[string]any{
			"summary":          stringOf(ev, "summary"),
			"firstKeptEntryId": stringOf(ev, "firstKeptEntryId"),
		})
	case "model_change", "model_options_change":
		// §8.3：配置变更落 record 后广播 config_option_update（全量状态）。
		// 内核任何路径（configure 等）触发的变更都经此统一广播。
		d.refreshContextWindow()
		d.emitConfigOptionUpdate()
	case "result", "error", "busy", "ready":
		d.routeCompletion(ev)
	default:
		// stream_event（缓冲策略不转发）、ready、session header、abort、
		// history_batch 等帧不产生 ACP 输出。
	}
}

// routeCompletion 把 result/error/busy 帧按 request id 路由到等待中的调用。
func (d *acpTurnDriver) routeCompletion(ev map[string]any) {
	id, _ := ev["id"].(string)
	eventType, _ := ev["type"].(string)

	outcome := turnOutcome{message: stringOf(ev, "message")}
	switch eventType {
	case "busy":
		outcome.kind = "busy"
	case "error":
		outcome.kind = "error"
	default:
		if stringOf(ev, "subtype") == "aborted" {
			outcome.kind = "aborted"
		} else if isErr, _ := ev["is_error"].(bool); isErr {
			outcome.kind = "error"
		} else {
			outcome.kind = "success"
		}
	}

	d.mu.Lock()
	if d.prompting && id == d.reqKey && d.done != nil {
		// turn 收尾：仍未闭合的工具调用补 failed 终态（§7 cancel 场景，
		// AC-0005-F-1）；通知先于 prompt 响应写出。
		for toolCallID := range d.openToolCalls {
			d.emitToolCallUpdate(map[string]any{
				"toolCallId": toolCallID,
				"status":     "failed",
			})
		}
		d.openToolCalls = nil
		d.done <- outcome
		d.mu.Unlock()
		return
	}
	d.mu.Unlock()

	d.configMu.Lock()
	if id != "" && id == d.configReqKey && d.configDone != nil {
		d.configDone <- outcome
	}
	d.configMu.Unlock()
}

// onMessageEntry 翻译 message record（缓冲策略：以落盘 record 为源，
// messageId = record id，与 load 重放一致）。turn 内不回显 user 文本（§11.2）。
func (d *acpTurnDriver) onMessageEntry(entry map[string]any) {
	msg, _ := entry["message"].(map[string]any)
	if msg == nil {
		return
	}
	role, _ := msg["role"].(string)
	messageID := stringOf(entry, "id")
	blocks, _ := msg["content"].([]any)
		var toolName string

	for _, b := range blocks {
		bm, _ := b.(map[string]any)
		if bm == nil {
			continue
		}
		switch bm["type"] {
		case "text":
			if role == "assistant" {
				d.emitUpdate(map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"messageId":     messageID,
					"content":       map[string]any{"type": "text", "text": stringOf(bm, "text")},
				})
			}
		case "thinking":
			d.emitUpdate(map[string]any{
				"sessionUpdate": "agent_thought_chunk",
				"messageId":     messageID,
				"content":       map[string]any{"type": "text", "text": stringOf(bm, "thinking")},
			})
		case "tool_use":
			toolCallID := stringOf(bm, "id")
			toolName = stringOf(bm, "name")
			d.mu.Lock()
			if d.openToolCalls != nil {
				d.openToolCalls[toolCallID] = true
			}
			d.mu.Unlock()
			title := toolTitle(toolName, bm["input"])
			kind := acp.ToolKind(toolName)
			update := map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    toolCallID,
				"title":         title,
				"kind":          kind,
				"status":        "pending",
				"rawInput":      bm["input"],
			}
			if isBashTool(toolName) {
				update["content"] = []any{
					map[string]any{"type": "terminal", "terminalId": toolCallID},
				}
				update["_meta"] = map[string]any{
					"terminal_info": map[string]any{
						"terminal_id": toolCallID,
						"cwd":         d.engine.EventLog.CWD(),
					},
				}
			}
			d.emitUpdate(update)
			d.emitToolCallUpdate(map[string]any{
				"toolCallId": toolCallID,
				"status":     "in_progress",
			})
		case "tool_result":
			toolCallID := stringOf(bm, "tool_use_id")
			status := "completed"
			if isErr, _ := bm["is_error"].(bool); isErr {
				status = "failed"
			}
			d.mu.Lock()
			if d.openToolCalls != nil {
				delete(d.openToolCalls, toolCallID)
			}
			d.mu.Unlock()
			toolUpdate := map[string]any{
				"toolCallId": toolCallID,
				"status":     status,
			}
			if isBashTool(toolName) {
				toolUpdate["_meta"] = map[string]any{
					"terminal_exit": map[string]any{
						"terminal_id": toolCallID,
						"exit_code":   bashExitCode(bm),
					},
				}
			}
			// 始终发送 content（terminal 变体下 client 可能不识别 _meta）
				toolUpdate["content"] = []any{
					map[string]any{
						"type":    "content",
						"content": map[string]any{"type": "text", "text": toolResultTextOf(bm["content"])},
					},
				}
				toolUpdate["rawOutput"] = bm["content"]
			d.emitToolCallUpdate(toolUpdate)
		}
	}

	if role != "assistant" {
		return
	}
	// stopReason 追踪（prompt 响应收尾值，§6.3 透传）。
	if stop := stringOf(msg, "stopReason"); stop != "" && stop != "aborted" {
		d.mu.Lock()
		d.lastStop = stop
		d.mu.Unlock()
	}
	// usage_update（§6.2）：used=当前上下文占用（投影口径，取请求 input
	// tokens），size=上下文窗口上限。
	if usage, ok := msg["usage"].(map[string]any); ok {
		used := intOf(usage, "input")
		if used > 0 {
			d.emitUpdate(map[string]any{
				"sessionUpdate": "usage_update",
				"used":          used,
				"size":          d.contextWindow,
			})
		}
	}
}

func (d *acpTurnDriver) emitUpdate(update map[string]any) {
	_ = d.conn.Notify("session/update", map[string]any{
		"sessionId": d.sessionID,
		"update":    update,
	})
}

func (d *acpTurnDriver) emitToolCallUpdate(fields map[string]any) {
	fields["sessionUpdate"] = "tool_call_update"
	d.emitUpdate(fields)
}

func (d *acpTurnDriver) emitConfigOptionUpdate() {
	d.emitUpdate(map[string]any{
		"sessionUpdate": "config_option_update",
		"configOptions": configOptions(d.engine, false),
	})
}

func stringOf(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

func intOf(m map[string]any, key string) int {
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	default:
		return 0
	}
}

func toolResultTextOf(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, b := range c {
			if bm, ok := b.(map[string]any); ok && bm["type"] == "text" {
				parts = append(parts, stringOf(bm, "text"))
			}
		}
		return strings.Join(parts, "")
	default:
		return ""
	}
}

// isBashTool 判断是否为 bash 工具（terminal 渲染）。
func isBashTool(name string) bool { return name == "bash" }

// toolTitle 提取工具调用标题：bash 用命令文本，其他用工具名。
func toolTitle(name string, input any) string {
	if name == "bash" {
		if m, ok := input.(map[string]any); ok {
			if cmd, _ := m["command"].(string); cmd != "" {
				return cmd
			}
		}
	}
	return name
}

// bashExitCode 从 tool_result 块提取退出码。
func bashExitCode(bm map[string]any) int {
	if isErr, _ := bm["is_error"].(bool); isErr {
		return 1
	}
	return 0
}
