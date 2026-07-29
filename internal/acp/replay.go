package acp

import (
	"strings"
)

// Notification 是一条待发出的 notification（方法 + params）。
type Notification struct {
	Method string
	Params any
}

// ReplayUpdates 把活跃路径投影（v1 形态 entry 列表）逐条映射为
// notification 序列（interface-0001 §5.2）。session/load 在全部 update
// 发出后才回成功响应；空活跃路径返回空序列（零 update 直接成功）。
//
// initialConfig 是会话初始完整配置状态（§8.1 形状，profile 默认值），
// 用于重放中 model_change / model_options_change 的 config_option_update
// 全量状态追踪：从初始状态出发沿活跃路径逐条应用变更（与 storage
// RuntimeState 同一口径：last model_change wins，options 按字段合并）。
// 无变更 record 时 initialConfig 可为 nil（不产出 config_option_update）。
func ReplayUpdates(sessionID string, entries []map[string]any, initialConfig []any) []Notification {
	var out []Notification
	emit := func(update map[string]any) {
		out = append(out, Notification{
			Method: "session/update",
			Params: map[string]any{"sessionId": sessionID, "update": update},
		})
	}
	config := newConfigTracker(initialConfig)

	for _, entry := range entries {
		entryType, _ := entry["type"].(string)
		switch entryType {
		case "message":
			replayMessage(entry, emit)
		case "compaction":
			// §10.6：_relay/compaction notification（agent 内部行为，
			// ACP 无对应标准 notification）。
			out = append(out, Notification{
				Method: "_relay/compaction",
				Params: map[string]any{
					"summary":          stringField(entry, "summary"),
					"firstKeptEntryId": stringField(entry, "firstKeptEntryId"),
				},
			})
		case "branch_summary":
			// §11.2：说明性 agent_message_chunk + _meta 标记来源。
			emit(map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": stringField(entry, "summary")},
				"_meta": map[string]any{
					"relay/branchSummary": map[string]any{"fromId": stringField(entry, "fromId")},
				},
			})
		case "model_change":
			// §5.2：config_option_update（完整配置状态）。
			config.setModel(stringField(entry, "model"))
			if update := config.optionUpdate(); update != nil {
				emit(update)
			}
		case "model_options_change":
			if options, ok := entry["options"].(map[string]any); ok {
				config.applyOptions(options)
			}
			if update := config.optionUpdate(); update != nil {
				emit(update)
			}
		}
		// leaf / session_info 等指针与状态 record 不产生重放 update。
	}
	return out
}

// replayMessage 把一条 message entry 按 content 块拆分映射（§5.2 表）：
// text（user→user_message_chunk，assistant→agent_message_chunk）；
// thinking → agent_thought_chunk；tool_use → tool_call；
// tool_result → tool_call_update（终态）。
func replayMessage(entry map[string]any, emit func(map[string]any)) {
	msg, _ := entry["message"].(map[string]any)
	if msg == nil {
		return
	}
	role, _ := msg["role"].(string)
	messageID, _ := entry["id"].(string)

	// content 两种形态：字符串（user 文本）或块数组。
	if text, ok := msg["content"].(string); ok {
		emitTextChunk(role, messageID, text, emit)
		return
	}
	blocks, _ := msg["content"].([]any)
	// user 文本块：整条消息一个 chunk（§5.2）。
	if role == "user" {
		var texts []string
		for _, b := range blocks {
			bm, _ := b.(map[string]any)
			if bm == nil {
				continue
			}
			if bm["type"] == "text" {
				texts = append(texts, stringField(bm, "text"))
			}
		}
		if len(texts) > 0 {
			emitTextChunk(role, messageID, strings.Join(texts, ""), emit)
		}
	}

	for _, b := range blocks {
		bm, _ := b.(map[string]any)
		if bm == nil {
			continue
		}
		switch bm["type"] {
		case "text":
			if role == "assistant" {
				emit(map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"messageId":     messageID,
					"content":       map[string]any{"type": "text", "text": stringField(bm, "text")},
				})
			}
		case "thinking":
			emit(map[string]any{
				"sessionUpdate": "agent_thought_chunk",
				"messageId":     messageID,
				"content":       map[string]any{"type": "text", "text": stringField(bm, "thinking")},
			})
		case "tool_use":
			// 重放的是已完成调用：pending 首发，终态由紧随的
			// tool_result 块给出（同流完成，不停留 in_progress，§5.2）。
			emit(map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    stringField(bm, "id"),
				"title":         stringField(bm, "name"),
				"kind":          ToolKind(stringField(bm, "name")),
				"status":        "pending",
				"rawInput":      bm["input"],
			})
		case "tool_result":
			status := "completed"
			if isError, _ := bm["is_error"].(bool); isError {
				status = "failed"
			}
			emit(map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    stringField(bm, "tool_use_id"),
				"status":        status,
				"content": []any{
					map[string]any{
						"type":    "content",
						"content": map[string]any{"type": "text", "text": toolResultText(bm["content"])},
					},
				},
				"rawOutput": bm["content"],
			})
		}
	}
}

