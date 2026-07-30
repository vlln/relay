package acp

import (
	"context"
	"encoding/json"
	"strings"
)

// TurnDriver 是绑定会话的 turn 运行时操作接口，由进程入口
// （cmd/relay 的内核桥接）实现。Server 的三方法 handler 调用它。
type TurnDriver interface {
	// Prompt 执行一个 turn，阻塞至收尾。stopReason 五值之一
	//（end_turn/max_tokens/max_turn_requests/refusal/cancelled）；
	// 模型/工具失败返回 rpcErr=-32603（errData 为错误描述）；
	// turn 进行中再调用返回 -32003 busy。
	Prompt(ctx context.Context, content string) (stopReason string, errData any, rpcErr *ErrorObj)
	// Cancel 中断进行中的 turn；空闲时 no-op。
	Cancel()
	// SetConfig 落一条配置变更 record（model → model_change；
	// thought_level → model_options_change），返回变更后的完整
	// 配置状态（§8.1 形状）。configId/value 由 server 侧先行校验。
	SetConfig(configID, value string) (configOptions []any, rpcErr *ErrorObj)

	// Rewind 把活跃叶移到 targetId（RewriteToUserMessage），可选
	// summarize 产生 branch_summary。返回 head（§10.2 形状）。
	// turn 进行中返回 -32003 busy。
	Rewind(ctx context.Context, targetID string, summarize bool) (head any, rpcErr *ErrorObj)
	// Navigate 把 HEAD 移到 targetId（空串 = 分支起点哨兵，§10.4）。
	// 返回 head。turn 进行中返回 -32003 busy。
	Navigate(ctx context.Context, targetID string) (head any, rpcErr *ErrorObj)
	// Edit 把 HEAD 移到 targetId 的前驱位置，返回原内容 + head（§10.5）。
	// turn 进行中返回 -32003 busy。
	Edit(ctx context.Context, targetID string) (content any, head any, rpcErr *ErrorObj)
	// Tree 返回会话树投影（activeLeafId + nodes，§10.3）。只读，turn 中可调用。
	Tree() any
	// Fork 创建新会话副本（active path 全量复制），返回新会话 id（§10.5）。
	// turn 进行中返回 -32003 busy。
	Fork() (newSessionID string, rpcErr *ErrorObj)

	// SetPermissionHook 注册 PreToolUse 权限钩子（ACP permission 桥接）。
	// 钩子在工具调用前向 client 发 session/request_permission 并等待应答。
	SetPermissionHook()
}

// --- session/prompt（interface-0001 §6） ---

type promptParams struct {
	SessionID string           `json:"sessionId"`
	Prompt    []map[string]any `json:"prompt"`
}

// promptContent 校验并抽取 prompt 内容块（§6.1：text + resource_link
// 子集；image/audio/resource → -32602，整个请求不执行）。
// user 消息按 record 语义落盘为纯文本：text 块原样，resource_link
// 块以「name (uri)」文本形式并入。
func promptContent(p promptParams) (string, *ErrorObj) {
	if len(p.Prompt) == 0 {
		return "", rpcErr(ErrInvalidParams, "Invalid params: prompt must be a non-empty array")
	}
	var parts []string
	for _, block := range p.Prompt {
		blockType, _ := block["type"].(string)
		switch blockType {
		case "text":
			text, _ := block["text"].(string)
			parts = append(parts, text)
		case "resource_link":
			name, _ := block["name"].(string)
			uri, _ := block["uri"].(string)
			parts = append(parts, name+" ("+uri+")")
		case "image", "audio", "resource":
			return "", rpcErr(ErrInvalidParams, "Invalid params: unsupported content block type: "+blockType)
		default:
			return "", rpcErr(ErrInvalidParams, "Invalid params: unknown content block type: "+blockType)
		}
	}
	content := strings.TrimSpace(strings.Join(parts, "\n"))
	if content == "" {
		return "", rpcErr(ErrInvalidParams, "Invalid params: prompt content is empty")
	}
	return content, nil
}

