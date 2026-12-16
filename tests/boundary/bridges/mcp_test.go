package bridges_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relay/ext/runtime"
	"relay/internal/trace"
)

func TestRelayMCPBridgeListCallAndSoftCancel(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	tmp := t.TempDir()
	mcpBin := filepath.Join(tmp, "relay-mcp")
	build := exec.Command("go", "build", "-o", mcpBin, "../../../ext/relay-mcp")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build relay-mcp: %v\n%s", err, string(out))
	}

	serverPy := filepath.Join(tmp, "mock_mcp.py")
	pyCode := `import json, os, sys, threading, time
count = 0
cancelled = set()
lock = threading.Lock()
pid = os.getpid()

def send(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()

def handle_call(req_id, params):
    global count
    name = params.get("name")
    if name == "tick":
        with lock:
            count += 1
            c = count
        send({"jsonrpc": "2.0", "id": req_id, "result": {"content": [{"type": "text", "text": f"pid={pid} count={c}"}], "isError": False}})
    elif name == "resource_item":
        send({"jsonrpc": "2.0", "id": req_id, "result": {"content": [{"type": "resource", "resource": {"uri": "mem://x", "text": "payload"}}], "isError": False}})
    elif name == "crash":
        os._exit(9)
    elif name == "slow":
        for _ in range(50):
            with lock:
                if req_id in cancelled:
                    return
            time.sleep(0.05)
        send({"jsonrpc": "2.0", "id": req_id, "result": {"content": [{"type": "text", "text": "finished"}], "isError": False}})

for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    msg = json.loads(line)
    m = msg.get("method")
    rid = msg.get("id")
    if m == "initialize":
        send({"jsonrpc": "2.0", "id": rid, "result": {"protocolVersion": "2024-11-05", "capabilities": {}, "serverInfo": {"name": "mock", "version": "1"}}})
    elif m == "notifications/initialized":
        pass
    elif m == "notifications/cancelled":
        with lock:
            cancelled.add(msg.get("params", {}).get("requestId"))
    elif m == "tools/list":
        send({"jsonrpc": "2.0", "id": rid, "result": {"tools": [
            {"name": "tick", "description": "Increment counter", "inputSchema": {"type": "object", "properties": {}}},
            {"name": "slow", "description": "Slow operation", "inputSchema": {"type": "object", "properties": {}}}
        ]}})
    elif m == "tools/call":
        threading.Thread(target=handle_call, args=(rid, msg.get("params", {})), daemon=True).start()
`
	if err := os.WriteFile(serverPy, []byte(pyCode), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Standardized positional CLI: relay-mcp --list-tools --prefix mcp_ -- python3 server.py
	listOut, err := exec.Command(mcpBin, "--list-tools", "--prefix", "mcp_", "--", "python3", serverPy).Output()
	if err != nil {
		t.Fatalf("relay-mcp --list-tools failed: %v", err)
	}
	var decls []map[string]any
	if err := json.Unmarshal(listOut, &decls); err != nil || len(decls) != 2 || decls[0]["name"] != "mcp_tick" {
		t.Fatalf("unexpected --list-tools output: %s", string(listOut))
	}

	// 2. Register as Layer 1 resident-jsonl tool, verify soft cancel preserves PID, non-text item preserved, and crash triggers lazy restart.
	reg := runtime.NewRegistry()
	defer reg.Close()
	reg.RegisterExternal("", runtime.ExternalToolConfig{
		Name:          "mock-mcp",
		Command:       mcpBin,
		Args:          []string{"--prefix", "mcp_", "--", "python3", serverPy},
		TimeoutMs:     5000,
		CancelGraceMs: 500,
		Tools:         []string{"mcp_tick", "mcp_slow", "mcp_resource_item", "mcp_crash"},
	})

	r1, ab1 := reg.Execute(context.Background(), []trace.Block{{Type: trace.BlockToolUse, ID: "m1", Name: "mcp_tick", Input: map[string]any{}}}, nil, nil)
	if ab1 || len(r1) != 1 || r1[0].IsError || !strings.Contains(r1[0].Content, "count=1") {
		t.Fatalf("first mcp_tick failed: ab=%v res=%#v", ab1, r1)
	}
	pid1 := strings.Fields(r1[0].Content)[0]

	// Counterexample (Bug #6b): non-text resource item must NOT be silently dropped.
	rRes, _ := reg.Execute(context.Background(), []trace.Block{{Type: trace.BlockToolUse, ID: "m_res", Name: "mcp_resource_item", Input: map[string]any{}}}, nil, nil)
	if len(rRes) != 1 || rRes[0].IsError || !strings.Contains(rRes[0].Content, "mem://x") {
		t.Fatalf("non-text MCP content dropped: %#v", rRes)
	}

	cctx, ccancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer ccancel()
	r2, ab2 := reg.Execute(cctx, []trace.Block{{Type: trace.BlockToolUse, ID: "m2", Name: "mcp_slow", Input: map[string]any{}}}, nil, nil)
	if !ab2 || len(r2) != 1 || !strings.HasPrefix(r2[0].Content, `<runtime event="aborted" tool="mcp_slow">`) {
		t.Fatalf("expected aborted control envelope on mcp_slow, got ab=%v res=%#v", ab2, r2)
	}

	r3, ab3 := reg.Execute(context.Background(), []trace.Block{{Type: trace.BlockToolUse, ID: "m3", Name: "mcp_tick", Input: map[string]any{}}}, nil, nil)
	if ab3 || len(r3) != 1 || r3[0].IsError || r3[0].Content != pid1+" count=2" {
		t.Fatalf("MCP server lost state across soft cancel: want %q, got %#v", pid1+" count=2", r3)
	}

	// Counterexample (Bug #5b): downstream MCP crash causes relay-mcp to exit so Layer 1 lazily restarts it.
	rCrash, _ := reg.Execute(context.Background(), []trace.Block{{Type: trace.BlockToolUse, ID: "m4", Name: "mcp_crash", Input: map[string]any{}}}, nil, nil)
	if len(rCrash) != 1 || !rCrash[0].IsError {
		t.Fatalf("expected error on mcp_crash, got %#v", rCrash)
	}
	rRestart, _ := reg.Execute(context.Background(), []trace.Block{{Type: trace.BlockToolUse, ID: "m5", Name: "mcp_tick", Input: map[string]any{}}}, nil, nil)
	if len(rRestart) != 1 || rRestart[0].IsError || !strings.Contains(rRestart[0].Content, "count=1") || strings.Fields(rRestart[0].Content)[0] == pid1 {
		t.Fatalf("expected lazy restart with fresh PID after MCP crash, got %#v (old=%s)", rRestart, pid1)
	}
}

func TestRelayMCPStreamableHTTPJSONAndSSE(t *testing.T) {
	tmp := t.TempDir()
	mcpBin := filepath.Join(tmp, "relay-mcp")
	if out, err := exec.Command("go", "build", "-o", mcpBin, "../../../ext/relay-mcp").CombinedOutput(); err != nil {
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
