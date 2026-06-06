package gateway

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"relay-provider-gateway/internal/config"
	"relay-provider-gateway/internal/protocol"
)

func TestServeStdioFakeGenerate(t *testing.T) {
	cfg := &config.Config{
		Models: map[string]config.Model{
			"test-model": {
				Routes: []config.Route{{Channel: "fake", ProviderModel: "fake-model"}},
			},
		},
		Channels: map[string]config.Channel{
			"fake": {Driver: "fake"},
		},
	}
	input := strings.NewReader(`{"type":"generate","request":{"model":"test-model","messages":[{"role":"user","content":"hello"}],"options":{"sessionId":"session-123","cacheRetention":"ephemeral","timeoutMs":1000,"maxRetries":2}}}` + "\n")
	var output bytes.Buffer

	if err := ServeStdio(context.Background(), input, &output, cfg); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}
	got := output.String()
	for _, want := range []string{
		`"type":"message_start"`,
		`"type":"content_block_delta"`,
		`You said: hello`,
		`"type":"message_stop"`,
		`"response_id":"fake-response"`,
		`"sessionId":"session-123"`,
		`"cacheRetention":"ephemeral"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("output %q missing %q", got, want)
		}
	}
}

func TestServeStdioModelMetadata(t *testing.T) {
	cfg := &config.Config{
		Models: map[string]config.Model{
			"test-model": {
				Routes:          []config.Route{{Channel: "fake", ProviderModel: "fake-model"}},
				ContextWindow:   12345,
				MaxOutputTokens: 4096,
				Capabilities: config.Capabilities{
					SupportsTools:            true,
					SupportsReasoning:        true,
					SupportsImages:           true,
					SupportsPromptCache:      true,
					SupportedReasoningLevels: []string{"low", "medium", "high"},
				},
			},
		},
		Channels: map[string]config.Channel{
			"fake": {Driver: "fake"},
		},
	}
	input := strings.NewReader(`{"type":"model_metadata","model":"test-model"}` + "\n")
	var output bytes.Buffer

	if err := ServeStdio(context.Background(), input, &output, cfg); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}
	got := output.String()
	for _, want := range []string{
		`"type":"model_metadata"`,
		`"model":"test-model"`,
		`"contextWindow":12345`,
		`"maxOutputTokens":4096`,
		`"supportsTools":true`,
		`"supportsReasoning":true`,
		`"supportsImages":true`,
		`"supportsPromptCache":true`,
		`"supportedReasoningLevels":["low","medium","high"]`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("output %q missing %q", got, want)
		}
	}
}

func TestMergeOptions(t *testing.T) {
	enabled := true
	temperature := 0.2
	overrideTemp := 0.7
	got := mergeOptions(protocol.Options{
		MaxTokens: 100,
		Sampling:  protocol.Sampling{Temperature: &temperature},
		Reasoning: protocol.Reasoning{
			Enabled: &enabled,
			Effort:  "high",
		},
		ProviderOptions: map[string]any{"thinking": map[string]any{"type": "enabled"}},
		CacheRetention:  "ephemeral",
		SessionID:       "base-session",
		TimeoutMs:       1000,
		MaxRetries:      2,
	}, protocol.Options{
		MaxTokens:       200,
		Sampling:        protocol.Sampling{Temperature: &overrideTemp},
		ProviderOptions: map[string]any{"output_config": map[string]any{"effort": "low"}},
		SessionID:       "override-session",
		TimeoutMs:       2000,
		MaxRetries:      3,
	})
	if got.MaxTokens != 200 {
		t.Fatalf("MaxTokens = %d", got.MaxTokens)
	}
	if got.Sampling.Temperature == nil || *got.Sampling.Temperature != overrideTemp {
		t.Fatalf("Temperature = %v", got.Sampling.Temperature)
	}
	if got.Reasoning.Enabled == nil || !*got.Reasoning.Enabled || got.Reasoning.Effort != "high" {
		t.Fatalf("Reasoning = %#v", got.Reasoning)
	}
	if len(got.ProviderOptions) != 2 {
		t.Fatalf("ProviderOptions = %#v", got.ProviderOptions)
	}
	if got.CacheRetention != "ephemeral" || got.SessionID != "override-session" || got.TimeoutMs != 2000 || got.MaxRetries != 3 {
		t.Fatalf("runtime options = %#v", got)
	}
}
