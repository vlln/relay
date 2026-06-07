package provider

import (
	"os"
	"path/filepath"
	"testing"

	"relay-go/internal/contracts"
	"relay-go/internal/storage"
)

func TestReadModelConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "model.json")
	if err := os.WriteFile(path, []byte(`{
  "model": "reasoning-large",
  "options": {"maxTokens": 123},
  "compaction": {
    "enabled": true,
    "model": "summary-small",
    "reserveTokens": 1000,
    "keepRecentTokens": 500,
    "contextWindow": 16000,
    "promptFiles": {
      "summary": "prompts/summary.md",
      "handoff": "prompts/handoff.md"
    }
  }
}`), 0644); err != nil {
		t.Fatalf("write model: %v", err)
	}
	cfg, err := readModelConfig(path)
	if err != nil {
		t.Fatalf("readModelConfig: %v", err)
	}
	if cfg.Model != "reasoning-large" || cfg.Options.MaxTokens != 123 {
		t.Fatalf("cfg = %#v", cfg)
	}
	if !cfg.Compaction.Enabled || cfg.Compaction.Model != "summary-small" || cfg.Compaction.ReserveTokens != 1000 || cfg.Compaction.KeepRecentTokens != 500 || cfg.Compaction.ContextWindow != 16000 {
		t.Fatalf("compaction = %#v", cfg.Compaction)
	}
	if cfg.Compaction.PromptFiles.Summary != "prompts/summary.md" || cfg.Compaction.PromptFiles.Handoff != "prompts/handoff.md" {
		t.Fatalf("compaction = %#v", cfg.Compaction)
	}
}

func TestReadGatewayConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{
  "providerGateway": {
    "type": "stdio",
    "command": "./gateway",
    "args": ["serve", "--stdio"],
    "timeoutSec": 5,
    "maxAttempts": 2,
    "baseDelayMs": 10
  }
}`), 0644); err != nil {
		t.Fatalf("write gateway config: %v", err)
	}
	t.Setenv("RELAY_PROVIDER_GATEWAY_CONFIG", path)
	spec, retry, configPath, err := readGatewayConfig()
	if err != nil {
		t.Fatalf("readGatewayConfig: %v", err)
	}
	if configPath != path {
		t.Fatalf("configPath = %q", configPath)
	}
	if spec.Command != "./gateway" || len(spec.Args) != 2 {
		t.Fatalf("spec = %#v", spec)
	}
	if retry.TimeoutSec != 5 || retry.MaxAttempts != 2 || retry.BaseDelayMs != 10 {
		t.Fatalf("retry = %#v", retry)
	}
}

func TestReadGatewayConfigUsesRelayHome(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{
  "providerGateway": {
    "type": "stdio",
    "command": "./relay-provider-gateway",
    "args": ["serve", "--stdio"]
  }
}`), 0644); err != nil {
		t.Fatalf("write gateway config: %v", err)
	}
	t.Setenv("RELAY_PROVIDER_GATEWAY_CONFIG", "")
	t.Setenv("RELAY_HOME", dir)
	_, _, configPath, err := readGatewayConfig()
	if err != nil {
		t.Fatalf("readGatewayConfig: %v", err)
	}
	if configPath != path {
		t.Fatalf("configPath = %q, want %q", configPath, path)
	}
}

