//go:build !windows

package chat_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"relay/ext/chat"
	"relay/ext/store"
	"relay/tests/testutil"
)

func TestChatHerdrSplitForksAndSpawnsRightPane(t *testing.T) {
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

	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	profDir := testutil.WriteCLITestProfile(t, srv.URL)
	sessDir := filepath.Join(tmp, "sessions", "main-sess")
	forkedSessDir := filepath.Join(tmp, "sessions", "split-sess")

	logPath := filepath.Join(tmp, "herdr-calls.log")
	fakeHerdr := filepath.Join(tmp, "fake-herdr")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
if [ "$1" = "pane" ] && [ "$2" = "split" ]; then
  printf '{"result":{"pane":{"pane_id":"w9:p12"}}}\n'
fi
`, logPath)
	if err := os.WriteFile(fakeHerdr, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_BIN_PATH", fakeHerdr)

	var out, errOut bytes.Buffer
	err := chat.RunChat(chat.ChatConfig{
		BinaryPath: bin,
		ProfileDir: profDir,
		SessionDir: sessDir,
		WorkDir:    workDir,
		ToolSets:   []string{"pi"},
		In:         strings.NewReader("before split\n/split " + forkedSessDir + "\nafter split\n/quit\n"),
		Out:        &out,
		ErrOut:     &errOut,
	})
	if err != nil {
		t.Fatalf("RunChat failed: %v (err=%s)", err, errOut.String())
	}
	if !strings.Contains(out.String(), "[split] pane=w9:p12 session="+forkedSessDir) {
		t.Fatalf("expected [split] confirmation, out=%q err=%q", out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "reply-2") {
		t.Fatalf("parent session should continue uninterrupted after /split, out=%q", out.String())
	}

	callsRaw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read herdr call log: %v", err)
	}
	calls := string(callsRaw)
	if !strings.Contains(calls, "pane split --current --direction right --cwd "+workDir+" --focus") {
		t.Fatalf("unexpected herdr pane split args:\n%s", calls)
	}
	if !strings.Contains(calls, "pane run w9:p12 ") || !strings.Contains(calls, "--session") || !strings.Contains(calls, forkedSessDir) || !strings.Contains(calls, "--tool-sets") || !strings.Contains(calls, "&& exit") {
		t.Fatalf("unexpected herdr pane run args:\n%s", calls)
	}

	// Verify forked session on disk actually contains the pre-split history.
	l, err := store.Open(forkedSessDir)
	if err != nil {
		t.Fatalf("open forked session: %v", err)
	}
	entries := l.ActivePath()
	_ = l.Close()
	if len(entries) < 2 {
		t.Fatalf("expected forked session to carry pre-split entries, got %d", len(entries))
	}
}

func TestChatHerdrSplitOutsideHerdrIsRecoverable(t *testing.T) {
	bin := testutil.BuildRelay(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "c1",
			"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7},
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "still-alive"}}},
		})
	}))
	defer srv.Close()

	t.Setenv("HERDR_ENV", "")
	t.Setenv("HERDR_BIN_PATH", "")

	profDir := testutil.WriteCLITestProfile(t, srv.URL)
	var out, errOut bytes.Buffer
	err := chat.RunChat(chat.ChatConfig{
		BinaryPath: bin,
		ProfileDir: profDir,
		SessionDir: filepath.Join(t.TempDir(), "s-no-herdr"),
		In:         strings.NewReader("/split\nhello\n/quit\n"),
		Out:        &out,
		ErrOut:     &errOut,
	})
	if err != nil {
		t.Fatalf("RunChat failed: %v", err)
	}
	if !strings.Contains(errOut.String(), "[split] error:") || !strings.Contains(out.String(), "still-alive") {
		t.Fatalf("expected recoverable [split] error and continued session, out=%q err=%q", out.String(), errOut.String())
	}
}

func TestChatHerdrResumeArgvFullFlagsAndErrorNotificationAndMetadata(t *testing.T) {
	bin := testutil.BuildRelay(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"a` + strings.Repeat("错误", 50) + `"}}`))
	}))
	defer srv.Close()

	sockDir := t.TempDir()
	sockPath := filepath.Join(sockDir, "herdr.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	type rpcMsg struct {
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	var mu sync.Mutex
	var msgs []rpcMsg
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				sc := bufio.NewScanner(conn)
				if sc.Scan() {
					var m rpcMsg
					if json.Unmarshal(sc.Bytes(), &m) == nil {
						mu.Lock()
						msgs = append(msgs, m)
						mu.Unlock()
					}
					_, _ = conn.Write([]byte(`{"ok":true}` + "\n"))
				}
			}(c)
		}
	}()

	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)
	t.Setenv("HERDR_PANE_ID", "pane-99")

	profDir := testutil.WriteCLITestProfile(t, srv.URL)
	tmp := t.TempDir()
	var out, errOut bytes.Buffer
	_ = chat.RunChat(chat.ChatConfig{
		BinaryPath:           bin,
		ProfileDir:           profDir,
		SessionDir:           filepath.Join(tmp, "sess-meta"),
		WorkDir:              tmp,
		ModelSpec:            "openai/gpt-test",
		Thinking:             "high",
		ToolSets:             []string{"pi"},
		ApproveMode:          "ask",
		DaemonSocket:         "",
		CompactAtInputTokens: 12000,
		KeepLastSteps:        8,
		ToolTimeout:          90 * time.Second,
		MaxRetries:           0,
		Prompt:               "trigger",
		Out:                  &out,
		ErrOut:               &errOut,
	})

	mu.Lock()
	defer mu.Unlock()

	var sawResumeFlags, sawErrorMeta, sawNotify, sawRelease bool
	for _, m := range msgs {
		switch m.Method {
		case "pane.report_agent":
			if rawArgv, ok := m.Params["resume_argv"].([]any); ok {
				var argv []string
				for _, a := range rawArgv {
					argv = append(argv, fmt.Sprint(a))
				}
				joined := strings.Join(argv, " ")
				if strings.Contains(joined, "--thinking high") &&
					strings.Contains(joined, "--tool-sets pi") &&
					strings.Contains(joined, "--approve ask") &&
					strings.Contains(joined, "--compact-at 12000") &&
					strings.Contains(joined, "--keep-steps 8") &&
					strings.Contains(joined, "--tool-timeout 1m30s") {
					sawResumeFlags = true
				}
			}
		case "pane.report_metadata":
			if sl, ok := m.Params["state_labels"].(map[string]any); ok {
				if idleLbl, ok := sl["idle"].(string); ok && strings.HasPrefix(idleLbl, "error: ") && utf8.ValidString(idleLbl) {
					sawErrorMeta = true
				}
			}
		case "notification.show":
			if msgStr, ok := m.Params["message"].(string); ok && msgStr != "" && utf8.ValidString(msgStr) {
				sawNotify = true
			}
		case "pane.release_agent":
			sawRelease = true
		}
	}
	if !sawResumeFlags {
		t.Fatalf("resume_argv missing expected flags; msgs=%#v", msgs)
	}
	if !sawErrorMeta {
		t.Fatalf("expected pane.report_metadata error state_label with valid UTF-8; msgs=%#v", msgs)
	}
	if !sawNotify {
		t.Fatalf("expected notification.show on turn error with valid UTF-8; msgs=%#v", msgs)
	}
	if !sawRelease {
		t.Fatalf("expected pane.release_agent on exit; msgs=%#v", msgs)
	}
}

