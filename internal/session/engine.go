package session

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"relay/internal/contracts"
	"relay/internal/llm"
	"relay/internal/runtime"
	"relay/internal/storage"
)

// KernelEngine is the session bootstrap and runtime factory. It owns the workspace,
// event log, tool registry, model runtime, and turn runner for a single session.
type KernelEngine struct {
	Workspace      *Workspace
	EventLog       *storage.SessionStore
	Model          streamModelRuntime
	Tools          *SessionToolRegistry
	Runner         *TurnRunner
	StdinReader    *StdinIngressReader
	sessionStarted bool
	sessionEnded   bool
}

type streamModelRuntime interface {
	contracts.ModelRuntime
	SetStreamEventCallback(func(map[string]any))
	ModelConfig() contracts.ModelConfig
}

type runContextModel interface {
	SetRunContext([]contracts.ContextMessage)
}

type lockedEgressSink struct {
	mu   sync.Mutex
	sink contracts.EgressSink
}

func (s *lockedEgressSink) OnEvent(event map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sink.OnEvent(event)
}

func (s *lockedEgressSink) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sink.Flush()
}

// NewKernelEngine creates a kernel engine for the given profile and session paths.
func NewKernelEngine(profilePath, sessionPath string) (*KernelEngine, error) {
	ws, err := NewWorkspace(profilePath, sessionPath)
	if err != nil {
		return nil, fmt.Errorf("create workspace: %w", err)
	}

	sessionID := filepath.Base(sessionPath)
	cwd, _ := os.Getwd()
	eventLog, err := openOrCreateSessionStore(ws, sessionID, cwd)
	if err != nil {
		return nil, fmt.Errorf("open session store: %w", err)
	}

	return &KernelEngine{
		Workspace:   ws,
		EventLog:    eventLog,
		StdinReader: NewStdinIngressReader(),
	}, nil
}

// openOrCreateSessionStore opens an existing v2 store or creates a new one.
// Recoverable inconsistencies found on open are written to kernel.log.
func openOrCreateSessionStore(ws *Workspace, sessionID, cwd string) (*storage.SessionStore, error) {
	if _, err := os.Stat(ws.ManifestFile); err == nil {
		store, err := storage.OpenSessionStore(ws.SessionDir)
		if err != nil {
			return nil, err
		}
		for _, w := range store.Warnings() {
			appendKernelLog(ws.KernelLogFile, "storage recovery: "+w)
		}
		return store, nil
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("inspect manifest: %w", err)
	}
	return storage.NewSessionStore(ws.SessionDir, sessionID, cwd)
}

func appendKernelLog(path, message string) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	f.WriteString(strings.TrimRight(message, "\n") + "\n")
}

// Init starts tool runtimes and creates the model runtime and turn runner.
func (e *KernelEngine) Init() error {
	tools, err := NewSessionToolRegistry(e.Workspace)
	if err != nil {
		return fmt.Errorf("init tool registry: %w", err)
	}
	e.Tools = tools

	streamStore, err := storage.NewAppendOnlyRecordStore(e.Workspace.KernelModelStreamFile)
	if err != nil {
		tools.Close()
		return fmt.Errorf("create stream store: %w", err)
	}
	// ADR-0004: model-stream only written when RELAY_KERNEL_DEBUG=1.
	if os.Getenv("RELAY_KERNEL_DEBUG") != "1" {
		streamStore = nil
	}

	p, err := llm.NewClient(
		e.Workspace.ModelConfigFile,
		streamStore,
	)
	if err != nil {
		tools.Close()
		return fmt.Errorf("init model runtime: %w", err)
	}
	e.Model = p

	e.Runner = NewTurnRunner(
		e.Workspace,
		e.EventLog,
		e.Model,
		e.Tools,
	)
	e.Runner.SetHookErrorRecorder(func(err error) {
		e.traceKernelEvent("hook advisory failure: " + err.Error())
	})
	return nil
}

// Close shuts down tool runtimes.
func (e *KernelEngine) Close() {
	e.invokeSessionEnd("close")
	if e.Model != nil {
		if closer, ok := e.Model.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
		e.Model = nil
	}
	if e.Tools != nil {
		e.Tools.Close()
		e.Tools = nil
	}
}

