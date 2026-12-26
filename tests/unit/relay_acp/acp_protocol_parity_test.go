package relay_acp_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"relay/tests/testutil"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

const tinyPNG1x1Base64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="

func writeSSEText(w http.ResponseWriter, id, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	fl := w.(http.Flusher)
	bText, _ := json.Marshal(text)
	fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":%q,\"usage\":{\"input_tokens\":5}}}\n\n", id)
	fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
	fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%s}}\n\n", string(bText))
	fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
	fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
	fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	fl.Flush()
}

func writeSSEToolUse(w http.ResponseWriter, id, callID, toolName string, input map[string]any) {
	w.Header().Set("Content-Type", "text/event-stream")
	fl := w.(http.Flusher)
	inBytes, _ := json.Marshal(input)
	partial, _ := json.Marshal(string(inBytes))
	fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":%q,\"usage\":{\"input_tokens\":5}}}\n\n", id)
	fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":%q,\"name\":%q,\"input\":{}}}\n\n", callID, toolName)
	fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":%s}}\n\n", string(partial))
	fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
	fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":8}}\n\n")
	fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	fl.Flush()
}

// TestACPInitializeCapabilitiesAndCWDValidation verifies that `initialize` advertises
// accurate promptCapabilities and `session/new` rejects non-existent cwd paths with -32602.
func TestACPInitializeCapabilitiesAndCWDValidation(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	sessionsDir := filepath.Join(tmp, "sessions")

	cmd := exec.Command(relayBin, "acp", "--sessions-dir", sessionsDir, "--auto-approve")
	cmd.Env = append(os.Environ(), "ANTHROPIC_API_KEY=test-key", "RELAY_HOME="+filepath.Join(tmp, "home"))
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close(); _ = cmd.Wait() }()

	sc := bufio.NewScanner(stdout)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = stdin.Write(append(b, '\n'))
	}
	readResp := func(wantID float64) map[string]any {
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Fatalf("invalid json: %v", err)
			}
			if id, ok := m["id"].(float64); ok && id == wantID {
				return m
			}
		}
		t.Fatalf("EOF waiting for id %v", wantID)
		return nil
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	initResp := readResp(1)
	res, _ := initResp["result"].(map[string]any)
	caps, _ := res["agentCapabilities"].(map[string]any)
	if caps["loadSession"] != true {
		t.Fatalf("expected loadSession=true, got %#v", caps)
	}
	pc, _ := caps["promptCapabilities"].(map[string]any)
	if pc["embeddedContext"] != true || pc["image"] != true || pc["audio"] != false {
		t.Fatalf("unexpected promptCapabilities: %#v", pc)
	}

	badCWD := filepath.Join(tmp, "does-not-exist")
	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": badCWD}})
	newResp := readResp(2)
	errObj, _ := newResp["error"].(map[string]any)
	if errObj == nil || errObj["code"] != float64(-32602) {
		t.Fatalf("expected -32602 for invalid cwd, got %#v", newResp)
	}
	if entries, err := os.ReadDir(sessionsDir); err == nil && len(entries) > 0 {
		t.Fatalf("expected no orphan session dir on invalid cwd, found %d entries", len(entries))
	}
}

