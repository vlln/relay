// Package driver provides a reusable Layer 1 turn-execution seam over Layer 0
// (pkg/relay.Engine) with zero third-party dependencies and zero UI coupling.
//
// It handles:
//   - Non-blocking egress consumption with slow-delta coalescing
//   - Tool-use loop execution with iteration cap
//   - Exponential backoff retries honoring HTTP Retry-After (Event.RetryAfterMs)
//   - Bounded single-attempt compact_retry on context-length overflow
//   - Cold-start PendingToolUses recovery
//   - Non-blocking Reset fence (Abort -> WaitIdle -> Checkout(nil))
package driver

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"relay/pkg/relay"
)

// ToolExecutor runs one batch of tool_use blocks and returns matching tool_result blocks.
type ToolExecutor func(ctx context.Context, calls []relay.Block) []relay.Block

// CompactFunc summarizes history when the provider rejects a request for exceeding
// context length. If ok is true and summary is non-empty, Driver appends the compaction
// and retries the inference step once.
type CompactFunc func(ctx context.Context, eng *relay.Engine) (summary string, firstKeptID string, ok bool, err error)

// RetryPolicy configures automatic retries for retryable provider errors.
type RetryPolicy struct {
	MaxRetries int           // default 3; <0 disables retries
	BaseDelay  time.Duration // default 500ms
	MaxDelay   time.Duration // default 30s
	OnRetry    func(attempt, maxRetries int, code string, wait time.Duration)
}

// OpenOptions configures an embedded Layer 0 Engine wrapped by Driver.
type OpenOptions struct {
	ProfileDir string
	SessionDir string
	Tools      ToolExecutor
	Compact    CompactFunc
	Retry      RetryPolicy
	// EgressObserver optionally receives every raw Layer 0 event (non-blocking).
	EgressObserver relay.EgressSink
}

// TurnCallbacks receives streaming and lifecycle updates during RunTurn.
type TurnCallbacks struct {
	OnDelta func(ev relay.Event)
	OnTrace func(ev relay.Event)
	OnError func(ev relay.Event)
}

// TurnOptions configures a single RunTurn execution.
type TurnOptions struct {
	MaxIterations int // 0 = unlimited; >0 caps awaiting_tool iterations
	Callbacks     TurnCallbacks
}

// TurnError captures a structured Layer 0 provider/storage error.
type TurnError struct {
	Code            string
	Message         string
	Retryable       bool
	RetryAfterMs    int
	ContextOverflow bool
}

func (e *TurnError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("%s: %s", e.Code, e.Message)
	}
	return e.Message
}

// TurnResult summarizes the outcome of RunTurn.
type TurnResult struct {
	Status         string // "completed", "aborted", "error", "max_iterations", "reset"
	ActiveLeafID   *string
	Text           string
	Usage          relay.Usage
	Iterations     int
	CompactedRetry bool
	Err            *TurnError
}

// Driver orchestrates single-session turns over a Layer 0 pkg/relay.Engine.
type Driver struct {
	eng      *relay.Engine
	tools    ToolExecutor
	compact  CompactFunc
	retry    RetryPolicy
	observer relay.EgressSink

	turnMu  sync.Mutex
	stateMu sync.Mutex
	gen     uint64
	cancel  context.CancelFunc
	queue   *eventQueue
}

// Open opens a Layer 0 Engine and wraps it in a Layer 1 Driver.
func Open(opts OpenOptions) (*Driver, relay.ReadyInfo, error) {
	d := &Driver{
		tools:    opts.Tools,
		compact:  opts.Compact,
		retry:    opts.Retry,
		observer: opts.EgressObserver,
		queue:    newEventQueue(256),
	}
	eng, ready, err := relay.Open(relay.OpenOptions{
		ProfileDir: opts.ProfileDir,
		SessionDir: opts.SessionDir,
		Egress:     relay.SinkFunc(d.onEgress),
	})
	if err != nil {
		return nil, relay.ReadyInfo{}, err
	}
	d.eng = eng
	return d, ready, nil
}

