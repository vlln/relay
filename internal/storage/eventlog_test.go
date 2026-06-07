package storage

import (
	"path/filepath"
	"testing"

	"relay-go/internal/contracts"
)

func TestMessagesForContextAppliesLatestCompaction(t *testing.T) {
	dir := t.TempDir()
	log, err := NewKernelEventLog(filepath.Join(dir, "events.jsonl"), "session", dir)
	if err != nil {
		t.Fatalf("NewKernelEventLog: %v", err)
	}
	if err := log.AppendMessage(map[string]any{"role": "user", "content": "old"}); err != nil {
		t.Fatalf("AppendMessage old: %v", err)
	}
	if err := log.AppendMessage(map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "middle"}}}); err != nil {
		t.Fatalf("AppendMessage middle: %v", err)
	}
	firstKeptID := log.LeafID()
	if err := log.AppendCompaction("summary", firstKeptID, "summary-model", 12, 2, nil); err != nil {
		t.Fatalf("AppendCompaction: %v", err)
	}
	if err := log.AppendMessage(map[string]any{"role": "user", "content": "new"}); err != nil {
		t.Fatalf("AppendMessage new: %v", err)
	}

	messages, err := log.MessagesForContext()
	if err != nil {
		t.Fatalf("MessagesForContext: %v", err)
	}
	if len(messages) != 3 {
		t.Fatalf("messages = %#v, want 3", messages)
	}
	if messages[0].Role != "user" || messages[0].Content != "The conversation history before this point was compacted into the following summary:\n\n<summary>\nsummary\n</summary>" {
		t.Fatalf("summary message = %#v", messages[0])
	}
	if messages[1].Role != "assistant" {
		t.Fatalf("kept message = %#v", messages[1])
	}
	if messages[2].Role != "user" || messages[2].Content != "new" {
		t.Fatalf("new message = %#v", messages[2])
	}
}

func TestSetLeafCreatesBranchAndContextUsesActivePath(t *testing.T) {
	dir := t.TempDir()
	log, err := NewKernelEventLog(filepath.Join(dir, "events.jsonl"), "session", dir)
	if err != nil {
		t.Fatalf("NewKernelEventLog: %v", err)
	}
	if err := log.AppendMessage(map[string]any{"role": "user", "content": "root"}); err != nil {
		t.Fatalf("AppendMessage root: %v", err)
	}
	rootID := log.LeafID()
	if err := log.AppendMessage(map[string]any{"role": "assistant", "content": "first branch"}); err != nil {
		t.Fatalf("AppendMessage first branch: %v", err)
	}
	firstBranchID := log.LeafID()
	leafEntry, err := log.SetLeaf(rootID)
	if err != nil {
		t.Fatalf("SetLeaf: %v", err)
	}
	if leafEntry["type"] != "leaf" || leafEntry["targetId"] != rootID {
		t.Fatalf("leaf entry = %#v", leafEntry)
	}
	if err := log.AppendMessage(map[string]any{"role": "assistant", "content": "second branch"}); err != nil {
		t.Fatalf("AppendMessage second branch: %v", err)
	}

	messages, err := log.MessagesForContext()
	if err != nil {
		t.Fatalf("MessagesForContext: %v", err)
	}
	if len(messages) != 2 {
		t.Fatalf("messages = %#v, want root + second branch", messages)
	}
	if messages[0].Content != "root" || messages[1].Content != "second branch" {
		t.Fatalf("messages = %#v", messages)
	}
	for _, msg := range messages {
		if msg.Content == "first branch" {
			t.Fatalf("inactive branch leaked into context: %#v", messages)
		}
	}

	nodes := log.TreeNodes()
	var sawFirstInactive bool
	for _, node := range nodes {
		if node["id"] == firstBranchID {
			sawFirstInactive = true
			if node["activePath"] == true {
				t.Fatalf("inactive branch node marked active: %#v", node)
			}
		}
	}
	if !sawFirstInactive {
		t.Fatalf("tree missing first branch node: %#v", nodes)
	}
}

