// Package acp 当前仅包含 ADR-0003 技术选型 spike 代码。
//
// SPIKE 说明：本文件是「仅用 Go 标准库手写 ACP v1 server（JSON-RPC 2.0 /
// NDJSON / stdio）」的可行性验证原型，用于给 DEVELOP 阶段实现作参照。
// 不是生产实现：无日志、无背压控制、无行长度上限，错误处理最简化。
// 但帧解析、id 配对、request/notification 判别、cancel 语义均为真实正确实现。
package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// JSON-RPC 2.0 错误码（规范定义）。
const (
	spikeErrParseError     = -32700
	spikeErrMethodNotFound = -32601
	spikeErrInternalError  = -32603
)

// spikeMessage 是一条 JSON-RPC 2.0 线上消息的通用视图。
// 判别规则（本 spike 的关键经验之一）：
//   - Method 非空 且 ID 为空       → notification
//   - Method 非空 且 ID 非空       → request
//   - Method 为空 且 ID 非空       → response（对端回复我方反向请求）
//
// 注意：ID 必须用非指针 json.RawMessage。若用 *json.RawMessage，
// "id": null 会解出 nil，与「无 id 字段」无法区分；非指针 RawMessage
// 实现了 Unmarshaler，null 会被调用 UnmarshalJSON 得到 RawMessage("null")，
// 而字段缺省时保持 nil，二者可区分（len(ID)==0 即 notification）。
type spikeMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   *spikeErrorObj  `json:"error"`
}

