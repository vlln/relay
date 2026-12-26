package chat_test

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"relay/ext/store"
	"relay/internal/trace"
	"relay/tests/testutil"
)

func TestChatStructuredManualCompactAndDisconnectIntegrity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"acknowledged\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	relayBin := testutil.BuildRelay(t)
	profDir := testutil.WriteCLITestProfile(t, srv.URL)
	sessDir := filepath.Join(t.TempDir(), "sess-chat-compact-eof")

	// Feed 2 turns + /compact (no args) then close stdin (EOF).
	input := "First topic about provider retries\nSecond topic about cache accounting\n/compact\n"
	cmd := exec.Command(relayBin, "chat", "--profile", profDir, "--session", sessDir, "--cwd", t.TempDir())
	cmd.Stdin = strings.NewReader(input)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("relay chat failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "[compact] first_kept_id=") {
		t.Fatalf("expected [compact] confirmation on stderr, got:\n%s", stderr.String())
	}

	// Verify persisted compaction record carries structured summary (not placeholder text).
	l, err := store.Open(sessDir)
	if err != nil {
		t.Fatalf("store.Open after disconnect: %v", err)
	}
	path := l.ActivePath()
	_ = l.Close()

	foundStructured := false
	for _, e := range path {
		if e.Type == trace.TypeCompaction && strings.Contains(e.Summary, "First topic about provider retries") {
			foundStructured = true
			break
		}
	}
	if !foundStructured {
		t.Fatalf("expected structured compaction summary containing Turn 1 topic in persisted trace")
	}

	// Verify session trace integrity and absence of orphaned lock via `relay verify`.
	vcmd := exec.Command(relayBin, "verify", "--session", sessDir, "--profile", profDir)
	if out, err := vcmd.CombinedOutput(); err != nil {
		t.Fatalf("relay verify failed after chat EOF disconnect: %v\n%s", err, string(out))
	}
	// Verify exclusive flock on .lock was released so a new writer can reopen immediately.
	l2, err := store.OpenOrCreate(sessDir, filepath.Base(sessDir), l.Header().ProfileFingerprint)
	if err != nil {
		t.Fatalf("expected session lock to be released on clean EOF exit, OpenOrCreate failed: %v", err)
	}
	_ = l2.Close()
}
