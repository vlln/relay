// Package kernel implements the Kolmogorov-minimal Relay v3 effect-yielding microkernel:
// 4 verbs (append, run, abort, checkout), ordered Mailbox, deterministic Project(),
// direct Provider streaming, and zero OS subprocess execution.
package kernel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"

	"relay/internal/profile"
	"relay/internal/trace"
)

var ErrBusy = errors.New("kernel is busy")

type Entry = trace.Entry
type Block = trace.Block
type Usage = trace.Usage
type BlobRef = trace.BlobRef
type ModelRequest = trace.ModelRequest
type ModelMessage = trace.ModelMessage

// Delta is a single incremental streaming chunk emitted by a StreamProvider.
type Delta struct {
	BlockIndex int    `json:"block_index"`
	BlockType  string `json:"block_type"`
	Text       string `json:"text"`
	ToolUseID  string `json:"tool_use_id,omitempty"`
	ToolName   string `json:"tool_name,omitempty"`
}

// ActionResult is the completed assistant response returned by a StreamProvider.
type ActionResult struct {
	Content    []Block
	StopReason string
	Opaque     map[string]string
	Usage      *Usage
}

// ProviderError carries transport-agnostic error classification from a StreamProvider to Layer 0.
type ProviderError struct {
	Code         string
	Message      string
	Retryable    bool
	RetryAfterMs int
}

func (e *ProviderError) Error() string { return e.Message }

// StreamProvider is the single-method inference seam injected into Layer 0 Core.
// Layer 0 never imports net/http or vendor protocols; hosts/Layer 1 provide implementations.
type StreamProvider interface {
	Stream(ctx context.Context, req ModelRequest, onDelta func(Delta)) (ActionResult, error)
}

// Event is the Kolmogorov-minimal typed egress event emitted by Kernel
// ("delta", "trace", "turn_end", "error"), matching the NDJSON wire schema 1-to-1.
type Event struct {
	Type            string  `json:"type"`
	BlockIndex      *int    `json:"block_index,omitempty"`
	BlockType       string  `json:"block_type,omitempty"`
	Text            string  `json:"text,omitempty"`
	ToolUseID       string  `json:"tool_use_id,omitempty"`
	ToolName        string  `json:"tool_name,omitempty"`
	Entry           *Entry  `json:"entry,omitempty"`
	Status          string  `json:"status,omitempty"`
	ActiveLeafID    *string `json:"active_leaf_id,omitempty"`
	PendingToolUses []Block `json:"pending_tool_uses,omitempty"`
	Error           *string `json:"error,omitempty"`
	Code            string  `json:"code,omitempty"`
	Message         string  `json:"message,omitempty"`
	Retryable       bool    `json:"retryable,omitempty"`
	RetryAfterMs    int     `json:"retry_after_ms,omitempty"`
}

// EgressSink receives thread-safe egress events emitted by the kernel.
type EgressSink interface {
	Emit(event Event)
}

type Kernel struct {
	Profile  *profile.EffectiveProfile
	Log      trace.Store
	Provider StreamProvider
	Egress   EgressSink

	mu            sync.Mutex
	running       bool
	runRequested  bool
	cancelCurrent context.CancelFunc
	workerDone    chan struct{}
	mailbox       []trace.Entry
	pumpOnce      sync.Once
	pump          *egressPump
}

func New(prof *profile.EffectiveProfile, log trace.Store, prov StreamProvider, egress EgressSink) *Kernel {
	return &Kernel{Profile: prof, Log: log, Provider: prov, Egress: egress}
}

func (k *Kernel) getPump() *egressPump {
	if k.Egress == nil {
		return nil
	}
	k.pumpOnce.Do(func() {
		k.pump = newEgressPump(k.Egress)
	})
	return k.pump
}

func (k *Kernel) emit(event Event) {
	if p := k.getPump(); p != nil {
		p.push(event)
	}
}

func (k *Kernel) flushEgress() {
	if p := k.getPump(); p != nil {
		p.flush()
	}
}

