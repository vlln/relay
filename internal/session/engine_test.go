package session

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"relay-go/internal/contracts"
	"relay-go/internal/storage"
)

type captureEgress struct {
	events []map[string]any
}

func (c *captureEgress) OnEvent(event map[string]any) {
	c.events = append(c.events, event)
}

func (c *captureEgress) Flush() {}

type fakeStreamProvider struct {
	callback         func(map[string]any)
	texts            []string
	calls            int
	config           contracts.ModelConfig
	metadata         map[string]contracts.ModelMetadata
	requests         []*contracts.ProviderRequest
	response         *contracts.ProviderResponse
	responses        []*contracts.ProviderResponse
	failBuildRequest bool
	failGenerateCall int
}

func (p *fakeStreamProvider) BuildRequest() (*contracts.ProviderRequest, error) {
	if p.failBuildRequest {
		return nil, fmt.Errorf("build failed")
	}
	return &contracts.ProviderRequest{}, nil
}

func (p *fakeStreamProvider) NextResponse(ctx context.Context, payload *contracts.ProviderRequest) (*contracts.ProviderResponse, error) {
	return p.Generate(ctx, payload)
}

func (p *fakeStreamProvider) Generate(ctx context.Context, payload *contracts.ProviderRequest) (*contracts.ProviderResponse, error) {
	p.requests = append(p.requests, payload)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.failGenerateCall > 0 && len(p.requests) == p.failGenerateCall {
		return nil, fmt.Errorf("generate failed")
	}
	if p.response != nil {
		p.calls++
		return p.response, nil
	}
	if p.calls < len(p.responses) {
		resp := p.responses[p.calls]
		p.calls++
		return resp, nil
	}
	text := "hi"
	if p.calls < len(p.texts) {
		text = p.texts[p.calls]
	}
	p.calls++
	if p.callback != nil {
		p.callback(map[string]any{
			"type":  contracts.EventContentBlockDelta,
			"index": 0,
			"delta": map[string]any{"type": "text_delta", "text": text},
		})
	}
	return &contracts.ProviderResponse{
		Content: []contracts.ContentBlock{
			{Type: "text", Text: text},
		},
		Model:      "fake-model",
		Usage:      &contracts.Usage{Input: 1, Output: 1, TotalTokens: 2},
		StopReason: "end_turn",
	}, nil
}

func (p *fakeStreamProvider) ModelMetadata(model string) (contracts.ModelMetadata, error) {
	if p.metadata != nil {
		if metadata, ok := p.metadata[model]; ok {
			return metadata, nil
		}
	}
	if model == "" {
		model = p.ModelConfig().Model
	}
	contextWindow := p.ModelConfig().Compaction.ContextWindow
	if contextWindow == 0 {
		contextWindow = 128000
	}
	return contracts.ModelMetadata{Model: model, ContextWindow: contextWindow}, nil
}

func (p *fakeStreamProvider) SetStreamEventCallback(cb func(map[string]any)) {
	p.callback = cb
}

func (p *fakeStreamProvider) ModelConfig() contracts.ModelConfig {
	if p.config.Model == "" {
		p.config.Model = "fake-model"
	}
	return p.config
}

func newTestEngine(t *testing.T) *KernelEngine {
	t.Helper()
	dir := t.TempDir()
	eventLog, err := storage.NewKernelEventLog(filepath.Join(dir, "kernel", "events.jsonl"), "test-session", dir)
	if err != nil {
		t.Fatalf("NewKernelEventLog: %v", err)
	}
	ws := &Workspace{SessionDir: filepath.Join(dir, "test-session"), ProfileDir: dir}
	provider := &fakeStreamProvider{}
	engine := &KernelEngine{
		Workspace: ws,
		EventLog:  eventLog,
		Provider:  provider,
	}
	engine.Orchestrator = NewTurnOrchestrator(ws, eventLog, provider, &SessionToolRegistry{}, nil)
	return engine
}

