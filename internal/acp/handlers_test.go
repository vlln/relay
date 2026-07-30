package acp_test

import (
	"errors"
	"testing"

	"relay/internal/acp"
)

// --- AC-0001: initialize 与能力协商 ---

// AC-0001-N-1：initialize 响应形状。
func TestInitializeResponseShape(t *testing.T) {
	c := newTestClient(t, &stubProvider{})
	result := c.mustInitialize(t)

	if result["protocolVersion"].(float64) != 1 {
		t.Fatalf("protocolVersion = %v, want 1", result["protocolVersion"])
	}
	caps := result["agentCapabilities"].(map[string]any)
	if caps["loadSession"] != true {
		t.Fatalf("loadSession = %v, want true", caps["loadSession"])
	}
	relay := caps["_meta"].(map[string]any)["relay"].(map[string]any)
	for _, ext := range []string{"rewind", "navigate", "edit", "tree", "fork"} {
		if relay[ext] != true {
			t.Fatalf("_meta.relay.%s = %v, want true", ext, relay[ext])
		}
	}
	if methods, ok := result["authMethods"].([]any); !ok || len(methods) != 0 {
		t.Fatalf("authMethods = %v, want empty array", result["authMethods"])
	}
	info := result["agentInfo"].(map[string]any)
	if info["name"] != "relay" || info["version"] != "test-version" {
		t.Fatalf("agentInfo = %v", info)
	}
}

// AC-0001-B-1/B-2：client 宣告大于或小于 1 的版本，均回 1 不报错。
func TestInitializeVersionNegotiation(t *testing.T) {
	for _, declared := range []int{0, 2} {
		c := newTestClient(t, &stubProvider{})
		result, rpcErr := c.request(t, "initialize", map[string]any{"protocolVersion": declared})
		if rpcErr != nil {
			t.Fatalf("declared=%d: unexpected error %v", declared, rpcErr)
		}
		if result["protocolVersion"].(float64) != 1 {
			t.Fatalf("declared=%d: protocolVersion = %v, want 1", declared, result["protocolVersion"])
		}
	}
}

// AC-0001-E-1：initialize 之前发 session/* → -32600，不执行内核操作。
func TestRequestBeforeInitialize(t *testing.T) {
	provider := &stubProvider{}
	c := newTestClient(t, provider)
	_, rpcErr := c.request(t, "session/prompt", map[string]any{"sessionId": "x", "prompt": []any{}})
	if errCode(rpcErr) != -32600 {
		t.Fatalf("code = %v, want -32600", errCode(rpcErr))
	}
	if provider.createCalls != 0 {
		t.Fatalf("kernel touched before initialize")
	}
}

// AC-0001-E-2：未宣告 capability 的方法 → -32601。
func TestUndeclaredMethodNotFound(t *testing.T) {
	c := newTestClient(t, &stubProvider{})
	c.mustInitialize(t)
	for _, method := range []string{"authenticate", "session/list", "fs/read_text_file"} {
		_, rpcErr := c.request(t, method, map[string]any{})
		if errCode(rpcErr) != -32601 {
			t.Fatalf("%s: code = %v, want -32601", method, errCode(rpcErr))
		}
	}
}

// AC-0001-F-1：非法 JSON → -32700，连接不中断，后续合法帧照常受理。
func TestParseErrorKeepsConnection(t *testing.T) {
	c := newTestClient(t, &stubProvider{})
	c.sendRaw(t, "{broken")
	frame := <-c.frames
	if frame["id"] != nil {
		t.Fatalf("parse error id = %v, want null", frame["id"])
	}
	if errCode(frame["error"].(map[string]any)) != -32700 {
		t.Fatalf("code = %v, want -32700", frame["error"])
	}
	c.mustInitialize(t) // 连接仍可用
}

// §2.4：batch 数组帧不受理 → -32600。
func TestBatchFrameRejected(t *testing.T) {
	c := newTestClient(t, &stubProvider{})
	c.sendRaw(t, `[{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}]`)
	frame := <-c.frames
	if errCode(frame["error"].(map[string]any)) != -32600 {
		t.Fatalf("code = %v, want -32600", frame["error"])
	}
}

// §3.3：重复 initialize → -32600。
func TestDuplicateInitialize(t *testing.T) {
	c := newTestClient(t, &stubProvider{})
	c.mustInitialize(t)
	_, rpcErr := c.request(t, "initialize", map[string]any{"protocolVersion": 1})
	if errCode(rpcErr) != -32600 {
		t.Fatalf("code = %v, want -32600", errCode(rpcErr))
	}
}

// --- AC-0002: session/new 与一进程一会话 ---

func boundState(id, cwd string) *acp.SessionState {
	return &acp.SessionState{
		ID:         id,
		CWD:        cwd,
		ActivePath: func() []map[string]any { return nil },
		ConfigOptions: func() []any {
			return []any{map[string]any{"id": "model", "currentValue": "m1"}}
		},
	}
}

// AC-0002-B-1：启动期绑定时第 1 次幂等返回绑定 id，第 2 次 -32004。
func TestSessionNewIdempotentWhenBound(t *testing.T) {
	c := newTestClient(t, &stubProvider{bound: boundState("sess-bound", "/tmp/x")})
	c.mustInitialize(t)

	result, rpcErr := c.request(t, "session/new", map[string]any{"cwd": "/tmp", "mcpServers": []any{}})
	if rpcErr != nil {
		t.Fatalf("first session/new failed: %v", rpcErr)
	}
	if result["sessionId"] != "sess-bound" {
		t.Fatalf("sessionId = %v, want sess-bound", result["sessionId"])
	}
	if result["configOptions"] == nil {
		t.Fatalf("configOptions missing")
	}

	_, rpcErr = c.request(t, "session/new", map[string]any{"cwd": "/tmp", "mcpServers": []any{}})
	if errCode(rpcErr) != -32004 {
		t.Fatalf("second session/new: code = %v, want -32004", errCode(rpcErr))
	}
}

