package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"relay-provider-gateway/internal/protocol"
)

type Config struct {
	Models   map[string]Model   `json:"models"`
	Channels map[string]Channel `json:"channels"`
}

type Model struct {
	Routes          []Route          `json:"routes"`
	Defaults        protocol.Options `json:"defaults,omitempty"`
	ContextWindow   int              `json:"contextWindow,omitempty"`
	MaxOutputTokens int              `json:"maxOutputTokens,omitempty"`
	Capabilities    Capabilities     `json:"capabilities,omitempty"`
}

type Capabilities struct {
	SupportsTools            bool     `json:"supportsTools,omitempty"`
	SupportsReasoning        bool     `json:"supportsReasoning,omitempty"`
	SupportsImages           bool     `json:"supportsImages,omitempty"`
	SupportsPromptCache      bool     `json:"supportsPromptCache,omitempty"`
	SupportedReasoningLevels []string `json:"supportedReasoningLevels,omitempty"`
}

type Route struct {
	Channel       string `json:"channel"`
	ProviderModel string `json:"providerModel"`
}

type Channel struct {
	Provider    string          `json:"provider,omitempty"`
	Driver      string          `json:"driver"`
	BaseURL     string          `json:"baseURL,omitempty"`
	Credentials Credentials     `json:"credentials,omitempty"`
	Defaults    ChannelDefaults `json:"defaults,omitempty"`
}

type Credentials struct {
	Type  string `json:"type,omitempty"`
	Name  string `json:"name,omitempty"`
	Value string `json:"value,omitempty"`
}

type ChannelDefaults struct {
	TimeoutSec  float64 `json:"timeoutSec,omitempty"`
	MaxAttempts int     `json:"maxAttempts,omitempty"`
	BaseDelayMs int     `json:"baseDelayMs,omitempty"`
}

type Resolved struct {
	ModelAlias    string
	ProviderModel string
	ChannelName   string
	Channel       Channel
	Defaults      protocol.Options
}

