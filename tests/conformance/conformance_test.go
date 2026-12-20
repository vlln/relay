package conformance_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

	"relay/ext/runtime"
	"relay/internal/trace"
	"relay/tests/testutil"
	"time"
)

var (
	relayBin   string
	shellBin   string
	compactBin string
)

func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "relay-conformance-*")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(tmp)

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		panic(err)
	}
	relayBin = filepath.Join(tmp, testutil.ExeName("relay"))
	shellBin = filepath.Join(tmp, testutil.ExeName("relay-tool-shell"))
	compactBin = filepath.Join(tmp, testutil.ExeName("relay-compact"))

	buildBin := func(pkg, out string) {
		cmd := exec.Command("go", "build", "-o", out, pkg)
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if b, err := cmd.CombinedOutput(); err != nil {
			panic(fmt.Sprintf("build %s: %v\n%s", pkg, err, string(b)))
		}
	}
	buildBin("./cmd/relay", relayBin)
	buildBin("./ext/relay-tool-shell", shellBin)
	buildBin("./ext/relay-compact", compactBin)

	os.Exit(m.Run())
}

type scriptedResp struct {
	delay time.Duration
	sse   string
}

type stubServer struct {
	srv      *httptest.Server
	mu       sync.Mutex
	requests []string
	queue    []scriptedResp
}

func newStubServer(t *testing.T, resps ...scriptedResp) *stubServer {
	t.Helper()
	st := &stubServer{queue: resps}
	st.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		st.mu.Lock()
		st.requests = append(st.requests, string(body))
		var resp scriptedResp
		if len(st.queue) > 0 {
			resp = st.queue[0]
			st.queue = st.queue[1:]
		}
		st.mu.Unlock()

		if resp.delay > 0 {
			time.Sleep(resp.delay)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for _, line := range strings.Split(resp.sse, "\n") {
			fmt.Fprintln(w, line)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	t.Cleanup(st.srv.Close)
	return st
}

func (s *stubServer) Requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.requests))
	copy(out, s.requests)
	return out
}

