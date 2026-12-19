// Package relay exposes Relay v3's Kolmogorov-minimal Layer 0 Core for
// in-process Go embedding with zero OS, filesystem, or network dependencies:
// 4 verbs (Append*, Run, Abort, Checkout) and a typed EgressSink event stream.
package relay

import (
	"fmt"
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
type Store = trace.Store
type Profile = profile.EffectiveProfile
type Manifest = profile.Manifest
type ProviderConfig = profile.ProviderConfig
type Options = profile.Options
type ToolDeclaration = profile.ToolDeclaration

// NewProfile constructs a validated, semantically fingerprinted Profile in memory.
func NewProfile(m Manifest, system string) (*Profile, error) {
	return profile.New(m, system)
}

// ParseProfile strictly decodes raw manifest.json and optional system.md bytes into a Profile.
func ParseProfile(manifestBytes, systemBytes []byte) (*Profile, error) {
	return profile.Parse(manifestBytes, systemBytes)
}

// NewMemStore creates a zero-disk in-memory causal session store.
func NewMemStore(sessionID, profileFingerprint string) Store {
	return trace.NewMemStore(sessionID, profileFingerprint)
}

// SinkFunc adapts a function to EgressSink.
type SinkFunc func(event Event)

func (f SinkFunc) Emit(event Event) { f(event) }

// ErrBusy is returned by Checkout when the kernel is actively running a turn.
var ErrBusy = kernel.ErrBusy

// ErrProfileMismatch is returned when a session store's immutable profile_fingerprint differs from the opened Profile.
var ErrProfileMismatch = trace.ErrProfileMismatch

// ReadyInfo summarizes the opened session state (matching the RPC `ready` frame).
type ReadyInfo struct {
	SessionID          string  `json:"session_id"`
	ProfileFingerprint string  `json:"profile_fingerprint"`
	ActiveLeafID       *string `json:"active_leaf_id"`
	ActiveBranch       string  `json:"active_branch"`
	PendingToolUses    []Block `json:"pending_tool_uses,omitempty"`
}

// OpenOptions configures a pure Layer 0 Engine.
// Pass a Profile (from relay.NewProfile, relay.ParseProfile, or ext/store.LoadProfile),
// a causal Store (from ext/store.OpenOrCreate, relay.NewMemStore, or a custom implementation;
// defaults to a fresh MemStore when Store is nil), and a StreamProvider.
type OpenOptions struct {
	Profile  *Profile       // required semantic profile
	Store    Store          // optional; defaults to a fresh MemStore when nil
	Provider StreamProvider // model transport implementation
	Egress   EgressSink
}

// Engine is an embedded Relay v3 Layer 0 Core instance.
type Engine struct {
	k *kernel.Kernel
}

// Open initializes a pure Layer 0 Engine over the supplied Profile, Store, and StreamProvider.
func Open(opts OpenOptions) (*Engine, ReadyInfo, error) {
	if opts.Profile == nil {
		return nil, ReadyInfo{}, fmt.Errorf("relay.Open requires Profile")
	}
	store := opts.Store
	if store == nil {
		store = trace.NewMemStore("", opts.Profile.Fingerprint)
	}
	hdr := store.Header()
	if hdr.ProfileFingerprint != "" && hdr.ProfileFingerprint != opts.Profile.Fingerprint {
		return nil, ReadyInfo{}, fmt.Errorf("%w: store=%s profile=%s", ErrProfileMismatch, hdr.ProfileFingerprint, opts.Profile.Fingerprint)
	}
	k := kernel.New(opts.Profile, store, opts.Provider, opts.Egress)
	e := &Engine{k: k}
	var leafPtr *string
	if id := store.ActiveLeafID(); id != "" {
		leafPtr = &id
	}
	ready := ReadyInfo{
		SessionID:          hdr.ID,
		ProfileFingerprint: hdr.ProfileFingerprint,
		ActiveLeafID:       leafPtr,
		ActiveBranch:       store.ActiveBranch(),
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

// AppendCompaction enqueues a compaction entry (summary + optional first_kept_id).
func (e *Engine) AppendCompaction(summary, firstKeptID string) (bool, error) {
	if strings.TrimSpace(summary) == "" {
		return false, fmt.Errorf("compaction requires non-empty summary")
	}
	return e.k.Append(trace.Entry{
		Type:        trace.TypeCompaction,
		Summary:     summary,
		FirstKeptID: firstKeptID,
	})
}

// Run schedules an inference turn (idempotent if already running).
func (e *Engine) Run() { e.k.Run() }

// Abort cancels the in-flight inference turn, if any.
func (e *Engine) Abort() { e.k.Abort() }

// Checkout moves HEAD to targetID (or mints a new root branch when targetID is nil).
// Returns ErrBusy while a turn is running.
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

// WaitIdle blocks until the currently running turn finishes.
func (e *Engine) WaitIdle() { e.k.WaitIdle() }

// PendingToolUses returns unanswered tool_use blocks at the active leaf, if any.
func (e *Engine) PendingToolUses() []Block { return e.k.PendingToolUses() }

// Header returns a snapshot of the session's immutable/branch metadata header.
func (e *Engine) Header() SessionHeader { return e.k.Log.Header() }

// ActivePath returns the chronological root-to-active-leaf trace entries.
func (e *Engine) ActivePath() []Entry { return e.k.Log.ActivePath() }

// ReadBlob reads a content-addressed blob by its 64-char hex SHA-256 digest.
func (e *Engine) ReadBlob(sha256Hex string) ([]byte, error) {
	if br, ok := e.k.Log.(trace.BlobReader); ok {
		return br.ReadBlob(sha256Hex)
	}
	return nil, fmt.Errorf("store does not support CAS blobs: %q", sha256Hex)
}

// Close aborts any active turn, waits for idle, and releases the underlying Store.
func (e *Engine) Close() { e.k.Close() }
