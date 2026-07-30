// Package e2e runs black-box end-to-end tests against the built relay binary.
// Each test builds a hermetic environment: a fake OpenAI-responses model server
// on 127.0.0.1, a temporary RELAY_HOME, and a relay subprocess driven over the
// rpc stdin/stdout JSONL protocol. Synchronization uses id-paired ready/result
// frames, never sleeps.
package e2e

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// relayBin is built once by TestMain and shared by all tests.
var relayBin string

// repoRoot is the absolute path of the repository root.
var repoRoot string

const frameTimeout = 15 * time.Second

func TestMain(m *testing.M) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		fmt.Fprintf(os.Stderr, "resolve repo root: %v\n", err)
		os.Exit(1)
	}
	repoRoot = root

	binDir, err := os.MkdirTemp("", "relay-e2e-bin-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "mktemp for relay binary: %v\n", err)
		os.Exit(1)
	}
	defer os.RemoveAll(binDir)

	relayBin = filepath.Join(binDir, "relay")
	build := exec.Command("go", "build", "-o", relayBin, "./cmd/relay")
	build.Dir = repoRoot
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build relay: %v\n%s\n", err, out)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// ── Fake model server ───────────────────────────────────────────────────

// fakeModelServer answers POST /v1/responses with a canned SSE stream. Each
// call consumes the next configured text; the last text repeats.
// delay（可选）让每次响应变慢，用于 busy/cancel 场景；failStatus（可选，如
// 500）让所有请求返回该 HTTP 错误，用于模型故障场景。
type fakeModelServer struct {
	srv *httptest.Server

	mu         sync.Mutex
	texts      []string
	calls      int
	delay      time.Duration
	failStatus int
}

func newFakeModelServer(t *testing.T, texts ...string) *fakeModelServer {
	t.Helper()
	fm := &fakeModelServer{texts: texts}
	fm.srv = httptest.NewServer(http.HandlerFunc(fm.handle))
	t.Cleanup(fm.srv.Close)
	return fm
}

