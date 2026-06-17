package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	gatewayScript := writeGatewayStub(t, dir)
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
    "command": "sh",
    "args": [`+fmt.Sprintf("%q", gatewayScript)+`]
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
	provider, err := NewGatewayProvider(modelFile, systemFile, eventLog, streamStore, filepath.Join(dir, "provider.err.log"), nil)
	if err != nil {
		t.Fatalf("NewGatewayProvider: %v", err)
	}
	defer provider.Close()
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

func TestBuildRequestNormalizesToolsToNeutralParameters(t *testing.T) {
	dir := t.TempDir()
	gatewayScript := writeGatewayStub(t, dir)
	modelFile := filepath.Join(dir, "model.json")
	systemFile := filepath.Join(dir, "system.md")
	if err := os.WriteFile(modelFile, []byte(`{"model":"base-model"}`), 0644); err != nil {
		t.Fatalf("write model: %v", err)
	}
	if err := os.WriteFile(systemFile, []byte("System.\n"), 0644); err != nil {
		t.Fatalf("write system: %v", err)
	}
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{
  "providerGateway": {
    "type": "stdio",
    "command": "sh",
    "args": [`+fmt.Sprintf("%q", gatewayScript)+`]
  }
}`), 0644); err != nil {
		t.Fatalf("write gateway config: %v", err)
	}
	t.Setenv("RELAY_PROVIDER_GATEWAY_CONFIG", cfgPath)
	eventLog, err := storage.NewKernelEventLog(filepath.Join(dir, "events.jsonl"), "session", dir)
	if err != nil {
		t.Fatalf("NewKernelEventLog: %v", err)
	}
	streamStore, err := storage.NewAppendOnlyRecordStore(filepath.Join(dir, "stream.jsonl"))
	if err != nil {
		t.Fatalf("NewAppendOnlyRecordStore: %v", err)
	}
	provider, err := NewGatewayProvider(modelFile, systemFile, eventLog, streamStore, filepath.Join(dir, "provider.err.log"), []contracts.ToolDefinition{
		{
			Name:        "legacy",
			Description: "legacy schema shape",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"cmd": map[string]any{"type": "string"}}},
		},
	})
	if err != nil {
		t.Fatalf("NewGatewayProvider: %v", err)
	}
	defer provider.Close()

	req, err := provider.BuildRequest()
	if err != nil {
		t.Fatalf("BuildRequest: %v", err)
	}
	if len(req.Tools) != 1 {
		t.Fatalf("tools = %#v", req.Tools)
	}
	if req.Tools[0].Parameters == nil || req.Tools[0].Parameters["type"] != "object" {
		t.Fatalf("parameters = %#v", req.Tools[0].Parameters)
	}
	if req.Tools[0].InputSchema != nil {
		t.Fatalf("input_schema leaked into provider request: %#v", req.Tools[0])
	}
}

func TestBuildRequestPrependsRunContextMessages(t *testing.T) {
	dir := t.TempDir()
	gatewayScript := writeGatewayStub(t, dir)
	modelFile := filepath.Join(dir, "model.json")
	systemFile := filepath.Join(dir, "system.md")
	if err := os.WriteFile(modelFile, []byte(`{"model":"base-model"}`), 0644); err != nil {
		t.Fatalf("write model: %v", err)
	}
	if err := os.WriteFile(systemFile, []byte("System.\n"), 0644); err != nil {
		t.Fatalf("write system: %v", err)
	}
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{
  "providerGateway": {
    "type": "stdio",
    "command": "sh",
    "args": [`+fmt.Sprintf("%q", gatewayScript)+`]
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
	streamStore, err := storage.NewAppendOnlyRecordStore(filepath.Join(dir, "stream.jsonl"))
	if err != nil {
		t.Fatalf("NewAppendOnlyRecordStore: %v", err)
	}
	provider, err := NewGatewayProvider(modelFile, systemFile, eventLog, streamStore, filepath.Join(dir, "provider.err.log"), nil)
	if err != nil {
		t.Fatalf("NewGatewayProvider: %v", err)
	}
	defer provider.Close()
	provider.SetRunContext([]contracts.ContextMessage{{
		Role: "user",
		Content: []map[string]any{{
			"type":    "run_context",
			"source":  "SessionStart",
			"content": "run context",
		}},
	}})

	req, err := provider.BuildRequest()
	if err != nil {
		t.Fatalf("BuildRequest: %v", err)
	}
	if len(req.Messages) != 2 {
		t.Fatalf("messages = %#v", req.Messages)
	}
	blocks, ok := req.Messages[0].Content.([]map[string]any)
	if !ok || len(blocks) != 1 || blocks[0]["type"] != "run_context" || blocks[0]["content"] != "run context" {
		t.Fatalf("run context = %#v", req.Messages[0])
	}
	if req.Messages[1].Content != "hello" {
		t.Fatalf("projected message = %#v", req.Messages[1])
	}
}

func TestBuildRequestDoesNotExposeSessionIdentifier(t *testing.T) {
	dir := t.TempDir()
	gatewayScript := writeGatewayStub(t, dir)
	modelFile := filepath.Join(dir, "model.json")
	systemFile := filepath.Join(dir, "system.md")
	if err := os.WriteFile(modelFile, []byte(`{"model":"base-model","options":{"sessionId":"legacy-session","timeoutMs":1234}}`), 0644); err != nil {
		t.Fatalf("write model: %v", err)
	}
	if err := os.WriteFile(systemFile, []byte("System.\n"), 0644); err != nil {
		t.Fatalf("write system: %v", err)
	}
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{
  "providerGateway": {
    "type": "stdio",
    "command": "sh",
    "args": [`+fmt.Sprintf("%q", gatewayScript)+`]
  }
}`), 0644); err != nil {
		t.Fatalf("write gateway config: %v", err)
	}
	t.Setenv("RELAY_PROVIDER_GATEWAY_CONFIG", cfgPath)
	eventLog, err := storage.NewKernelEventLog(filepath.Join(dir, "events.jsonl"), "session", dir)
	if err != nil {
		t.Fatalf("NewKernelEventLog: %v", err)
	}
	streamStore, err := storage.NewAppendOnlyRecordStore(filepath.Join(dir, "stream.jsonl"))
	if err != nil {
		t.Fatalf("NewAppendOnlyRecordStore: %v", err)
	}
	provider, err := NewGatewayProvider(modelFile, systemFile, eventLog, streamStore, filepath.Join(dir, "provider.err.log"), nil)
	if err != nil {
		t.Fatalf("NewGatewayProvider: %v", err)
	}
	defer provider.Close()

	req, err := provider.BuildRequest()
	if err != nil {
		t.Fatalf("BuildRequest: %v", err)
	}
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	if strings.Contains(string(data), "sessionId") || strings.Contains(string(data), "legacy-session") {
		t.Fatalf("provider request leaked session id: %s", data)
	}
	if req.Options.TimeoutMs != 1234 {
		t.Fatalf("timeoutMs = %d", req.Options.TimeoutMs)
	}
}

