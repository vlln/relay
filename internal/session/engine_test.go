package session

import (
	"fmt"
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
	requests         []*contracts.ProviderRequest
	failGenerateCall int
}

func (p *fakeStreamProvider) BuildRequest() (*contracts.ProviderRequest, error) {
	return &contracts.ProviderRequest{}, nil
}

func (p *fakeStreamProvider) NextResponse(payload *contracts.ProviderRequest) (*contracts.ProviderResponse, error) {
	return p.Generate(payload)
}

func (p *fakeStreamProvider) Generate(payload *contracts.ProviderRequest) (*contracts.ProviderResponse, error) {
	p.requests = append(p.requests, payload)
	if p.failGenerateCall > 0 && len(p.requests) == p.failGenerateCall {
		return nil, fmt.Errorf("generate failed")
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
		Usage:      map[string]any{"input_tokens": float64(1), "output_tokens": float64(1)},
		StopReason: "end_turn",
	}, nil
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
	ws := &Workspace{SessionDir: filepath.Join(dir, "test-session")}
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
			Enabled:   true,
			Model:     "summary-model",
			MaxTokens: 64,
			Trigger: contracts.CompactionTrigger{
				MaxMessages:        2,
				KeepRecentMessages: 1,
				MaxApproxTokens:    100000,
			},
		},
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
			Enabled: true,
			Trigger: contracts.CompactionTrigger{
				MaxMessages:        3,
				KeepRecentMessages: 1,
				MaxApproxTokens:    100000,
			},
		},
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

func TestCompactionFailureDoesNotAbortTurn(t *testing.T) {
	engine := newTestEngine(t)
	provider := engine.Provider.(*fakeStreamProvider)
	provider.config = contracts.ModelConfig{
		Model: "main-model",
		Compaction: contracts.CompactionConfig{
			Enabled: true,
			Trigger: contracts.CompactionTrigger{
				MaxMessages:        2,
				KeepRecentMessages: 1,
				MaxApproxTokens:    100000,
			},
		},
	}
	provider.failGenerateCall = 1
	provider.texts = []string{"answer"}
	if err := engine.EventLog.AppendMessage(map[string]any{"role": "user", "content": "old"}); err != nil {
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
			Enabled: true,
			Trigger: contracts.CompactionTrigger{
				MaxMessages:        2,
				KeepRecentMessages: 1,
				MaxApproxTokens:    100000,
			},
		},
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
	if err := engine.EventLog.AppendCompaction("summary", firstKeptID, "summary-model", 10, 1); err != nil {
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
