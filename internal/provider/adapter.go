// Package provider implements the SubprocessProvider, which wraps an external
// provider process and implements the ProviderProtocol interface.
package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"relay-go/internal/contracts"
	"relay-go/internal/ipc"
	"relay-go/internal/storage"
)

// Default retry policy values.
const (
	DefaultTimeoutSec  = 600.0
	DefaultMaxAttempts = 1
	DefaultBaseDelayMs = 0
)

// RetryPolicy controls provider invocation retry behavior.
type RetryPolicy struct {
	TimeoutSec  float64
	MaxAttempts int
	BaseDelayMs int
}

// SubprocessProvider implements ProviderProtocol by spawning a provider subprocess.
type SubprocessProvider struct {
	process        contracts.ProcessSpec
	baseDir        string
	systemFile     string
	retryPolicy    RetryPolicy
	eventLog       *storage.KernelEventLog
	streamStore    *storage.AppendOnlyRecordStore
	errorLogDir    string
	model          string
	tools          []contracts.ToolDefinition
	streamCallback func(map[string]any)
	invoker        ipc.SubprocessInvoker
}

// NewSubprocessProvider creates a provider that communicates with an external process.
func NewSubprocessProvider(
	configFile string,
	systemFile string,
	eventLog *storage.KernelEventLog,
	streamStore *storage.AppendOnlyRecordStore,
	errorLogDir string,
	model string,
	tools []contracts.ToolDefinition,
) (*SubprocessProvider, error) {
	process, retry, err := readProviderConfig(configFile)
	if err != nil {
		return nil, err
	}
	return &SubprocessProvider{
		process:     process,
		baseDir:     filepath.Dir(configFile),
		systemFile:  systemFile,
		retryPolicy: retry,
		eventLog:    eventLog,
		streamStore: streamStore,
		errorLogDir: errorLogDir,
		model:       model,
		tools:       tools,
	}, nil
}

// SetStreamEventCallback sets a callback invoked for each provider stream event.
func (p *SubprocessProvider) SetStreamEventCallback(cb func(map[string]any)) {
	p.streamCallback = cb
}

// DefaultMaxTokens is the default max_tokens sent in provider requests.
const DefaultMaxTokens = 4096

// BuildRequest assembles a ProviderRequest in Anthropic Messages API format.
func (p *SubprocessProvider) BuildRequest() (*contracts.ProviderRequest, error) {
	systemPrompt, err := readSystemFile(p.systemFile)
	if err != nil {
		return nil, fmt.Errorf("read system file: %w", err)
	}

	messages, err := p.iterMessages()
	if err != nil {
		return nil, fmt.Errorf("read messages: %w", err)
	}

	req := &contracts.ProviderRequest{
		System:    systemPrompt,
		Messages:  messages,
		Tools:     p.tools,
		MaxTokens: DefaultMaxTokens,
	}
	if p.model != "" {
		req.Model = p.model
	}
	return req, nil
}

// NextResponse sends a payload to the provider and decodes the response.
func (p *SubprocessProvider) NextResponse(payload *contracts.ProviderRequest) (*contracts.ProviderResponse, error) {
	if payload == nil {
		var err error
		payload, err = p.BuildRequest()
		if err != nil {
			return nil, err
		}
	}
	events, err := p.invokeWithRetry(payload)
	if err != nil {
		return nil, err
	}
	return p.collectResponse(events)
}

func (p *SubprocessProvider) traceLog() string {
	if p.errorLogDir == "" {
		return ""
	}
	return filepath.Join(p.errorLogDir, "provider.err.log")
}

func (p *SubprocessProvider) iterMessages() ([]contracts.ContextMessage, error) {
	return p.eventLog.MessagesForContext()
}

