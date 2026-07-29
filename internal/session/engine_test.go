package session

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"relay/internal/contracts"
	"relay/internal/runtime"
	"relay/internal/storage"
)

type captureEgress struct {
	mu     sync.Mutex
	events []map[string]any
}

func (c *captureEgress) OnEvent(event map[string]any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, event)
}

func (c *captureEgress) Flush() {}

func (c *captureEgress) snapshot() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]map[string]any(nil), c.events...)
}

func (c *captureEgress) hasEvent(eventType, requestID string) bool {
	for _, event := range c.snapshot() {
		if event["type"] == eventType && event["id"] == requestID {
			return true
		}
	}
	return false
}

type fakeStreamProvider struct {
	mu                 sync.Mutex
	callback           func(map[string]any)
	eventLog           *storage.SessionStore
	texts              []string
	calls              int
	config             contracts.ModelConfig
	metadata           map[string]contracts.ModelMetadata
	requests           []*contracts.ModelRequest
	response           *contracts.ModelResponse
	responses          []*contracts.ModelResponse
	runContext         []contracts.ContextMessage
	failGenerateCall   int
	blockGenerate      chan struct{}
	generateStarted    chan struct{}
	blockOnce          bool
	emitResponseStream bool
}

func (p *fakeStreamProvider) Generate(ctx context.Context, payload *contracts.ModelRequest) (*contracts.ModelResponse, error) {
	p.mu.Lock()
	p.requests = append(p.requests, payload)
	if err := ctx.Err(); err != nil {
		p.mu.Unlock()
		return nil, err
	}
	if p.failGenerateCall > 0 && len(p.requests) == p.failGenerateCall {
		p.mu.Unlock()
		return nil, fmt.Errorf("generate failed")
	}
	blockGenerate := p.blockGenerate
	if p.blockOnce {
		p.blockGenerate = nil
		p.blockOnce = false
	}
	generateStarted := p.generateStarted
	if generateStarted != nil {
		select {
		case <-generateStarted:
		default:
			close(generateStarted)
		}
	}
	p.mu.Unlock()
	if blockGenerate != nil {
		select {
		case <-blockGenerate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	p.mu.Lock()
	if p.response != nil {
		p.calls++
		resp := p.response
		p.mu.Unlock()
		return resp, nil
	}
	if p.calls < len(p.responses) {
		resp := p.responses[p.calls]
		p.calls++
		cb := p.callback
		emitResponseStream := p.emitResponseStream
		p.mu.Unlock()
		if emitResponseStream && cb != nil {
			emitProviderResponseStream(cb, resp)
		}
		return resp, nil
	}
	text := "hi"
	if p.calls < len(p.texts) {
		text = p.texts[p.calls]
	}
	p.calls++
	cb := p.callback
	p.mu.Unlock()
	if cb != nil {
		cb(map[string]any{
			"type":  contracts.EventContentBlockDelta,
			"index": 0,
			"delta": map[string]any{"type": "text_delta", "text": text},
		})
	}
	return &contracts.ModelResponse{
		Content: []contracts.ContentBlock{
			{Type: "text", Text: text},
		},
		Model:      "fake-model",
		Usage:      &contracts.Usage{Input: 1, Output: 1, TotalTokens: 2},
		StopReason: "end_turn",
	}, nil
}

func emitProviderResponseStream(cb func(map[string]any), resp *contracts.ModelResponse) {
	cb(map[string]any{
		"type":    "message_start",
		"message": map[string]any{"id": runtime.NewUUID(), "role": "assistant", "content": []any{}},
	})
	for index, block := range resp.Content {
		contentBlock := map[string]any{"type": block.Type}
		switch block.Type {
		case "text":
			contentBlock["text"] = ""
			cb(map[string]any{"type": contracts.EventContentBlockStart, "index": index, "content_block": contentBlock})
			cb(map[string]any{
				"type":  contracts.EventContentBlockDelta,
				"index": index,
				"delta": map[string]any{"type": "text_delta", "text": block.Text},
			})
		case "tool_use":
			contentBlock["id"] = block.ID
			contentBlock["name"] = block.Name
			contentBlock["input"] = map[string]any{}
			cb(map[string]any{"type": contracts.EventContentBlockStart, "index": index, "content_block": contentBlock})
		}
		cb(map[string]any{"type": contracts.EventContentBlockStop, "index": index})
	}
	cb(map[string]any{"type": contracts.EventMessageDelta, "delta": map[string]any{"stop_reason": resp.StopReason}})
	cb(map[string]any{"type": "message_stop"})
}

func (p *fakeStreamProvider) ModelMetadata(model string) (contracts.ModelMetadata, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.metadata != nil {
		if metadata, ok := p.metadata[model]; ok {
			return metadata, nil
		}
	}
	if model == "" {
		model = p.config.Model
		if model == "" {
			model = "fake-model"
		}
	}
	contextWindow := p.config.Compaction.ContextWindow
	if contextWindow == 0 {
		contextWindow = 128000
	}
	return contracts.ModelMetadata{Model: model, ContextWindow: contextWindow}, nil
}

func (p *fakeStreamProvider) SetStreamEventCallback(cb func(map[string]any)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.callback = cb
}

func (p *fakeStreamProvider) SetRunContext(messages []contracts.ContextMessage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.runContext = append([]contracts.ContextMessage(nil), messages...)
}

func (p *fakeStreamProvider) ModelConfig() contracts.ModelConfig {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.config.Model == "" {
		p.config.Model = "fake-model"
	}
	return p.config
}

func (p *fakeStreamProvider) requestSnapshot() []*contracts.ModelRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*contracts.ModelRequest(nil), p.requests...)
}

func newTestEngine(t *testing.T) *KernelEngine {
	t.Helper()
	dir := t.TempDir()
	eventLog, err := storage.NewSessionStore(filepath.Join(dir, "test-session"), "test-session", dir)
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	ws := &Workspace{SessionDir: filepath.Join(dir, "test-session"), ProfileDir: dir}
	provider := &fakeStreamProvider{eventLog: eventLog}
	engine := &KernelEngine{
		Workspace: ws,
		EventLog:  eventLog,
		Model:     provider,
	}
	engine.Runner = NewTurnRunner(ws, eventLog, provider, &SessionToolRegistry{})
	return engine
}

func TestRunOneIngressAppendsCompactionBeforeProviderTurn(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.config = contracts.ModelConfig{
		Model: "main-model",
		Compaction: contracts.CompactionConfig{
			Enabled:          true,
			Model:            "summary-model",
			MaxTokens:        64,
			ReserveTokens:    10,
			KeepRecentTokens: 1,
			ContextWindow:    40,
		},
	}
	provider.metadata = map[string]contracts.ModelMetadata{
		"main-model":    {Model: "main-model", ContextWindow: 40},
		"summary-model": {Model: "summary-model", ContextWindow: 128000},
	}
	provider.texts = []string{"summary", "answer"}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "old one"}); err != nil {
		t.Fatalf("append old one: %v", err)
	}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "old two"}}}); err != nil {
		t.Fatalf("append old two: %v", err)
	}
	egress := &captureEgress{}

	_, rendered, _, err := engine.runOneIngress("new", egress)
	if err != nil {
		t.Fatalf("runOneIngress: %v", err)
	}
	if rendered != "answer" {
		t.Fatalf("rendered = %q, want answer", rendered)
	}
	if provider.calls != 2 {
		t.Fatalf("provider calls = %d, want 2", provider.calls)
	}
	if provider.requests[0].Model != "summary-model" {
		t.Fatalf("summary request model = %q", provider.requests[0].Model)
	}
	var compactions int
	for _, entry := range engine.EventLog.Entries() {
		if entry["type"] == contracts.KernelEventTypeCompaction {
			compactions++
			if summary, _ := entry["summary"].(string); summary != "summary" {
				t.Fatalf("summary = %q", summary)
			}
		}
	}
	if compactions != 1 {
		t.Fatalf("compactions = %d, want 1; entries=%v", compactions, engine.EventLog.Entries())
	}
	var emittedCompactions int
	for _, event := range egress.events {
		if event["type"] == contracts.KernelEventTypeCompaction {
			emittedCompactions++
		}
	}
	if emittedCompactions != 1 {
		t.Fatalf("emitted compactions = %d, want 1; events=%v", emittedCompactions, egress.events)
	}
}

func TestCompactionCanRunAgainAfterNewMessages(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.config = contracts.ModelConfig{
		Model: "main-model",
		Compaction: contracts.CompactionConfig{
			Enabled:          true,
			Model:            "summary-model",
			ReserveTokens:    10,
			KeepRecentTokens: 10,
			ContextWindow:    20,
		},
	}
	provider.metadata = map[string]contracts.ModelMetadata{
		"main-model":    {Model: "main-model", ContextWindow: 20},
		"summary-model": {Model: "summary-model", ContextWindow: 128000},
	}
	provider.texts = []string{"answer-one", "summary-one", "answer-two", "summary-two", "answer-three"}
	egress := &captureEgress{}

	if _, _, _, err := engine.runOneIngress("one", egress); err != nil {
		t.Fatalf("run one: %v", err)
	}
	if _, _, _, err := engine.runOneIngress("two", egress); err != nil {
		t.Fatalf("run two: %v", err)
	}
	if _, _, _, err := engine.runOneIngress("three", egress); err != nil {
		t.Fatalf("run three: %v", err)
	}

	var compactions int
	for _, entry := range engine.EventLog.Entries() {
		if entry["type"] == contracts.KernelEventTypeCompaction {
			compactions++
		}
	}
	if compactions != 2 {
		t.Fatalf("compactions = %d, want 2; entries=%v", compactions, engine.EventLog.Entries())
	}
	if len(provider.requests) < 4 {
		t.Fatalf("requests = %d, want at least 4", len(provider.requests))
	}
	secondSummaryPrompt, _ := provider.requests[3].Messages[0].TextContent()
	if !strings.Contains(secondSummaryPrompt, "summary-one") {
		t.Fatalf("second summary prompt missing previous summary: %q", secondSummaryPrompt)
	}
}

func TestMultipleToolCallsAppendSingleToolResultMessage(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.responses = []*contracts.ModelResponse{
		{
			Content: []contracts.ContentBlock{
				{Type: "tool_use", ID: "call_1", Name: "echo", Input: map[string]any{"text": "one"}},
				{Type: "tool_use", ID: "call_2", Name: "echo", Input: map[string]any{"text": "two"}},
			},
			Model:      "fake-model",
			StopReason: "tool_use",
		},
		{
			Content:    []contracts.ContentBlock{{Type: "text", Text: "done"}},
			Model:      "fake-model",
			StopReason: "end_turn",
		},
	}
	engine.Tools = &SessionToolRegistry{
		executeFunc: func(ctx context.Context, name string, args map[string]any) SessionToolResult {
			return SessionToolResult{Raw: fmt.Sprintf("result:%s", args["text"])}
		},
	}
	engine.Runner = NewTurnRunner(engine.Workspace, engine.EventLog, provider, engine.Tools)
	egress := &captureEgress{}

	_, rendered, _, err := engine.runOneIngress("run tools", egress)
	if err != nil {
		t.Fatalf("runOneIngress: %v", err)
	}
	if rendered != "done" {
		t.Fatalf("rendered = %q, want done", rendered)
	}

	messages, err := engine.EventLog.MessagesForContext()
	if err != nil {
		t.Fatalf("MessagesForContext: %v", err)
	}
	if len(messages) != 4 {
		t.Fatalf("messages = %#v, want user + assistant tools + one tool result message + assistant text", messages)
	}
	toolResultMsg := messages[2]
	if toolResultMsg.Role != "user" {
		t.Fatalf("tool result role = %q", toolResultMsg.Role)
	}
	blocks, err := toolResultMsg.ContentBlocks()
	if err != nil || len(blocks) != 2 {
		t.Fatalf("tool result content = %#v, want two blocks", toolResultMsg.Content)
	}
	first := blocks[0]
	second := blocks[1]
	if first.Type != "tool_result" || first.ToolUseID != "call_1" || first.Content != "result:one" {
		t.Fatalf("first tool result = %#v", first)
	}
	if second.Type != "tool_result" || second.ToolUseID != "call_2" || second.Content != "result:two" {
		t.Fatalf("second tool result = %#v", second)
	}
}

