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
	MaxImageEdge                int    `json:"max_image_edge,omitempty"`                 // max longest image edge in px (<0 disables resizing)
	MaxImageBytes               int    `json:"max_image_bytes,omitempty"`                // max single media payload bytes (<0 disables cap)
}

// Merge overlays non-empty fields from ov onto c, returning a new CompatConfig.
func (c *CompatConfig) Merge(ov *CompatConfig) *CompatConfig {
	if ov == nil {
		return c
	}
	var out CompatConfig
	if c != nil {
		out = *c
	}
	if v := strings.TrimSpace(ov.MaxTokensField); v != "" {
		out.MaxTokensField = v
	}
	if ov.SupportsDeveloperRole != nil {
		out.SupportsDeveloperRole = ov.SupportsDeveloperRole
	}
	if ov.SupportsUsageInStreaming != nil {
		out.SupportsUsageInStreaming = ov.SupportsUsageInStreaming
	}
	if v := strings.TrimSpace(ov.ThinkingFormat); v != "" {
		out.ThinkingFormat = strings.ToLower(v)
	}
	if ov.RequiresReasoningContent != nil {
		out.RequiresReasoningContent = ov.RequiresReasoningContent
	}
	if ov.SupportsCacheControlOnTools != nil {
		out.SupportsCacheControlOnTools = ov.SupportsCacheControlOnTools
	}
	if ov.PromptCaching != nil {
		out.PromptCaching = ov.PromptCaching
	}
	if v := strings.TrimSpace(ov.PromptCacheKey); v != "" {
		out.PromptCacheKey = v
	}
	if ov.MaxImageEdge != 0 {
		out.MaxImageEdge = ov.MaxImageEdge
	}
	if ov.MaxImageBytes != 0 {
		out.MaxImageBytes = ov.MaxImageBytes
	}
	return &out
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
	MaxImageEdge                int
	MaxImageBytes               int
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

func boolOr(p *bool, fallback bool) bool {
	if p != nil {
		return *p
	}
	return fallback
}

func strOr(s, fallback string) string {
	if s = strings.TrimSpace(s); s != "" {
		return s
	}
	return fallback
}

// ResolveCompat merges explicit CompatConfig overrides over host/model auto-detection.
func ResolveCompat(protocol, baseURL, model string, ov *CompatConfig) ResolvedCompat {
	lowerURL := strings.ToLower(strings.TrimSpace(baseURL))
	isOpenAI := strings.Contains(lowerURL, "api.openai.com")
	isReasoning := isOpenAI && isOpenAIReasoningModel(model)
	isDeepSeek := strings.Contains(lowerURL, "deepseek")

	rc := ResolvedCompat{
		MaxTokensField:              "max_tokens",
		SupportsDeveloperRole:       isReasoning,
		SupportsUsageInStreaming:    true,
		ThinkingFormat:              "openai",
		RequiresReasoningContent:    isDeepSeek,
		SupportsCacheControlOnTools: !strings.Contains(lowerURL, "fireworks.ai"),
		PromptCaching:               true,
		IsOpenAIOfficial:            isOpenAI,
		MaxImageEdge:                defaultOpenAIMaxImageEdge,
		MaxImageBytes:               defaultOpenAIMaxImageBytes,
	}
	switch protocol {
	case ProtocolAnthropic:
		rc.MaxImageEdge = defaultAnthropicMaxImageEdge
		rc.MaxImageBytes = defaultAnthropicMaxImageBytes
	case ProtocolGoogleGenAI:
		rc.MaxImageEdge = defaultGeminiMaxImageEdge
		rc.MaxImageBytes = defaultGeminiMaxImageBytes
	}
	if isReasoning {
		rc.MaxTokensField = "max_completion_tokens"
	}
	for _, rule := range []struct{ substr, format string }{
		{"deepseek", "deepseek"},
		{"openrouter.ai", "openrouter"},
		{"dashscope", "qwen"},
		{"aliyuncs.com", "qwen"},
	} {
		if strings.Contains(lowerURL, rule.substr) {
			rc.ThinkingFormat = rule.format
			break
		}
	}
	if ov == nil {
		return rc
	}
	rc.MaxTokensField = strOr(ov.MaxTokensField, rc.MaxTokensField)
	rc.SupportsDeveloperRole = boolOr(ov.SupportsDeveloperRole, rc.SupportsDeveloperRole)
	rc.SupportsUsageInStreaming = boolOr(ov.SupportsUsageInStreaming, rc.SupportsUsageInStreaming)
	rc.ThinkingFormat = strings.ToLower(strOr(ov.ThinkingFormat, rc.ThinkingFormat))
	rc.RequiresReasoningContent = boolOr(ov.RequiresReasoningContent, rc.RequiresReasoningContent)
	rc.SupportsCacheControlOnTools = boolOr(ov.SupportsCacheControlOnTools, rc.SupportsCacheControlOnTools)
	rc.PromptCaching = boolOr(ov.PromptCaching, rc.PromptCaching)
	rc.PromptCacheKey = strOr(ov.PromptCacheKey, rc.PromptCacheKey)
	if ov.MaxImageEdge != 0 {
		rc.MaxImageEdge = ov.MaxImageEdge
	}
	if ov.MaxImageBytes != 0 {
		rc.MaxImageBytes = ov.MaxImageBytes
	}
	return rc
}

func shortIDHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4]) // 8 hex chars
}

func isSafeToolIDChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
}

func sanitizeToolID(id string, maxLen int) string {
	if id == "" {
		return ""
	}
	valid := len(id) <= maxLen
	for i := 0; valid && i < len(id); i++ {
		valid = isSafeToolIDChar(id[i])
	}
	if valid {
		return id
	}
	var b strings.Builder
	b.Grow(len(id))
	for i := 0; i < len(id); i++ {
		if isSafeToolIDChar(id[i]) {
			b.WriteByte(id[i])
		} else {
			b.WriteByte('_')
		}
	}
	clean, h := b.String(), shortIDHash(id)
	prefixMax := maxLen - len(h) - 1
	if prefixMax < 1 {
		return h[:min(len(h), maxLen)]
	}
	if len(clean) > prefixMax {
		clean = clean[:prefixMax]
	}
	return clean + "_" + h
}

func normalizeAnthropicToolID(id string) string { return sanitizeToolID(id, 64) }
func normalizeOpenAIToolID(id string) string    { return sanitizeToolID(id, 40) }

func formatOpenAIToolResult(content string, isError bool) string {
	if !isError || strings.HasPrefix(content, "[tool error]") {
		return content
	}
	if strings.TrimSpace(content) == "" {
		return "[tool error]"
	}
	return "[tool error]\n" + content
}
