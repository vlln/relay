package boundary_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relay/internal/runtime"
	"relay/internal/trace"
)

func TestRelayMCPStreamableHTTPJSONAndSSE(t *testing.T) {
	tmp := t.TempDir()
	mcpBin := filepath.Join(tmp, "relay-mcp")
	if out, err := exec.Command("go", "build", "-o", mcpBin, "../../ext/relay-mcp").CombinedOutput(); err != nil {
		t.Fatalf("build relay-mcp: %v\n%s", err, string(out))
	}

	var sawSessionHeader atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if r.Header.Get("Mcp-Session-Id") == "http-sess-42" {
			sawSessionHeader.Store(true)
		}
		switch req.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", "http-sess-42")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}, "serverInfo": map[string]any{"name": "http-mcp", "version": "1"}},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"tools": []map[string]any{
					{"name": "remote_ping", "description": "Remote HTTP tool", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"msg": map[string]any{"type": "string"}}}},
				}},
			})
		case "tools/call":
			// Return Streamable HTTP SSE response!
			w.Header().Set("Content-Type", "text/event-stream")
			args, _ := req.Params["arguments"].(map[string]any)
			msg, _ := args["msg"].(string)
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"content": []map[string]any{{"type": "text", "text": "pong:" + msg}}, "isError": false},
			})
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", string(payload))
		}
	}))
	defer srv.Close()

	// 1. --list-tools over Streamable HTTP
	listOut, err := exec.Command(mcpBin, "--url", srv.URL, "--header", "Authorization: Bearer secret-tok", "--list-tools").Output()
	if err != nil {
		t.Fatalf("relay-mcp --url --list-tools failed: %v", err)
	}
	var decls []map[string]any
	if err := json.Unmarshal(listOut, &decls); err != nil || len(decls) != 1 || decls[0]["name"] != "remote_ping" {
		t.Fatalf("unexpected http --list-tools output: %s", string(listOut))
	}

	// 2. Execute SSE tool call via Layer 1 Registry
	reg := runtime.NewRegistry()
	defer reg.Close()
	reg.RegisterExternal("", runtime.ExternalToolConfig{
		Name:      "remote",
		Command:   mcpBin,
		Args:      []string{"--url", srv.URL, "--header", "Authorization: Bearer secret-tok"},
		TimeoutMs: 5000,
		Tools:     []string{"remote_ping"},
	})
	res, ab := reg.Execute(context.Background(), []trace.Block{{
		Type: trace.BlockToolUse, ID: "h1", Name: "remote_ping", Input: map[string]any{"msg": "hello_http"},
	}}, nil, nil)
	if ab || len(res) != 1 || res[0].IsError || res[0].Content != "pong:hello_http" {
		t.Fatalf("http mcp call failed: ab=%v res=%#v", ab, res)
	}
	if !sawSessionHeader.Load() {
		t.Fatalf("expected Mcp-Session-Id header to be propagated on subsequent HTTP MCP requests")
	}
}

