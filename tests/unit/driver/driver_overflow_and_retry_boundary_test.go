package driver_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"relay/ext/driver"
	"relay/ext/provider"
	"relay/pkg/relay"
)

type scriptedProvider struct {
	fn func(ctx context.Context, attempt int, req relay.ModelRequest, onDelta func(relay.Delta)) (relay.ActionResult, error)
	n  atomic.Int32
}

func (p *scriptedProvider) Stream(ctx context.Context, req relay.ModelRequest, onDelta func(relay.Delta)) (relay.ActionResult, error) {
	attempt := int(p.n.Add(1))
	return p.fn(ctx, attempt, req, onDelta)
}

func testMinimalProfile() *relay.Profile {
	return &relay.Profile{
		Fingerprint: "sha256:test-driver-overflow-retry",
		Manifest: relay.Manifest{
			Version:  3,
			Name:     "test",
			Provider: relay.ProviderConfig{Model: "test-model"},
		},
	}
}

func TestDriverHTTP413TriggersContextOverflowCompactRetry(t *testing.T) {
	sp := &scriptedProvider{
		fn: func(_ context.Context, attempt int, _ relay.ModelRequest, onDelta func(relay.Delta)) (relay.ActionResult, error) {
			if attempt == 1 {
				return relay.ActionResult{}, &provider.HTTPError{
					StatusCode: 413,
					Body:       "413 Payload Too Large",
				}
			}
			onDelta(relay.Delta{BlockIndex: 0, BlockType: "text", Text: "compacted ok"})
			return relay.ActionResult{
				StopReason: "end_turn",
				Content:    []relay.Block{{Type: "text", Text: "compacted ok"}},
			}, nil
		},
	}

	var compacted atomic.Bool
	d, _, err := driver.Open(driver.OpenOptions{
		Profile:  testMinimalProfile(),
		Provider: sp,
		Compact: func(_ context.Context, eng *relay.Engine) (string, string, bool, error) {
			compacted.Store(true)
			path := eng.ActivePath()
			kept := ""
			if len(path) > 0 {
				kept = path[len(path)-1].ID
			}
			return "compacted summary", kept, true, nil
		},
	})
	if err != nil {
		t.Fatalf("driver.Open: %v", err)
	}
	defer d.Close()

	if _, err := d.Engine().AppendObservation("user", false, []relay.Block{{Type: "text", Text: "hello"}}); err != nil {
		t.Fatalf("AppendObservation: %v", err)
	}
	res, err := d.RunTurn(context.Background(), driver.TurnOptions{})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if !compacted.Load() || !res.CompactedRetry || res.Status != "completed" || res.Text != "compacted ok" {
		t.Fatalf("expected HTTP 413 to trigger compact-and-retry, got compacted=%v res=%+v", compacted.Load(), res)
	}
}

func TestDriverDoesNotRetryAfterPartialOutputEmitted(t *testing.T) {
	sp := &scriptedProvider{
		fn: func(_ context.Context, attempt int, _ relay.ModelRequest, onDelta func(relay.Delta)) (relay.ActionResult, error) {
			onDelta(relay.Delta{BlockIndex: 0, BlockType: "text", Text: "partial stream "})
			return relay.ActionResult{}, &relay.ProviderError{
				Code:      "upstream_error",
				Message:   "stream idle timeout after 80ms",
				Retryable: true,
			}
		},
	}

	d, _, err := driver.Open(driver.OpenOptions{
		Profile:  testMinimalProfile(),
		Provider: sp,
		Retry: driver.RetryPolicy{
			MaxRetries: 3,
			BaseDelay:  5 * time.Millisecond,
			MaxDelay:   10 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("driver.Open: %v", err)
	}
	defer d.Close()

	if _, err := d.Engine().AppendObservation("user", false, []relay.Block{{Type: "text", Text: "hello"}}); err != nil {
		t.Fatalf("AppendObservation: %v", err)
	}
	res, err := d.RunTurn(context.Background(), driver.TurnOptions{})
	if err == nil || res.Status != "error" {
		t.Fatalf("expected error after mid-stream failure, got res=%+v err=%v", res, err)
	}
	if got := sp.n.Load(); got != 1 {
		t.Fatalf("expected zero retries once partial output was emitted, got %d provider calls", got)
	}
}
