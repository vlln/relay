// SPIKE 测试：ADR-0003「仅用标准库手写 ACP v1 server」可行性证据。
// 对端用 io.Pipe 在进程内模拟，不起子进程。运行：
//
//	go test ./internal/acp/ -run Spike -v
package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

const spikeTimeout = 3 * time.Second

// spikeClient 是进程内模拟的 ACP client：单 reader goroutine 读 NDJSON 帧，
// 按「method 有无 + id 有无」三分发到 response pending / notification / 反向请求。
type spikeClient struct {
	t *testing.T

	in     *io.PipeWriter // client → server
	out    *io.PipeReader // server → client
	cancel context.CancelFunc

	mu      sync.Mutex
	pending map[string]chan spikeMessage
	nextID  int

	notifCh chan spikeMessage // server → client notifications
	reqCh   chan spikeMessage // server → client requests（反向请求）
}

func newSpikeClient(t *testing.T) *spikeClient {
	t.Helper()
	srvInR, srvInW := io.Pipe()
	srvOutR, srvOutW := io.Pipe()
	srv := newSpikeServer(srvOutW)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(ctx, srvInR) }()

	c := &spikeClient{
		t:       t,
		in:      srvInW,
		out:     srvOutR,
		cancel:  cancel,
		pending: make(map[string]chan spikeMessage),
		notifCh: make(chan spikeMessage, 64),
		reqCh:   make(chan spikeMessage, 16),
	}
	go c.readLoop()
	t.Cleanup(func() {
		cancel()
		_ = c.in.Close()
		_ = c.out.Close()
	})
	return c
}

func (c *spikeClient) readLoop() {
	br := bufio.NewReader(c.out)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			var msg spikeMessage
			if json.Unmarshal(line, &msg) == nil {
				switch {
				case msg.Method != "" && len(msg.ID) == 0:
					c.notifCh <- msg
				case msg.Method != "":
					c.reqCh <- msg
				default:
					c.mu.Lock()
					ch, ok := c.pending[string(msg.ID)]
					if ok {
						delete(c.pending, string(msg.ID))
					}
					c.mu.Unlock()
					if ok {
						ch <- msg
					}
				}
			}
		}
		if err != nil {
			return
		}
	}
}

// sendRaw 直接写一行原始字节（用于构造非法帧）。
func (c *spikeClient) sendRaw(line string) {
	c.t.Helper()
	if _, err := io.WriteString(c.in, line+"\n"); err != nil {
		c.t.Fatalf("sendRaw: %v", err)
	}
}

// request 发 request 并等待配对响应。返回解析后的消息。
func (c *spikeClient) request(method string, params any) spikeMessage {
	c.t.Helper()
	return c.requestAsync(method, params).wait(c.t)
}

type spikeAsyncResult struct {
	ch chan spikeMessage
}

func (r spikeAsyncResult) wait(t *testing.T) spikeMessage {
	t.Helper()
	select {
	case resp := <-r.ch:
		return resp
	case <-time.After(spikeTimeout):
		t.Fatalf("等待响应超时")
		return spikeMessage{}
	}
}

// requestAsync 异步发 request（cancel/permission 场景需要中途操作）。
func (c *spikeClient) requestAsync(method string, params any) spikeAsyncResult {
	c.t.Helper()
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	rawID, _ := json.Marshal(id)
	ch := make(chan spikeMessage, 1)
	c.pending[string(rawID)] = ch
	c.mu.Unlock()

	req := spikeResponse{JSONRPC: "2.0", ID: rawID, Method: method, Params: params}
	b, _ := json.Marshal(req)
	if _, err := c.in.Write(append(b, '\n')); err != nil {
		c.t.Fatalf("request write: %v", err)
	}
	return spikeAsyncResult{ch: ch}
}

// notify 发 notification（无 id，无响应）。
func (c *spikeClient) notify(method string, params any) {
	c.t.Helper()
	msg := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	b, _ := json.Marshal(msg)
	if _, err := c.in.Write(append(b, '\n')); err != nil {
		c.t.Fatalf("notify write: %v", err)
	}
}

