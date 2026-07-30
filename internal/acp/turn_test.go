package acp_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"relay/internal/acp"
)

// stubTurnDriver 是 acp.TurnDriver 的测试桩。
type stubTurnDriver struct {
	promptCalls    int
	promptContent  string
	promptStop     string
	promptErrData  any
	promptRPCErr   *acp.ErrorObj
	cancelCalls    int
	setConfigCalls int
	configID       string
	configValue    string
	configResult   []any
	configRPCErr   *acp.ErrorObj

	rewindCalls    int
	rewindTarget   string
	rewindSumm     bool
	rewindHead     any
	rewindRPCErr   *acp.ErrorObj
	navigateCalls  int
	navigateTarget string
	navigateHead   any
	navigateRPCErr *acp.ErrorObj
	editCalls      int
	editTarget     string
	editContent    any
	editHead       any
	editRPCErr     *acp.ErrorObj
	treeResult     any
	forkID         string
	forkRPCErr     *acp.ErrorObj
}

func (d *stubTurnDriver) Rewind(_ context.Context, targetID string, summarize bool) (any, *acp.ErrorObj) {
	d.rewindCalls++
	d.rewindTarget = targetID
	d.rewindSumm = summarize
	return d.rewindHead, d.rewindRPCErr
}

func (d *stubTurnDriver) Navigate(_ context.Context, targetID string) (any, *acp.ErrorObj) {
	d.navigateCalls++
	d.navigateTarget = targetID
	return d.navigateHead, d.navigateRPCErr
}

func (d *stubTurnDriver) Edit(_ context.Context, targetID string) (any, any, *acp.ErrorObj) {
	d.editCalls++
	d.editTarget = targetID
	return d.editContent, d.editHead, d.editRPCErr
}

func (d *stubTurnDriver) Tree() any                     { return d.treeResult }
func (d *stubTurnDriver) Fork() (string, *acp.ErrorObj) { return d.forkID, d.forkRPCErr }
func (d *stubTurnDriver) SetPermissionHook()            {}

func (d *stubTurnDriver) Prompt(_ context.Context, content string) (string, any, *acp.ErrorObj) {
	d.promptCalls++
	d.promptContent = content
	return d.promptStop, d.promptErrData, d.promptRPCErr
}

func (d *stubTurnDriver) Cancel() { d.cancelCalls++ }

func (d *stubTurnDriver) SetConfig(configID, value string) ([]any, *acp.ErrorObj) {
	d.setConfigCalls++
	d.configID = configID
	d.configValue = value
	return d.configResult, d.configRPCErr
}

// boundStateWithTurn 构造带 TurnDriver 的 bound SessionState。
func boundStateWithTurn(id, cwd string, turn acp.TurnDriver) *acp.SessionState {
	return &acp.SessionState{
		ID:         id,
		CWD:        cwd,
		ActivePath: func() []map[string]any { return nil },
		ConfigOptions: func() []any {
			return []any{
				map[string]any{"id": "model", "currentValue": "m1", "options": []any{
					map[string]any{"value": "m1", "name": "m1"},
					map[string]any{"value": "m2", "name": "m2"},
				}},
				map[string]any{"id": "thought_level", "currentValue": "low", "options": []any{
					map[string]any{"value": "low", "name": "low"},
					map[string]any{"value": "high", "name": "high"},
				}},
			}
		},
		Turn: turn,
	}
}

func newBoundClient(t *testing.T, turn acp.TurnDriver) *testClient {
	t.Helper()
	return newTestClient(t, &stubProvider{bound: boundStateWithTurn("sess1", "/tmp", turn)})
}

// --- session/prompt ---

// AC-0004-E-1：turn 进行中再收 → -32003 busy。
func TestPromptBusy(t *testing.T) {
	turn := &stubTurnDriver{promptRPCErr: &acp.ErrorObj{Code: -32003, Message: "busy"}}
	c := newBoundClient(t, turn)
	c.mustInitialize(t)
	_, rpcErr := c.request(t, "session/prompt", map[string]any{
		"sessionId": "sess1",
		"prompt":    []any{map[string]any{"type": "text", "text": "hi"}},
	})
	if errCode(rpcErr) != -32003 {
		t.Fatalf("code = %v, want -32003", errCode(rpcErr))
	}
}

