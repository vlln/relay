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
	input := strings.NewReader(`{"type":"generate","request":{"model":"test-model","messages":[{"role":"user","content":"hello"}]}}` + "\n")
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
				Routes:        []config.Route{{Channel: "fake", ProviderModel: "fake-model"}},
				ContextWindow: 12345,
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
	}, protocol.Options{
		MaxTokens:       200,
		Sampling:        protocol.Sampling{Temperature: &overrideTemp},
		ProviderOptions: map[string]any{"output_config": map[string]any{"effort": "low"}},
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
}