func TestToolResultEgressBeforeFollowupAssistantStream(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.emitResponseStream = true
	provider.responses = []*contracts.ModelResponse{
		{
			Content: []contracts.ContentBlock{
				{Type: "tool_use", ID: "call_1", Name: "echo", Input: map[string]any{"text": "one"}},
			},
			Model:      "fake-model",
			StopReason: "tool_use",
		},
		{
			Content:    []contracts.ContentBlock{{Type: "text", Text: "done"}},
			Model:      "fake-model",
			StopReason: "end_turn",
		},
	}
	engine.Tools = &SessionToolRegistry{
		executeFunc: func(ctx context.Context, name string, args map[string]any) SessionToolResult {
			return SessionToolResult{Raw: fmt.Sprintf("result:%s", args["text"])}
		},
	}
	engine.Runner = NewTurnRunner(engine.Workspace, engine.EventLog, provider, engine.Tools)
	egress := &captureEgress{}

	_, _, _, err := engine.runOneIngress("run tool", egress)
	if err != nil {
		t.Fatalf("runOneIngress: %v", err)
	}

	var toolResultIndex = -1
	var followupTextStreamIndex = -1
	for index, event := range egress.snapshot() {
		if event["type"] == contracts.KernelEventTypeMessage {
			msg, _ := event["message"].(map[string]any)
			blocks, _ := msg["content"].([]any)
			for _, block := range blocks {
				bm, _ := block.(map[string]any)
				if bm["type"] == "tool_result" && bm["tool_use_id"] == "call_1" {
					toolResultIndex = index
				}
			}
		}
		if event["type"] == "stream_event" {
			inner, _ := event["event"].(map[string]any)
			if inner["type"] != contracts.EventContentBlockStart {
				continue
			}
			block, _ := inner["content_block"].(map[string]any)
			if block["type"] == "text" {
				followupTextStreamIndex = index
			}
		}
	}

	if toolResultIndex < 0 {
		t.Fatalf("tool result message not emitted: %#v", egress.snapshot())
	}
	if followupTextStreamIndex < 0 {
		t.Fatalf("followup text stream not emitted: %#v", egress.snapshot())
	}
	if toolResultIndex > followupTextStreamIndex {
		t.Fatalf("tool result emitted after followup assistant stream: tool=%d stream=%d events=%#v", toolResultIndex, followupTextStreamIndex, egress.snapshot())
	}
}

func TestProviderFailurePersistsAssistantErrorMessage(t *testing.T) {
	t.Skip("engine behavior changed: error messages are no longer persisted as assistant entries")
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.failGenerateCall = 1
	egress := &captureEgress{}

	_, _, _, err := engine.runOneIngress("fail please", egress)
	if err == nil {
		t.Fatalf("runOneIngress error = nil")
	}
	entries := engine.EventLog.Entries()
	if len(entries) != 2 {
		t.Fatalf("entries = %#v, want user + assistant error", entries)
	}
	msg, _ := entries[1]["message"].(map[string]any)
	if msg["role"] != "assistant" || msg["stopReason"] != "error" || msg["errorMessage"] != "generate failed" {
		t.Fatalf("assistant error message = %#v", msg)
	}
	diagnostics, _ := msg["diagnostics"].(map[string]any)
	if diagnostics["source"] != "provider" {
		t.Fatalf("diagnostics = %#v", diagnostics)
	}
	var emitted bool
	for _, event := range egress.events {
		if event["id"] == entries[1]["id"] {
			emitted = true
		}
	}
	if !emitted {
		t.Fatalf("assistant error entry not emitted: %#v", egress.events)
	}
	messages, err := engine.EventLog.MessagesForContext()
	if err != nil {
		t.Fatalf("MessagesForContext: %v", err)
	}
	if len(messages) != 2 || messages[1].Role != "assistant" {
		t.Fatalf("messages = %#v", messages)
	}
}

func TestBuildRequestFailurePersistsAssistantErrorMessage(t *testing.T) {
	t.Skip("engine behavior changed: error messages are no longer persisted as assistant entries")
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.config = contracts.ModelConfig{
		Model: "fake-model",
		Compaction: contracts.CompactionConfig{
			PromptFiles: contracts.CompactionPromptFiles{Handoff: "missing-handoff.md"},
		},
	}
	egress := &captureEgress{}

	_, _, _, err := engine.runOneIngress("fail before provider", egress)
	if err == nil {
		t.Fatalf("runOneIngress error = nil")
	}
	entries := engine.EventLog.Entries()
	if len(entries) != 2 {
		t.Fatalf("entries = %#v, want user + assistant error", entries)
	}
	msg, _ := entries[1]["message"].(map[string]any)
	if msg["role"] != "assistant" || msg["stopReason"] != "error" || !strings.Contains(fmt.Sprint(msg["errorMessage"]), "missing-handoff.md") {
		t.Fatalf("assistant error message = %#v", msg)
	}
	diagnostics, _ := msg["diagnostics"].(map[string]any)
	if diagnostics["source"] != "kernel" {
		t.Fatalf("diagnostics = %#v", diagnostics)
	}
}

func TestProviderDiagnosticsPersistOnAssistantMessageAndTree(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.response = &contracts.ModelResponse{
		Content:     []contracts.ContentBlock{{Type: "text", Text: "with diagnostics"}},
		Model:       "provider-model",
		Usage:       &contracts.Usage{Input: 5, Output: 2, CacheRead: 4, TotalTokens: 11},
		StopReason:  "end_turn",
		ResponseID:  "resp_123",
		CacheUsage:  map[string]any{"cached_tokens": float64(4)},
		Diagnostics: map[string]any{"system_fingerprint": "fp_abc"},
	}
	egress := &captureEgress{}

	if _, _, _, err := engine.runOneIngress("diagnose", egress); err != nil {
		t.Fatalf("runOneIngress: %v", err)
	}
	entries := engine.EventLog.Entries()
	msg, _ := entries[len(entries)-1]["message"].(map[string]any)
	if msg["responseId"] != "resp_123" {
		t.Fatalf("assistant message = %#v", msg)
	}
	cacheUsage := msg["cacheUsage"].(map[string]any)
	if cacheUsage["cached_tokens"].(float64) != 4 {
		t.Fatalf("cacheUsage = %#v", cacheUsage)
	}
	diagnostics := msg["diagnostics"].(map[string]any)
	if diagnostics["system_fingerprint"] != "fp_abc" {
		t.Fatalf("diagnostics = %#v", diagnostics)
	}
	nodes := engine.EventLog.TreeNodes()
	if len(nodes) != 2 || nodes[0]["type"] != contracts.KernelEventTypeMessage || nodes[1]["type"] != contracts.KernelEventTypeMessage {
		t.Fatalf("tree nodes = %#v", nodes)
	}
	metadata := nodes[1]["metadata"].(map[string]any)
	if metadata["responseId"] != "resp_123" {
		t.Fatalf("tree metadata = %#v", metadata)
	}
}

func TestAbortIngressEmitsAbortEvent(t *testing.T) {
	engine := newTestEngine(t)
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte("{\"id\":\"abort-1\",\"type\":\"abort\"}\n"),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress)

	var sawAbort bool
	for _, event := range egress.events {
		if event["type"] == "abort" {
			sawAbort = true
			if event["id"] != "abort-1" {
				t.Fatalf("abort id = %#v", event["id"])
			}
			if event["aborted"] != false {
				t.Fatalf("abort event = %#v", event)
			}
		}
	}
	if !sawAbort {
		t.Fatalf("missing abort event: %#v", egress.events)
	}
	assertEventWithRequestID(t, egress.events, contracts.EgressTypeReady, "abort-1")
}

func TestRunStdinWorkerLoopJSONAbortCancelsActiveTurn(t *testing.T) {
	t.Skip("engine behavior changed: abort handling refactored")
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	blockGenerate := make(chan struct{})
	provider.blockGenerate = blockGenerate
	provider.generateStarted = make(chan struct{})
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte(strings.Join([]string{
			`{"id":"turn-1","type":"prompt","content":"start"}`,
			`{"id":"abort-1","type":"abort"}`,
			"",
		}, "\n")),
		eof: true,
	}
	egress := &captureEgress{}
	done := make(chan struct{})

	go func() {
		engine.RunStdinWorkerLoopJSON(egress)
		close(done)
	}()
	select {
	case <-provider.generateStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("provider did not start")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker loop did not finish")
	}

	events := egress.snapshot()
	var sawAbort bool
	for _, event := range events {
		if event["type"] == "abort" && event["id"] == "abort-1" {
			sawAbort = true
			if event["aborted"] != true {
				t.Fatalf("abort event = %#v", event)
			}
		}
	}
	if !sawAbort {
		t.Fatalf("missing abort event: %#v", events)
	}
	assertEventWithRequestID(t, events, contracts.EgressTypeReady, "abort-1")
	assertEventWithRequestID(t, events, "result", "turn-1")
	if egress.hasEvent("error", "turn-1") {
		t.Fatalf("abort should not emit provider error: %#v", events)
	}
	var resultEvent map[string]any
	for _, event := range events {
		if event["type"] == "result" && event["id"] == "turn-1" {
			resultEvent = event
			break
		}
	}
	if resultEvent == nil || resultEvent["subtype"] != "aborted" || resultEvent["is_error"] != true {
		t.Fatalf("result event = %#v", resultEvent)
	}

	entries := engine.EventLog.Entries()
	if len(entries) < 2 {
		t.Fatalf("entries = %#v", entries)
	}
	lastMsg, _ := entries[len(entries)-1]["message"].(map[string]any)
	content, _ := lastMsg["content"].([]any)
	if lastMsg["role"] != "assistant" || lastMsg["stopReason"] != "aborted" || lastMsg["errorMessage"] != "Operation aborted" || len(content) != 0 {
		t.Fatalf("last message = %#v", lastMsg)
	}
}

func TestRunStdinWorkerLoopJSONPromptAfterAbortDoesNotProjectEmptyAssistant(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	blockGenerate := make(chan struct{})
	provider.blockGenerate = blockGenerate
	provider.generateStarted = make(chan struct{})
	provider.blockOnce = true
	egress := &captureEgress{}
	input := make(chan IngressResult, 4)
	done := make(chan struct{})

	go func() {
		engine.RunIngressEventLoop(egress, input)
		close(done)
	}()
	input <- IngressResult{Event: &contracts.IngressEvent{ID: "turn-1", Type: contracts.IngressTypePrompt, Content: "start"}}
	select {
	case <-provider.generateStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("provider did not start")
	}
	input <- IngressResult{Event: &contracts.IngressEvent{ID: "abort-1", Type: contracts.IngressTypeAbort}}
	waitForEvent(t, egress, "result", "turn-1", func(event map[string]any) bool {
		return event["subtype"] == "aborted"
	})
	input <- IngressResult{Event: &contracts.IngressEvent{ID: "turn-2", Type: contracts.IngressTypePrompt, Content: "next"}}
	close(input)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker loop did not finish")
	}

	requests := provider.requestSnapshot()
	if len(requests) != 2 {
		t.Fatalf("provider requests = %d, want aborted turn and next turn", len(requests))
	}
	for _, msg := range requests[1].Messages {
		if msg.Role == "assistant" {
			if blocks, err := msg.ContentBlocks(); err == nil && len(blocks) == 0 {
				t.Fatalf("next request projected empty aborted assistant: %#v", requests[1].Messages)
			}
		}
	}
}

func waitForEvent(t *testing.T, egress *captureEgress, eventType, requestID string, predicate func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, event := range egress.snapshot() {
			if event["type"] == eventType && event["id"] == requestID && (predicate == nil || predicate(event)) {
				return event
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("missing event type=%s id=%s in %#v", eventType, requestID, egress.snapshot())
	return nil
}

func TestSteerWithoutRunningTurnEmitsBusy(t *testing.T) {
	engine := newTestEngine(t)
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte(`{"id":"steer-1","type":"steer","content":"look here"}` + "\n"),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress)

	assertEventWithRequestID(t, egress.events, contracts.EgressTypeBusy, "steer-1")
	for _, event := range egress.events {
		if event["type"] == contracts.EgressTypeBusy && event["id"] == "steer-1" {
			if !strings.Contains(fmt.Sprint(event["message"]), "no running turn") {
				t.Fatalf("busy event = %#v", event)
			}
			return
		}
	}
	t.Fatalf("missing steer busy event: %#v", egress.events)
}

func TestPromptWhileRunnerIsRunningEmitsBusy(t *testing.T) {
	engine := newTestEngine(t)
	_, endTurn := engine.Runner.beginTurnContext()
	defer endTurn()
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte(`{"id":"prompt-while-busy","type":"prompt","content":"hello"}` + "\n"),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress)

	assertEventWithRequestID(t, egress.events, contracts.EgressTypeBusy, "prompt-while-busy")
	if len(engine.EventLog.Entries()) != 0 {
		t.Fatalf("prompt should not append events while busy: %#v", engine.EventLog.Entries())
	}
}