func (p *SubprocessProvider) collectResponse(events []map[string]any) (*contracts.ProviderResponse, error) {
	type blockAccum struct {
		blockType string
		id        string
		name      string
		textParts []string
		jsonParts []string
	}
	blocksByIndex := make(map[int]*blockAccum)
	var blockOrder []int
	var model string
	var usage map[string]any
	var stopReason string
	stopped := false

	for _, event := range events {
		p.streamStore.Append(event)
		eventType, _ := event["type"].(string)

		switch eventType {
		case contracts.EventMessageStart:
			if msg, ok := event["message"].(map[string]any); ok {
				if m, ok := msg["model"].(string); ok && m != "" {
					model = m
				}
			}

		case contracts.EventContentBlockStart:
			cb, _ := event["content_block"].(map[string]any)
			if cb == nil {
				continue
			}
			index := eventIndex(event)
			blockType, _ := cb["type"].(string)
			ba := &blockAccum{blockType: blockType}
			if blockType == "tool_use" {
				ba.id, _ = cb["id"].(string)
				ba.name, _ = cb["name"].(string)
			}
			if text, ok := cb["text"].(string); ok && text != "" {
				ba.textParts = append(ba.textParts, text)
			}
			blocksByIndex[index] = ba
			blockOrder = append(blockOrder, index)

		case contracts.EventContentBlockDelta:
			index := eventIndex(event)
			ba, ok := blocksByIndex[index]
			if !ok {
				continue
			}
			delta, _ := event["delta"].(map[string]any)
			if delta == nil {
				continue
			}
			deltaType, _ := delta["type"].(string)
			switch deltaType {
			case "text_delta":
				if text, ok := delta["text"].(string); ok && text != "" {
					ba.textParts = append(ba.textParts, text)
				}
			case "input_json_delta":
				if pj, ok := delta["partial_json"].(string); ok && pj != "" {
					ba.jsonParts = append(ba.jsonParts, pj)
				}
			}

		case contracts.EventContentBlockStop:
		// Block already accumulated; finalized on output

		case contracts.EventMessageDelta:
			if d, ok := event["delta"].(map[string]any); ok {
				if sr, ok := d["stop_reason"].(string); ok {
					stopReason = sr
				}
			}
			if u, ok := event["usage"]; ok {
				if um, ok := u.(map[string]any); ok {
					usage = um
				}
			}

		case contracts.EventMessageStop:
			stopped = true

		case "ping":
			// No-op: keep-alive from provider, kernel ignores

		case contracts.EventError:
			errMsg, _ := event["error"].(string)
			if errMsg == "" {
				errMsg, _ = event["reason"].(string)
			}
			if errMsg == "" {
				errMsg = "provider error"
			}
			return nil, fmt.Errorf("provider error: %s", errMsg)
		}
	}

	if !stopped {
		return nil, fmt.Errorf("provider stream ended without message_stop event")
	}

	var content []contracts.ContentBlock
	var pendingTextParts []string

	flushText := func() {
		if len(pendingTextParts) > 0 {
			content = append(content, contracts.ContentBlock{
				Type: "text",
				Text: strings.Join(pendingTextParts, ""),
			})
			pendingTextParts = nil
		}
	}

	for _, idx := range blockOrder {
		ba := blocksByIndex[idx]
		if ba == nil {
			continue
		}
		switch ba.blockType {
		case "text":
			pendingTextParts = append(pendingTextParts, ba.textParts...)
		case "tool_use":
			flushText()
			cb := contracts.ContentBlock{Type: "tool_use", ID: ba.id, Name: ba.name}
			combined := strings.Join(ba.jsonParts, "")
			if combined != "" {
				var input map[string]any
				if err := json.Unmarshal([]byte(combined), &input); err != nil {
					input = map[string]any{"_raw": combined}
				}
				cb.Input = input
			} else {
				cb.Input = map[string]any{}
			}
			content = append(content, cb)
		default:
			flushText()
			cb := contracts.ContentBlock{Type: ba.blockType}
			if len(ba.textParts) > 0 {
				cb.Text = strings.Join(ba.textParts, "")
			}
			content = append(content, cb)
		}
	}
	flushText()

	return &contracts.ProviderResponse{
		Content:    content,
		Model:      model,
		Usage:      usage,
		StopReason: stopReason,
	}, nil
}

func eventIndex(event map[string]any) int {
	idx, _ := event["index"].(float64)
	return int(idx)
}

