package storage

import (
	"path/filepath"
	"testing"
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
	if err := log.AppendCompaction("summary", firstKeptID, "summary-model", 12, 2); err != nil {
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
	if messages[0].Role != "user" || messages[0].Content != "Previous conversation summary:\nsummary" {
		t.Fatalf("summary message = %#v", messages[0])
	}
	if messages[1].Role != "assistant" {
		t.Fatalf("kept message = %#v", messages[1])
	}
	if messages[2].Role != "user" || messages[2].Content != "new" {
		t.Fatalf("new message = %#v", messages[2])
	}
}