func TestChatHerdrSplitCleansUpOrphanSessionOnFailure(t *testing.T) {
	bin := testutil.BuildRelay(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "c1",
			"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7},
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok"}}},
		})
	}))
	defer srv.Close()

	tmp := t.TempDir()
	fakeHerdr := filepath.Join(tmp, "fake-herdr-fail")
	if err := os.WriteFile(fakeHerdr, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_BIN_PATH", fakeHerdr)

	profDir := testutil.WriteCLITestProfile(t, srv.URL)
	sessDir := filepath.Join(tmp, "sessions", "main")
	orphanDir := filepath.Join(tmp, "sessions", "should-not-remain")
	var out, errOut bytes.Buffer
	err := chat.RunChat(chat.ChatConfig{
		BinaryPath: bin,
		ProfileDir: profDir,
		SessionDir: sessDir,
		WorkDir:    tmp,
		In:         strings.NewReader("hi\n/split " + orphanDir + "\n/quit\n"),
		Out:        &out,
		ErrOut:     &errOut,
	})
	if err != nil {
		t.Fatalf("RunChat failed: %v", err)
	}
	if !strings.Contains(errOut.String(), "[split] error:") {
		t.Fatalf("expected [split] error, got err=%q", errOut.String())
	}
	if _, statErr := os.Stat(orphanDir); !os.IsNotExist(statErr) {
		t.Fatalf("orphan forked session dir was not cleaned up on split failure: statErr=%v", statErr)
	}
}