// spikeErrorObj 是 JSON-RPC 2.0 error 对象。
type spikeErrorObj struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// spikeResponse 是我方发出的 response / 反向 request 共用的写结构。
type spikeResponse struct {
	JSONRPC string `json:"jsonrpc"`
	// omitempty 关键：notification 绝不能带 id 字段——否则对端会把
	// "id":null 误判为 request/response（nil RawMessage 会被编码成 null）。
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *spikeErrorObj  `json:"error,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  any             `json:"params,omitempty"`
}

// spikeSession 是 session/prompt 取消语义所需的最小会话状态。
type spikeSession struct {
	id string

	// cancelCh 属于「当前进行中的 prompt」：prompt 开始时重建，
	// session/cancel 到达时 close 并置 nil。用 close 而非 send，
	// 即使 cancel 早于 prompt 进入 select 也不会丢信号（经验点）。
	cancelCh  chan struct{}
	prompting bool
	mu        sync.Mutex
}

// spikeServer 是最小 ACP server。Serve 单 goroutine 顺序读帧，
// 每个 request/notification 派生 goroutine 处理；写侧用互斥锁串行化，
// 因此并发请求的响应天然按各自 id 写回，不会错乱。
type spikeServer struct {
	w   io.Writer
	wmu sync.Mutex

	mu       sync.Mutex
	sessions map[string]*spikeSession
	pending  map[string]chan spikeMessage // 反向请求的待配对响应，key=string(id)
	seq      int

	// releaseAll 是测试钩子：阻塞式 prompt 等待 cancel 或该信号。
	// 生产实现里这里会是 LLM 流的真实结束事件。
	releaseAll chan struct{}
}

func newSpikeServer(w io.Writer) *spikeServer {
	return &spikeServer{
		w:          w,
		sessions:   make(map[string]*spikeSession),
		pending:    make(map[string]chan spikeMessage),
		releaseAll: make(chan struct{}),
	}
}

// releasePrompts 释放所有阻塞中的 prompt（测试钩子，模拟回合正常结束）。
func (s *spikeServer) releasePrompts() {
	select {
	case <-s.releaseAll: // 已关闭
	default:
		close(s.releaseAll)
	}
}

// Serve 从 r 按行读取 NDJSON 帧并分发，直到 EOF / 读错误 / ctx 取消。
func (s *spikeServer) Serve(ctx context.Context, r io.Reader) error {
	// 关键经验：不要用 bufio.Scanner——默认 64KB token 上限会静默截断
	// 大 prompt 帧。bufio.Reader.ReadBytes 无上限（生产实现应自行加行上限）。
	br := bufio.NewReader(r)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		line, err := br.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			s.handleLine(ctx, trimmed)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func (s *spikeServer) handleLine(ctx context.Context, line []byte) {
	var msg spikeMessage
	if err := json.Unmarshal(line, &msg); err != nil {
		// 帧无法解析：id 未知，按规范回 id=null 的 parse error。
		_ = s.writeMessage(spikeResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &spikeErrorObj{Code: spikeErrParseError, Message: "Parse error"},
		})
		return
	}

	switch {
	case msg.Method != "" && len(msg.ID) == 0:
		// notification：分发但绝不回响应（即使方法不存在）。
		go s.dispatchNotification(ctx, msg)
	case msg.Method != "":
		// request：派生 goroutine 处理，保证并发请求互不阻塞。
		go s.dispatchRequest(ctx, msg)
	default:
		// response：配对到我方先前发出的反向请求。
		s.deliverResponse(msg)
	}
}

// dispatchRequest 处理带 id 的 request：总是回 result 或 error 响应。
func (s *spikeServer) dispatchRequest(ctx context.Context, msg spikeMessage) {
	resp := spikeResponse{JSONRPC: "2.0", ID: msg.ID}
	result, rpcErr := s.callHandler(ctx, msg.Method, msg.Params)
	if rpcErr != nil {
		resp.Error = rpcErr
	} else {
		resp.Result = result
	}
	_ = s.writeMessage(resp)
}

// dispatchNotification 处理无 id 的 notification：不回任何响应，
// 未知方法静默丢弃（JSON-RPC 规范行为）。
func (s *spikeServer) dispatchNotification(ctx context.Context, msg spikeMessage) {
	_, _ = s.callHandler(ctx, msg.Method, msg.Params)
}

func (s *spikeServer) callHandler(ctx context.Context, method string, params json.RawMessage) (any, *spikeErrorObj) {
	switch method {
	case "initialize":
		return s.handleInitialize(params)
	case "session/new":
		return s.handleSessionNew(params)
	case "session/prompt":
		return s.handleSessionPrompt(ctx, params)
	case "session/cancel":
		return s.handleSessionCancel(params)
	default:
		return nil, &spikeErrorObj{Code: spikeErrMethodNotFound, Message: "Method not found: " + method}
	}
}

// deliverResponse 把对端的 response 配对给等待中的反向请求。
func (s *spikeServer) deliverResponse(msg spikeMessage) {
	key := string(msg.ID)
	s.mu.Lock()
	ch, ok := s.pending[key]
	if ok {
		delete(s.pending, key)
	}
	s.mu.Unlock()
	if ok {
		ch <- msg
	}
	// 无 pending 的孤儿 response 直接丢弃（对端不应如此，但 spike 不判错）。
}

// sendClientRequest 实现双向能力：agent→client 发 request 并等待响应。
// id 配对 = 写请求前注册 pending[key]，读循环收到 response 后按 key 投递。
func (s *spikeServer) sendClientRequest(ctx context.Context, method string, params any) (json.RawMessage, *spikeErrorObj) {
	s.mu.Lock()
	s.seq++
	id := fmt.Sprintf("srv-%d", s.seq)
	rawID, _ := json.Marshal(id)
	ch := make(chan spikeMessage, 1)
	// 配对 key 必须用线上字节形式 string(rawID)（带引号），与收到的
	// response 的 id RawMessage 一致；用裸字符串 "srv-1" 会永远错配。
	s.pending[string(rawID)] = ch
	s.mu.Unlock()

	if err := s.writeMessage(spikeResponse{
		JSONRPC: "2.0",
		ID:      rawID,
		Method:  method,
		Params:  params,
	}); err != nil {
		return nil, &spikeErrorObj{Code: spikeErrInternalError, Message: "write client request: " + err.Error()}
	}

	select {
	case resp := <-ch:
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	case <-ctx.Done():
		return nil, &spikeErrorObj{Code: spikeErrInternalError, Message: "client request canceled: " + ctx.Err().Error()}
	}
}

func (s *spikeServer) writeMessage(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	s.wmu.Lock()
	defer s.wmu.Unlock()
	_, err = s.w.Write(b)
	return err
}

// --- ACP v1 最小 handler ---

func (s *spikeServer) handleInitialize(_ json.RawMessage) (any, *spikeErrorObj) {
	return map[string]any{
		"protocolVersion": 1,
		"agentCapabilities": map[string]any{
			"loadSession": false,
			"promptCapabilities": map[string]any{
				"image":           false,
				"embeddedContext": false,
			},
		},
	}, nil
}

func (s *spikeServer) handleSessionNew(_ json.RawMessage) (any, *spikeErrorObj) {
	s.mu.Lock()
	s.seq++
	sessID := fmt.Sprintf("sess-%d", s.seq)
	s.sessions[sessID] = &spikeSession{id: sessID}
	s.mu.Unlock()
	return map[string]any{"sessionId": sessID}, nil
}

type spikePromptParams struct {
	SessionID         string `json:"sessionId"`
	Chunks            int    `json:"chunks"`            // 发送的 message chunk 数
	Blocking          bool   `json:"blocking"`          // true 时回合阻塞，等待 cancel 或 release
	RequestPermission bool   `json:"requestPermission"` // true 时先向 client 发反向请求
}

func (s *spikeServer) handleSessionPrompt(ctx context.Context, raw json.RawMessage) (any, *spikeErrorObj) {
	var p spikePromptParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &spikeErrorObj{Code: spikeErrInternalError, Message: "invalid prompt params"}
	}
	if p.Chunks <= 0 {
		p.Chunks = 1
	}

	// 注册本次 prompt 的取消通道（per-prompt，避免旧 cancel 影响新回合）。
	s.mu.Lock()
	sess, ok := s.sessions[p.SessionID]
	s.mu.Unlock()
	if !ok {
		return nil, &spikeErrorObj{Code: spikeErrInternalError, Message: "unknown session: " + p.SessionID}
	}
	sess.mu.Lock()
	sess.cancelCh = make(chan struct{})
	sess.prompting = true
	cancelCh := sess.cancelCh
	sess.mu.Unlock()
	defer func() {
		sess.mu.Lock()
		sess.prompting = false
		sess.cancelCh = nil
		sess.mu.Unlock()
	}()

	// 双向能力验证：prompt 中途向 client 发 session/request_permission。
	if p.RequestPermission {
		if _, rpcErr := s.sendClientRequest(ctx, "session/request_permission", map[string]any{
			"sessionId": p.SessionID,
			"toolCall":  map[string]any{"toolCallId": "toolu_spike_1", "title": "spike tool"},
		}); rpcErr != nil {
			return nil, rpcErr
		}
	}

	// 流式输出：同一回合的 chunk 共享 messageId。
	messageID := "msg-" + p.SessionID
	for i := 0; i < p.Chunks; i++ {
		_ = s.writeMessage(spikeResponse{
			JSONRPC: "2.0",
			Method:  "session/update",
			Params: map[string]any{
				"sessionId": p.SessionID,
				"update": map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"messageId":     messageID,
					"content":       map[string]any{"type": "text", "text": fmt.Sprintf("chunk-%d", i)},
				},
			},
		})
	}

	if p.Blocking {
		// 慢回合：挂起直到 cancel（→ cancelled）、release（→ end_turn）或连接关闭。
		select {
		case <-cancelCh:
			return map[string]any{"stopReason": "cancelled"}, nil
		case <-s.releaseAll:
			return map[string]any{"stopReason": "end_turn"}, nil
		case <-ctx.Done():
			return nil, &spikeErrorObj{Code: spikeErrInternalError, Message: "connection closed mid-turn"}
		}
	}

	return map[string]any{"stopReason": "end_turn"}, nil
}

type spikeCancelParams struct {
	SessionID string `json:"sessionId"`
}

// handleSessionCancel 是 notification handler：中断进行中的 prompt。
// close(cancelCh) 是幂等信号——cancel 早于 prompt select 也不丢；
// 无进行中 prompt（cancelCh==nil）时为 no-op。
func (s *spikeServer) handleSessionCancel(raw json.RawMessage) (any, *spikeErrorObj) {
	var p spikeCancelParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, nil
	}
	s.mu.Lock()
	sess, ok := s.sessions[p.SessionID]
	s.mu.Unlock()
	if !ok {
		return nil, nil
	}
	sess.mu.Lock()
	if sess.prompting && sess.cancelCh != nil {
		close(sess.cancelCh)
		sess.cancelCh = nil
	}
	sess.mu.Unlock()
	return nil, nil
}