func (s *Server) handleSessionPrompt(ctx context.Context, raw json.RawMessage) (any, *ErrorObj) {
	var p promptParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, rpcErr(ErrInvalidParams, "Invalid params: "+err.Error())
	}
	content, contentErr := promptContent(p)
	if contentErr != nil {
		return nil, contentErr
	}

	bound, _ := s.boundSession()
	if bound == nil || bound.ID != p.SessionID {
		return nil, rpcErr(ErrResourceNotFound, "Resource not found: "+p.SessionID)
	}
	if bound.Turn == nil {
		return nil, rpcErr(ErrInternalError, "session runtime unavailable")
	}

	stopReason, errData, turnErr := bound.Turn.Prompt(ctx, content)
	if turnErr != nil {
		return nil, turnErr
	}
	if errData != nil {
		// 模型/工具失败（§6.3）：失败落 records，响应 -32603 携带错误描述。
		return nil, rpcErrData(ErrInternalError, "turn failed", errData)
	}
	return map[string]any{"stopReason": stopReason}, nil
}

// --- session/cancel（interface-0001 §7） ---

type cancelParams struct {
	SessionID string `json:"sessionId"`
}

// handleSessionCancel 是 notification handler：sessionId 等于绑定会话时
// abort 当前 turn；不等于按未知 notification 忽略；空闲 no-op。
func (s *Server) handleSessionCancel(raw json.RawMessage) (any, *ErrorObj) {
	var p cancelParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, nil
	}
	bound, _ := s.boundSession()
	if bound == nil || bound.ID != p.SessionID || bound.Turn == nil {
		return nil, nil
	}
	bound.Turn.Cancel()
	return nil, nil
}

// --- session/set_config_option（interface-0001 §8） ---

type setConfigParams struct {
	SessionID string `json:"sessionId"`
	ConfigID  string `json:"configId"`
	Value     string `json:"value"`
}

func (s *Server) handleSetConfigOption(raw json.RawMessage) (any, *ErrorObj) {
	var p setConfigParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, rpcErr(ErrInvalidParams, "Invalid params: "+err.Error())
	}
	bound, _ := s.boundSession()
	if bound == nil || bound.ID != p.SessionID {
		return nil, rpcErr(ErrResourceNotFound, "Resource not found: "+p.SessionID)
	}
	if bound.Turn == nil {
		return nil, rpcErr(ErrInternalError, "session runtime unavailable")
	}

	// server 侧校验（§8.4）：configId 未知 / value 未宣告 → -32602，
	// records 不落任何变更。
	if rpcErr := validateConfigValue(bound.ConfigOptions, p.ConfigID, p.Value); rpcErr != nil {
		return nil, rpcErr
	}

	configOptions, rpcErr := bound.Turn.SetConfig(p.ConfigID, p.Value)
	if rpcErr != nil {
		return nil, rpcErr
	}

	// 变更生效：广播 config_option_update（完整配置状态，§8.3）后响应。
	_ = s.conn.Notify("session/update", map[string]any{
		"sessionId": bound.ID,
		"update": map[string]any{
			"sessionUpdate": "config_option_update",
			"configOptions": configOptions,
		},
	})
	return map[string]any{"configOptions": configOptions}, nil
}

// validateConfigValue 校验 configId 在已宣告 options 中且 value 属于
// 该 option 的可选值表。
func validateConfigValue(configOptionsFn func() []any, configID, value string) *ErrorObj {
	if configID == "" {
		return rpcErr(ErrInvalidParams, "Invalid params: configId is required")
	}
	if configOptionsFn == nil {
		return rpcErr(ErrInvalidParams, "Invalid params: no config options declared")
	}
	for _, opt := range configOptionsFn() {
		om, _ := opt.(map[string]any)
		if om == nil || om["id"] != configID {
			continue
		}
		choices, _ := om["options"].([]any)
		for _, choice := range choices {
			if cm, _ := choice.(map[string]any); cm != nil && cm["value"] == value {
				return nil
			}
		}
		return rpcErr(ErrInvalidParams, "Invalid params: value not in declared options: "+value)
	}
	return rpcErr(ErrInvalidParams, "Invalid params: unknown configId: "+configID)
}

// --- _relay/rewind（interface-0001 §10.1） ---