func (k *Kernel) emitTrace(entries []trace.Entry) {
	for i := range entries {
		e := entries[i]
		k.emit(Event{Type: "trace", Entry: &e})
	}
}

// PendingToolUses returns any unresolved tool_use blocks on the active leaf.
func (k *Kernel) PendingToolUses() []trace.Block {
	last, ok := k.Log.ActiveLeaf()
	if !ok || last.Type != trace.TypeAction {
		return nil
	}
	var out []trace.Block
	for _, b := range last.Content {
		if b.Type == trace.BlockToolUse {
			out = append(out, b)
		}
	}
	return out
}

// Append enqueues an observation or compaction entry. Never returns ErrBusy.
// When Idle with a tool observation arriving after awaiting_tool, commits tool_result first
// and then flushes any deferred mailbox entries to preserve tool_use -> tool_result adjacency.
func (k *Kernel) Append(entry trace.Entry) (bool, error) {
	if entry.Type != trace.TypeObservation && entry.Type != trace.TypeCompaction {
		return false, fmt.Errorf("append only accepts observation or compaction, got %q", entry.Type)
	}
	k.mu.Lock()
	if k.running {
		k.mailbox = append(k.mailbox, entry)
		k.mu.Unlock()
		return true, nil
	}
	// If active leaf is an unresolved action(tool_use), defer non-tool appends in FIFO order
	// so Layer 1's subsequent observation(source="tool") preserves tool_use -> tool_result adjacency.
	if !(entry.Type == trace.TypeObservation && entry.Source == trace.SourceTool) && len(k.PendingToolUses()) > 0 {
		k.mailbox = append(k.mailbox, entry)
		k.mu.Unlock()
		return true, nil
	}
	batch := []trace.Entry{entry}
	if entry.Type == trace.TypeObservation && entry.Source == trace.SourceTool && len(k.mailbox) > 0 {
		batch = append(batch, k.mailbox...)
		k.mailbox = nil
	}
	committed, err := k.Log.Append(batch...)
	k.mu.Unlock()
	if err != nil {
		return false, err
	}
	k.emitTrace(committed)
	k.flushEgress()
	return false, nil
}