func TestRelayACPSessionLoadFSDelegationAndMCPServers(t *testing.T) {
	tmp := t.TempDir()
	relayBin := filepath.Join(tmp, "relay")
	mcpBin := filepath.Join(tmp, "relay-mcp")
	acpBin := filepath.Join(tmp, "relay-acp")
	for _, b := range [][2]string{{relayBin, "../../cmd/relay"}, {mcpBin, "../../ext/relay-mcp"}, {acpBin, "../../ext/relay-acp"}} {
		if out, err := exec.Command("go", "build", "-o", b[0], b[1]).CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", b[1], err, string(out))
		}
	}

	// HTTP MCP server passed via ACP session/new mcpServers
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
				{"name": "ide_ping", "description": "ping", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}},
			}}})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"content": []map[string]any{{"type": "text", "text": "from_acp_mcp"}}, "isError": false}})
		}
	}))
	defer mcpSrv.Close()

	var step atomic.Int32
	llmStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		switch n {
		case 1:
			// Emit read_file + write_file + ide_ping in one batch to verify FS delegation + MCP server attachment.
			fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":10}}}\n\n")
			fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"c_r\",\"name\":\"read_file\",\"input\":{}}}\n\n")
			fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"virtual.txt\\\"}\"}}\n\n")
			fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"c_w\",\"name\":\"write_file\",\"input\":{}}}\n\n")
			fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"out.txt\\\",\\\"content\\\":\\\"ide_written\\\"}\"}}\n\n")
			fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n")
			fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":2,\"content_block\":{\"type\":\"tool_use\",\"id\":\"c_m\",\"name\":\"ide_ping\",\"input\":{}}}\n\n")
			fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":2,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{}\"}}\n\n")
			fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":2}\n\n")
			fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":10}}\n\n")
			fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
		default:
			fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m%d\",\"usage\":{\"input_tokens\":10}}}\n\n", n)
			fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"reply-%d\"}}\n\n", n)
			fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n")
			fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
		}
	}))
	defer llmStub.Close()

	profDir := filepath.Join(tmp, "prof")
	_ = os.MkdirAll(profDir, 0o755)
	manifest := fmt.Sprintf(`{
  "version": 3, "name": "acp-full",
  "provider": {"protocol":"anthropic","base_url":%q,"api_key_env":"K","model":"m"},
  "options": {"max_tokens": 512},
  "tools": [
    {"name":"read_file","description":"read","parameters":{"type":"object","properties":{"path":{"type":"string"}}}},
    {"name":"write_file","description":"write","parameters":{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}}}},
    {"name":"ide_ping","description":"mcp","parameters":{"type":"object","properties":{}}}
  ]
}`, llmStub.URL)
	_ = os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(manifest), 0o644)

	sessionsDir := filepath.Join(tmp, "sessions")
	workDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(workDir, 0o755)

	startACP := func() (*exec.Cmd, *bufio.Scanner, func(any)) {
		c := exec.Command(acpBin, "--relay", relayBin, "--mcp-bin", mcpBin, "--profile", profDir, "--sessions-dir", sessionsDir, "--auto-approve")
		c.Env = append(os.Environ(), "K=x")
		in, _ := c.StdinPipe()
		out, _ := c.StdoutPipe()
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		send := func(v any) {
			if v == nil {
				_ = in.Close()
				return
			}
			b, _ := json.Marshal(v)
			_, _ = in.Write(append(b, '\n'))
		}
		return c, sc, send
	}

	readMsg := func(sc *bufio.Scanner) map[string]any {
		if !sc.Scan() {
			t.Fatalf("relay-acp closed stdout unexpectedly")
		}
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("bad JSON: %v", err)
		}
		return m
	}

	// Instance 1: FS delegation + mcpServers attachment
	cmd1, sc1, send1 := startACP()
	send1(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": 1,
			"clientCapabilities": map[string]any{
				"fs": map[string]any{"readTextFile": true, "writeTextFile": true},
			},
		},
	})
	init1 := readMsg(sc1)
	if !init1["result"].(map[string]any)["agentCapabilities"].(map[string]any)["loadSession"].(bool) {
		t.Fatalf("expected loadSession=true capability")
	}

	send1(map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "session/new",
		"params": map[string]any{
			"cwd":        workDir,
			"mcpServers": []map[string]any{{"name": "ide-mcp", "url": mcpSrv.URL}},
		},
	})
	sessID := readMsg(sc1)["result"].(map[string]any)["sessionId"].(string)

	send1(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "session/prompt",
		"params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "do fs and mcp"}}},
	})
	sawFSRead, sawFSWrite, sawMCPResult := false, false, false
	for {
		m := readMsg(sc1)
		switch m["method"] {
		case "fs/read_text_file":
			sawFSRead = true
			send1(map[string]any{"jsonrpc": "2.0", "id": m["id"], "result": map[string]any{"content": "FROM_IDE_BUFFER"}})
		case "fs/write_text_file":
			sawFSWrite = true
			send1(map[string]any{"jsonrpc": "2.0", "id": m["id"], "result": map[string]any{}})
		case "session/update":
			raw, _ := json.Marshal(m)
			if strings.Contains(string(raw), "from_acp_mcp") {
				sawMCPResult = true
			}
		default:
			if id, ok := m["id"].(float64); ok && int(id) == 3 {
				goto doneTurn1
			}
		}
	}