func (e *KernelEngine) invokeSessionStart(source string) {
	if e.sessionStarted || e.Runner == nil || e.Model == nil {
		return
	}
	e.sessionStarted = true
	hooks := e.Runner.hookScripts[HookSessionStart]
	if len(hooks) == 0 {
		return
	}
	payload := map[string]any{
		"hook_event_name": HookSessionStart,
		"session_id":      filepath.Base(e.Workspace.SessionDir),
		"cwd":             currentWorkingDir(),
		"source":          source,
	}
	result, blocked, err := InvokeHooks(hooks, payload)
	if blocked {
		e.traceKernelEvent("session start hook ignored: " + fmt.Sprint(err))
		return
	}
	if err != nil {
		e.traceKernelEvent("session start hook advisory failure: " + err.Error())
	}
	specific, _ := result["hookSpecificOutput"].(map[string]any)
	additional, _ := specific["additionalContext"].(string)
	if strings.TrimSpace(additional) == "" {
		return
	}
	if runner, ok := any(e.Runner).(runContextModel); ok {
		runner.SetRunContext([]contracts.ContextMessage{sessionStartRunContextMessage(additional)})
	}
}

func sessionStartRunContextMessage(content string) contracts.ContextMessage {
	return contracts.ContextMessage{
		Role: "user",
		Content: marshalContent([]map[string]any{{
			"type":    "run_context",
			"source":  HookSessionStart,
			"content": content,
		}}),
	}
}

func (e *KernelEngine) invokeSessionEnd(reason string) {
	if e.sessionEnded || e.Runner == nil {
		return
	}
	e.sessionEnded = true
	hooks := e.Runner.hookScripts[HookSessionEnd]
	if len(hooks) == 0 {
		return
	}
	payload := map[string]any{
		"hook_event_name": HookSessionEnd,
		"session_id":      filepath.Base(e.Workspace.SessionDir),
		"cwd":             currentWorkingDir(),
		"reason":          reason,
	}
	_, blocked, err := InvokeHooks(hooks, payload)
	if blocked {
		e.traceKernelEvent("session end hook ignored: " + fmt.Sprint(err))
		return
	}
	if err != nil {
		e.traceKernelEvent("session end hook advisory failure: " + err.Error())
	}
}

func (e *KernelEngine) sessionStartSource() string {
	if e.EventLog != nil && len(e.EventLog.Entries()) > 0 {
		return "resume"
	}
	return "startup"
}

func (e *KernelEngine) traceKernelEvent(message string) {
	appendKernelLog(e.Workspace.KernelLogFile, message)
}

// EmitHistory replays active-path entries from the event log as egress events.
func (e *KernelEngine) EmitHistory(egress contracts.EgressSink) {
	e.EmitHistoryRange(egress, 0, len(e.EventLog.ActivePath()))
}

// EmitHistoryRange replays active-path entries from offset up to offset+limit.
func (e *KernelEngine) EmitHistoryRange(egress contracts.EgressSink, offset, limit int) (total int, shown int) {
	entries := e.EventLog.ActivePath()
	total = len(entries)
	start := offset
	if start < 0 {
		start = 0
	}
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}
	for i := start; i < end; i++ {
		egress.OnEvent(entries[i])
	}
	return total, end - start
}

func (e *KernelEngine) renderAssistantDelta(startIndex int) string {
	entries := e.EventLog.Entries()
	var lines []string
	for i := startIndex; i < len(entries); i++ {
		entry := entries[i]
		t, _ := entry["type"].(string)
		if t != contracts.KernelEventTypeMessage {
			continue
		}
		msg, _ := entry["message"].(map[string]any)
		if msg == nil {
			continue
		}
		role, _ := msg["role"].(string)
		if role != "assistant" {
			continue
		}
		content, _ := msg["content"].([]any)
		for _, block := range content {
			bm, ok := block.(map[string]any)
			if !ok {
				continue
			}
			if bm["type"] == "text" {
				text, _ := bm["text"].(string)
				if text != "" {
					lines = append(lines, text)
				}
			}
		}
	}
	return strings.Join(lines, "\n")
}

func (e *KernelEngine) modelMetadata(startIndex int) map[string]any {
	entries := e.EventLog.Entries()
	metadata := make(map[string]any)
	for i := startIndex; i < len(entries); i++ {
		entry := entries[i]
		t, _ := entry["type"].(string)
		if t != contracts.KernelEventTypeMessage {
			continue
		}
		msg, _ := entry["message"].(map[string]any)
		if msg == nil {
			continue
		}
		if role, _ := msg["role"].(string); role != "assistant" {
			continue
		}
		if model, ok := msg["model"].(string); ok && model != "" {
			metadata["model"] = model
		}
		if usage, ok := msg["usage"]; ok {
			metadata["usage"] = usage
		}
	}
	return metadata
}

