package acp_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"relay/internal/acp"
)

// stubProvider 是 acp.Provider 的测试桩。
type stubProvider struct {
	bound    *acp.SessionState
	boundErr error

	created     *acp.SessionState
	createErr   error
	createCalls int
	lastCwd     string
}

func (p *stubProvider) Bound() (*acp.SessionState, error) { return p.bound, p.boundErr }

func (p *stubProvider) Create(cwd string, _ json.RawMessage) (*acp.SessionState, error) {
	p.createCalls++
	p.lastCwd = cwd
	if p.createErr != nil {
		return nil, p.createErr
	}
	return p.created, nil
}

// testClient 经 io.Pipe 驱动 acp.Server 的 JSON-RPC client。
type testClient struct {
	t      *testing.T
	in     *io.PipeWriter
	frames chan map[string]any
	seq    int
	notes  []map[string]any // request 等待期间旁路的 notification
}

func newTestClient(t *testing.T, provider acp.Provider) *testClient {
	t.Helper()
	srvStdinR, srvStdinW := io.Pipe()   // client → server
	srvStdoutR, srvStdoutW := io.Pipe() // server → client

	server := acp.NewServer(srvStdoutW, provider, "test-version")
	go func() {
		_ = server.Serve(context.Background(), srvStdinR)
	}()

	c := &testClient{t: t, in: srvStdinW, frames: make(chan map[string]any, 64)}
	go func() {
		br := bufio.NewReader(srvStdoutR)
		for {
			line, err := br.ReadBytes('\n')
			trimmed := strings.TrimSpace(string(line))
			if trimmed != "" {
				var frame map[string]any
				if err := json.Unmarshal([]byte(trimmed), &frame); err == nil {
					c.frames <- frame
				}
			}
			if err != nil {
				close(c.frames)
				return
			}
		}
	}()
	return c
}

func (c *testClient) sendRaw(t *testing.T, line string) {
	t.Helper()
	if _, err := c.in.Write([]byte(line + "\n")); err != nil {
		t.Fatalf("write frame: %v", err)
	}
}

// request 发 request 并等待同 id 响应，返回 (result, error 对象)。
func (c *testClient) request(t *testing.T, method string, params any) (map[string]any, map[string]any) {
	t.Helper()
	c.seq++
	id := c.seq
	rawParams, _ := json.Marshal(params)
	frame := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		frame["params"] = json.RawMessage(rawParams)
	}
	data, _ := json.Marshal(frame)
	c.sendRaw(t, string(data))

	deadline := time.After(5 * time.Second)
	for {
		select {
		case resp, ok := <-c.frames:
			if !ok {
				t.Fatalf("connection closed waiting for response to %s", method)
			}
			if resp["method"] != nil {
				// notification / 反向 request：旁路记录（广播断言用）。
				c.notes = append(c.notes, resp)
				continue
			}
			if resp["id"] == nil || int(resp["id"].(float64)) != id {
				continue
			}
			// JSON-RPC 响应必须带 result 或 error 之一——两者皆缺说明
			// 写侧丢了字段（如 any+omitempty 吞掉空对象），立即失败。
			_, hasResult := resp["result"]
			_, hasError := resp["error"]
			if !hasResult && !hasError {
				t.Fatalf("response to %s has neither result nor error: %v", method, resp)
			}
			var result, rpcErr map[string]any
			if r, ok := resp["result"].(map[string]any); ok {
				result = r
			}
			if e, ok := resp["error"].(map[string]any); ok {
				rpcErr = e
			}
			return result, rpcErr
		case <-deadline:
			t.Fatalf("timeout waiting for response to %s", method)
		}
	}
}

func (c *testClient) mustInitialize(t *testing.T) map[string]any {
	t.Helper()
	result, rpcErr := c.request(t, "initialize", map[string]any{"protocolVersion": 1})
	if rpcErr != nil {
		t.Fatalf("initialize failed: %v", rpcErr)
	}
	return result
}

func errCode(rpcErr map[string]any) float64 {
	if rpcErr == nil {
		return 0
	}
	code, _ := rpcErr["code"].(float64)
	return code
}
