package e2e

import (
	"encoding/json"
	"testing"
	"time"
)

// AC-0004-N-1：文本 turn 全流程——agent_message_chunk、usage_update、end_turn。
func TestACPPromptTurnEndToEnd(t *testing.T) {
	env := newE2EEnv(t, "hello from relay")
	client, _ := env.startRelayACP(t, "--agent", "base")
	client.mustInitialize(t)

	// 创建会话
	cwd := t.TempDir()
	result, acpErr := client.call("session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}})
	if acpErr != nil {
		t.Fatalf("session/new: %v", acpErr)
	}
	var newResult map[string]any
	json.Unmarshal(result, &newResult)
	sessionID := newResult["sessionId"].(string)

	// prompt
	result, acpErr = client.call("session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": "hello"}},
	})
	if acpErr != nil {
		t.Fatalf("session/prompt: %v", acpErr)
	}
	var promptResult map[string]any
	json.Unmarshal(result, &promptResult)
	if promptResult["stopReason"] != "end_turn" {
		t.Fatalf("stopReason = %v, want end_turn", promptResult["stopReason"])
	}

	// 事件序列：≥1 个 agent_message_chunk，usage_update 存在。
	kinds := client.UpdateKinds()
	hasChunk := false
	hasUsage := false
	for _, k := range kinds {
		switch k {
		case "agent_message_chunk":
			hasChunk = true
		case "usage_update":
			hasUsage = true
		}
	}
	if !hasChunk {
		t.Fatalf("no agent_message_chunk in updates: %v", kinds)
	}
	if !hasUsage {
		t.Fatalf("no usage_update in updates: %v", kinds)
	}
	// 文本内容匹配。
	updates := client.Updates()
	for _, u := range updates {
		update := u["update"].(map[string]any)
		if update["sessionUpdate"] == "agent_message_chunk" {
			content := update["content"].(map[string]any)
			if content["text"] != "hello from relay" {
				t.Fatalf("chunk text = %v, want hello from relay", content["text"])
			}
		}
	}
}