// respondTo 回复 server 发来的反向请求。
func (c *spikeClient) respondTo(req spikeMessage, result any) {
	c.t.Helper()
	resp := spikeResponse{JSONRPC: "2.0", ID: req.ID, Result: result}
	b, _ := json.Marshal(resp)
	if _, err := c.in.Write(append(b, '\n')); err != nil {
		c.t.Fatalf("respondTo write: %v", err)
	}
}

func (c *spikeClient) waitNotif(t *testing.T) spikeMessage {
	t.Helper()
	select {
	case n := <-c.notifCh:
		return n
	case <-time.After(spikeTimeout):
		t.Fatalf("等待 notification 超时")
		return spikeMessage{}
	}
}

func (c *spikeClient) assertNoMessage(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case n := <-c.notifCh:
		t.Fatalf("不应收到 notification，却收到: %s", n.Method)
	case r := <-c.reqCh:
		t.Fatalf("不应收到反向请求，却收到: %s", r.Method)
	case <-time.After(d):
	}
}

func resultMap(t *testing.T, msg spikeMessage) map[string]any {
	t.Helper()
	if msg.Error != nil {
		t.Fatalf("期望 result，得到 error %d: %s", msg.Error.Code, msg.Error.Message)
	}
	var m map[string]any
	b, _ := json.Marshal(msg.Result)
	if err := json.Unmarshal(b, &m); err != nil {
		// Result 是 json.RawMessage 时再解一次
		if err2 := json.Unmarshal(msg.Result, &m); err2 != nil {
			t.Fatalf("解析 result: %v", err)
		}
	}
	return m
}

// --- 证据 1：NDJSON 帧读写 + 非法行 → -32700 ---

func TestSpikeNDJSONParseError(t *testing.T) {
	// parse error 的 id=null 无法进 demux pending，用裸 pipe 直读。
	srvInR, srvInW := io.Pipe()
	srvOutR, srvOutW := io.Pipe()
	srv := newSpikeServer(srvOutW)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx, srvInR) }()
	defer srvInW.Close()
	defer srvOutR.Close()

	br := bufio.NewReader(srvOutR)

	if _, err := io.WriteString(srvInW, "this is not json\n"); err != nil {
		t.Fatal(err)
	}
	line, err := br.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read parse error response: %v", err)
	}
	var msg spikeMessage
	if err := json.Unmarshal(line, &msg); err != nil {
		t.Fatalf("响应本身不是合法 JSON: %v", err)
	}
	if msg.Error == nil || msg.Error.Code != spikeErrParseError {
		t.Fatalf("期望 -32700，得到 %+v", msg.Error)
	}
	if string(msg.ID) != "null" {
		t.Fatalf("parse error 响应 id 应为 null，得到 %s", string(msg.ID))
	}

	// 空白行应被跳过而不是报错：先发空行，再发合法请求，下一个响应必须是后者的。
	if _, err := io.WriteString(srvInW, "\n   \n{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\"}\n"); err != nil {
		t.Fatal(err)
	}
	line, err = br.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	// 注意：必须换一个新变量。encoding/json 对缺席字段不做清零，
	// 复用旧 struct 会残留上一条消息的 Error 指针（NDJSON 解码的常见坑）。
	var msg2 spikeMessage
	if err := json.Unmarshal(line, &msg2); err != nil {
		t.Fatal(err)
	}
	if string(msg2.ID) != "1" || msg2.Error != nil {
		t.Fatalf("空白行后的合法请求未被正确处理: %+v", msg2)
	}
}

// --- 证据 2：initialize ---

