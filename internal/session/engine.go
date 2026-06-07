package session

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"relay-go/internal/contracts"
	"relay-go/internal/lifecycle"
	"relay-go/internal/provider"
	"relay-go/internal/runtime"
	"relay-go/internal/storage"
)

// KernelEngine is the session bootstrap and runtime factory. It owns the workspace,
// event log, tool registry, provider, and orchestrator for a single session.
type KernelEngine struct {
	Workspace    *Workspace
	EventLog     *storage.KernelEventLog
	Provider     streamProvider
	Tools        *SessionToolRegistry
	Orchestrator *TurnOrchestrator
	StdinReader  *StdinIngressReader
}

type streamProvider interface {
	contracts.ProviderProtocol
	SetStreamEventCallback(func(map[string]any))
	ModelConfig() contracts.ModelConfig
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

// Init starts tool runtimes and creates the provider and orchestrator.
func (e *KernelEngine) Init() error {
	tools, err := NewSessionToolRegistry(e.Workspace)
	if err != nil {
		return fmt.Errorf("init tool registry: %w", err)
	}
	e.Tools = tools

	streamStore, err := storage.NewAppendOnlyRecordStore(e.Workspace.ProviderStreamFile)
	if err != nil {
		tools.Close()
		return fmt.Errorf("create stream store: %w", err)
	}

	p, err := provider.NewGatewayProvider(
		e.Workspace.ModelConfigFile,
		e.Workspace.SystemFile,
		e.EventLog,
		streamStore,
		e.Workspace.ProviderDir,
		e.Tools.Definitions,
	)
	if err != nil {
		tools.Close()
		return fmt.Errorf("init provider: %w", err)
	}
	e.Provider = p

	e.Orchestrator = NewTurnOrchestrator(
		e.Workspace,
		e.EventLog,
		e.Provider,
		e.Tools,
		e.StdinReader.ExportHandoffEnv,
	)
	return nil
}

// Close shuts down tool runtimes.
func (e *KernelEngine) Close() {
	if e.Tools != nil {
		e.Tools.Close()
		e.Tools = nil
	}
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

	// Append user message as a kernel event entry
	if err := e.EventLog.AppendMessage(map[string]any{
		"role":    "user",
		"content": ingress,
	}); err != nil {
		return false, "", contextStart, fmt.Errorf("append user message: %w", err)
	}
	// Emit the user message entry
	entries := e.EventLog.Entries()
	egress.OnEvent(entries[len(entries)-1])
	emitFrom := contextStart + 1

	compactor := NewCompactionManager(e.EventLog, e.Provider, e.Provider.ModelConfig(), e.Workspace.ProfileDir, e.traceKernelEvent)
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

	shouldContinue, err := e.Orchestrator.ExecuteTurn()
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

// RunStdinWorkerLoopJSON runs the long-lived stdin worker loop in JSON mode.
// Ingress is NDJSON: {"type":"ingress","content":"..."} or {"type":"replay","offset":0,"limit":50}.
// History is NOT emitted on startup — the UI must request it via replay.
func (e *KernelEngine) RunStdinWorkerLoopJSON(egress contracts.EgressSink, firstIngress string) {
	turnCtx := runtime.Begin()
	defer turnCtx.End()

	sessionID := filepath.Base(e.Workspace.SessionDir)

	// Emit session header
	egress.OnEvent(e.EventLog.Header())

	// Signal readiness
	egress.OnEvent(map[string]any{
		"type":       contracts.EgressTypeReady,
		"uuid":       runtime.NewUUID(),
		"session_id": sessionID,
	})
	if e.Orchestrator != nil {
		e.Orchestrator.SetApprovalIO(e.StdinReader.NextJSONEvent, egress)
		defer e.Orchestrator.SetApprovalIO(nil, nil)
	}

	// Process firstIngress from CLI args if present
	pendingFirst := firstIngress
	if strings.TrimSpace(pendingFirst) == "" {
		pendingFirst = ""
	}

loop:
	for {
		var evt *contracts.IngressEvent
		if pendingFirst != "" {
			evt = &contracts.IngressEvent{
				Type:    contracts.IngressTypeIngress,
				Content: pendingFirst,
			}
			pendingFirst = ""
		} else {
			var err error
			evt, err = e.StdinReader.NextJSONEvent()
			if err != nil {
				if err.Error() == "EOF" {
					break
				}
				egress.OnEvent(map[string]any{
					"type":       "error",
					"uuid":       runtime.NewUUID(),
					"session_id": sessionID,
					"subtype":    "ingress_parse_error",
					"message":    err.Error(),
					"is_error":   true,
				})
				continue
			}
		}

		switch evt.Type {
		case contracts.IngressTypeIngress:
			if strings.TrimSpace(evt.Content) == "" {
				continue
			}
			startedAt := time.Now()
			contextStart := len(e.EventLog.Entries())
			shouldContinue, rendered, _, err := e.runOneIngress(evt.Content, egress)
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
				break loop
			}

		case contracts.IngressTypeReplay:
			limit := evt.Limit
			if limit <= 0 {
				limit = 50
			}
			e.emitHistoryBatch(egress, sessionID, evt.Offset, limit)

		case contracts.IngressTypeTree:
			e.emitTree(egress, sessionID)

		case contracts.IngressTypeRewind:
			if err := e.handleRewind(evt, egress, sessionID); err != nil {
				egress.OnEvent(map[string]any{
					"type":       "error",
					"uuid":       runtime.NewUUID(),
					"session_id": sessionID,
					"subtype":    "rewind_error",
					"message":    err.Error(),
					"is_error":   true,
				})
			}
			egress.OnEvent(map[string]any{
				"type":       contracts.EgressTypeReady,
				"uuid":       runtime.NewUUID(),
				"session_id": sessionID,
			})

		case contracts.IngressTypeEdit:
			if err := e.handleEdit(evt, egress, sessionID); err != nil {
				egress.OnEvent(map[string]any{
					"type":       "error",
					"uuid":       runtime.NewUUID(),
					"session_id": sessionID,
					"subtype":    "edit_error",
					"message":    err.Error(),
					"is_error":   true,
				})
			}
			egress.OnEvent(map[string]any{
				"type":       contracts.EgressTypeReady,
				"uuid":       runtime.NewUUID(),
				"session_id": sessionID,
			})

		case contracts.IngressTypeFork:
			if err := e.handleFork(evt, egress, sessionID); err != nil {
				egress.OnEvent(map[string]any{
					"type":       "error",
					"uuid":       runtime.NewUUID(),
					"session_id": sessionID,
					"subtype":    "fork_error",
					"message":    err.Error(),
					"is_error":   true,
				})
			}
			egress.OnEvent(map[string]any{
				"type":       contracts.EgressTypeReady,
				"uuid":       runtime.NewUUID(),
				"session_id": sessionID,
			})

		case contracts.IngressTypeAbort:
			aborted := false
			if e.Orchestrator != nil {
				aborted = e.Orchestrator.Abort()
			}
			egress.OnEvent(map[string]any{
				"type":       "abort",
				"uuid":       runtime.NewUUID(),
				"session_id": sessionID,
				"aborted":    aborted,
			})
			egress.OnEvent(map[string]any{
				"type":       contracts.EgressTypeReady,
				"uuid":       runtime.NewUUID(),
				"session_id": sessionID,
			})

		case contracts.IngressTypeSessionInfo:
			if err := e.handleSessionInfo(evt, egress); err != nil {
				egress.OnEvent(map[string]any{
					"type":       "error",
					"uuid":       runtime.NewUUID(),
					"session_id": sessionID,
					"subtype":    "session_info_error",
					"message":    err.Error(),
					"is_error":   true,
				})
			}
			egress.OnEvent(map[string]any{
				"type":       contracts.EgressTypeReady,
				"uuid":       runtime.NewUUID(),
				"session_id": sessionID,
			})

		case contracts.IngressTypeModelChange:
			if err := e.handleModelChange(evt, egress); err != nil {
				egress.OnEvent(map[string]any{
					"type":       "error",
					"uuid":       runtime.NewUUID(),
					"session_id": sessionID,
					"subtype":    "model_change_error",
					"message":    err.Error(),
					"is_error":   true,
				})
			}
			egress.OnEvent(map[string]any{
				"type":       contracts.EgressTypeReady,
				"uuid":       runtime.NewUUID(),
				"session_id": sessionID,
			})

		case contracts.IngressTypeOptionsChange:
			if err := e.handleModelOptionsChange(evt, egress); err != nil {
				egress.OnEvent(map[string]any{
					"type":       "error",
					"uuid":       runtime.NewUUID(),
					"session_id": sessionID,
					"subtype":    "model_options_change_error",
					"message":    err.Error(),
					"is_error":   true,
				})
			}
			egress.OnEvent(map[string]any{
				"type":       contracts.EgressTypeReady,
				"uuid":       runtime.NewUUID(),
				"session_id": sessionID,
			})

		case contracts.IngressTypeToolApproval:
			if err := e.handleToolApproval(evt, egress); err != nil {
				egress.OnEvent(map[string]any{
					"type":       "error",
					"uuid":       runtime.NewUUID(),
					"session_id": sessionID,
					"subtype":    "tool_approval_error",
					"message":    err.Error(),
					"is_error":   true,
				})
			}
			egress.OnEvent(map[string]any{
				"type":       contracts.EgressTypeReady,
				"uuid":       runtime.NewUUID(),
				"session_id": sessionID,
			})

		default:
			egress.OnEvent(map[string]any{
				"type":       "error",
				"uuid":       runtime.NewUUID(),
				"session_id": sessionID,
				"subtype":    "unknown_ingress_type",
				"message":    fmt.Sprintf("unknown ingress event type: %s", evt.Type),
				"is_error":   true,
			})
		}
	}

	egress.Flush()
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
		if summary, details, err := compactor.SummarizeBranch(oldLeafID, leafTargetID); err != nil {
			e.traceKernelEvent("branch summary skipped: " + err.Error())
		} else if strings.TrimSpace(summary) != "" {
			if _, err := e.EventLog.SetLeaf(leafTargetID); err != nil {
				return err
			}
			leafEntry := e.EventLog.Entries()[len(e.EventLog.Entries())-1]
			egress.OnEvent(leafEntry)
			if err := e.EventLog.AppendBranchSummary(summary, oldLeafID, details); err != nil {
				return err
			}
			egress.OnEvent(e.EventLog.Entries()[len(e.EventLog.Entries())-1])
			e.emitTree(egress, sessionID)
			return nil
		}
	}
	entry, err := e.EventLog.SetLeaf(leafTargetID)
	if err != nil {
		return err
	}
	egress.OnEvent(entry)
	e.emitTree(egress, sessionID)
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
	egress.OnEvent(leafEntry)
	egress.OnEvent(map[string]any{
		"type":       contracts.EgressTypeEdit,
		"uuid":       runtime.NewUUID(),
		"session_id": sessionID,
		"entryId":    targetID,
		"parentId":   parentID,
		"content":    msg["content"],
	})
	e.emitTree(egress, sessionID)
	return nil
}