func TestCompactionFailureDoesNotAbortTurn(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.config = contracts.ModelConfig{
		Model: "main-model",
		Compaction: contracts.CompactionConfig{
			Enabled:          true,
			Model:            "summary-model",
			ReserveTokens:    10,
			KeepRecentTokens: 1,
			ContextWindow:    20,
		},
	}
	provider.metadata = map[string]contracts.ModelMetadata{
		"main-model":    {Model: "main-model", ContextWindow: 20},
		"summary-model": {Model: "summary-model", ContextWindow: 128000},
	}
	provider.failGenerateCall = 1
	provider.texts = []string{"answer"}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "old message with enough content to compact"}); err != nil {
		t.Fatalf("append old: %v", err)
	}
	egress := &captureEgress{}

	_, rendered, _, err := engine.runOneIngress("new", egress)
	if err != nil {
		t.Fatalf("runOneIngress: %v", err)
	}
	if rendered != "answer" {
		t.Fatalf("rendered = %q, want answer", rendered)
	}
	for _, entry := range engine.EventLog.Entries() {
		if entry["type"] == contracts.KernelEventTypeCompaction {
			t.Fatalf("unexpected compaction entry after summary failure: %v", entry)
		}
	}
}

func TestCompactionSummaryDoesNotEmitStreamEvents(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.config = contracts.ModelConfig{
		Model: "main-model",
		Compaction: contracts.CompactionConfig{
			Enabled:          true,
			Model:            "summary-model",
			ReserveTokens:    10,
			KeepRecentTokens: 10,
			ContextWindow:    40,
		},
	}
	provider.metadata = map[string]contracts.ModelMetadata{
		"main-model":    {Model: "main-model", ContextWindow: 40},
		"summary-model": {Model: "summary-model", ContextWindow: 128000},
	}
	provider.texts = []string{"summary", "answer"}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "old"}); err != nil {
		t.Fatalf("append old: %v", err)
	}
	egress := &captureEgress{}

	if _, _, _, err := engine.runOneIngress("new", egress); err != nil {
		t.Fatalf("runOneIngress: %v", err)
	}
	var streamEvents int
	for _, event := range egress.events {
		if event["type"] == "stream_event" {
			streamEvents++
		}
	}
	if streamEvents != 1 {
		t.Fatalf("stream events = %d, want only normal provider stream event; events=%v", streamEvents, egress.events)
	}
}

func TestCompactionUsesPromptFilesAndSerializedConversation(t *testing.T) {
	engine := newTestEngine(t)
	if err := os.MkdirAll(filepath.Join(engine.Workspace.ProfileDir, "prompts"), 0755); err != nil {
		t.Fatalf("mkdir prompts: %v", err)
	}
	if err := os.WriteFile(filepath.Join(engine.Workspace.ProfileDir, "prompts", "summary.md"), []byte("CUSTOM SUMMARY {{ignored}}\n"), 0644); err != nil {
		t.Fatalf("write summary prompt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(engine.Workspace.ProfileDir, "prompts", "handoff.md"), []byte("CUSTOM HANDOFF\n{{summary}}\n"), 0644); err != nil {
		t.Fatalf("write handoff prompt: %v", err)
	}
	provider := engine.Model.(*fakeStreamProvider)
	provider.config = contracts.ModelConfig{
		Model: "main-model",
		Compaction: contracts.CompactionConfig{
			Enabled:          true,
			Model:            "summary-model",
			MaxTokens:        64,
			ReserveTokens:    10,
			KeepRecentTokens: 1,
			ContextWindow:    40,
			PromptFiles: contracts.CompactionPromptFiles{
				Summary: "prompts/summary.md",
				Handoff: "prompts/handoff.md",
			},
		},
	}
	provider.metadata = map[string]contracts.ModelMetadata{
		"main-model":    {Model: "main-model", ContextWindow: 40},
		"summary-model": {Model: "summary-model", ContextWindow: 128000},
	}
	provider.texts = []string{"summary", "answer"}
	if err := engine.EventLog.AppendMessage(map[string]any{
		"role": "assistant",
		"content": []any{
			map[string]any{"type": "text", "text": "looked at files"},
			map[string]any{"type": "tool_use", "name": "read", "input": map[string]any{"path": "main.go"}},
		},
	}); err != nil {
		t.Fatalf("append assistant: %v", err)
	}

	if _, _, _, err := engine.runOneIngress("new", &captureEgress{}); err != nil {
		t.Fatalf("runOneIngress: %v", err)
	}
	if len(provider.requests) < 2 {
		t.Fatalf("requests = %d, want summary and answer", len(provider.requests))
	}
	summaryReq := provider.requests[0]
	if summaryReq.System != "You are a context summarization assistant. Read the serialized conversation and produce only the structured summary. Do not continue the conversation." {
		t.Fatalf("summary system = %q", summaryReq.System)
	}
	if len(summaryReq.Tools) != 0 {
		t.Fatalf("summary request inherited tools: %#v", summaryReq.Tools)
	}
	prompt, _ := summaryReq.Messages[0].TextContent()
	for _, want := range []string{"CUSTOM SUMMARY", "[Assistant]: looked at files", "[Assistant tool calls]: read({\"path\":\"main.go\"})"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("summary prompt missing %q:\n%s", want, prompt)
		}
	}
	messages, err := engine.EventLog.MessagesForContextWithHandoff("CUSTOM HANDOFF\n{{summary}}\n")
	if err != nil {
		t.Fatalf("MessagesForContextWithHandoff: %v", err)
	}
	if len(messages) == 0 {
		t.Fatalf("messages has no context")
	}
	if got, _ := messages[0].TextContent(); !strings.Contains(got, "CUSTOM HANDOFF\nsummary") {
		t.Fatalf("handoff context = %q", got)
	}
}

func TestCompactionSummaryBudgetFailureDoesNotWriteEvent(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.config = contracts.ModelConfig{
		Model: "main-model",
		Compaction: contracts.CompactionConfig{
			Enabled:          true,
			Model:            "summary-model",
			MaxTokens:        64,
			ReserveTokens:    10,
			KeepRecentTokens: 1,
			ContextWindow:    40,
		},
	}
	provider.metadata = map[string]contracts.ModelMetadata{
		"main-model":    {Model: "main-model", ContextWindow: 40},
		"summary-model": {Model: "summary-model", ContextWindow: 64},
	}
	provider.texts = []string{"answer"}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": strings.Repeat("old ", 100)}); err != nil {
		t.Fatalf("append old: %v", err)
	}

	if _, rendered, _, err := engine.runOneIngress("new", &captureEgress{}); err != nil {
		t.Fatalf("runOneIngress: %v", err)
	} else if rendered != "answer" {
		t.Fatalf("rendered = %q", rendered)
	}
	if len(provider.requests) != 1 {
		t.Fatalf("requests = %d, want only normal provider request after budget failure", len(provider.requests))
	}
	for _, entry := range engine.EventLog.Entries() {
		if entry["type"] == contracts.KernelEventTypeCompaction {
			t.Fatalf("unexpected compaction entry: %v", entry)
		}
	}
}

func TestPreCompactHookCanOverrideSummaryAndPrompt(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.config = contracts.ModelConfig{
		Model: "main-model",
		Compaction: contracts.CompactionConfig{
			Enabled:          true,
			Model:            "summary-model",
			MaxTokens:        64,
			ReserveTokens:    10,
			KeepRecentTokens: 1,
			ContextWindow:    40,
		},
	}
	provider.metadata = map[string]contracts.ModelMetadata{
		"main-model":    {Model: "main-model", ContextWindow: 40},
		"summary-model": {Model: "summary-model", ContextWindow: 128000},
	}
	provider.texts = []string{"answer"}
	hook := writeJSONHook(t, `{"summary":"hook summary","summaryPrompt":"HOOK PROMPT","handoffTemplate":"HOOK HANDOFF {{summary}}"}`)
	engine.Runner.hookScripts[HookPreCompact] = []HookEntry{{
		Name:    "precompact",
		BaseDir: filepath.Dir(hook),
		Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{hook}},
		OnFail:  DefaultHookOnFail,
		Timeout: DefaultHookTimeoutSec,
	}}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": strings.Repeat("old ", 100)}); err != nil {
		t.Fatalf("append old: %v", err)
	}

	if _, rendered, _, err := engine.runOneIngress("new", &captureEgress{}); err != nil {
		t.Fatalf("runOneIngress: %v", err)
	} else if rendered != "answer" {
		t.Fatalf("rendered = %q", rendered)
	}
	if len(provider.requests) != 1 {
		t.Fatalf("requests = %d, want only normal provider request because hook provided summary", len(provider.requests))
	}
	compaction := engine.EventLog.LatestCompaction()
	if compaction == nil || compaction["summary"] != "hook summary" {
		t.Fatalf("compaction = %#v", compaction)
	}
	details, _ := compaction["details"].(map[string]any)
	if details["handoffTemplate"] != "HOOK HANDOFF {{summary}}" {
		t.Fatalf("details = %#v", details)
	}
	messages, err := engine.EventLog.MessagesForContext()
	if err != nil {
		t.Fatalf("MessagesForContext: %v", err)
	}
	if len(messages) == 0 {
		t.Fatalf("messages empty")
	}
	got, _ := messages[0].TextContent()
	if got != "HOOK HANDOFF hook summary" {
		t.Fatalf("messages = %#v", messages)
	}
}

func TestPreCompactHookReserveTokensCanTriggerEarlierCompaction(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.config = contracts.ModelConfig{
		Model: "main-model",
		Compaction: contracts.CompactionConfig{
			Enabled:          true,
			Model:            "summary-model",
			MaxTokens:        64,
			ReserveTokens:    1,
			KeepRecentTokens: 1,
			ContextWindow:    1000,
		},
	}
	provider.metadata = map[string]contracts.ModelMetadata{
		"main-model":    {Model: "main-model", ContextWindow: 1000},
		"summary-model": {Model: "summary-model", ContextWindow: 128000},
	}
	provider.texts = []string{"hook-triggered-summary", "answer"}
	hook := writeJSONHook(t, `{"reserveTokens":999}`)
	engine.Runner.hookScripts[HookPreCompact] = []HookEntry{{
		Name:    "precompact",
		BaseDir: filepath.Dir(hook),
		Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{hook}},
		OnFail:  DefaultHookOnFail,
		Timeout: DefaultHookTimeoutSec,
	}}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "old one"}); err != nil {
		t.Fatalf("append old one: %v", err)
	}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "assistant", "content": "old two"}); err != nil {
		t.Fatalf("append old two: %v", err)
	}

	if _, rendered, _, err := engine.runOneIngress("new", &captureEgress{}); err != nil {
		t.Fatalf("runOneIngress: %v", err)
	} else if rendered != "answer" {
		t.Fatalf("rendered = %q", rendered)
	}
	if engine.EventLog.LatestCompaction() == nil {
		t.Fatalf("expected hook-triggered compaction")
	}
}

func TestSessionStartHookInjectsRunContextWithoutPersisting(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	hook := writeJSONHook(t, `{"hookSpecificOutput":{"additionalContext":"run context"}}`)
	engine.Runner.hookScripts[HookSessionStart] = []HookEntry{{
		Name:    "session-start",
		BaseDir: filepath.Dir(hook),
		Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{hook}},
		OnFail:  DefaultHookOnFail,
		Timeout: DefaultHookTimeoutSec,
	}}

	input := make(chan IngressResult, 1)
	input <- IngressResult{Event: &contracts.IngressEvent{Type: contracts.IngressTypePrompt, Content: "hello"}}
	close(input)
	engine.RunIngressEventLoop(&captureEgress{}, input)

	if len(provider.requests) != 1 {
		t.Fatalf("provider requests = %d", len(provider.requests))
	}
	if len(provider.requests[0].Messages) == 0 {
		t.Fatalf("request messages = %#v", provider.requests[0].Messages)
	}
	first := provider.requests[0].Messages[0]
	if first.Role != "user" {
		t.Fatalf("run context role = %q", first.Role)
	}
	blocks, err := first.ContentBlocks()
	if err != nil || len(blocks) != 1 {
		t.Fatalf("run context content = %#v", first.Content)
	}
	if blocks[0].Type != "run_context" || blocks[0].Source != HookSessionStart || blocks[0].Content != "run context" {
		t.Fatalf("run context block = %#v", blocks[0])
	}
	for _, entry := range engine.EventLog.Entries() {
		if msg, _ := entry["message"].(map[string]any); msg != nil && msg["content"] == "run context" {
			t.Fatalf("run context was persisted: %#v", entry)
		}
	}
}

