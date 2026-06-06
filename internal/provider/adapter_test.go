package provider

import (
	"os"
	"path/filepath"
	"testing"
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
