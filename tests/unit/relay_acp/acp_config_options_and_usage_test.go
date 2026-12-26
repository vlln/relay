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
	"relay/tests/testutil"
	"strings"
	"sync"
	"testing"
)

func TestACPConfigOptionsModesUsageAndClose(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	workDir := t.TempDir()
	sessionsDir := t.TempDir()
	relayHome := t.TempDir()

	var mu sync.Mutex
	var seenModels []string
	var seenEfforts []string
	var seenTurns []int

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		msgs, _ := req["messages"].([]any)
		userCount := 0
		for _, raw := range msgs {
			m, _ := raw.(map[string]any)
			if m["role"] == "user" {
				userCount++
			}
		}
		model, _ := req["model"].(string)
		effort, _ := req["reasoning_effort"].(string)
		mu.Lock()
		seenModels = append(seenModels, model)
		seenEfforts = append(seenEfforts, effort)
		seenTurns = append(seenTurns, userCount)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		c1, _ := json.Marshal(map[string]any{
			"id": "chatcmpl-cfg", "object": "chat.completion.chunk", "model": model,
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{"role": "assistant", "content": fmt.Sprintf("ok:%d:%s:%s", userCount, model, effort)}}},
		})
		c2, _ := json.Marshal(map[string]any{
			"id": "chatcmpl-cfg", "object": "chat.completion.chunk", "model": model,
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 35, "completion_tokens": 12, "total_tokens": 47},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", c1, c2)
		fl.Flush()
	}))
	defer stub.Close()

	cmd := exec.Command(relayBin, "acp",
		"-model", "openai/gpt-4o",
		"-sessions-dir", sessionsDir,
		"-tool-sets", "fs,shell",
	)
	cmd.Dir = workDir
	cmd.Env = append(os.Environ(),
		"OPENAI_API_KEY=test-key",
		"OPENAI_BASE_URL="+stub.URL+"/v1",
		"RELAY_HOME="+relayHome,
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
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}()

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	send := func(msg map[string]any) {
		t.Helper()
		b, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := stdin.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
	}

	var updates []map[string]any
	readResp := func(expectID int) map[string]any {
		t.Helper()
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Fatalf("bad json: %v (%s)", err, sc.Text())
			}
			if method, _ := m["method"].(string); method == "session/update" {
				if p, ok := m["params"].(map[string]any); ok {
					if u, ok := p["update"].(map[string]any); ok {
						updates = append(updates, u)
					}
				}
				continue
			}
			if idVal, ok := m["id"].(float64); ok && int(idVal) == expectID {
				return m
			}
		}
		t.Fatalf("EOF waiting for response id=%d", expectID)
		return nil
	}

	// 1. initialize -> sessionCapabilities.close advertised
	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}})
	initResp := readResp(1)
	initRes := initResp["result"].(map[string]any)
	caps := initRes["agentCapabilities"].(map[string]any)
	sessCaps, _ := caps["sessionCapabilities"].(map[string]any)
	if _, ok := sessCaps["close"]; !ok {
		t.Fatalf("expected agentCapabilities.sessionCapabilities.close, got %+v", caps)
	}

	// 2. session/new -> modes + configOptions (mode, model, thought_level)
	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": workDir, "mcpServers": []any{}}})
	newResp := readResp(2)
	newRes := newResp["result"].(map[string]any)
	sessID := newRes["sessionId"].(string)
	modes := newRes["modes"].(map[string]any)
	if modes["currentModeId"] != "ask" {
		t.Fatalf("expected initial mode 'ask', got %+v", modes)
	}
	cfgOpts := newRes["configOptions"].([]any)
	cats := make(map[string]string)
	for _, raw := range cfgOpts {
		o := raw.(map[string]any)
		cats[o["category"].(string)] = o["currentValue"].(string)
	}
	if cats["mode"] != "ask" || cats["thought_level"] != "off" || cats["model"] != "openai/gpt-4o" {
		t.Fatalf("unexpected initial configOptions categories: %+v", cats)
	}

	// 3. Turn 1 -> verify usage_update emitted
	updates = nil
	send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{
		"sessionId": sessID,
		"prompt":    []map[string]any{{"type": "text", "text": "hello turn 1"}},
	}})
	p1 := readResp(3)
	if p1["error"] != nil {
		t.Fatalf("turn 1 error: %+v", p1["error"])
	}
	sawUsage := false
	for _, u := range updates {
		if u["sessionUpdate"] == "usage_update" {
			used, _ := u["used"].(float64)
			size, _ := u["size"].(float64)
			if used == 47 && size == 200000 {
				sawUsage = true
			}
		}
	}
	if !sawUsage {
		t.Fatalf("expected usage_update(used=47, size=200000), got updates=%+v", updates)
	}

	// 4. session/set_mode -> auto
	updates = nil
	send(map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/set_mode", "params": map[string]any{"sessionId": sessID, "modeId": "auto"}})
	mResp := readResp(4)
	if mResp["error"] != nil {
		t.Fatalf("session/set_mode error: %+v", mResp["error"])
	}

	// 5. session/set_config_option -> thought_level=high, then model=openai/gpt-4o-mini
	send(map[string]any{"jsonrpc": "2.0", "id": 5, "method": "session/set_config_option", "params": map[string]any{
		"sessionId": sessID, "configId": "thought_level", "value": "high",
	}})
	tResp := readResp(5)
	if tResp["error"] != nil {
		t.Fatalf("set thought_level error: %+v", tResp["error"])
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 6, "method": "session/set_config_option", "params": map[string]any{
		"sessionId": sessID, "configId": "model", "value": "openai/gpt-4o-mini",
	}})
	modResp := readResp(6)
	if modResp["error"] != nil {
		t.Fatalf("set model error: %+v", modResp["error"])
	}

	// 6. Turn 2 -> verify model=gpt-4o-mini, reasoning_effort=high, AND Turn 1 history preserved (2 user turns)
	updates = nil
	send(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "session/prompt", "params": map[string]any{
		"sessionId": sessID,
		"prompt":    []map[string]any{{"type": "text", "text": "hello turn 2"}},
	}})
	p2 := readResp(7)
	if p2["error"] != nil {
		t.Fatalf("turn 2 error: %+v", p2["error"])
	}
	var replyText strings.Builder
	for _, u := range updates {
		if u["sessionUpdate"] == "agent_message_chunk" {
			if c, ok := u["content"].(map[string]any); ok {
				if txt, ok := c["text"].(string); ok {
					replyText.WriteString(txt)
				}
			}
		}
	}
	if !strings.Contains(replyText.String(), "ok:2:gpt-4o-mini:high") {
		t.Fatalf("expected switched model+effort with preserved history, got reply=%q", replyText.String())
	}

	// 7. session/close -> removes session, subsequent prompt fails with -32602
	send(map[string]any{"jsonrpc": "2.0", "id": 8, "method": "session/close", "params": map[string]any{"sessionId": sessID}})
	cResp := readResp(8)
	if cResp["error"] != nil {
		t.Fatalf("session/close error: %+v", cResp["error"])
	}
	send(map[string]any{"jsonrpc": "2.0", "id": 9, "method": "session/prompt", "params": map[string]any{
		"sessionId": sessID,
		"prompt":    []map[string]any{{"type": "text", "text": "after close"}},
	}})
	afterClose := readResp(9)
	if afterClose["error"] == nil {
		t.Fatalf("expected error prompting closed session, got %+v", afterClose)
	}
}