// 正常 prompt → stopReason 透传。
func TestPromptSuccess(t *testing.T) {
	turn := &stubTurnDriver{promptStop: "end_turn"}
	c := newBoundClient(t, turn)
	c.mustInitialize(t)
	result, rpcErr := c.request(t, "session/prompt", map[string]any{
		"sessionId": "sess1",
		"prompt":    []any{map[string]any{"type": "text", "text": "hi"}},
	})
	if rpcErr != nil {
		t.Fatalf("unexpected error: %v", rpcErr)
	}
	if result["stopReason"] != "end_turn" {
		t.Fatalf("stopReason = %v, want end_turn", result["stopReason"])
	}
	if turn.promptContent != "hi" {
		t.Fatalf("content = %q, want hi", turn.promptContent)
	}
}

// 模型失败 → -32603，data 携带错误描述。
func TestPromptModelError(t *testing.T) {
	turn := &stubTurnDriver{promptErrData: "target unreachable"}
	c := newBoundClient(t, turn)
	c.mustInitialize(t)
	_, rpcErr := c.request(t, "session/prompt", map[string]any{
		"sessionId": "sess1",
		"prompt":    []any{map[string]any{"type": "text", "text": "x"}},
	})
	if errCode(rpcErr) != -32603 {
		t.Fatalf("code = %v, want -32603", errCode(rpcErr))
	}
	if rpcErr["data"] != "target unreachable" {
		t.Fatalf("data = %v", rpcErr["data"])
	}
}

// sessionId 不等于绑定 → -32002。
func TestPromptWrongSession(t *testing.T) {
	turn := &stubTurnDriver{}
	c := newBoundClient(t, turn)
	c.mustInitialize(t)
	_, rpcErr := c.request(t, "session/prompt", map[string]any{
		"sessionId": "other",
		"prompt":    []any{map[string]any{"type": "text", "text": "x"}},
	})
	if errCode(rpcErr) != -32002 {
		t.Fatalf("code = %v, want -32002", errCode(rpcErr))
	}
	if turn.promptCalls != 0 {
		t.Fatalf("driver called unexpectedly")
	}
}

// 不支持的内容块类型 → -32602，整个请求不执行。
func TestPromptUnsupportedBlock(t *testing.T) {
	turn := &stubTurnDriver{}
	c := newBoundClient(t, turn)
	c.mustInitialize(t)
	for _, blockType := range []string{"image", "audio", "resource"} {
		_, rpcErr := c.request(t, "session/prompt", map[string]any{
			"sessionId": "sess1",
			"prompt":    []any{map[string]any{"type": blockType, "text": "x"}},
		})
		if errCode(rpcErr) != -32602 {
			t.Fatalf("%s: code = %v, want -32602", blockType, errCode(rpcErr))
		}
	}
	if turn.promptCalls != 0 {
		t.Fatalf("driver called for unsupported block")
	}
}

// resource_link → text（name + uri 拼接）。
func TestPromptResourceLink(t *testing.T) {
	turn := &stubTurnDriver{promptStop: "end_turn"}
	c := newBoundClient(t, turn)
	c.mustInitialize(t)
	_, rpcErr := c.request(t, "session/prompt", map[string]any{
		"sessionId": "sess1",
		"prompt": []any{map[string]any{
			"type": "resource_link", "name": "doc", "uri": "file:///a/b",
		}},
	})
	if rpcErr != nil {
		t.Fatalf("unexpected error: %v", rpcErr)
	}
	if turn.promptContent != "doc (file:///a/b)" {
		t.Fatalf("content = %q, want doc (file:///a/b)", turn.promptContent)
	}
}

// prompt 空数组 / 纯空白 → -32602。
func TestPromptEmptyContent(t *testing.T) {
	turn := &stubTurnDriver{}
	c := newBoundClient(t, turn)
	c.mustInitialize(t)
	for _, prompt := range []any{
		[]any{},
		[]any{map[string]any{"type": "text", "text": "  "}},
	} {
		_, rpcErr := c.request(t, "session/prompt", map[string]any{
			"sessionId": "sess1", "prompt": prompt,
		})
		if errCode(rpcErr) != -32602 {
			t.Fatalf("prompt %v: code = %v, want -32602", prompt, errCode(rpcErr))
		}
	}
}

// --- session/cancel ---