doneTurn1:
	send1(nil)
	_ = cmd1.Wait()
	if !sawFSRead || !sawFSWrite || !sawMCPResult {
		t.Fatalf("expected fsRead=%v fsWrite=%v mcpResult=%v", sawFSRead, sawFSWrite, sawMCPResult)
	}

	// Instance 2: brand-new relay-acp process calls session/load -> must replay history and continue!
	cmd2, sc2, send2 := startACP()
	defer func() { send2(nil); _ = cmd2.Wait() }()
	send2(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	_ = readMsg(sc2)

	send2(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/load", "params": map[string]any{"sessionId": sessID, "cwd": workDir}})
	replayedUser, replayedAgent, replayedTool := false, false, false
	for {
		m := readMsg(sc2)
		if m["method"] == "session/update" {
			u := m["params"].(map[string]any)["update"].(map[string]any)
			switch u["sessionUpdate"] {
			case "user_message_chunk":
				replayedUser = true
			case "agent_message_chunk":
				replayedAgent = true
			case "tool_call_update":
				replayedTool = true
			}
			continue
		}
		if id, ok := m["id"].(float64); ok && int(id) == 2 {
			if m["error"] != nil {
				t.Fatalf("session/load failed: %#v", m)
			}
			break
		}
	}
	if !replayedUser || !replayedAgent || !replayedTool {
		t.Fatalf("session/load missed history replay: user=%v agent=%v tool=%v", replayedUser, replayedAgent, replayedTool)
	}

	// Continue conversation on loaded session
	send2(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "session/prompt",
		"params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "continue"}}},
	})
	for {
		m := readMsg(sc2)
		if id, ok := m["id"].(float64); ok && int(id) == 3 {
			if m["result"].(map[string]any)["stopReason"] != "end_turn" {
				t.Fatalf("unexpected stopReason after session/load: %#v", m)
			}
			break
		}
	}
}

func TestLongSessionAutoCompactionClosure(t *testing.T) {
	tmp := t.TempDir()
	relayBin := filepath.Join(tmp, "relay")
	compactBin := filepath.Join(tmp, "relay-compact")
	if out, err := exec.Command("go", "build", "-o", relayBin, "../../cmd/relay").CombinedOutput(); err != nil {
		t.Fatalf("build relay: %v\n%s", err, string(out))
	}
	if out, err := exec.Command("go", "build", "-o", compactBin, "../../ext/relay-compact").CombinedOutput(); err != nil {
		t.Fatalf("build relay-compact: %v\n%s", err, string(out))
	}

	var mu sync.Mutex
	var seenMsgCounts []int
	var sawCompactionSummary bool
	var reqNum int

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		rawBody, _ := json.Marshal(body.Messages)

		mu.Lock()
		reqNum++
		n := reqNum
		seenMsgCounts = append(seenMsgCounts, len(body.Messages))
		if strings.Contains(string(rawBody), "AUTO_COMPACTED_SUMMARY") {
			sawCompactionSummary = true
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		// On turn 3, emit a tool_use with high tokens (relay-compact MUST skip compacting on tool_use action!).
		if n == 3 {
			fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m%d\",\"usage\":{\"input_tokens\":60}}}\n\n", n)
			fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tc_3\",\"name\":\"echo\",\"input\":{}}}\n\n")
			fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{}\"}}\n\n")
			fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":20}}\n\n")
			fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
			return
		}
		inTok := 10 * n
		fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m%d\",\"usage\":{\"input_tokens\":%d}}}\n\n", n, inTok)
		fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ans-%d\"}}\n\n", n)
		fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":10}}\n\n")
		fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer stub.Close()

	profDir := filepath.Join(tmp, "prof")
	_ = os.MkdirAll(profDir, 0o755)
	manifest := fmt.Sprintf(`{
  "version": 3, "name": "compact-e2e",
  "provider": {"protocol":"anthropic","base_url":%q,"api_key_env":"K","model":"m"},
  "options": {"max_tokens": 512},
  "tools": [{"name":"echo","description":"echo","parameters":{"type":"object","properties":{}}}]
}`, stub.URL)
	_ = os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(manifest), 0o644)

	sessDir := filepath.Join(tmp, "sess")
	rpcCmd := exec.Command(relayBin, "rpc", "--profile", profDir, "--session", sessDir)
	rpcCmd.Env = append(os.Environ(), "K=x")
	rpcIn, _ := rpcCmd.StdinPipe()
	rpcOut, _ := rpcCmd.StdoutPipe()
	if err := rpcCmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rpcIn.Close(); _ = rpcCmd.Wait() }()

	// Spawn real ext/relay-compact operator watching egress frames!
	compCmd := exec.Command(compactBin, "--threshold", "50", "--summary", "AUTO_COMPACTED_SUMMARY")
	compIn, _ := compCmd.StdinPipe()
	compOut, _ := compCmd.StdoutPipe()
	if err := compCmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = compIn.Close(); _ = compCmd.Wait() }()

	var rpcInMu sync.Mutex
	sendRPC := func(frame map[string]any) {
		b, _ := json.Marshal(frame)
		rpcInMu.Lock()
		_, _ = rpcIn.Write(append(b, '\n'))
		rpcInMu.Unlock()
	}

	// Forward relay-compact emitted append(kind="compaction") frames back into relay rpc!
	compactionsSent := atomic.Int32{}
	go func() {
		sc := bufio.NewScanner(compOut)
		for sc.Scan() {
			var frame map[string]any
			if json.Unmarshal(sc.Bytes(), &frame) == nil {
				compactionsSent.Add(1)
				sendRPC(frame)
			}
		}
	}()

	sc := bufio.NewScanner(rpcOut)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	// Wait ready
	for sc.Scan() {
		var ev map[string]any
		if json.Unmarshal(sc.Bytes(), &ev) == nil && ev["type"] == "ready" {
			break
		}
	}

	runTurn := func(prompt string) {
		sendRPC(map[string]any{"type": "append", "source": "user", "content": prompt})
		for {
			sendRPC(map[string]any{"type": "run"})
			for sc.Scan() {
				raw := sc.Bytes()
				_, _ = compIn.Write(append(append([]byte(nil), raw...), '\n'))
				var ev map[string]any
				if json.Unmarshal(raw, &ev) != nil {
					continue
				}
				if ev["type"] == "turn_end" {
					if ev["status"] == "awaiting_tool" {
						sendRPC(map[string]any{
							"type": "append", "source": "tool",
							"content": []map[string]any{{"type": "tool_result", "tool_use_id": "tc_3", "content": "echo_ok", "is_error": false}},
						})
						break
					}
					return
				}
			}
		}
	}

	for i := 1; i <= 6; i++ {
		runTurn(fmt.Sprintf("turn-%d", i))
	}

	if compactionsSent.Load() == 0 {
		t.Fatalf("expected ext/relay-compact to emit at least one compaction frame")
	}
	mu.Lock()
	sawSummary := sawCompactionSummary
	counts := append([]int(nil), seenMsgCounts...)
	mu.Unlock()
	if !sawSummary {
		t.Fatalf("subsequent LLM requests never received compacted summary; msg counts=%v", counts)
	}
}

