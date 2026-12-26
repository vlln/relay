//go:build darwin || linux

package integration_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"relay/tests/testutil"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

func TestChatRealPTYUTF8Backspace(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	bodies := make(chan []byte, 8)
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies <- b
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "c1",
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 1, "total_tokens": 11},
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok"}}},
		})
	}))
	defer stub.Close()

	profDir := testutil.WriteCLITestProfile(t, stub.URL)
	sessDir := filepath.Join(tmp, "session")

	master, slave := openUTF8TestPTY(t)
	defer master.Close()
	defer slave.Close()

	// Simulate a macOS PTY starting in its default canonical, byte-oriented (-iutf8) mode.
	setPTYIUTF8(t, slave, false)
	origTermios := getPTYTermios(t, slave)

	cmd := exec.Command(relayBin, "chat", "--profile", profDir, "--session", sessDir, "--cwd", workDir)
	cmd.Env = append(os.Environ(),
		"HOME="+filepath.Join(tmp, "home"),
		"RELAY_HOME="+filepath.Join(tmp, "home", ".relay"),
		"TEST_KEY=dummy",
		"TERM=xterm-256color",
		"NO_COLOR=1",
	)
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	// Inherit the test process's session so child exit does not trigger a PTY hangup,
	// allowing us to verify termios restoration on the slave after /quit.
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	var outMu sync.Mutex
	var ptyOut strings.Builder
	copyDone := make(chan struct{})
	go func() {
		defer close(copyDone)
		buf := make([]byte, 4096)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				outMu.Lock()
				ptyOut.Write(buf[:n])
				outMu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()

	waitOutput := func(substr string, timeout time.Duration) bool {
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			outMu.Lock()
			s := ptyOut.String()
			outMu.Unlock()
			if strings.Contains(s, substr) {
				return true
			}
			time.Sleep(50 * time.Millisecond)
		}
		return false
	}

	cleanup := func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = slave.Close() // close all slave handles so master.Read observes EOF
		_ = master.Close()
		<-copyDone
	}
	defer cleanup()

	if !waitOutput("type /help for commands", 15*time.Second) {
		outMu.Lock()
		got := ptyOut.String()
		outMu.Unlock()
		t.Fatalf("chat did not reach interactive prompt, output:\n%s", got)
	}
	// Raw-mode line editor must take over line editing (ICANON and ECHO off).
	if tio := getPTYTermios(t, slave); tio.Lflag&(syscall.ICANON|syscall.ECHO) != 0 {
		t.Fatalf("expected relay chat to disable ICANON/ECHO for raw line editor, Lflag=%#x", tio.Lflag)
	}

	// Type "中文测试" and press Backspace twice to remove "测试", leaving "中文".
	if _, err := master.Write([]byte("中文测试")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, err := master.Write([]byte{0x7f, 0x7f}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, err := master.Write([]byte{'\r'}); err != nil {
		t.Fatal(err)
	}

	var reqBody []byte
	select {
	case reqBody = <-bodies:
	case <-time.After(15 * time.Second):
		t.Fatalf("timed out waiting for model request; pty output:\n%s", func() string {
			outMu.Lock()
			defer outMu.Unlock()
			return ptyOut.String()
		}())
	}

	userText := lastUserText(t, reqBody)
	if userText != "中文" || !utf8.ValidString(userText) {
		t.Fatalf("expected exact UTF-8 prompt %q, got %q (hex %x)", "中文", userText, userText)
	}

	// Graceful /quit must restore the terminal's original -iutf8 flag.
	if _, err := master.Write([]byte("/quit\r")); err != nil {
		t.Fatal(err)
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	select {
	case <-waitCh:
	case <-time.After(10 * time.Second):
		t.Fatalf("relay chat did not exit after /quit")
	}
	after := getPTYTermios(t, slave)
	if after.Iflag != origTermios.Iflag || after.Lflag != origTermios.Lflag {
		t.Fatalf("expected termios restored after chat exit: got Iflag=%#x Lflag=%#x, want Iflag=%#x Lflag=%#x",
			after.Iflag, after.Lflag, origTermios.Iflag, origTermios.Lflag)
	}
}

func lastUserText(t *testing.T, reqBody []byte) string {
	t.Helper()
	var payload struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(reqBody, &payload); err != nil {
		t.Fatalf("decode request body: %v (body=%s)", err, reqBody)
	}
	for i := len(payload.Messages) - 1; i >= 0; i-- {
		m := payload.Messages[i]
		if m.Role != "user" {
			continue
		}
		var s string
		if err := json.Unmarshal(m.Content, &s); err == nil {
			return s
		}
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(m.Content, &blocks); err == nil {
			var sb strings.Builder
			for _, b := range blocks {
				sb.WriteString(b.Text)
			}
			return sb.String()
		}
	}
	t.Fatalf("no user message in request body: %s", reqBody)
	return ""
}
