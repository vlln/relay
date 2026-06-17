package session

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"relay-go/internal/contracts"
	"relay-go/internal/lifecycle"
	"relay-go/internal/provider"
	"relay-go/internal/runtime"
	"relay-go/internal/storage"
)

// KernelEngine is the session bootstrap and runtime factory. It owns the workspace,
// event log, tool registry, provider, and turn runner for a single session.
type KernelEngine struct {
	Workspace      *Workspace
	EventLog       *storage.KernelEventLog
	Provider       streamProvider
	Tools          *SessionToolRegistry
	Runner         *TurnRunner
	StdinReader    *StdinIngressReader
	sessionStarted bool
	sessionEnded   bool
}

type streamProvider interface {
	contracts.ProviderProtocol
	SetStreamEventCallback(func(map[string]any))
	ModelConfig() contracts.ModelConfig
}

type runContextProvider interface {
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
	eventLog, err := storage.NewKernelEventLog(ws.KernelEventsFile, sessionID, cwd)
	if err != nil {
		return nil, fmt.Errorf("create event log: %w", err)
	}

	return &KernelEngine{
		Workspace:   ws,
		EventLog:    eventLog,
		StdinReader: NewStdinIngressReader(),
	}, nil
}

// Init starts tool runtimes and creates the provider and turn runner.
func (e *KernelEngine) Init() error {
	tools, err := NewSessionToolRegistry(e.Workspace)
	if err != nil {
		return fmt.Errorf("init tool registry: %w", err)
	}
	e.Tools = tools

	streamStore, err := storage.NewAppendOnlyRecordStore(e.Workspace.KernelProviderStreamFile)
	if err != nil {
		tools.Close()
		return fmt.Errorf("create stream store: %w", err)
	}

	p, err := provider.NewGatewayProvider(
		e.Workspace.ModelConfigFile,
		e.Workspace.SystemFile,
		e.EventLog,
		streamStore,
		e.Workspace.KernelProviderLogFile,
		e.Tools.Definitions,
	)
	if err != nil {
		tools.Close()
		return fmt.Errorf("init provider: %w", err)
	}
	e.Provider = p

	e.Runner = NewTurnRunner(
		e.Workspace,
		e.EventLog,
		e.Provider,
		e.Tools,
		e.StdinReader.ExportHandoffEnv,
	)
	e.Runner.SetHookErrorRecorder(func(err error) {
		e.traceKernelEvent("hook advisory failure: " + err.Error())
	})
	return nil
}

// Close shuts down tool runtimes.
func (e *KernelEngine) Close() {
	e.invokeSessionEnd("close")
	if e.Provider != nil {
		if closer, ok := e.Provider.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
		e.Provider = nil
	}
	if e.Tools != nil {
		e.Tools.Close()
		e.Tools = nil
	}
}

