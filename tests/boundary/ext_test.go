package boundary_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	cli "relay/ext/chat"
	"relay/ext/compiler"
	"relay/internal/profile"
	"relay/ext/runtime"
	"relay/internal/trace"
)

func TestCompileAgentsMDAndProgressiveSkills(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	skillDir := filepath.Join(tmp, "extra-skills", "go-audit")
	unclosedDir := filepath.Join(tmp, "extra-skills", "unclosed")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(unclosedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{
  "version": 3,
  "name": "coder",
  "provider": {"protocol":"anthropic","base_url":"http://127.0.0.1","api_key_env":"TEST_KEY","model":"claude-test"},
  "options": {"max_tokens": 1024}
}`
	if err := os.WriteFile(filepath.Join(srcDir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	agentsMD := filepath.Join(tmp, "AGENTS.md")
	if err := os.WriteFile(agentsMD, []byte("Always run go test -race before committing."), 0o644); err != nil {
		t.Fatal(err)
	}
	skillBody := "---\nname: go-audit\ndescription: Audit Go concurrency and race conditions.\n---\n# Detailed Audit Steps\nSECRET_FULL_BODY_MARKER\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillBody), 0o644); err != nil {
		t.Fatal(err)
	}
	// Counterexample (Bug #6a): unclosed frontmatter must NOT scrape name/description from body.
	if err := os.WriteFile(filepath.Join(unclosedDir, "SKILL.md"), []byte("---\nname: hijacked\ndescription: wrong\n# no closing delimiter\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out1 := filepath.Join(tmp, "out1")
	res1, err := compiler.BuildWithOptions(srcDir, out1, compiler.BuildOptions{
		ContextFiles: []string{agentsMD},
		SkillsDirs:   []string{filepath.Join(tmp, "extra-skills")},
	})
	if err != nil {
		t.Fatalf("BuildWithOptions failed: %v", err)
	}
	sysBytes, err := os.ReadFile(filepath.Join(out1, "system.md"))
	if err != nil {
		t.Fatalf("read system.md: %v", err)
	}
	sysText := string(sysBytes)
	if !strings.Contains(sysText, `<project-context file="AGENTS.md">`) || !strings.Contains(sysText, "Always run go test -race") {
		t.Fatalf("AGENTS.md missing from compiled system.md: %q", sysText)
	}
	if !strings.Contains(sysText, "<available_skills>") || !strings.Contains(sysText, "go-audit [sha256:") {
		t.Fatalf("skill catalog with sha256 missing from compiled system.md: %q", sysText)
	}
	if strings.Contains(sysText, "SECRET_FULL_BODY_MARKER") {
		t.Fatalf("skill body leaked into system.md (violates progressive disclosure)")
	}
	if strings.Contains(sysText, "hijacked") {
		t.Fatalf("unclosed frontmatter scraped body metadata: %q", sysText)
	}

	// Counterexample (Bug #2): read_skill MUST be auto-declared in compiled manifest.json.
	prof1, err := profile.Load(out1)
	if err != nil {
		t.Fatalf("profile.Load(out1): %v", err)
	}
	foundReadSkill := false
	for _, td := range prof1.Manifest.Tools {
		if td.Name == "read_skill" {
			foundReadSkill = true
			break
		}
	}
	if !foundReadSkill {
		t.Fatalf("read_skill tool declaration missing from compiled manifest.json: %#v", prof1.Manifest.Tools)
	}

	// Verify Layer 1 read_skill loads full body and blocks path traversal.
	reg := runtime.NewRegistry()
	defer reg.Close()
	reg.RegisterSkills(filepath.Join(out1, "skills"))

	r1, ab := reg.Execute(context.Background(), []trace.Block{{
		Type: trace.BlockToolUse, ID: "s1", Name: "read_skill", Input: map[string]any{"name": "go-audit"},
	}}, nil, nil)
	if ab || len(r1) != 1 || r1[0].IsError || !strings.Contains(r1[0].Content, "SECRET_FULL_BODY_MARKER") {
		t.Fatalf("read_skill failed: ab=%v res=%#v", ab, r1)
	}

	rBad, _ := reg.Execute(context.Background(), []trace.Block{{
		Type: trace.BlockToolUse, ID: "s2", Name: "read_skill", Input: map[string]any{"name": "../manifest.json"},
	}}, nil, nil)
	if len(rBad) != 1 || !rBad[0].IsError {
		t.Fatalf("expected path traversal rejection, got %#v", rBad)
	}

	// Counterexample (Bug #1): editing ONLY SKILL.md body (same description) MUST mutate profile_fingerprint.
	skillBodyEdited := "---\nname: go-audit\ndescription: Audit Go concurrency and race conditions.\n---\n# Detailed Audit Steps\nMODIFIED_BODY_CONTENT\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillBodyEdited), 0o644); err != nil {
		t.Fatal(err)
	}
	out2 := filepath.Join(tmp, "out2")
	res2, err := compiler.BuildWithOptions(srcDir, out2, compiler.BuildOptions{
		ContextFiles: []string{agentsMD},
		SkillsDirs:   []string{filepath.Join(tmp, "extra-skills")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res1.Fingerprint == res2.Fingerprint {
		t.Fatalf("editing SKILL.md body did not mutate profile_fingerprint (both=%s)", res1.Fingerprint)
	}
}

func TestRelayMCPBridgeListCallAndSoftCancel(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	tmp := t.TempDir()
	mcpBin := filepath.Join(tmp, "relay-mcp")
	build := exec.Command("go", "build", "-o", mcpBin, "../../ext/relay-mcp")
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

func TestRelayACPEndToEndPermissionAllowRejectBusyAndEOF(t *testing.T) {
	t.Setenv("RELAY_TOOL_SHELL", buildTestShellBinary(t))
	tmp := t.TempDir()
	relayBin := filepath.Join(tmp, "relay")
	acpBin := filepath.Join(tmp, "relay-acp")
	if out, err := exec.Command("go", "build", "-o", relayBin, "../../cmd/relay").CombinedOutput(); err != nil {
		t.Fatalf("build relay: %v\n%s", err, string(out))
	}
	if out, err := exec.Command("go", "build", "-o", acpBin, "../../ext/relay-acp").CombinedOutput(); err != nil {
		t.Fatalf("build relay-acp: %v\n%s", err, string(out))
	}

	// Workspace subdir to test Bug #4 (ACP session/new cwd propagation).
	workDir := filepath.Join(tmp, "workspace")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	markerFile := filepath.Join(workDir, "acp_marker.txt")

	var step atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		switch n {
		case 1, 3, 5:
			// Relative path `acp_marker.txt` proves bash ran in session/new cwd!
			callID := fmt.Sprintf("call_acp_%d", n)
			cmdJSON, _ := json.Marshal("echo ok > acp_marker.txt && pwd")
			fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m%d\",\"usage\":{\"input_tokens\":10}}}\n\n", n)
			fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":%q,\"name\":\"bash\",\"input\":{}}}\n\n", callID)
			fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":%q}}\n\n", fmt.Sprintf(`{"cmd":%s}`, string(cmdJSON)))
			fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":15}}\n\n")
			fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
		default:
			reply := fmt.Sprintf("done-step-%d", n)
			fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m%d\",\"usage\":{\"input_tokens\":12}}}\n\n", n)
			fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", reply)
			fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":8}}\n\n")
			fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			fl.Flush()
		}
	}))
	defer stub.Close()

	profDir := filepath.Join(tmp, "prof")
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{
  "version": 3,
  "name": "acp-test",
  "provider": {"protocol":"anthropic","base_url":%q,"api_key_env":"ACP_TEST_KEY","model":"claude-test"},
  "options": {"max_tokens": 1024},
  "tools": [{"name":"bash","description":"run shell","parameters":{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"]}}]
}`, stub.URL)
	if err := os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	sessionsDir := filepath.Join(tmp, "sessions")
	cmd := exec.Command(acpBin, "--relay", relayBin, "--profile", profDir, "--sessions-dir", sessionsDir)
	cmd.Env = append(os.Environ(), "ACP_TEST_KEY=test-secret")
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

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = stdin.Write(append(b, '\n'))
	}
	readMsg := func() map[string]any {
		if !sc.Scan() {
			t.Fatalf("relay-acp closed stdout unexpectedly")
		}
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("invalid JSON from relay-acp: %v (%s)", err, sc.Text())
		}
		return m
	}

	// 1. initialize
	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	initResp := readMsg()
	if initResp["result"].(map[string]any)["protocolVersion"].(float64) != 1 {
		t.Fatalf("unexpected initialize response: %#v", initResp)
	}

	// 2. session/new with explicit workspace cwd
	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": workDir}})
	sessResp := readMsg()
	sessID := sessResp["result"].(map[string]any)["sessionId"].(string)

	// 3. Turn 1: reject permission + test Bug #3b (concurrent prompt rejected as busy while blocked on permission).
	send(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "session/prompt",
		"params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "run bash"}}},
	})
	sawPermReq := false
	sawBusyErr := false
	sawDeniedUpdate := false
	for {
		msg := readMsg()
		if msg["method"] == "session/request_permission" {
			sawPermReq = true
			// Fire concurrent prompt on same session while permission is pending.
			send(map[string]any{
				"jsonrpc": "2.0", "id": 33, "method": "session/prompt",
				"params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "concurrent"}}},
			})
			busyMsg := readMsg()
			if busyMsg["error"] == nil {
				t.Fatalf("expected busy error for concurrent session/prompt, got %#v", busyMsg)
			}
			sawBusyErr = true
			send(map[string]any{
				"jsonrpc": "2.0", "id": msg["id"],
				"result": map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "reject-once"}},
			})
			continue
		}
		if msg["method"] == "session/update" {
			raw, _ := json.Marshal(msg)
			if strings.Contains(string(raw), `permission_denied`) {
				sawDeniedUpdate = true
			}
			continue
		}
		if id, ok := msg["id"].(float64); ok && int(id) == 3 {
			break
		}
	}
	if !sawPermReq || !sawBusyErr || !sawDeniedUpdate {
		t.Fatalf("expected perm=%v busy=%v denied=%v", sawPermReq, sawBusyErr, sawDeniedUpdate)
	}
	if _, err := os.Stat(markerFile); !os.IsNotExist(err) {
		t.Fatalf("marker file should not exist after permission rejection")
	}

	// 4. Turn 2: allow permission -> relative path acp_marker.txt created inside workDir (proves Bug #4 fixed).
	send(map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "session/prompt",
		"params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "try again"}}},
	})
	for {
		msg := readMsg()
		if msg["method"] == "session/request_permission" {
			send(map[string]any{
				"jsonrpc": "2.0", "id": msg["id"],
				"result": map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow-once"}},
			})
			continue
		}
		if id, ok := msg["id"].(float64); ok && int(id) == 4 {
			break
		}
	}
	if _, err := os.Stat(markerFile); err != nil {
		t.Fatalf("expected marker file in session/new cwd (%s) after allow-once, got err=%v", markerFile, err)
	}

	// 5. Counterexample (Bug #3a): close client stdin while relay-acp is blocked on session/request_permission -> MUST exit cleanly without deadlocking!
	send(map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "session/prompt",
		"params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "hang test"}}},
	})
	for {
		msg := readMsg()
		if msg["method"] == "session/request_permission" {
			break
		}
	}
	_ = stdin.Close()
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	select {
	case <-waitCh:
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("relay-acp deadlocked on stdin EOF while waiting for session/request_permission")
	}
}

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

