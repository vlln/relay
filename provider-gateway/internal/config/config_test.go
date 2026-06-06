package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
			"bad": {Driver: "unknown", APIKeyEnv: "API_KEY"},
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

func TestValidateConfigRequiresCredentialsForNetworkDrivers(t *testing.T) {
	cfg := &Config{
		Models: map[string]Model{
			"test-model": {Routes: []Route{{Channel: "anthropic"}}},
		},
		Channels: map[string]Channel{
			"anthropic": {Driver: "anthropic"},
		},
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "apiKey or apiKeyEnv") {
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
