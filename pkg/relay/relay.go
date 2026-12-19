// Package relay exposes Relay v3's Kolmogorov-minimal Layer 0 Core for
// in-process Go embedding with the exact same narrow waist as `relay rpc`:
// 4 verbs (Append*, Run, Abort, Checkout) and a typed EgressSink event stream.
package relay

import (
	"fmt"
	"path/filepath"
	"strings"

	"relay/internal/kernel"
	"relay/internal/profile"
	"relay/internal/trace"
)

// Public narrow-waist value types (zero internal/* type leakage, zero conversion).
type Event = kernel.Event
type Entry = kernel.Entry
type Block = kernel.Block
type Usage = kernel.Usage
type BlobRef = kernel.BlobRef
type EgressSink = kernel.EgressSink
type Delta = kernel.Delta
type ActionResult = kernel.ActionResult
type ProviderError = kernel.ProviderError
type StreamProvider = kernel.StreamProvider
type ModelRequest = kernel.ModelRequest
type ModelMessage = kernel.ModelMessage
type SessionHeader = trace.SessionHeader
type ForkResult = trace.ForkResult

// SinkFunc adapts a function to EgressSink.
type SinkFunc func(event Event)

func (f SinkFunc) Emit(event Event) { f(event) }

// ErrBusy is returned by Checkout when the kernel is actively running a turn.
var ErrBusy = kernel.ErrBusy

// ErrProfileMismatch is returned by Open when a session's immutable profile_fingerprint differs from ProfileDir.
var ErrProfileMismatch = trace.ErrProfileMismatch

// ReadyInfo summarizes the opened session state (matching the RPC `ready` frame).
type ReadyInfo struct {
	SessionID          string  `json:"session_id"`
	ProfileFingerprint string  `json:"profile_fingerprint"`
	ActiveLeafID       *string `json:"active_leaf_id"`
	ActiveBranch       string  `json:"active_branch"`
	PendingToolUses    []Block `json:"pending_tool_uses,omitempty"`
}

// OpenOptions configures an embedded Relay v3 Engine.
type OpenOptions struct {
	ProfileDir string
	SessionDir string
	Provider   StreamProvider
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
	k := kernel.New(prof, log, opts.Provider, opts.Egress)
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
		PendingToolUses:    k.PendingToolUses(),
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
	return e.k.Append(trace.Entry{
		Type:      trace.TypeObservation,
		Source:    src,
		Ephemeral: trace.BoolPtr(ephemeral),
		Content:   blocks,
	})
}

// AppendCompaction enqueues a compaction entry (summary + first_kept_id).
func (e *Engine) AppendCompaction(summary, firstKeptID string) (bool, error) {
	if strings.TrimSpace(summary) == "" {
		return false, fmt.Errorf("compaction requires non-empty summary")
	}
	return e.k.Append(trace.Entry{
		Type:        trace.TypeCompaction,
		Summary:     summary,
		FirstKeptID: strings.TrimSpace(firstKeptID),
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
func (e *Engine) PendingToolUses() []Block { return e.k.PendingToolUses() }

// WaitIdle blocks until the active kernel worker finishes.
func (e *Engine) WaitIdle() { e.k.WaitIdle() }

// Close waits for idle and closes the underlying trace log.
func (e *Engine) Close() { e.k.Close() }

// Header returns the immutable session manifest metadata.
func (e *Engine) Header() SessionHeader { return e.k.Log.Header() }

// ActivePath returns the ordered entries along the active branch from root to HEAD.
func (e *Engine) ActivePath() []Entry { return e.k.Log.ActivePath() }

// ReadBlob reads an externalized CAS blob by its sha256 hex digest.
func (e *Engine) ReadBlob(sha256Hex string) ([]byte, error) { return e.k.Log.ReadBlob(sha256Hex) }

// Fork creates a new immutable session directory from srcSessionDir (at targetID, or active leaf if empty)
// bound to newProfileDir, optionally stripping provider thinking signatures.
func Fork(srcSessionDir, dstSessionDir, targetID, newProfileDir string, stripThinking bool) (ForkResult, error) {
	return trace.Fork(srcSessionDir, dstSessionDir, targetID, newProfileDir, stripThinking)
}