func (fm *fakeModelServer) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	fm.mu.Lock()
	text := "fake reply"
	if fm.calls < len(fm.texts) {
		text = fm.texts[fm.calls]
	}
	fm.calls++
	delay := fm.delay
	failStatus := fm.failStatus
	fm.mu.Unlock()

	if delay > 0 {
		time.Sleep(delay)
	}
	if failStatus != 0 {
		http.Error(w, "model unavailable", failStatus)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	events := []map[string]any{
		{"type": "response.created", "response": map[string]any{"id": "resp_e2e", "model": "fake-model"}},
		{"type": "response.output_text.delta", "delta": text},
		{"type": "response.completed", "response": map[string]any{
			"id": "resp_e2e", "model": "fake-model", "status": "completed",
			"usage": map[string]any{"input_tokens": 1, "output_tokens": 5},
		}},
	}
	for _, event := range events {
		data, _ := json.Marshal(event)
		fmt.Fprintf(w, "data: %s\n\n", data)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (fm *fakeModelServer) callCount() int {
	fm.mu.Lock()
	defer fm.mu.Unlock()
	return fm.calls
}

// ── Hermetic environment ────────────────────────────────────────────────

// e2eEnv is a self-contained RELAY_HOME plus its fake model server.
type e2eEnv struct {
	home         string
	sessionsRoot string
	model        *fakeModelServer
}

func newE2EEnv(t *testing.T, texts ...string) *e2eEnv {
	t.Helper()
	home := t.TempDir()
	agentsDst := filepath.Join(home, "agents")
	modelsDir := filepath.Join(home, "models")
	if err := os.MkdirAll(agentsDst, 0755); err != nil {
		t.Fatalf("mkdir agents: %v", err)
	}
	if err := os.MkdirAll(modelsDir, 0755); err != nil {
		t.Fatalf("mkdir models: %v", err)
	}
	cp := exec.Command("cp", "-R", filepath.Join(repoRoot, "agents")+"/.", agentsDst)
	if out, err := cp.CombinedOutput(); err != nil {
		t.Fatalf("copy agent profiles: %v\n%s", err, out)
	}

	fm := newFakeModelServer(t, texts...)
	modelTarget := func() map[string]any {
		return map[string]any{
			"protocol":  "openai-responses",
			"baseURL":   fm.srv.URL + "/v1",
			"model":     "fake-model",
			"apiKeyEnv": "RELAY_E2E_API_KEY",
			"timeoutMs": 30000,
			"capabilities": map[string]any{
				"tools": true, "reasoning": true, "vision": false, "promptCache": false,
				"supportedReasoningLevels": []string{"low", "high"},
			},
			"limits": map[string]any{
				"contextWindow": 128000, "maxOutputTokens": 4096,
			},
		}
	}
	registry := map[string]any{
		"models": map[string]any{
			"reasoning-large": modelTarget(),
			// 第二 alias 供 set_config_option 切换测试（AC-0006）。
			"reasoning-small": modelTarget(),
		},
	}
	data, err := json.Marshal(registry)
	if err != nil {
		t.Fatalf("marshal registry: %v", err)
	}
	if err := os.WriteFile(filepath.Join(modelsDir, "registry.json"), data, 0644); err != nil {
		t.Fatalf("write registry: %v", err)
	}
	return &e2eEnv{home: home, sessionsRoot: filepath.Join(home, "sessions"), model: fm}
}

// ── RPC client ──────────────────────────────────────────────────────────

// frameResult is one stdout line from the relay subprocess.
type frameResult struct {
	frame map[string]any
	raw   string
	err   error
}

// rpcClient drives one relay subprocess over the rpc JSONL protocol.
type rpcClient struct {
	t      *testing.T
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr *bytes.Buffer
	frames chan frameResult

	reqSeq    int
	sessionID string
}

// start launches relay in rpc mode. Pass "--agent", "base" to create a session
// or "--session", id to resume one.
func (env *e2eEnv) start(t *testing.T, args ...string) *rpcClient {
	t.Helper()
	fullArgs := append([]string{"--mode", "rpc"}, args...)
	cmd := exec.Command(relayBin, fullArgs...)
	cmd.Env = append(os.Environ(),
		"RELAY_HOME="+env.home,
		"RELAY_E2E_API_KEY=dummy",
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	stderr := &bytes.Buffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start relay: %v", err)
	}
	c := &rpcClient{
		t:      t,
		cmd:    cmd,
		stdin:  stdin,
		stderr: stderr,
		frames: make(chan frameResult, 4096),
	}
	go c.readFrames(stdout)
	t.Cleanup(c.kill)
	return c
}

func (c *rpcClient) readFrames(r io.Reader) {
	defer close(c.frames)
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 1024*1024), 4*1024*1024)
	for scanner.Scan() {
		raw := scanner.Text()
		var frame map[string]any
		if err := json.Unmarshal([]byte(raw), &frame); err != nil {
			c.frames <- frameResult{raw: raw, err: err}
			continue
		}
		c.frames <- frameResult{frame: frame, raw: raw}
	}
	if err := scanner.Err(); err != nil {
		c.frames <- frameResult{err: err}
	}
}

// readFrame returns the next egress frame, failing the test on timeout or a
// closed stream. All frame reads in this package go through here so no test
// can hang indefinitely.
func (c *rpcClient) readFrame() map[string]any {
	c.t.Helper()
	select {
	case res, ok := <-c.frames:
		if !ok {
			c.t.Fatalf("egress stream closed unexpectedly (stderr: %s)", c.stderr.String())
		}
		if res.err != nil {
			c.t.Fatalf("invalid egress frame %q: %v", res.raw, res.err)
		}
		return res.frame
	case <-time.After(frameTimeout):
		c.t.Fatalf("timeout waiting for egress frame (stderr: %s)", c.stderr.String())
		return nil
	}
}

