package session

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"relay-go/internal/contracts"
	"relay-go/internal/storage"
)

// TurnRunner wires the turn loop to session state and manages cancellation,
// steering, and compatibility entry points used by the engine.
type TurnRunner struct {
	workspace         *Workspace
	eventLog          *storage.KernelEventLog
	provider          contracts.ProviderProtocol
	projector         *ContextProjector
	recorder          TurnRecorder
	policy            TurnPolicy
	toolExecutor      ToolExecutor
	tools             *SessionToolRegistry
	refreshEnvBuilder func() map[string]string
	hookScripts       map[string][]HookEntry
	hookError         func(error)
	mu                sync.Mutex
	cancelCurrent     context.CancelFunc
	steerCurrent      context.CancelFunc
	steerCh           chan struct{}
	turnSeq           uint64
}

type runnerContextProjector struct {
	runner *TurnRunner
}

func (p *runnerContextProjector) BuildProviderRequest() (*contracts.ProviderRequest, error) {
	return p.runner.buildProviderRequest()
}

// NewTurnRunner creates a turn runner with discovered hook scripts.
func NewTurnRunner(
	workspace *Workspace,
	eventLog *storage.KernelEventLog,
	provider contracts.ProviderProtocol,
	tools *SessionToolRegistry,
	refreshEnvBuilder func() map[string]string,
) *TurnRunner {
	t := &TurnRunner{
		workspace:         workspace,
		eventLog:          eventLog,
		provider:          provider,
		projector:         newContextProjector(workspace, eventLog, provider, tools),
		recorder:          &eventLogTurnRecorder{eventLog: eventLog},
		tools:             tools,
		refreshEnvBuilder: refreshEnvBuilder,
		hookScripts:       make(map[string][]HookEntry),
	}

	for _, slot := range []string{HookSessionStart, HookUserPromptSubmit, HookPreTool, HookPostTool, HookShouldStop, HookPreCompact, HookSessionEnd} {
		scripts, _ := workspace.HookScripts(slot)
		t.hookScripts[slot] = scripts
	}
	t.policy = t.newHookTurnPolicy()
	t.toolExecutor = &sessionToolExecutor{registry: tools, normalizeArgs: t.normalizeToolArgs}
	return t
}

func (t *TurnRunner) SetHookErrorRecorder(record func(error)) {
	t.hookError = record
	t.policy = t.newHookTurnPolicy()
}

func (t *TurnRunner) newHookTurnPolicy() TurnPolicy {
	return &hookTurnPolicy{
		sessionID:      t.SessionID(),
		hookScripts:    t.hookScripts,
		hookError:      t.hookError,
		normalizeArgs:  t.normalizeToolArgs,
		currentWorkDir: currentWorkingDir,
	}
}

func newContextProjector(
	workspace *Workspace,
	eventLog *storage.KernelEventLog,
	provider contracts.ProviderProtocol,
	tools *SessionToolRegistry,
) *ContextProjector {
	if workspace == nil || eventLog == nil {
		return nil
	}
	var modelConfig contracts.ModelConfig
	if modelProvider, ok := provider.(interface{ ModelConfig() contracts.ModelConfig }); ok {
		modelConfig = modelProvider.ModelConfig()
	}
	var toolDefs []contracts.ToolDefinition
	if tools != nil {
		toolDefs = tools.Definitions
	}
	return &ContextProjector{
		EventLog:    eventLog,
		SystemFile:  workspace.SystemFile,
		ProfileRoot: workspace.ProfileDir,
		ModelConfig: modelConfig,
		Tools:       toolDefs,
	}
}

func (t *TurnRunner) SetRunContext(messages []contracts.ContextMessage) {
	if t.projector == nil {
		return
	}
	t.projector.RunContext = append([]contracts.ContextMessage(nil), messages...)
}

func (t *TurnRunner) buildProviderRequest() (*contracts.ProviderRequest, error) {
	if t.projector == nil {
		return nil, fmt.Errorf("context projector is not initialized")
	}
	if modelProvider, ok := t.provider.(interface{ ModelConfig() contracts.ModelConfig }); ok {
		t.projector.ModelConfig = modelProvider.ModelConfig()
	}
	if t.tools != nil {
		t.projector.Tools = t.tools.Definitions
	}
	return t.projector.BuildProviderRequest()
}

// SessionID returns the session identifier (the session directory name).
func (t *TurnRunner) SessionID() string {
	return filepath.Base(t.workspace.SessionDir)
}

func (t *TurnRunner) normalizeToolArgs(toolCall map[string]any) map[string]any {
	input, ok := toolCall["input"]
	if !ok {
		return map[string]any{}
	}
	if args, ok := input.(map[string]any); ok {
		return args
	}
	if s, ok := input.(string); ok {
		var loaded map[string]any
		if err := json.Unmarshal([]byte(s), &loaded); err == nil {
			return loaded
		}
	}
	return map[string]any{}
}

func (t *TurnRunner) InvokeUserPromptSubmit(prompt string) PromptSubmitResult {
	return t.policy.UserPromptSubmit(prompt)
}

