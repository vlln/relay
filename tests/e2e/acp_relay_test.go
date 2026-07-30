package e2e

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// AC-0007-N-1：rewind 回到历史 user 消息 → head 变更 + 响应。
func TestACPRelayRewind(t *testing.T) {
	env := newE2EEnv(t, "first answer", "second answer")
	// 预制两条历史 record。
	rpc := env.start(t, "--agent", "base")
	rpc.waitStartup()
	prompt(t, rpc, "first question")
	prompt(t, rpc, "second question")
	sessionID := rpc.sessionID
	rpc.kill()

	client, _ := env.startRelayACP(t, "--session", sessionID)
	client.mustInitialize(t)

	// 先 load 拿到活跃路径上的 record id。
	cwd, _ := os.Getwd()
	client.call("session/load", map[string]any{"sessionId": sessionID, "cwd": cwd, "mcpServers": []any{}})

	// 取第一条 user 消息的 record id 作 rewind target。
	// 重放后第一条 user_message_chunk 对应的 record id 从 messageId 推断。
	// 简化：用 tree 取 activeLeafId 再推回。实际上 load 重放里 user 消息无 messageId。
	// 替代方案：用 CLI rpc 的 history 取 record id... 复杂。
	// 直接取分支首条 record：从 session 的 records/main.jsonl 读取。
	// 这里用已知常量：第一条 user 消息 id 从 rpc 历史中获取。
	// 退一步：用 navigate 到根再 tree 推算。
	// 最简：用 rpc client 获取 history frame 中的 record id。
	// 我们在 rpc 模式下已拿到 sessionID，用 rpc 的 history 请求取首条 id。
	// 但 rpc 已 kill。重新绑定一个 rpc？
	// 最简：直接读 session 目录的 records/main.jsonl 文件。
	recordsDir := filepath.Join(env.sessionsRoot, sessionID, "records")
	data, err := os.ReadFile(filepath.Join(recordsDir, "main.jsonl"))
	if err != nil {
		t.Fatalf("read records: %v", err)
	}
	var firstID string
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal(line, &rec); err != nil {
			continue
		}
		if rec["type"] == "message" {
			msg := rec["message"].(map[string]any)
			if msg["role"] == "user" {
				firstID = rec["id"].(string)
				break
			}
		}
	}
	if firstID == "" {
		t.Fatal("no user message found in records")
	}

	result, acpErr := client.call("_relay/rewind", map[string]any{
		"sessionId": sessionID, "targetId": firstID, "summarize": false,
	})
	if acpErr != nil {
		t.Fatalf("_relay/rewind: %v", acpErr)
	}
	var rwResult map[string]any
	json.Unmarshal(result, &rwResult)
	// rewind 到第一条 user 消息，HEAD 移到其前驱（根），head.recordId 为空串。
	head := rwResult["head"].(map[string]any)
	if head["recordId"] != "" {
		t.Fatalf("head.recordId = %v, want empty string (root before first user message)", head["recordId"])
	}
	if head["branch"] == "" {
		t.Fatal("head.branch empty")
	}
}

// AC-0007-N-2：navigate 到另一分支上的 record → head 变更。
func TestACPRelayNavigate(t *testing.T) {
	env := newE2EEnv(t, "first answer", "second answer")
	rpc := env.start(t, "--agent", "base")
	rpc.waitStartup()
	prompt(t, rpc, "first question")
	prompt(t, rpc, "second question")
	sessionID := rpc.sessionID
	rpc.kill()

	client, _ := env.startRelayACP(t, "--session", sessionID)
	client.mustInitialize(t)
	cwd, _ := os.Getwd()
	// load 拿到活跃路径。
	client.call("session/load", map[string]any{"sessionId": sessionID, "cwd": cwd, "mcpServers": []any{}})

	// navigate 到空串（根哨兵）→ head.recordId = ""。
	result, acpErr := client.call("_relay/navigate", map[string]any{
		"sessionId": sessionID, "targetId": "",
	})
	if acpErr != nil {
		t.Fatalf("_relay/navigate: %v", acpErr)
	}
	var navResult map[string]any
	json.Unmarshal(result, &navResult)
	head := navResult["head"].(map[string]any)
	if head["recordId"] != "" {
		t.Fatalf("head.recordId = %v, want empty string", head["recordId"])
	}
}

// AC-0007-N-3：tree → activeLeafId + nodes。
func TestACPRelayTree(t *testing.T) {
	env := newE2EEnv(t, "first answer")
	rpc := env.start(t, "--agent", "base")
	rpc.waitStartup()
	prompt(t, rpc, "first question")
	sessionID := rpc.sessionID
	rpc.kill()

	client, _ := env.startRelayACP(t, "--session", sessionID)
	client.mustInitialize(t)
	result, acpErr := client.call("_relay/tree", map[string]any{"sessionId": sessionID})
	if acpErr != nil {
		t.Fatalf("_relay/tree: %v", acpErr)
	}
	var treeResult map[string]any
	json.Unmarshal(result, &treeResult)
	if treeResult["activeLeafId"] == nil {
		t.Fatal("activeLeafId missing")
	}
	if nodes, ok := treeResult["nodes"].([]any); !ok || len(nodes) == 0 {
		t.Fatalf("nodes = %v", treeResult["nodes"])
	}
}

// AC-0007-N-4：fork → newSessionId + 新会话目录存在。
func TestACPRelayFork(t *testing.T) {
	env := newE2EEnv(t, "first answer")
	rpc := env.start(t, "--agent", "base")
	rpc.waitStartup()
	prompt(t, rpc, "first question")
	sessionID := rpc.sessionID
	rpc.kill()

	client, _ := env.startRelayACP(t, "--session", sessionID)
	client.mustInitialize(t)
	result, acpErr := client.call("_relay/fork", map[string]any{"sessionId": sessionID})
	if acpErr != nil {
		t.Fatalf("_relay/fork: %v", acpErr)
	}
	var forkResult map[string]any
	json.Unmarshal(result, &forkResult)
	newID, _ := forkResult["newSessionId"].(string)
	if newID == "" {
		t.Fatalf("newSessionId missing: %v", forkResult)
	}
	// 新会话目录存在。
	newDir := filepath.Join(env.sessionsRoot, newID)
	if _, err := os.Stat(newDir); err != nil {
		t.Fatalf("new session dir %s: %v", newDir, err)
	}
}

// AC-0007-F-1：rewind 不存在的 targetId → -32603。
func TestACPRelayRewindNotFound(t *testing.T) {
	env := newE2EEnv(t, "first answer")
	rpc := env.start(t, "--agent", "base")
	rpc.waitStartup()
	prompt(t, rpc, "first question")
	sessionID := rpc.sessionID
	rpc.kill()

	client, _ := env.startRelayACP(t, "--session", sessionID)
	client.mustInitialize(t)
	_, acpErr := client.call("_relay/rewind", map[string]any{
		"sessionId": sessionID, "targetId": "no-such-id",
	})
	if acpErr == nil || acpErr.Code != -32603 {
		t.Fatalf("_relay/rewind: err = %v, want -32603", acpErr)
	}
}
