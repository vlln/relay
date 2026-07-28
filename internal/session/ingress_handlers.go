package session

import (
	"fmt"
	"reflect"
	"regexp"
	"strings"

	"relay/internal/contracts"
	"relay/internal/runtime"
)

// ── Ingress event handlers ──────────────────────────────────────────────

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
		compactor := NewCompactionManager(e.EventLog, e.Model, e.Model.ModelConfig(), e.Workspace.ProfileDir, e.traceKernelEvent)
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
	result, err := e.ForkSession("")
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

// ── Context overflow detection ──────────────────────────────────────────

var overflowPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)prompt is too long`),
	regexp.MustCompile(`(?i)exceeds the context window`),
	regexp.MustCompile(`(?i)input token count.*exceeds the maximum`),
	regexp.MustCompile(`(?i)reduce the length of the messages`),
	regexp.MustCompile(`(?i)maximum context length is \d+ tokens`),
	regexp.MustCompile(`(?i)context_length_exceeded`),
	regexp.MustCompile(`(?i)too many tokens`),
	regexp.MustCompile(`(?i)token limit exceeded`),
	regexp.MustCompile(`(?i)request_too_large`),
}

func isContextOverflow(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, p := range overflowPatterns {
		if p.MatchString(msg) {
			return true
		}
	}
	return false
}