// Engine returns the underlying Layer 0 Engine for direct narrow-waist operations
// (AppendObservation, AppendCompaction, Header, ActivePath, ReadBlob, etc.).
func (d *Driver) Engine() *relay.Engine { return d.eng }

// Close aborts any active turn, waits for idle, and closes the underlying Engine.
func (d *Driver) Close() {
	d.stateMu.Lock()
	d.gen++
	cancel := d.cancel
	d.stateMu.Unlock()
	if cancel != nil {
		cancel()
	}
	d.eng.Abort()
	d.eng.Close()
}

// RecoverPendingTools resolves any dangling tool_use blocks on the active leaf
// (e.g., after a crash or restart) by executing them via Tools and appending tool_result.
func (d *Driver) RecoverPendingTools(ctx context.Context) (int, error) {
	d.turnMu.Lock()
	defer d.turnMu.Unlock()
	pending := d.eng.PendingToolUses()
	if len(pending) == 0 {
		return 0, nil
	}
	results := d.execTools(ctx, pending)
	if _, err := d.eng.AppendObservation("tool", false, results); err != nil {
		return 0, err
	}
	return len(pending), nil
}

// Reset implements a non-blocking reset fence: it immediately cancels any in-flight
// turn and aborts Layer 0 streaming, waits for the aborted worker to exit, and
// atomically checks out a fresh root branch via Checkout(nil). An in-flight turn
// cannot resurrect the reset branch.
func (d *Driver) Reset() (*string, string, error) {
	d.stateMu.Lock()
	d.gen++
	cancel := d.cancel
	d.stateMu.Unlock()
	if cancel != nil {
		cancel()
	}
	d.eng.Abort()
	d.eng.WaitIdle()

	d.turnMu.Lock()
	defer d.turnMu.Unlock()
	d.queue.reset()
	return d.eng.Checkout(nil)
}