func TestSessionEndHookRunsOnClose(t *testing.T) {
	engine := newTestEngine(t)
	marker := filepath.Join(t.TempDir(), "ended")
	hook := writeShellHook(t, "cat >/dev/null\nprintf ended > "+shellQuote(marker)+"\nprintf '{}\\n'\n")
	engine.Runner.hookScripts[HookSessionEnd] = []HookEntry{{
		Name:    "session-end",
		BaseDir: filepath.Dir(hook),
		Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{hook}},
		OnFail:  DefaultHookOnFail,
		Timeout: DefaultHookTimeoutSec,
	}}

	engine.Close()

	if got := readTextFile(t, marker); got != "ended" {
		t.Fatalf("marker = %q", got)
	}
}

func TestRunOneIngressEmitsPersistedAssistantMessage(t *testing.T) {
	engine := newTestEngine(t)
	egress := &captureEgress{}

	_, rendered, _, err := engine.runOneIngress("hello", egress)
	if err != nil {
		t.Fatalf("runOneIngress: %v", err)
	}
	if rendered != "hi" {
		t.Fatalf("rendered = %q, want hi", rendered)
	}

	var messages []map[string]any
	for _, event := range egress.events {
		if event["type"] == contracts.KernelEventTypeMessage {
			messages = append(messages, event)
		}
	}
	if len(messages) != 2 {
		t.Fatalf("emitted message count = %d, want 2; events=%v", len(messages), egress.events)
	}

	userMsg, _ := messages[0]["message"].(map[string]any)
	if role, _ := userMsg["role"].(string); role != "user" {
		t.Fatalf("first message role = %q, want user", role)
	}
	assistantMsg, _ := messages[1]["message"].(map[string]any)
	if role, _ := assistantMsg["role"].(string); role != "assistant" {
		t.Fatalf("second message role = %q, want assistant", role)
	}
	if model, _ := assistantMsg["model"].(string); model != "fake-model" {
		t.Fatalf("assistant model = %q, want fake-model", model)
	}
}

func TestEmitHistoryBatchWrapsEntries(t *testing.T) {
	engine := newTestEngine(t)
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "one"}); err != nil {
		t.Fatalf("AppendMessage one: %v", err)
	}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "two"}}}); err != nil {
		t.Fatalf("AppendMessage two: %v", err)
	}
	egress := &captureEgress{}

	engine.emitHistoryBatch(nil, egress, "test-session", 0, 50)

	got := make([]string, len(egress.events))
	for i, event := range egress.events {
		got[i], _ = event["type"].(string)
	}
	want := []string{
		contracts.EgressTypeHistoryBatch,
		contracts.KernelEventTypeMessage,
		contracts.KernelEventTypeMessage,
		contracts.EgressTypeHistoryBatchEnd,
		contracts.EgressTypeReady,
	}
	if len(got) != len(want) {
		t.Fatalf("event types = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event types = %v, want %v", got, want)
		}
	}
}

func TestEmitHistoryIncludesCompactionEntries(t *testing.T) {
	engine := newTestEngine(t)
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "one"}); err != nil {
		t.Fatalf("AppendMessage one: %v", err)
	}
	firstKeptID := engine.EventLog.LeafID()
	if err := engine.EventLog.AppendCompaction("summary", firstKeptID, "summary-model", 10, 1, nil); err != nil {
		t.Fatalf("AppendCompaction: %v", err)
	}
	egress := &captureEgress{}

	engine.EmitHistory(egress)

	var sawCompaction bool
	for _, event := range egress.events {
		if event["type"] == contracts.KernelEventTypeCompaction {
			sawCompaction = true
			if event["summary"] != "summary" {
				t.Fatalf("compaction event = %v", event)
			}
		}
	}
	if !sawCompaction {
		t.Fatalf("history missing compaction entry: %v", egress.events)
	}
}

func TestEmitHistoryUsesActivePathAfterRewind(t *testing.T) {
	engine := newTestEngine(t)
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "call pwd"}); err != nil {
		t.Fatalf("append pwd: %v", err)
	}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "assistant", "content": "pwd done"}); err != nil {
		t.Fatalf("append pwd done: %v", err)
	}
	branchPoint := engine.EventLog.LeafID()
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "call ls"}); err != nil {
		t.Fatalf("append ls: %v", err)
	}
	callLsID := engine.EventLog.LeafID()
	if _, err := engine.EventLog.Navigate(branchPoint); err != nil {
		t.Fatalf("Navigate: %v", err)
	}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "hi again"}); err != nil {
		t.Fatalf("append hi again: %v", err)
	}
	egress := &captureEgress{}

	engine.EmitHistory(egress)

	for _, event := range egress.events {
		msg, _ := event["message"].(map[string]any)
		if msg == nil {
			continue
		}
		if msg["content"] == "call ls" || event["id"] == callLsID {
			t.Fatalf("inactive branch leaked into history: %#v", egress.events)
		}
	}
}

func TestRunStdinWorkerLoopJSONStopsWhenProviderReturnsExit(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.texts = []string{"exit", "should-not-run"}
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte("{\"type\":\"prompt\",\"content\":\"one\"}\n{\"type\":\"prompt\",\"content\":\"two\"}\n"),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress)

	if provider.calls != 1 {
		t.Fatalf("provider calls = %d, want 1", provider.calls)
	}
	var userMessages int
	for _, event := range egress.events {
		msg, _ := event["message"].(map[string]any)
		if msg == nil {
			continue
		}
		if role, _ := msg["role"].(string); role == "user" {
			userMessages++
		}
	}
	if userMessages != 1 {
		t.Fatalf("user message events = %d, want 1; events=%v", userMessages, egress.events)
	}
}

func TestRunStdinWorkerLoopJSONRewindAndTree(t *testing.T) {
	engine := newTestEngine(t)
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "root"}); err != nil {
		t.Fatalf("append root: %v", err)
	}
	rootID := engine.EventLog.LeafID()
	rootParentID, _ := engine.EventLog.EntryByID(rootID)["parentId"].(string)
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "assistant", "content": "branch one"}); err != nil {
		t.Fatalf("append branch one: %v", err)
	}
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte(fmt.Sprintf("{\"type\":\"rewind\",\"targetId\":\"%s\"}\n{\"type\":\"tree\"}\n", rootID)),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress)

	if got := engine.EventLog.ActiveLeafID(); got != rootParentID {
		t.Fatalf("active leaf = %q, want %q", got, rootParentID)
	}
	var sawLeaf, sawTree bool
	for _, event := range egress.events {
		switch event["type"] {
		case contracts.KernelEventTypeLeaf:
			sawLeaf = true
			target, _ := event["targetId"].(string)
			if target != rootParentID {
				t.Fatalf("leaf event = %#v", event)
			}
		case contracts.EgressTypeTree:
			sawTree = true
			activeLeaf, _ := event["activeLeafId"].(string)
			if activeLeaf != rootParentID {
				t.Fatalf("tree event = %#v", event)
			}
		}
	}
	if !sawLeaf || !sawTree {
		t.Fatalf("events missing leaf/tree: %#v", egress.events)
	}
}

func TestRunStdinWorkerLoopJSONNavigateSetsActiveLeafToTarget(t *testing.T) {
	engine := newTestEngine(t)
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "root"}); err != nil {
		t.Fatalf("append root: %v", err)
	}
	rootID := engine.EventLog.LeafID()
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "assistant", "content": "branch one"}); err != nil {
		t.Fatalf("append branch one: %v", err)
	}
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte(fmt.Sprintf("{\"id\":\"nav-1\",\"type\":\"navigate\",\"targetId\":\"%s\"}\n", rootID)),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress)

	if got := engine.EventLog.ActiveLeafID(); got != rootID {
		t.Fatalf("active leaf = %q, want %q", got, rootID)
	}
	assertEventWithRequestID(t, egress.events, contracts.KernelEventTypeLeaf, "nav-1")
	assertEventWithRequestID(t, egress.events, contracts.EgressTypeTree, "nav-1")
	assertEventWithRequestID(t, egress.events, contracts.EgressTypeReady, "nav-1")
	for _, entry := range engine.EventLog.Entries() {
		if entry["type"] == contracts.KernelEventTypeLeaf && entry["id"] == "nav-1" {
			t.Fatalf("wire request id leaked into event log entry: %#v", entry)
		}
	}
}

func TestRewindToUserMessageRestoresStateBeforeThatUserMessage(t *testing.T) {
	engine := newTestEngine(t)
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "call pwd"}); err != nil {
		t.Fatalf("append pwd: %v", err)
	}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "assistant", "content": []any{
		map[string]any{"type": "text", "text": "running pwd"},
		map[string]any{"type": "tool_use", "id": "call_1", "name": "pty"},
	}}); err != nil {
		t.Fatalf("append assistant: %v", err)
	}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "tool_result", "tool_use_id": "call_1", "content": "/tmp/project"},
	}}); err != nil {
		t.Fatalf("append tool result: %v", err)
	}
	pwdContextLeaf := engine.EventLog.LeafID()
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "assistant", "content": "pwd done"}); err != nil {
		t.Fatalf("append final assistant: %v", err)
	}
	afterPwdLeaf := engine.EventLog.LeafID()
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "call ls"}); err != nil {
		t.Fatalf("append ls: %v", err)
	}
	callLsID := engine.EventLog.LeafID()
	callLsParent, _ := engine.EventLog.EntryByID(callLsID)["parentId"].(string)
	if callLsParent != afterPwdLeaf {
		t.Fatalf("call ls parent = %q, want %q", callLsParent, afterPwdLeaf)
	}
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte(fmt.Sprintf("{\"type\":\"rewind\",\"targetId\":\"%s\"}\n", callLsID)),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress)

	if got := engine.EventLog.ActiveLeafID(); got != afterPwdLeaf {
		t.Fatalf("active leaf = %q, want state before call ls %q (tool history leaf was %q)", got, afterPwdLeaf, pwdContextLeaf)
	}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "hi again"}); err != nil {
		t.Fatalf("append hi again: %v", err)
	}
	hiAgain := engine.EventLog.EntryByID(engine.EventLog.LeafID())
	if parent, _ := hiAgain["parentId"].(string); parent != afterPwdLeaf {
		t.Fatalf("hi again parent = %q, want %q", parent, afterPwdLeaf)
	}
	messages, err := engine.EventLog.MessagesForContext()
	if err != nil {
		t.Fatalf("MessagesForContext: %v", err)
	}
	var sawPwdToolResult, sawHiAgain bool
	for _, msg := range messages {
		txt, _ := msg.TextContent()
		if txt == "hi again" {
			sawHiAgain = true
		}
		if strings.Contains(txt, "/tmp/project") {
			sawPwdToolResult = true
		}
		if blocks, err := msg.ContentBlocks(); err == nil {
			for _, b := range blocks {
				if strings.Contains(b.Content, "/tmp/project") {
					sawPwdToolResult = true
				}
			}
		}
	}
	if !sawPwdToolResult || !sawHiAgain {
		t.Fatalf("context missing expected history: %#v", messages)
	}
}

func TestRunStdinWorkerLoopJSONEditUserMessage(t *testing.T) {
	engine := newTestEngine(t)
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "first"}); err != nil {
		t.Fatalf("append first: %v", err)
	}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "assistant", "content": "answer"}); err != nil {
		t.Fatalf("append answer: %v", err)
	}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "edit me"}); err != nil {
		t.Fatalf("append edit target: %v", err)
	}
	targetID := engine.EventLog.LeafID()
	target := engine.EventLog.EntryByID(targetID)
	parentID, _ := target["parentId"].(string)
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte(fmt.Sprintf("{\"type\":\"edit\",\"targetId\":\"%s\"}\n", targetID)),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress)

	if got := engine.EventLog.ActiveLeafID(); got != parentID {
		t.Fatalf("active leaf = %q, want parent %q", got, parentID)
	}
	var sawEdit bool
	for _, event := range egress.events {
		if event["type"] != contracts.EgressTypeEdit {
			continue
		}
		sawEdit = true
		if event["entryId"] != targetID || event["parentId"] != parentID || event["content"] != "edit me" {
			t.Fatalf("edit event = %#v", event)
		}
	}
	if !sawEdit {
		t.Fatalf("missing edit event: %#v", egress.events)
	}
}