func emitTextChunk(role, messageID, text string, emit func(map[string]any)) {
	updateType := "agent_message_chunk"
	if role == "user" {
		// user_message_chunk 仅 load 重放产出；turn 内不回显（§11.2）。
		updateType = "user_message_chunk"
	}
	update := map[string]any{
		"sessionUpdate": updateType,
		"content":       map[string]any{"type": "text", "text": text},
	}
	if role == "assistant" {
		update["messageId"] = messageID
	}
	emit(update)
}

// ToolKind 按工具名精确映射（interface-0001 §6.2 kind 映射表，
// 大小写敏感）；未列出（含全部 MCP 工具）→ other。
func ToolKind(name string) string {
	switch name {
	case "read":
		return "read"
	case "write", "edit":
		return "edit"
	case "bash":
		return "execute"
	case "grep", "glob", "search":
		return "search"
	case "think":
		return "think"
	case "fetch", "webfetch":
		return "fetch"
	default:
		return "other"
	}
}

// configTracker 在重放中追踪完整配置状态（§8.1 形状）：从初始状态
// 深拷贝出发，逐条应用 model_change / model_options_change。
type configTracker struct {
	options []any // §8.1 SessionConfigOption 数组（map 元素）
}

func newConfigTracker(initial []any) *configTracker {
	t := &configTracker{}
	for _, opt := range initial {
		if om, ok := opt.(map[string]any); ok {
			cp := make(map[string]any, len(om))
			for k, v := range om {
				cp[k] = v
			}
			t.options = append(t.options, cp)
		}
	}
	return t
}

// setCurrentValue 更新指定 configId 的 currentValue。
func (t *configTracker) setCurrentValue(configID, value string) {
	for _, opt := range t.options {
		om, _ := opt.(map[string]any)
		if om == nil || om["id"] != configID {
			continue
		}
		om["currentValue"] = value
		return
	}
}

func (t *configTracker) setModel(model string) {
	if model != "" {
		t.setCurrentValue("model", model)
	}
}

// applyOptions 应用 model_options_change 载荷：当前仅 thought_level
// 维度暴露为 config option（§8.1），取 options.reasoning.effort。
func (t *configTracker) applyOptions(options map[string]any) {
	if reasoning, ok := options["reasoning"].(map[string]any); ok {
		if effort, _ := reasoning["effort"].(string); effort != "" {
			t.setCurrentValue("thought_level", effort)
		}
	}
}

// optionUpdate 产出 config_option_update（完整配置状态快照，§8.3）；
// 无初始状态（ nil 配置）时返回 nil——不产出无依据的 update。
// 快照为深拷贝：本次 emit 之后的状态变更不污染已产出的 update。
func (t *configTracker) optionUpdate() map[string]any {
	if t.options == nil {
		return nil
	}
	snapshot := make([]any, 0, len(t.options))
	for _, opt := range t.options {
		om, _ := opt.(map[string]any)
		cp := make(map[string]any, len(om))
		for k, v := range om {
			cp[k] = v
		}
		snapshot = append(snapshot, cp)
	}
	return map[string]any{
		"sessionUpdate": "config_option_update",
		"configOptions": snapshot,
	}
}

func toolResultText(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, b := range c {
			if bm, ok := b.(map[string]any); ok && bm["type"] == "text" {
				parts = append(parts, stringField(bm, "text"))
			}
		}
		return strings.Join(parts, "")
	default:
		return ""
	}
}

func stringField(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}
