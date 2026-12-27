package chat_test

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"relay/ext/chat"
	"relay/ext/store"
	"relay/internal/trace"
)

func createTestSessionWithPrompt(t *testing.T, root, name, prompt string, modTime time.Time) string {
	t.Helper()
	dir := filepath.Join(root, name)
	l, err := store.OpenOrCreate(dir, name, "fp-test")
	if err != nil {
		t.Fatal(err)
	}
	if prompt != "" {
		if _, err := l.Append(
			store.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: prompt}}},
			store.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockText, Text: "ok"}}},
		); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(dir, modTime, modTime); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestSessionPickerNavigateFilterAndCancel(t *testing.T) {
	workDir := t.TempDir()
	root := filepath.Join(workDir, ".relay", "sessions")
	now := time.Now()
	sOld := createTestSessionWithPrompt(t, root, "20261227-060000-aaaa", "refactor auth middleware", now.Add(-2*time.Hour))
	sMid := createTestSessionWithPrompt(t, root, "20261227-070000-bbbb", "fix tree duplicate branch", now.Add(-30*time.Minute))
	sNew := createTestSessionWithPrompt(t, root, "20261227-080000-cccc", "add session picker", now.Add(-2*time.Minute))

	// 1. Default selection (Enter immediately) picks the newest session.
	var out bytes.Buffer
	got, ok := chat.PickSessionFromReader(root, sNew, strings.NewReader("\r"), &out, 90)
	if !ok || got != sNew {
		t.Fatalf("expected newest session %q, got (%q, %v)", sNew, got, ok)
	}
	plain := stripANSI(out.String())
	if !strings.Contains(plain, "add session picker") || !strings.Contains(plain, "fix tree duplicate branch") {
		t.Fatalf("expected session previews in picker output, got:\n%s", plain)
	}
	if !strings.Contains(plain, "1 turn") || !strings.Contains(plain, "current") {
		t.Fatalf("expected turn count and current marker in picker output, got:\n%s", plain)
	}

	// 2. Down arrow (\x1b[B) + Enter picks the 2nd session.
	out.Reset()
	got, ok = chat.PickSessionFromReader(root, sNew, strings.NewReader("\x1b[B\r"), &out, 90)
	if !ok || got != sMid {
		t.Fatalf("expected 2nd session %q after Down+Enter, got (%q, %v)", sMid, got, ok)
	}

	// 3. Typing a query filters by preview text and Enter selects the matching session.
	out.Reset()
	got, ok = chat.PickSessionFromReader(root, sNew, strings.NewReader("auth\r"), &out, 90)
	if !ok || got != sOld {
		t.Fatalf("expected filtered session %q for query 'auth', got (%q, %v)", sOld, got, ok)
	}

	// 4. Ctrl+C cancels cleanly without returning a path.
	out.Reset()
	got, ok = chat.PickSessionFromReader(root, sNew, strings.NewReader("\x03"), &out, 90)
	if ok || got != "" {
		t.Fatalf("expected cancel on Ctrl+C, got (%q, %v)", got, ok)
	}

	// 5. `/resume ` Tab completion lists sessions and filters by name or preview.
	allCands := chat.CompleteLineWithSession(workDir, sNew, "/resume ")
	if len(allCands) != 3 || allCands[0] != "20261227-080000-cccc" {
		t.Fatalf("expected 3 newest-first /resume candidates, got %v", allCands)
	}
	filteredCands := chat.CompleteLineWithSession(workDir, sNew, "/resume auth")
	if !slices.Equal(filteredCands, []string{"20261227-060000-aaaa"}) {
		t.Fatalf("expected /resume preview-filtered candidate, got %v", filteredCands)
	}
}
