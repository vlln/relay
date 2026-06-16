package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"relay-provider-gateway/internal/config"
	"relay-provider-gateway/internal/drivers"
	"relay-provider-gateway/internal/protocol"
)

func ServeStdio(ctx context.Context, r io.Reader, w io.Writer, cfg *config.Config) error {
	scanner := bufio.NewScanner(r)
	encoder := json.NewEncoder(w)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var envelope protocol.Envelope
		if err := json.Unmarshal(line, &envelope); err != nil {
			_ = encoder.Encode(protocol.ErrorEvent("bad_request", "invalid JSON: "+err.Error()))
			continue
		}
		switch envelope.Type {
		case "generate":
			if envelope.Request == nil {
				_ = encoder.Encode(protocol.ErrorEvent("bad_request", "expected generate request"))
				continue
			}
			if err := handleGenerate(ctx, encoder, cfg, *envelope.Request); err != nil {
				_ = encoder.Encode(protocol.ErrorEvent("gateway_error", err.Error()))
			}
		case "model_metadata":
			if err := handleModelMetadata(encoder, cfg, envelope.Model); err != nil {
				_ = encoder.Encode(protocol.ErrorEvent("gateway_error", err.Error()))
			}
		default:
			_ = encoder.Encode(protocol.ErrorEvent("bad_request", "expected generate or model_metadata request"))
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read stdin: %w", err)
	}
	return nil
}

func handleModelMetadata(encoder *json.Encoder, cfg *config.Config, modelAlias string) error {
	if _, err := cfg.Resolve(modelAlias); err != nil {
		return err
	}
	model := cfg.Models[modelAlias]
	return encoder.Encode(protocol.ModelMetadata{
		Type:                     "model_metadata",
		Model:                    modelAlias,
		ContextWindow:            model.ContextWindow,
		MaxOutputTokens:          model.MaxOutputTokens,
		SupportsTools:            model.Capabilities.SupportsTools,
		SupportsReasoning:        model.Capabilities.SupportsReasoning,
		SupportsImages:           model.Capabilities.SupportsImages,
		SupportsPromptCache:      model.Capabilities.SupportsPromptCache,
		SupportedReasoningLevels: model.Capabilities.SupportedReasoningLevels,
	})
}

func handleGenerate(ctx context.Context, encoder *json.Encoder, cfg *config.Config, req protocol.Request) error {
	resolved, err := cfg.Resolve(req.Model)
	if err != nil {
		return err
	}
	req.Options = mergeOptions(resolved.Defaults, req.Options)
	driver, err := drivers.New(resolved.Channel.Driver)
	if err != nil {
		return err
	}
	emit := func(event protocol.Event) error {
		return encoder.Encode(event)
	}
	if streamDriver, ok := driver.(drivers.StreamingDriver); ok {
		_, err := generateStreamWithRetry(ctx, streamDriver, resolved, req, emit)
		return err
	}
	events, err := generateWithRetry(ctx, driver, resolved, req)
	if err != nil {
		return err
	}
	for _, event := range events {
		if err := emit(event); err != nil {
			return err
		}
	}
	return nil
}

func generateWithRetry(ctx context.Context, driver drivers.Driver, resolved config.Resolved, req protocol.Request) ([]protocol.Event, error) {
	attempts := resolved.Channel.Defaults.MaxAttempts
	if attempts <= 0 {
		attempts = 1
	}
	if req.Options.MaxRetries > 0 {
		attempts = req.Options.MaxRetries
	}
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		events, err := driver.Generate(ctx, resolved, req)
		if err == nil {
			return events, nil
		}
		lastErr = err
		if attempt >= attempts {
			break
		}
		if resolved.Channel.Defaults.BaseDelayMs > 0 {
			timer := time.NewTimer(time.Duration(resolved.Channel.Defaults.BaseDelayMs) * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil, lastErr
}

func generateStreamWithRetry(ctx context.Context, driver drivers.StreamingDriver, resolved config.Resolved, req protocol.Request, emit drivers.EventSink) ([]protocol.Event, error) {
	attempts := resolved.Channel.Defaults.MaxAttempts
	if attempts <= 0 {
		attempts = 1
	}
	if req.Options.MaxRetries > 0 {
		attempts = req.Options.MaxRetries
	}
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		emitted := false
		events, err := driver.GenerateStream(ctx, resolved, req, func(event protocol.Event) error {
			emitted = true
			return emit(event)
		})
		if err == nil {
			return events, nil
		}
		if emitted {
			return events, err
		}
		lastErr = err
		if attempt >= attempts {
			break
		}
		if resolved.Channel.Defaults.BaseDelayMs > 0 {
			timer := time.NewTimer(time.Duration(resolved.Channel.Defaults.BaseDelayMs) * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil, lastErr
}

func mergeOptions(base, override protocol.Options) protocol.Options {
	result := base
	if override.MaxTokens != 0 {
		result.MaxTokens = override.MaxTokens
	}
	if override.Sampling.Temperature != nil {
		result.Sampling.Temperature = override.Sampling.Temperature
	}
	if override.Sampling.TopP != nil {
		result.Sampling.TopP = override.Sampling.TopP
	}
	if len(override.Sampling.StopSequences) > 0 {
		result.Sampling.StopSequences = override.Sampling.StopSequences
	}
	if override.Reasoning.Enabled != nil {
		result.Reasoning.Enabled = override.Reasoning.Enabled
	}
	if override.Reasoning.Effort != "" {
		result.Reasoning.Effort = override.Reasoning.Effort
	}
	if override.Reasoning.BudgetTokens != 0 {
		result.Reasoning.BudgetTokens = override.Reasoning.BudgetTokens
	}
	if override.Reasoning.Display != "" {
		result.Reasoning.Display = override.Reasoning.Display
	}
	if override.CacheRetention != "" {
		result.CacheRetention = override.CacheRetention
	}
	if override.SessionID != "" {
		result.SessionID = override.SessionID
	}
	if override.TimeoutMs != 0 {
		result.TimeoutMs = override.TimeoutMs
	}
	if override.MaxRetries != 0 {
		result.MaxRetries = override.MaxRetries
	}
	if len(override.ToolChoice) > 0 {
		result.ToolChoice = override.ToolChoice
	}
	if len(override.ResponseFormat) > 0 {
		result.ResponseFormat = override.ResponseFormat
	}
	if len(base.ProviderOptions) > 0 || len(override.ProviderOptions) > 0 {
		result.ProviderOptions = make(map[string]any)
		for k, v := range base.ProviderOptions {
			result.ProviderOptions[k] = v
		}
		for k, v := range override.ProviderOptions {
			result.ProviderOptions[k] = v
		}
	}
	return result
}
