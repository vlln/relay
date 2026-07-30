package acp_test

import (
	"testing"

	"relay/internal/acp"
)

func updateTypes(ns []acp.Notification) []string {
	var types []string
	for _, n := range ns {
		if n.Method != "session/update" {
			types = append(types, n.Method)
			continue
		}
		update := n.Params.(map[string]any)["update"].(map[string]any)
		types = append(types, update["sessionUpdate"].(string))
	}
	return types
}

// AC-0003-N-1（映射核）：user/assistant/tool_use/tool_result 序列与
// 活跃路径 records 一一对应（interface-0001 §5.2 表）。
func TestReplayUpdatesMessageSequence(t *testing.T) {
	entries := []map[string]any{
		{"id": "r1", "type": "message", "message": map[string]any{
			"role": "user", "content": "你好",
		}},
		{"id": "r2", "type": "message", "message": map[string]any{
			"role": "assistant",
			"content": []any{
				map[string]any{"type": "thinking", "thinking": "想想"},
				map[string]any{"type": "text", "text": "回答"},
				map[string]any{"type": "tool_use", "id": "tu1", "name": "read", "input": map[string]any{"path": "/a"}},
			},
		}},
		{"id": "r3", "type": "message", "message": map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "tu1", "content": "文件内容", "is_error": false},
			},
		}},
	}

	ns := acp.ReplayUpdates("sess1", entries, nil)
	got := updateTypes(ns)
	want := []string{"user_message_chunk", "agent_thought_chunk", "agent_message_chunk", "tool_call", "tool_call_update"}
	if len(got) != len(want) {
		t.Fatalf("update types = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("update[%d] = %s, want %s (all: %v)", i, got[i], want[i], got)
		}
	}

	// assistant chunk 共享消息 record id。
	thought := ns[1].Params.(map[string]any)["update"].(map[string]any)
	if thought["messageId"] != "r2" {
		t.Fatalf("thought messageId = %v, want r2", thought["messageId"])
	}

	// tool_call pending 首发 + 紧接终态（§5.2 重放状态序列）。
	call := ns[3].Params.(map[string]any)["update"].(map[string]any)
	if call["status"] != "pending" || call["toolCallId"] != "tu1" || call["kind"] != "read" || call["title"] != "read" {
		t.Fatalf("tool_call = %v", call)
	}
	if call["rawInput"] == nil {
		t.Fatalf("tool_call rawInput missing")
	}
	terminal := ns[4].Params.(map[string]any)["update"].(map[string]any)
	if terminal["status"] != "completed" || terminal["toolCallId"] != "tu1" {
		t.Fatalf("tool_call_update = %v", terminal)
	}
}

// tool_result is_error → 终态 failed。
func TestReplayToolResultFailed(t *testing.T) {
	entries := []map[string]any{
		{"id": "r1", "type": "message", "message": map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "tu1", "content": "boom", "is_error": true},
			},
		}},
	}
	ns := acp.ReplayUpdates("s", entries, nil)
	update := ns[0].Params.(map[string]any)["update"].(map[string]any)
	if update["status"] != "failed" {
		t.Fatalf("status = %v, want failed", update["status"])
	}
}

// compaction → _relay/compaction notification（§10.6）。
func TestReplayCompaction(t *testing.T) {
	entries := []map[string]any{
		{"id": "c1", "type": "compaction", "summary": "摘要", "firstKeptEntryId": "r9"},
	}
	ns := acp.ReplayUpdates("s", entries, nil)
	if len(ns) != 1 || ns[0].Method != "_relay/compaction" {
		t.Fatalf("notifications = %v", updateTypes(ns))
	}
	params := ns[0].Params.(map[string]any)
	if params["summary"] != "摘要" || params["firstKeptEntryId"] != "r9" {
		t.Fatalf("compaction params = %v", params)
	}
}

// branch_summary → 说明性 agent_message_chunk + _meta 标记（§11.2）。
func TestReplayBranchSummary(t *testing.T) {
	entries := []map[string]any{
		{"id": "b1", "type": "branch_summary", "summary": "分支摘要", "fromId": "r3"},
	}
	ns := acp.ReplayUpdates("s", entries, nil)
	update := ns[0].Params.(map[string]any)["update"].(map[string]any)
	if update["sessionUpdate"] != "agent_message_chunk" {
		t.Fatalf("update = %v", update)
	}
	meta := update["_meta"].(map[string]any)["relay/branchSummary"].(map[string]any)
	if meta["fromId"] != "r3" {
		t.Fatalf("_meta = %v", meta)
	}
}

// model_change / model_options_change → config_option_update 全量状态
// 追踪：从初始配置出发沿活跃路径应用（§5.2 + §8.1）。
func TestReplayConfigTracking(t *testing.T) {
	initial := []any{
		map[string]any{"id": "model", "currentValue": "m1"},
		map[string]any{"id": "thought_level", "currentValue": "low"},
	}
	entries := []map[string]any{
		{"id": "r1", "type": "model_change", "model": "m2"},
		{"id": "r2", "type": "model_options_change", "options": map[string]any{
			"reasoning": map[string]any{"effort": "high"},
		}},
	}
	ns := acp.ReplayUpdates("s", entries, initial)
	if len(ns) != 2 {
		t.Fatalf("updates = %v, want 2 config_option_update", updateTypes(ns))
	}
	first := ns[0].Params.(map[string]any)["update"].(map[string]any)
	opts := first["configOptions"].([]any)
	if opts[0].(map[string]any)["currentValue"] != "m2" {
		t.Fatalf("after model_change: %v", opts[0])
	}
	if opts[1].(map[string]any)["currentValue"] != "low" {
		t.Fatalf("thought_level 应保持 low: %v", opts[1])
	}
	second := ns[1].Params.(map[string]any)["update"].(map[string]any)
	opts = second["configOptions"].([]any)
	if opts[1].(map[string]any)["currentValue"] != "high" {
		t.Fatalf("after options_change: %v", opts[1])
	}
	if opts[0].(map[string]any)["currentValue"] != "m2" {
		t.Fatalf("model 应保持 m2: %v", opts[0])
	}
}

// leaf / session_info 等指针与状态 record 不产生重放 update。
func TestReplaySkipsPointers(t *testing.T) {
	entries := []map[string]any{
		{"id": "l1", "type": "leaf", "targetId": "r1"},
		{"id": "i1", "type": "session_info", "name": "x"},
	}
	if ns := acp.ReplayUpdates("s", entries, nil); len(ns) != 0 {
		t.Fatalf("updates = %v, want none", updateTypes(ns))
	}
}

// kind 映射表（§6.2）。
func TestToolKindMapping(t *testing.T) {
	cases := map[string]string{
		"read": "read", "write": "edit", "edit": "edit", "bash": "execute",
		"grep": "search", "glob": "search", "search": "search",
		"think": "think", "fetch": "fetch", "webfetch": "fetch",
		"mcp__x__y": "other", "unknown": "other", "Read": "other",
	}
	for name, want := range cases {
		if got := acp.ToolKind(name); got != want {
			t.Fatalf("ToolKind(%q) = %s, want %s", name, got, want)
		}
	}
}
