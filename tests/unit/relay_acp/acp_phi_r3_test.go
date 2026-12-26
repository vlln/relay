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
	"relay/tests/testutil"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestPhiR3ACPConcurrentTwoSessionCancelIsolation launches two concurrent sessions in one
// `relay acp` server, starts overlapping tool turns on both, and sends `session/cancel` ONLY
// for session A. Verifies session A cancels promptly while session B completes cleanly with
// zero cross-session cancellation or stream contamination.
func TestPhiR3ACPConcurrentTwoSessionCancelIsolation(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s := string(body)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)

		if strings.Contains(s, "PROMPT_SESSION_A") && !strings.Contains(s, "tool_result") {
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"ma1\",\"usage\":{\"input_tokens\":5}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_a\",\"name\":\"bash\",\"input\":{}}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"command\\\":\\\"echo A_STARTED; sleep 20\\\"}\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":8}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
			return
		}
		if strings.Contains(s, "PROMPT_SESSION_B") && !strings.Contains(s, "tool_result") {
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"mb1\",\"usage\":{\"input_tokens\":5}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_b\",\"name\":\"bash\",\"input\":{}}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"command\\\":\\\"sleep 0.35; echo SESS_B_TOOL_OK\\\"}\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":8}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
			return
		}
		reply := "SESSION_B_FINAL_OK"
		if strings.Contains(s, "PROMPT_SESSION_A") {
			reply = "SESSION_A_UNEXPECTED_FINAL"
		}
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m_fin\",\"usage\":{\"input_tokens\":8}}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", reply)
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer stub.Close()

	sessionsDir := filepath.Join(tmp, "acp-concurrent-cancel")
	cmd := exec.Command(relayBin, "acp", "--tool-sets", "pi", "--sessions-dir", sessionsDir, "--auto-approve")
	cmd.Env = append(os.Environ(),
		"ANTHROPIC_API_KEY=test-key",
		"ANTHROPIC_BASE_URL="+stub.URL,
		"RELAY_HOME="+filepath.Join(tmp, "home"),
	)
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var writeMu sync.Mutex
	send := func(v any) {
		b, _ := json.Marshal(v)
		writeMu.Lock()
		_, _ = stdin.Write(append(b, '\n'))
		writeMu.Unlock()
	}

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	readSync := func(wantID float64) map[string]any {
		for sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) != nil {
				continue
			}
			if id, ok := m["id"].(float64); ok && id == wantID {
				return m
			}
		}
		t.Fatalf("EOF waiting for id %v", wantID)
		return nil
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	readSync(1)

	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": workDir}})
	sessA := readSync(2)["result"].(map[string]any)["sessionId"].(string)

	send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/new", "params": map[string]any{"cwd": workDir}})
	sessB := readSync(3)["result"].(map[string]any)["sessionId"].(string)

	// Fire both prompts concurrently
	send(map[string]any{"jsonrpc": "2.0", "id": 10, "method": "session/prompt", "params": map[string]any{
		"sessionId": sessA,
		"prompt":    []any{map[string]any{"type": "text", "text": "PROMPT_SESSION_A"}},
	}})
	send(map[string]any{"jsonrpc": "2.0", "id": 11, "method": "session/prompt", "params": map[string]any{
		"sessionId": sessB,
		"prompt":    []any{map[string]any{"type": "text", "text": "PROMPT_SESSION_B"}},
	}})

	var respA, respB map[string]any
	var canceledA bool
	var sessBText strings.Builder
	var crossBleed string
	deadline := time.Now().Add(8 * time.Second)

	for (respA == nil || respB == nil) && time.Now().Before(deadline) {
		if !sc.Scan() {
			break
		}
		raw := sc.Text()
		var m map[string]any
		if json.Unmarshal([]byte(raw), &m) != nil {
			continue
		}
		if m["method"] == "session/update" {
			p, _ := m["params"].(map[string]any)
			sid, _ := p["sessionId"].(string)
			if sid == sessA && strings.Contains(raw, "A_STARTED") && !canceledA {
				canceledA = true
				send(map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": sessA}})
			}
			if sid == sessA && strings.Contains(raw, "SESS_B_TOOL_OK") {
				crossBleed = "session B tool output bled into session A updates"
			}
			if sid == sessB {
				if strings.Contains(raw, "A_STARTED") {
					crossBleed = "session A tool output bled into session B updates"
				}
				sessBText.WriteString(raw)
				sessBText.WriteByte('\n')
			}
			continue
		}
		if id, ok := m["id"].(float64); ok {
			if id == 10 {
				respA = m
			} else if id == 11 {
				respB = m
			}
		}
	}

	_ = stdin.Close()
	_ = cmd.Wait()

	if crossBleed != "" {
		t.Fatalf("cross-session stream bleed: %s", crossBleed)
	}
	if respA == nil || respB == nil {
		t.Fatalf("timed out waiting for both responses: respA=%v respB=%v", respA, respB)
	}
	resA, _ := respA["result"].(map[string]any)
	resB, _ := respB["result"].(map[string]any)
	if resA["stopReason"] != "cancelled" {
		t.Fatalf("expected session A stopReason=cancelled, got %v", respA)
	}
	if resB["stopReason"] != "end_turn" {
		t.Fatalf("expected session B stopReason=end_turn (unharmed by A cancel), got %v", respB)
	}
	if !strings.Contains(sessBText.String(), "SESSION_B_FINAL_OK") || !strings.Contains(sessBText.String(), "SESS_B_TOOL_OK") {
		t.Fatalf("session B missing expected tool/final output: %s", sessBText.String())
	}
}
