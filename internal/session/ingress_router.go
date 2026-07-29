package session

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"relay/internal/contracts"
	"relay/internal/runtime"
)

// RunIngressEventLoop processes ingress events and drives the session loop.
func (e *KernelEngine) RunIngressEventLoop(egress contracts.EgressSink, input <-chan IngressResult) {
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

	type turnResult struct {
		evt            *contracts.IngressEvent
		shouldContinue bool
		rendered       string
		err            error
		durationMs     int64
	}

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
		aborted := errors.Is(result.err, errTurnAborted)
		if result.err != nil && !aborted {
			egress.OnEvent(withRequestID(result.evt, map[string]any{
				"type":       "error",
				"uuid":       runtime.NewUUID(),
				"session_id": sessionID,
				"subtype":    "model_error",
				"message":    result.err.Error(),
				"is_error":   true,
			}))
		}
		subtype := "success"
		if aborted {
			subtype = "aborted"
		}

		egress.OnEvent(withRequestID(result.evt, map[string]any{
			"type":        "result",
			"subtype":     subtype,
			"uuid":        runtime.NewUUID(),
			"session_id":  sessionID,
			"result":      result.rendered,
			"duration_ms": result.durationMs,
			"is_error":    result.err != nil,
		}))

		if aborted {
			return true
		}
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
			if in.Err != nil {
				egress.OnEvent(map[string]any{
					"type":       "error",
					"uuid":       runtime.NewUUID(),
					"session_id": sessionID,
					"subtype":    "ingress_parse_error",
					"message":    in.Err.Error(),
					"is_error":   true,
				})
				continue
			}
			evt := in.Event
			if evt == nil {
				continue
			}

			switch evt.Type {
			case contracts.IngressTypePrompt:
				if strings.TrimSpace(evt.Content) == "" {
					continue
				}
				if turnDone != nil || (e.Runner != nil && e.Runner.IsRunning()) {
					egress.OnEvent(busyEvent(evt, sessionID, "turn already running"))
					continue
				}
				startTurn(evt)

			case contracts.IngressTypeHistory:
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
				var steered bool
				var err error
				deadline := time.Now().Add(250 * time.Millisecond)
				for {
					steered, err = e.Runner.Steer(evt.Content)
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

			default:
				egress.OnEvent(withRequestID(evt, map[string]any{
					"type":       "error",
					"uuid":       runtime.NewUUID(),
					"session_id": sessionID,
					"subtype":    "unknown_ingress_type",
					"message":    fmt.Sprintf("unknown input frame type: %s", evt.Type),
					"is_error":   true,
				}))
			}
		}
	}

	egress.Flush()
}

// RunStdinWorkerLoopJSON runs the long-lived JSONL worker loop.
// Ingress is JSONL: {"type":"prompt","content":"..."} or {"type":"history","offset":0,"limit":50}.
func (e *KernelEngine) RunStdinWorkerLoopJSON(egress contracts.EgressSink) {
	input := make(chan IngressResult, 16)
	go func() {
		defer close(input)
		for {
			evt, err := e.StdinReader.NextJSONEvent()
			if err != nil {
				if err == io.EOF {
					return
				}
				input <- IngressResult{Err: err}
				continue
			}
			input <- IngressResult{Event: evt}
		}
	}()
	e.RunIngressEventLoop(egress, input)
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
