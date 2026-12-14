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
	"sync/atomic"
	"testing"
	"time"

	"relay/internal/compiler"
	"relay/internal/runtime"
	"relay/internal/trace"
)

func TestCompileAgentsMDAndProgressiveSkills(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	skillDir := filepath.Join(tmp, "extra-skills", "go-audit")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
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
	if !strings.Contains(sysText, "<available_skills>") || !strings.Contains(sysText, "go-audit: Audit Go concurrency") {
		t.Fatalf("skill catalog missing from compiled system.md: %q", sysText)
	}
	if strings.Contains(sysText, "SECRET_FULL_BODY_MARKER") {
		t.Fatalf("skill body leaked into system.md (violates progressive disclosure)")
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

	// Changing AGENTS.md must mutate profile_fingerprint.
	if err := os.WriteFile(agentsMD, []byte("Updated rule."), 0o644); err != nil {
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
		t.Fatalf("expected different fingerprint after AGENTS.md change, both=%s", res1.Fingerprint)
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

	// Minimal stateful stdio MCP server in python3 supporting initialize, tools/list, tools/call, notifications/cancelled.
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
    args = params.get("arguments") or {}
    if name == "tick":
        with lock:
            count += 1
            c = count
        send({"jsonrpc": "2.0", "id": req_id, "result": {"content": [{"type": "text", "text": f"pid={pid} count={c}"}], "isError": False}})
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

	// 1. --list-tools schema export with prefix.
	listOut, err := exec.Command(mcpBin, "--list-tools", "--prefix", "mcp_", "--cmd", "python3", "--", serverPy).Output()
	if err != nil {
		t.Fatalf("relay-mcp --list-tools failed: %v", err)
	}
	var decls []map[string]any
	if err := json.Unmarshal(listOut, &decls); err != nil || len(decls) != 2 || decls[0]["name"] != "mcp_tick" {
		t.Fatalf("unexpected --list-tools output: %s", string(listOut))
	}

	// 2. Register as Layer 1 resident-jsonl external tool, invoke, soft-cancel, and verify stateful PID survived.
	reg := runtime.NewRegistry()
	defer reg.Close()
	reg.RegisterExternal("", runtime.ExternalToolConfig{
		Name:          "mock-mcp",
		Command:       mcpBin,
		Args:          []string{"--prefix", "mcp_", "--cmd", "python3", "--", serverPy},
		TimeoutMs:     5000,
		CancelGraceMs: 500,
		Tools:         []string{"mcp_tick", "mcp_slow"},
	})

	r1, ab1 := reg.Execute(context.Background(), []trace.Block{{Type: trace.BlockToolUse, ID: "m1", Name: "mcp_tick", Input: map[string]any{}}}, nil, nil)
	if ab1 || len(r1) != 1 || r1[0].IsError || !strings.Contains(r1[0].Content, "count=1") {
		t.Fatalf("first mcp_tick failed: ab=%v res=%#v", ab1, r1)
	}
	pid1 := strings.Fields(r1[0].Content)[0]

	cctx, ccancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer ccancel()
	r2, ab2 := reg.Execute(cctx, []trace.Block{{Type: trace.BlockToolUse, ID: "m2", Name: "mcp_slow", Input: map[string]any{}}}, nil, nil)
	if !ab2 || len(r2) != 1 || !strings.HasPrefix(r2[0].Content, `<relay-runtime event="aborted" tool="mcp_slow">`) {
		t.Fatalf("expected aborted control envelope on mcp_slow, got ab=%v res=%#v", ab2, r2)
	}

	r3, ab3 := reg.Execute(context.Background(), []trace.Block{{Type: trace.BlockToolUse, ID: "m3", Name: "mcp_tick", Input: map[string]any{}}}, nil, nil)
	if ab3 || len(r3) != 1 || r3[0].IsError || r3[0].Content != pid1+" count=2" {
		t.Fatalf("MCP server lost state across soft cancel: want %q, got %#v", pid1+" count=2", r3)
	}
}

func TestRelayACPEndToEndPermissionAllowAndReject(t *testing.T) {
	tmp := t.TempDir()
	relayBin := filepath.Join(tmp, "relay")
	acpBin := filepath.Join(tmp, "relay-acp")
	if out, err := exec.Command("go", "build", "-o", relayBin, "../../cmd/relay").CombinedOutput(); err != nil {
		t.Fatalf("build relay: %v\n%s", err, string(out))
	}
	if out, err := exec.Command("go", "build", "-o", acpBin, "../../ext/relay-acp").CombinedOutput(); err != nil {
		t.Fatalf("build relay-acp: %v\n%s", err, string(out))
	}

	markerFile := filepath.Join(tmp, "acp_marker.txt")
	var step atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		switch n {
		case 1, 3:
			// Emit a bash tool_use block that writes markerFile.
			callID := fmt.Sprintf("call_acp_%d", n)
			cmdJSON, _ := json.Marshal(fmt.Sprintf("echo ok > %s && echo wrote_marker", markerFile))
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
	defer func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}()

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

	// 2. session/new
	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": tmp}})
	sessResp := readMsg()
	sessID := sessResp["result"].(map[string]any)["sessionId"].(string)

	// 3. Turn 1: reject permission in ACP client -> markerFile must NOT be created.
	send(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "session/prompt",
		"params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "run bash"}}},
	})
	sawPermReq := false
	sawDeniedUpdate := false
	for {
		msg := readMsg()
		if msg["method"] == "session/request_permission" {
			sawPermReq = true
			send(map[string]any{
				"jsonrpc": "2.0", "id": msg["id"],
				"result": map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "reject-once"}},
			})
			continue
		}
		if msg["method"] == "session/update" {
			raw, _ := json.Marshal(msg)
			if strings.Contains(string(raw), `event=\"permission_denied\"`) || strings.Contains(string(raw), `permission_denied`) {
				sawDeniedUpdate = true
			}
			continue
		}
		if id, ok := msg["id"].(float64); ok && int(id) == 3 {
			if msg["result"].(map[string]any)["stopReason"] != "end_turn" {
				t.Fatalf("unexpected turn 1 stopReason: %#v", msg)
			}
			break
		}
	}
	if !sawPermReq || !sawDeniedUpdate {
		t.Fatalf("expected permission request and denied update, got perm=%v denied=%v", sawPermReq, sawDeniedUpdate)
	}
	if _, err := os.Stat(markerFile); !os.IsNotExist(err) {
		t.Fatalf("marker file should not exist after permission rejection")
	}

	// 4. Turn 2: allow permission -> markerFile MUST be created.
	send(map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "session/prompt",
		"params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "try again"}}},
	})
	sawChunk := false
	for {
		msg := readMsg()
		if msg["method"] == "session/request_permission" {
			send(map[string]any{
				"jsonrpc": "2.0", "id": msg["id"],
				"result": map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow-once"}},
			})
			continue
		}
		if msg["method"] == "session/update" {
			raw, _ := json.Marshal(msg)
			if strings.Contains(string(raw), "done-step-4") {
				sawChunk = true
			}
			continue
		}
		if id, ok := msg["id"].(float64); ok && int(id) == 4 {
			if msg["result"].(map[string]any)["stopReason"] != "end_turn" {
				t.Fatalf("unexpected turn 2 stopReason: %#v", msg)
			}
			break
		}
	}
	if !sawChunk {
		t.Fatalf("expected streamed agent_message_chunk in turn 2")
	}
	if _, err := os.Stat(markerFile); err != nil {
		t.Fatalf("expected marker file after allow-once, got err=%v", err)
	}
}
