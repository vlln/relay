//go:build linux

package integration_test

import (
	"bytes"
	"fmt"
	"io"
	"net"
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
	"unsafe"
)

func openLinuxPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("open /dev/ptmx: %v", err)
	}
	var unlock int32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, m.Fd(), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		_ = m.Close()
		t.Fatalf("TIOCSPTLCK: %v", errno)
	}
	var ptn uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, m.Fd(), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&ptn))); errno != 0 {
		_ = m.Close()
		t.Fatalf("TIOCGPTN: %v", errno)
	}
	s, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", ptn), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		_ = m.Close()
		t.Fatalf("open slave pts: %v", err)
	}
	return m, s
}

// TestPhiHerdrMultiWindowSameSecondBurst verifies that launching N=5 concurrent
// `relay chat --tool-sets pi` processes in the same repo at the same instant
// produces 5 distinct session dirs with zero lock collisions.
func TestPhiHerdrMultiWindowSameSecondBurst(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":3}}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"burst-ok\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer stub.Close()

	const N = 5
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, N)
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			cmd := exec.Command(relayBin, "chat", "--tool-sets", "pi", "--cwd", workDir, "-p", fmt.Sprintf("ping-%d", idx))
			cmd.Env = append(os.Environ(),
				"ANTHROPIC_API_KEY=test-key",
				"ANTHROPIC_BASE_URL="+stub.URL,
				"RELAY_HOME="+filepath.Join(tmp, "home"),
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				errs[idx] = fmt.Errorf("worker %d failed: %v (out=%s)", idx, err, string(out))
			} else if !strings.Contains(string(out), "burst-ok") {
				errs[idx] = fmt.Errorf("worker %d missing burst-ok: %s", idx, string(out))
			}
		}(i)
	}
	close(start)
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(workDir, ".relay", "sessions"))
	if err != nil {
		t.Fatalf("read sessions dir: %v", err)
	}
	if len(entries) != N {
		t.Fatalf("expected %d distinct session dirs, got %d", N, len(entries))
	}
}