// TestACPPromptResourceLinkImageAndAudioRejection verifies that `resource_link` and `image`
// blocks work standalone, images replay on `session/load`, and unsupported `audio` is rejected.
func TestACPPromptResourceLinkImageAndAudioRejection(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkedFile := filepath.Join(workDir, "notes.txt")
	if err := os.WriteFile(linkedFile, []byte("LINKED_FILE_SENTINEL_42\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var bodies []string
	var step atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		n := step.Add(1)
		writeSSEText(w, fmt.Sprintf("m%d", n), fmt.Sprintf("ack-%d", n))
	}))
	defer stub.Close()

	sessionsDir := filepath.Join(tmp, "sessions")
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
	defer func() { _ = stdin.Close(); _ = cmd.Wait() }()

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = stdin.Write(append(b, '\n'))
	}
	readUntil := func(wantID float64) (map[string]any, []map[string]any) {
		var updates []map[string]any
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Fatalf("invalid json: %v", err)
			}
			if m["method"] == "session/update" {
				if p, ok := m["params"].(map[string]any); ok {
					if u, ok := p["update"].(map[string]any); ok {
						updates = append(updates, u)
					}
				}
				continue
			}
			if id, ok := m["id"].(float64); ok && id == wantID {
				return m, updates
			}
		}
		t.Fatalf("EOF waiting for id %v", wantID)
		return nil, nil
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	readUntil(1)
	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": workDir}})
	newResp, _ := readUntil(2)
	sessID := newResp["result"].(map[string]any)["sessionId"].(string)

	// 1) Standalone resource_link prompt must succeed and forward file content.
	send(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "session/prompt",
		"params": map[string]any{
			"sessionId": sessID,
			"prompt": []map[string]any{{
				"type":     "resource_link",
				"uri":      (&url.URL{Scheme: "file", Path: filepath.ToSlash(linkedFile)}).String(),
				"name":     "notes.txt",
				"mimeType": "text/plain",
			}},
		},
	})
	resp3, _ := readUntil(3)
	if resp3["error"] != nil {
		t.Fatalf("resource_link prompt failed: %#v", resp3["error"])
	}

	// 2) Standalone image prompt must succeed and forward image block to provider.
	send(map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "session/prompt",
		"params": map[string]any{
			"sessionId": sessID,
			"prompt": []map[string]any{{
				"type":     "image",
				"mimeType": "image/png",
				"data":     tinyPNG1x1Base64,
			}},
		},
	})
	resp4, _ := readUntil(4)
	if resp4["error"] != nil {
		t.Fatalf("image prompt failed: %#v", resp4["error"])
	}

	// 3) Standalone audio prompt must return explicit -32602 error, not empty prompt.
	send(map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "session/prompt",
		"params": map[string]any{
			"sessionId": sessID,
			"prompt":    []map[string]any{{"type": "audio", "mimeType": "audio/wav", "data": "AAAA"}},
		},
	})
	resp5, _ := readUntil(5)
	err5, _ := resp5["error"].(map[string]any)
	if err5 == nil || err5["code"] != float64(-32602) || !strings.Contains(fmt.Sprint(err5["message"]), "audio") {
		t.Fatalf("expected explicit unsupported audio error, got %#v", resp5)
	}

	mu.Lock()
	if len(bodies) < 2 {
		t.Fatalf("expected 2 provider requests, got %d", len(bodies))
	}
	if !strings.Contains(bodies[0], "LINKED_FILE_SENTINEL_42") {
		t.Fatalf("expected resource_link file content in provider request 1, got: %s", bodies[0])
	}
	if !strings.Contains(bodies[1], tinyPNG1x1Base64) || !strings.Contains(bodies[1], `"type":"image"`) {
		t.Fatalf("expected base64 image block in provider request 2, got: %s", bodies[1])
	}
	mu.Unlock()

	// 4) Reload session and verify image chunk is replayed.
	send(map[string]any{"jsonrpc": "2.0", "id": 6, "method": "session/load", "params": map[string]any{"sessionId": sessID, "cwd": workDir}})
	loadResp, loadUpdates := readUntil(6)
	if loadResp["error"] != nil {
		t.Fatalf("session/load failed: %#v", loadResp["error"])
	}
	sawReplayedImage := false
	for _, u := range loadUpdates {
		if u["sessionUpdate"] == "user_message_chunk" {
			if c, ok := u["content"].(map[string]any); ok && c["type"] == "image" && c["data"] == tinyPNG1x1Base64 {
				sawReplayedImage = true
			}
		}
	}
	if !sawReplayedImage {
		t.Fatalf("expected session/load to replay user image chunk, updates=%#v", loadUpdates)
	}
}

