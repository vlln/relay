package provider

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// CompatConfig holds optional per-provider wire-compatibility overrides.
// Any unset (nil or empty) field falls back to automatic detection based on
// protocol, base_url, and model name.
type CompatConfig struct {
	MaxTokensField              string `json:"max_tokens_field,omitempty"`               // "max_tokens" | "max_completion_tokens"
	SupportsDeveloperRole       *bool  `json:"supports_developer_role,omitempty"`        // default true only for official OpenAI reasoning models
	SupportsUsageInStreaming    *bool  `json:"supports_usage_in_streaming,omitempty"`    // default true; gates stream_options.include_usage
	ThinkingFormat              string `json:"thinking_format,omitempty"`                // "openai" | "deepseek" | "openrouter" | "qwen"
	RequiresReasoningContent    *bool  `json:"requires_reasoning_content,omitempty"`     // default true for DeepSeek endpoints
	SupportsCacheControlOnTools *bool  `json:"supports_cache_control_on_tools,omitempty"` // default true (false for Fireworks etc.)
	PromptCaching               *bool  `json:"prompt_caching,omitempty"`                 // default true
	PromptCacheKey              string `json:"prompt_cache_key,omitempty"`               // optional explicit OpenAI prompt_cache_key
}

// ResolvedCompat is the concrete, fully-resolved compatibility configuration for a request.
type ResolvedCompat struct {
	MaxTokensField              string
	SupportsDeveloperRole       bool
	SupportsUsageInStreaming    bool
	ThinkingFormat              string
	RequiresReasoningContent    bool
	SupportsCacheControlOnTools bool
	PromptCaching               bool
	PromptCacheKey              string
	IsOpenAIOfficial            bool
}

func isOpenAIReasoningModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	for _, pre := range []string{"o1", "o3", "o4", "gpt-5"} {
		if strings.HasPrefix(m, pre) {
			return true
		}
	}
	return false
}

// ResolveCompat merges explicit CompatConfig overrides over host/model auto-detection.
func ResolveCompat(protocol, baseURL, model string, ov *CompatConfig) ResolvedCompat {
	lowerURL := strings.ToLower(strings.TrimSpace(baseURL))
	isOpenAI := strings.Contains(lowerURL, "api.openai.com")
	isDeepSeek := strings.Contains(lowerURL, "deepseek")
	isOpenRouter := strings.Contains(lowerURL, "openrouter.ai")
	isFireworks := strings.Contains(lowerURL, "fireworks.ai")
	isQwen := strings.Contains(lowerURL, "dashscope") || strings.Contains(lowerURL, "aliyuncs.com")

	rc := ResolvedCompat{
		MaxTokensField:              "max_tokens",
		SupportsDeveloperRole:       isOpenAI && isOpenAIReasoningModel(model),
		SupportsUsageInStreaming:    true,
		ThinkingFormat:              "openai",
		RequiresReasoningContent:    isDeepSeek,
		SupportsCacheControlOnTools: !isFireworks,
		PromptCaching:               true,
		IsOpenAIOfficial:            isOpenAI,
	}
	if isOpenAI && isOpenAIReasoningModel(model) {
		rc.MaxTokensField = "max_completion_tokens"
	}
	switch {
	case isDeepSeek:
		rc.ThinkingFormat = "deepseek"
	case isOpenRouter:
		rc.ThinkingFormat = "openrouter"
	case isQwen:
		rc.ThinkingFormat = "qwen"
	}
	if ov == nil {
		return rc
	}
	if f := strings.TrimSpace(ov.MaxTokensField); f != "" {
		rc.MaxTokensField = f
	}
	if ov.SupportsDeveloperRole != nil {
		rc.SupportsDeveloperRole = *ov.SupportsDeveloperRole
	}
	if ov.SupportsUsageInStreaming != nil {
		rc.SupportsUsageInStreaming = *ov.SupportsUsageInStreaming
	}
	if tf := strings.TrimSpace(ov.ThinkingFormat); tf != "" {
		rc.ThinkingFormat = strings.ToLower(tf)
	}
	if ov.RequiresReasoningContent != nil {
		rc.RequiresReasoningContent = *ov.RequiresReasoningContent
	}
	if ov.SupportsCacheControlOnTools != nil {
		rc.SupportsCacheControlOnTools = *ov.SupportsCacheControlOnTools
	}
	if ov.PromptCaching != nil {
		rc.PromptCaching = *ov.PromptCaching
	}
	if k := strings.TrimSpace(ov.PromptCacheKey); k != "" {
		rc.PromptCacheKey = k
	}
	return rc
}

func shortIDHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4]) // 8 hex chars
}

func sanitizeToolID(id string, maxLen int) string {
	if id == "" {
		return ""
	}
	valid := len(id) <= maxLen
	if valid {
		for i := 0; i < len(id); i++ {
			c := id[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
				valid = false
				break
			}
		}
	}
	if valid {
		return id
	}
	var b strings.Builder
	b.Grow(len(id))
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	clean := b.String()
	h := shortIDHash(id)
	prefixMax := maxLen - len(h) - 1
	if prefixMax < 1 {
		return h[:min(len(h), maxLen)]
	}
	if len(clean) > prefixMax {
		clean = clean[:prefixMax]
	}
	return clean + "_" + h
}

// normalizeAnthropicToolID enforces Anthropic's [a-zA-Z0-9_-]{1,64} tool_use.id rule.
func normalizeAnthropicToolID(id string) string {
	return sanitizeToolID(id, 64)
}

// normalizeOpenAIToolID enforces OpenAI Chat's 40-char tool_call_id limit and folds
// pipe-delimited OpenAI Responses IDs (`call_id|item_id`) without collisions.
func normalizeOpenAIToolID(id string) string {
	return sanitizeToolID(id, 40)
}

func formatOpenAIToolResult(content string, isError bool) string {
	if !isError {
		return content
	}
	if strings.HasPrefix(content, "[tool error]") {
		return content
	}
	if strings.TrimSpace(content) == "" {
		return "[tool error]"
	}
	return "[tool error]\n" + content
}
