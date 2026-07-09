package llm

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"relay/internal/contracts"
)

const (
	ProtocolOpenAIChat        = "openai-chat"
	ProtocolOpenAIResponses   = "openai-responses"
	ProtocolAnthropicMessages = "anthropic-messages"
)

type Registry struct {
	Models map[string]ModelTarget `json:"models"`
}

type ModelTarget struct {
	Protocol     string                 `json:"protocol"`
	BaseURL      string                 `json:"baseURL"`
	Model        string                 `json:"model"`
	APIKeyEnv    string                 `json:"apiKeyEnv,omitempty"`
	Headers      map[string]string      `json:"headers,omitempty"`
	TimeoutMs    int                    `json:"timeoutMs,omitempty"`
	MaxRetries   int                    `json:"maxRetries,omitempty"`
	Capabilities Capabilities           `json:"capabilities,omitempty"`
	Limits       Limits                 `json:"limits"`
	Compat       map[string]any         `json:"compat,omitempty"`
	Defaults     contracts.ModelOptions `json:"defaults,omitempty"`
}

type Capabilities struct {
	Tools                    bool     `json:"tools,omitempty"`
	Reasoning                bool     `json:"reasoning,omitempty"`
	Vision                   bool     `json:"vision,omitempty"`
	PromptCache              bool     `json:"promptCache,omitempty"`
	SupportedReasoningLevels []string `json:"supportedReasoningLevels,omitempty"`
}

type Limits struct {
	ContextWindow   int `json:"contextWindow"`
	MaxOutputTokens int `json:"maxOutputTokens,omitempty"`
}

func LoadRegistry(path string) (*Registry, string, error) {
	resolved, err := registryPath(path)
	if err != nil {
		return nil, "", err
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return nil, "", err
	}
	var registry Registry
	if err := json.Unmarshal(data, &registry); err != nil {
		return nil, "", fmt.Errorf("invalid model registry JSON: %w", err)
	}
	if registry.Models == nil {
		registry.Models = make(map[string]ModelTarget)
	}
	if err := registry.Validate(); err != nil {
		return nil, "", err
	}
	return &registry, resolved, nil
}

func registryPath(path string) (string, error) {
	if strings.TrimSpace(path) != "" {
		return path, nil
	}
	if env := strings.TrimSpace(os.Getenv("RELAY_MODEL_REGISTRY")); env != "" {
		return env, nil
	}
	home := strings.TrimSpace(os.Getenv("RELAY_HOME"))
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		home = filepath.Join(userHome, ".relay")
	}
	return filepath.Join(home, "models", "registry.json"), nil
}

func (r *Registry) Validate() error {
	if r == nil {
		return contracts.NewModelRegistryError("model registry is nil")
	}
	if len(r.Models) == 0 {
		return contracts.NewModelRegistryError("model registry must define at least one model")
	}
	for alias, target := range r.Models {
		if strings.TrimSpace(alias) == "" {
			return contracts.NewModelRegistryError("model alias must be non-empty")
		}
		if err := target.Validate(alias); err != nil {
			return err
		}
	}
	return nil
}

func (t ModelTarget) Validate(alias string) error {
	if !slices.Contains(SupportedProtocols(), t.Protocol) {
		return contracts.NewModelRegistryError("model alias %q uses unsupported protocol %q", alias, t.Protocol)
	}
	if strings.TrimSpace(t.BaseURL) == "" {
		return contracts.NewModelRegistryError("model alias %q must set baseURL", alias)
	}
	if strings.TrimSpace(t.Model) == "" {
		return contracts.NewModelRegistryError("model alias %q must set model", alias)
	}
	if strings.TrimSpace(t.APIKeyEnv) == "" {
		return contracts.NewModelRegistryError("model alias %q must set apiKeyEnv", alias)
	}
	if t.TimeoutMs < 0 {
		return contracts.NewModelRegistryError("model alias %q timeoutMs must be non-negative", alias)
	}
	if t.MaxRetries < 0 {
		return contracts.NewModelRegistryError("model alias %q maxRetries must be non-negative", alias)
	}
	if t.Limits.ContextWindow <= 0 {
		return contracts.NewModelRegistryError("model alias %q must set positive limits.contextWindow", alias)
	}
	if t.Limits.MaxOutputTokens < 0 {
		return contracts.NewModelRegistryError("model alias %q limits.maxOutputTokens must be non-negative", alias)
	}
	return nil
}

func SupportedProtocols() []string {
	return []string{ProtocolOpenAIChat, ProtocolOpenAIResponses, ProtocolAnthropicMessages}
}

func (r *Registry) Resolve(alias string) (ModelTarget, error) {
	alias = strings.TrimSpace(alias)
	if alias == "" {
		return ModelTarget{}, contracts.NewModelRegistryError("model alias is empty")
	}
	target, ok := r.Models[alias]
	if !ok {
		return ModelTarget{}, contracts.NewModelRegistryError("model alias %q is not defined in model registry", alias)
	}
	return target, nil
}

func (t ModelTarget) Metadata(alias string) contracts.ModelMetadata {
	return contracts.ModelMetadata{
		Model:                    alias,
		ContextWindow:            t.Limits.ContextWindow,
		MaxOutputTokens:          t.Limits.MaxOutputTokens,
		SupportsTools:            t.Capabilities.Tools,
		SupportsReasoning:        t.Capabilities.Reasoning,
		SupportsImages:           t.Capabilities.Vision,
		SupportsPromptCache:      t.Capabilities.PromptCache,
		SupportedReasoningLevels: t.Capabilities.SupportedReasoningLevels,
	}
}