func TestRelayToolFSAndParallelExecute(t *testing.T) {
	tmp := t.TempDir()
	fsBin := filepath.Join(tmp, "relay-tool-fs")
	if out, err := exec.Command("go", "build", "-o", fsBin, "../../ext/relay-tool-fs").CombinedOutput(); err != nil {
		t.Fatalf("build relay-tool-fs: %v\n%s", err, string(out))
	}

	// Verify --list-tools outputs valid JSON declarations for all 5 tools.
	listOut, err := exec.Command(fsBin, "--list-tools").CombinedOutput()
	if err != nil {
		t.Fatalf("--list-tools failed: %v\n%s", err, string(listOut))
	}
	var decls []map[string]any
	if err := json.Unmarshal(listOut, &decls); err != nil || len(decls) != 5 {
		t.Fatalf("expected 5 tool declarations, got %d (err=%v)", len(decls), err)
	}

	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(workDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(workDir, ".git", "ignored.go"), []byte("package ignored\n"), 0o644)
	_ = os.WriteFile(filepath.Join(workDir, "bin.dat"), []byte{0x00, 0x01, 0x02}, 0o644)

	t.Setenv("RELAY_TOOL_FS", fsBin)
	reg := runtime.NewRegistry()
	reg.RegisterDefaultFS(5*time.Second, workDir)
	defer reg.Close()

	ctx := context.Background()
	// 1. write_file
	res, aborted := reg.Execute(ctx, []trace.Block{{
		Type:  trace.BlockToolUse,
		ID:    "c1",
		Name:  "write_file",
		Input: map[string]any{"path": "sub/hello.go", "content": "package sub\n\nfunc Hello() string {\n\treturn \"v1\"\n}\n"},
	}}, nil, nil)
	if aborted || len(res) != 1 || res[0].IsError {
		t.Fatalf("write_file failed: %#v", res)
	}

	// 2. edit_file (unique match) + parallel read_file + binary guard
	res, aborted = reg.Execute(ctx, []trace.Block{{
		Type:  trace.BlockToolUse,
		ID:    "c2",
		Name:  "edit_file",
		Input: map[string]any{"path": "sub/hello.go", "old_string": `return "v1"`, "new_string": `return "v2"`},
	}}, nil, nil)
	if aborted || len(res) != 1 || res[0].IsError {
		t.Fatalf("edit_file failed: %#v", res)
	}

	// Parallel batch: read_file + glob + grep + binary read_file (should error cleanly)
	res, aborted = reg.Execute(ctx, []trace.Block{
		{Type: trace.BlockToolUse, ID: "p1", Name: "read_file", Input: map[string]any{"path": "sub/hello.go", "offset": 3, "limit": 2}},
		{Type: trace.BlockToolUse, ID: "p2", Name: "glob", Input: map[string]any{"pattern": "**/*.go"}},
		{Type: trace.BlockToolUse, ID: "p3", Name: "grep", Input: map[string]any{"pattern": "v2", "glob": "*.go"}},
		{Type: trace.BlockToolUse, ID: "p4", Name: "read_file", Input: map[string]any{"path": "bin.dat"}},
	}, nil, nil)
	if aborted || len(res) != 4 {
		t.Fatalf("parallel batch failed: aborted=%v res=%#v", aborted, res)
	}
	if res[0].ToolUseID != "p1" || res[0].IsError || !strings.Contains(res[0].Content, `3: func Hello()`) || !strings.Contains(res[0].Content, `4: 	return "v2"`) {
		t.Fatalf("read_file mismatch: %#v", res[0])
	}
	if res[1].ToolUseID != "p2" || res[1].IsError || strings.TrimSpace(res[1].Content) != "sub/hello.go" {
		t.Fatalf("glob mismatch (must ignore .git): %#v", res[1])
	}
	if res[2].ToolUseID != "p3" || res[2].IsError || !strings.Contains(res[2].Content, "sub/hello.go:4:") {
		t.Fatalf("grep mismatch: %#v", res[2])
	}
	if res[3].ToolUseID != "p4" || !res[3].IsError || !strings.Contains(res[3].Content, "binary") {
		t.Fatalf("expected binary read_file error, got %#v", res[3])
	}
}

