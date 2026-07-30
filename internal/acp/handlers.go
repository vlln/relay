package acp

import (
	"encoding/json"
	"os"
	"strings"
)

// --- initialize（interface-0001 §3） ---

type initializeParams struct {
	ProtocolVersion int `json:"protocolVersion"`
}

func (s *Server) handleInitialize(raw json.RawMessage) (any, *ErrorObj) {
	s.stateMu.Lock()
	if s.initialized {
		s.stateMu.Unlock()
		return nil, rpcErr(ErrInvalidRequest, "Invalid Request: duplicate initialize")
	}
	s.stateMu.Unlock()

	var p initializeParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, rpcErr(ErrInvalidParams, "Invalid params: "+err.Error())
	}

	s.stateMu.Lock()
	s.initialized = true
	s.stateMu.Unlock()

	// 版本协商（§3.2）：无论 client 宣告何值都回自己支持的 1，
	// 不报错——是否兼容由 client 判定。
	return map[string]any{
		"protocolVersion": 1,
		"agentCapabilities": map[string]any{
			"loadSession": true,
			"sessionCapabilities": map[string]any{
				"list": map[string]any{},
			},
			"promptCapabilities": map[string]any{
				"image":           false,
				"audio":           false,
				"embeddedContext": false,
			},
			"mcpCapabilities": map[string]any{
				"http": true,
				"sse":  true,
			},
			"_meta": map[string]any{
				"relay": map[string]any{
					"rewind":   true,
					"navigate": true,
					"edit":     true,
					"tree":     true,
					"fork":     true,
				},
			},
			"auth": map[string]any{},
		},
		"authMethods": []any{},
		"agentInfo":   map[string]any{"name": "relay", "title": "Relay", "version": s.version},
	}, nil
}

// --- session/new（interface-0001 §4） ---

type sessionNewParams struct {
	CWD                   string          `json:"cwd"`
	MCPServers            json.RawMessage `json:"mcpServers"`
	AdditionalDirectories []any           `json:"additionalDirectories"`
}

func (s *Server) handleSessionNew(raw json.RawMessage) (any, *ErrorObj) {
	var p sessionNewParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, rpcErr(ErrInvalidParams, "Invalid params: "+err.Error())
	}
	// cwd：必填、绝对路径、目录必须存在（§4.1 / §4.3 错误表）。
	if p.CWD == "" || !strings.HasPrefix(p.CWD, "/") {
		return nil, rpcErr(ErrInvalidParams, "Invalid params: cwd must be an absolute path")
	}
	if info, err := os.Stat(p.CWD); err != nil || !info.IsDir() {
		return nil, rpcErr(ErrInvalidParams, "Invalid params: cwd does not exist: "+p.CWD)
	}
	// mcpServers 必填（可为空数组）。
	if len(p.MCPServers) == 0 {
		return nil, rpcErr(ErrInvalidParams, "Invalid params: mcpServers is required")
	}
	// additionalDirectories 非空 → 显式失败，不静默忽略（透明原则）。
	if len(p.AdditionalDirectories) > 0 {
		return nil, rpcErr(ErrInvalidParams, "Invalid params: additionalDirectories not supported")
	}

	// 绑定决策与创建全程持锁：并发 session/new 不会双双通过
	// newCalls 检查（provider.Create 可能做磁盘 I/O，串行化可接受——
	// 一进程一会话下 session/new 至多受理一次）。
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.newCalls > 0 {
		// 绑定冲突是进程生命周期内的永久状态，重试不会成功（§4.3）。
		return nil, rpcErr(ErrSessionAlreadyBound, "session_already_bound")
	}

	bound, _ := s.boundSessionLocked()
	if bound != nil {
		// 启动期已绑定：第 1 次幂等返回绑定会话 id，不创建新目录（§4.3）。
		s.newCalls = 1
		return sessionNewResult(bound), nil
	}

	created, err := s.provider.Create(p.CWD, p.MCPServers)
	if err != nil {
		// 创建失败不计入受理次数：连接保持可用，client 可修正后重试。
		return nil, rpcErrData(ErrInternalError, "session create failed", err.Error())
	}
	s.bound = created
	s.boundChecked = true
	s.newCalls = 1
	return sessionNewResult(created), nil
}

func sessionNewResult(state *SessionState) map[string]any {
	result := map[string]any{"sessionId": state.ID}
	if state.ConfigOptions != nil {
		result["configOptions"] = state.ConfigOptions()
	}
	return result
}

// --- session/load（interface-0001 §5） ---

type sessionLoadParams struct {
	SessionID             string          `json:"sessionId"`
	CWD                   string          `json:"cwd"`
	MCPServers            json.RawMessage `json:"mcpServers"`
	AdditionalDirectories []any           `json:"additionalDirectories"`
}

func (s *Server) handleSessionLoad(raw json.RawMessage) (any, *ErrorObj) {
	var p sessionLoadParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, rpcErr(ErrInvalidParams, "Invalid params: "+err.Error())
	}
	if p.SessionID == "" {
		return nil, rpcErr(ErrInvalidParams, "Invalid params: sessionId is required")
	}
	if len(p.MCPServers) == 0 {
		return nil, rpcErr(ErrInvalidParams, "Invalid params: mcpServers is required")
	}
	if len(p.AdditionalDirectories) > 0 {
		return nil, rpcErr(ErrInvalidParams, "Invalid params: additionalDirectories not supported")
	}

	bound, boundErr := s.boundSession()
	if bound == nil || bound.ID != p.SessionID {
		// 一进程一会话：id 只有「等于绑定会话」与「不等于」两种结果（§5.4）。
		return nil, rpcErr(ErrResourceNotFound, "Resource not found: "+p.SessionID)
	}
	if boundErr != nil {
		// 绑定目录损坏：-32603，错误前未发出任何 update（无部分重放，§5.4）。
		// 优先于 cwd 校验——manifest 不可读时 cwd 无法核对。
		return nil, rpcErrData(ErrInternalError, "session load failed", boundErr.Error())
	}
	if p.CWD != bound.CWD {
		return nil, rpcErr(ErrInvalidParams, "Invalid params: cwd does not match session manifest")
	}

	// 重放活跃路径投影：全部 update 流发出后才回成功响应（§5.2）。
	// 空会话（无 record）零 update，直接成功。
	var initialConfig []any
	if bound.InitialConfigOptions != nil {
		initialConfig = bound.InitialConfigOptions()
	}
	for _, n := range ReplayUpdates(p.SessionID, bound.ActivePath(), initialConfig) {
		if err := s.conn.Notify(n.Method, n.Params); err != nil {
			return nil, rpcErrData(ErrInternalError, "replay write failed", err.Error())
		}
	}
	return nil, nil
}