// Run idempotently executes a single deterministic inference step and yields
// (status="completed" or "awaiting_tool") back to the host.
func (k *Kernel) Run() bool {
	k.mu.Lock()
	if k.running {
		k.runRequested = true
		k.mu.Unlock()
		return true
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	k.running, k.runRequested, k.cancelCurrent, k.workerDone = true, false, cancel, done
	k.mu.Unlock()
	go k.stepLoop(ctx, cancel, done)
	return false
}

// Abort cancels any in-flight LLM stream.
func (k *Kernel) Abort() bool {
	k.mu.Lock()
	k.runRequested = false
	cancel := k.cancelCurrent
	k.mu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

// Checkout moves active_leaf_id to targetID (nil for root). Rejected if running.
func (k *Kernel) Checkout(targetID *string) error {
	k.mu.Lock()
	if k.running {
		k.mu.Unlock()
		return ErrBusy
	}
	// Drop branch-local deferred mailbox entries when switching branches.
	k.mailbox = nil
	err := k.Log.Checkout(targetID)
	k.mu.Unlock()
	return err
}

// WaitIdle blocks until any active inference step completes and all egress events flush.
func (k *Kernel) WaitIdle() {
	k.mu.Lock()
	done := k.workerDone
	k.mu.Unlock()
	if done != nil {
		<-done
	}
	k.flushEgress()
}

// Close aborts any active step, waits for idle, closes the egress pump, and releases the session lock.
func (k *Kernel) Close() {
	k.Abort()
	k.WaitIdle()
	if k.pump != nil {
		k.pump.close()
	}
	if k.Log != nil {
		_ = k.Log.Close()
	}
}

func (k *Kernel) stepLoop(ctx context.Context, cancel context.CancelFunc, done chan struct{}) {
	defer close(done)
	defer cancel()

	finishLocked := func(status string, pendingTools []trace.Block, errMsg *string) {
		var committed []trace.Entry
		var drainErr error
		// Never drain deferred mailbox entries on awaiting_tool: tool_use -> tool_result
		// adjacency must be preserved until the host appends observation(source="tool").
		if status != "awaiting_tool" && len(k.mailbox) > 0 {
			remaining := k.mailbox
			k.mailbox = nil
			committed, drainErr = k.Log.Append(remaining...)
		}
		k.running, k.runRequested, k.cancelCurrent = false, false, nil
		leaf := k.Log.ActiveLeafID()
		k.mu.Unlock()

		k.emitTrace(committed)
		if drainErr != nil {
			msg := drainErr.Error()
			k.emit(Event{Type: "error", Code: "storage_error", Message: msg})
			if errMsg == nil {
				status = "error"
				errMsg = &msg
			}
		}
		k.emit(Event{
			Type:            "turn_end",
			Status:          status,
			ActiveLeafID:    strPtr(leaf),
			PendingToolUses: pendingTools,
			Error:           errMsg,
		})
	}
	finish := func(status string, pendingTools []trace.Block, errMsg *string) {
		k.mu.Lock()
		finishLocked(status, pendingTools, errMsg)
	}
	finishErr := func(err error) {
		msg := err.Error()
		finish("error", nil, &msg)
	}

	for {
		// Barrier 1: drain Mailbox at Step start.
		k.mu.Lock()
		pending := k.mailbox
		k.mailbox = nil
		k.mu.Unlock()
		if len(pending) > 0 {
			committed, err := k.Log.Append(pending...)
			if err != nil {
				finishErr(err)
				return
			}
			k.emitTrace(committed)
		}
		if ctx.Err() != nil {
			finish("aborted", nil, nil)
			return
		}

		// Pure deterministic projection & streaming inference.
		req := trace.ProjectStore(k.Profile, k.Log)
		partials := make(map[partialKey]*partialBlock)
		if k.Provider == nil {
			errMsg := "no provider configured"
			k.emit(Event{Type: "error", Code: "provider_error", Message: errMsg})
			finish("error", nil, &errMsg)
			return
		}
		res, err := k.Provider.Stream(ctx, req, func(d Delta) {
			if d.BlockType == trace.BlockText || d.BlockType == trace.BlockThinking {
				pk := partialKey{idx: d.BlockIndex, blockType: d.BlockType}
				pb := partials[pk]
				if pb == nil {
					pb = &partialBlock{blockType: d.BlockType}
					partials[pk] = pb
				}
				pb.buf.WriteString(d.Text)
			}
			k.emit(Event{
				Type:       "delta",
				BlockIndex: intPtr(d.BlockIndex),
				BlockType:  d.BlockType,
				Text:       d.Text,
				ToolUseID:  d.ToolUseID,
				ToolName:   d.ToolName,
			})
		})
		if err != nil {
			if ctx.Err() != nil {
				committed, appendErr := k.Log.Append(trace.Entry{
					Type: trace.TypeAction, Content: collectPartialBlocks(partials), StopReason: "aborted",
				})
				if appendErr == nil {
					k.emitTrace(committed)
				}
				finish("aborted", nil, nil)
				return
			}
			code, retryable, retryAfterMs := classifyProviderError(err)
			k.emit(Event{Type: "error", Code: code, Message: err.Error(), Retryable: retryable, RetryAfterMs: retryAfterMs})
			finishErr(err)
			return
		}

		committed, err := k.Log.Append(trace.Entry{
			Type: trace.TypeAction, Content: res.Content, StopReason: res.StopReason, Opaque: res.Opaque, Usage: res.Usage,
		})
		if err != nil {
			k.emit(Event{Type: "error", Code: "storage_error", Message: err.Error()})
			finishErr(err)
			return
		}
		k.emitTrace(committed)

		var toolUses []trace.Block
		for _, b := range res.Content {
			if b.Type == trace.BlockToolUse {
				toolUses = append(toolUses, b)
			}
		}
		if len(toolUses) > 0 {
			// Effect yield: hand tool_use blocks to user-space driver and return to Idle.
			finish("awaiting_tool", toolUses, nil)
			return
		}

		// Barrier 2: if new observations arrived AND run was requested during streaming, continue.
		// Hold k.mu into finishLocked so no Append+Run can slip in after the check and be dropped.
		k.mu.Lock()
		if len(k.mailbox) > 0 && k.runRequested {
			k.runRequested = false
			k.mu.Unlock()
			continue
		}
		finishLocked("completed", nil, nil)
		return
	}
}

type partialKey struct {
	idx       int
	blockType string
}

type partialBlock struct {
	blockType string
	buf       strings.Builder
}

func collectPartialBlocks(partials map[partialKey]*partialBlock) []trace.Block {
	if len(partials) == 0 {
		return nil
	}
	keys := make([]partialKey, 0, len(partials))
	for k := range partials {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].idx != keys[j].idx {
			return keys[i].idx < keys[j].idx
		}
		// thinking precedes text if both share an index
		if keys[i].blockType != keys[j].blockType {
			return keys[i].blockType == trace.BlockThinking
		}
		return false
	})
	out := make([]trace.Block, 0, len(keys))
	for _, k := range keys {
		pb := partials[k]
		if txt := pb.buf.String(); txt != "" {
			out = append(out, trace.Block{Type: pb.blockType, Text: txt})
		}
	}
	return out
}