func TestCompilerToolSetsExpansion(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	outDir := filepath.Join(tmp, "out")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{"name":"coder","provider":{"protocol":"anthropic","base_url":"https://api.anthropic.com","api_key_env":"ANTHROPIC_API_KEY","model":"claude-sonnet-4-20250514"},"tool_sets":["fs","shell"]}`
	_ = os.WriteFile(filepath.Join(srcDir, "manifest.json"), []byte(manifest), 0o644)
	_ = os.WriteFile(filepath.Join(srcDir, "system.md"), []byte("You are a coding agent."), 0o644)

	res, err := compiler.BuildWithOptions(srcDir, outDir, compiler.BuildOptions{ToolSets: []string{"pty"}})
	if err != nil {
		t.Fatalf("BuildWithOptions: %v", err)
	}
	if res.Fingerprint == "" {
		t.Fatal("expected non-empty fingerprint")
	}
	raw, err := os.ReadFile(filepath.Join(outDir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var compiled struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &compiled); err != nil {
		t.Fatal(err)
	}
	got := make(map[string]bool)
	for _, td := range compiled.Tools {
		got[td.Name] = true
	}
	for _, want := range []string{"read_file", "write_file", "edit_file", "glob", "grep", "bash", "pty_open", "pty_send", "pty_read", "pty_close"} {
		if !got[want] {
			t.Fatalf("missing expanded tool %q in compiled manifest: %#v", want, compiled.Tools)
		}
	}
}

func TestChatTreeAndFork(t *testing.T) {
	bin := buildTestRelayBinary(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "c1",
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 3, "total_tokens": 13},
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "pong"}}},
		})
	}))
	defer srv.Close()

	profDir := writeCLITestProfile(t, srv.URL)
	sessDir := filepath.Join(t.TempDir(), "s1")
	forkedDir := filepath.Join(t.TempDir(), "s2-forked")

	var out, errOut bytes.Buffer
	in := strings.NewReader("ping\n/tree\n/fork " + profDir + " " + forkedDir + "\n/quit\n")
	err := cli.RunChat(cli.ChatConfig{
		BinaryPath: bin,
		ProfileDir: profDir,
		SessionDir: sessDir,
		In:         in,
		Out:        &out,
		ErrOut:     &errOut,
	})
	if err != nil {
		t.Fatalf("RunChat failed: %v\nstderr=%s", err, errOut.String())
	}
	got := out.String()
	if !strings.Contains(got, "[tree] session=") || !strings.Contains(got, "<- HEAD") {
		t.Fatalf("expected /tree output, got: %s", got)
	}
	if !strings.Contains(got, "[forked] session=") {
		t.Fatalf("expected /fork output, got: %s", got)
	}
	if _, err := os.Stat(filepath.Join(forkedDir, "manifest.json")); err != nil {
		t.Fatalf("expected forked session manifest.json: %v", err)
	}
}

func TestRelayToolSubagent(t *testing.T) {
	tmp := t.TempDir()
	relayBin := buildTestRelayBinary(t)
	subBin := filepath.Join(tmp, "relay-tool-subagent")
	if out, err := exec.Command("go", "build", "-o", subBin, "../../ext/relay-tool-subagent").CombinedOutput(); err != nil {
		t.Fatalf("build relay-tool-subagent: %v\n%s", err, string(out))
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "sub1",
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 4, "total_tokens": 14},
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "subagent-ok"}}},
		})
	}))
	defer srv.Close()

	profDir := writeCLITestProfile(t, srv.URL)
	t.Setenv("RELAY_TOOL_SUBAGENT", subBin)

	reg := runtime.NewRegistry()
	reg.RegisterDefaultSubagent(15*time.Second, profDir, tmp, relayBin)
	defer reg.Close()

	res, aborted := reg.Execute(context.Background(), []trace.Block{{
		Type:  trace.BlockToolUse,
		ID:    "s1",
		Name:  "subagent",
		Input: map[string]any{"prompt": "do child work"},
	}}, nil, nil)
	if aborted || len(res) != 1 || res[0].IsError || !strings.Contains(res[0].Content, "subagent-ok") {
		t.Fatalf("subagent failed: aborted=%v res=%#v", aborted, res)
	}

	// Verify recursion guard at RELAY_SUBAGENT_DEPTH=2
	t.Setenv("RELAY_SUBAGENT_DEPTH", "2")
	reg2 := runtime.NewRegistry()
	reg2.RegisterDefaultSubagent(5*time.Second, profDir, tmp, relayBin)
	defer reg2.Close()

	res2, _ := reg2.Execute(context.Background(), []trace.Block{{
		Type:  trace.BlockToolUse,
		ID:    "s2",
		Name:  "subagent",
		Input: map[string]any{"prompt": "too deep"},
	}}, nil, nil)
	if len(res2) != 1 || !res2[0].IsError || !strings.Contains(res2[0].Content, "recursion limit") {
		t.Fatalf("expected recursion limit error, got %#v", res2)
	}
}

func TestRelayToolWeb(t *testing.T) {
	tmp := t.TempDir()
	webBin := filepath.Join(tmp, "relay-tool-web")
	if out, err := exec.Command("go", "build", "-o", webBin, "../../ext/relay-tool-web").CombinedOutput(); err != nil {
		t.Fatalf("build relay-tool-web: %v\n%s", err, string(out))
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<html><head><title>Doc</title><script>evil()</script><style>body{}</style></head><body><h1>Hello Relay</h1><p>World &amp; Agents</p></body></html>`)
	}))
	defer srv.Close()

	t.Setenv("RELAY_TOOL_WEB", webBin)
	reg := runtime.NewRegistry()
	reg.RegisterDefaultWeb(5 * time.Second)
	defer reg.Close()

	res, aborted := reg.Execute(context.Background(), []trace.Block{
		{Type: trace.BlockToolUse, ID: "w1", Name: "web_fetch", Input: map[string]any{"url": srv.URL + "/doc"}},
		{Type: trace.BlockToolUse, ID: "w2", Name: "web_fetch", Input: map[string]any{"url": srv.URL + "/missing"}},
	}, nil, nil)
	if aborted || len(res) != 2 {
		t.Fatalf("unexpected web_fetch result: aborted=%v res=%#v", aborted, res)
	}
	if res[0].IsError || !strings.Contains(res[0].Content, "Hello Relay") || !strings.Contains(res[0].Content, "World & Agents") || strings.Contains(res[0].Content, "evil()") {
		t.Fatalf("unexpected HTML extraction: %#v", res[0])
	}
	if !res[1].IsError || !strings.Contains(res[1].Content, "HTTP 404") {
		t.Fatalf("expected HTTP 404 error, got %#v", res[1])
	}
}

