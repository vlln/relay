package session

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"relay/internal/contracts"
	"relay/internal/storage"
)

// TurnRunner wires the turn loop to session state and manages cancellation and
// steering.
type TurnRunner struct {
	workspace     *Workspace
	eventLog      *storage.SessionStore
	model         contracts.ModelRuntime
	projector     *ContextProjector
	recorder      TurnRecorder
	policy        TurnPolicy
	toolExecutor  ToolExecutor
	tools         *SessionToolRegistry
	hookScripts   map[string][]HookEntry
	hookError     func(error)
	PreToolHook   func(toolCall map[string]any) map[string]any // set by ACP permission bridge
	mu            sync.Mutex
	cancelCurrent context.CancelFunc
	steeringQueue []string
	turnSeq       uint64
}

type runnerContextProjector struct {
	runner *TurnRunner
}

func (p *runnerContextProjector) BuildModelRequest() (*contracts.ModelRequest, error) {
	return p.runner.buildModelRequest()
}

// NewTurnRunner creates a turn runner with discovered hook scripts.
func NewTurnRunner(
	workspace *Workspace,
	eventLog *storage.SessionStore,
	model contracts.ModelRuntime,
	tools *SessionToolRegistry,
) *TurnRunner {
	t := &TurnRunner{
		workspace:   workspace,
		eventLog:    eventLog,
		model:       model,
		projector:   newContextProjector(workspace, eventLog, model, tools),
		recorder:    &eventLogTurnRecorder{eventLog: eventLog},
		tools:       tools,
		hookScripts: make(map[string][]HookEntry),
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
	eventLog *storage.SessionStore,
	model contracts.ModelRuntime,
	tools *SessionToolRegistry,
) *ContextProjector {
	if workspace == nil || eventLog == nil {
		return nil
	}
	var modelConfig contracts.ModelConfig
	if modelModel, ok := model.(interface{ ModelConfig() contracts.ModelConfig }); ok {
		modelConfig = modelModel.ModelConfig()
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

func (t *TurnRunner) buildModelRequest() (*contracts.ModelRequest, error) {
	if t.projector == nil {
		return nil, fmt.Errorf("context projector is not initialized")
	}
	if modelModel, ok := t.model.(interface{ ModelConfig() contracts.ModelConfig }); ok {
		t.projector.ModelConfig = modelModel.ModelConfig()
	}
	if t.tools != nil {
		t.projector.Tools = t.tools.Definitions
	}
	return t.projector.BuildModelRequest()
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
	if t.PreToolHook != nil {
		if blocked := t.PreToolHook(toolCall); blocked != nil {
			return blocked
		}
	}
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

func (t *TurnRunner) Steer(content string) (bool, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return false, fmt.Errorf("steer content is empty")
	}

	t.mu.Lock()
	running := t.cancelCurrent != nil
	if running {
		t.steeringQueue = append(t.steeringQueue, content)
	}
	t.mu.Unlock()
	return running, nil
}

func (t *TurnRunner) IsRunning() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cancelCurrent != nil
}

func (t *TurnRunner) drainSteeringQueue() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.steeringQueue) == 0 {
		return nil
	}
	messages := append([]string(nil), t.steeringQueue...)
	t.steeringQueue = nil
	return messages
}

func (t *TurnRunner) clearSteeringQueue() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.steeringQueue = nil
}

func (t *TurnRunner) beginTurnContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	t.mu.Lock()
	t.turnSeq++
	turnID := t.turnSeq
	t.cancelCurrent = cancel
	t.mu.Unlock()
	return ctx, func() {
		cancel()
		t.mu.Lock()
		if t.turnSeq == turnID {
			t.cancelCurrent = nil
			t.steeringQueue = nil
		}
		t.mu.Unlock()
	}
}

// executeToolCall exercises the full tool execution pipeline (pre-tool hooks →
// tool execution → post-tool hooks → result recording) without a model provider.
// This is only used by tests; the production path goes through turnLoop.Run().
func (t *TurnRunner) executeToolCall(ctx context.Context, toolCall map[string]any) error {
	t.toolExecutor = &sessionToolExecutor{registry: t.tools, normalizeArgs: t.normalizeToolArgs}
	result, err := (&turnLoop{
		recorder:       t.recorder,
		policy:         t.policy,
		tools:          t.toolExecutor,
		contextRecords: t.eventLog,
	}).executeToolCall(ctx, toolCall)
	if err != nil {
		return err
	}
	return t.recorder.AppendToolResults([]RecordedToolResult{result})
}

// --- Main turn loop ---

// ExecuteTurn runs one full turn: model call, tool dispatch loop, refresh/exit check.
// Returns true if the session should continue, false to stop.
func (t *TurnRunner) ExecuteTurn() (bool, error) {
	ctx, endTurn := t.beginTurnContext()
	defer endTurn()

	return (&turnLoop{
		projector:      &runnerContextProjector{runner: t},
		model:          t.model,
		recorder:       t.recorder,
		policy:         t.policy,
		tools:          t.toolExecutor,
		contextRecords: t.eventLog,
		ctx:            ctx,
		drainSteering:  t.drainSteeringQueue,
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

func requestToMap(req *contracts.ModelRequest) map[string]any {
	data, _ := json.Marshal(req)
	var result map[string]any
	json.Unmarshal(data, &result)
	return result
}

func mapToRequest(m map[string]any) *contracts.ModelRequest {
	data, _ := json.Marshal(m)
	var req contracts.ModelRequest
	json.Unmarshal(data, &req)
	return &req
}