// TestACPHooksNestedAgentsAndSkillCommands verifies feature parity with relay chat:
// Layer 2 hooks (pre_tool_use, post_tool_use, turn_end), nested AGENTS.md injection,
// and /skill:<name> discovery + expansion.
func TestACPHooksNestedAgentsAndSkillCommands(t *testing.T) {
	testutil.SkipIfWindowsNoShell(t, "hook commands use POSIX sh syntax")
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	subDir := filepath.Join(workDir, "sub")
	skillDir := filepath.Join(workDir, ".agents", "skills", "demo")
	relayDir := filepath.Join(workDir, ".relay")
	for _, d := range []string{subDir, skillDir, relayDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(subDir, "hello.txt"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "AGENTS.md"), []byte("NESTED_AGENTS_PARITY_SENTINEL\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: demo\ndescription: Demo parity skill\n---\nSKILL_PARITY_BODY_SENTINEL\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	hookLog := filepath.Join(tmp, "hooks.log")
	hooksJSON := fmt.Sprintf(`{
  "hooks": {
    "pre_tool_use": [
      {"matcher": "bash", "command": "echo PRE_BASH >> %s; exit 1"},
      {"matcher": "edit", "command": "echo PRE_EDIT >> %s"}
    ],
    "post_tool_use": [
      {"matcher": "edit", "command": "echo POST_EDIT >> %s"}
    ],
    "turn_end": [
      {"command": "echo TURN_END >> %s"}
    ]
  }
}`, hookLog, hookLog, hookLog, hookLog)
	if err := os.WriteFile(filepath.Join(relayDir, "config.json"), []byte(hooksJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var bodies []string
	var step atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		switch step.Add(1) {
		case 1:
			writeSSEToolUse(w, "m1", "call_edit_1", "edit", map[string]any{
				"path":  "sub/hello.txt",
				"edits": []map[string]any{{"oldText": "world", "newText": "ACP"}},
			})
		case 2:
			writeSSEToolUse(w, "m2", "call_bash_1", "bash", map[string]any{
				"command": "echo should-be-blocked-by-hook",
			})
		case 3:
			writeSSEText(w, "m3", "tools done")
		default:
			writeSSEText(w, "m4", "skill done")
		}
	}))
	defer stub.Close()

	sessionsDir := filepath.Join(tmp, "sessions")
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
	defer func() { _ = stdin.Close(); _ = cmd.Wait() }()

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = stdin.Write(append(b, '\n'))
	}
	readUntil := func(wantID float64) (map[string]any, []map[string]any) {
		var updates []map[string]any
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Fatalf("invalid json: %v", err)
			}
			if m["method"] == "session/update" {
				if p, ok := m["params"].(map[string]any); ok {
					if u, ok := p["update"].(map[string]any); ok {
						updates = append(updates, u)
					}
				}
				continue
			}
			if id, ok := m["id"].(float64); ok && id == wantID {
				return m, updates
			}
		}
		t.Fatalf("EOF waiting for id %v", wantID)
		return nil, nil
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	readUntil(1)
	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": workDir}})
	newResp, _ := readUntil(2)
	sessID := newResp["result"].(map[string]any)["sessionId"].(string)

	// Run turn 1: edit sub/hello.txt (triggers nested AGENTS.md + hooks) + bash (blocked by pre_tool_use hook).
	send(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "session/prompt",
		"params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "edit and run"}}},
	})
	resp3, updates3 := readUntil(3)
	if resp3["error"] != nil {
		t.Fatalf("turn 1 failed: %#v", resp3["error"])
	}

	// Verify available_commands_update advertised skill:demo.
	sawSkillCmd := false
	for _, u := range updates3 {
		if u["sessionUpdate"] == "available_commands_update" {
			raw, _ := json.Marshal(u)
			if strings.Contains(string(raw), `"name":"skill:demo"`) {
				sawSkillCmd = true
			}
		}
	}
	if !sawSkillCmd {
		t.Fatalf("expected available_commands_update to advertise skill:demo, updates=%#v", updates3)
	}

	// Run turn 2: invoke /skill:demo explicitly.
	send(map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "session/prompt",
		"params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "/skill:demo execute now"}}},
	})
	resp4, _ := readUntil(4)
	if resp4["error"] != nil {
		t.Fatalf("turn 2 (/skill:demo) failed: %#v", resp4["error"])
	}

	mu.Lock()
	if len(bodies) < 4 {
		t.Fatalf("expected 4 provider requests, got %d", len(bodies))
	}
	if !strings.Contains(bodies[1], "NESTED_AGENTS_PARITY_SENTINEL") {
		t.Fatalf("expected nested sub/AGENTS.md in request 2, got: %s", bodies[1])
	}
	if !strings.Contains(bodies[3], "SKILL_PARITY_BODY_SENTINEL") || !strings.Contains(bodies[3], "execute now") {
		t.Fatalf("expected expanded /skill:demo in request 4, got: %s", bodies[3])
	}
	mu.Unlock()

	logBytes, err := os.ReadFile(hookLog)
	if err != nil {
		t.Fatalf("expected hook log to exist: %v", err)
	}
	logStr := string(logBytes)
	for _, want := range []string{"PRE_EDIT", "POST_EDIT", "PRE_BASH", "TURN_END"} {
		if !strings.Contains(logStr, want) {
			t.Fatalf("missing hook marker %q in hook log:\n%s", want, logStr)
		}
	}
}