func TestChatApprovalAsk(t *testing.T) {
	bin := buildTestRelayBinary(t)
	var step atomic.Int32
	var seenDenied atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), "permission_denied") {
			seenDenied.Store(true)
		}
		n := step.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "a1",
				"choices": []any{map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []any{map[string]any{
							"id":       "tc1",
							"type":     "function",
							"function": map[string]any{"name": "bash", "arguments": `{"command":"echo hi"}`},
						}},
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "a2",
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok-denied"}}},
		})
	}))
	defer srv.Close()

	// Declare bash in profile manifest
	profDir := writeCLITestProfile(t, srv.URL)
	var out, errOut bytes.Buffer
	in := strings.NewReader("run bash\nn\n/quit\n")
	err := cli.RunChat(cli.ChatConfig{
		BinaryPath:  bin,
		ProfileDir:  profDir,
		SessionDir:  filepath.Join(t.TempDir(), "s"),
		ApproveMode: "ask",
		In:          in,
		Out:         &out,
		ErrOut:      &errOut,
	})
	if err != nil {
		t.Fatalf("RunChat failed: %v\nstderr=%s", err, errOut.String())
	}
	if !seenDenied.Load() || !strings.Contains(errOut.String(), "[approve] allow bash?") || !strings.Contains(out.String(), "ok-denied") {
		t.Fatalf("expected interactive denial flow, seenDenied=%v out=%q err=%q", seenDenied.Load(), out.String(), errOut.String())
	}
}