// AC-0002-E-1：受理一次后再次 session/new → -32004，不创建第二个会话。
func TestSessionNewSecondCallRejected(t *testing.T) {
	provider := &stubProvider{created: boundState("sess-new", "/tmp")}
	c := newTestClient(t, provider)
	c.mustInitialize(t)

	result, rpcErr := c.request(t, "session/new", map[string]any{"cwd": "/tmp", "mcpServers": []any{}})
	if rpcErr != nil || result["sessionId"] != "sess-new" {
		t.Fatalf("first session/new: result=%v err=%v", result, rpcErr)
	}
	_, rpcErr = c.request(t, "session/new", map[string]any{"cwd": "/tmp", "mcpServers": []any{}})
	if errCode(rpcErr) != -32004 {
		t.Fatalf("code = %v, want -32004", errCode(rpcErr))
	}
	if provider.createCalls != 1 {
		t.Fatalf("createCalls = %d, want 1", provider.createCalls)
	}
}

// AC-0002-F-1：cwd 不存在 → -32602，不创建会话，连接保持可用。
func TestSessionNewInvalidCwd(t *testing.T) {
	provider := &stubProvider{created: boundState("sess-new", "/tmp")}
	c := newTestClient(t, provider)
	c.mustInitialize(t)

	_, rpcErr := c.request(t, "session/new", map[string]any{"cwd": "/nonexistent-dir-xyz", "mcpServers": []any{}})
	if errCode(rpcErr) != -32602 {
		t.Fatalf("code = %v, want -32602", errCode(rpcErr))
	}
	if provider.createCalls != 0 {
		t.Fatalf("createCalls = %d, want 0", provider.createCalls)
	}
	// 连接保持可用：修正参数后可成功。
	result, rpcErr := c.request(t, "session/new", map[string]any{"cwd": "/tmp", "mcpServers": []any{}})
	if rpcErr != nil || result["sessionId"] != "sess-new" {
		t.Fatalf("retry session/new: result=%v err=%v", result, rpcErr)
	}
}

// §4.1：additionalDirectories 非空 → -32602。
func TestSessionNewAdditionalDirectoriesRejected(t *testing.T) {
	provider := &stubProvider{created: boundState("sess-new", "/tmp")}
	c := newTestClient(t, provider)
	c.mustInitialize(t)
	_, rpcErr := c.request(t, "session/new", map[string]any{
		"cwd": "/tmp", "mcpServers": []any{}, "additionalDirectories": []any{"/elsewhere"},
	})
	if errCode(rpcErr) != -32602 {
		t.Fatalf("code = %v, want -32602", errCode(rpcErr))
	}
	if provider.createCalls != 0 {
		t.Fatalf("createCalls = %d, want 0", provider.createCalls)
	}
}

// --- AC-0003: session/load ---

// AC-0003-B-1：空会话 load → 零 update，直接成功。
func TestSessionLoadEmptySession(t *testing.T) {
	c := newTestClient(t, &stubProvider{bound: boundState("sess1", "/tmp/x")})
	c.mustInitialize(t)
	result, rpcErr := c.request(t, "session/load", map[string]any{
		"sessionId": "sess1", "cwd": "/tmp/x", "mcpServers": []any{},
	})
	if rpcErr != nil {
		t.Fatalf("load failed: %v", rpcErr)
	}
	if len(result) != 0 {
		t.Fatalf("result = %v, want empty object", result)
	}
}

// AC-0003-E-1：sessionId 不等于绑定会话 → -32002，不发 update。
func TestSessionLoadWrongID(t *testing.T) {
	c := newTestClient(t, &stubProvider{bound: boundState("sess1", "/tmp/x")})
	c.mustInitialize(t)
	_, rpcErr := c.request(t, "session/load", map[string]any{
		"sessionId": "other", "cwd": "/tmp/x", "mcpServers": []any{},
	})
	if errCode(rpcErr) != -32002 {
		t.Fatalf("code = %v, want -32002", errCode(rpcErr))
	}
}

// AC-0003-F-1：绑定目录损坏 → -32603，data 携带底层错误，无部分重放。
func TestSessionLoadCorruptDir(t *testing.T) {
	provider := &stubProvider{
		bound:    &acp.SessionState{ID: "sess1"},
		boundErr: errors.New("unsupported session layout version"),
	}
	c := newTestClient(t, provider)
	c.mustInitialize(t)
	_, rpcErr := c.request(t, "session/load", map[string]any{
		"sessionId": "sess1", "cwd": "/tmp/x", "mcpServers": []any{},
	})
	if errCode(rpcErr) != -32603 {
		t.Fatalf("code = %v, want -32603", errCode(rpcErr))
	}
	if rpcErr["data"] != "unsupported session layout version" {
		t.Fatalf("data = %v", rpcErr["data"])
	}
}

// §5.4：cwd 与 manifest 不一致 → -32602。
func TestSessionLoadCwdMismatch(t *testing.T) {
	c := newTestClient(t, &stubProvider{bound: boundState("sess1", "/tmp/x")})
	c.mustInitialize(t)
	_, rpcErr := c.request(t, "session/load", map[string]any{
		"sessionId": "sess1", "cwd": "/tmp/other", "mcpServers": []any{},
	})
	if errCode(rpcErr) != -32602 {
		t.Fatalf("code = %v, want -32602", errCode(rpcErr))
	}
}
