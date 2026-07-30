// Package acp 实现 relay 对外协议：ACP v1（JSON-RPC 2.0 / NDJSON / stdio）。
//
// 契约依据：ADR-0003（传输选型与语义映射）、interface/0001-acp.md（字段级
// 权威，错误码位、幂等表、重放序列均以该文档为准）。帧层实现继承
// ADR-0003 spike（spike/acp-stdlib-server 分支）验证过的经验：
//   - ID 用非指针 json.RawMessage（区分 notification 与 "id":null）
//   - 单读循环 + per-request goroutine + 写锁串行化
//   - 反向请求 pending 配对 key = string(rawID)（线上字节形式）
//   - notification 响应绝不带 id 字段（omitempty）
package acp

// JSON-RPC 2.0 规范错误码。
const (
	ErrParseError     = -32700
	ErrInvalidRequest = -32600
	ErrMethodNotFound = -32601
	ErrInvalidParams  = -32602
	ErrInternalError  = -32603
)

// relay 自定义错误码（interface-0001 §12 错误码总表）。
const (
	ErrResourceNotFound    = -32002 // sessionId 不等于绑定会话
	ErrBusy                = -32003 // turn 进行中（瞬态，可重试）
	ErrSessionAlreadyBound = -32004 // 绑定冲突（永久，重试不会成功）
)

// ErrorObj 是 JSON-RPC 2.0 error 对象。
type ErrorObj struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func rpcErr(code int, message string) *ErrorObj {
	return &ErrorObj{Code: code, Message: message}
}

func rpcErrData(code int, message string, data any) *ErrorObj {
	return &ErrorObj{Code: code, Message: message, Data: data}
}