func anthropicTextSSE(id, text string, totalIn, totalOut int) string {
	return strings.Join([]string{
		fmt.Sprintf(`data: {"type":"message_start","message":{"id":%q,"usage":{"input_tokens":%d}}}`, id, totalIn),
		"",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"",
		fmt.Sprintf(`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%q}}`, text),
		"",
		fmt.Sprintf(`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":%d}}`, totalOut),
		"",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n")
}

func anthropicThinkingAndTextSSE(id, thinking, sig, text string) string {
	return strings.Join([]string{
		fmt.Sprintf(`data: {"type":"message_start","message":{"id":%q,"usage":{"input_tokens":10}}}`, id),
		"",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		"",
		fmt.Sprintf(`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":%q}}`, thinking),
		"",
		fmt.Sprintf(`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":%q}}`, sig),
		"",
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		"",
		fmt.Sprintf(`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":%q}}`, text),
		"",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":15}}`,
		"",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n")
}

func anthropicToolUseSSE(id, callID, name, inputJSON string) string {
	return strings.Join([]string{
		fmt.Sprintf(`data: {"type":"message_start","message":{"id":%q,"usage":{"input_tokens":20}}}`, id),
		"",
		fmt.Sprintf(`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":%q,"name":%q}}`, callID, name),
		"",
		fmt.Sprintf(`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":%q}}`, inputJSON),
		"",
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":10}}`,
		"",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n")
}

func openAIChatToolUseSSE(callID, name, argsJSON string) string {
	return strings.Join([]string{
		fmt.Sprintf(`data: {"id":"chat-1","choices":[{"delta":{"tool_calls":[{"index":0,"id":%q,"function":{"name":%q,"arguments":%q}}]}}]}`, callID, name, argsJSON),
		"",
		`data: {"id":"chat-1","choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
		"",
		`data: [DONE]`,
		"",
	}, "\n")
}

func openAIChatTextSSE(text string) string {
	return strings.Join([]string{
		fmt.Sprintf(`data: {"id":"chat-2","choices":[{"delta":{"content":%q}}]}`, text),
		"",
		`data: {"id":"chat-2","choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":5,"total_tokens":25}}`,
		"",
		`data: [DONE]`,
		"",
	}, "\n")
}

func openAIResponsesToolUseSSE(callID, name, argsJSON string) string {
	return strings.Join([]string{
		fmt.Sprintf(`data: {"type":"response.output_item.added","item":{"id":"item_1","type":"function_call","call_id":%q,"name":%q}}`, callID, name),
		"",
		fmt.Sprintf(`data: {"type":"response.function_call_arguments.delta","item_id":"item_1","delta":%q}`, argsJSON),
		"",
		fmt.Sprintf(`data: {"type":"response.output_item.done","item":{"id":"item_1","type":"function_call","call_id":%q,"name":%q,"arguments":%q}}`, callID, name, argsJSON),
		"",
		`data: {"type":"response.completed","response":{"id":"resp-1","status":"completed","usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`,
		"",
	}, "\n")
}

func openAIResponsesTextSSE(text string) string {
	return strings.Join([]string{
		fmt.Sprintf(`data: {"type":"response.output_text.delta","delta":%q}`, text),
		"",
		`data: {"type":"response.completed","response":{"id":"resp-2","status":"completed","usage":{"input_tokens":20,"output_tokens":5,"total_tokens":25}}}`,
		"",
	}, "\n")
}

func writeFrozenProfile(t *testing.T, dir, protocol, baseURL, model, system string, withShell bool) {
	t.Helper()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	manifest := map[string]any{
		"version": 3,
		"name":    "test-agent",
		"provider": map[string]any{
			"protocol": protocol,
			"base_url": baseURL,
			"model":    model,
		},
		"options": map[string]any{"max_tokens": 512},
	}
	if withShell {
		manifest["tools"] = []map[string]any{{
			"name":        "bash",
			"description": "run bash",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{"type": "string"},
				},
				"required": []string{"command"},
			},
		}}
	}
	b, _ := json.Marshal(manifest)
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), b, 0644); err != nil {
		t.Fatal(err)
	}
	if system != "" {
		if err := os.WriteFile(filepath.Join(dir, "system.md"), []byte(system), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

type rpcSession struct {
	t      *testing.T
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	events chan map[string]any
	done   chan error
	once   sync.Once
}

func startRPCSession(t *testing.T, profileDir, sessionDir string) *rpcSession {
	t.Helper()
	cmd := exec.Command(relayBin, "rpc", "--profile", profileDir, "--session", sessionDir)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s := &rpcSession{
		t:      t,
		cmd:    cmd,
		stdin:  stdin,
		events: make(chan map[string]any, 256),
		done:   make(chan error, 1),
	}
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var ev map[string]any
			if err := json.Unmarshal(sc.Bytes(), &ev); err == nil {
				s.events <- ev
			}
		}
		s.done <- cmd.Wait()
	}()
	s.waitForType("ready")
	t.Cleanup(func() { s.close() })
	return s
}

func (s *rpcSession) send(frame map[string]any) {
	b, _ := json.Marshal(frame)
	b = append(b, '\n')
	if _, err := s.stdin.Write(b); err != nil {
		s.t.Fatalf("write rpc frame: %v", err)
	}
}

func (s *rpcSession) waitForType(typ string) map[string]any {
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-s.events:
			if ev["type"] == typ {
				return ev
			}
		case <-deadline:
			s.t.Fatalf("timed out waiting for egress event %q", typ)
		}
	}
}

func (s *rpcSession) waitForID(id string) map[string]any {
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-s.events:
			if ev["id"] == id {
				return ev
			}
		case <-deadline:
			s.t.Fatalf("timed out waiting for egress id %q", id)
		}
	}
}

func (s *rpcSession) close() {
	s.once.Do(func() {
		_ = s.stdin.Close()
		select {
		case <-s.done:
		case <-time.After(3 * time.Second):
			_ = s.cmd.Process.Kill()
		}
	})
}

