package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"relay-provider-gateway/internal/protocol"
)

func TestValidateConfigAcceptsFakeModel(t *testing.T) {
	cfg := &Config{
		Models: map[string]Model{
			"test-model": {Routes: []Route{{Channel: "fake"}}},
		},
		Channels: map[string]Channel{
			"fake": {Driver: "fake"},
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestValidateConfigRejectsUnknownRouteChannel(t *testing.T) {
	cfg := &Config{
		Models: map[string]Model{
			"test-model": {Routes: []Route{{Channel: "missing"}}},
		},
		Channels: map[string]Channel{
			"fake": {Driver: "fake"},
		},
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "unknown channel") {
		t.Fatalf("Validate error = %v", err)
	}
}

func TestValidateConfigRejectsUnsupportedDriver(t *testing.T) {
	cfg := &Config{
		Models: map[string]Model{
			"test-model": {Routes: []Route{{Channel: "bad"}}},
		},
		Channels: map[string]Channel{
			"bad": {
				Provider:    "openai",
				Driver:      "unknown",
				Credentials: Credentials{Type: "env", Name: "API_KEY"},
			},
		},
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "unsupported driver") {
		t.Fatalf("Validate error = %v", err)
	}
}

func TestValidateConfigRejectsNegativeContextWindow(t *testing.T) {
	cfg := &Config{
		Models: map[string]Model{
			"test-model": {
				Routes:        []Route{{Channel: "fake"}},
				ContextWindow: -1,
			},
		},
		Channels: map[string]Channel{
			"fake": {Driver: "fake"},
		},
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "contextWindow") {
		t.Fatalf("Validate error = %v", err)
	}
}

func TestValidateConfigRejectsNegativeMaxOutputTokens(t *testing.T) {
	cfg := &Config{
		Models: map[string]Model{
			"test-model": {
				Routes:          []Route{{Channel: "fake"}},
				MaxOutputTokens: -1,
			},
		},
		Channels: map[string]Channel{
			"fake": {Driver: "fake"},
		},
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "maxOutputTokens") {
		t.Fatalf("Validate error = %v", err)
	}
}

func TestValidateConfigRejectsNegativeRuntimeDefaults(t *testing.T) {
	cfg := &Config{
		Models: map[string]Model{
			"test-model": {
				Routes:   []Route{{Channel: "fake"}},
				Defaults: protocolOptionsWithNegativeTimeout(),
			},
		},
		Channels: map[string]Channel{
			"fake": {Driver: "fake"},
		},
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "timeoutMs") {
		t.Fatalf("Validate error = %v", err)
	}
}

func protocolOptionsWithNegativeTimeout() protocol.Options {
	return protocol.Options{TimeoutMs: -1}
}

func TestValidateConfigRequiresCredentialsForNetworkDrivers(t *testing.T) {
	cfg := &Config{
		Models: map[string]Model{
			"test-model": {Routes: []Route{{Channel: "anthropic"}}},
		},
		Channels: map[string]Channel{
			"anthropic": {Provider: "anthropic", Driver: "anthropic"},
		},
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "must set credentials") {
		t.Fatalf("Validate error = %v", err)
	}
}

func TestValidateConfigRequiresProviderForNetworkDrivers(t *testing.T) {
	cfg := &Config{
		Models: map[string]Model{
			"test-model": {Routes: []Route{{Channel: "anthropic"}}},
		},
		Channels: map[string]Channel{
			"anthropic": {Driver: "anthropic", Credentials: Credentials{Type: "env", Name: "ANTHROPIC_API_KEY"}},
		},
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "must set provider") {
		t.Fatalf("Validate error = %v", err)
	}
}

func TestValidateConfigAcceptsProviderDefaultCredentials(t *testing.T) {
	cfg := &Config{
		Models: map[string]Model{
			"test-model": {Routes: []Route{{Channel: "dashscope"}}},
		},
		Channels: map[string]Channel{
			"dashscope": {
				Provider:    "dashscope",
				Driver:      "anthropic",
				Credentials: Credentials{Type: "provider-default"},
			},
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestValidateConfigRejectsProviderDefaultWithoutKnownEnv(t *testing.T) {
	cfg := &Config{
		Models: map[string]Model{
			"test-model": {Routes: []Route{{Channel: "custom"}}},
		},
		Channels: map[string]Channel{
			"custom": {
				Provider:    "custom-provider",
				Driver:      "anthropic",
				Credentials: Credentials{Type: "provider-default"},
			},
		},
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "has no default credential env") {
		t.Fatalf("Validate error = %v", err)
	}
}

func TestLoadValidatesConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"models":{},"channels":{}}`), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "at least one model") {
		t.Fatalf("Load error = %v", err)
	}
}