func TestRunOneIngressAppendsCompactionBeforeProviderTurn(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Provider.(*fakeStreamProvider)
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
	provider := engine.Provider.(*fakeStreamProvider)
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
	secondSummaryPrompt, _ := provider.requests[3].Messages[0].Content.(string)
	if !strings.Contains(secondSummaryPrompt, "summary-one") {
		t.Fatalf("second summary prompt missing previous summary: %q", secondSummaryPrompt)
	}
}

func TestProviderFailurePersistsAssistantErrorMessage(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Provider.(*fakeStreamProvider)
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
	engine := newTestEngine(t)
	provider := engine.Provider.(*fakeStreamProvider)
	provider.failBuildRequest = true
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
	if msg["role"] != "assistant" || msg["stopReason"] != "error" || !strings.Contains(fmt.Sprint(msg["errorMessage"]), "build failed") {
		t.Fatalf("assistant error message = %#v", msg)
	}
	diagnostics, _ := msg["diagnostics"].(map[string]any)
	if diagnostics["source"] != "kernel" {
		t.Fatalf("diagnostics = %#v", diagnostics)
	}
}

func TestProviderDiagnosticsPersistOnAssistantMessageAndTree(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Provider.(*fakeStreamProvider)
	provider.response = &contracts.ProviderResponse{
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
	metadata := nodes[len(nodes)-1]["metadata"].(map[string]any)
	if metadata["responseId"] != "resp_123" {
		t.Fatalf("tree metadata = %#v", metadata)
	}
}

func TestAbortIngressEmitsAbortEvent(t *testing.T) {
	engine := newTestEngine(t)
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte("{\"type\":\"abort\"}\n"),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress, "")

	var sawAbort bool
	for _, event := range egress.events {
		if event["type"] == "abort" {
			sawAbort = true
			if event["aborted"] != false {
				t.Fatalf("abort event = %#v", event)
			}
		}
	}
	if !sawAbort {
		t.Fatalf("missing abort event: %#v", egress.events)
	}
}

func TestCompactionFailureDoesNotAbortTurn(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Provider.(*fakeStreamProvider)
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
	provider := engine.Provider.(*fakeStreamProvider)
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
	provider := engine.Provider.(*fakeStreamProvider)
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
	prompt, _ := summaryReq.Messages[0].Content.(string)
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
	if got, _ := messages[0].Content.(string); !strings.Contains(got, "CUSTOM HANDOFF\nsummary") {
		t.Fatalf("handoff context = %q", got)
	}
}

