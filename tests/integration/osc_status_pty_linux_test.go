//go:build linux

package integration_test

import (
	"bytes"
	"encoding/base64"
	"fmt"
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

func parseOSC7501States(raw string) (states []string, msgs [][]byte) {
	const prefix = "\x1b]7501;"
	rest := raw
	for {
		idx := strings.Index(rest, prefix)
		if idx == -1 {
			break
		}
		rest = rest[idx+len(prefix):]
		end := strings.Index(rest, "\x1b\\")
		if end == -1 {
			break
		}
		body := rest[:end]
		rest = rest[end+2:]
		for _, part := range strings.Split(body, ":") {
			if k, v, ok := strings.Cut(part, "="); ok {
				switch k {
				case "state":
					states = append(states, v)
				case "msg":
					if dec, err := base64.StdEncoding.DecodeString(v); err == nil {
						msgs = append(msgs, dec)
					}
				}
			}
		}
	}
	return states, msgs
}

// TestOSCStatusPTYCtrlCDuringApprovalDoesNotSwallowNextInputOrFlashWorking reproduces
// the real TTY Ctrl-C-during-approval bug: pressing Ctrl-C at [approve] must NOT
// flash a spurious "working" OSC 7501 state and must NOT swallow the next /quit line.
func TestOSCStatusPTYCtrlCDuringApprovalDoesNotSwallowNextInputOrFlashWorking(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":5}}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"t1\",\"name\":\"bash\",\"input\":{}}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"command\\\":\\\"echo SHOULD_NOT_RUN\\\"}\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":5}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer stub.Close()

	master, slave := openLinuxPTY(t)
	defer master.Close()

	cmd := exec.Command(relayBin, "chat", "--tool-sets", "pi", "--approve", "ask", "--cwd", workDir)
	cmd.Env = append(os.Environ(),
		"TERM=xterm-256color",
		"ANTHROPIC_API_KEY=test-key",
		"ANTHROPIC_BASE_URL="+stub.URL,
		"RELAY_HOME="+filepath.Join(tmp, "home"),
	)
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := cmd.Start(); err != nil {
		_ = slave.Close()
		t.Fatalf("start relay chat: %v", err)
	}
	_ = slave.Close()

	var mu sync.Mutex
	var buf bytes.Buffer
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		tmpBuf := make([]byte, 4096)
		for {
			n, err := master.Read(tmpBuf)
			if n > 0 {
				mu.Lock()
				buf.Write(tmpBuf[:n])
				mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()

	waitFor := func(substr string, timeout time.Duration) string {
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			mu.Lock()
			s := buf.String()
			mu.Unlock()
			if strings.Contains(s, substr) {
				return s
			}
			time.Sleep(20 * time.Millisecond)
		}
		mu.Lock()
		s := buf.String()
		mu.Unlock()
		t.Fatalf("timed out waiting for %q; output:\n%q", substr, s)
		return ""
	}

	waitFor("[session]", 5*time.Second)
	_, _ = io.WriteString(master, "run bash\n")
	waitFor("[approve] allow bash", 5*time.Second)

	// Send real Ctrl-C (ETX) to abort approval.
	_, _ = master.Write([]byte{0x03})
	waitFor("[aborted]", 5*time.Second)

	// Immediately send /quit — must NOT be swallowed by a leaked approval channel.
	_, _ = io.WriteString(master, "/quit\n")

	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	select {
	case err := <-waitDone:
		if err != nil {
			t.Fatalf("relay chat exited with error after Ctrl-C + /quit: %v", err)
		}
	case <-time.After(4 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("relay chat hung after Ctrl-C during approval + /quit (input swallowed)")
	}
	_ = master.Close()
	<-readDone

	mu.Lock()
	raw := buf.String()
	mu.Unlock()
	states, _ := parseOSC7501States(raw)
	for i := 0; i+1 < len(states); i++ {
		if states[i] == "blocked" && states[i+1] == "working" {
			t.Fatalf("spurious working OSC 7501 state flashed after Ctrl-C cancel of blocked approval: states=%v", states)
		}
	}
}

// TestOSCStatusPTYChineseErrorValidUTF8 verifies that long multi-byte UTF-8 error
// messages clipped for OSC 7501 msg= remain strictly valid UTF-8 after base64 decode.
func TestOSCStatusPTYChineseErrorValidUTF8(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"a`+strings.Repeat("错误", 50)+`"}}`)
	}))
	defer stub.Close()

	master, slave := openLinuxPTY(t)
	defer master.Close()

	cmd := exec.Command(relayBin, "chat", "--tool-sets", "pi", "--cwd", workDir, "-p", "trigger-err")
	cmd.Env = append(os.Environ(),
		"TERM=xterm-256color",
		"ANTHROPIC_API_KEY=test-key",
		"ANTHROPIC_BASE_URL="+stub.URL,
		"RELAY_HOME="+filepath.Join(tmp, "home"),
	)
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := cmd.Start(); err != nil {
		_ = slave.Close()
		t.Fatalf("start relay chat: %v", err)
	}
	_ = slave.Close()

	var buf bytes.Buffer
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, _ = io.Copy(&buf, master)
	}()
	_ = cmd.Wait()
	_ = master.Close()
	<-readDone

	states, msgs := parseOSC7501States(buf.String())
	if len(msgs) == 0 {
		t.Fatalf("expected OSC 7501 error msg in PTY output, states=%v raw=%q", states, buf.String())
	}
	for _, m := range msgs {
		if !utf8.Valid(m) {
			t.Fatalf("OSC 7501 msg contains invalid UTF-8 bytes: %x", m)
		}
	}
}