// cancel 空闲 no-op；notification 无响应。
func TestCancelIdle(t *testing.T) {
	turn := &stubTurnDriver{}
	c := newBoundClient(t, turn)
	c.mustInitialize(t)
	c.notify(t, "session/cancel", map[string]any{"sessionId": "sess1"})
	// 通知在 goroutine 中异步分发，等一小段让 handler 执行。
	time.Sleep(50 * time.Millisecond)
	if turn.cancelCalls != 1 {
		t.Fatalf("cancelCalls = %d, want 1", turn.cancelCalls)
	}
}

// cancel 错误 sessionId → 按未知 notification 忽略（不调 driver）。
func TestCancelWrongSession(t *testing.T) {
	turn := &stubTurnDriver{}
	c := newBoundClient(t, turn)
	c.mustInitialize(t)
	c.notify(t, "session/cancel", map[string]any{"sessionId": "other"})
	if turn.cancelCalls != 0 {
		t.Fatalf("cancelCalls = %d, want 0", turn.cancelCalls)
	}
}

// --- session/set_config_option ---

// 未知 configId → -32602，不落 record。
func TestSetConfigUnknownID(t *testing.T) {
	turn := &stubTurnDriver{}
	c := newBoundClient(t, turn)
	c.mustInitialize(t)
	_, rpcErr := c.request(t, "session/set_config_option", map[string]any{
		"sessionId": "sess1", "configId": "unknown", "value": "x",
	})
	if errCode(rpcErr) != -32602 {
		t.Fatalf("code = %v, want -32602", errCode(rpcErr))
	}
	if turn.setConfigCalls != 0 {
		t.Fatalf("driver called unexpectedly")
	}
}

// value 不在该 option 的 options 中 → -32602。
func TestSetConfigValueNotDeclared(t *testing.T) {
	turn := &stubTurnDriver{}
	c := newBoundClient(t, turn)
	c.mustInitialize(t)
	_, rpcErr := c.request(t, "session/set_config_option", map[string]any{
		"sessionId": "sess1", "configId": "model", "value": "m3",
	})
	if errCode(rpcErr) != -32602 {
		t.Fatalf("code = %v, want -32602", errCode(rpcErr))
	}
	if turn.setConfigCalls != 0 {
		t.Fatalf("driver called for invalid value")
	}
}

// 成功：driver 返回 configOptions → 广播 config_option_update 通知 → 响应全量配置。
func TestSetConfigSuccess(t *testing.T) {
	turn := &stubTurnDriver{
		configResult: []any{
			map[string]any{"id": "model", "currentValue": "m2"},
			map[string]any{"id": "thought_level", "currentValue": "low"},
		},
	}
	c := newBoundClient(t, turn)
	c.mustInitialize(t)
	c.notes = nil // 清空
	result, rpcErr := c.request(t, "session/set_config_option", map[string]any{
		"sessionId": "sess1", "configId": "model", "value": "m2",
	})
	if rpcErr != nil {
		t.Fatalf("unexpected error: %v", rpcErr)
	}
	if turn.configID != "model" || turn.configValue != "m2" {
		t.Fatalf("driver config = %s/%s, want model/m2", turn.configID, turn.configValue)
	}
	// 响应含完整配置状态。
	opts, ok := result["configOptions"].([]any)
	if !ok || len(opts) != 2 {
		t.Fatalf("configOptions = %v", result["configOptions"])
	}
	// 广播通知：config_option_update。
	if len(c.notes) != 1 {
		t.Fatalf("notes = %v, want 1 config_option_update notification", c.notes)
	}
	note := c.notes[0]
	if note["method"] != "session/update" {
		t.Fatalf("notification method = %v", note["method"])
	}
	params := note["params"].(map[string]any)
	update := params["update"].(map[string]any)
	if update["sessionUpdate"] != "config_option_update" {
		t.Fatalf("update = %v", update)
	}
}

// 错误 sessionId → -32002。
func TestSetConfigWrongSession(t *testing.T) {
	turn := &stubTurnDriver{}
	c := newBoundClient(t, turn)
	c.mustInitialize(t)
	_, rpcErr := c.request(t, "session/set_config_option", map[string]any{
		"sessionId": "other", "configId": "model", "value": "m2",
	})
	if errCode(rpcErr) != -32002 {
		t.Fatalf("code = %v, want -32002", errCode(rpcErr))
	}
}

// helper: send notification
func (c *testClient) notify(t *testing.T, method string, params any) {
	t.Helper()
	rawParams, _ := json.Marshal(params)
	frame := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		frame["params"] = json.RawMessage(rawParams)
	}
	data, _ := json.Marshal(frame)
	c.sendRaw(t, string(data))
}
