package chat_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"relay/ext/chat"
	"relay/ext/store"
	"relay/internal/trace"
	"relay/tests/testutil"
)

// TestPhiR2ChatCheckoutShortPrefixAndAmbiguity verifies the end-to-end /tree -> /checkout
// short-ID contract in `relay chat`, plus explicit ambiguity rejection without corrupting HEAD.
func TestPhiR2ChatCheckoutShortPrefixAndAmbiguity(t *testing.T) {
	bin := testutil.BuildRelay(t)
	var step atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      fmt.Sprintf("c%d", n),
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 3, "total_tokens": 13},
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": fmt.Sprintf("reply-%d", n)}}},
		})
	}))
	defer srv.Close()

	profDir := testutil.WriteCLITestProfile(t, srv.URL)
	sessDir := filepath.Join(t.TempDir(), "s-phi-checkout")

	// Phase 1: Run 2 turns and inspect /tree
	var out1, err1 bytes.Buffer
	if err := chat.RunChat(chat.ChatConfig{
		BinaryPath: bin,
		ProfileDir: profDir,
		SessionDir: sessDir,
		In:         strings.NewReader("first\nsecond\n/tree\n/quit\n"),
		Out:        &out1,
		ErrOut:     &err1,
	}); err != nil {
		t.Fatalf("phase 1 RunChat failed: %v (err=%s)", err, err1.String())
	}

	reEntry := regexp.MustCompile(`(?m)^  ([0-9a-f]{6})  (user|asst)  `)
	matches := reEntry.FindAllStringSubmatch(out1.String(), -1)
	if len(matches) < 4 {
		t.Fatalf("expected at least 4 entries in /tree output, got %d:\n%s", len(matches), out1.String())
	}
	firstShortID := matches[0][1]

	// Seed two entries with a guaranteed shared 7-char prefix ("dead000") into the session log
	// so we can deterministically test ambiguous prefix rejection.
	l, err := store.Open(sessDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	eA := store.Entry{ID: "dead0001aaa", Type: "input", Source: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "ambig-a"}}}
	eB := store.Entry{ID: "dead0002bbb", Type: "input", Source: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "ambig-b"}}}
	if _, err := l.Append(eA, eB); err != nil {
		_ = l.Close()
		t.Fatalf("store.Append: %v", err)
	}
	_ = l.Close()

	// Phase 2: Try ambiguous prefix "/checkout dead000" (must fail without moving HEAD),
	// then valid 6-char short ID from /tree (must move HEAD to the first entry).
	var out2, err2 bytes.Buffer
	if err := chat.RunChat(chat.ChatConfig{
		BinaryPath: bin,
		ProfileDir: profDir,
		SessionDir: sessDir,
		In:         strings.NewReader("/checkout dead000\n/status\n/checkout " + firstShortID + "\n/status\n/quit\n"),
		Out:        &out2,
		ErrOut:     &err2,
	}); err != nil {
		t.Fatalf("phase 2 RunChat failed: %v (err=%s)", err, err2.String())
	}

	if !strings.Contains(err2.String(), "ambiguous") {
		t.Fatalf("expected ambiguous prefix error on /checkout dead000, err=%q out=%q", err2.String(), out2.String())
	}
	if !strings.Contains(out2.String(), "leaf="+eB.ID) {
		t.Fatalf("HEAD should remain unchanged (%s) after ambiguous /checkout, out=%q", eB.ID, out2.String())
	}
	if !strings.Contains(out2.String(), "[checkout] branch=main leaf="+firstShortID) {
		t.Fatalf("expected /checkout %s to succeed, out=%q err=%q", firstShortID, out2.String(), err2.String())
	}
}
