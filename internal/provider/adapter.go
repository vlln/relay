// Package provider implements the ProviderProtocol client for the external
// relay-provider-gateway process.
package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	relaycompaction "relay-go/internal/compaction"
	"relay-go/internal/contracts"
	"relay-go/internal/ipc"
	"relay-go/internal/storage"
)

const (
	DefaultTimeoutSec  = 600.0
	DefaultMaxAttempts = 1
	DefaultBaseDelayMs = 0
	DefaultMaxTokens   = 4096
)

type RetryPolicy struct {
	TimeoutSec  float64
	MaxAttempts int
	BaseDelayMs int
}

type GatewayProvider struct {
	gateway        contracts.ProcessSpec
	baseDir        string
	modelConfig    contracts.ModelConfig
	systemFile     string
	retryPolicy    RetryPolicy
	eventLog       *storage.KernelEventLog
	streamStore    *storage.AppendOnlyRecordStore
	errorLogFile   string
	tools          []contracts.ToolDefinition
	runContext     []contracts.ContextMessage
	streamCallback func(map[string]any)
	supervisor     *ipc.ResidentStdioProcessSupervisor
	channel        *ipc.JsonlChannel
	mu             sync.Mutex
}

func NewGatewayProvider(
	modelFile string,
	systemFile string,
	eventLog *storage.KernelEventLog,
	streamStore *storage.AppendOnlyRecordStore,
	errorLogFile string,
	tools []contracts.ToolDefinition,
) (*GatewayProvider, error) {
	modelConfig, err := readModelConfig(modelFile)
	if err != nil {
		return nil, err
	}
	gateway, retry, configPath, err := readGatewayConfig()
	if err != nil {
		return nil, err
	}
	p := &GatewayProvider{
		gateway:      gateway,
		baseDir:      filepath.Dir(configPath),
		modelConfig:  modelConfig,
		systemFile:   systemFile,
		retryPolicy:  retry,
		eventLog:     eventLog,
		streamStore:  streamStore,
		errorLogFile: errorLogFile,
		tools:        tools,
	}
	if err := p.startGateway(); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *GatewayProvider) startGateway() error {
	p.supervisor = ipc.NewResidentStdioProcessSupervisor(
		p.gateway.Argv(p.baseDir),
		p.gateway.EnvPairs(nil),
		p.gateway.WorkingDir(p.baseDir),
		"",
	)
	channel, err := p.supervisor.Start()
	if err != nil {
		return fmt.Errorf("start provider gateway: %w", err)
	}
	p.channel = channel
	return nil
}

func (p *GatewayProvider) Close() error {
	if p.supervisor == nil {
		return nil
	}
	err := p.supervisor.Stop()
	p.supervisor = nil
	p.channel = nil
	return err
}

func (p *GatewayProvider) SetStreamEventCallback(cb func(map[string]any)) {
	p.streamCallback = cb
}

func (p *GatewayProvider) ModelConfig() contracts.ModelConfig {
	return p.modelConfig
}

func (p *GatewayProvider) SetRunContext(messages []contracts.ContextMessage) {
	p.runContext = append([]contracts.ContextMessage(nil), messages...)
}

func (p *GatewayProvider) BuildRequest() (*contracts.ProviderRequest, error) {
	systemPrompt, err := readSystemFile(p.systemFile)
	if err != nil {
		return nil, fmt.Errorf("read system file: %w", err)
	}
	handoffTemplate, err := readCompactionHandoffTemplate(filepath.Dir(p.systemFile), p.modelConfig.Compaction)
	if err != nil {
		return nil, fmt.Errorf("read compaction handoff template: %w", err)
	}
	messages, err := p.eventLog.MessagesForContextWithHandoff(handoffTemplate)
	if err != nil {
		return nil, fmt.Errorf("read messages: %w", err)
	}
	if len(p.runContext) > 0 {
		messages = append(append([]contracts.ContextMessage(nil), p.runContext...), messages...)
	}
	runtimeConfig := p.eventLog.RuntimeState(p.modelConfig)
	options := runtimeConfig.Options
	maxTokens := options.MaxTokens
	if maxTokens == 0 {
		maxTokens = DefaultMaxTokens
	}
	return &contracts.ProviderRequest{
		System:    systemPrompt,
		Messages:  messages,
		Tools:     normalizeProviderTools(p.tools),
		Model:     runtimeConfig.Model,
		MaxTokens: maxTokens,
		Options:   options,
	}, nil
}

func normalizeProviderTools(tools []contracts.ToolDefinition) []contracts.ToolDefinition {
	if len(tools) == 0 {
		return nil
	}
	normalized := make([]contracts.ToolDefinition, 0, len(tools))
	for _, tool := range tools {
		parameters := tool.Parameters
		if parameters == nil {
			parameters = tool.InputSchema
		}
		normalized = append(normalized, contracts.ToolDefinition{
			Name:        tool.Name,
			Description: tool.Description,
			Parameters:  parameters,
		})
	}
	return normalized
}