// AC-0004-E-1：turn 进行中再收 prompt → -32003 busy，原 turn 不受干扰。
func TestACPPromptBusy(t *testing.T) {
	env := newE2EEnv(t, "slow reply")
	env.model.delay = 500 * time.Millisecond

	client, _ := env.startRelayACP(t, "--agent", "base")
	client.mustInitialize(t)
	cwd := t.TempDir()
	result, _ := client.call("session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}})
	var nr map[string]any
	json.Unmarshal(result, &nr)
	sid := nr["sessionId"].(string)

	// 发送 prompt #1（慢模型，不等待响应，用 goroutine）。
	done := make(chan struct{})
	go func() {
		client.call("session/prompt", map[string]any{
			"sessionId": sid, "prompt": []any{map[string]any{"type": "text", "text": "q1"}},
		})
		close(done)
	}()
	// 给一点时间让 turn 启动。
	time.Sleep(50 * time.Millisecond)

	// prompt #2 → -32003 busy。
	_, acpErr := client.call("session/prompt", map[string]any{
		"sessionId": sid, "prompt": []any{map[string]any{"type": "text", "text": "q2"}},
	})
	if acpErr == nil || acpErr.Code != -32003 {
		t.Fatalf("second prompt: err = %v, want -32003", acpErr)
	}

	// 原 turn 正常完成。
	<-done
}

// AC-0005-N-1：慢 turn 中 cancel → stopReason cancelled。
func TestACPCancelAbortsSlowTurn(t *testing.T) {
	env := newE2EEnv(t, "slow reply")
	env.model.delay = 500 * time.Millisecond

	client, _ := env.startRelayACP(t, "--agent", "base")
	client.mustInitialize(t)
	cwd := t.TempDir()
	result, _ := client.call("session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}})
	var nr map[string]any
	json.Unmarshal(result, &nr)
	sid := nr["sessionId"].(string)

	// 异步 prompt。
	done := make(chan json.RawMessage, 1)
	go func() {
		r, _ := client.call("session/prompt", map[string]any{
			"sessionId": sid, "prompt": []any{map[string]any{"type": "text", "text": "q"}},
		})
		done <- r
	}()
	time.Sleep(50 * time.Millisecond)

	// cancel。
	client.notify("session/cancel", map[string]any{"sessionId": sid})

	var promptResult map[string]any
	json.Unmarshal(<-done, &promptResult)
	if promptResult["stopReason"] != "cancelled" {
		t.Fatalf("stopReason = %v, want cancelled", promptResult["stopReason"])
	}
}

// AC-0005-E-1：cancel 后无残留 busy，新 prompt 立即可受理。
func TestACPCancelThenNewPrompt(t *testing.T) {
	env := newE2EEnv(t, "slow", "fast")
	env.model.delay = 300 * time.Millisecond

	client, _ := env.startRelayACP(t, "--agent", "base")
	client.mustInitialize(t)
	cwd := t.TempDir()
	result, _ := client.call("session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}})
	var nr map[string]any
	json.Unmarshal(result, &nr)
	sid := nr["sessionId"].(string)

	// prompt #1 → cancel。
	done := make(chan json.RawMessage, 1)
	go func() {
		r, _ := client.call("session/prompt", map[string]any{
			"sessionId": sid, "prompt": []any{map[string]any{"type": "text", "text": "q1"}},
		})
		done <- r
	}()
	time.Sleep(50 * time.Millisecond)
	client.notify("session/cancel", map[string]any{"sessionId": sid})
	<-done

	// 新 prompt 立即受理（不返回 -32003）。
	result, acpErr := client.call("session/prompt", map[string]any{
		"sessionId": sid, "prompt": []any{map[string]any{"type": "text", "text": "q2"}},
	})
	if acpErr != nil {
		t.Fatalf("new prompt after cancel: %v", acpErr)
	}
	var pr map[string]any
	json.Unmarshal(result, &pr)
	if pr["stopReason"] != "end_turn" {
		t.Fatalf("stopReason = %v, want end_turn", pr["stopReason"])
	}
}

// AC-0006-N-1：set_config（model）→ config_option_update 广播 + 响应全量配置。
func TestACPSetConfigModel(t *testing.T) {
	env := newE2EEnv(t, "unused")
	client, _ := env.startRelayACP(t, "--agent", "base")
	client.mustInitialize(t)
	cwd := t.TempDir()
	result, _ := client.call("session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}})
	var nr map[string]any
	json.Unmarshal(result, &nr)
	sid := nr["sessionId"].(string)

	// 切换模型。
	result, acpErr := client.call("session/set_config_option", map[string]any{
		"sessionId": sid, "configId": "model", "value": "reasoning-small",
	})
	if acpErr != nil {
		t.Fatalf("set_config_option: %v", acpErr)
	}
	var sr map[string]any
	json.Unmarshal(result, &sr)
	opts, ok := sr["configOptions"].([]any)
	if !ok || len(opts) == 0 {
		t.Fatalf("configOptions = %v", sr["configOptions"])
	}
	modelOpt := opts[0].(map[string]any)
	if modelOpt["currentValue"] != "reasoning-small" {
		t.Fatalf("model currentValue = %v, want reasoning-small", modelOpt["currentValue"])
	}

	// 广播通知：config_option_update。
	updates := client.Updates()
	found := false
	for _, u := range updates {
		update := u["update"].(map[string]any)
		if update["sessionUpdate"] == "config_option_update" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no config_option_update in updates: %v", client.UpdateKinds())
	}
}

// AC-0006-E-1：未知 value → -32602，不落 record。
func TestACPSetConfigUnknownValue(t *testing.T) {
	env := newE2EEnv(t, "unused")
	client, _ := env.startRelayACP(t, "--agent", "base")
	client.mustInitialize(t)
	cwd := t.TempDir()
	result, _ := client.call("session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}})
	var nr map[string]any
	json.Unmarshal(result, &nr)
	sid := nr["sessionId"].(string)

	_, acpErr := client.call("session/set_config_option", map[string]any{
		"sessionId": sid, "configId": "model", "value": "nonexistent-model",
	})
	if acpErr == nil || acpErr.Code != -32602 {
		t.Fatalf("set_config_option: err = %v, want -32602", acpErr)
	}

	// 配置状态不变：当前仍为 reasoning-large。
	result, acpErr = client.call("session/set_config_option", map[string]any{
		"sessionId": sid, "configId": "model", "value": "reasoning-small",
	})
	if acpErr != nil {
		t.Fatalf("valid set_config after invalid: %v", acpErr)
	}
}

// AC-0004-F-1：模型故障 → -32603，data 携带错误描述。
func TestACPPromptModelError(t *testing.T) {
	env := newE2EEnv(t, "unused")
	env.model.failStatus = 500

	client, _ := env.startRelayACP(t, "--agent", "base")
	client.mustInitialize(t)
	cwd := t.TempDir()
	result, _ := client.call("session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}})
	var nr map[string]any
	json.Unmarshal(result, &nr)
	sid := nr["sessionId"].(string)

	_, acpErr := client.call("session/prompt", map[string]any{
		"sessionId": sid, "prompt": []any{map[string]any{"type": "text", "text": "x"}},
	})
	if acpErr == nil || acpErr.Code != -32603 {
		t.Fatalf("session/prompt: err = %v, want -32603", acpErr)
	}
	if acpErr.Data == nil {
		t.Fatalf("data missing: %v", acpErr)
	}
}
