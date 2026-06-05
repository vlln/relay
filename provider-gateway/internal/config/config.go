package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"relay-provider-gateway/internal/protocol"
)

type Config struct {
	Models   map[string]Model   `json:"models"`
	Channels map[string]Channel `json:"channels"`
}

type Model struct {
	Routes   []Route          `json:"routes"`
	Defaults protocol.Options `json:"defaults,omitempty"`
}

type Route struct {
	Channel       string `json:"channel"`
	ProviderModel string `json:"providerModel"`
}

type Channel struct {
	Driver    string          `json:"driver"`
	BaseURL   string          `json:"baseURL,omitempty"`
	APIKeyEnv string          `json:"apiKeyEnv,omitempty"`
	APIKey    string          `json:"apiKey,omitempty"`
	Defaults  ChannelDefaults `json:"defaults,omitempty"`
}

type ChannelDefaults struct {
	TimeoutSec  float64 `json:"timeoutSec,omitempty"`
	MaxAttempts int     `json:"maxAttempts,omitempty"`
	BaseDelayMs int     `json:"baseDelayMs,omitempty"`
}

type Resolved struct {
	ModelAlias    string
	ProviderModel string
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
	return &cfg, nil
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
		Channel:       channel,
		Defaults:      model.Defaults,
	}, nil
}