func (p *GatewayProvider) NextResponse(ctx context.Context, payload *contracts.ProviderRequest) (*contracts.ProviderResponse, error) {
	if payload == nil {
		var err error
		payload, err = p.BuildRequest()
		if err != nil {
			return nil, err
		}
	}
	return p.Generate(ctx, payload)
}

func (p *GatewayProvider) Generate(ctx context.Context, payload *contracts.ProviderRequest) (*contracts.ProviderResponse, error) {
	if payload == nil {
		return nil, fmt.Errorf("provider payload is nil")
	}
	events, err := p.invokeWithRetry(ctx, payload)
	if err != nil {
		return nil, err
	}
	return p.collectResponse(events)
}

func (p *GatewayProvider) ModelMetadata(model string) (contracts.ModelMetadata, error) {
	if strings.TrimSpace(model) == "" {
		model = p.modelConfig.Model
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(p.retryPolicy.TimeoutSec*float64(time.Second)))
	defer cancel()

	request := map[string]any{
		"type":  "model_metadata",
		"model": model,
	}
	result, err := p.invokeMetadata(ctx, request)
	if err != nil {
		return contracts.ModelMetadata{}, err
	}
	if eventType, _ := result["type"].(string); eventType == contracts.EventError {
		errMsg, _ := result["error"].(string)
		if errMsg == "" {
			errMsg = "provider gateway metadata error"
		}
		return contracts.ModelMetadata{}, fmt.Errorf("%s", errMsg)
	}
	var metadata contracts.ModelMetadata
	data, err := json.Marshal(result)
	if err != nil {
		return contracts.ModelMetadata{}, err
	}
	if err := json.Unmarshal(data, &metadata); err != nil {
		return contracts.ModelMetadata{}, err
	}
	if metadata.Model == "" {
		metadata.Model = model
	}
	return metadata, nil
}

func (p *GatewayProvider) traceLog() string {
	return p.errorLogFile
}