func TestZeroConfigAutoProfileAndContinue(t *testing.T) {
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	sub := filepath.Join(repo, "sub")
	home := filepath.Join(tmp, "home")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".relay", "skills", "demo-skill"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".relay"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".relay", "config.json"), []byte(`{"provider":{"protocol":"anthropic","base_url":"http://127.0.0.1:9","api_key_env":"TEST_KEY","model":"claude-sonnet-4-5"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte("ROOT_AGENTS_RULE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "CLAUDE.md"), []byte("SUB_CLAUDE_RULE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".relay", "skills", "demo-skill", "SKILL.md"), []byte("---\nname: demo-skill\ndescription: Demo auto-discovered skill.\n---\nBODY\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res1, err := compiler.BuildAuto(compiler.AutoConfig{
		WorkDir: sub,
		HomeDir: home,
	})
	if err != nil {
		t.Fatalf("BuildAuto failed: %v", err)
	}
	res2, err := compiler.BuildAuto(compiler.AutoConfig{
		WorkDir: sub,
		HomeDir: home,
	})
	if err != nil {
		t.Fatalf("BuildAuto cached failed: %v", err)
	}
	if res1.OutDir != res2.OutDir || res1.Fingerprint != res2.Fingerprint {
		t.Fatalf("expected deterministic cache hit: %+v vs %+v", res1, res2)
	}
	prof, err := profile.Load(res1.OutDir)
	if err != nil {
		t.Fatalf("profile.Load: %v", err)
	}
	if !strings.Contains(prof.System, "ROOT_AGENTS_RULE") || !strings.Contains(prof.System, "SUB_CLAUDE_RULE") || !strings.Contains(prof.System, "demo-skill") {
		t.Fatalf("expected discovered context & skills in system.md, got:\n%s", prof.System)
	}
	toolNames := make(map[string]bool)
	for _, td := range prof.Manifest.Tools {
		toolNames[td.Name] = true
	}
	for _, want := range []string{"read_file", "bash", "pty_open", "subagent", "web_fetch", "read_skill"} {
		if !toolNames[want] {
			t.Fatalf("missing auto tool %q in %v", want, toolNames)
		}
	}

	// Verify LatestSession picks newest valid session directory.
	sessRoot := filepath.Join(tmp, "sessions")
	sOld := filepath.Join(sessRoot, "20260101-000001")
	sNew := filepath.Join(sessRoot, "20260101-000002")
	_ = os.MkdirAll(sOld, 0o755)
	_ = os.MkdirAll(sNew, 0o755)
	_ = os.WriteFile(filepath.Join(sOld, "manifest.json"), []byte("{}\n"), 0o644)
	oldTime := time.Now().Add(-1 * time.Hour)
	_ = os.Chtimes(filepath.Join(sOld, "manifest.json"), oldTime, oldTime)
	_ = os.WriteFile(filepath.Join(sNew, "manifest.json"), []byte("{}\n"), 0o644)
	latest, err := compiler.LatestSession(sessRoot)
	if err != nil || latest != sNew {
		t.Fatalf("LatestSession = %q, err=%v (want %q)", latest, err, sNew)
	}
}

func TestChatAtFileMediaSessionsAndModelSwitch(t *testing.T) {
	bin := buildTestRelayBinary(t)
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "notes.txt"), []byte("SECRET_NOTE_CONTENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	pngBytes := []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
		0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
		0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
		0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
		0x42, 0x60, 0x82,
	}
	if err := os.WriteFile(filepath.Join(workDir, "pixel.png"), pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	var seenNote, seenImage, seenOpenAI atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body := string(b)
		if strings.Contains(body, "SECRET_NOTE_CONTENT") {
			seenNote.Store(true)
		}
		if strings.Contains(body, "image/png") {
			seenImage.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "chat/completions") {
			seenOpenAI.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "oai-1",
				"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok-openai"}}},
			})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"ant-1\",\"usage\":{\"input_tokens\":10}}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok-anthropic\"}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n")
		_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	t.Setenv("TEST_KEY", "k")
	t.Setenv("OPENAI_API_KEY", "k2")
	t.Setenv("OPENAI_BASE_URL", srv.URL)

	srcProf := filepath.Join(workDir, "src-prof")
	outProf := filepath.Join(workDir, "out-prof")
	_ = os.MkdirAll(srcProf, 0o755)
	manifest := fmt.Sprintf(`{
  "version": 3,
  "name": "mm",
  "provider": {
    "protocol": "anthropic",
    "base_url": %q,
    "api_key_env": "TEST_KEY",
    "model": "claude-sonnet-4-5",
    "modalities": ["text/*", "image/*"]
  },
  "options": {"max_tokens": 512}
}`, srv.URL)
	_ = os.WriteFile(filepath.Join(srcProf, "manifest.json"), []byte(manifest), 0o644)
	if _, err := compiler.Build(srcProf, outProf); err != nil {
		t.Fatalf("compiler.Build: %v", err)
	}

	sessDir := filepath.Join(workDir, ".relay", "sessions", "s1")
	var out, errOut bytes.Buffer
	in := strings.NewReader("inspect @notes.txt and @pixel.png\n/sessions\n/model openai_chat/gpt-4o\nhello after switch\n/quit\n")
	err := cli.RunChat(cli.ChatConfig{
		BinaryPath: bin,
		ProfileDir: outProf,
		SessionDir: sessDir,
		WorkDir:    workDir,
		In:         in,
		Out:        &out,
		ErrOut:     &errOut,
	})
	if err != nil {
		t.Fatalf("RunChat failed: %v\nstderr=%s", err, errOut.String())
	}
	if !seenNote.Load() || !seenImage.Load() || !seenOpenAI.Load() {
		t.Fatalf("expected note=%v image=%v openai=%v; out=%q err=%q",
			seenNote.Load(), seenImage.Load(), seenOpenAI.Load(), out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "[sessions]") || !strings.Contains(out.String(), "* s1") {
		t.Fatalf("expected /sessions output, got %q", out.String())
	}
	if !strings.Contains(out.String(), "[model] switched=openai_chat/gpt-4o") || !strings.Contains(out.String(), "ok-openai") {
		t.Fatalf("expected /model switch output, got %q", out.String())
	}
	blobEntries, err := os.ReadDir(filepath.Join(sessDir, "blobs"))
	if err != nil || len(blobEntries) == 0 {
		t.Fatalf("expected CAS blob for @pixel.png in blobs/, err=%v entries=%v", err, blobEntries)
	}
}

func TestEdgeCasesModelVendorSwitchCustomProxyAndPunctuatedRefs(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	cacheRoot := filepath.Join(tmp, "cache")
	_ = os.MkdirAll(home, 0o755)
	t.Setenv("DEEPSEEK_API_KEY", "ds-k")
	t.Setenv("OPENAI_API_KEY", "oai-k")
	t.Setenv("OPENAI_BASE_URL", "")

	// 1. Same-protocol cross-vendor switch: deepseek-chat -> gpt-4o must update BaseURL, APIKeyEnv, Modalities.
	dsRes, err := compiler.BuildAuto(compiler.AutoConfig{
		WorkDir:   tmp,
		HomeDir:   home,
		ModelSpec: "deepseek/deepseek-chat",
		CacheRoot: cacheRoot,
	})
	if err != nil {
		t.Fatalf("BuildAuto deepseek failed: %v", err)
	}
	oaiRes, err := compiler.DeriveModelProfile(dsRes.OutDir, "gpt-4o", cacheRoot, home)
	if err != nil {
		t.Fatalf("DeriveModelProfile gpt-4o failed: %v", err)
	}
	oaiProf, err := profile.Load(oaiRes.OutDir)
	if err != nil {
		t.Fatalf("profile.Load oai: %v", err)
	}
	if oaiProf.Manifest.Provider.BaseURL != "https://api.openai.com/v1" || oaiProf.Manifest.Provider.APIKeyEnv != "OPENAI_API_KEY" || !oaiProf.Manifest.Provider.SupportsMedia("image/png") {
		t.Fatalf("expected vendor switch to OpenAI, got %+v", oaiProf.Manifest.Provider)
	}

	// 2. Custom proxy model switch must preserve custom BaseURL and APIKeyEnv.
	customSrc := filepath.Join(tmp, "custom-src")
	customOut := filepath.Join(tmp, "custom-out")
	_ = os.MkdirAll(customSrc, 0o755)
	_ = os.WriteFile(filepath.Join(customSrc, "manifest.json"), []byte(`{
  "version": 3,
  "name": "local",
  "provider": {"protocol":"openai_chat","base_url":"http://127.0.0.1:11434/v1","api_key_env":"LOCAL_KEY","model":"qwen2.5-coder"}
}`), 0o644)
	if _, err := compiler.Build(customSrc, customOut); err != nil {
		t.Fatalf("Build custom: %v", err)
	}
	derivedCustom, err := compiler.DeriveModelProfile(customOut, "llama3.3", cacheRoot, home)
	if err != nil {
		t.Fatalf("DeriveModelProfile custom: %v", err)
	}
	customProf, _ := profile.Load(derivedCustom.OutDir)
	if customProf.Manifest.Provider.BaseURL != "http://127.0.0.1:11434/v1" || customProf.Manifest.Provider.APIKeyEnv != "LOCAL_KEY" || customProf.Manifest.Provider.Model != "llama3.3" {
		t.Fatalf("custom proxy should preserve BaseURL/APIKeyEnv, got %+v", customProf.Manifest.Provider)
	}

	// 3. Punctuated @file in prose: "check (@notes.txt), please."
	bin := buildTestRelayBinary(t)
	_ = os.WriteFile(filepath.Join(tmp, "notes.txt"), []byte("PUNCTUATED_NOTE_OK"), 0o644)
	var seenNote atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), "PUNCTUATED_NOTE_OK") {
			seenNote.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "c1",
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok"}}},
		})
	}))
	defer srv.Close()
	profDir := writeCLITestProfile(t, srv.URL)
	var out, errOut bytes.Buffer
	err = cli.RunChat(cli.ChatConfig{
		BinaryPath: bin,
		ProfileDir: profDir,
		SessionDir: filepath.Join(tmp, "sess-punct"),
		WorkDir:    tmp,
		Prompt:     "check (@notes.txt), please.",
		Out:        &out,
		ErrOut:     &errOut,
	})
	if err != nil || !seenNote.Load() {
		t.Fatalf("expected punctuated @notes.txt to resolve, err=%v seen=%v stderr=%s", err, seenNote.Load(), errOut.String())
	}
}