func (e *KernelEngine) handleFork(evt *contracts.IngressEvent, egress contracts.EgressSink, sessionID string) error {
	targetID := strings.TrimSpace(evt.TargetID)
	if targetID == "" {
		targetID = strings.TrimSpace(evt.EntryID)
	}
	result, err := e.forkSession(targetID)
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
	egress.OnEvent(event)
	return nil
}

func (e *KernelEngine) handleModelChange(evt *contracts.IngressEvent, egress contracts.EgressSink) error {
	if err := e.EventLog.AppendModelChange(evt.Model, e.modelContextWindow(evt.Model)); err != nil {
		return err
	}
	entries := e.EventLog.Entries()
	egress.OnEvent(entries[len(entries)-1])
	return nil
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

func (e *KernelEngine) handleModelOptionsChange(evt *contracts.IngressEvent, egress contracts.EgressSink) error {
	if err := e.EventLog.AppendModelOptionsChange(evt.Options); err != nil {
		return err
	}
	entries := e.EventLog.Entries()
	egress.OnEvent(entries[len(entries)-1])
	return nil
}

func (e *KernelEngine) handleToolApproval(evt *contracts.IngressEvent, egress contracts.EgressSink) error {
	if evt.Approved == nil {
		return fmt.Errorf("tool approval missing approved")
	}
	if err := e.EventLog.AppendToolApproval(evt.ToolCallID, "", *evt.Approved, evt.Reason); err != nil {
		return err
	}
	entries := e.EventLog.Entries()
	egress.OnEvent(entries[len(entries)-1])
	return nil
}

func (e *KernelEngine) handleSessionInfo(evt *contracts.IngressEvent, egress contracts.EgressSink) error {
	if err := e.EventLog.AppendSessionInfo(evt.Name); err != nil {
		return err
	}
	entries := e.EventLog.Entries()
	egress.OnEvent(entries[len(entries)-1])
	return nil
}

func (e *KernelEngine) emitTree(egress contracts.EgressSink, sessionID string) {
	egress.OnEvent(map[string]any{
		"type":         contracts.EgressTypeTree,
		"uuid":         runtime.NewUUID(),
		"session_id":   sessionID,
		"activeLeafId": e.EventLog.ActiveLeafID(),
		"nodes":        e.EventLog.TreeNodes(),
	})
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

func (e *KernelEngine) emitHistoryBatch(egress contracts.EgressSink, sessionID string, offset, limit int) {
	total, shown := e.historyRangeCounts(offset, limit)
	egress.OnEvent(map[string]any{
		"type":       contracts.EgressTypeHistoryBatch,
		"uuid":       runtime.NewUUID(),
		"session_id": sessionID,
		"offset":     offset,
		"limit":      limit,
		"total":      total,
		"shown":      shown,
	})
	e.EmitHistoryRange(egress, offset, limit)
	egress.OnEvent(map[string]any{
		"type":       contracts.EgressTypeHistoryBatchEnd,
		"uuid":       runtime.NewUUID(),
		"session_id": sessionID,
	})
	egress.OnEvent(map[string]any{
		"type":       contracts.EgressTypeReady,
		"uuid":       runtime.NewUUID(),
		"session_id": sessionID,
	})
}

// RunSingleIngress runs a single turn and exits (print mode).
func (e *KernelEngine) RunSingleIngress(ingress string, egress contracts.EgressSink) {
	turnCtx := runtime.Begin()
	defer turnCtx.End()

	sessionID := filepath.Base(e.Workspace.SessionDir)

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
