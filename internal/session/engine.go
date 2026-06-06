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

// EmitHistory replays all entries from the event log as egress events.
func (e *KernelEngine) EmitHistory(egress contracts.EgressSink) {
	e.EmitHistoryRange(egress, 0, len(e.EventLog.Entries()))
}

// EmitHistoryRange replays entries from offset up to offset+limit.
func (e *KernelEngine) EmitHistoryRange(egress contracts.EgressSink, offset, limit int) (total int, shown int) {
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

	compactor := NewCompactionManager(e.EventLog, e.Provider, e.Provider.ModelConfig(), e.traceKernelEvent)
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
	entries = e.EventLog.Entries()
	for i := emitFrom; i < len(entries); i++ {
		egress.OnEvent(entries[i])
	}

	return shouldContinue, e.renderAssistantDelta(contextStart), contextStart, err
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
