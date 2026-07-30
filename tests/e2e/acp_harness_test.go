// ACP client harness for black-box e2e tests (container 0006).
// Speaks ACP v1 (JSON-RPC 2.0 / NDJSON) per docs/interface/0001-acp.md.
// Transport-agnostic: works over any io pair (subprocess pipes or in-process
// stub). Synchronization uses id-paired responses and update waits, never
// sleeps.
package e2e

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"
)

// ── Frame layer ─────────────────────────────────────────────────────────

// acpError is a JSON-RPC error object.
type acpError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *acpError) Error() string { return fmt.Sprintf("acp error %d: %s", e.Code, e.Message) }

// acpFrame is one NDJSON line on the wire. ID is a non-pointer RawMessage:
// with *RawMessage, "id":null decodes to nil and is indistinguishable from a
// missing id (spike/acp-stdlib-server lesson).
type acpFrame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *acpError       `json:"error,omitempty"`
}

// acpConn is the NDJSON transport. Writes are mutex-serialized.
type acpConn struct {
	r  *bufio.Reader
	w  io.Writer
	mu sync.Mutex
}

func newACPConn(r io.Reader, w io.Writer) *acpConn {
	// bufio.Reader.ReadBytes has no token-size limit (bufio.Scanner caps at
	// 64KB and would truncate large frames).
	return &acpConn{r: bufio.NewReader(r), w: w}
}

func (c *acpConn) send(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err = c.w.Write(append(data, '\n'))
	return err
}