func TestSpikeInitialize(t *testing.T) {
	c := newSpikeClient(t)
	resp := c.request("initialize", map[string]any{"protocolVersion": 1})
	m := resultMap(t, resp)
	if v, ok := m["protocolVersion"].(float64); !ok || int(v) != 1 {
		t.Fatalf("protocolVersion 应为 1，得到 %v", m["protocolVersion"])
	}
	caps, ok := m["agentCapabilities"].(map[string]any)
	if !ok {
		t.Fatalf("缺少 agentCapabilities: %v", m)
	}
	if _, ok := caps["promptCapabilities"]; !ok {
		t.Fatalf("agentCapabilities 缺少 promptCapabilities: %v", caps)
	}
}

// --- 证据 3：session/new ---

func TestSpikeSessionNew(t *testing.T) {
	c := newSpikeClient(t)
	resp := c.request("session/new", map[string]any{"cwd": "/tmp"})
	m := resultMap(t, resp)
	id, ok := m["sessionId"].(string)
	if !ok || id == "" {
		t.Fatalf("缺少 sessionId: %v", m)
	}
}

// --- 证据 4：未知方法 request → -32601；未知 notification → 静默 ---

func TestSpikeUnknownMethod(t *testing.T) {
	c := newSpikeClient(t)

	resp := c.request("bogus/method", nil)
	if resp.Error == nil || resp.Error.Code != spikeErrMethodNotFound {
		t.Fatalf("期望 -32601，得到 %+v", resp.Error)
	}

	// 未知 notification：不应产生任何线上消息；随后紧跟一个合法请求，
	// 若 demux 正常收到它的响应且期间无其它帧，则证明 notification 被静默丢弃。
	c.notify("bogus/notify", map[string]any{})
	okResp := c.request("initialize", map[string]any{})
	if okResp.Error != nil {
		t.Fatalf("notification 之后的合法请求失败: %+v", okResp.Error)
	}
	c.assertNoMessage(t, 100*time.Millisecond)
}

// --- 证据 5：session/prompt 单回合——chunk notification 先于响应，共享 messageId ---

func TestSpikePromptEndTurn(t *testing.T) {
	c := newSpikeClient(t)
	sess := resultMap(t, c.request("session/new", nil))["sessionId"].(string)

	async := c.requestAsync("session/prompt", map[string]any{"sessionId": sess, "chunks": 3})

	var messageIDs []string
	for i := 0; i < 3; i++ {
		n := c.waitNotif(t)
		if n.Method != "session/update" {
			t.Fatalf("期望 session/update，得到 %s", n.Method)
		}
		var p struct {
			Update struct {
				SessionUpdate string `json:"sessionUpdate"`
				MessageID     string `json:"messageId"`
			} `json:"update"`
		}
		if err := json.Unmarshal(n.Params, &p); err != nil {
			t.Fatal(err)
		}
		if p.Update.SessionUpdate != "agent_message_chunk" {
			t.Fatalf("sessionUpdate 类型错误: %s", p.Update.SessionUpdate)
		}
		messageIDs = append(messageIDs, p.Update.MessageID)
	}
	if messageIDs[0] == "" || messageIDs[1] != messageIDs[0] || messageIDs[2] != messageIDs[0] {
		t.Fatalf("同一回合 chunk 应共享 messageId: %v", messageIDs)
	}

	resp := async.wait(t)
	if got := resultMap(t, resp)["stopReason"]; got != "end_turn" {
		t.Fatalf("stopReason 应为 end_turn，得到 %v", got)
	}
	// 响应之后不应再有本回合的 chunk。
	c.assertNoMessage(t, 100*time.Millisecond)
}

// --- 证据 6：批量并发请求 id 配对不错乱 ---