// RunTurn drives the Layer 0 Engine until completion, abort, reset, max_iterations,
// or non-recoverable error. Callers should append user observations beforehand.
func (d *Driver) RunTurn(ctx context.Context, opts TurnOptions) (TurnResult, error) {
	d.turnMu.Lock()
	defer d.turnMu.Unlock()

	tctx, tcancel := context.WithCancel(ctx)
	d.stateMu.Lock()
	myGen := d.gen
	d.cancel = tcancel
	d.stateMu.Unlock()
	defer func() {
		d.stateMu.Lock()
		if d.gen == myGen {
			d.cancel = nil
		}
		d.stateMu.Unlock()
		tcancel()
	}()

	isReset := func() bool {
		d.stateMu.Lock()
		defer d.stateMu.Unlock()
		return d.gen != myGen
	}

	// If parent ctx cancels, abort Layer 0 promptly.
	stopAbort := context.AfterFunc(tctx, func() {
		d.eng.Abort()
	})
	defer stopAbort()

	maxRetries := d.retry.MaxRetries
	if maxRetries == 0 {
		maxRetries = 3
	} else if maxRetries < 0 {
		maxRetries = 0
	}
	baseDelay := d.retry.BaseDelay
	if baseDelay <= 0 {
		baseDelay = 500 * time.Millisecond
	}
	maxDelay := d.retry.MaxDelay
	if maxDelay <= 0 {
		maxDelay = 30 * time.Second
	}

	var res TurnResult
	var textBuf strings.Builder
	retries := 0

	for {
		if isReset() {
			res.Status = "reset"
			return res, nil
		}
		if tctx.Err() != nil {
			res.Status = "aborted"
			return res, tctx.Err()
		}

		d.queue.reset()
		d.eng.Run()

		var lastErr *TurnError
		var endEv relay.Event
		for {
			ev, ok := d.queue.pop(tctx)
			if !ok {
				// Context cancelled or reset; wait for L0 abort turn_end cleanly.
				d.eng.Abort()
				d.eng.WaitIdle()
				if isReset() {
					res.Status = "reset"
					return res, nil
				}
				res.Status = "aborted"
				res.Text = textBuf.String()
				return res, tctx.Err()
			}
			switch ev.Type {
			case "delta":
				if ev.BlockType == "text" && ev.Text != "" {
					textBuf.WriteString(ev.Text)
				}
				if opts.Callbacks.OnDelta != nil {
					opts.Callbacks.OnDelta(ev)
				}
			case "trace":
				if ev.Entry != nil && ev.Entry.Usage != nil {
					res.Usage.Input += ev.Entry.Usage.Input
					res.Usage.Output += ev.Entry.Usage.Output
					res.Usage.CacheRead += ev.Entry.Usage.CacheRead
					res.Usage.CacheWrite += ev.Entry.Usage.CacheWrite
					res.Usage.TotalTokens += ev.Entry.Usage.TotalTokens
				}
				if opts.Callbacks.OnTrace != nil {
					opts.Callbacks.OnTrace(ev)
				}
			case "error":
				lastErr = &TurnError{
					Code:            ev.Code,
					Message:         ev.Message,
					Retryable:       ev.Retryable,
					RetryAfterMs:    ev.RetryAfterMs,
					ContextOverflow: IsContextOverflow(ev.Code, ev.Message),
				}
				if opts.Callbacks.OnError != nil {
					opts.Callbacks.OnError(ev)
				}
			case "turn_end":
				endEv = ev
			}
			if ev.Type == "turn_end" {
				break
			}
		}

		res.ActiveLeafID = endEv.ActiveLeafID

		if isReset() {
			res.Status = "reset"
			return res, nil
		}

		switch endEv.Status {
		case "error":
			if lastErr == nil {
				msg := "unknown error"
				if endEv.Error != nil && *endEv.Error != "" {
					msg = *endEv.Error
				}
				lastErr = &TurnError{Code: "provider_error", Message: msg}
			}
			// 1) Bounded single-attempt compact_retry on context overflow.
			if lastErr.ContextOverflow && !res.CompactedRetry && d.compact != nil {
				summary, firstKeptID, ok, cerr := d.compact(tctx, d.eng)
				if cerr == nil && ok && strings.TrimSpace(summary) != "" {
					if _, aerr := d.eng.AppendCompaction(summary, firstKeptID); aerr == nil {
						res.CompactedRetry = true
						textBuf.Reset()
						retries = 0
						continue
					}
				}
			}
			// 2) Exponential backoff retry honoring HTTP Retry-After.
			if lastErr.Retryable && retries < maxRetries {
				wait := RetryDelay(baseDelay, maxDelay, retries, lastErr.RetryAfterMs)
				retries++
				if d.retry.OnRetry != nil {
					d.retry.OnRetry(retries, maxRetries, lastErr.Code, wait)
				}
				if !SleepContext(tctx, wait) {
					if isReset() {
						res.Status = "reset"
						return res, nil
					}
					res.Status = "aborted"
					res.Text = textBuf.String()
					return res, tctx.Err()
				}
				textBuf.Reset()
				continue
			}
			res.Status = "error"
			res.Text = textBuf.String()
			res.Err = lastErr
			return res, lastErr

		case "aborted":
			res.Status = "aborted"
			res.Text = textBuf.String()
			return res, tctx.Err()

		case "awaiting_tool":
			retries = 0
			res.Iterations++
			if opts.MaxIterations > 0 && res.Iterations > opts.MaxIterations {
				res.Status = "max_iterations"
				res.Text = textBuf.String()
				return res, nil
			}
			calls := endEv.PendingToolUses
			if len(calls) == 0 {
				res.Status = "completed"
				res.Text = textBuf.String()
				return res, nil
			}
			results := d.execTools(tctx, calls)
			if isReset() {
				res.Status = "reset"
				return res, nil
			}
			if _, err := d.eng.AppendObservation("tool", false, results); err != nil {
				te := &TurnError{Code: "storage_error", Message: err.Error()}
				res.Status = "error"
				res.Text = textBuf.String()
				res.Err = te
				return res, te
			}
			if tctx.Err() != nil {
				res.Status = "aborted"
				res.Text = textBuf.String()
				return res, tctx.Err()
			}
			continue

		default: // "completed"
			res.Status = "completed"
			res.Text = textBuf.String()
			return res, nil
		}
	}
}

