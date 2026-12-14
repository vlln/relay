// Package relay exposes Relay v3's Kolmogorov-minimal Layer 0 Core for
// in-process Go embedding with the exact same narrow waist as `relay rpc`:
// 4 verbs (Append*, Run, Abort, Checkout) and an EgressSink event stream.
package relay

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"relay/internal/kernel"
	"relay/internal/profile"
	"relay/internal/provider"
	"relay/internal/trace"
)

// EgressSink receives thread-safe kernel egress events (delta, trace, turn_end, error).
type EgressSink = kernel.EgressSink

// SinkFunc adapts a function to EgressSink.
type SinkFunc func(event map[string]any)

func (f SinkFunc) Emit(event map[string]any) { f(event) }

// ErrBusy is returned by Checkout when the kernel is actively running a turn.
var ErrBusy = kernel.ErrBusy

// Block mirrors an observation content block at the narrow-waist boundary.
type Block struct {
	Type      string `json:"type"`
	Text      string `json:"text,omitempty"`
	ToolUseID string `json:"tool_use_id,omitempty"`
	Content   string `json:"content,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	Label     string `json:"label,omitempty"`
}

// PendingTool describes an unresolved tool_use on the active leaf.
type PendingTool struct {
	ID    string         `json:"id"`
	Name  string         `json:"name"`
	Input map[string]any `json:"input,omitempty"`
}

// ReadyInfo summarizes the opened session state (matching the RPC `ready` frame).
type ReadyInfo struct {
	SessionID          string        `json:"session_id"`
	ProfileFingerprint string        `json:"profile_fingerprint"`
	ActiveLeafID       *string       `json:"active_leaf_id"`
	ActiveBranch       string        `json:"active_branch"`
	PendingToolUses    []PendingTool `json:"pending_tool_uses,omitempty"`
}

// OpenOptions configures an embedded Relay v3 Engine.
type OpenOptions struct {
	ProfileDir string
	SessionDir string
	Egress     EgressSink
}

// Engine is an embedded Relay v3 Layer 0 Core instance.
type Engine struct {
	k *kernel.Kernel
}

// Open loads the EffectiveProfile, opens or creates the AHS v4 session directory,
// and returns an embedded Engine with its initial ReadyInfo.
func Open(opts OpenOptions) (*Engine, ReadyInfo, error) {
	if opts.ProfileDir == "" || opts.SessionDir == "" {
		return nil, ReadyInfo{}, fmt.Errorf("relay.Open requires ProfileDir and SessionDir")
	}
	prof, err := profile.Load(opts.ProfileDir)
	if err != nil {
		return nil, ReadyInfo{}, err
	}
	sessionID := filepath.Base(opts.SessionDir)
	log, err := trace.OpenOrCreate(opts.SessionDir, sessionID, prof.Fingerprint)
	if err != nil {
		return nil, ReadyInfo{}, err
	}
	sink := opts.Egress
	if sink != nil {
		sink = normalizedSink{inner: sink}
	}
	k := kernel.New(prof, log, provider.NewClient(prof), sink)
	hdr := log.Header()
	e := &Engine{k: k}
	var leafPtr *string
	if id := log.ActiveLeafID(); id != "" {
		leafPtr = &id
	}
	ready := ReadyInfo{
		SessionID:          hdr.ID,
		ProfileFingerprint: hdr.ProfileFingerprint,
		ActiveLeafID:       leafPtr,
		ActiveBranch:       log.ActiveBranch(),
		PendingToolUses:    e.PendingToolUses(),
	}
	return e, ready, nil
}

// AppendObservation enqueues an observation entry (source defaults to "user").
func (e *Engine) AppendObservation(source string, ephemeral bool, blocks []Block) (bool, error) {
	src := strings.TrimSpace(source)
	if src == "" {
		src = trace.SourceUser
	}
	if len(blocks) == 0 {
		return false, fmt.Errorf("observation requires non-empty blocks")
	}
	tblocks := make([]trace.Block, len(blocks))
	for i, b := range blocks {
		tblocks[i] = trace.Block{
			Type:      b.Type,
			Text:      b.Text,
			ToolUseID: b.ToolUseID,
			Content:   b.Content,
			IsError:   b.IsError,
			MediaType: b.MediaType,
			Data:      b.Data,
			Label:     b.Label,
		}
	}
	return e.k.Append(trace.Entry{
		Type:      trace.TypeObservation,
		Source:    src,
		Ephemeral: trace.BoolPtr(ephemeral),
		Content:   tblocks,
	})
}

// AppendCompaction enqueues a Level-1 (fold_before_id) or Level-2 (summary + first_kept_id) compaction entry.
func (e *Engine) AppendCompaction(summary, firstKeptID, foldBeforeID string) (bool, error) {
	foldID := strings.TrimSpace(foldBeforeID)
	if strings.TrimSpace(summary) == "" && foldID == "" {
		return false, fmt.Errorf("compaction requires non-empty summary or fold_before_id")
	}
	return e.k.Append(trace.Entry{
		Type:         trace.TypeCompaction,
		Summary:      summary,
		FirstKeptID:  strings.TrimSpace(firstKeptID),
		FoldBeforeID: foldID,
	})
}

// Run idempotently triggers an inference step; returns true if already running.
func (e *Engine) Run() bool { return e.k.Run() }

// Abort cancels an in-flight inference step; returns true if a run was active.
func (e *Engine) Abort() bool { return e.k.Abort() }

// Checkout switches HEAD to targetID (or mints a new root branch when targetID is nil).
func (e *Engine) Checkout(targetID *string) (*string, string, error) {
	if err := e.k.Checkout(targetID); err != nil {
		return nil, "", err
	}
	var leafPtr *string
	if id := e.k.Log.ActiveLeafID(); id != "" {
		leafPtr = &id
	}
	return leafPtr, e.k.Log.ActiveBranch(), nil
}

// PendingToolUses returns any unresolved tool_use blocks on the active leaf.
func (e *Engine) PendingToolUses() []PendingTool {
	raw := e.k.PendingToolUses()
	if len(raw) == 0 {
		return nil
	}
	out := make([]PendingTool, len(raw))
	for i, b := range raw {
		out[i] = PendingTool{ID: b.ID, Name: b.Name, Input: b.Input}
	}
	return out
}

// WaitIdle blocks until the active kernel worker finishes.
func (e *Engine) WaitIdle() { e.k.WaitIdle() }

// Close waits for idle and closes the underlying trace log.
func (e *Engine) Close() { e.k.Close() }

type normalizedSink struct{ inner EgressSink }

func (s normalizedSink) Emit(event map[string]any) {
	switch event["type"] {
	case "trace", "turn_end":
		if b, err := json.Marshal(event); err == nil {
			var norm map[string]any
			if json.Unmarshal(b, &norm) == nil {
				s.inner.Emit(norm)
				return
			}
		}
	}
	s.inner.Emit(event)
}
