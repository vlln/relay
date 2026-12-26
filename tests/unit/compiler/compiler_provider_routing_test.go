package compiler_test

import (
	"os"
	"path/filepath"
	"testing"

	"relay/ext/compiler"
)

func TestDetectProviderNamedProvidersAndSlashModels(t *testing.T) {
	home := t.TempDir()
	relayDir := filepath.Join(home, ".relay")
	if err := os.MkdirAll(relayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgJSON := `{
  "providers": {
    "corp": {
      "protocol": "openai_chat",
      "base_url": "https://gw.corp.internal/v1",
      "api_key_env": "CORP_GW_KEY",
      "model": "default-model",
      "headers": {"X-Org": "core"},
      "compat": {
        "supports_usage_in_streaming": false,
        "max_tokens_field": "max_completion_tokens"
      }
    }
  }
}`
	if err := os.WriteFile(filepath.Join(relayDir, "config.json"), []byte(cfgJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := compiler.DetectProvider("corp:anthropic/claude-sonnet-4", home)
	if err != nil {
		t.Fatalf("DetectProvider named provider failed: %v", err)
	}
	if cfg.Protocol != "openai_chat" || cfg.BaseURL != "https://gw.corp.internal/v1" || cfg.APIKeyEnv != "CORP_GW_KEY" {
		t.Fatalf("unexpected named provider config: %+v", cfg)
	}
	if cfg.Model != "anthropic/claude-sonnet-4" {
		t.Fatalf("expected slash-delimited model preserved, got %q", cfg.Model)
	}
	if cfg.Headers["X-Org"] != "core" {
		t.Fatalf("expected custom headers preserved, got %#v", cfg.Headers)
	}
	if cfg.Compat == nil || cfg.Compat.SupportsUsageInStreaming == nil || *cfg.Compat.SupportsUsageInStreaming != false || cfg.Compat.MaxTokensField != "max_completion_tokens" {
		t.Fatalf("expected compat config preserved, got %+v", cfg.Compat)
	}
}

func TestDetectProviderPreservesCustomGatewayOnModelOverride(t *testing.T) {
	home := t.TempDir()
	relayDir := filepath.Join(home, ".relay")
	if err := os.MkdirAll(relayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgJSON := `{
  "provider": {
    "protocol": "openai_chat",
    "base_url": "https://litellm.local/v1",
    "api_key_env": "LITELLM_KEY",
    "headers": {"X-Tenant": "dev"}
  }
}`
	if err := os.WriteFile(filepath.Join(relayDir, "config.json"), []byte(cfgJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, spec := range []string{"claude-sonnet-4-5", "qwen/qwen3-coder"} {
		cfg, err := compiler.DetectProvider(spec, home)
		if err != nil {
			t.Fatalf("DetectProvider(%q) failed: %v", spec, err)
		}
		if cfg.Protocol != "openai_chat" || cfg.BaseURL != "https://litellm.local/v1" || cfg.APIKeyEnv != "LITELLM_KEY" || cfg.Headers["X-Tenant"] != "dev" {
			t.Fatalf("DetectProvider(%q) wiped custom gateway settings: %+v", spec, cfg)
		}
		if cfg.Model != spec {
			t.Fatalf("expected model %q, got %q", spec, cfg.Model)
		}
	}
}

func TestDetectProviderGeminiAndOpenRouterPresets(t *testing.T) {
	home := t.TempDir()

	gem, err := compiler.DetectProvider("gemini-2.5-pro", home)
	if err != nil {
		t.Fatalf("DetectProvider gemini failed: %v", err)
	}
	if gem.Protocol != "google_genai" || gem.APIKeyEnv != "GEMINI_API_KEY" || gem.BaseURL != "https://generativelanguage.googleapis.com" || gem.Model != "gemini-2.5-pro" {
		t.Fatalf("unexpected gemini preset: %+v", gem)
	}

	or, err := compiler.DetectProvider("openrouter/google/gemini-2.5-pro", home)
	if err != nil {
		t.Fatalf("DetectProvider openrouter failed: %v", err)
	}
	if or.Protocol != "openai_chat" || or.APIKeyEnv != "OPENROUTER_API_KEY" || or.BaseURL != "https://openrouter.ai/api/v1" || or.Model != "google/gemini-2.5-pro" {
		t.Fatalf("unexpected openrouter preset: %+v", or)
	}
}