// TestPhiRealPTYHerdrApprovalRaceOSC7501AndErrorSurvival runs `relay chat --tool-sets pi --approve ask`
// in a real Linux PTY with a slow (250ms) Herdr Unix socket server, verifying:
// 1. Instant "y\n" on [approve] is NOT misrouted as [steered] or denied.
// 2. Raw PTY bytes emit OSC 7501 idle/working/blocked/done/error/clear without RELAY_OSC_STATUS=1.
// 3. Streamed text before tool call does not glue onto [call:bash].
// 4. Interactive TTY survives HTTP 400 error, redraws prompt, and completes a follow-up turn.
func TestPhiRealPTYHerdrApprovalRaceOSC7501AndErrorSurvival(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Slow Herdr Unix socket server (250ms delay) to maximize the approval race window.
	sockDir, err := os.MkdirTemp("", "hp")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)
	sockPath := filepath.Join(sockDir, "s")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var buf [2048]byte
				_, _ = c.Read(buf[:])
				time.Sleep(250 * time.Millisecond)
				_, _ = c.Write([]byte("{}\n"))
			}(conn)
		}
	}()

	var step atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		switch n {
		case 1:
			// Stream text WITHOUT trailing newline + bash tool call.
			w.Header().Set("Content-Type", "text/event-stream")
			fl := w.(http.Flusher)
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":5}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Checking...\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_1\",\"name\":\"bash\",\"input\":{}}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"command\\\":\\\"echo HERDR_PTY_OK\\\"}\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":8}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
		case 2:
			w.Header().Set("Content-Type", "text/event-stream")
			fl := w.(http.Flusher)
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m2\",\"usage\":{\"input_tokens\":5}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"TURN1_DONE\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
		case 3:
			// Non-retryable HTTP 400 error.
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"simulated 400"}}`))
		default:
			w.Header().Set("Content-Type", "text/event-stream")
			fl := w.(http.Flusher)
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m4\",\"usage\":{\"input_tokens\":5}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"SURVIVED_400\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
		}
	}))
	defer stub.Close()

	master, slave := openLinuxPTY(t)
	defer master.Close()

	cmd := exec.Command(relayBin, "chat", "--tool-sets", "pi", "--approve", "ask", "--cwd", workDir)
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	cmd.Env = append(os.Environ(),
		"TERM=xterm-256color",
		"ANTHROPIC_API_KEY=test-key",
		"ANTHROPIC_BASE_URL="+stub.URL,
		"RELAY_HOME="+filepath.Join(tmp, "home"),
		"HERDR_SOCKET_PATH="+sockPath,
		"HERDR_PANE_ID=pane-pty",
	)
	if err := cmd.Start(); err != nil {
		_ = slave.Close()
		t.Fatalf("start relay in pty: %v", err)
	}
	_ = slave.Close()

	var rawMu sync.Mutex
	var rawBuf bytes.Buffer
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 4096)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				rawMu.Lock()
				rawBuf.Write(buf[:n])
				rawMu.Unlock()
			}
			if err != nil {
				if err != io.EOF {
					// Linux PTY returns EIO when slave closes.
				}
				return
			}
		}
	}()

	waitFor := func(substr string, timeout time.Duration) {
		t.Helper()
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			rawMu.Lock()
			s := rawBuf.String()
			rawMu.Unlock()
			if strings.Contains(s, substr) {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		rawMu.Lock()
		s := rawBuf.String()
		rawMu.Unlock()
		t.Fatalf("timeout waiting for %q in PTY output:\n%q", substr, s)
	}

	waitFor("[main@root]", 5*time.Second)
	_, _ = io.WriteString(master, "run bash\n")
	// Immediately send "y\n" the moment [approve] appears (while slow Herdr socket is still pending).
	waitFor("[approve] allow bash", 5*time.Second)
	_, _ = io.WriteString(master, "y\n")
	waitFor("TURN1_DONE", 5*time.Second)

	// Trigger HTTP 400 error and verify TTY stays alive & redraws prompt.
	_, _ = io.WriteString(master, "trigger 400\n")
	waitFor("state=error:app=relay", 5*time.Second)
	// Wait briefly for prompt redraw then send follow-up turn.
	time.Sleep(100 * time.Millisecond)
	_, _ = io.WriteString(master, "after error\n")
	waitFor("SURVIVED_400", 5*time.Second)

	_, _ = io.WriteString(master, "/quit\n")
	if err := cmd.Wait(); err != nil {
		t.Fatalf("relay chat exited with error: %v", err)
	}
	<-readDone

	rawMu.Lock()
	all := rawBuf.String()
	rawMu.Unlock()

	if strings.Contains(all, "[steered]") || strings.Contains(all, "denied by user") {
		t.Fatalf("approval race regression detected in PTY output:\n%q", all)
	}
	if !strings.Contains(all, "HERDR_PTY_OK") {
		t.Fatalf("expected bash tool output HERDR_PTY_OK in PTY:\n%q", all)
	}
	if strings.Contains(all, "Checking...[call:bash]") {
		t.Fatalf("streamed text glued to [call:bash] without newline:\n%q", all)
	}
	for _, osc := range []string{
		"\x1b]7501;state=idle:app=relay\x1b\\",
		"\x1b]7501;state=working:app=relay\x1b\\",
		"\x1b]7501;state=blocked:app=relay:kind=permission",
		"\x1b]7501;state=done:app=relay\x1b\\",
		"\x1b]7501;state=error:app=relay",
		"\x1b]7501;state=clear:app=relay\x1b\\",
	} {
		if !strings.Contains(all, osc) {
			t.Fatalf("missing OSC 7501 sequence %q in PTY output:\n%q", osc, all)
		}
	}
}
