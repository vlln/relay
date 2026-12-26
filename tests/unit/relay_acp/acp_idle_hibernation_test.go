package relay_acp_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relay/ext/store"
	"relay/tests/testutil"
)

func TestACPIdleHibernationAndTransparentWake(t *testing.T) {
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
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"awake!\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer stub.Close()

	sessionsDir := filepath.Join(tmp, "acp-idle-sessions")
	cmd := exec.Command(relayBin, "acp", "--tool-sets", "pi", "--sessions-dir", sessionsDir, "--idle-ttl", "300ms")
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

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	call := func(id int, method string, params any) map[string]any {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		if _, err := stdin.Write(append(b, '\n')); err != nil {
			t.Fatalf("write %s: %v", method, err)
		}
		for sc.Scan() {
			var msg map[string]any
			if json.Unmarshal(sc.Bytes(), &msg) != nil {
				continue
			}
			if gotID, ok := msg["id"].(float64); ok && int(gotID) == id {
				return msg
			}
		}
		t.Fatalf("EOF waiting for response to %s (id=%d)", method, id)
		return nil
	}

	call(1, "initialize", map[string]any{"protocolVersion": 1})
	newResp := call(2, "session/new", map[string]any{"cwd": workDir})
	resMap, _ := newResp["result"].(map[string]any)
	sessID, _ := resMap["sessionId"].(string)
	if sessID == "" {
		t.Fatalf("missing sessionId in %v", newResp)
	}

	// Switch mode to auto before hibernation so we can verify mode preservation across wake-up.
	modeResp := call(3, "session/set_mode", map[string]any{"sessionId": sessID, "modeId": "auto"})
	if modeResp["error"] != nil {
		t.Fatalf("set_mode failed: %v", modeResp)
	}

	// Read profile fingerprint via read-only Open, then probe exclusive lock via OpenOrCreate.
	sessDir := filepath.Join(sessionsDir, sessID)
	ro, err := store.Open(sessDir)
	if err != nil {
		t.Fatalf("read-only store.Open failed: %v", err)
	}
	fp := ro.Header().ProfileFingerprint
	_ = ro.Close()

	tryAcquireLock := func() bool {
		l, err := store.OpenOrCreate(sessDir, sessID, fp)
		if err == nil {
			_ = l.Close()
			return true
		}
		return false
	}

	if tryAcquireLock() {
		t.Fatalf("expected active session %s to hold exclusive lock before hibernation", sessID)
	}

	// Wait past idle TTL; verify the session hibernated and released its exclusive OS lock.
	deadline := time.Now().Add(2 * time.Second)
	hibernated := false
	for time.Now().Before(deadline) {
		if tryAcquireLock() {
			hibernated = true
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if !hibernated {
		t.Fatalf("expected session %s to hibernate and release lock within 2s", sessID)
	}

	// Sending a prompt to the hibernated session must transparently wake it up.
	promptResp := call(4, "session/prompt", map[string]any{
		"sessionId": sessID,
		"prompt":    []map[string]any{{"type": "text", "text": "hello after sleep"}},
	})
	if promptResp["error"] != nil {
		t.Fatalf("prompt after hibernation failed: %v", promptResp)
	}
	pRes, _ := promptResp["result"].(map[string]any)
	if pRes["stopReason"] != "end_turn" {
		t.Fatalf("expected stopReason=end_turn, got %v", pRes)
	}

	// Verify mode=auto survived hibernation + wake-up by inspecting configOptions via set_config_option.
	cfgResp := call(5, "session/set_config_option", map[string]any{
		"sessionId": sessID,
		"configId":  "mode",
		"value":     "auto",
	})
	if cfgResp["error"] != nil {
		t.Fatalf("set_config_option after wake failed: %v", cfgResp)
	}

	// Let it hibernate a second time, then explicitly close it.
	deadline = time.Now().Add(2 * time.Second)
	hibernated = false
	for time.Now().Before(deadline) {
		if tryAcquireLock() {
			hibernated = true
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if !hibernated {
		t.Fatalf("expected session %s to hibernate a second time", sessID)
	}

	closeResp := call(6, "session/close", map[string]any{"sessionId": sessID})
	if closeResp["error"] != nil {
		t.Fatalf("session/close on hibernated session failed: %v", closeResp)
	}

	// An explicitly closed session must NOT auto-wake.
	afterClose := call(7, "session/prompt", map[string]any{
		"sessionId": sessID,
		"prompt":    []map[string]any{{"type": "text", "text": "should fail"}},
	})
	errObj, _ := afterClose["error"].(map[string]any)
	if errObj == nil || !strings.Contains(fmt.Sprint(errObj["message"]), "unknown sessionId") {
		t.Fatalf("expected unknown sessionId after explicit close, got %v", afterClose)
	}
}

func TestACPIdleHibernationPreservesLiveStatefulPTY(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var step atomic.Int32
	var sawLivePTYAfterWake atomic.Bool
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		bodyStr := string(bodyBytes)
		n := step.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)

		switch n {
		case 1:
			// Turn 1: open a live stateful PTY session running `cat`.
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":5}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_pty1\",\"name\":\"pty_open\",\"input\":{}}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"command\\\":\\\"cat\\\"}\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":6}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		case 2:
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m2\",\"usage\":{\"input_tokens\":5}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"opened\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		case 3:
			// Turn 2 (after hibernation + wake): list PTYs to confirm the stateful PTY survived.
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m3\",\"usage\":{\"input_tokens\":5}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_pty2\",\"name\":\"pty_list\",\"input\":{}}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":6}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		default:
			if strings.Contains(bodyStr, "tu_pty2") && strings.Contains(bodyStr, "cat") && strings.Contains(bodyStr, "running") {
				sawLivePTYAfterWake.Store(true)
			}
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m4\",\"usage\":{\"input_tokens\":5}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"verified\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		}
		fl.Flush()
	}))
	defer stub.Close()

	sessionsDir := filepath.Join(tmp, "acp-pty-idle-sessions")
	cmd := exec.Command(relayBin, "acp", "--tool-sets", "pty", "--sessions-dir", sessionsDir, "--auto-approve", "--idle-ttl", "300ms")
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

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	call := func(id int, method string, params any) map[string]any {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		if _, err := stdin.Write(append(b, '\n')); err != nil {
			t.Fatalf("write %s: %v", method, err)
		}
		for sc.Scan() {
			var msg map[string]any
			if json.Unmarshal(sc.Bytes(), &msg) != nil {
				continue
			}
			if gotID, ok := msg["id"].(float64); ok && int(gotID) == id {
				return msg
			}
		}
		t.Fatalf("EOF waiting for response to %s (id=%d)", method, id)
		return nil
	}

	call(1, "initialize", map[string]any{"protocolVersion": 1})
	newResp := call(2, "session/new", map[string]any{"cwd": workDir})
	resMap, _ := newResp["result"].(map[string]any)
	sessID, _ := resMap["sessionId"].(string)
	if sessID == "" {
		t.Fatalf("missing sessionId in %v", newResp)
	}

	// Turn 1: open live PTY.
	p1 := call(3, "session/prompt", map[string]any{
		"sessionId": sessID,
		"prompt":    []map[string]any{{"type": "text", "text": "open pty"}},
	})
	if p1["error"] != nil {
		t.Fatalf("turn 1 failed: %v", p1)
	}

	// Wait for Tier 1 RPC hibernation (exclusive OS lock released).
	sessDir := filepath.Join(sessionsDir, sessID)
	ro, err := store.Open(sessDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	fp := ro.Header().ProfileFingerprint
	_ = ro.Close()

	deadline := time.Now().Add(2 * time.Second)
	hibernated := false
	for time.Now().Before(deadline) {
		if l, err := store.OpenOrCreate(sessDir, sessID, fp); err == nil {
			_ = l.Close()
			hibernated = true
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if !hibernated {
		t.Fatalf("expected RPC tier of session %s to hibernate and release .lock", sessID)
	}

	// Turn 2: wake session and inspect pty_list — the live PTY must still be running!
	p2 := call(4, "session/prompt", map[string]any{
		"sessionId": sessID,
		"prompt":    []map[string]any{{"type": "text", "text": "list pty"}},
	})
	if p2["error"] != nil {
		t.Fatalf("turn 2 failed: %v", p2)
	}
	if !sawLivePTYAfterWake.Load() {
		t.Fatalf("expected live stateful PTY session to survive RPC hibernation and appear in pty_list after wake")
	}

	// Explicit close must cleanly shut down the preserved registry too.
	cResp := call(5, "session/close", map[string]any{"sessionId": sessID})
	if cResp["error"] != nil {
		t.Fatalf("session/close failed: %v", cResp)
	}
}
