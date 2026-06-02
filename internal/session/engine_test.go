package session

import (
	"path/filepath"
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
	callback func(map[string]any)
	texts    []string
	calls    int
}

func (p *fakeStreamProvider) BuildRequest() (*contracts.ProviderRequest, error) {
	return &contracts.ProviderRequest{}, nil
}

func (p *fakeStreamProvider) NextResponse(payload *contracts.ProviderRequest) (*contracts.ProviderResponse, error) {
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