func TestBuildRequestDoesNotExposeProviderOptions(t *testing.T) {
	dir := t.TempDir()
	gatewayScript := writeGatewayStub(t, dir)
	modelFile := filepath.Join(dir, "model.json")
	systemFile := filepath.Join(dir, "system.md")
	if err := os.WriteFile(modelFile, []byte(`{
  "model": "base-model",
  "options": {
    "providerOptions": {
      "baseURL": "https://example.invalid",
      "apiKey": "secret"
    },
    "timeoutMs": 1234
  }
}`), 0644); err != nil {
		t.Fatalf("write model: %v", err)
	}
	if err := os.WriteFile(systemFile, []byte("System.\n"), 0644); err != nil {
		t.Fatalf("write system: %v", err)
	}
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{
  "providerGateway": {
    "type": "stdio",
    "command": "sh",
    "args": [`+fmt.Sprintf("%q", gatewayScript)+`]
  }
}`), 0644); err != nil {
		t.Fatalf("write gateway config: %v", err)
	}
	t.Setenv("RELAY_PROVIDER_GATEWAY_CONFIG", cfgPath)
	eventLog, err := storage.NewKernelEventLog(filepath.Join(dir, "events.jsonl"), "session", dir)
	if err != nil {
		t.Fatalf("NewKernelEventLog: %v", err)
	}
	streamStore, err := storage.NewAppendOnlyRecordStore(filepath.Join(dir, "stream.jsonl"))
	if err != nil {
		t.Fatalf("NewAppendOnlyRecordStore: %v", err)
	}
	provider, err := NewGatewayProvider(modelFile, systemFile, eventLog, streamStore, filepath.Join(dir, "provider.err.log"), nil)
	if err != nil {
		t.Fatalf("NewGatewayProvider: %v", err)
	}
	defer provider.Close()

	req, err := provider.BuildRequest()
	if err != nil {
		t.Fatalf("BuildRequest: %v", err)
	}
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	for _, forbidden := range []string{"providerOptions", "baseURL", "apiKey", "secret"} {
		if strings.Contains(string(data), forbidden) {
			t.Fatalf("provider request leaked %q: %s", forbidden, data)
		}
	}
	if req.Options.TimeoutMs != 1234 {
		t.Fatalf("timeoutMs = %d", req.Options.TimeoutMs)
	}
}

func TestGatewayProviderReusesResidentGatewayForMetadataAndGenerate(t *testing.T) {
	dir := t.TempDir()
	gatewayScript := writeGatewayStub(t, dir)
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
    "command": "sh",
    "args": [`+fmt.Sprintf("%q", gatewayScript)+`]
  }
}`), 0644); err != nil {
		t.Fatalf("write gateway config: %v", err)
	}
	t.Setenv("RELAY_PROVIDER_GATEWAY_CONFIG", cfgPath)
	eventLog, err := storage.NewKernelEventLog(filepath.Join(dir, "events.jsonl"), "session", dir)
	if err != nil {
		t.Fatalf("NewKernelEventLog: %v", err)
	}
	streamStore, err := storage.NewAppendOnlyRecordStore(filepath.Join(dir, "stream.jsonl"))
	if err != nil {
		t.Fatalf("NewAppendOnlyRecordStore: %v", err)
	}
	provider, err := NewGatewayProvider(modelFile, systemFile, eventLog, streamStore, filepath.Join(dir, "provider.err.log"), nil)
	if err != nil {
		t.Fatalf("NewGatewayProvider: %v", err)
	}
	defer provider.Close()

	metadata, err := provider.ModelMetadata("base-model")
	if err != nil {
		t.Fatalf("ModelMetadata: %v", err)
	}
	if metadata.Model != "base-model" || metadata.ContextWindow != 12345 {
		t.Fatalf("metadata = %#v", metadata)
	}

	resp, err := provider.Generate(nil, &contracts.ProviderRequest{
		Model:    "base-model",
		Messages: []contracts.ContextMessage{{Role: "user", Content: "hello"}},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if resp.Model != "base-model" || len(resp.Content) != 1 || resp.Content[0].Text != "hello from resident" {
		t.Fatalf("response = %#v", resp)
	}
	if count := readTextFile(t, filepath.Join(dir, "gateway-count")); count != "2\n" {
		t.Fatalf("gateway request count = %q, want 2", count)
	}
}

func TestGatewayProviderRestartsResidentGatewayAfterGenerateCancel(t *testing.T) {
	dir := t.TempDir()
	gatewayScript := filepath.Join(dir, "blocking-gateway.sh")
	if err := os.WriteFile(gatewayScript, []byte(`#!/bin/sh
count_file="`+filepath.Join(dir, "gateway-count")+`"
while IFS= read -r line; do
  count=$(cat "$count_file" 2>/dev/null || printf 0)
  count=$((count + 1))
  printf '%s\n' "$count" > "$count_file"
  if [ "$count" -eq 1 ]; then
    sleep 10
  else
    printf '{"type":"message_start","message":{"model":"base-model","role":"assistant"}}\n'
    printf '{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}\n'
    printf '{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"after restart"}}\n'
    printf '{"type":"content_block_stop","index":0}\n'
    printf '{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":1,"output_tokens":2}}\n'
    printf '{"type":"message_stop"}\n'
  fi
done
`), 0755); err != nil {
		t.Fatalf("write gateway: %v", err)
	}
	modelFile := filepath.Join(dir, "model.json")
	systemFile := filepath.Join(dir, "system.md")
	if err := os.WriteFile(modelFile, []byte(`{"model":"base-model"}`), 0644); err != nil {
		t.Fatalf("write model: %v", err)
	}
	if err := os.WriteFile(systemFile, []byte("System.\n"), 0644); err != nil {
		t.Fatalf("write system: %v", err)
	}
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{
  "providerGateway": {
    "type": "stdio",
    "command": "sh",
    "args": [`+fmt.Sprintf("%q", gatewayScript)+`],
    "timeoutSec": 30
  }
}`), 0644); err != nil {
		t.Fatalf("write gateway config: %v", err)
	}
	t.Setenv("RELAY_PROVIDER_GATEWAY_CONFIG", cfgPath)
	eventLog, err := storage.NewKernelEventLog(filepath.Join(dir, "events.jsonl"), "session", dir)
	if err != nil {
		t.Fatalf("NewKernelEventLog: %v", err)
	}
	streamStore, err := storage.NewAppendOnlyRecordStore(filepath.Join(dir, "stream.jsonl"))
	if err != nil {
		t.Fatalf("NewAppendOnlyRecordStore: %v", err)
	}
	provider, err := NewGatewayProvider(modelFile, systemFile, eventLog, streamStore, filepath.Join(dir, "provider.err.log"), nil)
	if err != nil {
		t.Fatalf("NewGatewayProvider: %v", err)
	}
	defer provider.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := provider.Generate(ctx, &contracts.ProviderRequest{Model: "base-model"})
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Generate did not return after cancellation")
	}
	if provider.channel != nil || provider.supervisor != nil {
		t.Fatalf("provider gateway not stopped after cancellation")
	}

	resp, err := provider.Generate(context.Background(), &contracts.ProviderRequest{Model: "base-model"})
	if err != nil {
		t.Fatalf("Generate after cancel: %v", err)
	}
	if len(resp.Content) != 1 || resp.Content[0].Text != "after restart" {
		t.Fatalf("response after restart = %#v", resp)
	}
	if count := readTextFile(t, filepath.Join(dir, "gateway-count")); count != "2\n" {
		t.Fatalf("gateway request count = %q, want 2", count)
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

func writeGatewayStub(t *testing.T, dir string) string {
	t.Helper()
	script := filepath.Join(dir, "gateway.sh")
	content := `#!/bin/sh
count_file="` + filepath.Join(dir, "gateway-count") + `"
while IFS= read -r line; do
  count=0
  if [ -f "$count_file" ]; then
    count=$(cat "$count_file")
  fi
  count=$((count + 1))
  printf '%s\n' "$count" > "$count_file"
  case "$line" in
    *model_metadata*)
      printf '%s\n' '{"type":"model_metadata","model":"base-model","contextWindow":12345}'
      ;;
    *)
      printf '%s\n' '{"type":"message_start","message":{"model":"base-model","role":"assistant"}}'
      printf '%s\n' '{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}'
      printf '%s\n' '{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello from resident"}}'
      printf '%s\n' '{"type":"content_block_stop","index":0}'
      printf '%s\n' '{"type":"message_delta","delta":{"stop_reason":"end_turn"}}'
      printf '%s\n' '{"type":"message_stop"}'
      ;;
  esac
done
`
	if err := os.WriteFile(script, []byte(content), 0755); err != nil {
		t.Fatalf("write gateway stub: %v", err)
	}
	return script
}

func readTextFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}