func TestChatHerdrSlowConsumerStillDeliversReleaseAgent(t *testing.T) {
	bin := testutil.BuildRelay(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "c1",
			"usage":   map[string]any{"prompt_tokens": 2, "completion_tokens": 1, "total_tokens": 3},
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok"}}},
		})
	}))
	defer srv.Close()

	sockPath := filepath.Join(t.TempDir(), "slow-herdr.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	var mu sync.Mutex
	var methods []string
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			// Simulate slow Herdr server (250ms per RPC, under 500ms client deadline).
			sc := bufio.NewScanner(c)
			if sc.Scan() {
				var m struct {
					Method string `json:"method"`
				}
				if json.Unmarshal(sc.Bytes(), &m) == nil {
					mu.Lock()
					methods = append(methods, m.Method)
					mu.Unlock()
				}
				time.Sleep(250 * time.Millisecond)
				_, _ = c.Write([]byte(`{"ok":true}` + "\n"))
			}
			_ = c.Close()
		}
	}()

	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)
	t.Setenv("HERDR_PANE_ID", "pane-slow")

	profDir := testutil.WriteCLITestProfile(t, srv.URL)
	var input strings.Builder
	for i := 0; i < 15; i++ {
		input.WriteString("hi\n")
	}
	input.WriteString("/quit\n")

	var out, errOut bytes.Buffer
	if err := chat.RunChat(chat.ChatConfig{
		BinaryPath: bin,
		ProfileDir: profDir,
		SessionDir: filepath.Join(t.TempDir(), "sess-slow"),
		WorkDir:    t.TempDir(),
		In:         strings.NewReader(input.String()),
		Out:        &out,
		ErrOut:     &errOut,
	}); err != nil {
		t.Fatalf("RunChat failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(methods) == 0 || methods[len(methods)-1] != "pane.release_agent" {
		t.Fatalf("expected final pane.release_agent under slow-consumer backpressure, got methods=%v", methods)
	}
}

func TestChatHerdrModelSwitchSyncsResumeArgvImmediatelyAndNegativeMaxRetries(t *testing.T) {
	bin := testutil.BuildRelay(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "c1",
			"usage":   map[string]any{"prompt_tokens": 2, "completion_tokens": 1, "total_tokens": 3},
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok"}}},
		})
	}))
	defer srv.Close()

	sockPath := filepath.Join(t.TempDir(), "model-herdr.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	type rpcMsg struct {
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	var mu sync.Mutex
	var msgs []rpcMsg
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				sc := bufio.NewScanner(conn)
				if sc.Scan() {
					var m rpcMsg
					if json.Unmarshal(sc.Bytes(), &m) == nil {
						mu.Lock()
						msgs = append(msgs, m)
						mu.Unlock()
					}
					_, _ = conn.Write([]byte(`{"ok":true}` + "\n"))
				}
			}(c)
		}
	}()

	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_SOCKET_PATH", sockPath)
	t.Setenv("HERDR_PANE_ID", "pane-model")

	profDir := testutil.WriteCLITestProfile(t, srv.URL)
	tmp := t.TempDir()
	var out, errOut bytes.Buffer
	if err := chat.RunChat(chat.ChatConfig{
		BinaryPath: bin,
		ProfileDir: profDir,
		SessionDir: filepath.Join(tmp, "sessions", "orig-sess"),
		WorkDir:    tmp,
		ModelSpec:  "openai/old-model-1",
		MaxRetries: -1,
		In:         strings.NewReader("/model openai/new-model-2\n/quit\n"),
		Out:        &out,
		ErrOut:     &errOut,
	}); err != nil {
		t.Fatalf("RunChat failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	var sawNewModelWithNewSess, sawNegRetries bool
	for _, m := range msgs {
		if m.Method != "pane.report_agent" {
			continue
		}
		rawArgv, ok := m.Params["resume_argv"].([]any)
		if !ok {
			continue
		}
		var argv []string
		for _, a := range rawArgv {
			argv = append(argv, fmt.Sprint(a))
		}
		joined := strings.Join(argv, " ")
		if strings.Contains(joined, "--max-retries -1") {
			sawNegRetries = true
		}
		sessID, _ := m.Params["agent_session_id"].(string)
		if strings.HasSuffix(sessID, "-model") {
			if strings.Contains(joined, "openai/old-model-1") {
				t.Fatalf("stale old model leaked into new -model session resume_argv: %v", argv)
			}
			if strings.Contains(joined, "--model openai/new-model-2") {
				sawNewModelWithNewSess = true
			}
		}
	}
	if !sawNegRetries {
		t.Fatalf("expected --max-retries -1 in resume_argv; msgs=%#v", msgs)
	}
	if !sawNewModelWithNewSess {
		t.Fatalf("expected immediate new-model-2 resume_argv on -model session; msgs=%#v", msgs)
	}
}