func TestFingerprintEnforcement(t *testing.T) {
	stub := newStubServer(t, scriptedResp{sse: anthropicTextSSE("m1", "ok", 10, 5)})
	tmp := t.TempDir()
	profDir := filepath.Join(tmp, "profile")
	sessDir := filepath.Join(tmp, "sess-fp")
	writeFrozenProfile(t, profDir, "anthropic", stub.srv.URL, "claude-test", "You are helpful.", false)

	s := startRPCSession(t, profDir, sessDir)
	s.send(map[string]any{"id": "1", "type": "append", "content": "hi"})
	s.send(map[string]any{"id": "2", "type": "run"})
	s.waitForType("turn_end")
	s.close()

	// Tamper 1 byte in system.md and verify resume fails non-zero.
	if err := os.WriteFile(filepath.Join(profDir, "system.md"), []byte("You are helpful!"), 0644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(relayBin, "rpc", "--profile", profDir, "--session", sessDir)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected fingerprint mismatch failure, got exit 0")
	}
	if !strings.Contains(string(out), "fingerprint mismatch") {
		t.Fatalf("expected fingerprint mismatch error, got: %s", string(out))
	}
}

func TestFourVerbsAndEphemeralProjection(t *testing.T) {
	stub := newStubServer(t,
		scriptedResp{delay: 120 * time.Millisecond, sse: anthropicTextSSE("m1", "step1-reply", 10, 5)},
		scriptedResp{sse: anthropicTextSSE("m2", "step2-reply", 20, 5)},
		scriptedResp{sse: anthropicTextSSE("m3", "step3-reply", 15, 5)},
	)
	tmp := t.TempDir()
	profDir := filepath.Join(tmp, "profile")
	sessDir := filepath.Join(tmp, "sess-eph")
	writeFrozenProfile(t, profDir, "anthropic", stub.srv.URL, "claude-test", "sys", false)

	s := startRPCSession(t, profDir, sessDir)

	// Append user + ephemeral env observation, then run.
	s.send(map[string]any{"id": "a1", "type": "append", "source": "user", "content": "check status"})
	s.waitForID("a1")
	s.send(map[string]any{"id": "a2", "type": "append", "source": "env:monitor", "ephemeral": true, "content": "CPU=99%"})
	// Capture the ephemeral entry ID from trace mirror.
	var ephID string
	for ephID == "" {
		ev := <-s.events
		if ev["type"] == "trace" {
			ent, _ := ev["entry"].(map[string]any)
			if ent["source"] == "env:monitor" {
				ephID, _ = ent["id"].(string)
			}
		}
	}

	s.send(map[string]any{"id": "r1", "type": "run"})
	s.waitForID("r1")

	// While running: checkout MUST return busy, while append MUST return ack(queued=true).
	s.send(map[string]any{"id": "chk-busy", "type": "checkout", "target_id": ephID})
	evBusy := s.waitForID("chk-busy")
	if evBusy["type"] != "error" || evBusy["code"] != "busy" {
		t.Fatalf("expected busy error on checkout during run, got %#v", evBusy)
	}
	s.send(map[string]any{"id": "a3", "type": "append", "source": "user", "content": "next turn"})
	evQueued := s.waitForID("a3")
	if evQueued["type"] != "ack" || evQueued["queued"] != true {
		t.Fatalf("expected ack(queued=true) during run, got %#v", evQueued)
	}
	s.waitForType("turn_end")

	// Run step 2 (will see "next turn" which was committed at turn 1 end, NOT ephemeral CPU=99%).
	s.send(map[string]any{"id": "r2", "type": "run"})
	s.waitForType("turn_end")

	// Checkout back to ephID (before step 1 action) and run step 3 -> ephemeral CPU=99% MUST reappear!
	s.send(map[string]any{"id": "chk-ok", "type": "checkout", "target_id": ephID})
	evChk := s.waitForID("chk-ok")
	if evChk["type"] != "ack" {
		t.Fatalf("expected checkout ack, got %#v", evChk)
	}
	s.send(map[string]any{"id": "r3", "type": "run"})
	s.waitForType("turn_end")

	reqs := stub.Requests()
	if len(reqs) != 3 {
		t.Fatalf("expected 3 provider requests, got %d", len(reqs))
	}
	if !strings.Contains(reqs[0], "CPU=99%") {
		t.Fatalf("step 1 should contain framed ephemeral event, got: %s", reqs[0])
	}
	if strings.Contains(reqs[1], "CPU=99%") {
		t.Fatalf("step 2 MUST omit consumed ephemeral event, got: %s", reqs[1])
	}
	if !strings.Contains(reqs[2], "CPU=99%") {
		t.Fatalf("step 3 after checkout MUST restore ephemeral event, got: %s", reqs[2])
	}
}

