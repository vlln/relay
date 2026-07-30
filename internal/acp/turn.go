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
			if cm, _ := choice.(map[string]any); cm != nil && cm["id"] == value {
				return nil
			}
		}
		return rpcErr(ErrInvalidParams, "Invalid params: value not in declared options: "+value)
	}
	return rpcErr(ErrInvalidParams, "Invalid params: unknown configId: "+configID)
}