func TestSpikeConcurrentIDPairing(t *testing.T) {
	c := newSpikeClient(t)

	const n = 20
	var wg sync.WaitGroup
	errs := make(chan string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var resp spikeMessage
			if i%2 == 0 {
				resp = c.request("session/new", nil)
				m := map[string]any{}
				if err := json.Unmarshal(resp.Result, &m); err != nil || m["sessionId"] == nil {
					errs <- fmt.Sprintf("goroutine %d: session/new 响应异常 %+v", i, resp)
					return
				}
			} else {
				resp = c.request("initialize", nil)
			}
			// demux 已按 id 投递；再校验响应 id 与我方请求 id 的数值关系：
			// client id 从 1 递增且 pending 命中即配对成功（错配会超时或落空）。
			if resp.Error != nil {
				errs <- fmt.Sprintf("goroutine %d: 意外 error %+v", i, resp.Error)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}

	// 强化校验：demux 后 server 端不应残留任何 pending（全部配对）。
	c.mu.Lock()
	left := len(c.pending)
	c.mu.Unlock()
	if left != 0 {
		t.Fatalf("存在 %d 个未配对的响应", left)
	}
}

// --- 证据 7：session/cancel 中断进行中的 prompt → stopReason=cancelled ---

func TestSpikeCancelInterruptsPrompt(t *testing.T) {
	c := newSpikeClient(t)
	sess := resultMap(t, c.request("session/new", nil))["sessionId"].(string)

	async := c.requestAsync("session/prompt", map[string]any{
		"sessionId": sess, "chunks": 1, "blocking": true,
	})

	// 等到首个 chunk 到达，说明 prompt 已开始且 cancelCh 已注册。
	c.waitNotif(t)

	// session/cancel 是 notification：无响应，但应中断 prompt。
	c.notify("session/cancel", map[string]any{"sessionId": sess})
	c.assertNoMessage(t, 50*time.Millisecond)

	resp := async.wait(t)
	if got := resultMap(t, resp)["stopReason"]; got != "cancelled" {
		t.Fatalf("cancel 后期望 stopReason=cancelled，得到 %v", got)
	}

	// 取消结束后同一 session 可正常开新回合（cancel 信号不应泄漏）。
	resp2 := c.request("session/prompt", map[string]any{"sessionId": sess, "chunks": 1})
	c.waitNotif(t) // 新回合 chunk
	if got := resultMap(t, resp2)["stopReason"]; got != "end_turn" {
		t.Fatalf("新回合应为 end_turn，得到 %v", got)
	}
}

// 空闲 session 上的 cancel 是 no-op，不应 panic 或产生消息。
func TestSpikeCancelIdleSessionIsNoop(t *testing.T) {
	c := newSpikeClient(t)
	sess := resultMap(t, c.request("session/new", nil))["sessionId"].(string)
	c.notify("session/cancel", map[string]any{"sessionId": sess})
	c.notify("session/cancel", map[string]any{"sessionId": "nonexistent"})
	c.assertNoMessage(t, 100*time.Millisecond)
}

// --- 证据 8：双向能力——agent→client request（session/request_permission）---

func TestSpikeRequestPermissionRoundTrip(t *testing.T) {
	c := newSpikeClient(t)
	sess := resultMap(t, c.request("session/new", nil))["sessionId"].(string)

	async := c.requestAsync("session/prompt", map[string]any{
		"sessionId": sess, "chunks": 1, "requestPermission": true,
	})

	// prompt 应先挂起在反向请求上。
	select {
	case req := <-c.reqCh:
		if req.Method != "session/request_permission" {
			t.Fatalf("期望 session/request_permission，得到 %s", req.Method)
		}
		if len(req.ID) == 0 {
			t.Fatal("反向请求必须带 id")
		}
		if !strings.HasPrefix(string(req.ID), `"srv-`) {
			t.Fatalf("反向请求 id 不符合约定: %s", string(req.ID))
		}
		c.respondTo(req, map[string]any{
			"outcome": map[string]any{"outcome": "selected", "optionId": "allow"},
		})
	case <-time.After(spikeTimeout):
		t.Fatal("等待反向请求超时")
	}

	// client 响应后 prompt 继续：chunk → end_turn。
	c.waitNotif(t)
	resp := async.wait(t)
	if got := resultMap(t, resp)["stopReason"]; got != "end_turn" {
		t.Fatalf("permission 通过后应为 end_turn，得到 %v", got)
	}
}
