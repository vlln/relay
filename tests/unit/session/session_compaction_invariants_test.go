package session_test

import (
	"path/filepath"
	"strings"
	"testing"

	"relay/ext/session"
	"relay/ext/store"
	"relay/internal/trace"
)

func TestBuildCompactionSummaryPreservesToolPairsAndErrors(t *testing.T) {
	sessDir := filepath.Join(t.TempDir(), "sess-compact-invariants")
	log, err := store.OpenOrCreate(sessDir, "sess-compact-invariants", "fp-test")
	if err != nil {
		t.Fatalf("OpenOrCreate: %v", err)
	}

	// Single user turn: nothing to compact -> ok must be false.
	u1, err := log.Append(trace.Entry{
		Type:    trace.TypeObservation,
		Source:  trace.SourceUser,
		Content: []trace.Block{{Type: trace.BlockText, Text: "Investigate auth timeout in gateway"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := session.BuildCompactionSummary(sessDir, 1); ok {
		t.Fatalf("expected ok=false when only 1 user turn exists")
	}

	// Turn 1 tool call + error tool result + assistant reply.
	if _, err := log.Append(trace.Entry{
		Type: trace.TypeAction,
		Content: []trace.Block{{
			Type:  trace.BlockToolUse,
			ID:    "call_1",
			Name:  "read",
			Input: map[string]any{"path": "ext/provider/provider.go"},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(trace.Entry{
		Type:   trace.TypeObservation,
		Source: trace.SourceTool,
		Content: []trace.Block{{
			Type:      trace.BlockToolResult,
			ToolUseID: "call_1",
			Content:   "permission denied reading secret.env",
			IsError:   true,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(trace.Entry{
		Type:    trace.TypeAction,
		Content: []trace.Block{{Type: trace.BlockText, Text: "Found idle timeout root cause in provider.go"}},
	}); err != nil {
		t.Fatal(err)
	}

	// Turn 2 with active tool pair at the tail.
	u2, err := log.Append(trace.Entry{
		Type:    trace.TypeObservation,
		Source:  trace.SourceUser,
		Content: []trace.Block{{Type: trace.BlockText, Text: "Now patch the retry guard"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(trace.Entry{
		Type: trace.TypeAction,
		Content: []trace.Block{{
			Type:  trace.BlockToolUse,
			ID:    "call_2",
			Name:  "edit",
			Input: map[string]any{"path": "ext/session/session.go"},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(trace.Entry{
		Type:   trace.TypeObservation,
		Source: trace.SourceTool,
		Content: []trace.Block{{
			Type:      trace.BlockToolResult,
			ToolUseID: "call_2",
			Content:   "edited ok",
		}},
	}); err != nil {
		t.Fatal(err)
	}

	summary, firstKeptID, ok := session.BuildCompactionSummary(sessDir, 1)
	if !ok {
		t.Fatalf("expected ok=true for multi-turn session")
	}
	if firstKeptID != u2[0].ID {
		t.Fatalf("expected firstKeptID aligned to user turn u2 (%s), got %s (u1=%s)", u2[0].ID, firstKeptID, u1[0].ID)
	}
	for _, want := range []string{
		`<runtime kind="compaction">`,
		"Investigate auth timeout in gateway",
		"read(ext/provider/provider.go)",
		"permission denied reading secret.env",
		"Found idle timeout root cause in provider.go",
	} {
		if !strings.Contains(summary, want) {
			t.Fatalf("compaction summary missing %q:\n%s", want, summary)
		}
	}

	// Append compaction record + Turn 3, then verify repeated compaction advances firstKeptID cleanly.
	if _, err := log.Append(trace.Entry{
		Type:        trace.TypeCompaction,
		Summary:     summary,
		FirstKeptID: firstKeptID,
	}); err != nil {
		t.Fatal(err)
	}
	u3, err := log.Append(trace.Entry{
		Type:    trace.TypeObservation,
		Source:  trace.SourceUser,
		Content: []trace.Block{{Type: trace.BlockText, Text: "Run full test suite"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	log.Close()

	summary2, firstKeptID2, ok2 := session.BuildCompactionSummary(sessDir, 1)
	if !ok2 {
		t.Fatalf("expected repeated compaction ok=true")
	}
	if firstKeptID2 != u3[0].ID {
		t.Fatalf("expected repeated compaction firstKeptID=%s, got %s", u3[0].ID, firstKeptID2)
	}
	if !strings.Contains(summary2, "edit(ext/session/session.go)") {
		t.Fatalf("expected second compaction to summarize Turn 2 tool ops:\n%s", summary2)
	}
}
