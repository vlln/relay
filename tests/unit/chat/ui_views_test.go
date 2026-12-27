package chat_test

import (
	"bytes"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"relay/ext/chat"
	"relay/ext/store"
	"relay/internal/trace"
)

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)

func stripANSI(s string) string {
	return ansiRe.ReplaceAllString(s, "")
}

func TestUIViewsFullTreePreservesFutureNodesAndForks(t *testing.T) {
	sessDir := filepath.Join(t.TempDir(), "20261227-070000-abcd")
	l, err := store.OpenOrCreate(sessDir, "20261227-070000-abcd", "fp-test")
	if err != nil {
		t.Fatal(err)
	}
	committed, err := l.Append(
		store.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "first question"}}},
		store.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockText, Text: "first answer"}}},
		store.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "second question"}}},
		store.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockText, Text: "second answer with a long text that should clip cleanly"}}},
	)
	if err != nil {
		t.Fatal(err)
	}
	// Move HEAD backwards to the 1st entry.
	firstID := committed[0].ID
	if err := l.Checkout(&firstID); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	raw := chat.FormatFullTreeTTY(sessDir, 60)
	plain := stripANSI(raw)

	// Must NOT use legacy [tree] bracket prefix.
	if strings.Contains(plain, "[tree]") {
		t.Fatalf("expected minimalist header without [tree], got:\n%s", plain)
	}
	// Must show HEAD on the 1st entry AND preserve all 3 future entries with `┆`.
	if !strings.Contains(plain, "● "+firstID[:6]) || !strings.Contains(plain, "HEAD") {
		t.Fatalf("expected HEAD marker on first entry, got:\n%s", plain)
	}
	for _, want := range []string{"first question", "first answer", "second question", "second answer"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("expected full tree to preserve %q after backward checkout, got:\n%s", want, plain)
		}
	}
	if strings.Count(plain, "┆ ") < 3 {
		t.Fatalf("expected future entries after HEAD to use dim ┆ rail, got:\n%s", plain)
	}
	// Every line must fit within cols (60) without wrapping.
	for _, line := range strings.Split(strings.TrimRight(plain, "\n"), "\n") {
		if len([]rune(line)) >= 60 {
			t.Fatalf("tree line exceeded cols-1 (len=%d): %q", len([]rune(line)), line)
		}
	}

	// Fork a new branch from firstID and verify both branches appear in the tree.
	l2, err := store.OpenOrCreate(sessDir, "20261227-070000-abcd", "fp-test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l2.Append(store.Entry{
		Type:    trace.TypeObservation,
		Source:  trace.SourceUser,
		Content: []trace.Block{{Type: trace.BlockText, Text: "forked branch prompt"}},
	}); err != nil {
		t.Fatal(err)
	}
	_ = l2.Close()

	forkPlain := stripANSI(chat.FormatFullTreeTTY(sessDir, 80))
	if !strings.Contains(forkPlain, "b001") || !strings.Contains(forkPlain, "forked branch prompt") || !strings.Contains(forkPlain, "second question") {
		t.Fatalf("expected both main and b001 branches in full tree, got:\n%s", forkPlain)
	}
	// Fork branch name must appear once on the connector line (├─ ● b001), not duplicated on the next line.
	bodyLines := strings.Split(strings.TrimRight(forkPlain, "\n"), "\n")[1:]
	b001Lines := 0
	for _, ln := range bodyLines {
		if strings.Contains(ln, "b001") {
			b001Lines++
		}
	}
	if b001Lines != 1 {
		t.Fatalf("expected b001 branch label once in tree body, got %d:\n%s", b001Lines, forkPlain)
	}
}

func TestUIViewsPauseForInputBuffersAndFlushes(t *testing.T) {
	var out, errOut bytes.Buffer
	r := chat.NewTTYRenderer(&out, &errOut, func() int { return 80 })

	r.WriteText("hello ")
	if got := stripANSI(out.String()); got != "hello " {
		t.Fatalf("expected immediate write before pause, got %q", got)
	}

	r.PauseForInput()
	if !r.IsPausedForInput() {
		t.Fatal("expected IsPausedForInput() == true")
	}
	beforeOut := out.Len()
	beforeErr := errOut.Len()

	// Stream text and tool completion while paused — nothing should hit terminal yet.
	r.WriteText("world\n")
	r.StartTools([]trace.Block{{ID: "t1", Name: "bash", Input: map[string]any{"command": "echo ok"}}})
	r.FinishTools(
		[]trace.Block{{ID: "t1", Name: "bash", Input: map[string]any{"command": "echo ok"}}},
		[]trace.Block{{ToolUseID: "t1", Content: "ok\n"}},
		false,
	)
	if out.Len() != beforeOut || errOut.Len() != beforeErr {
		t.Fatalf("expected zero terminal writes while paused (out=%d->%d, err=%d->%d)",
			beforeOut, out.Len(), beforeErr, errOut.Len())
	}

	// Resume flushes all buffered text and tool summary cleanly.
	r.ResumeFromInput()
	if r.IsPausedForInput() {
		t.Fatal("expected IsPausedForInput() == false after resume")
	}
	if !strings.Contains(stripANSI(out.String()), "world") {
		t.Fatalf("expected buffered text flushed on resume, got %q", stripANSI(out.String()))
	}
	if !strings.Contains(stripANSI(errOut.String()), "✓ bash echo ok") {
		t.Fatalf("expected buffered tool summary flushed on resume, got %q", stripANSI(errOut.String()))
	}
}

func TestUIViewsStartWaitingClearsOnFirstText(t *testing.T) {
	var out, errOut bytes.Buffer
	r := chat.NewTTYRenderer(&out, &errOut, func() int { return 80 })

	r.StartWaiting()
	r.WriteText("fast reply\n")
	r.FlushText()
	r.ClearLive()

	if !strings.Contains(stripANSI(out.String()), "fast reply") {
		t.Fatalf("expected fast reply text, got %q", stripANSI(out.String()))
	}
	if strings.Contains(stripANSI(errOut.String()), "waiting") {
		t.Fatalf("expected no waiting flicker for sub-200ms response, got %q", stripANSI(errOut.String()))
	}
}
