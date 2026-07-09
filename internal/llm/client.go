package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"strings"
	"sync"
	"time"

	"relay/internal/contracts"
	"relay/internal/storage"
)

type Client struct {
	registry       *Registry
	modelConfig    contracts.ModelConfig
	streamStore    *storage.AppendOnlyRecordStore
	streamCallback func(map[string]any)
	mu             sync.Mutex
}

func NewClient(modelFile string, streamStore *storage.AppendOnlyRecordStore) (*Client, error) {
	modelConfig, err := readModelConfig(modelFile)
	if err != nil {
		return nil, err
	}
	registry, _, err := LoadRegistry("")
	if err != nil {
		return nil, err
	}
	if _, err := registry.Resolve(modelConfig.Model); err != nil {
		return nil, err
	}
	return &Client{
		registry:    registry,
		modelConfig: modelConfig,
		streamStore: streamStore,
	}, nil
}

func (c *Client) SetStreamEventCallback(cb func(map[string]any)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.streamCallback = cb
}

func (c *Client) ModelConfig() contracts.ModelConfig {
	return c.modelConfig
}

func (c *Client) ModelMetadata(model string) (contracts.ModelMetadata, error) {
	if strings.TrimSpace(model) == "" {
		model = c.modelConfig.Model
	}
	target, err := c.registry.Resolve(model)
	if err != nil {
		return contracts.ModelMetadata{}, err
	}
	return target.Metadata(model), nil
}

func (c *Client) Generate(ctx context.Context, req *contracts.ModelRequest) (*contracts.ModelResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("model request is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	alias := strings.TrimSpace(req.Model)
	if alias == "" {
		alias = c.modelConfig.Model
	}
	target, err := c.registry.Resolve(alias)
	if err != nil {
		return nil, err
	}
	req = cloneRequest(req)
	req.Model = target.Model

	events, err := c.generateWithRetry(ctx, alias, target, req)
	if err != nil {
		return nil, err
	}
	return collectResponse(events, c.streamStore)
}

func (c *Client) generateWithRetry(ctx context.Context, alias string, target ModelTarget, req *contracts.ModelRequest) ([]map[string]any, error) {
	maxRetries := target.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}

	const baseDelay = 300 * time.Millisecond
	const maxDelay = 5 * time.Second
	const factor = 2.0

	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		events, err := c.generateOnce(ctx, alias, target, req)
		if err == nil {
			return events, nil
		}
		lastErr = err

		// Non-retryable errors (e.g. context overflow, bad request) fail immediately.
		if !contracts.IsRetryableLLMError(err) {
			break
		}

		// Context cancelled or deadline exceeded — stop retrying.
		if ctx.Err() != nil {
			break
		}

		// Last attempt: don't wait, just break.
		if attempt == maxRetries {
			break
		}

		// Exponential backoff with jitter: delay = base * factor^attempt, then add ±25% jitter.
		delay := time.Duration(float64(baseDelay) * math.Pow(factor, float64(attempt)))
		if delay > maxDelay {
			delay = maxDelay
		}
		jitter := time.Duration(rand.Int63n(int64(delay / 4)))
		delay = delay - delay/4 + jitter

		if c.streamStore != nil {
			c.streamStore.Append(map[string]any{
				"type":      "retry",
				"attempt":   attempt + 1,
				"delay_ms":  delay.Milliseconds(),
				"content":   err.Error(),
			})
		}

		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("model invocation failed without error")
}

func (c *Client) generateOnce(ctx context.Context, alias string, target ModelTarget, req *contracts.ModelRequest) ([]map[string]any, error) {
	apiKey := os.Getenv(target.APIKeyEnv)
	if apiKey == "" {
		return nil, contracts.NewModelUnavailableError("model alias %q requires credential env %s", alias, target.APIKeyEnv)
	}
	emit := func(event map[string]any) error {
		c.mu.Lock()
		cb := c.streamCallback
		c.mu.Unlock()
		if cb != nil {
			cb(event)
		}
		return nil
	}
	switch target.Protocol {
	case ProtocolOpenAIChat:
		return generateOpenAIChat(ctx, target, apiKey, req, emit)
	case ProtocolOpenAIResponses:
		return generateOpenAIResponses(ctx, target, apiKey, req, emit)
	case ProtocolAnthropicMessages:
		return generateAnthropic(ctx, target, apiKey, req, emit)
	default:
		return nil, contracts.NewModelRegistryError("model alias %q uses unsupported protocol %q", alias, target.Protocol)
	}
}

func cloneRequest(req *contracts.ModelRequest) *contracts.ModelRequest {
	data, _ := json.Marshal(req)
	var cloned contracts.ModelRequest
	json.Unmarshal(data, &cloned)
	return &cloned
}

func readModelConfig(path string) (contracts.ModelConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return contracts.ModelConfig{}, contracts.NewModelRegistryError("cannot read model config: %v", err)
	}
	var cfg contracts.ModelConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return contracts.ModelConfig{}, contracts.NewModelRegistryError("model config is invalid JSON: %s", path)
	}
	if strings.TrimSpace(cfg.Model) == "" {
		return contracts.ModelConfig{}, contracts.NewModelRegistryError("model config model must be a non-empty string")
	}
	if cfg.Compaction.ContextWindow > 0 && cfg.Compaction.MaxTokens <= 0 {
		return contracts.ModelConfig{}, contracts.NewModelRegistryError("compaction maxTokens must be > 0 when contextWindow is set")
	}
	return cfg, nil
}