func (p *SubprocessProvider) invokeWithRetry(payload *contracts.ProviderRequest) ([]map[string]any, error) {
	traceLog := p.traceLog()
	var lastErr error

	for attempt := 1; attempt <= p.retryPolicy.MaxAttempts; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(),
			time.Duration(p.retryPolicy.TimeoutSec*float64(time.Second)))

		var events []map[string]any
		var err error

		opts := ipc.InvokeOptions{
			CWD:      p.process.WorkingDir(p.baseDir),
			Env:      p.process.EnvPairs(nil),
			TraceLog: traceLog,
		}
		argv := p.process.Argv(p.baseDir)

		if p.streamCallback != nil {
			events, err = p.invoker.InvokeNDJSONStream(ctx, argv, mapToAny(payload), opts, p.streamCallback)
		} else {
			events, err = p.invoker.InvokeNDJSON(ctx, argv, mapToAny(payload), opts)
		}
		cancel()

		if err == nil {
			return events, nil
		}

		// Only retry on IPC errors; other errors propagate immediately
		if _, isIPC := err.(*contracts.IPCError); !isIPC {
			if _, isIPCTimeout := err.(*contracts.IPCTimeoutError); !isIPCTimeout {
				if _, isIPCDisconnected := err.(*contracts.IPCDisconnectedError); !isIPCDisconnected {
					return nil, err
				}
			}
		}

		lastErr = err
		p.streamStore.Append(map[string]any{
			"type":    "retry",
			"attempt": attempt,
			"content": err.Error(),
		})

		if attempt >= p.retryPolicy.MaxAttempts {
			break
		}
		if p.retryPolicy.BaseDelayMs > 0 {
			time.Sleep(time.Duration(p.retryPolicy.BaseDelayMs) * time.Millisecond)
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("provider invocation failed without error")
}

func mapToAny(v any) map[string]any {
	data, _ := json.Marshal(v)
	var result map[string]any
	json.Unmarshal(data, &result)
	return result
}

// buildSystemPrompt runs the external system builder to assemble the system prompt.
func readSystemFile(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimRight(string(data), "\n"), nil
}

// readProviderConfig parses provider.json and returns the launch spec plus retry policy.
func readProviderConfig(configFile string) (contracts.ProcessSpec, RetryPolicy, error) {
	raw, err := os.ReadFile(configFile)
	if err != nil {
		return contracts.ProcessSpec{}, RetryPolicy{}, contracts.NewProviderManifestError("cannot read provider config: %v", err)
	}
	content := strings.TrimSpace(string(raw))
	if content == "" {
		return contracts.ProcessSpec{}, RetryPolicy{}, contracts.NewProviderManifestError("provider config is empty: %s", configFile)
	}

	spec, config, err := contracts.ParseProcessSpecJSON([]byte(content), "provider config", map[string]bool{
		"timeoutSec": true, "maxAttempts": true, "baseDelayMs": true,
	})
	if err != nil {
		return contracts.ProcessSpec{}, RetryPolicy{}, contracts.NewProviderManifestError("%v", err)
	}

	timeoutSec := DefaultTimeoutSec
	if v, ok := config["timeoutSec"]; ok {
		t, ok := toFloat64(v)
		if !ok || t <= 0 {
			return contracts.ProcessSpec{}, RetryPolicy{}, contracts.NewProviderManifestError("provider config timeoutSec must be a positive number")
		}
		timeoutSec = t
	}

	maxAttempts := DefaultMaxAttempts
	if v, ok := config["maxAttempts"]; ok {
		a, ok := toInt(v)
		if !ok || a < 1 {
			return contracts.ProcessSpec{}, RetryPolicy{}, contracts.NewProviderManifestError("provider config maxAttempts must be an integer >= 1")
		}
		maxAttempts = a
	}

	baseDelayMs := DefaultBaseDelayMs
	if v, ok := config["baseDelayMs"]; ok {
		d, ok := toInt(v)
		if !ok || d < 0 {
			return contracts.ProcessSpec{}, RetryPolicy{}, contracts.NewProviderManifestError("provider config baseDelayMs must be an integer >= 0")
		}
		baseDelayMs = d
	}

	return spec, RetryPolicy{
		TimeoutSec:  timeoutSec,
		MaxAttempts: maxAttempts,
		BaseDelayMs: baseDelayMs,
	}, nil
}

func toFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	}
	return 0, false
}