func currentWorkingDir() string {
	cwd, _ := os.Getwd()
	return cwd
}

func (t *TurnRunner) invokePreTool(toolCall map[string]any) map[string]any {
	result := t.policy.BeforeTool(toolCall)
	if !result.Blocked {
		return nil
	}
	return map[string]any{"blocked": true, "reason": result.Reason}
}

func (t *TurnRunner) invokePostTool(toolCall map[string]any, toolResult string, isError bool) (string, bool, string) {
	result := t.policy.AfterTool(toolCall, toolResult, isError)
	return result.Content, result.IsError, result.AdditionalContext
}

func (t *TurnRunner) invokeShouldStop(assistantText string, toolResults []map[string]any, contextRecords []map[string]any) *bool {
	return t.policy.ShouldStop(assistantText, toolResults, contextRecords)
}

// --- Tool execution ---

func (t *TurnRunner) Abort() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cancelCurrent == nil {
		return false
	}
	t.cancelCurrent()
	return true
}

func (t *TurnRunner) Steer(content string) (map[string]any, bool, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return nil, false, fmt.Errorf("steer content is empty")
	}

	t.mu.Lock()
	steerCancel := t.steerCurrent
	steerCh := t.steerCh
	running := t.cancelCurrent != nil
	t.mu.Unlock()
	if !running || steerCancel == nil || steerCh == nil {
		return nil, false, nil
	}

	if err := t.eventLog.AppendMessage(map[string]any{
		"role":    "user",
		"content": content,
	}); err != nil {
		return nil, true, err
	}
	entries := t.eventLog.Entries()
	entry := entries[len(entries)-1]
	steerCancel()
	select {
	case steerCh <- struct{}{}:
	default:
	}
	return entry, true, nil
}

func (t *TurnRunner) IsRunning() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cancelCurrent != nil
}

func (t *TurnRunner) beginTurnContext() (context.Context, context.CancelFunc, <-chan struct{}, func(context.CancelFunc)) {
	ctx, cancel := context.WithCancel(context.Background())
	steerCh := make(chan struct{}, 1)
	t.mu.Lock()
	t.turnSeq++
	turnID := t.turnSeq
	t.cancelCurrent = cancel
	t.steerCh = steerCh
	t.mu.Unlock()
	setSteerCancel := func(cancel context.CancelFunc) {
		t.mu.Lock()
		if t.turnSeq == turnID {
			t.steerCurrent = cancel
		}
		t.mu.Unlock()
	}
	return ctx, func() {
		cancel()
		t.mu.Lock()
		if t.turnSeq == turnID {
			t.cancelCurrent = nil
			t.steerCurrent = nil
			t.steerCh = nil
		}
		t.mu.Unlock()
	}, steerCh, setSteerCancel
}

func (t *TurnRunner) executeToolCall(ctx context.Context, toolCall map[string]any) error {
	t.toolExecutor = &sessionToolExecutor{registry: t.tools, normalizeArgs: t.normalizeToolArgs}
	return (&turnLoop{
		recorder:       t.recorder,
		policy:         t.policy,
		tools:          t.toolExecutor,
		contextRecords: t.eventLog,
	}).executeToolCall(ctx, toolCall)
}

// --- Main turn loop ---

// ExecuteTurn runs one full turn: provider call, tool dispatch loop, refresh/exit check.
// Returns true if the session should continue, false to stop.
func (t *TurnRunner) ExecuteTurn() (bool, error) {
	ctx, endTurn, steerCh, setSteerCancel := t.beginTurnContext()
	defer endTurn()

	return (&turnLoop{
		projector:      &runnerContextProjector{runner: t},
		provider:       t.provider,
		recorder:       t.recorder,
		policy:         t.policy,
		tools:          t.toolExecutor,
		contextRecords: t.eventLog,
		ctx:            ctx,
		steerCh:        steerCh,
		setSteerCancel: setSteerCancel,
	}).Run()
}

func contentBlocksToRaw(blocks []contracts.ContentBlock) []any {
	raw := make([]any, len(blocks))
	for i, b := range blocks {
		rb := map[string]any{"type": b.Type}
		switch b.Type {
		case "text":
			rb["text"] = b.Text
		case "tool_use":
			rb["id"] = b.ID
			rb["name"] = b.Name
			if b.Input == nil {
				rb["input"] = map[string]any{}
			} else {
				rb["input"] = b.Input
			}
		default:
			if b.Text != "" {
				rb["text"] = b.Text
			}
		}
		raw[i] = rb
	}
	return raw
}

func requestToMap(req *contracts.ProviderRequest) map[string]any {
	data, _ := json.Marshal(req)
	var result map[string]any
	json.Unmarshal(data, &result)
	return result
}

func mapToRequest(m map[string]any) *contracts.ProviderRequest {
	data, _ := json.Marshal(m)
	var req contracts.ProviderRequest
	json.Unmarshal(data, &req)
	return &req
}