func TestExternalCompactionAndOperator(t *testing.T) {
	stub := newStubServer(t,
		scriptedResp{sse: anthropicTextSSE("m1", "old-reply", 500, 100)},
		scriptedResp{sse: anthropicTextSSE("m2", "post-compact-reply", 50, 20)},
	)
	tmp := t.TempDir()
	profDir := filepath.Join(tmp, "profile")
	sessDir := filepath.Join(tmp, "sess-compact")
	writeFrozenProfile(t, profDir, "anthropic", stub.srv.URL, "claude-test", "sys", false)

	s := startRPCSession(t, profDir, sessDir)
	s.send(map[string]any{"type": "append", "content": "ANCIENT_SECRET_MESSAGE"})
	s.send(map[string]any{"type": "run"})

	var egressLog bytes.Buffer
	for {
		ev := <-s.events
		b, _ := json.Marshal(ev)
		egressLog.Write(b)
		egressLog.WriteByte('\n')
		if ev["type"] == "turn_end" {
			break
		}
	}

	// Run real external relay-compact binary on the egress stream.
	opCmd := exec.Command(compactBin, "--threshold", "200", "--summary", "SUMMARY_OF_OLD_WORK")
	opCmd.Stdin = &egressLog
	opOut, err := opCmd.Output()
	if err != nil {
		t.Fatalf("relay-compact failed: %v", err)
	}
	var compactFrame map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(opOut), &compactFrame); err != nil {
		t.Fatalf("parse relay-compact output %q: %v", string(opOut), err)
	}
	compactFrame["id"] = "cmp-1"
	s.send(compactFrame)
	if ev := s.waitForID("cmp-1"); ev["type"] != "ack" {
		t.Fatalf("expected ack for compaction, got %#v", ev)
	}

	s.send(map[string]any{"type": "append", "content": "fresh question"})
	s.send(map[string]any{"type": "run"})
	s.waitForType("turn_end")

	reqs := stub.Requests()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(reqs))
	}
	if strings.Contains(reqs[1], "ANCIENT_SECRET_MESSAGE") {
		t.Fatalf("compacted request should omit ancient message, got: %s", reqs[1])
	}
	if !strings.Contains(reqs[1], "SUMMARY_OF_OLD_WORK") {
		t.Fatalf("compacted request should contain summary, got: %s", reqs[1])
	}
	// On-disk trace must still retain full lossless history.
	rawTrace, _ := os.ReadFile(filepath.Join(sessDir, "records", "main.jsonl"))
	if !strings.Contains(string(rawTrace), "ANCIENT_SECRET_MESSAGE") {
		t.Fatalf("events.jsonl must remain lossless after compaction")
	}
}

