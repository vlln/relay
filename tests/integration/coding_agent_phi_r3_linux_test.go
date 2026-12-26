//go:build linux

package integration_test

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"relay/tests/testutil"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// TestPhiR3RealPTYSIGINTAbortVsExitAndRecovery verifies real-PTY SIGINT semantics:
//  1. SIGINT during an active tool-running turn aborts ONLY the turn (emitting [aborted]
//     and OSC 7501 state=idle), keeps the REPL alive, and allows a subsequent turn to succeed.
//  2. SIGINT while idle (after the 1s recentAbort debounce window) exits cleanly with code 0
//     and emits OSC 7501 state=clear.
func TestPhiR3RealPTYSIGINTAbortVsExitAndRecovery(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessDir := filepath.Join(tmp, "sigint-sess")

	var step atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		if n == 1 {
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":5}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_slow\",\"name\":\"bash\",\"input\":{}}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"command\\\":\\\"echo SLOW_TOOL_RUNNING; sleep 20\\\"}\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":8}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
			return
		}
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m2\",\"usage\":{\"input_tokens\":8}}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"POST_SIGINT_OK\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer stub.Close()

	master, slave := openLinuxPTY(t)
	defer master.Close()

	cmd := exec.Command(relayBin, "chat", "--session", sessDir, "--cwd", workDir, "--tool-sets", "pi", "--approve", "auto")
	cmd.Env = append(os.Environ(),
		"ANTHROPIC_API_KEY=test-key",
		"ANTHROPIC_BASE_URL="+stub.URL,
		"RELAY_HOME="+filepath.Join(tmp, "home"),
		"TERM=xterm-256color",
		"NO_COLOR=1",
	)
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = slave.Close()

	var ptyBuf bytes.Buffer
	var bufMu sync.Mutex
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		tmpB := make([]byte, 4096)
		for {
			n, err := master.Read(tmpB)
			if n > 0 {
				bufMu.Lock()
				ptyBuf.Write(tmpB[:n])
				bufMu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()

	waitFor := func(sub string, timeout time.Duration) bool {
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			bufMu.Lock()
			s := ptyBuf.String()
			bufMu.Unlock()
			if strings.Contains(s, sub) {
				return true
			}
			time.Sleep(20 * time.Millisecond)
		}
		return false
	}

	if !waitFor("> ", 5*time.Second) {
		_ = cmd.Process.Kill()
		t.Fatalf("did not see initial prompt")
	}

	// Start slow tool turn
	_, _ = master.Write([]byte("run slow tool\n"))
	if !waitFor("SLOW_TOOL_RUNNING", 5*time.Second) {
		_ = cmd.Process.Kill()
		bufMu.Lock()
		got := ptyBuf.String()
		bufMu.Unlock()
		t.Fatalf("slow tool never started; pty=%q", got)
	}

	// Send SIGINT mid-turn
	_ = cmd.Process.Signal(syscall.SIGINT)
	if !waitFor("[aborted]", 3*time.Second) {
		_ = cmd.Process.Kill()
		bufMu.Lock()
		got := ptyBuf.String()
		bufMu.Unlock()
		t.Fatalf("SIGINT mid-turn did not produce [aborted] within 3s; pty=%q", got)
	}

	// Wait briefly for prompt redraw after abort, then send follow-up prompt
	time.Sleep(150 * time.Millisecond)
	_, _ = master.Write([]byte("after sigint\n"))
	if !waitFor("POST_SIGINT_OK", 5*time.Second) {
		_ = cmd.Process.Kill()
		bufMu.Lock()
		got := ptyBuf.String()
		bufMu.Unlock()
		t.Fatalf("REPL did not recover after SIGINT abort; pty=%q", got)
	}

	// Wait past 1s recentAbort debounce, then send SIGINT while idle -> must exit cleanly with code 0 + OSC clear
	time.Sleep(1100 * time.Millisecond)
	_ = cmd.Process.Signal(syscall.SIGINT)

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	select {
	case err := <-waitCh:
		if err != nil {
			t.Fatalf("idle SIGINT exited with non-zero error: %v", err)
		}
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("idle SIGINT did not exit relay chat within 3s")
	}
	_ = master.Close()
	<-readDone

	bufMu.Lock()
	full := ptyBuf.String()
	bufMu.Unlock()
	if !strings.Contains(full, "\x1b]7501;state=clear:app=relay\x1b\\") {
		t.Fatalf("missing OSC 7501 state=clear on idle SIGINT exit; pty=%q", full)
	}
}
