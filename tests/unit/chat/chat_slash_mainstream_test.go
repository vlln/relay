package chat_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	cli "relay/ext/chat"
	"relay/tests/testutil"
)

func TestSlashForkBareThinkingAndNew(t *testing.T) {
	bin := testutil.BuildRelay(t)
	t.Setenv("TEST_KEY", "test-key")

	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "c_slash",
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok-slash"}}},
		})
	}))
	defer srv.Close()

	profDir := testutil.WriteCLITestProfile(t, srv.URL)
	sessDir := filepath.Join(t.TempDir(), ".relay", "sessions", "orig")
	var out, errOut bytes.Buffer
	in := strings.NewReader(strings.Join([]string{
		"turn one marker-alpha",
		"/thinking",
		"/thinking bogus-level",
		"/thinking high",
		"/fork",
		"after fork marker-gamma",
		"/new",
		"after new marker-delta",
		"/exit",
		"unreachable prompt after exit",
	}, "\n") + "\n")

	err := cli.RunChat(cli.ChatConfig{
		BinaryPath: bin,
		ProfileDir: profDir,
		SessionDir: sessDir,
		WorkDir:    filepath.Dir(filepath.Dir(filepath.Dir(sessDir))),
		In:         in,
		Out:        &out,
		ErrOut:     &errOut,
	})
	if err != nil {
		t.Fatalf("RunChat failed: %v\nstderr=%s", err, errOut.String())
	}

	mu.Lock()
	defer mu.Unlock()
	// Expect 4 LLM turns: marker-alpha, marker-gamma (after /fork), marker-delta (after /new).
	// /thinking high switches profile via fork WITHOUT making an LLM call by itself.
	if len(bodies) != 3 {
		t.Fatalf("expected 3 LLM calls (got %d):\n%s\nstderr=%s", len(bodies), strings.Join(bodies, "\n---\n"), errOut.String())
	}
	if !strings.Contains(bodies[1], "marker-alpha") || !strings.Contains(bodies[1], "marker-gamma") {
		t.Fatalf("bare /fork must carry current conversation history into forked session:\n%s", bodies[1])
	}
	if strings.Contains(bodies[2], "marker-alpha") || strings.Contains(bodies[2], "marker-gamma") || !strings.Contains(bodies[2], "marker-delta") {
		t.Fatalf("/new must reset conversation history before marker-delta:\n%s", bodies[2])
	}
	gotOut := out.String()
	for _, want := range []string{"[thinking] current=off", "[thinking] level=high session=", "[forked] session=", "[new] new session="} {
		if !strings.Contains(gotOut, want) {
			t.Fatalf("missing %q in output:\n%s", want, gotOut)
		}
	}
	if !strings.Contains(errOut.String(), `invalid --thinking "bogus-level"`) {
		t.Fatalf("expected invalid /thinking level error on stderr:\n%s", errOut.String())
	}
}

func TestSlashResumeSwitchesByNumberAndName(t *testing.T) {
	bin := testutil.BuildRelay(t)
	t.Setenv("TEST_KEY", "test-key")

	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "c_resume",
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok-resume"}}},
		})
	}))
	defer srv.Close()

	profDir := testutil.WriteCLITestProfile(t, srv.URL)
	workDir := t.TempDir()
	sessionsRoot := filepath.Join(workDir, ".relay", "sessions")
	alphaDir := filepath.Join(sessionsRoot, "alpha-sess")
	betaDir := filepath.Join(sessionsRoot, "beta-sess")

	for _, dir := range []string{alphaDir, betaDir} {
		var o, e bytes.Buffer
		if err := cli.RunChat(cli.ChatConfig{
			BinaryPath: bin, ProfileDir: profDir, SessionDir: dir, WorkDir: workDir,
			In: strings.NewReader("seed " + filepath.Base(dir) + "\n/quit\n"), Out: &o, ErrOut: &e,
		}); err != nil {
			t.Fatalf("seed RunChat %s failed: %v\n%s", dir, err, e.String())
		}
	}
	// Pin mtimes deterministically so beta is newest (#1) and alpha is #2.
	base := time.Now().Add(-time.Hour)
	_ = os.Chtimes(filepath.Join(alphaDir, "records"), base, base)
	_ = os.Chtimes(filepath.Join(betaDir, "records"), base.Add(time.Minute), base.Add(time.Minute))

	mu.Lock()
	bodies = nil
	mu.Unlock()

	// Switch to beta via index #1, then back to alpha by name, and test error recovery.
	in := strings.NewReader(strings.Join([]string{
		"/resume",
		"/resume 999",
		"/resume nope-does-not-exist",
		"/resume 1",
		"/status",
		"continue on beta marker-beta2",
		"/resume alpha-sess",
		"/quit",
	}, "\n") + "\n")
	var out, errOut bytes.Buffer
	err := cli.RunChat(cli.ChatConfig{
		BinaryPath: bin, ProfileDir: profDir, SessionDir: alphaDir, WorkDir: workDir,
		In: in, Out: &out, ErrOut: &errOut,
	})
	if err != nil {
		t.Fatalf("resume RunChat failed: %v\nstderr=%s", err, errOut.String())
	}
	gotOut := out.String()
	if !strings.Contains(gotOut, "[resume] switched session=beta-sess") || !strings.Contains(gotOut, "[resume] switched session=alpha-sess") {
		t.Fatalf("expected switches to beta-sess then back to alpha-sess:\nout=%s\nerr=%s", gotOut, errOut.String())
	}
	for _, wantErr := range []string{"index 999 out of range", `no session matching "nope-does-not-exist"`} {
		if !strings.Contains(errOut.String(), wantErr) {
			t.Fatalf("expected %q on stderr:\n%s", wantErr, errOut.String())
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 || !strings.Contains(bodies[0], "seed beta-sess") {
		t.Fatalf("turn after /resume 1 must run against beta-sess history, got bodies=%v", bodies)
	}
}