func (p *GatewayProvider) invokeWithRetry(parent context.Context, payload *contracts.ProviderRequest) ([]map[string]any, error) {
	if parent == nil {
		parent = context.Background()
	}
	var lastErr error
	for attempt := 1; attempt <= p.retryPolicy.MaxAttempts; attempt++ {
		ctx, cancel := context.WithTimeout(parent,
			time.Duration(p.retryPolicy.TimeoutSec*float64(time.Second)))

		request := map[string]any{
			"type":    "generate",
			"request": mapToAny(payload),
		}
		events, err := p.invokeGenerate(ctx, request)
		cancel()

		if err == nil {
			return events, nil
		}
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
	return nil, fmt.Errorf("gateway invocation failed without error")
}

func (p *GatewayProvider) invokeMetadata(ctx context.Context, request map[string]any) (map[string]any, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.ensureGatewayAlive(); err != nil {
		return nil, err
	}
	if err := p.channel.Send(request); err != nil {
		return nil, err
	}
	result, err := receiveProviderFrame(ctx, p.channel)
	if err != nil {
		if ctx.Err() != nil {
			p.stopGatewayAfterCancel()
		}
		p.writeStderrTrace()
		return nil, err
	}
	p.writeStderrTrace()
	return result, nil
}

func (p *GatewayProvider) invokeGenerate(ctx context.Context, request map[string]any) ([]map[string]any, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.ensureGatewayAlive(); err != nil {
		return nil, err
	}
	if err := p.channel.Send(request); err != nil {
		return nil, err
	}
	var events []map[string]any
	for {
		event, err := receiveProviderFrame(ctx, p.channel)
		if err != nil {
			if ctx.Err() != nil {
				p.stopGatewayAfterCancel()
			}
			p.writeStderrTrace()
			return nil, err
		}
		events = append(events, event)
		if p.streamCallback != nil {
			p.streamCallback(event)
		}
		eventType, _ := event["type"].(string)
		if eventType == contracts.EventMessageStop || eventType == contracts.EventError {
			p.writeStderrTrace()
			return events, nil
		}
	}
}

func (p *GatewayProvider) stopGatewayAfterCancel() {
	if p.supervisor != nil {
		_ = p.supervisor.Stop()
	}
	p.supervisor = nil
	p.channel = nil
}

func (p *GatewayProvider) ensureGatewayAlive() error {
	if p.channel == nil || p.supervisor == nil {
		if err := p.startGateway(); err != nil {
			return err
		}
		return nil
	}
	if p.supervisor.IsAlive() {
		return nil
	}
	stderr := strings.TrimSpace(p.supervisor.StderrString())
	if stderr != "" {
		return contracts.NewProviderUnavailableError("provider gateway crashed: %s", stderr)
	}
	return contracts.NewProviderUnavailableError("provider gateway crashed")
}

func receiveProviderFrame(ctx context.Context, channel *ipc.JsonlChannel) (map[string]any, error) {
	type result struct {
		msg map[string]any
		err error
	}
	ch := make(chan result, 1)
	go func() {
		msg, err := channel.Receive()
		ch <- result{msg, err}
	}()
	select {
	case res := <-ch:
		return res.msg, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *GatewayProvider) writeStderrTrace() {
	if p.traceLog() == "" || p.supervisor == nil {
		return
	}
	writeTraceFile(p.traceLog(), []byte(p.supervisor.StderrString()))
}

func writeTraceFile(path string, data []byte) {
	if len(data) == 0 {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	f.Write(data)
}

func (p *GatewayProvider) collectResponse(events []map[string]any) (*contracts.ProviderResponse, error) {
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
	var rawUsage map[string]any
	var stopReason string
	var responseID string
	var cacheUsage map[string]any
	var diagnostics map[string]any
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
			case "thinking_delta":
				if text, ok := delta["thinking"].(string); ok && text != "" {
					ba.textParts = append(ba.textParts, text)
				} else if text, ok := delta["text"].(string); ok && text != "" {
					ba.textParts = append(ba.textParts, text)
				}
			case "input_json_delta":
				if pj, ok := delta["partial_json"].(string); ok && pj != "" {
					ba.jsonParts = append(ba.jsonParts, pj)
				}
			}
		case contracts.EventContentBlockStop:
		case contracts.EventMessageDelta:
			if d, ok := event["delta"].(map[string]any); ok {
				if sr, ok := d["stop_reason"].(string); ok {
					stopReason = sr
				}
			}
			if u, ok := event["usage"]; ok {
				if um, ok := u.(map[string]any); ok {
					rawUsage = um
				}
			}
			if id, _ := event["response_id"].(string); id != "" {
				responseID = id
			}
			if cu, ok := event["cache_usage"].(map[string]any); ok {
				cacheUsage = cu
			}
			if d, ok := event["diagnostics"].(map[string]any); ok {
				diagnostics = d
			}
		case contracts.EventMessageStop:
			stopped = true
		case "ping":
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
			content = append(content, contracts.ContentBlock{Type: "text", Text: strings.Join(pendingTextParts, "")})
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
		case "thinking", "redacted_thinking", "reasoning_summary":
			content = append(content, contracts.ContentBlock{Type: ba.blockType, Text: strings.Join(ba.textParts, "")})
		default:
			flushText()
			content = append(content, contracts.ContentBlock{Type: ba.blockType, Text: strings.Join(ba.textParts, "")})
		}
	}
	flushText()

	return &contracts.ProviderResponse{
		Content:     content,
		Model:       model,
		Usage:       normalizeUsage(rawUsage, cacheUsage),
		StopReason:  stopReason,
		ResponseID:  responseID,
		CacheUsage:  cacheUsage,
		Diagnostics: diagnostics,
	}, nil
}

func normalizeUsage(rawUsage map[string]any, cacheUsage map[string]any) *contracts.Usage {
	if rawUsage == nil && cacheUsage == nil {
		return nil
	}
	usage := &contracts.Usage{}
	if rawUsage != nil {
		usage.Input = firstInt(rawUsage,
			"input", "input_tokens", "prompt_tokens", "promptTokens", "prompt_token_count", "promptTokenCount",
		)
		usage.Output = firstInt(rawUsage,
			"output", "output_tokens", "completion_tokens", "completionTokens", "completion_token_count", "completionTokenCount",
		)
		usage.CacheRead = firstInt(rawUsage,
			"cacheRead", "cache_read", "cache_read_input_tokens", "cached_tokens", "cachedTokens",
		)
		usage.CacheWrite = firstInt(rawUsage,
			"cacheWrite", "cache_write", "cache_creation_input_tokens", "cache_write_input_tokens", "cacheCreationInputTokens",
		)
		usage.TotalTokens = firstInt(rawUsage,
			"totalTokens", "total_tokens", "totalTokenCount", "total_token_count",
		)
		if cost, ok := rawUsage["cost"].(map[string]any); ok {
			usage.Cost = cost
		}
	}
	if cacheUsage != nil {
		if usage.CacheRead == 0 {
			usage.CacheRead = firstInt(cacheUsage, "cacheRead", "cache_read", "cache_read_input_tokens", "cached_tokens", "cachedTokens")
		}
		if usage.CacheWrite == 0 {
			usage.CacheWrite = firstInt(cacheUsage, "cacheWrite", "cache_write", "cache_creation_input_tokens", "cache_write_input_tokens", "cacheCreationInputTokens")
		}
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.Input + usage.Output + usage.CacheRead + usage.CacheWrite
	}
	if usage.Input == 0 && usage.Output == 0 && usage.CacheRead == 0 && usage.CacheWrite == 0 && usage.TotalTokens == 0 && usage.Cost == nil {
		return nil
	}
	return usage
}