func TestRelayACPReentryLoadAndCompactedReplay(t *testing.T) {
	tmp := t.TempDir()
	relayBin := filepath.Join(tmp, "relay")
	acpBin := filepath.Join(tmp, "relay-acp")
	for _, b := range [][2]string{{relayBin, "../../cmd/relay"}, {acpBin, "../../ext/relay-acp"}} {
		if out, err := exec.Command("go", "build", "-o", b[0], b[1]).CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", b[1], err, string(out))
		}
	}

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":10}}}\n\n")
		fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n")
		fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n")
		fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer stub.Close()

	profDir := filepath.Join(tmp, "prof")
	_ = os.MkdirAll(profDir, 0o755)
	manifest := fmt.Sprintf(`{
  "version": 3, "name": "acp-reentry",
  "provider": {"protocol":"anthropic","base_url":%q,"api_key_env":"K","model":"m"},
  "options": {"max_tokens": 256}
}`, stub.URL)
	_ = os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(manifest), 0o644)

	sessionsDir := filepath.Join(tmp, "sessions")
	c := exec.Command(acpBin, "--relay", relayBin, "--profile", profDir, "--sessions-dir", sessionsDir, "--auto-approve")
	c.Env = append(os.Environ(), "K=x")
	in, _ := c.StdinPipe()
	out, _ := c.StdoutPipe()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close(); _ = c.Wait() }()
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = in.Write(append(b, '\n'))
	}
	readMsg := func() map[string]any {
		if !sc.Scan() {
			t.Fatalf("relay-acp closed stdout unexpectedly")
		}
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("bad json: %v", err)
		}
		return m
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	_ = readMsg()

	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": tmp}})
	sessID := readMsg()["result"].(map[string]any)["sessionId"].(string)

	// Run one turn so events.jsonl exists and is actively locked by this relay-acp process.
	send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "OLD_SECRET_BEFORE_COMPACT"}}}})
	for {
		m := readMsg()
		if id, ok := m["id"].(float64); ok && int(id) == 3 {
			break
		}
	}

	// Bug 1 counterexample: calling session/load on the SAME already-open sessionId must NOT fail with .lock conflict.
	send(map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/load", "params": map[string]any{"sessionId": sessID, "cwd": tmp}})
	for {
		m := readMsg()
		if m["method"] == "session/update" {
			continue
		}
		if id, ok := m["id"].(float64); ok && int(id) == 4 {
			if m["error"] != nil {
				t.Fatalf("Bug 1 reproduced: re-entrant session/load failed (likely .lock conflict): %#v", m)
			}
			break
		}
	}

	// Now close process 1, append a stale ephemeral observation + compaction cut directly to events.jsonl,
	// then reload in a fresh process to verify Bug 3 (compaction cut + ephemeral filtering).
	_ = in.Close()
	_ = c.Wait()

	eventsPath := filepath.Join(sessionsDir, sessID, "events.jsonl")
	log, err := trace.Open(eventsPath)
	if err != nil {
		t.Fatalf("open trace: %v", err)
	}
	keptEntries, err := log.Append(
		trace.Entry{
			Type:      trace.TypeObservation,
			Source:    trace.SourceUser,
			Ephemeral: trace.BoolPtr(true),
			Content:   []trace.Block{{Type: trace.BlockText, Text: "STALE_EPHEMERAL_NOISE"}},
		},
		trace.Entry{
			Type:    trace.TypeObservation,
			Source:  trace.SourceUser,
			Content: []trace.Block{{Type: trace.BlockText, Text: "KEPT_USER_MSG"}},
		},
		trace.Entry{
			Type:       trace.TypeAction,
			StopReason: "end_turn",
			Content:    []trace.Block{{Type: trace.BlockText, Text: "KEPT_AGENT_MSG"}},
		},
	)
	if err != nil {
		t.Fatalf("append entries: %v", err)
	}
	// Compact everything before STALE_EPHEMERAL_NOISE (so OLD_SECRET_BEFORE_COMPACT is cut,
	// and STALE_EPHEMERAL_NOISE is before KEPT_AGENT_MSG so it must also be omitted).
	if _, err := log.Append(trace.Entry{
		Type:        trace.TypeCompaction,
		Summary:     "COMPACT_SUMMARY_MARKER",
		FirstKeptID: keptEntries[0].ID,
	}); err != nil {
		t.Fatalf("append compaction: %v", err)
	}

	c2 := exec.Command(acpBin, "--relay", relayBin, "--profile", profDir, "--sessions-dir", sessionsDir, "--auto-approve")
	c2.Env = append(os.Environ(), "K=x")
	in2, _ := c2.StdinPipe()
	out2, _ := c2.StdoutPipe()
	if err := c2.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in2.Close(); _ = c2.Wait() }()
	sc2 := bufio.NewScanner(out2)
	sc2.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	send2 := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = in2.Write(append(b, '\n'))
	}
	readMsg2 := func() map[string]any {
		if !sc2.Scan() {
			t.Fatalf("relay-acp #2 closed stdout unexpectedly")
		}
		var m map[string]any
		_ = json.Unmarshal(sc2.Bytes(), &m)
		return m
	}

	send2(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	_ = readMsg2()
	send2(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/load", "params": map[string]any{"sessionId": sessID, "cwd": tmp}})

	var replayed []string
	for {
		m := readMsg2()
		if m["method"] == "session/update" {
			raw, _ := json.Marshal(m)
			replayed = append(replayed, string(raw))
			continue
		}
		if id, ok := m["id"].(float64); ok && int(id) == 2 {
			if m["error"] != nil {
				t.Fatalf("session/load #2 failed: %#v", m)
			}
			break
		}
	}
	joined := strings.Join(replayed, "\n")
	if strings.Contains(joined, "OLD_SECRET_BEFORE_COMPACT") {
		t.Fatalf("Bug 3 reproduced: session/load replayed pre-compaction entry:\n%s", joined)
	}
	if strings.Contains(joined, "STALE_EPHEMERAL_NOISE") {
		t.Fatalf("Bug 3 reproduced: session/load replayed stale ephemeral observation:\n%s", joined)
	}
	if !strings.Contains(joined, "COMPACT_SUMMARY_MARKER") || !strings.Contains(joined, "KEPT_USER_MSG") || !strings.Contains(joined, "KEPT_AGENT_MSG") {
		t.Fatalf("session/load missing expected compacted summary or kept messages:\n%s", joined)
	}
}

func TestRelayACPDynamicMCPToolsDeclaredToLLM(t *testing.T) {
	tmp := t.TempDir()
	relayBin := filepath.Join(tmp, "relay")
	mcpBin := filepath.Join(tmp, "relay-mcp")
	acpBin := filepath.Join(tmp, "relay-acp")
	for _, b := range [][2]string{{relayBin, "../../cmd/relay"}, {mcpBin, "../../ext/relay-mcp"}, {acpBin, "../../ext/relay-acp"}} {
		if out, err := exec.Command("go", "build", "-o", b[0], b[1]).CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", b[1], err, string(out))
		}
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
				{"name": "dynamic_ide_tool", "description": "Injected by ACP mcpServers", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}}},
			}}})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"content": []map[string]any{{"type": "text", "text": "dyn_ok"}}, "isError": false}})
		}
	}))
	defer mcpSrv.Close()

	var sawDynamicTool atomic.Bool
	llmStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, tl := range body.Tools {
			if tl.Name == "dynamic_ide_tool" {
				sawDynamicTool.Store(true)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":10}}}\n\n")
		fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"done\"}}\n\n")
		fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n")
		fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer llmStub.Close()

	// Base manifest intentionally does NOT pre-declare dynamic_ide_tool!
	profDir := filepath.Join(tmp, "prof")
	_ = os.MkdirAll(profDir, 0o755)
	manifest := fmt.Sprintf(`{
  "version": 3, "name": "acp-dyn-mcp",
  "provider": {"protocol":"anthropic","base_url":%q,"api_key_env":"K","model":"m"},
  "options": {"max_tokens": 256},
  "tools": []
}`, llmStub.URL)
	_ = os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(manifest), 0o644)

	sessionsDir := filepath.Join(tmp, "sessions")
	c := exec.Command(acpBin, "--relay", relayBin, "--mcp-bin", mcpBin, "--profile", profDir, "--sessions-dir", sessionsDir, "--auto-approve")
	c.Env = append(os.Environ(), "K=x")
	in, _ := c.StdinPipe()
	out, _ := c.StdoutPipe()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close(); _ = c.Wait() }()
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = in.Write(append(b, '\n'))
	}
	readMsg := func() map[string]any {
		if !sc.Scan() {
			t.Fatalf("relay-acp closed stdout unexpectedly")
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
	sessID := readMsg()["result"].(map[string]any)["sessionId"].(string)

	send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "hi"}}}})
	for {
		m := readMsg()
		if id, ok := m["id"].(float64); ok && int(id) == 3 {
			break
		}
	}
	if !sawDynamicTool.Load() {
		t.Fatalf("Bug 2 reproduced: LLM request did not receive dynamic_ide_tool declared via ACP session/new mcpServers")
	}

	// Also verify session/load on the same session succeeds without profile_fingerprint mismatch!
	send(map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/load", "params": map[string]any{"sessionId": sessID, "cwd": tmp}})
	for {
		m := readMsg()
		if m["method"] == "session/update" {
			continue
		}
		if id, ok := m["id"].(float64); ok && int(id) == 4 {
			if m["error"] != nil {
				t.Fatalf("session/load after dynamic mcpServers failed: %#v", m)
			}
			break
		}
	}
}

