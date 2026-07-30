package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
)

// Message 是一条 JSON-RPC 2.0 线上消息的通用视图。
// 判别规则（interface-0001 §2.2）：
//   - Method 非空 且 ID 为空       → notification
//   - Method 非空 且 ID 非空       → request
//   - Method 为空 且 ID 非空       → response（对端回复我方反向请求）
//
// 注意：ID 必须用非指针 json.RawMessage。若用 *json.RawMessage，
// "id": null 会解出 nil，与「无 id 字段」无法区分；非指针 RawMessage
// 实现了 Unmarshaler，null 会被解成 RawMessage("null")，
// 而字段缺省时保持 nil，二者可区分（len(ID)==0 即 notification）。
type Message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   *ErrorObj       `json:"error"`
}

// frame 是我方发出的 response / notification / 反向 request 共用的写结构。
type frame struct {
	JSONRPC string `json:"jsonrpc"`
	// omitempty 关键：notification 绝不能带 id 字段——否则对端会把
	// "id":null 误判为 request/response（nil RawMessage 会被编码成 null）。
	ID json.RawMessage `json:"id,omitempty"`
	// Result/Params 用 json.RawMessage 而非 any：any + omitempty 会把
	// 空对象/空数组的动态值判为 empty 而丢字段（如 session/load 的
	// result {}），RawMessage 只在 nil 时省略，原样透传字节。
	Result json.RawMessage `json:"result,omitempty"`
	Error  *ErrorObj       `json:"error,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
}

// Conn 是 ACP 连接的写侧与反向请求配对层。读循环在 Server.Serve。
type Conn struct {
	w   io.Writer
	wmu sync.Mutex

	mu      sync.Mutex
	pending map[string]chan Message // 反向请求的待配对响应，key=string(rawID)
	seq     int64

	// OnOrphanResponse 在无 pending 的孤儿 response 到达时调用
	//（interface-0001 §2.4：忽略并记 kernel.log）。可为 nil。
	OnOrphanResponse func(msg Message)
}

func NewConn(w io.Writer) *Conn {
	return &Conn{
		w:       w,
		pending: make(map[string]chan Message),
	}
}

// writeFrame 序列化并写入一帧（末尾补 \n），写锁串行化并发写。
func (c *Conn) writeFrame(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err = c.w.Write(b)
	return err
}

// marshalRaw 把任意值编成 RawMessage；nil → "null"（result 显式空值）。
func marshalRaw(v any) (json.RawMessage, error) {
	if v == nil {
		return json.RawMessage("null"), nil
	}
	return json.Marshal(v)
}

// RespondResult / RespondError 回 request 的响应，ID 原样 echo。
func (c *Conn) RespondResult(id json.RawMessage, result any) error {
	raw, err := marshalRaw(result)
	if err != nil {
		return err
	}
	return c.writeFrame(frame{JSONRPC: "2.0", ID: id, Result: raw})
}

func (c *Conn) RespondError(id json.RawMessage, e *ErrorObj) error {
	return c.writeFrame(frame{JSONRPC: "2.0", ID: id, Error: e})
}

// Notify 发 notification（无 id）。
func (c *Conn) Notify(method string, params any) error {
	raw, err := marshalRaw(params)
	if err != nil {
		return err
	}
	return c.writeFrame(frame{JSONRPC: "2.0", Method: method, Params: raw})
}

// deliverResponse 把对端的 response 配对给等待中的反向请求。
// 无 pending 的孤儿 response 忽略并回调（§2.4）。
func (c *Conn) deliverResponse(msg Message) {
	key := string(msg.ID)
	c.mu.Lock()
	ch, ok := c.pending[key]
	if ok {
		delete(c.pending, key)
	}
	c.mu.Unlock()
	if ok {
		ch <- msg
		return
	}
	if c.OnOrphanResponse != nil {
		c.OnOrphanResponse(msg)
	}
}

// SendClientRequest 实现双向能力：agent→client 发 request 并等待响应。
// id 配对 = 写请求前注册 pending[key]，读循环收到 response 后按 key 投递。
// 配对 key 必须用线上字节形式 string(rawID)（带引号），与收到的
// response 的 id RawMessage 一致；用裸字符串会永远错配。
func (c *Conn) SendClientRequest(ctx context.Context, method string, paramsAny any) (json.RawMessage, *ErrorObj) {
	params, err := marshalRaw(paramsAny)
	if err != nil {
		return nil, rpcErr(ErrInternalError, "marshal client request params: "+err.Error())
	}

	c.mu.Lock()
	c.seq++
	id := fmt.Sprintf("srv-%d", c.seq)
	rawID, _ := json.Marshal(id)
	ch := make(chan Message, 1)
	c.pending[string(rawID)] = ch
	c.mu.Unlock()

	if err := c.writeFrame(frame{JSONRPC: "2.0", ID: rawID, Method: method, Params: params}); err != nil {
		c.mu.Lock()
		delete(c.pending, string(rawID))
		c.mu.Unlock()
		return nil, rpcErr(ErrInternalError, "write client request: "+err.Error())
	}

	select {
	case resp := <-ch:
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, string(rawID))
		c.mu.Unlock()
		return nil, rpcErr(ErrInternalError, "client request canceled: "+ctx.Err().Error())
	}
}