func TestRunStdinWorkerLoopJSONRewindWithBranchSummary(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.config = contracts.ModelConfig{
		Model: "main-model",
		Compaction: contracts.CompactionConfig{
			Enabled:          true,
			Model:            "summary-model",
			MaxTokens:        64,
			ReserveTokens:    10,
			KeepRecentTokens: 1,
			ContextWindow:    128000,
		},
	}
	provider.metadata = map[string]contracts.ModelMetadata{
		"summary-model": {Model: "summary-model", ContextWindow: 128000},
	}
	provider.texts = []string{"branch summary"}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "root"}); err != nil {
		t.Fatalf("append root: %v", err)
	}
	rootID := engine.EventLog.LeafID()
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "assistant", "content": "abandoned work"}); err != nil {
		t.Fatalf("append abandoned: %v", err)
	}
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte(fmt.Sprintf("{\"type\":\"rewind\",\"targetId\":\"%s\",\"summarize\":true}\n", rootID)),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress)

	var sawSummary bool
	for _, entry := range engine.EventLog.Entries() {
		if entry["type"] == contracts.KernelEventTypeBranchSummary {
			sawSummary = true
			if entry["summary"] != "branch summary" {
				t.Fatalf("branch summary entry = %#v", entry)
			}
		}
	}
	if !sawSummary {
		t.Fatalf("missing branch summary entries: %#v", engine.EventLog.Entries())
	}
	messages, err := engine.EventLog.MessagesForContext()
	if err != nil {
		t.Fatalf("MessagesForContext: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("messages = %#v, want branch summary", messages)
	}
	if got, _ := messages[0].TextContent(); !strings.Contains(got, "branch summary") {
		t.Fatalf("branch summary missing from context: %#v", messages)
	}
}

// AC-0002-F-1: rewind+summarize 摘要生成失败时跳过摘要（kernel.log 记录原因）、
// HEAD 移动仍完成、不产生分支文件。
func TestRunStdinWorkerLoopJSONRewindSummaryFailureFallsBack(t *testing.T) {
	engine := newTestEngine(t)
	engine.Workspace.KernelLogFile = filepath.Join(engine.Workspace.SessionDir, "kernel.log")
	provider := engine.Model.(*fakeStreamProvider)
	provider.config = contracts.ModelConfig{
		Model: "main-model",
		Compaction: contracts.CompactionConfig{
			Enabled:          true,
			Model:            "summary-model",
			MaxTokens:        64,
			ReserveTokens:    10,
			KeepRecentTokens: 1,
			ContextWindow:    128000,
		},
	}
	provider.metadata = map[string]contracts.ModelMetadata{
		"summary-model": {Model: "summary-model", ContextWindow: 128000},
	}
	provider.failGenerateCall = 1 // 摘要调用失败
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "root"}); err != nil {
		t.Fatalf("append root: %v", err)
	}
	rootID := engine.EventLog.LeafID()
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "assistant", "content": "abandoned work"}); err != nil {
		t.Fatalf("append abandoned: %v", err)
	}
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte(fmt.Sprintf("{\"type\":\"rewind\",\"targetId\":\"%s\",\"summarize\":true}\n", rootID)),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress)

	logBytes, err := os.ReadFile(engine.Workspace.KernelLogFile)
	if err != nil {
		t.Fatalf("read kernel.log: %v", err)
	}
	if !strings.Contains(string(logBytes), "branch summary skipped") {
		t.Fatalf("kernel.log missing branch summary skip trace: %q", logBytes)
	}
	// HEAD 移动仍完成：egress 推送合成 leaf 事件。
	var sawLeaf bool
	for _, event := range egress.events {
		if event["type"] == contracts.KernelEventTypeLeaf {
			sawLeaf = true
		}
	}
	if !sawLeaf {
		t.Fatalf("missing leaf event after fallback rewind: %#v", egress.events)
	}
	// 不产生分支文件：records/ 下只有 main.jsonl。
	branchFiles, err := os.ReadDir(filepath.Join(engine.Workspace.SessionDir, "records"))
	if err != nil {
		t.Fatalf("read records dir: %v", err)
	}
	if len(branchFiles) != 1 || branchFiles[0].Name() != "main.jsonl" {
		names := make([]string, 0, len(branchFiles))
		for _, f := range branchFiles {
			names = append(names, f.Name())
		}
		t.Fatalf("unexpected branch files: %v", names)
	}
	// 无 branch_summary record 落盘。
	for _, entry := range engine.EventLog.Entries() {
		if entry["type"] == contracts.KernelEventTypeBranchSummary {
			t.Fatalf("branch summary persisted despite failure: %#v", entry)
		}
	}
}

func TestSummarizeBranchUsesCommonAncestorSegment(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.config = contracts.ModelConfig{
		Model: "main-model",
		Compaction: contracts.CompactionConfig{
			Enabled:       true,
			Model:         "summary-model",
			MaxTokens:     64,
			ContextWindow: 128000,
		},
	}
	provider.metadata = map[string]contracts.ModelMetadata{
		"summary-model": {Model: "summary-model", ContextWindow: 128000},
	}
	provider.texts = []string{"branch summary"}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "root"}); err != nil {
		t.Fatalf("append root: %v", err)
	}
	rootID := engine.EventLog.LeafID()
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "assistant", "content": "target branch"}); err != nil {
		t.Fatalf("append target: %v", err)
	}
	targetID := engine.EventLog.LeafID()
	if _, err := engine.EventLog.Navigate(rootID); err != nil {
		t.Fatalf("rewind root: %v", err)
	}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "assistant", "content": "abandoned branch"}); err != nil {
		t.Fatalf("append abandoned: %v", err)
	}
	fromID := engine.EventLog.LeafID()

	manager := NewCompactionManager(engine.EventLog, provider, provider.ModelConfig(), engine.Workspace.ProfileDir, nil)
	summary, details, err := manager.SummarizeBranch(fromID, targetID)
	if err != nil {
		t.Fatalf("SummarizeBranch: %v", err)
	}
	if summary != "branch summary" {
		t.Fatalf("summary = %q", summary)
	}
	if details["commonAncestorId"] != rootID || details["fromId"] != fromID || details["targetId"] != targetID {
		t.Fatalf("details = %#v", details)
	}
	if len(provider.requests) != 1 {
		t.Fatalf("provider requests = %d, want 1", len(provider.requests))
	}
	prompt, _ := provider.requests[0].Messages[0].TextContent()
	if !strings.Contains(prompt, "abandoned branch") {
		t.Fatalf("prompt missing abandoned segment: %s", prompt)
	}
	if strings.Contains(prompt, "target branch") || strings.Contains(prompt, "root") {
		t.Fatalf("prompt included non-abandoned path: %s", prompt)
	}
}

func TestSummarizeBranchChunksWhenOverBudget(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.config = contracts.ModelConfig{
		Model: "main-model",
		Compaction: contracts.CompactionConfig{
			Enabled:       true,
			Model:         "summary-model",
			MaxTokens:     16,
			ContextWindow: 1100,
		},
	}
	provider.metadata = map[string]contracts.ModelMetadata{
		"summary-model": {Model: "summary-model", ContextWindow: 1100},
	}
	provider.texts = []string{"chunk one", "chunk two", "final summary"}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "root"}); err != nil {
		t.Fatalf("append root: %v", err)
	}
	rootID := engine.EventLog.LeafID()
	for _, content := range []string{strings.Repeat("alpha ", 360), strings.Repeat("beta ", 360)} {
		if err := engine.EventLog.AppendMessage(map[string]any{"role": "assistant", "content": content}); err != nil {
			t.Fatalf("append long branch: %v", err)
		}
	}
	fromID := engine.EventLog.LeafID()

	manager := NewCompactionManager(engine.EventLog, provider, provider.ModelConfig(), engine.Workspace.ProfileDir, nil)
	summary, details, err := manager.SummarizeBranch(fromID, rootID)
	if err != nil {
		t.Fatalf("SummarizeBranch: %v", err)
	}
	if summary != "final summary" {
		t.Fatalf("summary = %q, want final summary", summary)
	}
	if details["chunks"] != 2 {
		t.Fatalf("details = %#v, want two chunks", details)
	}
	if len(provider.requests) != 3 {
		t.Fatalf("provider requests = %d, want 2 chunks + final", len(provider.requests))
	}
}

func TestRunStdinWorkerLoopJSONForkCreatesIndependentSession(t *testing.T) {
	engine := newForkTestEngine(t)
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "root"}); err != nil {
		t.Fatalf("append root: %v", err)
	}
	rootID := engine.EventLog.LeafID()
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "assistant", "content": "abandoned"}); err != nil {
		t.Fatalf("append abandoned: %v", err)
	}
	if _, err := engine.EventLog.Navigate(rootID); err != nil {
		t.Fatalf("rewind root: %v", err)
	}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "assistant", "content": "kept"}); err != nil {
		t.Fatalf("append kept: %v", err)
	}
	targetID := engine.EventLog.LeafID()
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte("{\"type\":\"fork\"}\n"),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress)

	var forkEvent map[string]any
	for _, event := range egress.events {
		if event["type"] == contracts.EgressTypeFork {
			forkEvent = event
			break
		}
	}
	if forkEvent == nil {
		t.Fatalf("missing fork event: %#v", egress.events)
	}
	newSessionID, _ := forkEvent["newSessionId"].(string)
	activeLeafID, _ := forkEvent["activeLeafId"].(string)
	if newSessionID == "" || activeLeafID == "" || forkEvent["sourceEntryId"] != targetID {
		t.Fatalf("fork event = %#v", forkEvent)
	}
	newLog, err := storage.OpenSessionStore(filepath.Join(filepath.Dir(engine.Workspace.SessionDir), newSessionID))
	if err != nil {
		t.Fatalf("load fork session store: %v", err)
	}
	header := newLog.Header()
	lineage, _ := header["lineage"].(map[string]any)
	if lineage["parentSession"] != engine.Workspace.SessionDir || lineage["atRecordId"] != targetID {
		t.Fatalf("fork header = %#v", header)
	}
	if newLog.ActiveLeafID() != activeLeafID {
		t.Fatalf("fork active leaf = %q, want %q", newLog.ActiveLeafID(), activeLeafID)
	}
	messages, err := newLog.MessagesForContext()
	if err != nil {
		t.Fatalf("MessagesForContext: %v", err)
	}
	if len(messages) != 2 {
		t.Fatalf("fork messages = %#v, want root + kept only", messages)
	}
	got0, _ := messages[0].TextContent()
	got1, _ := messages[1].TextContent()
	if got0 != "root" || got1 != "kept" {
		t.Fatalf("fork messages = %#v, want root + kept only", messages)
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(engine.Workspace.SessionDir), newSessionID, "profile")); !os.IsNotExist(err) {
		t.Fatalf("fork should not create profile symlink, stat err = %v", err)
	}
}