func (e *KernelEngine) runOneIngress(ingress string, egress contracts.EgressSink) (bool, string, int, error) {
	contextStart := len(e.EventLog.Entries())

	promptResult := PromptSubmitResult{Prompt: ingress}
	if e.Runner != nil {
		promptResult = e.Runner.InvokeUserPromptSubmit(ingress)
	}
	if promptResult.Blocked {
		reason := promptResult.Reason
		if reason == "" {
			reason = "prompt blocked by hook"
		}
		if err := e.EventLog.AppendMessage(map[string]any{
			"role":         "assistant",
			"content":      []any{map[string]any{"type": "text", "text": reason}},
			"stopReason":   "blocked",
			"errorMessage": reason,
			"diagnostics":  map[string]any{"source": HookUserPromptSubmit},
		}); err != nil {
			return false, "", contextStart, fmt.Errorf("append prompt block message: %w", err)
		}
		entries := e.EventLog.Entries()
		egress.OnEvent(entries[len(entries)-1])
		return false, reason, contextStart, fmt.Errorf("%s", reason)
	}

	userContent := any(promptResult.Prompt)
	if promptResult.AdditionalContext != "" {
		userContent = []any{
			map[string]any{"type": "text", "text": promptResult.Prompt},
			map[string]any{"type": "text", "text": promptResult.AdditionalContext},
		}
	}

	// Append user message as a kernel event entry
	if err := e.EventLog.AppendMessage(map[string]any{
		"role":    "user",
		"content": userContent,
	}); err != nil {
		return false, "", contextStart, fmt.Errorf("append user message: %w", err)
	}
	// Emit the user message entry
	entries := e.EventLog.Entries()
	egress.OnEvent(entries[len(entries)-1])

	compactor := NewCompactionManager(e.EventLog, e.Model, e.Model.ModelConfig(), e.Workspace.ProfileDir, e.traceKernelEvent)
	if e.Runner != nil {
		compactor.WithHooks(e.Runner.hookScripts[HookPreCompact])
	}
	if compacted, err := compactor.CompactIfNeeded(); err != nil {
		e.traceKernelEvent("compaction skipped: " + err.Error())
	} else if compacted {
		entries = e.EventLog.Entries()
		egress.OnEvent(entries[len(entries)-1])
	}

	var streamCallback func(map[string]any)
	streamCallback = func(event map[string]any) {
		egress.OnEvent(map[string]any{
			"type":       "stream_event",
			"uuid":       runtime.NewUUID(),
			"session_id": filepath.Base(e.Workspace.SessionDir),
			"event":      event,
		})
	}
	e.Model.SetStreamEventCallback(streamCallback)
	defer e.Model.SetStreamEventCallback(nil)

	if e.Runner != nil {
		previousRecorder := e.Runner.recorder
		e.Runner.recorder = newEmittingTurnRecorder(previousRecorder, e.EventLog, egress)
		defer func() {
			e.Runner.recorder = previousRecorder
		}()
	}

	shouldContinue, err := e.Runner.ExecuteTurn()

	// Overflow recovery: if the model rejected the context as too large,
	// compact once and retry the turn.
	if err != nil && isContextOverflow(err) {
		e.traceKernelEvent("overflow detected, attempting compact-and-retry")
		if compacted, compErr := compactor.CompactNow(); compErr == nil && compacted {
			shouldContinue, err = e.Runner.ExecuteTurn()
		} else if compErr != nil {
			e.traceKernelEvent("overflow compaction failed: " + compErr.Error())
		}
	}

	return shouldContinue, e.renderAssistantDelta(contextStart), contextStart, err
}

type IngressResult struct {
	Event *contracts.IngressEvent
	Err   error
}

func (e *KernelEngine) modelContextWindow(model string) int {
	if e.Model != nil {
		if metadata, err := e.Model.ModelMetadata(model); err == nil && metadata.ContextWindow > 0 {
			return metadata.ContextWindow
		}
		cfg := e.Model.ModelConfig()
		if cfg.Compaction.ContextWindow > 0 {
			return cfg.Compaction.ContextWindow
		}
	}
	return 0
}