func TestCompactionSummaryBudgetFailureDoesNotWriteEvent(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Provider.(*fakeStreamProvider)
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

	engine.emitHistoryBatch(egress, "test-session", 0, 50)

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
	if _, err := engine.EventLog.SetLeaf(branchPoint); err != nil {
		t.Fatalf("SetLeaf: %v", err)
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
	provider := engine.Provider.(*fakeStreamProvider)
	provider.texts = []string{"exit", "should-not-run"}
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte("{\"type\":\"ingress\",\"content\":\"one\"}\n{\"type\":\"ingress\",\"content\":\"two\"}\n"),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress, "")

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

	engine.RunStdinWorkerLoopJSON(egress, "")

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

	engine.RunStdinWorkerLoopJSON(egress, "")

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
		if fmt.Sprint(msg.Content) == "hi again" {
			sawHiAgain = true
		}
		if strings.Contains(fmt.Sprint(msg.Content), "/tmp/project") {
			sawPwdToolResult = true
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

	engine.RunStdinWorkerLoopJSON(egress, "")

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
	provider := engine.Provider.(*fakeStreamProvider)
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

	engine.RunStdinWorkerLoopJSON(egress, "")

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
	if !strings.Contains(fmt.Sprint(messages[0].Content), "branch summary") {
		t.Fatalf("branch summary missing from context: %#v", messages)
	}
}

func TestSummarizeBranchUsesCommonAncestorSegment(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Provider.(*fakeStreamProvider)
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
	if _, err := engine.EventLog.SetLeaf(rootID); err != nil {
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
	prompt := fmt.Sprint(provider.requests[0].Messages[0].Content)
	if !strings.Contains(prompt, "abandoned branch") {
		t.Fatalf("prompt missing abandoned segment: %s", prompt)
	}
	if strings.Contains(prompt, "target branch") || strings.Contains(prompt, "root") {
		t.Fatalf("prompt included non-abandoned path: %s", prompt)
	}
}

func TestSummarizeBranchChunksWhenOverBudget(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Provider.(*fakeStreamProvider)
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
	if _, err := engine.EventLog.SetLeaf(rootID); err != nil {
		t.Fatalf("rewind root: %v", err)
	}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "assistant", "content": "kept"}); err != nil {
		t.Fatalf("append kept: %v", err)
	}
	targetID := engine.EventLog.LeafID()
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte(fmt.Sprintf("{\"type\":\"fork\",\"targetId\":\"%s\",\"title\":\"Fork title\"}\n", targetID)),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress, "")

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
	newLog, err := storage.NewKernelEventLog(filepath.Join(filepath.Dir(engine.Workspace.SessionDir), newSessionID, "kernel", "events.jsonl"), newSessionID, "")
	if err != nil {
		t.Fatalf("load fork event log: %v", err)
	}
	header := newLog.Header()
	if header["parentSession"] != engine.Workspace.SessionDir || header["forkedFromEntryId"] != targetID {
		t.Fatalf("fork header = %#v", header)
	}
	if newLog.ActiveLeafID() != activeLeafID {
		t.Fatalf("fork active leaf = %q, want %q", newLog.ActiveLeafID(), activeLeafID)
	}
	messages, err := newLog.MessagesForContext()
	if err != nil {
		t.Fatalf("MessagesForContext: %v", err)
	}
	if len(messages) != 2 || messages[0].Content != "root" || messages[1].Content != "kept" {
		t.Fatalf("fork messages = %#v, want root + kept only", messages)
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(engine.Workspace.SessionDir), newSessionID, "profile")); err != nil {
		t.Fatalf("fork profile symlink missing: %v", err)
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
	eventLog, err := storage.NewKernelEventLog(ws.KernelEventsFile, "source-session", dir)
	if err != nil {
		t.Fatalf("NewKernelEventLog: %v", err)
	}
	provider := &fakeStreamProvider{}
	engine := &KernelEngine{
		Workspace:   ws,
		EventLog:    eventLog,
		Provider:    provider,
		StdinReader: NewStdinIngressReader(),
	}
	engine.Orchestrator = NewTurnOrchestrator(ws, eventLog, provider, &SessionToolRegistry{}, nil)
	return engine
}

func TestRunStdinWorkerLoopJSONSessionInfo(t *testing.T) {
	engine := newTestEngine(t)
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte("{\"type\":\"session_info\",\"name\":\"Renamed session\"}\n{\"type\":\"tree\"}\n"),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress, "")

	var sawSessionInfo bool
	for _, event := range egress.events {
		if event["type"] == contracts.KernelEventTypeSessionInfo {
			sawSessionInfo = true
			if event["name"] != "Renamed session" {
				t.Fatalf("session_info event = %#v", event)
			}
		}
	}
	if !sawSessionInfo {
		t.Fatalf("missing session_info event: %#v", egress.events)
	}
	entries := engine.EventLog.Entries()
	if len(entries) != 1 || entries[0]["type"] != contracts.KernelEventTypeSessionInfo {
		t.Fatalf("entries = %#v", entries)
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
	if len(nodes) != 1 || nodes[0]["type"] != contracts.KernelEventTypeSessionInfo {
		t.Fatalf("tree nodes = %#v", tree["nodes"])
	}
}

