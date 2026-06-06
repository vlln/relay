package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"relay-go/internal/contracts"
	"relay-go/internal/runtime"
)

// KernelEventLog wraps kernel/events.jsonl, providing append-only access to the
// session event log with a typed session header line.
type KernelEventLog struct {
	path    string
	header  map[string]any
	entries []map[string]any
	leafID  string
}

// NewKernelEventLog creates a new event log or loads an existing one.
// If the file does not exist, a session header is written.
func NewKernelEventLog(path, sessionID, cwd string) (*KernelEventLog, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("mkdir %s: %w", dir, err)
	}

	records, err := ReadJSONLTearSafe(path)
	if err != nil {
		return nil, fmt.Errorf("read event log %s: %w", path, err)
	}

	if len(records) == 0 {
		// New file: write header
		header := map[string]any{
			"type":      contracts.KernelEventTypeSession,
			"version":   1,
			"id":        sessionID,
			"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
			"cwd":       cwd,
		}
		if err := AppendJSONLFsync(path, header); err != nil {
			return nil, fmt.Errorf("write header: %w", err)
		}
		return &KernelEventLog{
			path:   path,
			header: header,
		}, nil
	}

	// Existing file: parse header and entries
	header := records[0]
	if t, _ := header["type"].(string); t != contracts.KernelEventTypeSession {
		return nil, fmt.Errorf("event log %s: first line is not a session header", path)
	}

	entries := records[1:]
	var leafID string
	for _, e := range entries {
		if id, _ := e["id"].(string); id != "" {
			leafID = id
		}
	}

	return &KernelEventLog{
		path:    path,
		header:  header,
		entries: entries,
		leafID:  leafID,
	}, nil
}

// Header returns the session header.
func (l *KernelEventLog) Header() map[string]any {
	return l.header
}

// Entries returns all entries (excluding the header) for replay.
func (l *KernelEventLog) Entries() []map[string]any {
	return l.entries
}

// LeafID returns the id of the last entry, or empty string.
func (l *KernelEventLog) LeafID() string {
	return l.leafID
}

// AppendEntry appends a kernel event entry to the log and fsyncs.
func (l *KernelEventLog) AppendEntry(entry map[string]any) error {
	if err := AppendJSONLFsync(l.path, entry); err != nil {
		return err
	}
	l.entries = append(l.entries, entry)
	if id, _ := entry["id"].(string); id != "" {
		l.leafID = id
	}
	return nil
}

// MessagesForContext filters entries with type="message" and returns
// ContextMessage suitable for the provider's BuildRequest.
func (l *KernelEventLog) MessagesForContext() ([]contracts.ContextMessage, error) {
	var msgs []contracts.ContextMessage
	entries := l.entries
	if compaction := l.LatestCompaction(); compaction != nil {
		summary, _ := compaction["summary"].(string)
		firstKeptID, _ := compaction["firstKeptEntryId"].(string)
		if strings.TrimSpace(summary) != "" {
			msgs = append(msgs, contracts.ContextMessage{
				Role:    "user",
				Content: "Previous conversation summary:\n" + summary,
			})
		}
		if firstKeptID != "" {
			for i, entry := range entries {
				id, _ := entry["id"].(string)
				if id == firstKeptID {
					entries = entries[i:]
					break
				}
			}
		}
	}
	for _, e := range entries {
		t, _ := e["type"].(string)
		if t != contracts.KernelEventTypeMessage {
			continue
		}
		msg, _ := e["message"].(map[string]any)
		if msg == nil {
			continue
		}
		role, _ := msg["role"].(string)
		if role == "" {
			continue
		}
		content := msg["content"]
		if content == nil {
			continue
		}
		msgs = append(msgs, contracts.ContextMessage{
			Role:    role,
			Content: content,
		})
	}
	return msgs, nil
}

func (l *KernelEventLog) LatestCompaction() map[string]any {
	for i := len(l.entries) - 1; i >= 0; i-- {
		entry := l.entries[i]
		if t, _ := entry["type"].(string); t == contracts.KernelEventTypeCompaction {
			return entry
		}
	}
	return nil
}

func (l *KernelEventLog) AppendCompaction(summary, firstKeptEntryID, model string, tokensBefore, messageCountBefore int) error {
	entry := map[string]any{
		"type":               contracts.KernelEventTypeCompaction,
		"id":                 runtime.NewUUID()[:8],
		"parentId":           nil,
		"timestamp":          time.Now().UTC().Format(time.RFC3339Nano),
		"summary":            summary,
		"firstKeptEntryId":   firstKeptEntryID,
		"tokensBefore":       tokensBefore,
		"messageCountBefore": messageCountBefore,
	}
	if model != "" {
		entry["model"] = model
	}
	if l.leafID != "" {
		entry["parentId"] = l.leafID
	}
	return l.AppendEntry(entry)
}

// AppendMessage is a convenience method that creates a message entry and appends it.
func (l *KernelEventLog) AppendMessage(message map[string]any) error {
	entry := map[string]any{
		"type":      contracts.KernelEventTypeMessage,
		"id":        runtime.NewUUID()[:8],
		"parentId":  nil,
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"message":   message,
	}
	// Set parentId to the current leaf
	if l.leafID != "" {
		entry["parentId"] = l.leafID
	}
	return l.AppendEntry(entry)
}