func TestTreeNodesUsesStableSchema(t *testing.T) {
	dir := t.TempDir()
	log, err := NewKernelEventLog(filepath.Join(dir, "events.jsonl"), "session", dir)
	if err != nil {
		t.Fatalf("NewKernelEventLog: %v", err)
	}
	if err := log.AppendMessage(map[string]any{"role": "user", "content": "hello world"}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	if err := log.AppendMessage(map[string]any{
		"role":       "assistant",
		"content":    []any{map[string]any{"type": "text", "text": "answer"}},
		"model":      "model-a",
		"stopReason": "end_turn",
	}); err != nil {
		t.Fatalf("AppendMessage assistant: %v", err)
	}
	nodes := log.TreeNodes()
	if len(nodes) != 2 {
		t.Fatalf("nodes = %#v, want 2", nodes)
	}
	if nodes[0]["role"] != "user" || nodes[0]["preview"] != "hello world" {
		t.Fatalf("user node = %#v", nodes[0])
	}
	if _, ok := nodes[0]["message"]; ok {
		t.Fatalf("tree node leaked raw message: %#v", nodes[0])
	}
	metadata, _ := nodes[1]["metadata"].(map[string]any)
	if nodes[1]["role"] != "assistant" || nodes[1]["preview"] != "answer" || metadata["model"] != "model-a" {
		t.Fatalf("assistant node = %#v", nodes[1])
	}
	if nodes[0]["rewindable"] != true || nodes[1]["rewindable"] != false {
		t.Fatalf("rewindable flags = %#v %#v", nodes[0], nodes[1])
	}
}

func TestTreeNodesOnlyUserAuthoredTextIsRewindable(t *testing.T) {
	dir := t.TempDir()
	log, err := NewKernelEventLog(filepath.Join(dir, "events.jsonl"), "session", dir)
	if err != nil {
		t.Fatalf("NewKernelEventLog: %v", err)
	}
	if err := log.AppendMessage(map[string]any{"role": "user", "content": "hi"}); err != nil {
		t.Fatalf("AppendMessage user: %v", err)
	}
	if err := log.AppendMessage(map[string]any{
		"role": "assistant",
		"content": []any{
			map[string]any{"type": "text", "text": "I'll run ls."},
			map[string]any{"type": "tool_use", "id": "call_1", "name": "pty"},
		},
	}); err != nil {
		t.Fatalf("AppendMessage assistant: %v", err)
	}
	if err := log.AppendMessage(map[string]any{
		"role": "user",
		"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "call_1", "content": "result"},
		},
	}); err != nil {
		t.Fatalf("AppendMessage tool result: %v", err)
	}
	nodes := log.TreeNodes()
	if len(nodes) != 3 {
		t.Fatalf("nodes = %#v", nodes)
	}
	if nodes[0]["rewindable"] != true {
		t.Fatalf("user text should be rewindable: %#v", nodes[0])
	}
	if nodes[1]["rewindable"] != false || nodes[2]["rewindable"] != false {
		t.Fatalf("non-user-authored nodes should not be rewindable: %#v", nodes)
	}
}

func TestCopyPathToCopiesOnlyRequestedPathWithNewIDs(t *testing.T) {
	dir := t.TempDir()
	source, err := NewKernelEventLog(filepath.Join(dir, "source.jsonl"), "source", dir)
	if err != nil {
		t.Fatalf("NewKernelEventLog source: %v", err)
	}
	if err := source.AppendMessage(map[string]any{"role": "user", "content": "root"}); err != nil {
		t.Fatalf("AppendMessage root: %v", err)
	}
	rootID := source.LeafID()
	if err := source.AppendMessage(map[string]any{"role": "assistant", "content": "abandoned"}); err != nil {
		t.Fatalf("AppendMessage abandoned: %v", err)
	}
	abandonedID := source.LeafID()
	if _, err := source.SetLeaf(rootID); err != nil {
		t.Fatalf("SetLeaf: %v", err)
	}
	if err := source.AppendMessage(map[string]any{"role": "assistant", "content": "kept"}); err != nil {
		t.Fatalf("AppendMessage kept: %v", err)
	}
	keptID := source.LeafID()

	target, err := NewKernelEventLog(filepath.Join(dir, "target.jsonl"), "target", dir)
	if err != nil {
		t.Fatalf("NewKernelEventLog target: %v", err)
	}
	idMap, activeLeafID, err := source.CopyPathTo(target, keptID)
	if err != nil {
		t.Fatalf("CopyPathTo: %v", err)
	}
	if activeLeafID == "" || activeLeafID == keptID {
		t.Fatalf("activeLeafID = %q, want new id", activeLeafID)
	}
	if idMap[rootID] == "" || idMap[keptID] == "" {
		t.Fatalf("idMap = %#v", idMap)
	}
	if _, ok := idMap[abandonedID]; ok {
		t.Fatalf("abandoned branch copied: %#v", idMap)
	}
	if len(target.Entries()) != 2 {
		t.Fatalf("target entries = %#v, want root + kept", target.Entries())
	}
	if target.ActiveLeafID() != activeLeafID {
		t.Fatalf("target active leaf = %q, want %q", target.ActiveLeafID(), activeLeafID)
	}
	if target.Entries()[1]["parentId"] != idMap[rootID] {
		t.Fatalf("parent not rewritten: %#v", target.Entries()[1])
	}
}