func TestBuildRequestAppliesRuntimeState(t *testing.T) {
	dir := t.TempDir()
	modelFile := filepath.Join(dir, "model.json")
	systemFile := filepath.Join(dir, "system.md")
	if err := os.WriteFile(modelFile, []byte(`{"model":"base-model","options":{"maxTokens":100}}`), 0644); err != nil {
		t.Fatalf("write model: %v", err)
	}
	if err := os.WriteFile(systemFile, []byte("System.\n"), 0644); err != nil {
		t.Fatalf("write system: %v", err)
	}
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{
  "providerGateway": {
    "type": "stdio",
    "command": "./gateway",
    "args": ["serve", "--stdio"]
  }
}`), 0644); err != nil {
		t.Fatalf("write gateway config: %v", err)
	}
	t.Setenv("RELAY_PROVIDER_GATEWAY_CONFIG", cfgPath)
	eventLog, err := storage.NewKernelEventLog(filepath.Join(dir, "events.jsonl"), "session", dir)
	if err != nil {
		t.Fatalf("NewKernelEventLog: %v", err)
	}
	if err := eventLog.AppendMessage(map[string]any{"role": "user", "content": "hello"}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	if err := eventLog.AppendModelChange("runtime-model", 0); err != nil {
		t.Fatalf("AppendModelChange: %v", err)
	}
	enabled := true
	if err := eventLog.AppendModelOptionsChange(contracts.ModelOptions{
		MaxTokens: 321,
		Reasoning: contracts.Reasoning{
			Enabled:      &enabled,
			Effort:       "high",
			BudgetTokens: 123,
		},
	}); err != nil {
		t.Fatalf("AppendModelOptionsChange: %v", err)
	}
	streamStore, err := storage.NewAppendOnlyRecordStore(filepath.Join(dir, "stream.jsonl"))
	if err != nil {
		t.Fatalf("NewAppendOnlyRecordStore: %v", err)
	}
	provider, err := NewGatewayProvider(modelFile, systemFile, eventLog, streamStore, dir, nil)
	if err != nil {
		t.Fatalf("NewGatewayProvider: %v", err)
	}
	req, err := provider.BuildRequest()
	if err != nil {
		t.Fatalf("BuildRequest: %v", err)
	}
	if req.Model != "runtime-model" || req.MaxTokens != 321 {
		t.Fatalf("request = %#v", req)
	}
	if req.Options.Reasoning.Enabled == nil || !*req.Options.Reasoning.Enabled || req.Options.Reasoning.Effort != "high" || req.Options.Reasoning.BudgetTokens != 123 {
		t.Fatalf("reasoning = %#v", req.Options.Reasoning)
	}
}

func TestCollectResponseCapturesProviderDiagnostics(t *testing.T) {
	dir := t.TempDir()
	streamStore, err := storage.NewAppendOnlyRecordStore(filepath.Join(dir, "stream.jsonl"))
	if err != nil {
		t.Fatalf("NewAppendOnlyRecordStore: %v", err)
	}
	provider := &GatewayProvider{streamStore: streamStore}
	resp, err := provider.collectResponse([]map[string]any{
		{"type": "message_start", "message": map[string]any{"model": "provider-model", "role": "assistant"}},
		{"type": "content_block_start", "index": float64(0), "content_block": map[string]any{"type": "text", "text": ""}},
		{"type": "content_block_delta", "index": float64(0), "delta": map[string]any{"type": "text_delta", "text": "hello"}},
		{"type": "content_block_stop", "index": float64(0)},
		{
			"type":        "message_delta",
			"delta":       map[string]any{"stop_reason": "end_turn"},
			"usage":       map[string]any{"input_tokens": float64(3), "output_tokens": float64(4)},
			"response_id": "resp_123",
			"cache_usage": map[string]any{"cached_tokens": float64(2)},
			"diagnostics": map[string]any{"system_fingerprint": "fp_abc"},
		},
		{"type": "message_stop"},
	})
	if err != nil {
		t.Fatalf("collectResponse: %v", err)
	}
	if resp.ResponseID != "resp_123" {
		t.Fatalf("ResponseID = %q", resp.ResponseID)
	}
	if resp.Usage == nil || resp.Usage.Input != 3 || resp.Usage.Output != 4 || resp.Usage.CacheRead != 2 || resp.Usage.TotalTokens != 9 {
		t.Fatalf("Usage = %#v", resp.Usage)
	}
	if resp.CacheUsage["cached_tokens"].(float64) != 2 {
		t.Fatalf("CacheUsage = %#v", resp.CacheUsage)
	}
	if resp.Diagnostics["system_fingerprint"] != "fp_abc" {
		t.Fatalf("Diagnostics = %#v", resp.Diagnostics)
	}
}
