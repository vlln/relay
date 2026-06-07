package drivers

import (
	"strings"
	"testing"

	"relay-provider-gateway/internal/config"
)

func TestSupportedDriversAreRegistered(t *testing.T) {
	for _, name := range config.SupportedDrivers() {
		if _, err := New(name); err != nil {
			t.Fatalf("driver %q is not registered: %v", name, err)
		}
	}
}

func TestChannelAPIKeyReportsCredentialSource(t *testing.T) {
	resolved := config.Resolved{
		ModelAlias:  "reasoning-large",
		ChannelName: "dashscope-main",
		Channel: config.Channel{
			Provider:    "dashscope",
			Driver:      "anthropic",
			Credentials: config.Credentials{Type: "provider-default"},
		},
	}
	t.Setenv("DASHSCOPE_API_KEY", "")
	_, err := channelAPIKey(resolved)
	if err == nil || !strings.Contains(err.Error(), "model \"reasoning-large\" channel \"dashscope-main\" requires credential env DASHSCOPE_API_KEY") {
		t.Fatalf("channelAPIKey error = %v", err)
	}
}

func TestChannelAPIKeyReadsExplicitEnvCredential(t *testing.T) {
	resolved := config.Resolved{
		ModelAlias:  "fast-chat",
		ChannelName: "openai-main",
		Channel: config.Channel{
			Provider:    "openai",
			Driver:      "openai-chat",
			Credentials: config.Credentials{Type: "env", Name: "TEST_OPENAI_API_KEY"},
		},
	}
	t.Setenv("TEST_OPENAI_API_KEY", "secret")
	apiKey, err := channelAPIKey(resolved)
	if err != nil {
		t.Fatalf("channelAPIKey: %v", err)
	}
	if apiKey != "secret" {
		t.Fatalf("apiKey = %q", apiKey)
	}
}