func TestCrossProfileFork(t *testing.T) {
	stub := newStubServer(t,
		scriptedResp{sse: anthropicThinkingAndTextSSE("m1", "deep thought", "enc-sig-xyz", "hello from claude")},
		scriptedResp{sse: openAIChatTextSSE("hello from openai")},
	)
	tmp := t.TempDir()
	profA := filepath.Join(tmp, "profA")
	profB := filepath.Join(tmp, "profB")
	sessA := filepath.Join(tmp, "sessA")
	sessB := filepath.Join(tmp, "sessB")
	writeFrozenProfile(t, profA, "anthropic", stub.srv.URL, "claude-test", "sysA", false)
	writeFrozenProfile(t, profB, "openai_chat", stub.srv.URL, "gpt-test", "sysB", false)

	sA := startRPCSession(t, profA, sessA)
	sA.send(map[string]any{"type": "append", "content": "start"})
	sA.send(map[string]any{"type": "run"})
	sA.waitForType("turn_end")
	sA.close()

	hashBefore := fileSHA256(t, filepath.Join(sessA, "records", "main.jsonl"))

	forkCmd := exec.Command(relayBin, "fork", "--from", sessA, "--to", sessB, "--profile", profB)
	forkOut, err := forkCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("relay fork failed: %v\n%s", err, string(forkOut))
	}
	var forkRes map[string]any
	if err := json.Unmarshal(forkOut, &forkRes); err != nil {
		t.Fatalf("parse fork result: %v", err)
	}
	if forkRes["parent_session"] != "sessA" || forkRes["fork_boundary"] == "" || forkRes["forked_from"] == "" {
		t.Fatalf("unexpected fork metadata: %#v", forkRes)
	}

	// Parent trace must be untouched bit-for-bit.
	if hashAfter := fileSHA256(t, filepath.Join(sessA, "records", "main.jsonl")); hashBefore != hashAfter {
		t.Fatalf("parent events.jsonl mutated during fork")
	}

	// Encrypted thinking signature must be stripped at fork boundary.
	rawB, _ := os.ReadFile(filepath.Join(sessB, "records", "main.jsonl"))
	if strings.Contains(string(rawB), "enc-sig-xyz") {
		t.Fatalf("forked trace should have stripped encrypted thinking signature")
	}

	// Resuming sessB with profB must succeed.
	sB := startRPCSession(t, profB, sessB)
	sB.send(map[string]any{"type": "append", "content": "continue on openai"})
	sB.send(map[string]any{"type": "run"})
	ev := sB.waitForType("turn_end")
	if ev["status"] != "completed" {
		t.Fatalf("expected completed turn on forked session, got %#v", ev)
	}
}

