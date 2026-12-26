package relay_acp_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"relay/tests/testutil"
)

// TestACPMultiSessionNoHeadOfLineBlocking verifies that a noisy, long-running
// tool turn on Session A does not head-of-line block lightweight prompt turns
// on Session B within the same relay-acp server process.
func TestACPMultiSessionNoHeadOfLineBlocking(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		bodyStr := string(bodyBytes)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)

		if strings.Contains(bodyStr, "SLOW_NOISY_A") && !strings.Contains(bodyStr, "DONE_A") {
			cmdJSON := `{"command":"for i in $(seq 1 80); do echo NOISE_LINE_$i XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX; done; sleep 0.6; echo DONE_A"}`
			partial, _ := json.Marshal(cmdJSON)
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"ma1\",\"usage\":{\"input_tokens\":5}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_a1\",\"name\":\"bash\",\"input\":{}}}\n\n")
			fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":%s}}\n\n", string(partial))
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":8}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
			return
		}

		reply := "pong_B"
		if strings.Contains(bodyStr, "DONE_A") {
			reply = "finished_A"
		}
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m_ok\",\"usage\":{\"input_tokens\":5}}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", reply)
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer stub.Close()

	sessionsDir := filepath.Join(tmp, "acp-hol-sessions")
	cmd := exec.Command(relayBin, "acp", "--tool-sets", "pi", "--sessions-dir", sessionsDir, "--auto-approve")
	cmd.Env = append(os.Environ(),
		"ANTHROPIC_API_KEY=test-key",
		"ANTHROPIC_BASE_URL="+stub.URL,
		"RELAY_HOME="+filepath.Join(tmp, "home"),
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}()

	var writeMu sync.Mutex
	sendReq := func(id int, method string, params any) {
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		writeMu.Lock()
		_, err := stdin.Write(append(b, '\n'))
		writeMu.Unlock()
		if err != nil {
			t.Fatalf("write %s: %v", method, err)
		}
	}

	var respMu sync.Mutex
	waiters := make(map[int]chan map[string]any)
	registerWaiter := func(id int) chan map[string]any {
		ch := make(chan map[string]any, 1)
		respMu.Lock()
		waiters[id] = ch
		respMu.Unlock()
		return ch
	}

	aNoisyStarted := make(chan struct{}, 1)
	var aStartOnce sync.Once
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			raw := sc.Text()
			if strings.Contains(raw, "NOISE_LINE_") {
				aStartOnce.Do(func() { aNoisyStarted <- struct{}{} })
			}
			var msg map[string]any
			if json.Unmarshal([]byte(raw), &msg) != nil {
				continue
			}
			if idF, ok := msg["id"].(float64); ok {
				id := int(idF)
				respMu.Lock()
				ch, exists := waiters[id]
				delete(waiters, id)
				respMu.Unlock()
				if exists {
					ch <- msg
				}
			}
		}
	}()

	callSync := func(id int, method string, params any) map[string]any {
		ch := registerWaiter(id)
		sendReq(id, method, params)
		select {
		case msg := <-ch:
			return msg
		case <-time.After(10 * time.Second):
			t.Fatalf("timeout waiting for %s (id=%d)", method, id)
			return nil
		}
	}

	callSync(1, "initialize", map[string]any{"protocolVersion": 1})
	resA := callSync(2, "session/new", map[string]any{"cwd": workDir})
	sessA, _ := resA["result"].(map[string]any)["sessionId"].(string)
	resB := callSync(3, "session/new", map[string]any{"cwd": workDir})
	sessB, _ := resB["result"].(map[string]any)["sessionId"].(string)

	// Start slow, noisy tool turn on Session A.
	chA := registerWaiter(10)
	sendReq(10, "session/prompt", map[string]any{
		"sessionId": sessA,
		"prompt":    []map[string]any{{"type": "text", "text": "SLOW_NOISY_A"}},
	})

	select {
	case <-aNoisyStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Session A noisy bash output")
	}

	// While Session A is still running its 600ms sleep + noisy output, run 3 fast turns on Session B.
	var maxBLatency time.Duration
	for i := 0; i < 3; i++ {
		t0 := time.Now()
		respB := callSync(20+i, "session/prompt", map[string]any{
			"sessionId": sessB,
			"prompt":    []map[string]any{{"type": "text", "text": fmt.Sprintf("PING_B_%d", i)}},
		})
		dur := time.Since(t0)
		if dur > maxBLatency {
			maxBLatency = dur
		}
		if respB["error"] != nil {
			t.Fatalf("Session B turn %d failed: %v", i, respB)
		}
	}
	bFinishedAt := time.Now()

	// Session A must NOT have finished before all 3 Session B turns completed.
	select {
	case msgA := <-chA:
		aFinishedAt := time.Now()
		if aFinishedAt.Sub(bFinishedAt) < 10*time.Millisecond && maxBLatency > 400*time.Millisecond {
			t.Fatalf("Session B appeared head-of-line blocked by Session A (maxBLatency=%v, msgA=%v)", maxBLatency, msgA)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Session A to finish")
	}
	if maxBLatency > 350*time.Millisecond {
		t.Fatalf("Session B turn latency too high during Session A load: max=%v (want <= 350ms)", maxBLatency)
	}
	t.Logf("ACP isolation OK: 3 Session B turns completed while Session A ran noisy bash (max Session B latency=%v)", maxBLatency)
}
