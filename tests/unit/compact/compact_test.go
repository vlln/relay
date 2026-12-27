package compact_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"relay/ext/compact"
	"relay/ext/store"
	"relay/internal/trace"
	"relay/tests/testutil"
)

func seedMultiTurnSession(t *testing.T, withPriorCompaction bool) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "sess-compact")
	l, err := store.OpenOrCreate(dir, "sess-compact", "fp-test")
	if err != nil {
		t.Fatalf("OpenOrCreate: %v", err)
	}
	defer l.Close()

	appendEntry := func(e trace.Entry) string {
		written, err := l.Append(e)
		if err != nil {
			t.Fatalf("Append(%s): %v", e.ID, err)
		}
		return written[0].ID
	}

	u1 := appendEntry(trace.Entry{
		ID:     "e1",
		Type:   trace.TypeObservation,
		Source: trace.SourceUser,
		Content: []trace.Block{
			{Type: trace.BlockText, Text: "Investigate auth timeout in gateway"},
		},
	})
	appendEntry(trace.Entry{
		ID:   "e2",
		Type: trace.TypeAction,
		Content: []trace.Block{
			{Type: trace.BlockText, Text: "Reading gateway config and editing retry policy."},
			{Type: trace.BlockToolUse, ID: "tu1", Name: "read", Input: map[string]any{"path": "pkg/auth/config.go"}},
			{Type: trace.BlockToolUse, ID: "tu2", Name: "read", Input: map[string]any{"path": "pkg/auth/retry.go"}},
			{Type: trace.BlockToolUse, ID: "tu3", Name: "edit", Input: map[string]any{"path": "pkg/auth/retry.go"}},
		},
	})
	appendEntry(trace.Entry{
		ID:     "e3",
		Type:   trace.TypeObservation,
		Source: trace.SourceTool,
		Content: []trace.Block{
			{Type: trace.BlockToolResult, ToolUseID: "tu1", Content: "timeout=5s"},
			{Type: trace.BlockToolResult, ToolUseID: "tu2", Content: "retries=1"},
			{Type: trace.BlockToolResult, ToolUseID: "tu3", Content: "updated retries=3"},
		},
	})

	if withPriorCompaction {
		appendEntry(trace.Entry{
			ID:          "e4",
			Type:        trace.TypeCompaction,
			FirstKeptID: u1,
			Summary: `<runtime kind="compaction">
## Goal
Fix auth timeout in gateway.

## Progress
### Done
- [x] Read config

<read-files>
pkg/legacy/old.go
</read-files>

<modified-files>
pkg/legacy/patched.go
</modified-files>
</runtime>`,
		})
	}

	appendEntry(trace.Entry{
		ID:     "e5",
		Type:   trace.TypeObservation,
		Source: trace.SourceUser,
		Content: []trace.Block{
			{Type: trace.BlockText, Text: "Also check metrics export"},
		},
	})
	appendEntry(trace.Entry{
		ID:   "e6",
		Type: trace.TypeAction,
		Content: []trace.Block{
			{Type: trace.BlockToolUse, ID: "tu4", Name: "write", Input: map[string]any{"file_path": "pkg/metrics/export.go"}},
		},
	})
	appendEntry(trace.Entry{
		ID:     "e7",
		Type:   trace.TypeObservation,
		Source: trace.SourceUser,
		Content: []trace.Block{
			{Type: trace.BlockText, Text: "Now run the final test suite"},
		},
	})
	return dir
}

func TestCompactInitialStructuredLLMAndFileTracking(t *testing.T) {
	sessDir := seedMultiTurnSession(t, false)

	var gotSys, gotUser string
	res, ok := compact.Summarize(context.Background(), compact.Request{
		SessionDir: sessDir,
		KeepSteps:  1,
		Focus:      "Preserve exact retry counts and file paths",
		Summarizer: func(ctx context.Context, sys, user string) (string, error) {
			gotSys = sys
			gotUser = user
			return "## Goal\nFix auth timeout and metrics export.\n\n## Progress\n### Done\n- [x] Increased retries to 3", nil
		},
	})
	if !ok {
		t.Fatalf("expected Summarize to succeed")
	}
	if !res.UsedLLM {
		t.Fatalf("expected UsedLLM=true, warning=%q", res.Warning)
	}
	if res.KeepFromID != "e7" {
		t.Fatalf("expected KeepFromID=e7, got %q", res.KeepFromID)
	}
	if gotSys != compact.SystemPrompt {
		t.Fatalf("unexpected system prompt")
	}
	if !strings.Contains(gotUser, "<conversation>") || !strings.Contains(gotUser, "Investigate auth timeout") {
		t.Fatalf("expected conversation transcript in user prompt, got:\n%s", gotUser)
	}
	if strings.Contains(gotUser, "<previous-summary>") {
		t.Fatalf("did not expect <previous-summary> on initial compaction")
	}
	if !strings.Contains(gotUser, "Preserve exact retry counts and file paths") {
		t.Fatalf("expected user focus instructions in prompt")
	}
	// pkg/auth/retry.go was both read and edited -> must appear only in modified_files.
	if len(res.ReadFiles) != 1 || res.ReadFiles[0] != "pkg/auth/config.go" {
		t.Fatalf("unexpected ReadFiles: %v", res.ReadFiles)
	}
	if len(res.ModifiedFiles) != 2 || res.ModifiedFiles[0] != "pkg/auth/retry.go" || res.ModifiedFiles[1] != "pkg/metrics/export.go" {
		t.Fatalf("unexpected ModifiedFiles: %v", res.ModifiedFiles)
	}
	if !strings.Contains(res.Summary, "<read-files>\npkg/auth/config.go\n</read-files>") {
		t.Fatalf("expected <read-files> block in summary:\n%s", res.Summary)
	}
	if !strings.Contains(res.Summary, "<modified-files>\npkg/auth/retry.go\npkg/metrics/export.go\n</modified-files>") {
		t.Fatalf("expected <modified-files> block in summary:\n%s", res.Summary)
	}
}