func (e *KernelEngine) invokeSessionStart(source string) {
	if e.sessionStarted || e.Runner == nil || e.Provider == nil {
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
	if provider, ok := e.Provider.(runContextProvider); ok {
		provider.SetRunContext([]contracts.ContextMessage{sessionStartRunContextMessage(additional)})
	}
}

func sessionStartRunContextMessage(content string) contracts.ContextMessage {
	return contracts.ContextMessage{
		Role: "user",
		Content: []map[string]any{{
			"type":    "run_context",
			"source":  HookSessionStart,
			"content": content,
		}},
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
	f, err := os.OpenFile(e.Workspace.KernelLogFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	f.WriteString(strings.TrimRight(message, "\n") + "\n")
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

func (e *KernelEngine) providerMetadata(startIndex int) map[string]any {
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
	emitFrom := contextStart + 1

	compactor := NewCompactionManager(e.EventLog, e.Provider, e.Provider.ModelConfig(), e.Workspace.ProfileDir, e.traceKernelEvent)
	if e.Runner != nil {
		compactor.WithHooks(e.Runner.hookScripts[HookPreCompact])
	}
	if compacted, err := compactor.CompactIfNeeded(); err != nil {
		e.traceKernelEvent("compaction skipped: " + err.Error())
	} else if compacted {
		entries = e.EventLog.Entries()
		egress.OnEvent(entries[len(entries)-1])
		emitFrom = len(entries)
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
	e.Provider.SetStreamEventCallback(streamCallback)
	defer e.Provider.SetStreamEventCallback(nil)

	shouldContinue, err := e.Runner.ExecuteTurn()
	if err != nil && !hasAssistantMessageAfter(e.EventLog.Entries(), contextStart) {
		if appendErr := e.EventLog.AppendMessage(map[string]any{
			"role":         "assistant",
			"content":      []any{map[string]any{"type": "text", "text": err.Error()}},
			"stopReason":   "error",
			"errorMessage": err.Error(),
			"diagnostics":  map[string]any{"source": "kernel"},
		}); appendErr != nil {
			err = fmt.Errorf("%v; additionally failed to append assistant error message: %w", err, appendErr)
		}
	}
	entries = e.EventLog.Entries()
	for i := emitFrom; i < len(entries); i++ {
		egress.OnEvent(entries[i])
	}

	return shouldContinue, e.renderAssistantDelta(contextStart), contextStart, err
}

func hasAssistantMessageAfter(entries []map[string]any, start int) bool {
	if start < 0 {
		start = 0
	}
	for i := start; i < len(entries); i++ {
		if entries[i]["type"] != contracts.KernelEventTypeMessage {
			continue
		}
		msg, _ := entries[i]["message"].(map[string]any)
		if msg == nil {
			continue
		}
		if role, _ := msg["role"].(string); role == "assistant" {
			return true
		}
	}
	return false
}

// RunStdinWorkerLoop runs the long-lived multi-turn stdin worker loop.
func (e *KernelEngine) RunStdinWorkerLoop(egress contracts.EgressSink, firstIngress string) {
	turnCtx := runtime.Begin()
	defer turnCtx.End()

	sessionID := filepath.Base(e.Workspace.SessionDir)
	e.invokeSessionStart(e.sessionStartSource())

	// Emit session header as first event
	egress.OnEvent(e.EventLog.Header())

	// Replay existing history
	for _, entry := range e.EventLog.Entries() {
		egress.OnEvent(entry)
	}

	pendingFirst := firstIngress
	if strings.TrimSpace(pendingFirst) == "" {
		pendingFirst = ""
	}

	for {
		ingress := pendingFirst
		if ingress == "" {
			ingress = e.StdinReader.NextIngress()
		}
		pendingFirst = ""

		if ingress == "" {
			break
		}

		startedAt := time.Now()
		contextStart := len(e.EventLog.Entries())
		shouldContinue, rendered, _, err := e.runOneIngress(ingress, egress)
		durationMs := max(0, time.Since(startedAt).Milliseconds())

		if err != nil {
			egress.OnEvent(map[string]any{
				"type":       "error",
				"uuid":       runtime.NewUUID(),
				"session_id": sessionID,
				"subtype":    "provider_error",
				"message":    err.Error(),
				"is_error":   true,
			})
		}

		// Emit result event (transient turn summary)
		egress.OnEvent(map[string]any{
			"type":        "result",
			"subtype":     "success",
			"uuid":        runtime.NewUUID(),
			"session_id":  sessionID,
			"result":      rendered,
			"duration_ms": durationMs,
			"is_error":    err != nil,
		})

		_ = contextStart

		if !shouldContinue {
			break
		}
	}

	egress.Flush()
}

// RunStdinWorkerLoopJSON runs the long-lived JSONL worker loop.
// Ingress is JSONL: {"type":"prompt","content":"..."} or {"type":"history","offset":0,"limit":50}.
// History is NOT emitted on startup — the UI must request it via replay.
func (e *KernelEngine) RunStdinWorkerLoopJSON(egress contracts.EgressSink, firstIngress string) {
	turnCtx := runtime.Begin()
	defer turnCtx.End()

	sessionID := filepath.Base(e.Workspace.SessionDir)
	egress = &lockedEgressSink{sink: egress}
	e.invokeSessionStart(e.sessionStartSource())

	// Emit session header
	egress.OnEvent(e.EventLog.Header())

	// Signal readiness
	egress.OnEvent(map[string]any{
		"type":       contracts.EgressTypeReady,
		"uuid":       runtime.NewUUID(),
		"session_id": sessionID,
	})

	type stdinResult struct {
		evt *contracts.IngressEvent
		err error
	}
	type turnResult struct {
		evt            *contracts.IngressEvent
		shouldContinue bool
		rendered       string
		err            error
		durationMs     int64
	}

	input := make(chan stdinResult, 16)
	go func() {
		defer close(input)
		if strings.TrimSpace(firstIngress) != "" {
			input <- stdinResult{evt: &contracts.IngressEvent{
				Type:    contracts.IngressTypePrompt,
				Content: firstIngress,
			}}
		}
		for {
			evt, err := e.StdinReader.NextJSONEvent()
			if err != nil {
				if err == io.EOF {
					return
				}
				input <- stdinResult{err: err}
				continue
			}
			input <- stdinResult{evt: evt}
		}
	}()

	var turnDone <-chan turnResult
	startTurn := func(evt *contracts.IngressEvent) {
		done := make(chan turnResult, 1)
		turnDone = done
		go func() {
			startedAt := time.Now()
			shouldContinue, rendered, _, err := e.runOneIngress(evt.Content, egress)
			done <- turnResult{
				evt:            evt,
				shouldContinue: shouldContinue,
				rendered:       rendered,
				err:            err,
				durationMs:     max(0, time.Since(startedAt).Milliseconds()),
			}
		}()
	}

	finishTurn := func(result turnResult) bool {
		if result.err != nil {
			egress.OnEvent(withRequestID(result.evt, map[string]any{
				"type":       "error",
				"uuid":       runtime.NewUUID(),
				"session_id": sessionID,
				"subtype":    "provider_error",
				"message":    result.err.Error(),
				"is_error":   true,
			}))
		}

		egress.OnEvent(withRequestID(result.evt, map[string]any{
			"type":        "result",
			"subtype":     "success",
			"uuid":        runtime.NewUUID(),
			"session_id":  sessionID,
			"result":      result.rendered,
			"duration_ms": result.durationMs,
			"is_error":    result.err != nil,
		}))

		return result.shouldContinue
	}

loop:
	for {
		select {
		case result := <-turnDone:
			turnDone = nil
			if !finishTurn(result) {
				break loop
			}
			continue
		case in, ok := <-input:
			if !ok {
				if turnDone != nil {
					result := <-turnDone
					turnDone = nil
					if !finishTurn(result) {
						break loop
					}
				}
				break loop
			}
			if in.err != nil {
				egress.OnEvent(map[string]any{
					"type":       "error",
					"uuid":       runtime.NewUUID(),
					"session_id": sessionID,
					"subtype":    "ingress_parse_error",
					"message":    in.err.Error(),
					"is_error":   true,
				})
				continue
			}
			evt := in.evt
			if evt == nil {
				continue
			}

			switch evt.Type {
			case contracts.IngressTypePrompt, contracts.IngressTypeIngress:
				if strings.TrimSpace(evt.Content) == "" {
					continue
				}
				if turnDone != nil || (e.Runner != nil && e.Runner.IsRunning()) {
					egress.OnEvent(busyEvent(evt, sessionID, "turn already running"))
					continue
				}
				startTurn(evt)

			case contracts.IngressTypeHistory, contracts.IngressTypeReplay:
				limit := evt.Limit
				if limit <= 0 {
					limit = 50
				}
				e.emitHistoryBatch(evt, egress, sessionID, evt.Offset, limit)

			case contracts.IngressTypeTree:
				e.emitTreeForRequest(evt, egress, sessionID)

			case contracts.IngressTypeRewind:
				if turnDone != nil {
					egress.OnEvent(busyEvent(evt, sessionID, "turn already running"))
					continue
				}
				if err := e.handleRewind(evt, egress, sessionID); err != nil {
					egress.OnEvent(withRequestID(evt, map[string]any{
						"type":       "error",
						"uuid":       runtime.NewUUID(),
						"session_id": sessionID,
						"subtype":    "rewind_error",
						"message":    err.Error(),
						"is_error":   true,
					}))
				}
				egress.OnEvent(readyEvent(evt, sessionID))

			case contracts.IngressTypeNavigate:
				if turnDone != nil {
					egress.OnEvent(busyEvent(evt, sessionID, "turn already running"))
					continue
				}
				if err := e.handleNavigate(evt, egress, sessionID); err != nil {
					egress.OnEvent(withRequestID(evt, map[string]any{
						"type":       "error",
						"uuid":       runtime.NewUUID(),
						"session_id": sessionID,
						"subtype":    "navigate_error",
						"message":    err.Error(),
						"is_error":   true,
					}))
				}
				egress.OnEvent(readyEvent(evt, sessionID))

			case contracts.IngressTypeEdit:
				if turnDone != nil {
					egress.OnEvent(busyEvent(evt, sessionID, "turn already running"))
					continue
				}
				if err := e.handleEdit(evt, egress, sessionID); err != nil {
					egress.OnEvent(withRequestID(evt, map[string]any{
						"type":       "error",
						"uuid":       runtime.NewUUID(),
						"session_id": sessionID,
						"subtype":    "edit_error",
						"message":    err.Error(),
						"is_error":   true,
					}))
				}
				egress.OnEvent(readyEvent(evt, sessionID))

			case contracts.IngressTypeFork:
				if turnDone != nil {
					egress.OnEvent(busyEvent(evt, sessionID, "turn already running"))
					continue
				}
				if err := e.handleFork(evt, egress, sessionID); err != nil {
					egress.OnEvent(withRequestID(evt, map[string]any{
						"type":       "error",
						"uuid":       runtime.NewUUID(),
						"session_id": sessionID,
						"subtype":    "fork_error",
						"message":    err.Error(),
						"is_error":   true,
					}))
				}
				egress.OnEvent(readyEvent(evt, sessionID))

			case contracts.IngressTypeAbort:
				aborted := false
				if e.Runner != nil {
					deadline := time.Now().Add(250 * time.Millisecond)
					for {
						aborted = e.Runner.Abort()
						if aborted || turnDone == nil || time.Now().After(deadline) {
							break
						}
						time.Sleep(time.Millisecond)
					}
				}
				egress.OnEvent(withRequestID(evt, map[string]any{
					"type":       "abort",
					"uuid":       runtime.NewUUID(),
					"session_id": sessionID,
					"aborted":    aborted,
				}))
				egress.OnEvent(readyEvent(evt, sessionID))

			case contracts.IngressTypeSteer:
				if turnDone == nil && (e.Runner == nil || !e.Runner.IsRunning()) {
					egress.OnEvent(busyEvent(evt, sessionID, "no running turn to steer"))
					egress.OnEvent(readyEvent(evt, sessionID))
					continue
				}
				var entry map[string]any
				var steered bool
				var err error
				deadline := time.Now().Add(250 * time.Millisecond)
				for {
					entry, steered, err = e.Runner.Steer(evt.Content)
					if err != nil || steered || turnDone == nil || time.Now().After(deadline) {
						break
					}
					time.Sleep(time.Millisecond)
				}
				if err != nil {
					egress.OnEvent(withRequestID(evt, map[string]any{
						"type":       "error",
						"uuid":       runtime.NewUUID(),
						"session_id": sessionID,
						"subtype":    "steer_error",
						"message":    err.Error(),
						"is_error":   true,
					}))
					continue
				}
				if !steered {
					egress.OnEvent(busyEvent(evt, sessionID, "no running turn to steer"))
					egress.OnEvent(readyEvent(evt, sessionID))
					continue
				}
				egress.OnEvent(trajectoryEgressEvent(evt, entry))
				egress.OnEvent(readyEvent(evt, sessionID))

			case contracts.IngressTypeConfigure:
				if turnDone != nil {
					egress.OnEvent(busyEvent(evt, sessionID, "turn already running"))
					continue
				}
				if err := e.handleConfigure(evt, egress); err != nil {
					egress.OnEvent(withRequestID(evt, map[string]any{
						"type":       "error",
						"uuid":       runtime.NewUUID(),
						"session_id": sessionID,
						"subtype":    "configure_error",
						"message":    err.Error(),
						"is_error":   true,
					}))
				}
				egress.OnEvent(readyEvent(evt, sessionID))

			case contracts.IngressTypeSessionInfo:
				if turnDone != nil {
					egress.OnEvent(busyEvent(evt, sessionID, "turn already running"))
					continue
				}
				if err := e.handleSessionInfo(evt, egress); err != nil {
					egress.OnEvent(withRequestID(evt, map[string]any{
						"type":       "error",
						"uuid":       runtime.NewUUID(),
						"session_id": sessionID,
						"subtype":    "session_info_error",
						"message":    err.Error(),
						"is_error":   true,
					}))
				}
				egress.OnEvent(readyEvent(evt, sessionID))

			case contracts.IngressTypeModelChange:
				if turnDone != nil {
					egress.OnEvent(busyEvent(evt, sessionID, "turn already running"))
					continue
				}
				if _, err := e.handleModelChange(evt, egress, evt); err != nil {
					egress.OnEvent(withRequestID(evt, map[string]any{
						"type":       "error",
						"uuid":       runtime.NewUUID(),
						"session_id": sessionID,
						"subtype":    "model_change_error",
						"message":    err.Error(),
						"is_error":   true,
					}))
				}
				egress.OnEvent(readyEvent(evt, sessionID))

			case contracts.IngressTypeOptionsChange:
				if turnDone != nil {
					egress.OnEvent(busyEvent(evt, sessionID, "turn already running"))
					continue
				}
				if _, err := e.handleModelOptionsChange(evt, egress, evt); err != nil {
					egress.OnEvent(withRequestID(evt, map[string]any{
						"type":       "error",
						"uuid":       runtime.NewUUID(),
						"session_id": sessionID,
						"subtype":    "model_options_change_error",
						"message":    err.Error(),
						"is_error":   true,
					}))
				}
				egress.OnEvent(readyEvent(evt, sessionID))

			default:
				egress.OnEvent(withRequestID(evt, map[string]any{
					"type":       "error",
					"uuid":       runtime.NewUUID(),
					"session_id": sessionID,
					"subtype":    "unknown_ingress_type",
					"message":    fmt.Sprintf("unknown ingress event type: %s", evt.Type),
					"is_error":   true,
				}))
			}
		}
	}

	egress.Flush()
}

func withRequestID(evt *contracts.IngressEvent, event map[string]any) map[string]any {
	if evt != nil && strings.TrimSpace(evt.ID) != "" {
		event["id"] = strings.TrimSpace(evt.ID)
	}
	return event
}

func trajectoryEgressEvent(evt *contracts.IngressEvent, entry map[string]any) map[string]any {
	cloned := make(map[string]any, len(entry))
	for key, value := range entry {
		cloned[key] = value
	}
	return withRequestID(evt, cloned)
}

func readyEvent(evt *contracts.IngressEvent, sessionID string) map[string]any {
	return withRequestID(evt, map[string]any{
		"type":       contracts.EgressTypeReady,
		"uuid":       runtime.NewUUID(),
		"session_id": sessionID,
	})
}

func busyEvent(evt *contracts.IngressEvent, sessionID string, message string) map[string]any {
	return withRequestID(evt, map[string]any{
		"type":       contracts.EgressTypeBusy,
		"uuid":       runtime.NewUUID(),
		"session_id": sessionID,
		"message":    message,
		"is_error":   true,
	})
}

func (e *KernelEngine) handleRewind(evt *contracts.IngressEvent, egress contracts.EgressSink, sessionID string) error {
	targetID := strings.TrimSpace(evt.TargetID)
	if targetID == "" {
		targetID = strings.TrimSpace(evt.EntryID)
	}
	leafTargetID, err := e.EventLog.RewindLeafForUserMessage(targetID)
	if err != nil {
		return err
	}
	oldLeafID := e.EventLog.ActiveLeafID()
	if evt.Summarize && oldLeafID != "" && oldLeafID != leafTargetID {
		compactor := NewCompactionManager(e.EventLog, e.Provider, e.Provider.ModelConfig(), e.Workspace.ProfileDir, e.traceKernelEvent)
		if e.Runner != nil {
			compactor.WithHooks(e.Runner.hookScripts[HookPreCompact])
		}
		if summary, details, err := compactor.SummarizeBranch(oldLeafID, leafTargetID); err != nil {
			e.traceKernelEvent("branch summary skipped: " + err.Error())
		} else if strings.TrimSpace(summary) != "" {
			if _, err := e.EventLog.SetLeaf(leafTargetID); err != nil {
				return err
			}
			leafEntry := e.EventLog.Entries()[len(e.EventLog.Entries())-1]
			egress.OnEvent(trajectoryEgressEvent(evt, leafEntry))
			if err := e.EventLog.AppendBranchSummary(summary, oldLeafID, details); err != nil {
				return err
			}
			egress.OnEvent(trajectoryEgressEvent(evt, e.EventLog.Entries()[len(e.EventLog.Entries())-1]))
			e.emitTreeForRequest(evt, egress, sessionID)
			return nil
		}
	}
	entry, err := e.EventLog.SetLeaf(leafTargetID)
	if err != nil {
		return err
	}
	egress.OnEvent(trajectoryEgressEvent(evt, entry))
	e.emitTreeForRequest(evt, egress, sessionID)
	return nil
}

func (e *KernelEngine) handleNavigate(evt *contracts.IngressEvent, egress contracts.EgressSink, sessionID string) error {
	targetID := strings.TrimSpace(evt.TargetID)
	if targetID == "" {
		targetID = strings.TrimSpace(evt.EntryID)
	}
	entry, err := e.EventLog.SetLeaf(targetID)
	if err != nil {
		return err
	}
	egress.OnEvent(trajectoryEgressEvent(evt, entry))
	e.emitTreeForRequest(evt, egress, sessionID)
	return nil
}

func (e *KernelEngine) handleEdit(evt *contracts.IngressEvent, egress contracts.EgressSink, sessionID string) error {
	targetID := strings.TrimSpace(evt.TargetID)
	if targetID == "" {
		targetID = strings.TrimSpace(evt.EntryID)
	}
	entry := e.EventLog.EntryByID(targetID)
	if entry == nil {
		return fmt.Errorf("entry %s not found", targetID)
	}
	msg, _ := entry["message"].(map[string]any)
	if msg == nil {
		return fmt.Errorf("entry %s is not a message", targetID)
	}
	if role, _ := msg["role"].(string); role != "user" {
		return fmt.Errorf("entry %s is not a user message", targetID)
	}
	parentID, _ := entry["parentId"].(string)
	leafEntry, err := e.EventLog.SetLeaf(parentID)
	if err != nil {
		return err
	}
	egress.OnEvent(trajectoryEgressEvent(evt, leafEntry))
	egress.OnEvent(withRequestID(evt, map[string]any{
		"type":       contracts.EgressTypeEdit,
		"uuid":       runtime.NewUUID(),
		"session_id": sessionID,
		"entryId":    targetID,
		"parentId":   parentID,
		"content":    msg["content"],
	}))
	e.emitTreeForRequest(evt, egress, sessionID)
	return nil
}

func (e *KernelEngine) handleFork(evt *contracts.IngressEvent, egress contracts.EgressSink, sessionID string) error {
	targetID := strings.TrimSpace(evt.TargetID)
	if targetID == "" {
		targetID = strings.TrimSpace(evt.EntryID)
	}
	result, err := e.ForkSession(targetID)
	if err != nil {
		return err
	}
	event := map[string]any{
		"type":          contracts.EgressTypeFork,
		"uuid":          runtime.NewUUID(),
		"session_id":    sessionID,
		"newSessionId":  result.NewSessionID,
		"sourceEntryId": result.SourceEntryID,
		"activeLeafId":  result.ActiveLeafID,
		"idMap":         result.IDMap,
	}
	if strings.TrimSpace(evt.Title) != "" {
		event["title"] = strings.TrimSpace(evt.Title)
	}
	egress.OnEvent(withRequestID(evt, event))
	return nil
}

func (e *KernelEngine) handleConfigure(evt *contracts.IngressEvent, egress contracts.EgressSink) error {
	if strings.TrimSpace(evt.Model) == "" && isZeroModelOptions(evt.Options) {
		return fmt.Errorf("configure requires at least one configurable field")
	}
	if strings.TrimSpace(evt.Model) != "" {
		if _, err := e.handleModelChange(evt, egress, evt); err != nil {
			return err
		}
	}
	if !isZeroModelOptions(evt.Options) {
		if _, err := e.handleModelOptionsChange(evt, egress, evt); err != nil {
			return err
		}
	}
	return nil
}

func isZeroModelOptions(options contracts.ModelOptions) bool {
	return reflect.DeepEqual(options, contracts.ModelOptions{})
}

func (e *KernelEngine) handleModelChange(evt *contracts.IngressEvent, egress contracts.EgressSink, request *contracts.IngressEvent) (map[string]any, error) {
	if err := e.EventLog.AppendModelChange(evt.Model, e.modelContextWindow(evt.Model)); err != nil {
		return nil, err
	}
	entries := e.EventLog.Entries()
	event := trajectoryEgressEvent(request, entries[len(entries)-1])
	egress.OnEvent(event)
	return event, nil
}

func (e *KernelEngine) modelContextWindow(model string) int {
	if e.Provider != nil {
		if metadata, err := e.Provider.ModelMetadata(model); err == nil && metadata.ContextWindow > 0 {
			return metadata.ContextWindow
		}
		cfg := e.Provider.ModelConfig()
		if cfg.Compaction.ContextWindow > 0 {
			return cfg.Compaction.ContextWindow
		}
	}
	return 0
}

func (e *KernelEngine) handleModelOptionsChange(evt *contracts.IngressEvent, egress contracts.EgressSink, request *contracts.IngressEvent) (map[string]any, error) {
	if err := e.EventLog.AppendModelOptionsChange(evt.Options); err != nil {
		return nil, err
	}
	entries := e.EventLog.Entries()
	event := trajectoryEgressEvent(request, entries[len(entries)-1])
	egress.OnEvent(event)
	return event, nil
}

func (e *KernelEngine) handleSessionInfo(evt *contracts.IngressEvent, egress contracts.EgressSink) error {
	if err := e.EventLog.AppendSessionInfo(evt.Name); err != nil {
		return err
	}
	entries := e.EventLog.Entries()
	egress.OnEvent(trajectoryEgressEvent(evt, entries[len(entries)-1]))
	return nil
}

func (e *KernelEngine) emitTree(egress contracts.EgressSink, sessionID string) {
	e.emitTreeForRequest(nil, egress, sessionID)
}

func (e *KernelEngine) emitTreeForRequest(evt *contracts.IngressEvent, egress contracts.EgressSink, sessionID string) {
	egress.OnEvent(withRequestID(evt, map[string]any{
		"type":         contracts.EgressTypeTree,
		"uuid":         runtime.NewUUID(),
		"session_id":   sessionID,
		"activeLeafId": e.EventLog.ActiveLeafID(),
		"nodes":        e.EventLog.TreeNodes(),
	}))
}

func (e *KernelEngine) historyRangeCounts(offset, limit int) (total int, shown int) {
	entries := e.EventLog.Entries()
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
	return total, end - start
}

func (e *KernelEngine) emitHistoryBatch(evt *contracts.IngressEvent, egress contracts.EgressSink, sessionID string, offset, limit int) {
	total, shown := e.historyRangeCounts(offset, limit)
	egress.OnEvent(withRequestID(evt, map[string]any{
		"type":       contracts.EgressTypeHistoryBatch,
		"uuid":       runtime.NewUUID(),
		"session_id": sessionID,
		"offset":     offset,
		"limit":      limit,
		"total":      total,
		"shown":      shown,
	}))
	e.EmitHistoryRange(egress, offset, limit)
	egress.OnEvent(withRequestID(evt, map[string]any{
		"type":       contracts.EgressTypeHistoryBatchEnd,
		"uuid":       runtime.NewUUID(),
		"session_id": sessionID,
	}))
	egress.OnEvent(readyEvent(evt, sessionID))
}

// RunSingleIngress runs a single turn and exits (print mode).
func (e *KernelEngine) RunSingleIngress(ingress string, egress contracts.EgressSink) {
	turnCtx := runtime.Begin()
	defer turnCtx.End()

	sessionID := filepath.Base(e.Workspace.SessionDir)
	e.invokeSessionStart(e.sessionStartSource())

	// Emit session header as first event
	egress.OnEvent(e.EventLog.Header())

	// Replay existing history
	for _, entry := range e.EventLog.Entries() {
		egress.OnEvent(entry)
	}

	startedAt := time.Now()
	_, rendered, _, err := e.runOneIngress(ingress, egress)
	durationMs := max(0, time.Since(startedAt).Milliseconds())

	if err != nil {
		egress.OnEvent(map[string]any{
			"type":       "error",
			"uuid":       runtime.NewUUID(),
			"session_id": sessionID,
			"subtype":    "provider_error",
			"message":    err.Error(),
			"is_error":   true,
		})
	}

	// Emit result event
	egress.OnEvent(map[string]any{
		"type":        "result",
		"subtype":     "success",
		"uuid":        runtime.NewUUID(),
		"session_id":  sessionID,
		"result":      rendered,
		"duration_ms": durationMs,
		"is_error":    err != nil,
	})

	egress.Flush()
}

// ExecuteRefresh archives the current event log and re-execs the process.
func (e *KernelEngine) ExecuteRefresh() error {
	archiveFile := e.Workspace.KernelEventsArchiveFile()
	_ = os.Rename(e.Workspace.KernelEventsFile, archiveFile)
	f, _ := os.OpenFile(e.Workspace.KernelEventsFile, os.O_CREATE|os.O_RDONLY, 0644)
	if f != nil {
		f.Close()
	}

	extraEnv := map[string]string{
		"RELAY_SESSION_ID": sessionIDFromPath(e.Workspace.SessionDir),
		"RELAY_HOME":       os.Getenv("RELAY_HOME"),
	}
	handoffEnv := e.StdinReader.ExportHandoffEnv()
	for k, v := range handoffEnv {
		extraEnv[k] = v
	}
	return lifecycle.ReexecSelf(extraEnv)
}

func sessionIDFromPath(path string) string {
	return filepath.Base(path)
}
