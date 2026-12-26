// Package driver provides a reusable Layer 1 turn-execution seam over Layer 0
// (pkg/relay.Engine) with zero third-party dependencies and zero UI coupling.
//
// Driver wraps Layer 0 with a non-blocking CoalescingSink and layers on:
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
	"sync/atomic"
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

// Normalized resolves zero/negative defaults on RetryPolicy into concrete bounds.
func (p RetryPolicy) Normalized() (maxRetries int, baseDelay, maxDelay time.Duration) {
	maxRetries = p.MaxRetries
	if maxRetries == 0 {
		maxRetries = 3
	} else if maxRetries < 0 {
		maxRetries = 0
	}
	baseDelay = p.BaseDelay
	if baseDelay <= 0 {
		baseDelay = 500 * time.Millisecond
	}
	maxDelay = p.MaxDelay
	if maxDelay <= 0 {
		maxDelay = 30 * time.Second
	}
	return maxRetries, baseDelay, maxDelay
}

// OpenOptions configures an embedded Layer 0 Engine wrapped by Driver.
type OpenOptions struct {
	Profile          *relay.Profile        // required semantic profile
	Store            relay.Store           // optional; defaults to a fresh MemStore when nil
	Provider         relay.StreamProvider  // model transport implementation
	Tools            ToolExecutor          // optional batch tool executor
	Tool             ToolHandler           // optional per-call tool handler scheduled by ToolPolicies
	ToolPolicies     map[string]ToolPolicy // optional per-tool ParallelSafe & ReplaySafe overrides
	MaxParallelTools int                   // max concurrent ParallelSafe tools (0 = default 8, 1 = serial, <0 = unlimited)
	Compact          CompactFunc
	Retry            RetryPolicy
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

type activeStep struct {
	cb        TurnCallbacks
	textBuf   *strings.Builder
	usage     *relay.Usage
	lastErr   *TurnError
	sawOutput atomic.Bool
	done      chan relay.Event
}

// Driver orchestrates single-session turns over a Layer 0 pkg/relay.Engine.
type Driver struct {
	eng              *relay.Engine
	ready            relay.ReadyInfo
	sink             *CoalescingSink
	tools            ToolExecutor
	tool             ToolHandler
	toolPolicies     map[string]ToolPolicy
	maxParallelTools int
	compact          CompactFunc
	retry            RetryPolicy

	turnMu  sync.Mutex
	stateMu sync.Mutex
	gen     uint64
	cancel  context.CancelFunc
	step    atomic.Pointer[activeStep]
}

// Open opens a Layer 0 Engine and wraps it in a Layer 1 Driver.
func Open(opts OpenOptions) (*Driver, relay.ReadyInfo, error) {
	d := &Driver{
		tools:            opts.Tools,
		tool:             opts.Tool,
		toolPolicies:     cloneToolPolicies(opts.ToolPolicies),
		maxParallelTools: opts.MaxParallelTools,
		compact:          opts.Compact,
		retry:            opts.Retry,
	}
	d.sink = NewCoalescingSink(relay.SinkFunc(d.onEvent))
	eng, ready, err := relay.Open(relay.OpenOptions{
		Profile:  opts.Profile,
		Store:    opts.Store,
		Provider: opts.Provider,
		Egress:   d.sink,
	})
	if err != nil {
		d.sink.Close()
		return nil, relay.ReadyInfo{}, err
	}
	d.eng = eng
	d.ready = ready
	return d, ready, nil
}

// Engine returns the underlying Layer 0 Engine for direct narrow-waist operations.
func (d *Driver) Engine() *relay.Engine { return d.eng }

// Ready returns the ReadyInfo captured when this Driver was opened.
func (d *Driver) Ready() relay.ReadyInfo { return d.ready }

// Checkout moves the active branch head to entryID without copying history.
func (d *Driver) Checkout(entryID string) (*string, string, error) {
	return d.eng.Checkout(&entryID)
}

// CheckoutRoot moves the active branch head back to the empty root state.
func (d *Driver) CheckoutRoot() (*string, string, error) {
	return d.eng.Checkout(nil)
}

// Prompt appends a user text observation and executes a default turn.
func (d *Driver) Prompt(ctx context.Context, text string) (TurnResult, error) {
	if _, err := d.eng.AppendObservation("user", false, []relay.Block{{Type: "text", Text: text}}); err != nil {
		return TurnResult{}, err
	}
	return d.RunTurn(ctx, TurnOptions{})
}

func (d *Driver) bumpAndAbort() {
	d.stateMu.Lock()
	d.gen++
	cancel := d.cancel
	d.stateMu.Unlock()
	if cancel != nil {
		cancel()
	}
	d.eng.Abort()
}

// Close aborts any active turn, waits for idle, and closes the underlying Engine.
func (d *Driver) Close() {
	d.bumpAndAbort()
	d.eng.Close()
	d.sink.Close()
}

// RecoverPendingTools resolves any dangling tool_use blocks on the active leaf.
// When ToolPolicies are configured, each tool follows its ReplaySafe flag:
// ReplaySafe=true tools are automatically re-executed (honoring ParallelSafe),
// while ReplaySafe=false (default) tools receive an "interrupted, outcome unknown" result.
// Without ToolPolicies, preserves legacy behavior of re-executing all pending calls.
func (d *Driver) RecoverPendingTools(ctx context.Context) (int, error) {
	d.turnMu.Lock()
	defer d.turnMu.Unlock()
	if len(d.toolPolicies) > 0 {
		rep, err := d.recoverByPolicyLocked(ctx, "", nil)
		return rep.Total, err
	}
	pending := d.eng.PendingToolUses()
	if len(pending) == 0 {
		return 0, nil
	}
	if _, err := d.eng.AppendObservation("tool", false, d.execTools(ctx, pending)); err != nil {
		return 0, err
	}
	return len(pending), nil
}

// RecoverByPolicy resolves dangling tool_use blocks strictly according to per-tool
// ReplaySafe: tools explicitly marked ReplaySafe=true are re-executed (honoring
// ParallelSafe), while all other tools (false or undeclared) receive an
// interrupted tool_result without being re-executed.
func (d *Driver) RecoverByPolicy(ctx context.Context, interruptedReason string) (RecoveryReport, error) {
	d.turnMu.Lock()
	defer d.turnMu.Unlock()
	return d.recoverByPolicyLocked(ctx, interruptedReason, nil)
}

func (d *Driver) recoverByPolicyLocked(ctx context.Context, interruptedReason string, shouldAbort func() bool) (RecoveryReport, error) {
	pending := d.eng.PendingToolUses()
	if len(pending) == 0 {
		return RecoveryReport{}, nil
	}
	if interruptedReason == "" {
		interruptedReason = defaultInterruptedReason
	}
	results := make([]relay.Block, len(pending))
	var safeCalls []relay.Block
	var safeIdx []int
	for i, c := range pending {
		if resolveToolPolicy(d.toolPolicies, c.Name).ReplaySafe {
			safeCalls = append(safeCalls, c)
			safeIdx = append(safeIdx, i)
		} else {
			results[i] = relay.Block{
				Type:      "tool_result",
				ToolUseID: c.ID,
				Content:   interruptedReason,
				IsError:   true,
			}
		}
	}
	if len(safeCalls) > 0 {
		safeResults := d.execTools(ctx, safeCalls)
		for j, origIdx := range safeIdx {
			results[origIdx] = safeResults[j]
		}
	}
	if shouldAbort != nil && shouldAbort() {
		return RecoveryReport{}, nil
	}
	if _, err := d.eng.AppendObservation("tool", false, results); err != nil {
		return RecoveryReport{}, err
	}
	return RecoveryReport{
		Total:       len(pending),
		Replayed:    len(safeCalls),
		Interrupted: len(pending) - len(safeCalls),
	}, nil
}

// AbortPendingTools pairs any dangling tool_use blocks on the active leaf with
// synthetic error tool_result blocks without re-executing them.
func (d *Driver) AbortPendingTools(reason string) (int, error) {
	d.turnMu.Lock()
	defer d.turnMu.Unlock()
	pending := d.eng.PendingToolUses()
	if len(pending) == 0 {
		return 0, nil
	}
	if reason == "" {
		reason = "tool execution interrupted before completion"
	}
	if _, err := d.eng.AppendObservation("tool", false, toolErrorResults(pending, reason)); err != nil {
		return 0, err
	}
	return len(pending), nil
}

// Reset implements a non-blocking reset fence: cancels any in-flight turn, aborts
// Layer 0 streaming, waits for idle, and checks out a fresh root branch.
func (d *Driver) Reset() (*string, string, error) {
	d.bumpAndAbort()
	d.eng.WaitIdle()
	d.sink.Flush()
	d.turnMu.Lock()
	defer d.turnMu.Unlock()
	return d.eng.Checkout(nil)
}

func (d *Driver) onEvent(ev relay.Event) {
	st := d.step.Load()
	if st == nil {
		return
	}
	switch ev.Type {
	case "delta":
		if ev.Text != "" || ev.ToolName != "" {
			st.sawOutput.Store(true)
		}
		if ev.BlockType == "text" && ev.Text != "" {
			st.textBuf.WriteString(ev.Text)
		}
		if st.cb.OnDelta != nil {
			st.cb.OnDelta(ev)
		}
	case "trace":
		if ev.Entry != nil && ev.Entry.Usage != nil {
			u := ev.Entry.Usage
			st.usage.Input += u.Input
			st.usage.Output += u.Output
			st.usage.CacheRead += u.CacheRead
			st.usage.CacheWrite += u.CacheWrite
			st.usage.TotalTokens += u.TotalTokens
		}
		if st.cb.OnTrace != nil {
			st.cb.OnTrace(ev)
		}
	case "error":
		st.lastErr = &TurnError{
			Code:            ev.Code,
			Message:         ev.Message,
			Retryable:       ev.Retryable,
			RetryAfterMs:    ev.RetryAfterMs,
			ContextOverflow: IsContextOverflow(ev.Code, ev.Message),
		}
		if st.cb.OnError != nil {
			st.cb.OnError(ev)
		}
	case "turn_end":
		select {
		case st.done <- ev:
		default:
		}
	}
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
		d.step.Store(nil)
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

	stopAbort := context.AfterFunc(tctx, func() { d.eng.Abort() })
	defer stopAbort()

	maxRetries, baseDelay, maxDelay := d.retry.Normalized()
	var res TurnResult
	var textBuf strings.Builder
	finish := func(status string, te *TurnError, err error) (TurnResult, error) {
		res.Status = status
		if status != "reset" {
			res.Text = textBuf.String()
		}
		res.Err = te
		return res, err
	}
	interrupted := func() (TurnResult, error, bool) {
		if isReset() {
			r, err := finish("reset", nil, nil)
			return r, err, true
		}
		if tctx.Err() != nil {
			r, err := finish("aborted", nil, tctx.Err())
			return r, err, true
		}
		return TurnResult{}, nil, false
	}

	if len(d.toolPolicies) > 0 && len(d.eng.PendingToolUses()) > 0 {
		if _, err := d.recoverByPolicyLocked(tctx, "", isReset); err != nil {
			te := &TurnError{Code: "storage_error", Message: err.Error()}
			return finish("error", te, te)
		}
		if r, err, stop := interrupted(); stop {
			return r, err
		}
	}

	retries := 0
	for {
		if r, err, stop := interrupted(); stop {
			return r, err
		}

		st := &activeStep{cb: opts.Callbacks, textBuf: &textBuf, usage: &res.Usage, done: make(chan relay.Event, 1)}
		d.sink.Flush()
		d.step.Store(st)
		d.eng.Run()

		var endEv relay.Event
		select {
		case endEv = <-st.done:
			d.step.Store(nil)
		case <-tctx.Done():
			d.eng.Abort()
			d.eng.WaitIdle()
			d.step.Store(nil)
			d.sink.Flush()
			if r, err, stop := interrupted(); stop {
				return r, err
			}
			return finish("aborted", nil, tctx.Err())
		}

		res.ActiveLeafID = endEv.ActiveLeafID
		if isReset() {
			return finish("reset", nil, nil)
		}

		switch endEv.Status {
		case "error":
			lastErr := st.lastErr
			if lastErr == nil {
				msg := "unknown error"
				if endEv.Error != nil && *endEv.Error != "" {
					msg = *endEv.Error
				}
				lastErr = &TurnError{Code: "provider_error", Message: msg}
			}
			// 1) Bounded single-attempt compact_retry on context overflow.
			if lastErr.ContextOverflow && !res.CompactedRetry && d.compact != nil {
				if summary, firstKeptID, ok, cerr := d.compact(tctx, d.eng); cerr == nil && ok && strings.TrimSpace(summary) != "" {
					if _, aerr := d.eng.AppendCompaction(summary, firstKeptID); aerr == nil {
						res.CompactedRetry = true
						textBuf.Reset()
						retries = 0
						continue
					}
				}
			}
			// 2) Exponential backoff retry honoring HTTP Retry-After (only before any visible output is emitted).
			if lastErr.Retryable && !st.sawOutput.Load() && retries < maxRetries {
				wait := RetryDelay(baseDelay, maxDelay, retries, lastErr.RetryAfterMs)
				retries++
				if d.retry.OnRetry != nil {
					d.retry.OnRetry(retries, maxRetries, lastErr.Code, wait)
				}
				if !SleepContext(tctx, wait) {
					if r, err, stop := interrupted(); stop {
						return r, err
					}
					return finish("aborted", nil, tctx.Err())
				}
				textBuf.Reset()
				continue
			}
			return finish("error", lastErr, lastErr)

		case "aborted":
			return finish("aborted", nil, tctx.Err())

		case "awaiting_tool":
			retries = 0
			res.Iterations++
			if opts.MaxIterations > 0 && res.Iterations > opts.MaxIterations {
				return finish("max_iterations", nil, nil)
			}
			if len(endEv.PendingToolUses) == 0 {
				return finish("completed", nil, nil)
			}
			results := d.execTools(tctx, endEv.PendingToolUses)
			if isReset() {
				return finish("reset", nil, nil)
			}
			if _, err := d.eng.AppendObservation("tool", false, results); err != nil {
				te := &TurnError{Code: "storage_error", Message: err.Error()}
				return finish("error", te, te)
			}
			if r, err, stop := interrupted(); stop {
				return r, err
			}

		default: // "completed"
			return finish("completed", nil, nil)
		}
	}
}

func (d *Driver) execTools(ctx context.Context, calls []relay.Block) []relay.Block {
	if d.tool != nil {
		return execCallsWithPolicy(ctx, calls, d.toolPolicies, d.maxParallelTools, d.tool)
	}
	if d.tools != nil {
		if len(d.toolPolicies) > 0 {
			return execCallsWithPolicy(ctx, calls, d.toolPolicies, d.maxParallelTools, d.singleToolHandler())
		}
		return d.tools(ctx, calls)
	}
	return toolErrorResults(calls, "no tool executor configured")
}

func toolErrorResults(calls []relay.Block, msg string) []relay.Block {
	out := make([]relay.Block, len(calls))
	for i, c := range calls {
		out[i] = relay.Block{Type: "tool_result", ToolUseID: c.ID, Content: msg, IsError: true}
	}
	return out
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
		"http 413",
		"413 payload too large",
		"payload too large",
		"entity too large",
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