type rewindParams struct {
	SessionID string `json:"sessionId"`
	TargetID  string `json:"targetId"`
	Summarize bool   `json:"summarize"`
}

func (s *Server) handleRelayRewind(ctx context.Context, raw json.RawMessage) (any, *ErrorObj) {
	var p rewindParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, rpcErr(ErrInvalidParams, "Invalid params: "+err.Error())
	}
	bound, _ := s.boundSession()
	if bound == nil || bound.ID != p.SessionID {
		return nil, rpcErr(ErrResourceNotFound, "Resource not found: "+p.SessionID)
	}
	if bound.Turn == nil {
		return nil, rpcErr(ErrInternalError, "session runtime unavailable")
	}
	head, rpcErr := bound.Turn.Rewind(ctx, p.TargetID, p.Summarize)
	if rpcErr != nil {
		return nil, rpcErr
	}
	return map[string]any{"head": head}, nil
}

// --- _relay/navigate（interface-0001 §10.4） ---

type navigateParams struct {
	SessionID string `json:"sessionId"`
	TargetID  string `json:"targetId"`
}

func (s *Server) handleRelayNavigate(ctx context.Context, raw json.RawMessage) (any, *ErrorObj) {
	var p navigateParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, rpcErr(ErrInvalidParams, "Invalid params: "+err.Error())
	}
	bound, _ := s.boundSession()
	if bound == nil || bound.ID != p.SessionID {
		return nil, rpcErr(ErrResourceNotFound, "Resource not found: "+p.SessionID)
	}
	if bound.Turn == nil {
		return nil, rpcErr(ErrInternalError, "session runtime unavailable")
	}
	head, rpcErr := bound.Turn.Navigate(ctx, p.TargetID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	return map[string]any{"head": head}, nil
}

// --- _relay/edit（interface-0001 §10.5） ---

type editParams struct {
	SessionID string `json:"sessionId"`
	TargetID  string `json:"targetId"`
}

func (s *Server) handleRelayEdit(ctx context.Context, raw json.RawMessage) (any, *ErrorObj) {
	var p editParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, rpcErr(ErrInvalidParams, "Invalid params: "+err.Error())
	}
	bound, _ := s.boundSession()
	if bound == nil || bound.ID != p.SessionID {
		return nil, rpcErr(ErrResourceNotFound, "Resource not found: "+p.SessionID)
	}
	if bound.Turn == nil {
		return nil, rpcErr(ErrInternalError, "session runtime unavailable")
	}
	content, head, rpcErr := bound.Turn.Edit(ctx, p.TargetID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	return map[string]any{"content": content, "head": head}, nil
}

// --- _relay/tree（interface-0001 §10.3） ---

type treeParams struct {
	SessionID string `json:"sessionId"`
}

func (s *Server) handleRelayTree(raw json.RawMessage) (any, *ErrorObj) {
	var p treeParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, rpcErr(ErrInvalidParams, "Invalid params: "+err.Error())
	}
	bound, _ := s.boundSession()
	if bound == nil || bound.ID != p.SessionID {
		return nil, rpcErr(ErrResourceNotFound, "Resource not found: "+p.SessionID)
	}
	if bound.Turn == nil {
		return nil, rpcErr(ErrInternalError, "session runtime unavailable")
	}
	return bound.Turn.Tree(), nil
}

// --- _relay/fork（interface-0001 §10.5） ---

type forkParams struct {
	SessionID string `json:"sessionId"`
}

func (s *Server) handleRelayFork(ctx context.Context, raw json.RawMessage) (any, *ErrorObj) {
	var p forkParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, rpcErr(ErrInvalidParams, "Invalid params: "+err.Error())
	}
	bound, _ := s.boundSession()
	if bound == nil || bound.ID != p.SessionID {
		return nil, rpcErr(ErrResourceNotFound, "Resource not found: "+p.SessionID)
	}
	if bound.Turn == nil {
		return nil, rpcErr(ErrInternalError, "session runtime unavailable")
	}
	newSessionID, rpcErr := bound.Turn.Fork()
	if rpcErr != nil {
		return nil, rpcErr
	}
	return map[string]any{"newSessionId": newSessionID}, nil
}