func nullableID(id string) any {
	if id == "" {
		return nil
	}
	return id
}

func classifyProviderError(err error) (string, bool, int) {
	var pe *ProviderError
	if errors.As(err, &pe) {
		code := pe.Code
		if code == "" {
			code = "provider_error"
		}
		retryMs := pe.RetryAfterMs
		if !pe.Retryable {
			retryMs = 0
		}
		return code, pe.Retryable, retryMs
	}
	var timeoutErr interface{ Timeout() bool }
	if errors.As(err, &timeoutErr) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "network_error", true, 0
	}
	return "provider_error", false, 0
}

var smallInts = [...]int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}

func intPtr(i int) *int {
	if i >= 0 && i < len(smallInts) {
		return &smallInts[i]
	}
	return &i
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

type egressPump struct {
	sink     EgressSink
	mu       sync.Mutex
	cond     *sync.Cond
	idle     *sync.Cond
	queue    []Event
	flushing bool
	closed   bool
	done     chan struct{}
}

func newEgressPump(sink EgressSink) *egressPump {
	p := &egressPump{sink: sink, done: make(chan struct{})}
	p.cond = sync.NewCond(&p.mu)
	p.idle = sync.NewCond(&p.mu)
	go p.run()
	return p
}

func intPtrEq(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (p *egressPump) push(ev Event) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	if ev.Type == "delta" && len(p.queue) > 0 {
		last := &p.queue[len(p.queue)-1]
		if last.Type == "delta" && len(last.Text) < 64*1024 &&
			intPtrEq(last.BlockIndex, ev.BlockIndex) &&
			last.BlockType == ev.BlockType &&
			last.ToolUseID == ev.ToolUseID &&
			last.ToolName == ev.ToolName {
			last.Text += ev.Text
			p.mu.Unlock()
			return
		}
	}
	p.queue = append(p.queue, ev)
	p.cond.Signal()
	p.mu.Unlock()
}

func (p *egressPump) run() {
	defer close(p.done)
	for {
		p.mu.Lock()
		for len(p.queue) == 0 && !p.closed {
			p.cond.Wait()
		}
		if len(p.queue) == 0 && p.closed {
			p.mu.Unlock()
			return
		}
		batch := p.queue
		p.queue = nil
		p.flushing = true
		p.mu.Unlock()

		for i := range batch {
			p.sink.Emit(batch[i])
		}

		p.mu.Lock()
		p.flushing = false
		if len(p.queue) == 0 {
			p.idle.Broadcast()
		}
		p.mu.Unlock()
	}
}

func (p *egressPump) flush() {
	p.mu.Lock()
	for len(p.queue) > 0 || p.flushing {
		p.idle.Wait()
	}
	p.mu.Unlock()
}

func (p *egressPump) close() {
	p.mu.Lock()
	p.closed = true
	p.cond.Broadcast()
	p.mu.Unlock()
	<-p.done
}