func (d *Driver) execTools(ctx context.Context, calls []relay.Block) []relay.Block {
	if d.tools != nil {
		return d.tools(ctx, calls)
	}
	out := make([]relay.Block, len(calls))
	for i, c := range calls {
		out[i] = relay.Block{
			Type:      "tool_result",
			ToolUseID: c.ID,
			Content:   "no tool executor configured",
			IsError:   true,
		}
	}
	return out
}

func (d *Driver) onEgress(ev relay.Event) {
	if d.observer != nil {
		d.observer.Emit(ev)
	}
	d.queue.push(ev)
}

// IsContextOverflow reports whether an error code/message indicates that the
// upstream provider rejected the request for exceeding its context window.
func IsContextOverflow(code, msg string) bool {
	if code != "" && code != "invalid_request" && code != "provider_error" {
		return false
	}
	lower := strings.ToLower(msg)
	for _, pat := range []string{
		"context_length_exceeded",
		"maximum context length",
		"prompt is too long",
		"too many tokens",
		"request too large",
		"input is too long",
		"exceeds the context window",
		"context window exceeded",
		"context length exceeded",
	} {
		if strings.Contains(lower, pat) {
			return true
		}
	}
	return false
}

// RetryDelay computes exponential backoff honoring an optional HTTP Retry-After hint (ms).
func RetryDelay(base, maxDelay time.Duration, attempt, retryAfterMs int) time.Duration {
	if maxDelay <= 0 {
		return 0
	}
	delay := base
	if delay <= 0 {
		delay = maxDelay
	}
	for i := 0; i < attempt && delay < maxDelay; i++ {
		if delay > maxDelay/2 {
			delay = maxDelay
			break
		}
		delay *= 2
	}
	if delay > maxDelay {
		delay = maxDelay
	}
	if retryAfterMs > 0 {
		maxMs := int64(maxDelay / time.Millisecond)
		if int64(retryAfterMs) >= maxMs {
			delay = maxDelay
		} else if ra := time.Duration(retryAfterMs) * time.Millisecond; ra > delay {
			delay = ra
		}
	}
	return delay
}

// SleepContext sleeps for d or returns false early if ctx is cancelled.
func SleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// eventQueue is a non-blocking, lock-safe queue that never drops control events
// (trace, error, turn_end) and coalesces adjacent text/thinking deltas when the
// consumer falls behind deltaCap.
type eventQueue struct {
	mu       sync.Mutex
	items    []relay.Event
	deltaCap int
	notify   chan struct{}
}

func newEventQueue(deltaCap int) *eventQueue {
	if deltaCap <= 0 {
		deltaCap = 256
	}
	return &eventQueue{
		deltaCap: deltaCap,
		notify:   make(chan struct{}, 1),
	}
}

func (q *eventQueue) push(ev relay.Event) {
	q.mu.Lock()
	if ev.Type == "delta" && (ev.BlockType == "text" || ev.BlockType == "thinking") && len(q.items) >= q.deltaCap {
		// Coalesce into the tail item if it is the same delta block type.
		if n := len(q.items); n > 0 && q.items[n-1].Type == "delta" && q.items[n-1].BlockType == ev.BlockType && sameBlockIndex(q.items[n-1].BlockIndex, ev.BlockIndex) {
			q.items[n-1].Text += ev.Text
			q.mu.Unlock()
			return
		}
	}
	q.items = append(q.items, ev)
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *eventQueue) pop(ctx context.Context) (relay.Event, bool) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			ev := q.items[0]
			q.items[0] = relay.Event{}
			q.items = q.items[1:]
			if len(q.items) == 0 {
				q.items = q.items[:0]
			}
			q.mu.Unlock()
			return ev, true
		}
		q.mu.Unlock()

		select {
		case <-q.notify:
		case <-ctx.Done():
			return relay.Event{}, false
		}
	}
}

func (q *eventQueue) reset() {
	q.mu.Lock()
	q.items = q.items[:0]
	q.mu.Unlock()
}

func sameBlockIndex(a, b *int) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}
