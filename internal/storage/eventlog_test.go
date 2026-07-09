package storage

import (
	"path/filepath"
	"testing"

	"relay/internal/contracts"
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
	if messages[0].Role != "user" {
			t.Fatalf("summary message role = %q", messages[0].Role)
		}
		if text, _ := messages[0].TextContent(); text != "The conversation history before this point was compacted into the following summary:\n\n<summary>\nsummary\n</summary>" {
		t.Fatalf("summary message = %#v", messages[0])
	}
	if messages[1].Role != "assistant" {
		t.Fatalf("kept message = %#v", messages[1])
	}
	if messages[2].Role != "user" {
			t.Fatalf("new message role = %q", messages[2].Role)
		}
		if text, _ := messages[2].TextContent(); text != "new" {
		t.Fatalf("new message = %#v", messages[2])
	}
}

func TestMessagesForContextUsesPersistedCompactionHandoffTemplate(t *testing.T) {
	dir := t.TempDir()
	log, err := NewKernelEventLog(filepath.Join(dir, "events.jsonl"), "session", dir)
	if err != nil {
		t.Fatalf("NewKernelEventLog: %v", err)
	}
	if err := log.AppendMessage(map[string]any{"role": "user", "content": "old"}); err != nil {
		t.Fatalf("AppendMessage old: %v", err)
	}
	firstKeptID := log.LeafID()
	if err := log.AppendCompaction("summary", firstKeptID, "summary-model", 12, 1, map[string]any{"handoffTemplate": "HOOK HANDOFF {{summary}}"}); err != nil {
		t.Fatalf("AppendCompaction: %v", err)
	}

	messages, err := log.MessagesForContext()
	if err != nil {
		t.Fatalf("MessagesForContext: %v", err)
	}
	if len(messages) != 2 {
		t.Fatalf("messages = %#v, want 2", messages)
	}
	if text, _ := messages[0].TextContent(); text != "HOOK HANDOFF summary" {
		t.Fatalf("handoff = %#v", messages[0].Content)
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
	if text, _ := messages[0].TextContent(); text != "root" {
			t.Fatalf("messages[0] = %q", text)
		}
		if text, _ := messages[1].TextContent(); text != "second branch" {
		t.Fatalf("messages = %#v", messages)
	}
	for _, msg := range messages {
		if text, _ := msg.TextContent(); text == "first branch" {
			t.Fatalf("inactive branch leaked into context: %#v", messages)
		}
	}

	if firstBranchID == "" {
		t.Fatalf("missing inactive branch id")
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
	if nodes[0]["type"] != contracts.KernelEventTypeMessage || nodes[0]["role"] != "user" || nodes[0]["preview"] != "hello world" || nodes[0]["rewindable"] != true {
		t.Fatalf("user node = %#v", nodes[0])
	}
	if _, ok := nodes[0]["message"]; ok {
		t.Fatalf("tree node leaked raw message: %#v", nodes[0])
	}
	if nodes[1]["type"] != contracts.KernelEventTypeMessage || nodes[1]["role"] != "assistant" || nodes[1]["rewindable"] != false {
		t.Fatalf("assistant node = %#v", nodes[1])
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
	if nodes[0]["type"] != contracts.KernelEventTypeMessage || nodes[0]["rewindable"] != true {
		t.Fatalf("user text should be rewindable: %#v", nodes[0])
	}
	if nodes[1]["role"] != "assistant" || nodes[1]["rewindable"] != false {
		t.Fatalf("assistant should be visible but not rewindable: %#v", nodes[1])
	}
	if nodes[2]["role"] != "user" || nodes[2]["rewindable"] != false {
		t.Fatalf("tool result user message should not be rewindable: %#v", nodes[2])
	}
}

func TestTreeNodesMatchesRawPiSessionTree(t *testing.T) {
	dir := t.TempDir()
	log, err := NewKernelEventLog(filepath.Join(dir, "events.jsonl"), "session", dir)
	if err != nil {
		t.Fatalf("NewKernelEventLog: %v", err)
	}
	appendTurn := func(text string) (userID string, assistantID string) {
		t.Helper()
		if err := log.AppendMessage(map[string]any{"role": "user", "content": text}); err != nil {
			t.Fatalf("AppendMessage user %q: %v", text, err)
		}
		userID = log.LeafID()
		if err := log.AppendMessage(map[string]any{"role": "assistant", "content": "answer " + text}); err != nil {
			t.Fatalf("AppendMessage assistant %q: %v", text, err)
		}
		assistantID = log.LeafID()
		return userID, assistantID
	}
	rows := func() []string {
		t.Helper()
		var out []string
		for _, node := range log.TreeNodes() {
			parent, _ := node["parentId"].(string)
			role, _ := node["role"].(string)
			active := ""
			if node["active"] == true || node["activePath"] == true {
				active = "+"
			}
			out = append(out, role+":"+parent+":"+active+":"+node["preview"].(string))
		}
		return out
	}

	u1, a1 := appendTurn("1")
	u2, a2 := appendTurn("2")
	if got := rows(); !equalStringSlices(got, []string{
		"user::+:1",
		"assistant:" + u1 + ":+:answer 1",
		"user:" + a1 + ":+:2",
		"assistant:" + u2 + ":+:answer 2",
	}) {
		t.Fatalf("linear tree rows = %#v", got)
	}

	if _, err := log.SetLeaf(a1); err != nil {
		t.Fatalf("SetLeaf a1: %v", err)
	}
	ua, aa := appendTurn("a")
	ub, ab := appendTurn("b")
	if got := rows(); !equalStringSlices(got, []string{
		"user::+:1",
		"assistant:" + u1 + ":+:answer 1",
		"user:" + a1 + "::2",
		"assistant:" + u2 + "::answer 2",
		":" + a1 + "::",
		"user:" + a1 + ":+:a",
		"assistant:" + ua + ":+:answer a",
		"user:" + aa + ":+:b",
		"assistant:" + ub + ":+:answer b",
	}) {
		t.Fatalf("rewind branch rows = %#v", got)
	}

	if _, err := log.SetLeaf(a2); err != nil {
		t.Fatalf("SetLeaf outer new: %v", err)
	}
	u3, _ := appendTurn("3")
	if got := rows(); !equalStringSlices(got, []string{
		"user::+:1",
		"assistant:" + u1 + ":+:answer 1",
		"user:" + a1 + ":+:2",
		"assistant:" + u2 + ":+:answer 2",
		":" + a1 + "::",
		"user:" + a1 + "::a",
		"assistant:" + ua + "::answer a",
		"user:" + aa + "::b",
		"assistant:" + ub + "::answer b",
		":" + a2 + "::",
		"user:" + a2 + ":+:3",
		"assistant:" + u3 + ":+:answer 3",
	}) {
		t.Fatalf("outer new rows = %#v", got)
	}

	if _, err := log.SetLeaf(a1); err != nil {
		t.Fatalf("SetLeaf second branch: %v", err)
	}
	uA, _ := appendTurn("A")
	if got := rows(); !equalStringSlices(got, []string{
		"user::+:1",
		"assistant:" + u1 + ":+:answer 1",
		"user:" + a1 + "::2",
		"assistant:" + u2 + "::answer 2",
		":" + a1 + "::",
		"user:" + a1 + "::a",
		"assistant:" + ua + "::answer a",
		"user:" + aa + "::b",
		"assistant:" + ub + "::answer b",
		":" + a2 + "::",
		"user:" + a2 + "::3",
		"assistant:" + u3 + "::answer 3",
		":" + a1 + "::",
		"user:" + a1 + ":+:A",
		"assistant:" + uA + ":+:answer A",
	}) {
		t.Fatalf("second rewind branch rows = %#v (ab=%s u3=%s)", got, ab, u3)
	}
	if uA == "" {
		t.Fatalf("missing A id")
	}
}

func equalStringSlices(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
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