func TestAllDirectVendorProtocolsAndShellTool(t *testing.T) {
	cases := []struct {
		protocol string
		resps    []scriptedResp
	}{
		{
			protocol: "anthropic",
			resps: []scriptedResp{
				{sse: anthropicToolUseSSE("a1", "call_1", "bash", `{"command":"echo relay-v2-ok"}`)},
				{sse: anthropicTextSSE("a2", "done-anthropic", 30, 10)},
			},
		},
		{
			protocol: "openai_chat",
			resps: []scriptedResp{
				{sse: openAIChatToolUseSSE("call_2", "bash", `{"command":"echo relay-v2-ok"}`)},
				{sse: openAIChatTextSSE("done-openai-chat")},
			},
		},
		{
			protocol: "openai_responses",
			resps: []scriptedResp{
				{sse: openAIResponsesToolUseSSE("call_3", "bash", `{"command":"echo relay-v2-ok"}`)},
				{sse: openAIResponsesTextSSE("done-openai-responses")},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.protocol, func(t *testing.T) {
			stub := newStubServer(t, tc.resps...)
			tmp := t.TempDir()
			profDir := filepath.Join(tmp, "prof")
			sessDir := filepath.Join(tmp, "sess")
			writeFrozenProfile(t, profDir, tc.protocol, stub.srv.URL, "model-x", "sys", true)

			reg := runtime.NewRegistry()
			reg.RegisterExternal("", runtime.ExternalToolConfig{Name: "shell", Command: shellBin, TimeoutMs: 10000, Tools: []string{"bash"}})
			defer reg.Close()

			s := startRPCSession(t, profDir, sessDir)
			s.send(map[string]any{"type": "append", "content": "run echo"})
			s.send(map[string]any{"type": "run"})

			var sawDelta bool
			for {
				ev := <-s.events
				if ev["type"] == "delta" {
					sawDelta = true
				}
				if ev["type"] == "turn_end" {
					if ev["status"] == "awaiting_tool" {
						rawTools, _ := json.Marshal(ev["pending_tool_uses"])
						var toolUses []trace.Block
						_ = json.Unmarshal(rawTools, &toolUses)
						results, _ := reg.Execute(context.Background(), toolUses, nil, nil)
						s.send(map[string]any{"type": "append", "source": "tool", "content": results})
						s.send(map[string]any{"type": "run"})
						continue
					}
					if ev["status"] != "completed" {
						t.Fatalf("protocol %s failed: %#v", tc.protocol, ev)
					}
					break
				}
			}
			if !sawDelta {
				t.Fatalf("expected streaming delta events for %s", tc.protocol)
			}
			reqs := stub.Requests()
			if len(reqs) != 2 || !strings.Contains(reqs[1], "relay-v2-ok") {
				t.Fatalf("expected tool output in 2nd request for %s, got: %#v", tc.protocol, reqs)
			}
		})
	}
}

func TestBuildDeterminismAndChatCLI(t *testing.T) {
	stub := newStubServer(t,
		scriptedResp{sse: anthropicTextSSE("m1", "reply-one", 10, 5)},
		scriptedResp{sse: anthropicTextSSE("m2", "reply-two", 10, 5)},
	)
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src-agent")
	_ = os.MkdirAll(filepath.Join(srcDir, "SYSTEM.d"), 0755)
	_ = os.WriteFile(filepath.Join(srcDir, "SYSTEM.d", "01-role.md"), []byte("Role A"), 0644)
	_ = os.WriteFile(filepath.Join(srcDir, "SYSTEM.d", "02-rules.md"), []byte("Rule B"), 0644)
	manifest := map[string]any{
		"version": 3,
		"name":    "built",
		"provider": map[string]any{
			"protocol": "anthropic",
			"base_url": stub.srv.URL,
			"model":    "claude-test",
		},
	}
	mb, _ := json.Marshal(manifest)
	_ = os.WriteFile(filepath.Join(srcDir, "manifest.json"), mb, 0644)

	out1 := filepath.Join(tmp, "out1")
	out2 := filepath.Join(tmp, "out2")
	b1, err := exec.Command(relayBin, "build", "--src", srcDir, "--out", out1).CombinedOutput()
	if err != nil {
		t.Fatalf("build 1 failed: %v\n%s", err, string(b1))
	}
	b2, err := exec.Command(relayBin, "build", "--src", srcDir, "--out", out2).CombinedOutput()
	if err != nil {
		t.Fatalf("build 2 failed: %v\n%s", err, string(b2))
	}
	var r1, r2 map[string]string
	_ = json.Unmarshal(b1, &r1)
	_ = json.Unmarshal(b2, &r2)
	if r1["profile_fingerprint"] == "" || r1["profile_fingerprint"] != r2["profile_fingerprint"] {
		t.Fatalf("non-deterministic build fingerprint: %v vs %v", r1, r2)
	}

	// Drive `relay chat` end-to-end with /fork and /quit.
	sess1 := filepath.Join(tmp, "chat-s1")
	sess2 := filepath.Join(tmp, "chat-s2")
	chatCmd := exec.Command(relayBin, "chat", "--profile", out1, "--session", sess1)
	chatCmd.Stdin = strings.NewReader(fmt.Sprintf("hello\n/fork %s %s\nhello again\n/quit\n", out2, sess2))
	chatOut, err := chatCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("relay chat failed: %v\n%s", err, string(chatOut))
	}
	if !strings.Contains(string(chatOut), "reply-one") || !strings.Contains(string(chatOut), "[forked]") || !strings.Contains(string(chatOut), "reply-two") {
		t.Fatalf("unexpected chat output: %s", string(chatOut))
	}
}

func fileSHA256(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