// readFrame returns the next non-blank line.
func (c *acpConn) readFrame() ([]byte, error) {
	for {
		line, err := c.r.ReadBytes('\n')
		if err != nil {
			return nil, err
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		return trimmed, nil
	}
}

// ── RPC layer ───────────────────────────────────────────────────────────

// acpClient is a test-side ACP client. It owns a read loop that dispatches
// responses to pending calls, collects session/update notifications, and
// answers reverse requests (session/request_permission) with a programmable
// handler.
type acpClient struct {
	t    *testing.T
	conn *acpConn

	reqSeq  int64
	mu      sync.Mutex
	pending map[string]chan acpFrame

	updatesMu sync.Mutex
	updates   []map[string]any // params of every session/update notification

	// permHandler answers session/request_permission. Return value becomes
	// the result object; default answers {"outcome": {"outcome": "cancelled"}}
	// is NOT used — nil handler fails the test instead, so unexpected
	// permission requests surface loudly.
	permHandler func(params map[string]any) (any, *acpError)

	readErr chan error // read loop terminal error (EOF etc.)
}

func newACPClient(t *testing.T, r io.Reader, w io.Writer) *acpClient {
	t.Helper()
	c := &acpClient{
		t:       t,
		conn:    newACPConn(r, w),
		pending: make(map[string]chan acpFrame),
		readErr: make(chan error, 1),
	}
	go c.readLoop()
	return c
}

// call sends a request and waits for the paired response. On success it
// returns the result payload; on JSON-RPC error it returns the *acpError.
func (c *acpClient) call(method string, params any) (json.RawMessage, *acpError) {
	c.mu.Lock()
	c.reqSeq++
	id := fmt.Sprintf("e2e-%d", c.reqSeq)
	idRaw, _ := json.Marshal(id)
	ch := make(chan acpFrame, 1)
	// Pending key is the wire byte form of the id (spike lesson).
	c.pending[string(idRaw)] = ch
	c.mu.Unlock()

	req := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	if err := c.conn.send(req); err != nil {
		c.dropPending(string(idRaw))
		return nil, &acpError{Code: -32603, Message: "send: " + err.Error()}
	}

	select {
	case resp := <-ch:
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	case err := <-c.readErr:
		c.dropPending(string(idRaw))
		return nil, &acpError{Code: -32603, Message: "read loop: " + err.Error()}
	case <-time.After(frameTimeout):
		c.dropPending(string(idRaw))
		c.t.Fatalf("acp call %s: no response within %s", method, frameTimeout)
		return nil, nil
	}
}

func (c *acpClient) dropPending(key string) {
	c.mu.Lock()
	delete(c.pending, key)
	c.mu.Unlock()
}

// notify sends a notification (no id, no response expected).
func (c *acpClient) notify(method string, params any) {
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	if err := c.conn.send(msg); err != nil {
		c.t.Fatalf("acp notify %s: %v", method, err)
	}
}

// ── Read loop & dispatch ────────────────────────────────────────────────

func (c *acpClient) readLoop() {
	for {
		line, err := c.conn.readFrame()
		if err != nil {
			c.readErr <- err
			return
		}
		var f acpFrame
		if err := json.Unmarshal(line, &f); err != nil {
			continue // not a valid frame; harness ignores garbage
		}
		switch {
		case f.Method == "" && len(f.ID) > 0:
			// Response to one of our requests.
			c.mu.Lock()
			ch, ok := c.pending[string(f.ID)]
			delete(c.pending, string(f.ID))
			c.mu.Unlock()
			if ok {
				ch <- f
			}
		case f.Method == "session/update" && len(f.ID) == 0:
			var p map[string]any
			if err := json.Unmarshal(f.Params, &p); err == nil {
				c.updatesMu.Lock()
				c.updates = append(c.updates, p)
				c.updatesMu.Unlock()
			}
		case f.Method == "session/request_permission" && len(f.ID) > 0:
			go c.answerPermission(f)
		default:
			// Unknown notification: ignore per ACP extensibility rules.
		}
	}
}

func (c *acpClient) answerPermission(f acpFrame) {
	var result any
	var rpcErr *acpError
	if c.permHandler == nil {
		rpcErr = &acpError{Code: -32603, Message: "harness: unexpected session/request_permission (no permHandler configured)"}
	} else {
		var p map[string]any
		_ = json.Unmarshal(f.Params, &p)
		result, rpcErr = c.permHandler(p)
	}
	resp := map[string]any{"jsonrpc": "2.0"}
	var id any
	_ = json.Unmarshal(f.ID, &id)
	resp["id"] = id
	if rpcErr != nil {
		resp["error"] = rpcErr
	} else {
		resp["result"] = result
	}
	if err := c.conn.send(resp); err != nil {
		c.t.Errorf("answer permission: %v", err)
	}
}

// ── Update collector queries ────────────────────────────────────────────

// Updates returns a snapshot of all collected session/update params.
func (c *acpClient) Updates() []map[string]any {
	c.updatesMu.Lock()
	defer c.updatesMu.Unlock()
	out := make([]map[string]any, len(c.updates))
	copy(out, c.updates)
	return out
}

// UpdateKinds returns the sessionUpdate discriminator of each collected
// update, in arrival order.
func (c *acpClient) UpdateKinds() []string {
	var kinds []string
	for _, u := range c.Updates() {
		if inner, ok := u["update"].(map[string]any); ok {
			kinds = append(kinds, fmt.Sprint(inner["sessionUpdate"]))
		}
	}
	return kinds
}

// Chunks returns the concatenated text of agent_message_chunk updates
// sharing the given messageId (empty messageId matches chunks without one).
func (c *acpClient) Chunks(messageID string) string {
	var out bytes.Buffer
	for _, u := range c.Updates() {
		inner, ok := u["update"].(map[string]any)
		if !ok || inner["sessionUpdate"] != "agent_message_chunk" {
			continue
		}
		if fmt.Sprint(inner["messageId"]) != messageID && !(messageID == "" && inner["messageId"] == nil) {
			continue
		}
		if content, ok := inner["content"].(map[string]any); ok {
			out.WriteString(fmt.Sprint(content["text"]))
		}
	}
	return out.String()
}

// ToolCalls returns tool_call / tool_call_update updates grouped by
// toolCallId, in arrival order.
func (c *acpClient) ToolCalls() map[string][]map[string]any {
	out := map[string][]map[string]any{}
	for _, u := range c.Updates() {
		inner, ok := u["update"].(map[string]any)
		if !ok {
			continue
		}
		kind := fmt.Sprint(inner["sessionUpdate"])
		if kind != "tool_call" && kind != "tool_call_update" {
			continue
		}
		id := fmt.Sprint(inner["toolCallId"])
		out[id] = append(out[id], inner)
	}
	return out
}

// WaitUpdate blocks until pred matches a collected update or the timeout
// expires (then fails the test). Polls the collector — no fixed sleeps.
func (c *acpClient) WaitUpdate(pred func(map[string]any) bool) map[string]any {
	c.t.Helper()
	deadline := time.Now().Add(frameTimeout)
	for time.Now().Before(deadline) {
		for _, u := range c.Updates() {
			if pred(u) {
				return u
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	c.t.Fatalf("no matching session/update within %s", frameTimeout)
	return nil
}

// ── Subprocess launcher ─────────────────────────────────────────────────

// startRelayACP launches the relay binary in --mode acp with the e2e
// environment. Unused until DEVELOP lands the acp mode; smoke tests wire the
// client to an in-process stub instead.
func (env *e2eEnv) startRelayACP(t *testing.T, args ...string) (*acpClient, *exec.Cmd) {
	t.Helper()
	fullArgs := append([]string{"--mode", "acp"}, args...)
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
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start relay acp: %v", err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("relay stderr:\n%s", stderr.String())
		}
	})
	return newACPClient(t, stdout, stdin), cmd
}

// mustInitialize sends initialize and fails the test on error.
func (c *acpClient) mustInitialize(t *testing.T) {
	t.Helper()
	result, acpErr := c.call("initialize", map[string]any{"protocolVersion": 1})
	if acpErr != nil {
		t.Fatalf("initialize: %v", acpErr)
	}
	var initResult map[string]any
	if err := json.Unmarshal(result, &initResult); err != nil {
		t.Fatalf("initialize result: %v", err)
	}
	if initResult["protocolVersion"].(float64) != 1 {
		t.Fatalf("protocolVersion = %v, want 1", initResult["protocolVersion"])
	}
}
