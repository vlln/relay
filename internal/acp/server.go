package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
)

// SessionState 是进程绑定会话在 ACP 层的视图。由 Provider 实现方
// （cmd/relay 的 KernelEngine 桥接）填充。
type SessionState struct {
	ID  string
	CWD string
	// ActivePath 返回当前活跃路径投影（v1 形态 entry 列表）。
	ActivePath func() []map[string]any
	// ConfigOptions 返回当前完整配置状态（interface-0001 §8.1 形状）。
	ConfigOptions func() []any
	// InitialConfigOptions 返回会话初始完整配置状态（profile 默认值，
	// 未应用任何 model_change/model_options_change record），load 重放的
	// config_option_update 状态追踪起点（§5.2）。
	InitialConfigOptions func() []any
	// Turn 是绑定会话的 turn 运行时操作（prompt/cancel/set_config）。
	// 引擎未就绪时为 nil。
	Turn TurnDriver
}

// Provider 由进程入口实现：提供启动期绑定会话与 session/new 创建能力。
type Provider interface {
	// Bound 返回启动期绑定的会话；未绑定返回 (nil, nil)。
	// 绑定目录损坏（manifest 解析失败 / 布局版本不支持）返回 (state, err)，
	// err 用于 session/load 的 -32603（AC-0003-F-1，无部分重放）。
	Bound() (*SessionState, error)
	// Create 实现 session/new 的创建路径：建会话目录并完成内核初始化。
	Create(cwd string, mcpServers json.RawMessage) (*SessionState, error)
}

// Server 是 ACP v1 server。Serve 单 goroutine 顺序读帧，
// 每个 request 派生 goroutine 处理；写侧由 Conn 写锁串行化。
type Server struct {
	conn     *Conn
	provider Provider
	version  string

	stateMu      sync.Mutex
	initialized  bool
	bound        *SessionState
	boundErr     error
	boundChecked bool
	newCalls     int // session/new 受理次数（§4.3 幂等表）
}

func NewServer(w io.Writer, provider Provider, version string) *Server {
	return &Server{
		conn:     NewConn(w),
		provider: provider,
		version:  version,
	}
}

// Conn 暴露写侧与反向请求能力（turn 桥接 / permission 桥接使用）。
func (s *Server) Conn() *Conn { return s.conn }

// Serve 从 r 按行读取 NDJSON 帧并分发，直到 EOF / 读错误 / ctx 取消。
func (s *Server) Serve(ctx context.Context, r io.Reader) error {
	// 不要用 bufio.Scanner——默认 64KB token 上限会静默截断大帧。
	// interface-0001 §2.1 当前不设行长度上限。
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

func (s *Server) handleLine(ctx context.Context, line []byte) {
	// JSON-RPC batch（数组帧）不受理（§2.4）。
	if line[0] == '[' {
		_ = s.conn.RespondError(json.RawMessage("null"), rpcErr(ErrInvalidRequest, "Invalid Request: batch not supported"))
		return
	}

	var msg Message
	if err := json.Unmarshal(line, &msg); err != nil {
		// 帧无法解析：id 未知，按规范回 id=null 的 parse error，连接不中断。
		_ = s.conn.RespondError(json.RawMessage("null"), rpcErr(ErrParseError, "Parse error"))
		return
	}

	switch {
	case msg.Method != "" && len(msg.ID) == 0:
		// notification：分发但绝不回响应，未知方法静默丢弃。
		go s.dispatchNotification(ctx, msg)
	case msg.Method != "":
		// request：派生 goroutine 处理，保证并发请求互不阻塞。
		go s.dispatchRequest(ctx, msg)
	case len(msg.ID) > 0:
		// response：配对到我方先前发出的反向请求。
		s.conn.deliverResponse(msg)
	default:
		// 合法 JSON 但既不是 request/notification/response（§2.4）。
		_ = s.conn.RespondError(json.RawMessage("null"), rpcErr(ErrInvalidRequest, "Invalid Request"))
	}
}

func (s *Server) dispatchRequest(ctx context.Context, msg Message) {
	result, rpcErr := s.callHandler(ctx, msg.Method, msg.Params)
	if rpcErr != nil {
		_ = s.conn.RespondError(msg.ID, rpcErr)
	} else {
		_ = s.conn.RespondResult(msg.ID, result)
	}
}

func (s *Server) dispatchNotification(ctx context.Context, msg Message) {
	_, _ = s.callHandler(ctx, msg.Method, msg.Params)
}

func (s *Server) callHandler(ctx context.Context, method string, params json.RawMessage) (any, *ErrorObj) {
	// initialize 必须是连接上的第一个 request（§3）；session/* 与
	// _relay/* 在 initialize 完成前到达 → -32600，不执行任何内核操作。
	if method != "initialize" && !s.isInitialized() &&
		(strings.HasPrefix(method, "session/") || strings.HasPrefix(method, "_relay/")) {
		return nil, rpcErr(ErrInvalidRequest, "Invalid Request: initialize must be the first request")
	}

	switch method {
	case "initialize":
		return s.handleInitialize(params)
	case "session/new":
		return s.handleSessionNew(params)
	case "session/load":
		return s.handleSessionLoad(params)
	case "session/prompt":
		return s.handleSessionPrompt(ctx, params)
	case "session/cancel":
		return s.handleSessionCancel(params)
	case "session/set_config_option":
		return s.handleSetConfigOption(params)
	case "_relay/rewind":
		return s.handleRelayRewind(ctx, params)
	case "_relay/navigate":
		return s.handleRelayNavigate(ctx, params)
	case "_relay/edit":
		return s.handleRelayEdit(ctx, params)
	case "_relay/tree":
		return s.handleRelayTree(params)
	case "_relay/fork":
		return s.handleRelayFork(ctx, params)
	default:
		return nil, rpcErr(ErrMethodNotFound, "Method not found: "+method)
	}
}

func (s *Server) isInitialized() bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.initialized
}

// boundSession 惰性解析启动期绑定（缓存结果）。
func (s *Server) boundSession() (*SessionState, error) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.boundSessionLocked()
}

// boundSessionLocked 是 boundSession 的持锁变体（调用方须已持有 stateMu）。
func (s *Server) boundSessionLocked() (*SessionState, error) {
	if !s.boundChecked {
		s.bound, s.boundErr = s.provider.Bound()
		s.boundChecked = true
	}
	return s.bound, s.boundErr
}
