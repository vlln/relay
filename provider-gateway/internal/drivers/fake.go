package drivers

import (
	"context"
	"strings"

	"relay-provider-gateway/internal/config"
	"relay-provider-gateway/internal/protocol"
)

type Fake struct{}

func (Fake) Generate(ctx context.Context, resolved config.Resolved, req protocol.Request) ([]protocol.Event, error) {
	text := "OK"
	if len(req.Messages) > 0 {
		last := req.Messages[len(req.Messages)-1]
		if s, ok := last.Content.(string); ok && strings.TrimSpace(s) != "" {
			text = "You said: " + strings.TrimSpace(s)
		}
	}
	diagnostics := map[string]any{
		"sessionId":      req.Options.SessionID,
		"cacheRetention": req.Options.CacheRetention,
		"timeoutMs":      req.Options.TimeoutMs,
		"maxRetries":     req.Options.MaxRetries,
	}
	return []protocol.Event{
		{"type": "message_start", "message": map[string]any{"model": resolved.ProviderModel, "role": "assistant", "content": []any{}}},
		{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}},
		{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": text}},
		{"type": "content_block_stop", "index": 0},
		{
			"type":        "message_delta",
			"delta":       map[string]any{"stop_reason": "end_turn"},
			"usage":       map[string]any{"input_tokens": len(req.Messages), "output_tokens": len(text)},
			"response_id": "fake-response",
			"cache_usage": map[string]any{"cache_read_input_tokens": 0},
			"diagnostics": diagnostics,
		},
		{"type": "message_stop"},
	}, nil
}