func TestRuntimeStateFollowsActivePath(t *testing.T) {
	dir := t.TempDir()
	log, err := NewKernelEventLog(filepath.Join(dir, "events.jsonl"), "session", dir)
	if err != nil {
		t.Fatalf("NewKernelEventLog: %v", err)
	}
	temp := 0.2
	base := contracts.ModelConfig{
		Model: "base-model",
		Options: contracts.ModelOptions{
			MaxTokens: 100,
			Sampling:  contracts.Sampling{Temperature: &temp},
		},
	}
	if err := log.AppendMessage(map[string]any{"role": "user", "content": "root"}); err != nil {
		t.Fatalf("AppendMessage root: %v", err)
	}
	rootID := log.LeafID()
	if err := log.AppendModelChange("branch-a-model", 0); err != nil {
		t.Fatalf("AppendModelChange branch a: %v", err)
	}
	if _, err := log.SetLeaf(rootID); err != nil {
		t.Fatalf("SetLeaf: %v", err)
	}
	enabled := true
	if err := log.AppendModelOptionsChange(contracts.ModelOptions{
		MaxTokens: 200,
		Reasoning: contracts.Reasoning{
			Enabled:      &enabled,
			Effort:       "high",
			BudgetTokens: 128,
		},
	}); err != nil {
		t.Fatalf("AppendModelOptionsChange: %v", err)
	}
	state := log.RuntimeState(base)
	if state.Model != "base-model" {
		t.Fatalf("model = %q, want base-model from active path", state.Model)
	}
	if state.Options.MaxTokens != 200 || state.Options.Reasoning.Enabled == nil || !*state.Options.Reasoning.Enabled || state.Options.Reasoning.Effort != "high" {
		t.Fatalf("options = %#v", state.Options)
	}
	if state.Options.Sampling.Temperature == nil || *state.Options.Sampling.Temperature != temp {
		t.Fatalf("base sampling not preserved: %#v", state.Options.Sampling)
	}
}

func TestToolApprovalFollowsActivePath(t *testing.T) {
	dir := t.TempDir()
	log, err := NewKernelEventLog(filepath.Join(dir, "events.jsonl"), "session", dir)
	if err != nil {
		t.Fatalf("NewKernelEventLog: %v", err)
	}
	if err := log.AppendMessage(map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "call_1", "name": "danger"}}}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	rootID := log.LeafID()
	if err := log.AppendToolApproval("call_1", "danger", true, "approved"); err != nil {
		t.Fatalf("AppendToolApproval: %v", err)
	}
	if _, ok := log.ToolApprovalFor("call_1"); !ok {
		t.Fatalf("missing approval on active path")
	}
	if _, err := log.SetLeaf(rootID); err != nil {
		t.Fatalf("SetLeaf: %v", err)
	}
	if _, ok := log.ToolApprovalFor("call_1"); ok {
		t.Fatalf("approval should not be visible off active path")
	}
	if err := log.AppendToolApproval("call_1", "danger", false, "denied"); err != nil {
		t.Fatalf("AppendToolApproval denied: %v", err)
	}
	entry, ok := log.ToolApprovalFor("call_1")
	if !ok || entry["approved"] != false || entry["reason"] != "denied" {
		t.Fatalf("approval = %#v, ok=%v", entry, ok)
	}
}
