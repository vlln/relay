package llm

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"relay/internal/contracts"
)

const defaultModelTimeout = 600 * time.Second

var sharedTransport = &http.Transport{
	MaxIdleConns:        100,
	MaxIdleConnsPerHost: 10,
	IdleConnTimeout:     90 * time.Second,
}

func newHTTPRequest(ctx context.Context, target ModelTarget, method, path, apiKey string, body io.Reader) (*http.Request, error) {
	baseURL := strings.TrimRight(target.BaseURL, "/")
	if baseURL == "" {
		return nil, fmt.Errorf("model target baseURL is empty")
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	for key, value := range target.Headers {
		if strings.TrimSpace(key) != "" {
			req.Header.Set(key, value)
		}
	}
	switch target.Protocol {
	case ProtocolAnthropicMessages:
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("x-api-key", apiKey)
		if req.Header.Get("anthropic-version") == "" {
			req.Header.Set("anthropic-version", "2023-06-01")
		}
	default:
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	return req, nil
}

func httpClientFor(target ModelTarget, req *contracts.ModelRequest) *http.Client {
	timeoutMs := req.Options.TimeoutMs
	if timeoutMs == 0 {
		timeoutMs = target.TimeoutMs
	}
	if timeoutMs <= 0 {
		return &http.Client{Transport: sharedTransport, Timeout: defaultModelTimeout}
	}
	return &http.Client{Transport: sharedTransport, Timeout: time.Duration(timeoutMs) * time.Millisecond}
}

func classifyHTTPError(prefix string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	bodyStr := strings.TrimSpace(string(body))
	requestID := resp.Header.Get("x-request-id")
	if requestID == "" {
		requestID = resp.Header.Get("request-id")
	}

	switch resp.StatusCode {
	case 429:
		err := contracts.NewLLMRateLimitError("%s API error %d: %s", prefix, resp.StatusCode, bodyStr)
		err.StatusCode = resp.StatusCode
		err.RequestID = requestID
		return err
	case 500, 502, 503, 504:
		err := contracts.NewLLMServerError("%s API error %d: %s", prefix, resp.StatusCode, bodyStr)
		err.StatusCode = resp.StatusCode
		err.RequestID = requestID
		return err
	}

	// Detect context overflow in 400/413 responses.
	if resp.StatusCode == 400 || resp.StatusCode == 413 {
		lower := strings.ToLower(bodyStr)
		if strings.Contains(lower, "context_length_exceeded") ||
			strings.Contains(lower, "context length") ||
			strings.Contains(lower, "token limit") ||
			strings.Contains(lower, "maximum context") ||
			strings.Contains(lower, "reduce the length") {
			err := contracts.NewLLMContextOverflowError("%s API error %d: %s", prefix, resp.StatusCode, bodyStr)
			err.StatusCode = resp.StatusCode
			err.RequestID = requestID
			return err
		}
	}

	// Other 4xx/5xx: treat as server error (retryable).
	if resp.StatusCode >= 400 {
		err := contracts.NewLLMServerError("%s API error %d: %s", prefix, resp.StatusCode, bodyStr)
		err.StatusCode = resp.StatusCode
		err.RequestID = requestID
		return err
	}

	return fmt.Errorf("%s API error %d: %s", prefix, resp.StatusCode, bodyStr)
}

// wrapHTTPDoError wraps an error from http.Client.Do into the appropriate
// typed LLM error so the retry loop can classify it correctly.
func wrapHTTPDoError(prefix string, err error) error {
	if err == nil {
		return nil
	}
	if os.IsTimeout(err) {
		return contracts.NewLLMTimeoutError("%s request timed out: %v", prefix, err)
	}
	return contracts.NewLLMConnectionError("%s connection failed: %v", prefix, err)
}

func effectiveMaxTokens(target ModelTarget, req *contracts.ModelRequest) int {
	maxTokens := req.MaxTokens
	if maxTokens == 0 {
		maxTokens = req.Options.MaxTokens
	}
	if maxTokens == 0 {
		maxTokens = target.Defaults.MaxTokens
	}
	if maxTokens == 0 {
		maxTokens = target.Limits.MaxOutputTokens
	}
	if maxTokens == 0 {
		maxTokens = 4096
	}
	return maxTokens
}

func mergeOptions(req *contracts.ModelRequest, target ModelTarget) contracts.ModelOptions {
	options := target.Defaults
	if req.Options.MaxTokens != 0 {
		options.MaxTokens = req.Options.MaxTokens
	}
	if req.Options.Sampling.Temperature != nil {
		options.Sampling.Temperature = req.Options.Sampling.Temperature
	}
	if req.Options.Sampling.TopP != nil {
		options.Sampling.TopP = req.Options.Sampling.TopP
	}
	if len(req.Options.Sampling.StopSequences) > 0 {
		options.Sampling.StopSequences = req.Options.Sampling.StopSequences
	}
	if req.Options.Reasoning.Enabled != nil {
		options.Reasoning.Enabled = req.Options.Reasoning.Enabled
	}
	if req.Options.Reasoning.Effort != "" {
		options.Reasoning.Effort = req.Options.Reasoning.Effort
	}
	if req.Options.Reasoning.BudgetTokens != 0 {
		options.Reasoning.BudgetTokens = req.Options.Reasoning.BudgetTokens
	}
	if req.Options.Reasoning.Display != "" {
		options.Reasoning.Display = req.Options.Reasoning.Display
	}
	if req.Options.CacheRetention != "" {
		options.CacheRetention = req.Options.CacheRetention
	}
	if req.Options.TimeoutMs != 0 {
		options.TimeoutMs = req.Options.TimeoutMs
	}
	if req.Options.MaxRetries != 0 {
		options.MaxRetries = req.Options.MaxRetries
	}
	if len(req.Options.ToolChoice) > 0 {
		options.ToolChoice = req.Options.ToolChoice
	}
	if len(req.Options.ResponseFormat) > 0 {
		options.ResponseFormat = req.Options.ResponseFormat
	}
	return options
}

func cacheUsageFromUsage(usage map[string]any) map[string]any {
	if usage == nil {
		return nil
	}
	result := map[string]any{}
	for _, key := range []string{"cache_read_input_tokens", "cache_creation_input_tokens", "cache_write_input_tokens", "cached_tokens"} {
		if value, ok := usage[key]; ok {
			result[key] = value
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}