func TestCompactIterativeUpdateCarriesPreviousSummaryAndFiles(t *testing.T) {
	sessDir := seedMultiTurnSession(t, true)

	var gotUser string
	res, ok := compact.Summarize(context.Background(), compact.Request{
		SessionDir: sessDir,
		KeepSteps:  1,
		Summarizer: func(ctx context.Context, sys, user string) (string, error) {
			gotUser = user
			return "## Goal\nFix auth timeout and metrics export.\n\n## Progress\n### Done\n- [x] Added metrics export", nil
		},
	})
	if !ok {
		t.Fatalf("expected iterative Summarize to succeed")
	}
	if !res.UsedLLM {
		t.Fatalf("expected UsedLLM=true")
	}
	if !strings.Contains(gotUser, "<previous-summary>") || !strings.Contains(gotUser, "Fix auth timeout in gateway.") {
		t.Fatalf("expected <previous-summary> in iterative prompt, got:\n%s", gotUser)
	}
	if !strings.Contains(gotUser, "UPDATE the Progress section") {
		t.Fatalf("expected UpdatePrompt instructions in iterative prompt")
	}
	// Prior <read-files> and <modified-files> must carry forward alongside new ops.
	if len(res.ReadFiles) != 1 || res.ReadFiles[0] != "pkg/legacy/old.go" {
		t.Fatalf("expected carried-forward ReadFiles=[pkg/legacy/old.go], got %v", res.ReadFiles)
	}
	if len(res.ModifiedFiles) != 2 || res.ModifiedFiles[0] != "pkg/legacy/patched.go" || res.ModifiedFiles[1] != "pkg/metrics/export.go" {
		t.Fatalf("expected merged ModifiedFiles, got %v", res.ModifiedFiles)
	}
}

func TestCompactFallbacksToHeuristicOnErrorOrUnstructuredReply(t *testing.T) {
	sessDir := seedMultiTurnSession(t, false)

	// 1. Provider error -> heuristic fallback.
	resErr, ok := compact.Summarize(context.Background(), compact.Request{
		SessionDir: sessDir,
		KeepSteps:  1,
		Summarizer: func(ctx context.Context, sys, user string) (string, error) {
			return "", errors.New("upstream 503")
		},
	})
	if !ok || resErr.UsedLLM {
		t.Fatalf("expected heuristic fallback on error, ok=%v usedLLM=%v", ok, resErr.UsedLLM)
	}
	if !strings.Contains(resErr.Warning, "upstream 503") {
		t.Fatalf("expected warning with upstream error, got %q", resErr.Warning)
	}
	if !strings.Contains(resErr.Summary, "Investigate auth timeout in gateway") {
		t.Fatalf("expected heuristic summary content, got:\n%s", resErr.Summary)
	}

	// 2. Degenerate unstructured reply ("acknowledged") -> heuristic fallback.
	resDeg, ok := compact.Summarize(context.Background(), compact.Request{
		SessionDir: sessDir,
		KeepSteps:  1,
		Summarizer: func(ctx context.Context, sys, user string) (string, error) {
			return "acknowledged", nil
		},
	})
	if !ok || resDeg.UsedLLM {
		t.Fatalf("expected heuristic fallback on degenerate reply, ok=%v usedLLM=%v", ok, resDeg.UsedLLM)
	}
	if !strings.Contains(resDeg.Summary, "Investigate auth timeout in gateway") {
		t.Fatalf("expected heuristic summary content on degenerate reply, got:\n%s", resDeg.Summary)
	}
}

func TestCompactExternalOperatorAndRelayCompactOnce(t *testing.T) {
	sessDir := seedMultiTurnSession(t, false)

	// 1. Verify relay-compact --once --heuristic outputs valid compact.Result JSON.
	compactBin := testutil.BuildBinary(t, "./ext/relay-compact")
	cmd := exec.Command(compactBin, "--once", "--session", sessDir, "--keep-steps", "1", "--heuristic", "--focus", "keep retry details")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("relay-compact --once failed: %v", err)
	}
	var cliRes compact.Result
	if err := json.Unmarshal(out, &cliRes); err != nil {
		t.Fatalf("unmarshal relay-compact --once JSON: %v\nraw:\n%s", err, string(out))
	}
	if cliRes.KeepFromID != "e7" || !strings.Contains(cliRes.Summary, "keep retry details") {
		t.Fatalf("unexpected relay-compact --once result: %+v", cliRes)
	}

	// 2. Verify $RELAY_COMPACT external operator override via SummarizeOrExternal.
	t.Run("external operator", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("external operator fixture uses POSIX sh")
		}
		fakeBin := filepath.Join(t.TempDir(), "custom-compact.sh")
		script := "#!/bin/sh\ncat <<'JSON'\n{\"summary\":\"<runtime kind=\\\"compaction\\\">\\n## Goal\\nExternal operator summary\\n</runtime>\",\"first_kept_id\":\"e7\",\"used_llm\":true}\nJSON\n"
		if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake compact bin: %v", err)
		}
		t.Setenv("RELAY_COMPACT", fakeBin)
		extRes, ok := compact.SummarizeOrExternal(context.Background(), compact.Request{
			SessionDir: sessDir,
			KeepSteps:  1,
		})
		if !ok {
			t.Fatalf("expected SummarizeOrExternal to succeed")
		}
		if !strings.Contains(extRes.Summary, "External operator summary") || extRes.KeepFromID != "e7" {
			t.Fatalf("unexpected external operator result: %+v", extRes)
		}
	})
}