func firstInt(values map[string]any, keys ...string) int {
	for _, key := range keys {
		if value, ok := values[key]; ok {
			if n, ok := numberToInt(value); ok {
				return n
			}
		}
	}
	return 0
}

func numberToInt(value any) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			return int(math.Round(v)), true
		}
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return int(i), true
		}
		if f, err := v.Float64(); err == nil {
			return int(math.Round(f)), true
		}
	}
	return 0, false
}

func eventIndex(event map[string]any) int {
	idx, _ := event["index"].(float64)
	return int(idx)
}

func readModelConfig(path string) (contracts.ModelConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return contracts.ModelConfig{}, contracts.NewProviderManifestError("cannot read model config: %v", err)
	}
	var cfg contracts.ModelConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return contracts.ModelConfig{}, contracts.NewProviderManifestError("model config is invalid JSON: %s", path)
	}
	if strings.TrimSpace(cfg.Model) == "" {
		return contracts.ModelConfig{}, contracts.NewProviderManifestError("model config model must be a non-empty string")
	}
	return cfg, nil
}

func readCompactionHandoffTemplate(profileRoot string, cfg contracts.CompactionConfig) (string, error) {
	prompts, err := relaycompaction.ResolvePrompts(profileRoot, cfg)
	if err != nil {
		return "", err
	}
	return prompts.Handoff, nil
}

func readGatewayConfig() (contracts.ProcessSpec, RetryPolicy, string, error) {
	path := os.Getenv("RELAY_PROVIDER_GATEWAY_CONFIG")
	if path == "" {
		if relayHome := strings.TrimSpace(os.Getenv("RELAY_HOME")); relayHome != "" {
			path = filepath.Join(relayHome, "config.json")
		} else {
			home, err := os.UserHomeDir()
			if err != nil {
				return contracts.ProcessSpec{}, RetryPolicy{}, "", err
			}
			path = filepath.Join(home, ".relay", "config.json")
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return contracts.ProcessSpec{}, RetryPolicy{}, "", contracts.NewProviderManifestError("cannot read gateway config: %v", err)
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		return contracts.ProcessSpec{}, RetryPolicy{}, "", contracts.NewProviderManifestError("gateway config is invalid JSON: %s", path)
	}
	raw, ok := root["providerGateway"].(map[string]any)
	if !ok {
		return contracts.ProcessSpec{}, RetryPolicy{}, "", contracts.NewProviderManifestError("gateway config must provide providerGateway object")
	}
	processObj := make(map[string]any)
	extra := make(map[string]any)
	for key, value := range raw {
		switch key {
		case "type", "command", "args", "cwd", "env":
			processObj[key] = value
		case "timeoutSec", "maxAttempts", "baseDelayMs":
			extra[key] = value
		default:
			return contracts.ProcessSpec{}, RetryPolicy{}, "", contracts.NewProviderManifestError("providerGateway contains unsupported field %q", key)
		}
	}
	spec, err := contracts.ParseProcessSpecObject(processObj, "providerGateway")
	if err != nil {
		return contracts.ProcessSpec{}, RetryPolicy{}, "", contracts.NewProviderManifestError("%v", err)
	}
	timeoutSec := DefaultTimeoutSec
	if v, ok := extra["timeoutSec"]; ok {
		t, ok := toFloat64(v)
		if !ok || t <= 0 {
			return contracts.ProcessSpec{}, RetryPolicy{}, "", contracts.NewProviderManifestError("providerGateway timeoutSec must be a positive number")
		}
		timeoutSec = t
	}
	maxAttempts := DefaultMaxAttempts
	if v, ok := extra["maxAttempts"]; ok {
		a, ok := toInt(v)
		if !ok || a < 1 {
			return contracts.ProcessSpec{}, RetryPolicy{}, "", contracts.NewProviderManifestError("providerGateway maxAttempts must be an integer >= 1")
		}
		maxAttempts = a
	}
	baseDelayMs := DefaultBaseDelayMs
	if v, ok := extra["baseDelayMs"]; ok {
		d, ok := toInt(v)
		if !ok || d < 0 {
			return contracts.ProcessSpec{}, RetryPolicy{}, "", contracts.NewProviderManifestError("providerGateway baseDelayMs must be an integer >= 0")
		}
		baseDelayMs = d
	}
	return spec, RetryPolicy{TimeoutSec: timeoutSec, MaxAttempts: maxAttempts, BaseDelayMs: baseDelayMs}, path, nil
}

func mapToAny(v any) map[string]any {
	data, _ := json.Marshal(v)
	var result map[string]any
	json.Unmarshal(data, &result)
	return result
}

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