// waitStartup consumes frames until the startup ready frame and records the
// session id it carries.
func (c *rpcClient) waitStartup() {
	c.t.Helper()
	for {
		frame := c.readFrame()
		if frame["type"] == "ready" {
			sessionID, _ := frame["session_id"].(string)
			if sessionID == "" {
				c.t.Fatalf("startup ready frame missing session_id: %v", frame)
			}
			c.sessionID = sessionID
			return
		}
	}
}

// send writes one ingress frame with a fresh request id and returns that id.
func (c *rpcClient) send(event map[string]any) string {
	c.t.Helper()
	c.reqSeq++
	id := fmt.Sprintf("req-%d", c.reqSeq)
	event["id"] = id
	data, err := json.Marshal(event)
	if err != nil {
		c.t.Fatalf("marshal ingress: %v", err)
	}
	if _, err := c.stdin.Write(append(data, '\n')); err != nil {
		c.t.Fatalf("write ingress: %v", err)
	}
	return id
}

// waitSync reads frames until the request identified by id is answered with a
// ready or result frame, and returns every frame seen along the way. An error
// frame for the request fails the test.
func (c *rpcClient) waitSync(id string) []map[string]any {
	c.t.Helper()
	var frames []map[string]any
	for {
		frame := c.readFrame()
		frames = append(frames, frame)
		frameID, _ := frame["id"].(string)
		if frameID != id {
			continue
		}
		switch frame["type"] {
		case "ready", "result":
			if isErr, _ := frame["is_error"].(bool); isErr {
				c.t.Fatalf("request %s failed: %v (stderr: %s)", id, frame["message"], c.stderr.String())
			}
			return frames
		case "error":
			c.t.Fatalf("request %s failed: %v (stderr: %s)", id, frame["message"], c.stderr.String())
		}
	}
}

// close shuts stdin and waits for the process to exit cleanly.
func (c *rpcClient) close() {
	c.t.Helper()
	if err := c.stdin.Close(); err != nil {
		c.t.Fatalf("close stdin: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- c.cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			c.t.Fatalf("relay exited with error: %v (stderr: %s)", err, c.stderr.String())
		}
	case <-time.After(frameTimeout):
		c.kill()
		c.t.Fatalf("relay did not exit after stdin close (stderr: %s)", c.stderr.String())
	}
}

func (c *rpcClient) kill() {
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	_ = c.cmd.Wait()
}

// ── Filesystem helpers ──────────────────────────────────────────────────

// readRecordsFile parses records/<branch>.jsonl into raw maps so key-level
// purity assertions see exactly what was persisted.
func readRecordsFile(t *testing.T, sessionDir, branch string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(sessionDir, "records", branch+".jsonl"))
	if err != nil {
		t.Fatalf("read records/%s.jsonl: %v", branch, err)
	}
	var records []map[string]any
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("parse record line %q: %v", line, err)
		}
		records = append(records, record)
	}
	return records
}

func readManifest(t *testing.T, sessionDir string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(sessionDir, "manifest.json"))
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var manifest map[string]any
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("parse manifest.json: %v", err)
	}
	return manifest
}

// listBranchFiles returns the record branch file names (without extension).
func listBranchFiles(t *testing.T, sessionDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(sessionDir, "records"))
	if err != nil {
		t.Fatalf("read records dir: %v", err)
	}
	var branches []string
	for _, entry := range entries {
		name := entry.Name()
		if ext := filepath.Ext(name); ext == ".jsonl" {
			branches = append(branches, name[:len(name)-len(ext)])
		}
	}
	return branches
}

func readFileBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

// prompt sends a prompt event through the rpc client and waits for turn completion.
// Used by ACP e2e tests to fabricate session history before binding via ACP.
func prompt(t *testing.T, client *rpcClient, content string) {
	t.Helper()
	client.waitSync(client.send(map[string]any{"type": "prompt", "content": content}))
}