func Load(path string) (*Config, error) {
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		path = filepath.Join(home, ".relay", "provider-gateway", "config.json")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	if cfg.Models == nil {
		cfg.Models = make(map[string]Model)
	}
	if cfg.Channels == nil {
		cfg.Channels = make(map[string]Channel)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) Validate() error {
	if c == nil {
		return fmt.Errorf("config is nil")
	}
	if len(c.Models) == 0 {
		return fmt.Errorf("config must define at least one model")
	}
	if len(c.Channels) == 0 {
		return fmt.Errorf("config must define at least one channel")
	}
	for channelName, channel := range c.Channels {
		if strings.TrimSpace(channelName) == "" {
			return fmt.Errorf("channel name must be non-empty")
		}
		if strings.TrimSpace(channel.Driver) == "" {
			return fmt.Errorf("channel %q has empty driver", channelName)
		}
		if !slices.Contains(SupportedDrivers(), channel.Driver) {
			return fmt.Errorf("channel %q uses unsupported driver %q", channelName, channel.Driver)
		}
		if channel.Driver != "fake" && strings.TrimSpace(channel.Provider) == "" {
			return fmt.Errorf("channel %q must set provider", channelName)
		}
		if err := validateCredentials(channelName, channel); err != nil {
			return err
		}
		if channel.Defaults.TimeoutSec < 0 {
			return fmt.Errorf("channel %q timeoutSec must be non-negative", channelName)
		}
		if channel.Defaults.MaxAttempts < 0 {
			return fmt.Errorf("channel %q maxAttempts must be non-negative", channelName)
		}
		if channel.Defaults.BaseDelayMs < 0 {
			return fmt.Errorf("channel %q baseDelayMs must be non-negative", channelName)
		}
	}
	for modelName, model := range c.Models {
		if strings.TrimSpace(modelName) == "" {
			return fmt.Errorf("model alias must be non-empty")
		}
		if len(model.Routes) == 0 {
			return fmt.Errorf("model alias %q has no routes", modelName)
		}
		for i, route := range model.Routes {
			if strings.TrimSpace(route.Channel) == "" {
				return fmt.Errorf("model alias %q route %d has empty channel", modelName, i)
			}
			if _, ok := c.Channels[route.Channel]; !ok {
				return fmt.Errorf("model alias %q route %d references unknown channel %q", modelName, i, route.Channel)
			}
		}
		if model.Defaults.MaxTokens < 0 {
			return fmt.Errorf("model alias %q maxTokens must be non-negative", modelName)
		}
		if model.Defaults.Reasoning.BudgetTokens < 0 {
			return fmt.Errorf("model alias %q reasoning budgetTokens must be non-negative", modelName)
		}
		if model.ContextWindow < 0 {
			return fmt.Errorf("model alias %q contextWindow must be non-negative", modelName)
		}
		if model.MaxOutputTokens < 0 {
			return fmt.Errorf("model alias %q maxOutputTokens must be non-negative", modelName)
		}
		if model.Defaults.TimeoutMs < 0 {
			return fmt.Errorf("model alias %q timeoutMs must be non-negative", modelName)
		}
		if model.Defaults.MaxRetries < 0 {
			return fmt.Errorf("model alias %q maxRetries must be non-negative", modelName)
		}
	}
	return nil
}

func SupportedDrivers() []string {
	return []string{"fake", "anthropic", "openai-chat", "openai-responses"}
}

func validateCredentials(channelName string, channel Channel) error {
	credentialType := strings.TrimSpace(channel.Credentials.Type)
	if credentialType == "" {
		if channel.Driver == "fake" {
			return nil
		}
		return fmt.Errorf("channel %q must set credentials", channelName)
	}
	switch credentialType {
	case "env":
		if strings.TrimSpace(channel.Credentials.Name) == "" {
			return fmt.Errorf("channel %q credentials.env requires name", channelName)
		}
	case "inline":
		if channel.Credentials.Value == "" {
			return fmt.Errorf("channel %q credentials.inline requires value", channelName)
		}
	case "provider-default":
		if strings.TrimSpace(channel.Provider) == "" {
			return fmt.Errorf("channel %q credentials.provider-default requires provider", channelName)
		}
		if _, ok := DefaultCredentialEnv(channel.Provider); !ok {
			return fmt.Errorf("channel %q provider %q has no default credential env; use credentials type env", channelName, channel.Provider)
		}
	case "none":
		if channel.Driver != "fake" {
			return fmt.Errorf("channel %q cannot use credentials type none with driver %q", channelName, channel.Driver)
		}
	default:
		return fmt.Errorf("channel %q uses unsupported credentials type %q", channelName, credentialType)
	}
	return nil
}

func DefaultCredentialEnv(provider string) (string, bool) {
	switch provider {
	case "anthropic":
		return "ANTHROPIC_API_KEY", true
	case "openai":
		return "OPENAI_API_KEY", true
	case "azure-openai":
		return "AZURE_OPENAI_API_KEY", true
	case "dashscope":
		return "DASHSCOPE_API_KEY", true
	case "deepseek":
		return "DEEPSEEK_API_KEY", true
	case "google":
		return "GEMINI_API_KEY", true
	case "groq":
		return "GROQ_API_KEY", true
	case "openrouter":
		return "OPENROUTER_API_KEY", true
	case "xai":
		return "XAI_API_KEY", true
	case "zai":
		return "ZAI_API_KEY", true
	case "moonshot":
		return "MOONSHOT_API_KEY", true
	case "mistral":
		return "MISTRAL_API_KEY", true
	case "fireworks":
		return "FIREWORKS_API_KEY", true
	case "together":
		return "TOGETHER_API_KEY", true
	default:
		return "", false
	}
}

func (c *Config) Resolve(modelAlias string) (Resolved, error) {
	model, ok := c.Models[modelAlias]
	if !ok {
		return Resolved{}, fmt.Errorf("model alias %q not configured", modelAlias)
	}
	if len(model.Routes) == 0 {
		return Resolved{}, fmt.Errorf("model alias %q has no routes", modelAlias)
	}
	route := model.Routes[0]
	if route.Channel == "" {
		return Resolved{}, fmt.Errorf("model alias %q route has empty channel", modelAlias)
	}
	channel, ok := c.Channels[route.Channel]
	if !ok {
		return Resolved{}, fmt.Errorf("channel %q not configured", route.Channel)
	}
	if channel.Driver == "" {
		return Resolved{}, fmt.Errorf("channel %q has empty driver", route.Channel)
	}
	providerModel := route.ProviderModel
	if providerModel == "" {
		providerModel = modelAlias
	}
	return Resolved{
		ModelAlias:    modelAlias,
		ProviderModel: providerModel,
		ChannelName:   route.Channel,
		Channel:       channel,
		Defaults:      model.Defaults,
	}, nil
}
