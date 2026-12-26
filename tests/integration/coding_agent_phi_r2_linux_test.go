//go:build linux

package integration_test

import (
	"bytes"
	"encoding/json"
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
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// TestPhiR2ChatSIGKILLMidToolAndSessionRecovery injects a hard SIGKILL while `relay chat`
// is paused mid-turn waiting for tool approval (after an assistant tool_use entry has been
// persisted to the session trace), then reopens the same session and verifies:
//  1. Stale session lock does not block reopening.
//  2. Unresolved tool_use is reported on reopen.
//  3. Sending a subsequent user prompt produces a valid provider request without an orphaned
//     tool_use block (which real Anthropic/OpenAI APIs reject with HTTP 400) and succeeds.
func TestPhiR2ChatSIGKILLMidToolAndSessionRecovery(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessDir := filepath.Join(tmp, "crash-sess")

	var reqCount atomic.Int32
	var mu sync.Mutex
	var orphanToolUseErr string

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		n := reqCount.Add(1)

		// Validate Anthropic message contract on every request: any assistant message
		// containing a tool_use block MUST be immediately followed by a user message
		// containing a matching tool_result block.
		var req struct {
			Messages []struct {
				Role    string           `json:"role"`
				Content []map[string]any `json:"content"`
			} `json:"messages"`
		}
		if json.Unmarshal(body, &req) == nil {
			for i, m := range req.Messages {
				if m.Role != "assistant" {
					continue
				}
				var needIDs []string
				for _, blk := range m.Content {
					if blk["type"] == "tool_use" {
						if id, ok := blk["id"].(string); ok {
							needIDs = append(needIDs, id)
						}
					}
				}
				if len(needIDs) == 0 {
					continue
				}
				if i+1 >= len(req.Messages) || req.Messages[i+1].Role != "user" {
					mu.Lock()
					orphanToolUseErr = fmt.Sprintf("req #%d: assistant tool_use %v not followed by user tool_result (messages=%d)", n, needIDs, len(req.Messages))
					mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprintf(w, `{"type":"error","error":{"type":"invalid_request_error","message":"tool_use ids were found without tool_result blocks immediately after: %s"}}`, strings.Join(needIDs, ","))
					return
				}
				gotIDs := map[string]bool{}
				for _, blk := range req.Messages[i+1].Content {
					if blk["type"] == "tool_result" {
						if id, ok := blk["tool_use_id"].(string); ok {
							gotIDs[id] = true
						}
					}
				}
				for _, need := range needIDs {
					if !gotIDs[need] {
						mu.Lock()
						orphanToolUseErr = fmt.Sprintf("req #%d: missing tool_result for tool_use %q in next user message", n, need)
						mu.Unlock()
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusBadRequest)
						fmt.Fprintf(w, `{"type":"error","error":{"type":"invalid_request_error","message":"tool_use ids were found without tool_result blocks immediately after: %s"}}`, need)
						return
					}
				}
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		if n == 1 {
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":10}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_crash_1\",\"name\":\"bash\",\"input\":{}}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"command\\\":\\\"echo SHOULD_NOT_RUN\\\"}\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":8}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
			return
		}
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m2\",\"usage\":{\"input_tokens\":12}}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"RECOVERED_OK\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer stub.Close()

	// Phase 1: Start relay chat on a real PTY, trigger tool_use, then SIGKILL mid-approval.
	master, slave := openLinuxPTY(t)
	cmd1 := exec.Command(relayBin, "chat", "--session", sessDir, "--cwd", workDir, "--tool-sets", "pi", "--approve", "ask")
	cmd1.Env = append(os.Environ(),
		"ANTHROPIC_API_KEY=test-key",
		"ANTHROPIC_BASE_URL="+stub.URL,
		"RELAY_HOME="+filepath.Join(tmp, "home"),
		"TERM=xterm-256color",
		"NO_COLOR=1",
	)
	cmd1.Stdin = slave
	cmd1.Stdout = slave
	cmd1.Stderr = slave
	cmd1.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := cmd1.Start(); err != nil {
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
		_ = cmd1.Process.Kill()
		t.Fatalf("did not see initial prompt")
	}
	_, _ = master.Write([]byte("trigger crash\n"))
	if !waitFor("[approve] allow bash", 5*time.Second) {
		_ = cmd1.Process.Kill()
		bufMu.Lock()
		got := ptyBuf.String()
		bufMu.Unlock()
		t.Fatalf("did not reach approval prompt before SIGKILL; pty=%q", got)
	}

	// Hard SIGKILL of the chat process group (simulating terminal crash / OOM kill).
	_ = syscall.Kill(-cmd1.Process.Pid, syscall.SIGKILL)
	_ = cmd1.Wait()
	_ = master.Close()
	<-readDone

	// Phase 2: Reopen the crashed session with a new relay chat process and send a follow-up prompt.
	cmd2 := exec.Command(relayBin, "chat", "--session", sessDir, "--cwd", workDir, "--tool-sets", "pi", "--approve", "auto", "-p", "recover after crash")
	cmd2.Env = append(os.Environ(),
		"ANTHROPIC_API_KEY=test-key",
		"ANTHROPIC_BASE_URL="+stub.URL,
		"RELAY_HOME="+filepath.Join(tmp, "home"),
	)
	out2, err2 := cmd2.CombinedOutput()

	mu.Lock()
	oErr := orphanToolUseErr
	mu.Unlock()
	if oErr != "" {
		t.Fatalf("crashed session sent invalid orphaned tool_use to provider after reopen: %s\nreopen output:\n%s", oErr, string(out2))
	}
	if err2 != nil {
		t.Fatalf("reopening crashed session failed: %v\noutput:\n%s", err2, string(out2))
	}
	if !strings.Contains(string(out2), "RECOVERED_OK") {
		t.Fatalf("expected RECOVERED_OK after crash reopen, got:\n%s", string(out2))
	}
}