func TestRunStdinWorkerLoopJSONRuntimeStateChangesAffectProviderRequest(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Provider.(*fakeStreamProvider)
	provider.config = contracts.ModelConfig{Model: "base-model"}
	provider.metadata = map[string]contracts.ModelMetadata{
		"runtime-model": {Model: "runtime-model", ContextWindow: 64000},
	}
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte(strings.Join([]string{
			`{"type":"model_change","model":"runtime-model"}`,
			`{"type":"model_options_change","options":{"maxTokens":321,"reasoning":{"enabled":true,"effort":"high","budgetTokens":123}}}`,
			`{"type":"ingress","content":"hello"}`,
			"",
		}, "\n")),
		eof: true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress, "")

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
			sawModel = event["model"] == "runtime-model" && event["contextWindow"] == 64000
		case contracts.KernelEventTypeOptionsChange:
			sawOptions = true
		}
	}
	if !sawModel || !sawOptions {
		t.Fatalf("missing runtime state events: %#v", egress.events)
	}
}

func TestToolApprovalDenialDoesNotExecuteTool(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Provider.(*fakeStreamProvider)
	provider.responses = []*contracts.ProviderResponse{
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
		toolPolicies: map[string]string{"danger": "always"},
		executeFunc: func(ctx context.Context, name string, args map[string]any) SessionToolResult {
			executed++
			return SessionToolResult{Raw: "executed"}
		},
	}
	engine.Orchestrator = NewTurnOrchestrator(engine.Workspace, engine.EventLog, provider, engine.Tools, nil)
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte("{\"type\":\"ingress\",\"content\":\"run tool\"}\n{\"type\":\"tool_approval\",\"toolCallId\":\"call_1\",\"approved\":false,\"reason\":\"no\"}\n"),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress, "")

	if executed != 0 {
		t.Fatalf("tool executed %d times", executed)
	}
	if !sawEventType(egress.events, contracts.EgressTypeToolApprovalRequest) {
		t.Fatalf("missing approval request: %#v", egress.events)
	}
	entry, ok := engine.EventLog.ToolApprovalFor("call_1")
	if !ok || entry["approved"] != false {
		t.Fatalf("approval entry = %#v, ok=%v", entry, ok)
	}
	messages, err := engine.EventLog.MessagesForContext()
	if err != nil {
		t.Fatalf("MessagesForContext: %v", err)
	}
	last := messages[len(messages)-1]
	if last.Role != "assistant" || !strings.Contains(fmt.Sprint(last.Content), "done") {
		t.Fatalf("messages = %#v", messages)
	}
}

func TestToolApprovalApprovalExecutesAndReplayDoesNotRequestAgain(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Provider.(*fakeStreamProvider)
	provider.responses = []*contracts.ProviderResponse{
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
		toolPolicies: map[string]string{"danger": "always"},
		executeFunc: func(ctx context.Context, name string, args map[string]any) SessionToolResult {
			executed++
			return SessionToolResult{Raw: "ok"}
		},
	}
	engine.Orchestrator = NewTurnOrchestrator(engine.Workspace, engine.EventLog, provider, engine.Tools, nil)
	engine.StdinReader = &StdinIngressReader{
		rawBuffer: []byte("{\"type\":\"ingress\",\"content\":\"run tool\"}\n{\"type\":\"tool_approval\",\"toolCallId\":\"call_1\",\"approved\":true,\"reason\":\"ok\"}\n"),
		eof:       true,
	}
	egress := &captureEgress{}

	engine.RunStdinWorkerLoopJSON(egress, "")

	if executed != 1 {
		t.Fatalf("tool executed %d times", executed)
	}
	if countEventType(egress.events, contracts.EgressTypeToolApprovalRequest) != 1 {
		t.Fatalf("approval requests = %#v", egress.events)
	}
	entry, ok := engine.EventLog.ToolApprovalFor("call_1")
	if !ok || entry["approved"] != true || entry["reason"] != "ok" {
		t.Fatalf("approval entry = %#v, ok=%v", entry, ok)
	}

	egress = &captureEgress{}
	engine.emitHistoryBatch(egress, filepath.Base(engine.Workspace.SessionDir), 0, 50)
	if countEventType(egress.events, contracts.EgressTypeToolApprovalRequest) != 0 {
		t.Fatalf("replay emitted approval request: %#v", egress.events)
	}
	if !sawEventType(egress.events, contracts.KernelEventTypeToolApproval) {
		t.Fatalf("replay missing persisted approval: %#v", egress.events)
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