func TestRelayCompactCooldownAndPreserveUserTurn(t *testing.T) {
	tmp := t.TempDir()
	compactBin := filepath.Join(tmp, "relay-compact")
	if out, err := exec.Command("go", "build", "-o", compactBin, "../../ext/relay-compact").CombinedOutput(); err != nil {
		t.Fatalf("build relay-compact: %v\n%s", err, string(out))
	}

	// Turn 1 below threshold (20), turns 2..4 above threshold (100) with --cooldown 2:
	// - turn 2 compacts prior turn 1 while keeping u2 (first_kept_id="u2")
	// - turn 3 is skipped by cooldown (1/2)
	// - turn 4 compacts prior turns while keeping u4 (first_kept_id="u4")
	var lines []string
	toks := []int{20, 100, 100, 100}
	for i := 1; i <= 4; i++ {
		lines = append(lines, fmt.Sprintf(`{"type":"trace","entry":{"type":"observation","id":"u%d","source":"user","content":[{"type":"text","text":"q%d"}]}}`, i, i))
		lines = append(lines, fmt.Sprintf(`{"type":"trace","entry":{"type":"action","id":"a%d","content":[{"type":"text","text":"r%d"}],"usage":{"total_tokens":%d}}}`, i, i, toks[i-1]))
	}
	cmd := exec.Command(compactBin, "--threshold", "50", "--cooldown", "2")
	cmd.Stdin = strings.NewReader(strings.Join(lines, "\n") + "\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("relay-compact failed: %v\n%s", err, string(out))
	}

	var emitted []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("bad json: %v", err)
		}
		emitted = append(emitted, m)
	}
	if len(emitted) != 2 {
		t.Fatalf("expected 2 compactions with cooldown=2, got %d: %#v", len(emitted), emitted)
	}
	if emitted[0]["first_kept_id"] != "u2" || emitted[1]["first_kept_id"] != "u4" {
		t.Fatalf("expected first_kept_id to preserve preceding user observation (u2, u4), got %v and %v", emitted[0]["first_kept_id"], emitted[1]["first_kept_id"])
	}
}

