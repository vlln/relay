package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"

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
		Type:          "model_metadata",
		Model:         modelAlias,
		ContextWindow: model.ContextWindow,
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
	events, err := driver.Generate(ctx, resolved, req)
	if err != nil {
		return err
	}
	for _, event := range events {
		if err := encoder.Encode(event); err != nil {
			return err
		}
	}
	return nil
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
