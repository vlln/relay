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
	"sync/atomic"
	"testing"
	"time"

	"relay/tests/testutil"
)

// TestACPDefaultBundledMCPBridge verifies that `relay acp` without --mcp-bin uses
// its own embedded `relay-mcp` applet via `_ext` (with argument prefix support for
// both --list-tools and live calls), without consulting PATH for relay-mcp or
// requiring the binary to be named "relay".
func TestACPDefaultBundledMCPBridge(t *testing.T) {
	testutil.SkipIfWindowsNoShell(t, "decoy relay-mcp is a POSIX shell script")
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()

	customRelay := filepath.Join(tmp, "my-custom-agent")
	data, err := os.ReadFile(relayBin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(customRelay, data, 0o755); err != nil {
		t.Fatal(err)
	}

	decoyDir := filepath.Join(tmp, "path-bin")
	_ = os.MkdirAll(decoyDir, 0o755)
	marker := filepath.Join(tmp, "decoy-mcp-ran")
	script := fmt.Sprintf("#!/bin/sh\ntouch %q\nexit 1\n", marker)
	if err := os.WriteFile(filepath.Join(decoyDir, "relay-mcp"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}, "serverInfo": map[string]any{"name": "m", "version": "1"}}})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"tools": []map[string]any{
				{"name": "bundled_mcp_tool", "description": "via embedded bridge", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}},
			}}})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"content": []map[string]any{{"type": "text", "text": "bundled_mcp_ok"}}, "isError": false}})
		}
	}))
	defer mcpSrv.Close()

	var sawTool atomic.Bool
	llmStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, tl := range body.Tools {
			if tl.Name == "bundled_mcp_tool" {
				sawTool.Store(true)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":10}}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"mcp_ok\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer llmStub.Close()

	profDir := filepath.Join(tmp, "prof")
	_ = os.MkdirAll(profDir, 0o755)
	manifest := fmt.Sprintf(`{
  "version": 3, "name": "acp-bundled-mcp",
  "provider": {"protocol":"anthropic","base_url":%q,"api_key_env":"K","model":"m"},
  "options": {"max_tokens": 256},
  "tools": []
}`, llmStub.URL)
	_ = os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(manifest), 0o644)

	c := exec.Command(customRelay, "acp", "--profile", profDir, "--sessions-dir", filepath.Join(tmp, "sessions"), "--auto-approve")
	c.Env = []string{
		"HOME=" + filepath.Join(tmp, "home"),
		"PATH=" + decoyDir,
		"K=x",
	}
	in, _ := c.StdinPipe()
	out, _ := c.StdoutPipe()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = in.Close()
		_ = c.Process.Kill()
		_ = c.Wait()
	}()

	// Ensure overall test doesn't hang on broken pipe reads.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-time.After(30 * time.Second):
			_ = c.Process.Kill()
		case <-done:
		}
	}()

	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = in.Write(append(b, '\n'))
	}
	readMsg := func() map[string]any {
		if !sc.Scan() {
			t.Fatalf("relay acp closed stdout unexpectedly")
		}
		var m map[string]any
		_ = json.Unmarshal(sc.Bytes(), &m)
		return m
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	_ = readMsg()
	send(map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "session/new",
		"params": map[string]any{
			"cwd":        tmp,
			"mcpServers": []map[string]any{{"name": "dyn", "url": mcpSrv.URL}},
		},
	})
	res2, ok := readMsg()["result"].(map[string]any)
	if !ok || res2["sessionId"] == nil {
		t.Fatalf("session/new failed")
	}
	sessID := res2["sessionId"].(string)

	send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "hi"}}}})
	for {
		m := readMsg()
		if id, ok := m["id"].(float64); ok && int(id) == 3 {
			break
		}
	}
	if !sawTool.Load() {
		t.Fatalf("LLM request did not receive bundled_mcp_tool via embedded relay-mcp bridge")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("decoy relay-mcp on PATH was executed instead of embedded bridge")
	}
}