func TestProviderHeaderOverrideAndStreamingTimeout(t *testing.T) {
	tmp := t.TempDir()
	relayBin := filepath.Join(tmp, "relay")
	if out, err := exec.Command("go", "build", "-o", relayBin, "../../cmd/relay").CombinedOutput(); err != nil {
		t.Fatalf("build relay: %v\n%s", err, string(out))
	}

	var gotAnthropicVer atomic.Value
	var reqNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqNum.Add(1)
		gotAnthropicVer.Store(r.Header.Get("anthropic-version"))
		if n == 2 {
			// Stall before sending response headers: must trip timeout_ms=200.
			time.Sleep(600 * time.Millisecond)
			return
		}
		// Send headers immediately, then stream SSE chunks over 450ms (> timeout_ms=200):
		// active stream MUST NOT be killed mid-generation.
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":5}}}\n\n")
		fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fl.Flush()
		for i := 0; i < 3; i++ {
			time.Sleep(150 * time.Millisecond)
			fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok-\"}}\n\n")
			fl.Flush()
		}
		fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n")
		fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer srv.Close()

	profDir := filepath.Join(tmp, "prof")
	_ = os.MkdirAll(profDir, 0o755)
	manifest := fmt.Sprintf(`{
  "version": 3, "name": "hdr-timeout",
  "provider": {
    "protocol":"anthropic", "base_url":%q, "api_key_env":"K", "model":"m",
    "headers": {"anthropic-version": "2099-01-01"}
  },
  "options": {"max_tokens": 128, "timeout_ms": 200}
}`, srv.URL)
	_ = os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(manifest), 0o644)

	sessDir := filepath.Join(tmp, "sess")
	c := exec.Command(relayBin, "rpc", "--profile", profDir, "--session", sessDir)
	c.Env = append(os.Environ(), "K=x")
	in, _ := c.StdinPipe()
	out, _ := c.StdoutPipe()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close(); _ = c.Wait() }()

	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = in.Write(append(b, '\n'))
	}
	waitType := func(want string) map[string]any {
		for sc.Scan() {
			var ev map[string]any
			if json.Unmarshal(sc.Bytes(), &ev) == nil && ev["type"] == want {
				return ev
			}
		}
		t.Fatalf("closed before %s", want)
		return nil
	}

	waitType("ready")

	// Turn 1: active stream > timeout_ms must succeed AND carry overridden anthropic-version header.
	send(map[string]any{"type": "append", "source": "user", "content": "turn1"})
	send(map[string]any{"type": "run"})
	end1 := waitType("turn_end")
	if end1["status"] != "completed" {
		t.Fatalf("active SSE stream longer than timeout_ms should succeed, got: %#v", end1)
	}
	if v, _ := gotAnthropicVer.Load().(string); v != "2099-01-01" {
		t.Fatalf("expected provider.headers to override anthropic-version to 2099-01-01, got %q", v)
	}

	// Turn 2: stalled before response headers must trip ResponseHeaderTimeout.
	send(map[string]any{"type": "append", "source": "user", "content": "turn2"})
	send(map[string]any{"type": "run"})
	end2 := waitType("turn_end")
	if end2["status"] != "error" {
		t.Fatalf("stalled header server should fail with timeout error, got: %#v", end2)
	}
}