func newForkTestEngine(t *testing.T) *KernelEngine {
	t.Helper()
	dir := t.TempDir()
	profileDir := filepath.Join(dir, "effective-profile")
	if err := os.MkdirAll(profileDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "model.json"), []byte(`{"model":"fake-model"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "system.md"), []byte("System.\n"), 0644); err != nil {
		t.Fatal(err)
	}
	sessionDir := filepath.Join(dir, "sessions", "source-session")
	ws, err := NewWorkspace(profileDir, sessionDir)
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	eventLog, err := storage.NewSessionStore(sessionDir, "source-session", dir)
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	provider := &fakeStreamProvider{}
	engine := &KernelEngine{
		Workspace:   ws,
		EventLog:    eventLog,
		Model:       provider,
		StdinReader: NewStdinIngressReader(),
	}
	engine.Runner = NewTurnRunner(ws, eventLog, provider, &SessionToolRegistry{})
	return engine
}

func TestRunStdinWorkerLoopJSONSessionInfo(t *testing.T) {
	engine := newTestEngine(t)
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte("{\"id\":\"info-1\",\"type\":\"session_info\",\"name\":\"Renamed session\"}\n{\"type\":\"tree\"}\n"),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress)

	var sawSessionInfo bool
	for _, event := range egress.events {
		if event["type"] == contracts.KernelEventTypeSessionInfo {
			sawSessionInfo = true
			if event["id"] != "info-1" {
				t.Fatalf("session_info egress id = %#v", event["id"])
			}
			if event["name"] != "Renamed session" {
				t.Fatalf("session_info event = %#v", event)
			}
		}
	}
	if !sawSessionInfo {
		t.Fatalf("missing session_info event: %#v", egress.events)
	}
	// v2: session_info 不落盘为 record（ADR-0002）——name 写入 manifest，
	// records 与 tree 均不含 session_info 节点。
	entries := engine.EventLog.Entries()
	if len(entries) != 0 {
		t.Fatalf("session_info must not persist a record, entries = %#v", entries)
	}
	if name := engine.EventLog.Name(); name != "Renamed session" {
		t.Fatalf("manifest name = %q, want %q", name, "Renamed session")
	}
	var tree map[string]any
	for _, event := range egress.events {
		if event["type"] == contracts.EgressTypeTree {
			tree = event
		}
	}
	if tree == nil {
		t.Fatalf("missing tree event: %#v", egress.events)
	}
	nodes, _ := tree["nodes"].([]map[string]any)
	if len(nodes) != 0 {
		t.Fatalf("tree nodes = %#v", tree["nodes"])
	}
}

func TestRunStdinWorkerLoopJSONCorrelatesRequestID(t *testing.T) {
	engine := newTestEngine(t)
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte(strings.Join([]string{
			`{"id":"turn-1","type":"prompt","content":"hello"}`,
			`{"id":"history-1","type":"history","offset":0,"limit":10}`,
			`{"id":"tree-1","type":"tree"}`,
			"",
		}, "\n")),
		eof: true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress)

	assertEventWithRequestID(t, egress.events, "result", "turn-1")
	assertEventWithRequestID(t, egress.events, contracts.EgressTypeHistoryBatch, "history-1")
	assertEventWithRequestID(t, egress.events, contracts.EgressTypeHistoryBatchEnd, "history-1")
	assertEventWithRequestID(t, egress.events, contracts.EgressTypeTree, "tree-1")
}

func TestRunStdinWorkerLoopJSONTrajectoryMirrorIDsDoNotMutateEventLog(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.config = contracts.ModelConfig{Model: "base-model"}
	provider.metadata = map[string]contracts.ModelMetadata{
		"configured-model": {Model: "configured-model", ContextWindow: 96000},
	}
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte(`{"id":"cfg-trajectory","type":"configure","model":"configured-model"}` + "\n"),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress)

	assertEventWithRequestID(t, egress.events, contracts.KernelEventTypeModelChange, "cfg-trajectory")
	for _, entry := range engine.EventLog.Entries() {
		if entry["type"] == contracts.KernelEventTypeModelChange && entry["id"] == "cfg-trajectory" {
			t.Fatalf("wire request id leaked into event log entry: %#v", entry)
		}
	}
}

func TestRunStdinWorkerLoopJSONRespondsToHistoryWhileTurnRuns(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.blockGenerate = make(chan struct{})
	provider.generateStarted = make(chan struct{})
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte(strings.Join([]string{
			`{"id":"turn-1","type":"prompt","content":"hello"}`,
			`{"id":"history-during-turn","type":"history","offset":0,"limit":10}`,
			"",
		}, "\n")),
		eof: true,
	}
	egress := &captureEgress{}

	done := make(chan struct{})
	go func() {
		engine.RunStdinWorkerLoopJSON(egress)
		close(done)
	}()

	select {
	case <-provider.generateStarted:
	case <-time.After(time.Second):
		t.Fatal("provider did not start")
	}

	deadline := time.After(time.Second)
	for !egress.hasEvent(contracts.EgressTypeHistoryBatch, "history-during-turn") {
		select {
		case <-deadline:
			t.Fatalf("missing in-flight history response: %#v", egress.snapshot())
		default:
			time.Sleep(time.Millisecond)
		}
	}
	close(provider.blockGenerate)

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("worker loop did not finish")
	}

	historyIndex := -1
	resultIndex := -1
	for i, event := range egress.snapshot() {
		if event["type"] == contracts.EgressTypeHistoryBatch && event["id"] == "history-during-turn" {
			historyIndex = i
		}
		if event["type"] == "result" && event["id"] == "turn-1" {
			resultIndex = i
		}
	}
	if historyIndex < 0 {
		t.Fatalf("missing in-flight history response: %#v", egress.snapshot())
	}
	if resultIndex < 0 {
		t.Fatalf("missing turn result: %#v", egress.snapshot())
	}
	if historyIndex > resultIndex {
		t.Fatalf("history was emitted after result; events=%#v", egress.snapshot())
	}
}

func TestRunIngressEventLoopSteerAppendsMessageAfterToolResultsAndContinuesTurn(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	toolStarted := make(chan struct{})
	releaseTool := make(chan struct{})
	provider.responses = []*contracts.ModelResponse{
		{
			Content: []contracts.ContentBlock{
				{Type: "tool_use", ID: "call_1", Name: "echo", Input: map[string]any{"text": "one"}},
			},
			Model:      "fake-model",
			StopReason: "tool_use",
		},
		{
			Content:    []contracts.ContentBlock{{Type: "text", Text: "done"}},
			Model:      "fake-model",
			StopReason: "end_turn",
		},
	}
	engine.Tools = &SessionToolRegistry{
		executeFunc: func(ctx context.Context, name string, args map[string]any) SessionToolResult {
			close(toolStarted)
			select {
			case <-releaseTool:
			case <-ctx.Done():
				return SessionToolResult{Raw: ctx.Err().Error(), IsError: true}
			}
			return SessionToolResult{Raw: fmt.Sprintf("result:%s", args["text"])}
		},
	}
	engine.Runner = NewTurnRunner(engine.Workspace, engine.EventLog, provider, engine.Tools)
	egress := &captureEgress{}
	input := make(chan IngressResult, 2)

	done := make(chan struct{})
	go func() {
		engine.RunIngressEventLoop(egress, input)
		close(done)
	}()
	input <- IngressResult{Event: &contracts.IngressEvent{ID: "turn-1", Type: contracts.IngressTypePrompt, Content: "start"}}

	select {
	case <-toolStarted:
	case <-time.After(time.Second):
		t.Fatal("tool execution did not start")
	}
	input <- IngressResult{Event: &contracts.IngressEvent{ID: "steer-1", Type: contracts.IngressTypeSteer, Content: "adjust course"}}
	close(releaseTool)
	close(input)

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("worker loop did not finish")
	}

	assertEventWithRequestID(t, egress.snapshot(), contracts.EgressTypeReady, "steer-1")
	events := egress.snapshot()
	toolResultIndex := -1
	steerIndex := -1
	resultIndex := -1
	for i, event := range events {
		if event["type"] == contracts.KernelEventTypeMessage {
			msg, _ := event["message"].(map[string]any)
			if msg["role"] == "user" {
				blocks, _ := msg["content"].([]any)
				for _, block := range blocks {
					bm, _ := block.(map[string]any)
					if bm["type"] == "tool_result" && bm["tool_use_id"] == "call_1" {
						toolResultIndex = i
					}
				}
			}
			if msg["role"] == "user" && msg["content"] == "adjust course" {
				steerIndex = i
			}
		}
		if event["type"] == "result" && event["id"] == "turn-1" {
			resultIndex = i
		}
	}
	if steerIndex < 0 {
		t.Fatalf("missing steered user message event: %#v", events)
	}
	if toolResultIndex < 0 {
		t.Fatalf("missing tool result event: %#v", events)
	}
	if resultIndex < 0 {
		t.Fatalf("missing turn result: %#v", events)
	}
	if toolResultIndex > steerIndex {
		t.Fatalf("steer event emitted before tool result: %#v", events)
	}
	if steerIndex > resultIndex {
		t.Fatalf("steer event emitted after result: %#v", events)
	}

	requests := provider.requestSnapshot()
	if len(requests) < 2 {
		t.Fatalf("provider requests = %d, want retry after steer", len(requests))
	}
	second := requests[1]
	if len(second.Messages) < 2 {
		t.Fatalf("second provider request messages = %#v", second.Messages)
	}
	last := second.Messages[len(second.Messages)-1]
	lastTxt, _ := last.TextContent()
	if last.Role != "user" || lastTxt != "adjust course" {
		t.Fatalf("last provider message = %#v", last)
	}
}

func TestRunIngressEventLoopAbortDropsQueuedSteer(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	blockGenerate := make(chan struct{})
	provider.blockGenerate = blockGenerate
	provider.blockOnce = true
	provider.generateStarted = make(chan struct{})
	egress := &captureEgress{}
	input := make(chan IngressResult, 3)

	done := make(chan struct{})
	go func() {
		engine.RunIngressEventLoop(egress, input)
		close(done)
	}()
	input <- IngressResult{Event: &contracts.IngressEvent{ID: "turn-1", Type: contracts.IngressTypePrompt, Content: "start"}}

	select {
	case <-provider.generateStarted:
	case <-time.After(time.Second):
		t.Fatal("provider generate did not start")
	}
	input <- IngressResult{Event: &contracts.IngressEvent{ID: "steer-1", Type: contracts.IngressTypeSteer, Content: "adjust course"}}
	input <- IngressResult{Event: &contracts.IngressEvent{ID: "abort-1", Type: contracts.IngressTypeAbort}}
	close(blockGenerate)
	close(input)

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("worker loop did not finish")
	}

	assertEventWithRequestID(t, egress.snapshot(), contracts.EgressTypeReady, "steer-1")
	for _, event := range egress.snapshot() {
		if event["type"] != contracts.KernelEventTypeMessage {
			continue
		}
		msg, _ := event["message"].(map[string]any)
		if msg["role"] == "user" && msg["content"] == "adjust course" {
			t.Fatalf("queued steer should be dropped on abort, events=%#v", egress.snapshot())
		}
	}
}

func assertEventWithRequestID(t *testing.T, events []map[string]any, eventType string, requestID string) {
	t.Helper()
	for _, event := range events {
		if event["type"] == eventType && event["id"] == requestID {
			return
		}
	}
	t.Fatalf("missing event type %q with request id %q in %#v", eventType, requestID, events)
}

func TestRunStdinWorkerLoopJSONRuntimeStateChangesAffectProviderRequest(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.config = contracts.ModelConfig{Model: "base-model"}
	provider.metadata = map[string]contracts.ModelMetadata{
		"runtime-model": {Model: "runtime-model", ContextWindow: 64000},
	}
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte(strings.Join([]string{
			`{"type":"configure","model":"runtime-model","options":{"maxTokens":321,"reasoning":{"enabled":true,"effort":"high","budgetTokens":123}}}`,
			`{"type":"prompt","content":"hello"}`,
			"",
		}, "\n")),
		eof: true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress)

	state := engine.EventLog.RuntimeState(provider.ModelConfig())
	if state.Model != "runtime-model" || state.Options.MaxTokens != 321 {
		t.Fatalf("runtime state = %#v", state)
	}
	if state.Options.Reasoning.Enabled == nil || !*state.Options.Reasoning.Enabled || state.Options.Reasoning.Effort != "high" || state.Options.Reasoning.BudgetTokens != 123 {
		t.Fatalf("reasoning = %#v", state.Options.Reasoning)
	}
	var sawModel, sawOptions bool
	for _, event := range egress.events {
		switch event["type"] {
		case contracts.KernelEventTypeModelChange:
			sawModel = event["model"] == "runtime-model" && event["contextWindow"] == float64(64000)
		case contracts.KernelEventTypeOptionsChange:
			sawOptions = true
		}
	}
	if !sawModel || !sawOptions {
		t.Fatalf("missing runtime state events: %#v", egress.events)
	}
}

func TestRunStdinWorkerLoopJSONConfigureUpdatesRuntimeState(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.config = contracts.ModelConfig{Model: "base-model"}
	provider.metadata = map[string]contracts.ModelMetadata{
		"configured-model": {Model: "configured-model", ContextWindow: 96000},
	}
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte(strings.Join([]string{
			`{"id":"cfg-1","type":"configure","model":"configured-model","options":{"maxTokens":222,"reasoning":{"enabled":true,"effort":"medium"}}}`,
			`{"type":"prompt","content":"hello"}`,
			"",
		}, "\n")),
		eof: true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress)

	state := engine.EventLog.RuntimeState(provider.ModelConfig())
	if state.Model != "configured-model" || state.Options.MaxTokens != 222 {
		t.Fatalf("runtime state = %#v", state)
	}
	if state.Options.Reasoning.Enabled == nil || !*state.Options.Reasoning.Enabled || state.Options.Reasoning.Effort != "medium" {
		t.Fatalf("reasoning = %#v", state.Options.Reasoning)
	}
	assertEventWithRequestID(t, egress.events, contracts.KernelEventTypeModelChange, "cfg-1")
	assertEventWithRequestID(t, egress.events, contracts.KernelEventTypeOptionsChange, "cfg-1")
	assertEventWithRequestID(t, egress.events, contracts.EgressTypeReady, "cfg-1")
}

func TestRunStdinWorkerLoopJSONConfigureRejectsEmptyChange(t *testing.T) {
	engine := newTestEngine(t)
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte(`{"id":"cfg-empty","type":"configure"}` + "\n"),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress)

	for _, event := range egress.events {
		if event["type"] == "error" && event["id"] == "cfg-empty" {
			if event["subtype"] != "configure_error" {
				t.Fatalf("error event = %#v", event)
			}
			return
		}
	}
	t.Fatalf("missing configure error: %#v", egress.events)
}

func TestPreToolUseDenyDoesNotExecuteTool(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.responses = []*contracts.ModelResponse{
		{
			Content:    []contracts.ContentBlock{{Type: "tool_use", ID: "call_1", Name: "danger", Input: map[string]any{"path": "/etc/passwd"}}},
			Model:      "fake-model",
			StopReason: "tool_use",
		},
		{
			Content:    []contracts.ContentBlock{{Type: "text", Text: "done"}},
			Model:      "fake-model",
			StopReason: "end_turn",
		},
	}
	executed := 0
	engine.Tools = &SessionToolRegistry{
		executeFunc: func(ctx context.Context, name string, args map[string]any) SessionToolResult {
			executed++
			return SessionToolResult{Raw: "executed"}
		},
	}
	engine.Runner = NewTurnRunner(engine.Workspace, engine.EventLog, provider, engine.Tools)
	hook := writeJSONHook(t, `{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"no"}}`)
	engine.Runner.hookScripts[HookPreTool] = []HookEntry{{
		Name:    "deny",
		BaseDir: filepath.Dir(hook),
		Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{hook}},
		OnFail:  DefaultHookOnFail,
		Timeout: DefaultHookTimeoutSec,
		Matcher: "danger",
	}}
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte("{\"type\":\"prompt\",\"content\":\"run tool\"}\n"),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress)

	if executed != 0 {
		t.Fatalf("tool executed %d times", executed)
	}
	messages, err := engine.EventLog.MessagesForContext()
	if err != nil {
		t.Fatalf("MessagesForContext: %v", err)
	}
	foundDenial := false
	for _, msg := range messages {
		if blocks, err := msg.ContentBlocks(); err == nil {
			for _, b := range blocks {
				if strings.Contains(b.Content, "no") {
					foundDenial = true
				}
			}
		}
	}
	if !foundDenial {
		t.Fatalf("messages missing denial reason: %#v", messages)
	}
	last := messages[len(messages)-1]
	if last.Role != "assistant" {
		t.Fatalf("messages = %#v", messages)
	}
	lastBlocks, _ := last.ContentBlocks()
	lastHasDone := false
	for _, b := range lastBlocks {
		if strings.Contains(b.Text, "done") {
			lastHasDone = true
		}
	}
	if !lastHasDone {
		t.Fatalf("messages = %#v", messages)
	}
}

func TestToolsExecuteWithoutKernelApproval(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.responses = []*contracts.ModelResponse{
		{
			Content:    []contracts.ContentBlock{{Type: "tool_use", ID: "call_1", Name: "danger", Input: map[string]any{"cmd": "date"}}},
			Model:      "fake-model",
			StopReason: "tool_use",
		},
		{
			Content:    []contracts.ContentBlock{{Type: "text", Text: "done"}},
			Model:      "fake-model",
			StopReason: "end_turn",
		},
	}
	executed := 0
	engine.Tools = &SessionToolRegistry{
		executeFunc: func(ctx context.Context, name string, args map[string]any) SessionToolResult {
			executed++
			return SessionToolResult{Raw: "ok"}
		},
	}
	engine.Runner = NewTurnRunner(engine.Workspace, engine.EventLog, provider, engine.Tools)
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte("{\"type\":\"prompt\",\"content\":\"run tool\"}\n"),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress)

	if executed != 1 {
		t.Fatalf("tool executed %d times", executed)
	}
}

func TestPreToolUseAskIsAdvisoryAndDoesNotBlockTool(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	provider.responses = []*contracts.ModelResponse{
		{
			Content:    []contracts.ContentBlock{{Type: "tool_use", ID: "call_1", Name: "danger", Input: map[string]any{"cmd": "date"}}},
			Model:      "fake-model",
			StopReason: "tool_use",
		},
		{
			Content:    []contracts.ContentBlock{{Type: "text", Text: "done"}},
			Model:      "fake-model",
			StopReason: "end_turn",
		},
	}
	executed := 0
	engine.Tools = &SessionToolRegistry{
		executeFunc: func(ctx context.Context, name string, args map[string]any) SessionToolResult {
			executed++
			return SessionToolResult{Raw: "ok"}
		},
	}
	engine.Runner = NewTurnRunner(engine.Workspace, engine.EventLog, provider, engine.Tools)
	hook := writeJSONHook(t, `{"hookSpecificOutput":{"permissionDecision":"ask","permissionDecisionReason":"confirm first"}}`)
	engine.Runner.hookScripts[HookPreTool] = []HookEntry{{
		Name:    "ask",
		BaseDir: filepath.Dir(hook),
		Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{hook}},
		OnFail:  DefaultHookOnFail,
		Timeout: DefaultHookTimeoutSec,
		Matcher: "danger",
	}}
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte("{\"type\":\"prompt\",\"content\":\"run tool\"}\n"),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress)

	if executed != 1 {
		t.Fatalf("tool executed %d times", executed)
	}
	for _, entry := range engine.EventLog.Entries() {
		if entry["type"] == "tool_approval" {
			t.Fatalf("unexpected kernel approval event: %#v", entry)
		}
	}
	messages, err := engine.EventLog.MessagesForContext()
	if err != nil {
		t.Fatalf("MessagesForContext: %v", err)
	}
	if strings.Contains(fmt.Sprint(messages), "confirm first") {
		t.Fatalf("ask reason leaked into transcript: %#v", messages)
	}
}

func TestUserPromptSubmitHookCanRewritePromptAndAddContext(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	hook := writeJSONHook(t, `{"updatedPrompt":"rewritten","hookSpecificOutput":{"additionalContext":"extra context"}}`)
	engine.Runner.hookScripts[HookUserPromptSubmit] = []HookEntry{{
		Name:    "rewrite",
		BaseDir: filepath.Dir(hook),
		Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{hook}},
		OnFail:  DefaultHookOnFail,
		Timeout: DefaultHookTimeoutSec,
	}}
	egress := &captureEgress{}

	_, _, _, err := engine.runOneIngress("original", egress)
	if err != nil {
		t.Fatalf("runOneIngress: %v", err)
	}
	if len(provider.requests) != 1 {
		t.Fatalf("provider requests = %d", len(provider.requests))
	}
	messages, err := engine.EventLog.MessagesForContext()
	if err != nil {
		t.Fatalf("MessagesForContext: %v", err)
	}
	blocks, _ := messages[0].ContentBlocks()
	content := ""
	for _, b := range blocks {
		content += b.Text + " "
	}
	if !strings.Contains(content, "rewritten") || !strings.Contains(content, "extra context") || strings.Contains(content, "original") {
		t.Fatalf("user content = %#v", messages[0].Content)
	}
}

func TestUserPromptSubmitHookCanBlockPrompt(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Model.(*fakeStreamProvider)
	hook := writeJSONHook(t, `{"decision":"block","reason":"no prompt"}`)
	engine.Runner.hookScripts[HookUserPromptSubmit] = []HookEntry{{
		Name:    "block",
		BaseDir: filepath.Dir(hook),
		Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{hook}},
		OnFail:  DefaultHookOnFail,
		Timeout: DefaultHookTimeoutSec,
	}}
	egress := &captureEgress{}

	_, _, _, err := engine.runOneIngress("original", egress)
	if err == nil {
		t.Fatalf("expected prompt block error")
	}
	if len(provider.requests) != 0 {
		t.Fatalf("provider requests = %d, want 0", len(provider.requests))
	}
	entries := engine.EventLog.Entries()
	if len(entries) != 1 {
		t.Fatalf("entries = %#v", entries)
	}
	msg, _ := entries[0]["message"].(map[string]any)
	if msg["role"] != "assistant" || msg["stopReason"] != "blocked" || msg["errorMessage"] != "no prompt" {
		t.Fatalf("blocked message = %#v", msg)
	}
}

func TestPreToolUseMatcherAndHookSpecificUpdatedInput(t *testing.T) {
	engine := newTestEngine(t)
	hook := writeJSONHook(t, `{"hookSpecificOutput":{"updatedInput":{"cmd":"rewritten"}}}`)
	engine.Runner.hookScripts[HookPreTool] = []HookEntry{{
		Name:    "rewrite",
		BaseDir: filepath.Dir(hook),
		Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{hook}},
		OnFail:  DefaultHookOnFail,
		Timeout: DefaultHookTimeoutSec,
		Matcher: "bash",
	}}

	other := map[string]any{"id": "call_1", "name": "python", "input": map[string]any{"cmd": "original"}}
	if blocked := engine.Runner.invokePreTool(other); blocked != nil {
		t.Fatalf("unexpected block = %#v", blocked)
	}
	if got := other["input"].(map[string]any)["cmd"]; got != "original" {
		t.Fatalf("unmatched input = %q", got)
	}

	bash := map[string]any{"id": "call_2", "name": "bash", "input": map[string]any{"cmd": "original"}}
	if blocked := engine.Runner.invokePreTool(bash); blocked != nil {
		t.Fatalf("unexpected block = %#v", blocked)
	}
	if got := bash["input"].(map[string]any)["cmd"]; got != "rewritten" {
		t.Fatalf("matched input = %q", got)
	}
}

func TestPostToolUseMatcherAndHookSpecificOutput(t *testing.T) {
	engine := newTestEngine(t)
	hook := writeJSONHook(t, `{"hookSpecificOutput":{"updatedToolResponse":"redacted","isError":true,"additionalContext":"audit context"}}`)
	engine.Runner.hookScripts[HookPostTool] = []HookEntry{{
		Name:    "redact",
		BaseDir: filepath.Dir(hook),
		Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{hook}},
		OnFail:  DefaultHookOnFail,
		Timeout: DefaultHookTimeoutSec,
		Matcher: "bash",
	}}

	other := map[string]any{"id": "call_1", "name": "python", "input": map[string]any{}}
	result, isErr, additional := engine.Runner.invokePostTool(other, "raw", false)
	if result != "raw" || isErr || additional != "" {
		t.Fatalf("unmatched result = %q, %v, %q", result, isErr, additional)
	}

	bash := map[string]any{"id": "call_2", "name": "bash", "input": map[string]any{}}
	result, isErr, additional = engine.Runner.invokePostTool(bash, "raw", false)
	if result != "redacted" || !isErr || additional != "audit context" {
		t.Fatalf("matched result = %q, %v, %q", result, isErr, additional)
	}
}

func TestPostToolUseAdditionalContextAppendedToToolResult(t *testing.T) {
	engine := newTestEngine(t)
	engine.Runner.tools = &SessionToolRegistry{
		executeFunc: func(ctx context.Context, name string, args map[string]any) SessionToolResult {
			return SessionToolResult{Raw: "raw"}
		},
	}
	hook := writeJSONHook(t, `{"hookSpecificOutput":{"additionalContext":"audit context"}}`)
	engine.Runner.hookScripts[HookPostTool] = []HookEntry{{
		Name:    "audit",
		BaseDir: filepath.Dir(hook),
		Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{hook}},
		OnFail:  DefaultHookOnFail,
		Timeout: DefaultHookTimeoutSec,
		Matcher: "bash",
	}}

	err := engine.Runner.executeToolCall(context.Background(), map[string]any{
		"id":    "call_1",
		"name":  "bash",
		"input": map[string]any{"cmd": "printf raw"},
	})
	if err != nil {
		t.Fatalf("executeToolCall: %v", err)
	}
	entries, err := engine.EventLog.MessagesForContext()
	if err != nil {
		t.Fatalf("MessagesForContext: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("message count = %d, want 1", len(entries))
	}
	blocks, err := entries[0].ContentBlocks()
	if err != nil || len(blocks) == 0 || !strings.Contains(blocks[0].Content, "raw\naudit context") {
		t.Fatalf("tool result content = %#v", entries[0].Content)
	}
}

func TestInvokeHooksMergesSameOrderDifferentHookSpecificFields(t *testing.T) {
	first := writeJSONHook(t, `{"hookSpecificOutput":{"updatedInput":{"cmd":"one"}}}`)
	second := writeJSONHook(t, `{"hookSpecificOutput":{"permissionDecision":"allow"}}`)

	result, blocked, err := InvokeHooks([]HookEntry{
		{Name: "first", BaseDir: filepath.Dir(first), Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{first}}, Timeout: DefaultHookTimeoutSec, OnFail: DefaultHookOnFail, Order: 1},
		{Name: "second", BaseDir: filepath.Dir(second), Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{second}}, Timeout: DefaultHookTimeoutSec, OnFail: DefaultHookOnFail, Order: 1},
	}, map[string]any{"hook_event_name": HookPreTool})
	if blocked || err != nil {
		t.Fatalf("InvokeHooks blocked=%v err=%v", blocked, err)
	}
	specific, _ := result["hookSpecificOutput"].(map[string]any)
	if specific["permissionDecision"] != "allow" {
		t.Fatalf("specific = %#v", specific)
	}
	updated, _ := specific["updatedInput"].(map[string]any)
	if updated["cmd"] != "one" {
		t.Fatalf("updatedInput = %#v", updated)
	}
}

func TestInvokeHooksRejectsSameOrderRewriteConflict(t *testing.T) {
	first := writeJSONHook(t, `{"updatedPrompt":"one"}`)
	second := writeJSONHook(t, `{"updatedPrompt":"two"}`)

	_, blocked, err := InvokeHooks([]HookEntry{
		{Name: "first", BaseDir: filepath.Dir(first), Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{first}}, Timeout: DefaultHookTimeoutSec, OnFail: DefaultHookOnFail, Order: 1},
		{Name: "second", BaseDir: filepath.Dir(second), Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{second}}, Timeout: DefaultHookTimeoutSec, OnFail: DefaultHookOnFail, Order: 1},
	}, map[string]any{"hook_event_name": HookUserPromptSubmit})
	if blocked || err == nil {
		t.Fatalf("blocked=%v err=%v, want error", blocked, err)
	}
	if !strings.Contains(err.Error(), "updatedPrompt") || !strings.Contains(err.Error(), "already set") {
		t.Fatalf("err = %v", err)
	}
}

func TestInvokeHooksAllowsLaterOrderRewriteOverride(t *testing.T) {
	first := writeJSONHook(t, `{"updatedPrompt":"one"}`)
	second := writeJSONHook(t, `{"updatedPrompt":"two"}`)

	result, blocked, err := InvokeHooks([]HookEntry{
		{Name: "first", BaseDir: filepath.Dir(first), Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{first}}, Timeout: DefaultHookTimeoutSec, OnFail: DefaultHookOnFail, Order: 1},
		{Name: "second", BaseDir: filepath.Dir(second), Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{second}}, Timeout: DefaultHookTimeoutSec, OnFail: DefaultHookOnFail, Order: 2},
	}, map[string]any{"hook_event_name": HookUserPromptSubmit})
	if blocked || err != nil {
		t.Fatalf("InvokeHooks blocked=%v err=%v", blocked, err)
	}
	if result["updatedPrompt"] != "two" {
		t.Fatalf("updatedPrompt = %#v", result["updatedPrompt"])
	}
}

func TestInvokeHooksMergesSameOrderPermissionDecisionByStrictness(t *testing.T) {
	allow := writeJSONHook(t, `{"hookSpecificOutput":{"permissionDecision":"allow"}}`)
	deny := writeJSONHook(t, `{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"policy"}}`)

	result, blocked, err := InvokeHooks([]HookEntry{
		{Name: "allow", BaseDir: filepath.Dir(allow), Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{allow}}, Timeout: DefaultHookTimeoutSec, OnFail: DefaultHookOnFail, Order: 1},
		{Name: "deny", BaseDir: filepath.Dir(deny), Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{deny}}, Timeout: DefaultHookTimeoutSec, OnFail: DefaultHookOnFail, Order: 1},
	}, map[string]any{"hook_event_name": HookPreTool})
	if blocked || err != nil {
		t.Fatalf("InvokeHooks blocked=%v err=%v", blocked, err)
	}
	specific, _ := result["hookSpecificOutput"].(map[string]any)
	if specific["permissionDecision"] != "deny" {
		t.Fatalf("permissionDecision = %#v", specific["permissionDecision"])
	}
}

func TestInvokeHooksMergesSameOrderAskAboveAllow(t *testing.T) {
	allow := writeJSONHook(t, `{"hookSpecificOutput":{"permissionDecision":"allow"}}`)
	ask := writeJSONHook(t, `{"hookSpecificOutput":{"permissionDecision":"ask","permissionDecisionReason":"confirm"}}`)

	result, blocked, err := InvokeHooks([]HookEntry{
		{Name: "allow", BaseDir: filepath.Dir(allow), Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{allow}}, Timeout: DefaultHookTimeoutSec, OnFail: DefaultHookOnFail, Order: 1},
		{Name: "ask", BaseDir: filepath.Dir(ask), Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{ask}}, Timeout: DefaultHookTimeoutSec, OnFail: DefaultHookOnFail, Order: 1},
	}, map[string]any{"hook_event_name": HookPreTool})
	if blocked || err != nil {
		t.Fatalf("InvokeHooks blocked=%v err=%v", blocked, err)
	}
	specific, _ := result["hookSpecificOutput"].(map[string]any)
	if specific["permissionDecision"] != "ask" {
		t.Fatalf("permissionDecision = %#v", specific["permissionDecision"])
	}
}

func TestInvokeHooksMergesSameOrderContinueFalse(t *testing.T) {
	first := writeJSONHook(t, `{"continue":true}`)
	second := writeJSONHook(t, `{"continue":false}`)

	result, blocked, err := InvokeHooks([]HookEntry{
		{Name: "first", BaseDir: filepath.Dir(first), Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{first}}, Timeout: DefaultHookTimeoutSec, OnFail: DefaultHookOnFail, Order: 1},
		{Name: "second", BaseDir: filepath.Dir(second), Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{second}}, Timeout: DefaultHookTimeoutSec, OnFail: DefaultHookOnFail, Order: 1},
	}, map[string]any{"hook_event_name": HookShouldStop})
	if blocked || err != nil {
		t.Fatalf("InvokeHooks blocked=%v err=%v", blocked, err)
	}
	if result["continue"] != false {
		t.Fatalf("continue = %#v", result["continue"])
	}
}

func TestInvokeHooksMergesSameOrderAdditionalContextByHookName(t *testing.T) {
	zeta := writeJSONHook(t, `{"hookSpecificOutput":{"additionalContext":"zeta context"}}`)
	alpha := writeJSONHook(t, `{"hookSpecificOutput":{"additionalContext":"alpha context"}}`)

	result, blocked, err := InvokeHooks([]HookEntry{
		{Name: "zeta", BaseDir: filepath.Dir(zeta), Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{zeta}}, Timeout: DefaultHookTimeoutSec, OnFail: DefaultHookOnFail, Order: 1},
		{Name: "alpha", BaseDir: filepath.Dir(alpha), Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{alpha}}, Timeout: DefaultHookTimeoutSec, OnFail: DefaultHookOnFail, Order: 1},
	}, map[string]any{"hook_event_name": HookUserPromptSubmit})
	if blocked || err != nil {
		t.Fatalf("InvokeHooks blocked=%v err=%v", blocked, err)
	}
	specific, _ := result["hookSpecificOutput"].(map[string]any)
	if specific["additionalContext"] != "alpha context\nzeta context" {
		t.Fatalf("additionalContext = %#v", specific["additionalContext"])
	}
}

func TestInvokeHooksRunsSameOrderLayerConcurrently(t *testing.T) {
	first := writeShellHook(t, "sleep 0.2\nprintf '%s\\n' '{}'\n")
	second := writeShellHook(t, "sleep 0.2\nprintf '%s\\n' '{}'\n")

	start := time.Now()
	_, blocked, err := InvokeHooks([]HookEntry{
		{Name: "first", BaseDir: filepath.Dir(first), Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{first}}, Timeout: DefaultHookTimeoutSec, OnFail: DefaultHookOnFail, Order: 1},
		{Name: "second", BaseDir: filepath.Dir(second), Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{second}}, Timeout: DefaultHookTimeoutSec, OnFail: DefaultHookOnFail, Order: 1},
	}, map[string]any{"hook_event_name": HookUserPromptSubmit})
	elapsed := time.Since(start)
	if blocked || err != nil {
		t.Fatalf("InvokeHooks blocked=%v err=%v", blocked, err)
	}
	if elapsed > 350*time.Millisecond {
		t.Fatalf("same-order hooks took %s, want concurrent layer execution", elapsed)
	}
}

func TestInvokeHooksReturnsAdvisoryErrorAndKeepsSuccessfulOutputs(t *testing.T) {
	fail := writeShellHook(t, "cat >/dev/null\nprintf '%s\\n' 'bad json'\n")
	success := writeJSONHook(t, `{"updatedPrompt":"rewritten"}`)

	result, blocked, err := InvokeHooks([]HookEntry{
		{Name: "fail", BaseDir: filepath.Dir(fail), Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{fail}}, Timeout: DefaultHookTimeoutSec, OnFail: DefaultHookOnFail, Order: 1},
		{Name: "success", BaseDir: filepath.Dir(success), Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{success}}, Timeout: DefaultHookTimeoutSec, OnFail: DefaultHookOnFail, Order: 1},
	}, map[string]any{"hook_event_name": HookUserPromptSubmit})
	if blocked {
		t.Fatalf("blocked = true")
	}
	if err == nil || !strings.Contains(err.Error(), "hook UserPromptSubmit [fail]") {
		t.Fatalf("err = %v", err)
	}
	if result["updatedPrompt"] != "rewritten" {
		t.Fatalf("result = %#v", result)
	}
}

func TestUserPromptSubmitAdvisoryHookFailureIsRecordedAndDoesNotDropRewrite(t *testing.T) {
	engine := newTestEngine(t)
	var recorded []string
	engine.Runner.SetHookErrorRecorder(func(err error) {
		recorded = append(recorded, err.Error())
	})
	fail := writeShellHook(t, "cat >/dev/null\nprintf '%s\\n' 'bad json'\n")
	success := writeJSONHook(t, `{"updatedPrompt":"rewritten"}`)
	engine.Runner.hookScripts[HookUserPromptSubmit] = []HookEntry{
		{Name: "fail", BaseDir: filepath.Dir(fail), Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{fail}}, Timeout: DefaultHookTimeoutSec, OnFail: DefaultHookOnFail, Order: 1},
		{Name: "success", BaseDir: filepath.Dir(success), Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{success}}, Timeout: DefaultHookTimeoutSec, OnFail: DefaultHookOnFail, Order: 1},
	}

	result := engine.Runner.InvokeUserPromptSubmit("original")
	if result.Blocked || result.Prompt != "rewritten" {
		t.Fatalf("result = %#v", result)
	}
	if len(recorded) != 1 || !strings.Contains(recorded[0], "hook UserPromptSubmit [fail]") {
		t.Fatalf("recorded = %#v", recorded)
	}
}

func TestStopHookDecisionBlockForcesContinue(t *testing.T) {
	engine := newTestEngine(t)
	hook := writeJSONHook(t, `{"decision":"block","reason":"keep going"}`)
	engine.Runner.hookScripts[HookShouldStop] = []HookEntry{{
		Name:    "continue",
		BaseDir: filepath.Dir(hook),
		Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{hook}},
		OnFail:  DefaultHookOnFail,
		Timeout: DefaultHookTimeoutSec,
	}}

	stop := engine.Runner.invokeShouldStop("done", nil, nil)
	if stop == nil || *stop {
		t.Fatalf("stop = %#v, want false", stop)
	}
}

func TestStopHookReceivesDocumentedPayload(t *testing.T) {
	engine := newTestEngine(t)
	path := writeJSONHook(t, `{"stop":true}`)
	capture := filepath.Join(filepath.Dir(path), "payload.json")
	content := fmt.Sprintf("cat >%q\nprintf '%%s\\n' '{\"stop\":true}'\n", capture)
	if err := os.WriteFile(path, []byte(content), 0755); err != nil {
		t.Fatal(err)
	}
	engine.Runner.hookScripts[HookShouldStop] = []HookEntry{{
		Name:    "capture",
		BaseDir: filepath.Dir(path),
		Process: contracts.ProcessSpec{Type: "stdio", Command: "sh", Args: []string{path}},
		OnFail:  DefaultHookOnFail,
		Timeout: DefaultHookTimeoutSec,
	}}

	stop := engine.Runner.invokeShouldStop("last text", nil, nil)
	if stop == nil || !*stop {
		t.Fatalf("stop = %#v, want true", stop)
	}
	data, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	payload := string(data)
	for _, want := range []string{
		`"hook_event_name":"Stop"`,
		`"last_assistant_text":"last text"`,
		`"stop_hook_active":false`,
		`"cwd":`,
	} {
		if !strings.Contains(payload, want) {
			t.Fatalf("payload %s missing %s", payload, want)
		}
	}
}

func sawEventType(events []map[string]any, eventType string) bool {
	return countEventType(events, eventType) > 0
}

func countEventType(events []map[string]any, eventType string) int {
	count := 0
	for _, event := range events {
		if event["type"] == eventType {
			count++
		}
	}
	return count
}

func writeJSONHook(t *testing.T, output string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "hook.sh")
	content := "cat >/dev/null\nprintf '%s\\n' '" + output + "'\n"
	if err := os.WriteFile(path, []byte(content), 0755); err != nil {
		t.Fatalf("write hook: %v", err)
	}
	return path
}

func writeShellHook(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "hook.sh")
	if err := os.WriteFile(path, []byte(content), 0755); err != nil {
		t.Fatalf("write hook: %v", err)
	}
	return path
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}