// TestACPRichToolCallDiffCumulativeProgressAndStructuredErrors verifies rich ACP v1
// tool_call metadata (kind, title, locations, diff), cumulative onProgress streaming,
// permission request metadata, and structured provider 429 error reporting.
func TestACPRichToolCallDiffCumulativeProgressAndStructuredErrors(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(workDir, "app.txt")
	if err := os.WriteFile(targetFile, []byte("hello old\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var step atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch step.Add(1) {
		case 1:
			writeSSEToolUse(w, "m1", "call_edit_1", "edit", map[string]any{
				"path":  "app.txt",
				"edits": []map[string]any{{"oldText": "old", "newText": "new"}},
			})
		case 2:
			writeSSEToolUse(w, "m2", "call_bash_1", "bash", map[string]any{
				"command": "echo FIRST_PART; sleep 0.2; echo SECOND_PART",
			})
		case 3:
			writeSSEText(w, "m3", "all done")
		default:
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Too many requests"}}`))
		}
	}))
	defer stub.Close()

	sessionsDir := filepath.Join(tmp, "sessions")
	cmd := exec.Command(relayBin, "acp", "--tool-sets", "pi", "--sessions-dir", sessionsDir)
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
	defer func() { _ = stdin.Close(); _ = cmd.Wait() }()

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = stdin.Write(append(b, '\n'))
	}

	var permReq map[string]any
	readUntil := func(wantID float64) (map[string]any, []map[string]any) {
		var updates []map[string]any
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Fatalf("invalid json: %v", err)
			}
			if m["method"] == "session/request_permission" {
				if permReq == nil {
					permReq = m["params"].(map[string]any)
				}
				send(map[string]any{
					"jsonrpc": "2.0", "id": m["id"],
					"result": map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow-once"}},
				})
				continue
			}
			if m["method"] == "session/update" {
				if p, ok := m["params"].(map[string]any); ok {
					if u, ok := p["update"].(map[string]any); ok {
						updates = append(updates, u)
					}
				}
				continue
			}
			if id, ok := m["id"].(float64); ok && id == wantID {
				return m, updates
			}
		}
		t.Fatalf("EOF waiting for id %v", wantID)
		return nil, nil
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	readUntil(1)
	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": workDir}})
	newResp, _ := readUntil(2)
	sessID := newResp["result"].(map[string]any)["sessionId"].(string)

	send(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "session/prompt",
		"params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "edit and stream"}}},
	})
	resp3, updates3 := readUntil(3)
	if resp3["error"] != nil {
		t.Fatalf("turn 1 failed: %#v", resp3["error"])
	}

	// Verify permission request had rich kind/title/locations/diff.
	if permReq == nil {
		t.Fatal("expected session/request_permission")
	}
	permTC, _ := permReq["toolCall"].(map[string]any)
	if permTC["kind"] != "edit" || permTC["title"] != "Edit app.txt" {
		t.Fatalf("expected rich permission toolCall, got %#v", permTC)
	}
	permRaw, _ := json.Marshal(permTC)
	foundLoc := false
	if locs, ok := permTC["locations"].([]any); ok {
		for _, l := range locs {
			if m, ok := l.(map[string]any); ok {
				if lp, _ := m["path"].(string); filepath.Clean(lp) == filepath.Clean(targetFile) {
					foundLoc = true
				}
			}
		}
	}
	if !strings.Contains(string(permRaw), `"type":"diff"`) || !foundLoc {
		t.Fatalf("expected diff and location in permission toolCall, got %s", string(permRaw))
	}

	// Verify completed edit tool_call_update has diff and cumulative bash progress contains both parts.
	sawEditDiff := false
	sawCumulativeProgress := false
	for _, u := range updates3 {
		if u["sessionUpdate"] == "tool_call_update" && u["toolCallId"] == "call_edit_1" && u["status"] == "completed" {
			raw, _ := json.Marshal(u)
			if strings.Contains(string(raw), `"type":"diff"`) && strings.Contains(string(raw), `"oldText":"hello old\n"`) && strings.Contains(string(raw), `"newText":"hello new\n"`) {
				sawEditDiff = true
			}
		}
		if u["sessionUpdate"] == "tool_call_update" && u["toolCallId"] == "call_bash_1" && u["status"] == "in_progress" {
			raw, _ := json.Marshal(u)
			if strings.Contains(string(raw), "FIRST_PART") && strings.Contains(string(raw), "SECOND_PART") {
				sawCumulativeProgress = true
			}
		}
	}
	if !sawEditDiff {
		t.Fatalf("expected completed edit tool_call_update to carry native diff block")
	}
	if !sawCumulativeProgress {
		t.Fatalf("expected cumulative in_progress bash output containing both FIRST_PART and SECOND_PART")
	}

	// Verify HTTP 429 returns readable message + structured error.data.
	send(map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "session/prompt",
		"params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "trigger 429"}}},
	})
	resp4, _ := readUntil(4)
	err4, _ := resp4["error"].(map[string]any)
	if err4 == nil {
		t.Fatalf("expected 429 error, got %#v", resp4)
	}
	msg4 := fmt.Sprint(err4["message"])
	if !strings.Contains(msg4, "Rate limit exceeded") || strings.Contains(msg4, `{"type":"error"`) {
		t.Fatalf("expected human-readable rate limit error without raw JSON, got %q", msg4)
	}
	data4, _ := err4["data"].(map[string]any)
	if data4 == nil || data4["retryable"] != true {
		t.Fatalf("expected structured error.data with retryable=true, got %#v", err4)
	}
}
