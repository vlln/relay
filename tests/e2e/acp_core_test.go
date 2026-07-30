package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// AC-0002-N-1：未绑定启动 → session/new 创建会话并落盘目录。
func TestACPSessionNewCreatesSessionDir(t *testing.T) {
	env := newE2EEnv(t, "unused")
	client, _ := env.startRelayACP(t, "--agent", "base")

	result, acpErr := client.call("initialize", map[string]any{"protocolVersion": 1})
	if acpErr != nil {
		t.Fatalf("initialize: %v", acpErr)
	}
	var initResult map[string]any
	if err := json.Unmarshal(result, &initResult); err != nil {
		t.Fatalf("initialize result: %v", err)
	}
	if initResult["protocolVersion"].(float64) != 1 {
		t.Fatalf("protocolVersion = %v, want 1", initResult["protocolVersion"])
	}

	cwd := t.TempDir()
	result, acpErr = client.call("session/new", map[string]any{
		"cwd": cwd, "mcpServers": []any{},
	})
	if acpErr != nil {
		t.Fatalf("session/new: %v", acpErr)
	}
	var newResult map[string]any
	if err := json.Unmarshal(result, &newResult); err != nil {
		t.Fatalf("session/new result: %v", err)
	}
	sessionID, _ := newResult["sessionId"].(string)
	if sessionID == "" {
		t.Fatalf("sessionId missing: %v", newResult)
	}
	if newResult["configOptions"] == nil {
		t.Fatalf("configOptions missing: %v", newResult)
	}

	// 磁盘副作用：session.json / manifest.json / records/main.jsonl。
	sessionDir := filepath.Join(env.sessionsRoot, sessionID)
	for _, name := range []string{"session.json", "manifest.json", filepath.Join("records", "main.jsonl")} {
		if _, err := os.Stat(filepath.Join(sessionDir, name)); err != nil {
			t.Fatalf("expected %s in session dir: %v", name, err)
		}
	}

	// 第二次 session/new → -32004。
	_, acpErr = client.call("session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}})
	if acpErr == nil || acpErr.Code != -32004 {
		t.Fatalf("second session/new: err = %v, want -32004", acpErr)
	}
}

// AC-0003-N-1：--session 绑定启动 → session/load 重放活跃路径投影，
// update 流结束后才收到成功响应。
func TestACPSessionLoadReplaysActivePath(t *testing.T) {
	env := newE2EEnv(t, "first answer", "second answer")

	// 用 rpc 模式预制一段历史（user/assistant 各两条 record）。
	rpc := env.start(t, "--agent", "base")
	rpc.waitStartup()
	prompt(t, rpc, "first question")
	prompt(t, rpc, "second question")
	sessionID := rpc.sessionID
	rpc.kill()

	// ACP 绑定同一会话启动。
	client, _ := env.startRelayACP(t, "--session", sessionID)
	if _, acpErr := client.call("initialize", map[string]any{"protocolVersion": 1}); acpErr != nil {
		t.Fatalf("initialize: %v", acpErr)
	}

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	result, acpErr := client.call("session/load", map[string]any{
		"sessionId": sessionID, "cwd": cwd, "mcpServers": []any{},
	})
	if acpErr != nil {
		t.Fatalf("session/load: %v", acpErr)
	}
	var loadResult map[string]any
	if err := json.Unmarshal(result, &loadResult); err != nil {
		t.Fatalf("load result: %v", err)
	}
	if len(loadResult) != 0 {
		t.Fatalf("load result = %v, want empty object", loadResult)
	}

	// 重放序列：user/assistant 交替，文本与预制历史一致。
	kinds := client.UpdateKinds()
	want := []string{"user_message_chunk", "agent_message_chunk", "user_message_chunk", "agent_message_chunk"}
	if len(kinds) < len(want) {
		t.Fatalf("update kinds = %v, want prefix %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("update[%d] = %s, want %s (all: %v)", i, kinds[i], want[i], kinds)
		}
	}
	updates := client.Updates()
	firstUser := updates[0]["update"].(map[string]any)["content"].(map[string]any)["text"]
	if firstUser != "first question" {
		t.Fatalf("first user chunk = %v, want %q", firstUser, "first question")
	}
	firstAssistant := updates[1]["update"].(map[string]any)["content"].(map[string]any)["text"]
	if firstAssistant != "first answer" {
		t.Fatalf("first assistant chunk = %v, want %q", firstAssistant, "first answer")
	}
}

// AC-0003-E-1（e2e 侧）：load 不存在的会话 id → -32002。
func TestACPSessionLoadUnknownID(t *testing.T) {
	env := newE2EEnv(t, "unused")
	client, _ := env.startRelayACP(t, "--agent", "base")
	if _, acpErr := client.call("initialize", map[string]any{"protocolVersion": 1}); acpErr != nil {
		t.Fatalf("initialize: %v", acpErr)
	}
	cwd, _ := os.Getwd()
	_, acpErr := client.call("session/load", map[string]any{
		"sessionId": "no-such-session", "cwd": cwd, "mcpServers": []any{},
	})
	if acpErr == nil || acpErr.Code != -32002 {
		t.Fatalf("session/load: err = %v, want -32002", acpErr)
	}
}
