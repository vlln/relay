package driver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relay/ext/driver"
	"relay/ext/provider"
	"relay/ext/store"
	"relay/pkg/relay"
)

func openDiskDriver(t testing.TB, profDir, sessDir string, opts driver.OpenOptions) (*driver.Driver, relay.ReadyInfo, error) {
	t.Helper()
	prof, err := store.LoadProfile(profDir)
	if err != nil {
		return nil, relay.ReadyInfo{}, err
	}
	st, err := store.OpenOrCreate(sessDir, filepath.Base(sessDir), prof.Fingerprint)
	if err != nil {
		return nil, relay.ReadyInfo{}, err
	}
	opts.Profile = prof
	opts.Store = st
	if opts.Provider == nil {
		opts.Provider = mustHTTPProvider(t, profDir)
	}
	return driver.Open(opts)
}

func mustHTTPProvider(t testing.TB, profDir string) relay.StreamProvider {
	t.Helper()
	p, err := provider.NewClientFromProfileDir(profDir)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func writeOpenAIProfile(t *testing.T, baseURL string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "prof")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{
  "version": 3, "name": "driver-test",
  "provider": {"protocol": "openai_chat", "base_url": %q, "api_key_env": "RELAY_DRIVER_KEY", "model": "m"},
  "tools": [{"name": "echo", "description": "echo", "parameters": {"type": "object"}}]
}`, baseURL)
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RELAY_DRIVER_KEY", "k")
	return dir
}

func writeOpenAIStopJSON(w http.ResponseWriter, content string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": "c", "object": "chat.completion", "model": "m",
		"choices": []any{map[string]any{
			"index": 0, "finish_reason": "stop",
			"message": map[string]any{"role": "assistant", "content": content},
		}},
		"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
	})
}

func writeOpenAIToolCallJSON(w http.ResponseWriter, id, name, args string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": "c", "object": "chat.completion", "model": "m",
		"choices": []any{map[string]any{
			"index": 0, "finish_reason": "tool_calls",
			"message": map[string]any{
				"role": "assistant",
				"tool_calls": []any{map[string]any{
					"id": id, "type": "function",
					"function": map[string]any{"name": name, "arguments": args},
				}},
			},
		}},
		"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
	})
}

func TestDriverToolLoopAndMaxIterations(t *testing.T) {
	var step atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		if n <= 3 {
			writeOpenAIToolCallJSON(w, fmt.Sprintf("tc_%d", n), "echo", `{"msg":"hi"}`)
			return
		}
		writeOpenAIStopJSON(w, "finished")
	}))
	defer srv.Close()

	profDir := writeOpenAIProfile(t, srv.URL)
	sessDir := filepath.Join(t.TempDir(), "sess")

	var toolCalls atomic.Int32
	drv, _, err := openDiskDriver(t, profDir, sessDir, driver.OpenOptions{
		Tools: func(ctx context.Context, calls []relay.Block) []relay.Block {
			toolCalls.Add(int32(len(calls)))
			out := make([]relay.Block, len(calls))
			for i, c := range calls {
				out[i] = relay.Block{Type: "tool_result", ToolUseID: c.ID, Content: "ok"}
			}
			return out
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer drv.Close()

	if _, err := drv.Engine().AppendObservation("user", false, []relay.Block{{Type: "text", Text: "go"}}); err != nil {
		t.Fatal(err)
	}
	res, err := drv.RunTurn(context.Background(), driver.TurnOptions{MaxIterations: 2})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if res.Status != "max_iterations" {
		t.Fatalf("expected max_iterations, got %q", res.Status)
	}
	if toolCalls.Load() != 2 {
		t.Fatalf("expected 2 executed tool batches before cap, got %d", toolCalls.Load())
	}

	// Recover the dangling 3rd tool_use and finish the turn.
	n, err := drv.RecoverPendingTools(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("expected 1 recovered pending tool, got n=%d err=%v", n, err)
	}
	res2, err := drv.RunTurn(context.Background(), driver.TurnOptions{})
	if err != nil || res2.Status != "completed" || res2.Text != "finished" {
		t.Fatalf("expected completed 'finished', got res=%+v err=%v", res2, err)
	}
	if res2.Usage.Input != 10 || res2.Usage.Output != 5 {
		t.Fatalf("expected usage 10/5, got %+v", res2.Usage)
	}
}

func TestDriverRetryHonorsRetryAfter(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":"rate_limit"}`)
			return
		}
		writeOpenAIStopJSON(w, "recovered_after_retry")
	}))
	defer srv.Close()

	var retryWaits []time.Duration
	profDir := writeOpenAIProfile(t, srv.URL)
	drv, _, err := openDiskDriver(t, profDir, filepath.Join(t.TempDir(), "sess"), driver.OpenOptions{
		Retry: driver.RetryPolicy{
			MaxRetries: 2,
			BaseDelay:  5 * time.Millisecond,
			MaxDelay:   40 * time.Millisecond, // clamps 2s Retry-After to 40ms for fast test
			OnRetry: func(attempt, maxRetries int, code string, wait time.Duration) {
				retryWaits = append(retryWaits, wait)
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer drv.Close()

	if _, err := drv.Engine().AppendObservation("user", false, []relay.Block{{Type: "text", Text: "hi"}}); err != nil {
		t.Fatal(err)
	}
	res, err := drv.RunTurn(context.Background(), driver.TurnOptions{})
	if err != nil || res.Status != "completed" || res.Text != "recovered_after_retry" {
		t.Fatalf("unexpected result: res=%+v err=%v", res, err)
	}
	if len(retryWaits) != 1 || retryWaits[0] != 40*time.Millisecond {
		t.Fatalf("expected 1 retry wait clamped to 40ms (from 2s Retry-After), got %v", retryWaits)
	}
}

func TestDriverCompactRetryBounded(t *testing.T) {
	t.Run("succeeds_after_one_compaction", func(t *testing.T) {
		var calls atomic.Int32
		var sawSummary atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":{"message":"context_length_exceeded: maximum context length reached"}}`)
				return
			}
			if strings.Contains(string(raw), "COMPACT_SUMMARY_OK") {
				sawSummary.Store(true)
			}
			writeOpenAIStopJSON(w, "compacted_answer")
		}))
		defer srv.Close()

		var compactCalls atomic.Int32
		profDir := writeOpenAIProfile(t, srv.URL)
		drv, _, err := openDiskDriver(t, profDir, filepath.Join(t.TempDir(), "sess"), driver.OpenOptions{
			Compact: func(ctx context.Context, eng *relay.Engine) (string, string, bool, error) {
				compactCalls.Add(1)
				path := eng.ActivePath()
				kept := ""
				if len(path) > 0 {
					kept = path[len(path)-1].ID
				}
				return "COMPACT_SUMMARY_OK", kept, true, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer drv.Close()

		if _, err := drv.Engine().AppendObservation("user", false, []relay.Block{{Type: "text", Text: "long prompt"}}); err != nil {
			t.Fatal(err)
		}
		res, err := drv.RunTurn(context.Background(), driver.TurnOptions{})
		if err != nil || res.Status != "completed" || res.Text != "compacted_answer" || !res.CompactedRetry {
			t.Fatalf("unexpected result: res=%+v err=%v", res, err)
		}
		if compactCalls.Load() != 1 || calls.Load() != 2 || !sawSummary.Load() {
			t.Fatalf("expected 1 compact, 2 provider calls, summary seen; got compact=%d calls=%d sawSummary=%v",
				compactCalls.Load(), calls.Load(), sawSummary.Load())
		}
	})

	t.Run("stops_after_second_overflow", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"message":"prompt is too long"}}`)
		}))
		defer srv.Close()

		profDir := writeOpenAIProfile(t, srv.URL)
		drv, _, err := openDiskDriver(t, profDir, filepath.Join(t.TempDir(), "sess"), driver.OpenOptions{
			Compact: func(ctx context.Context, eng *relay.Engine) (string, string, bool, error) {
				return "summary", "", true, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer drv.Close()

		if _, err := drv.Engine().AppendObservation("user", false, []relay.Block{{Type: "text", Text: "still too long"}}); err != nil {
			t.Fatal(err)
		}
		res, err := drv.RunTurn(context.Background(), driver.TurnOptions{})
		if err == nil || res.Status != "error" || !res.CompactedRetry || res.Err == nil || !res.Err.ContextOverflow {
			t.Fatalf("expected bounded overflow error, got res=%+v err=%v", res, err)
		}
		if calls.Load() != 2 {
			t.Fatalf("expected exactly 2 provider calls, got %d", calls.Load())
		}
	})
}

func TestDriverResetFenceNonBlockingAndNoResurrection(t *testing.T) {
	started := make(chan struct{}, 1)
	var sawStale atomic.Bool
	var reqCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		n := reqCount.Add(1)
		if n == 1 {
			select {
			case started <- struct{}{}:
			default:
			}
			// Hold the connection open until aborted by Reset().
			<-r.Context().Done()
			return
		}
		if strings.Contains(string(raw), "STALE_TURN_SECRET") {
			sawStale.Store(true)
		}
		writeOpenAIStopJSON(w, "fresh_branch_answer")
	}))
	defer srv.Close()

	profDir := writeOpenAIProfile(t, srv.URL)
	drv, _, err := openDiskDriver(t, profDir, filepath.Join(t.TempDir(), "sess"), driver.OpenOptions{
	})
	if err != nil {
		t.Fatal(err)
	}
	defer drv.Close()

	if _, err := drv.Engine().AppendObservation("user", false, []relay.Block{{Type: "text", Text: "STALE_TURN_SECRET"}}); err != nil {
		t.Fatal(err)
	}

	turnDone := make(chan driver.TurnResult, 1)
	go func() {
		r, _ := drv.RunTurn(context.Background(), driver.TurnOptions{})
		turnDone <- r
	}()

	<-started
	leaf, br, err := drv.Reset()
	if err != nil || leaf != nil || len(drv.Engine().ActivePath()) != 0 {
		t.Fatalf("expected clean reset to fresh root branch, got leaf=%v br=%q err=%v", leaf, br, err)
	}

	select {
	case tr := <-turnDone:
		if tr.Status != "reset" {
			t.Fatalf("expected in-flight turn to exit with status=reset, got %+v", tr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight turn did not exit after Reset")
	}

	// New turn on reset branch must not see STALE_TURN_SECRET.
	if _, err := drv.Engine().AppendObservation("user", false, []relay.Block{{Type: "text", Text: "hello"}}); err != nil {
		t.Fatal(err)
	}
	res, err := drv.RunTurn(context.Background(), driver.TurnOptions{})
	if err != nil || res.Status != "completed" || res.Text != "fresh_branch_answer" {
		t.Fatalf("unexpected fresh turn result: res=%+v err=%v", res, err)
	}
	if sawStale.Load() {
		t.Fatal("STALE_TURN_SECRET resurrected after Reset")
	}
}

func TestDriverSlowDeltaConsumerCoalescesWithoutStall(t *testing.T) {
	const chunks = 400
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for i := 0; i < chunks; i++ {
			fmt.Fprintf(w, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n\n")
		}
		fmt.Fprintf(w, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprintf(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	profDir := writeOpenAIProfile(t, srv.URL)
	drv, _, err := openDiskDriver(t, profDir, filepath.Join(t.TempDir(), "sess"), driver.OpenOptions{
	})
	if err != nil {
		t.Fatal(err)
	}
	defer drv.Close()

	if _, err := drv.Engine().AppendObservation("user", false, []relay.Block{{Type: "text", Text: "stream"}}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var got strings.Builder
	res, err := drv.RunTurn(context.Background(), driver.TurnOptions{
		Callbacks: driver.TurnCallbacks{
			OnDelta: func(ev relay.Event) {
				if ev.BlockType == "text" {
					time.Sleep(100 * time.Microsecond)
					mu.Lock()
					got.WriteString(ev.Text)
					mu.Unlock()
				}
			},
		},
	})
	if err != nil || res.Status != "completed" {
		t.Fatalf("unexpected result: res=%+v err=%v", res, err)
	}
	if len(res.Text) != chunks || len(got.String()) != chunks {
		t.Fatalf("expected %d x chars (no dropped text on coalesce), got res=%d cb=%d", chunks, len(res.Text), len(got.String()))
	}
}

func TestRetryDelayNeverOverflowsOnLargeAttempt(t *testing.T) {
	maxD := 30 * time.Second
	for _, attempt := range []int{0, 1, 10, 31, 63, 100} {
		got := driver.RetryDelay(500*time.Millisecond, maxD, attempt, 0)
		if got <= 0 || got > maxD {
			t.Fatalf("attempt=%d produced invalid delay %v (max=%v)", attempt, got, maxD)
		}
	}
	if got := driver.RetryDelay(500*time.Millisecond, maxD, 0, 999999); got != maxD {
		t.Fatalf("expected huge RetryAfterMs to clamp to %v, got %v", maxD, got)
	}
}

func TestDriverAbortPendingToolsDoesNotReexecute(t *testing.T) {
	var calls atomic.Int32
	var seenBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if calls.Add(1) == 1 {
			writeOpenAIToolCallJSON(w, "tc_abort_1", "echo", `{"msg":"boom"}`)
			return
		}
		seenBody = string(raw)
		writeOpenAIStopJSON(w, "aborted_cleanly")
	}))
	defer srv.Close()

	var executed atomic.Int32
	profDir := writeOpenAIProfile(t, srv.URL)
	drv, _, err := openDiskDriver(t, profDir, filepath.Join(t.TempDir(), "sess"), driver.OpenOptions{
		Tools: func(_ context.Context, _ []relay.Block) []relay.Block {
			executed.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer drv.Close()

	if _, err := drv.Engine().AppendObservation("user", false, []relay.Block{{Type: "text", Text: "go"}}); err != nil {
		t.Fatal(err)
	}
	// Run a single L0 step to persist a dangling tool_use without executing tools (simulating crash mid-tool).
	drv.Engine().Run()
	drv.Engine().WaitIdle()

	n, err := drv.AbortPendingTools("interrupted by crash")
	if err != nil || n != 1 {
		t.Fatalf("expected AbortPendingTools to resolve 1 tool, got n=%d err=%v", n, err)
	}
	if executed.Load() != 0 {
		t.Fatalf("AbortPendingTools must never invoke tool executor, got %d calls", executed.Load())
	}
	if len(drv.Engine().PendingToolUses()) != 0 {
		t.Fatalf("expected 0 pending tools after AbortPendingTools")
	}

	res, err := drv.RunTurn(context.Background(), driver.TurnOptions{})
	if err != nil || res.Status != "completed" || res.Text != "aborted_cleanly" {
		t.Fatalf("expected completed 'aborted_cleanly', got res=%+v err=%v", res, err)
	}
	if !strings.Contains(seenBody, "tc_abort_1") || !strings.Contains(seenBody, "interrupted by crash") {
		t.Fatalf("expected synthetic error tool_result in next request, got:\n%s", seenBody)
	}
}

type memStreamProvider struct {
	fn func(ctx context.Context, req relay.ModelRequest, onDelta func(relay.Delta)) (relay.ActionResult, error)
}

func (m memStreamProvider) Stream(ctx context.Context, req relay.ModelRequest, onDelta func(relay.Delta)) (relay.ActionResult, error) {
	return m.fn(ctx, req, onDelta)
}

func TestDriverPureInMemoryZeroHTTPZeroDisk(t *testing.T) {
	prof, err := relay.NewProfile(relay.Manifest{
		Version:  3,
		Name:     "pure-mem",
		Provider: relay.ProviderConfig{Model: "local-mlx-7b"},
		Tools:    []relay.ToolDeclaration{{Name: "ping", Description: "ping"}},
	}, "You are a pure in-memory agent.")
	if err != nil {
		t.Fatalf("NewProfile without protocol/base_url failed: %v", err)
	}
	// Semantic fingerprint must be invariant to transport/deployment fields.
	profWithHTTP, err := relay.ParseProfile([]byte(`{
		"version": 3,
		"name": "pure-mem",
		"provider": {
			"protocol": "openai_chat",
			"base_url": "https://proxy.example.com/v1",
			"api_key_env": "SOME_KEY",
			"headers": {"X-Trace": "1"},
			"model": "local-mlx-7b"
		},
		"options": {"timeout_ms": 5000},
		"tools": [{"name": "ping", "description": "ping"}]
	}`), []byte("You are a pure in-memory agent."))
	if err != nil {
		t.Fatal(err)
	}
	if prof.Fingerprint != profWithHTTP.Fingerprint {
		t.Fatalf("semantic fingerprint drifted on transport-only fields: %s != %s", prof.Fingerprint, profWithHTTP.Fingerprint)
	}

	var step atomic.Int32
	drv, _, err := driver.Open(driver.OpenOptions{
		Profile:  prof,
		Provider: memStreamProvider{fn: func(ctx context.Context, req relay.ModelRequest, onDelta func(relay.Delta)) (relay.ActionResult, error) {
			if step.Add(1) == 1 {
				return relay.ActionResult{
					Content:    []relay.Block{{Type: "tool_use", ID: "tc1", Name: "ping", Input: map[string]any{}}},
					StopReason: "tool_use",
				}, nil
			}
			onDelta(relay.Delta{BlockIndex: 0, BlockType: "text", Text: "pure_ok"})
			return relay.ActionResult{
				Content:    []relay.Block{{Type: "text", Text: "pure_ok"}},
				StopReason: "end_turn",
			}, nil
		}},
		Tools: func(ctx context.Context, calls []relay.Block) []relay.Block {
			return []relay.Block{{Type: "tool_result", ToolUseID: calls[0].ID, Content: "pong"}}
		},
	})
	if err != nil {
		t.Fatalf("driver.Open(InMemory): %v", err)
	}
	defer drv.Close()

	if _, err := drv.Engine().AppendObservation("user", false, []relay.Block{{Type: "text", Text: "go"}}); err != nil {
		t.Fatal(err)
	}
	res, err := drv.RunTurn(context.Background(), driver.TurnOptions{MaxIterations: 4})
	if err != nil || res.Status != "completed" || res.Text != "pure_ok" || res.Iterations != 1 {
		t.Fatalf("unexpected in-memory turn result: res=%+v err=%v", res, err)
	}
}

func TestDriverSemanticHelpers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeOpenAIStopJSON(w, "hello back")
	}))
	defer srv.Close()

	profDir := writeOpenAIProfile(t, srv.URL)
	sessDir := filepath.Join(t.TempDir(), "sess")
	prof, err := store.LoadProfile(profDir)
	if err != nil {
		t.Fatalf("LoadProfile: %v", err)
	}
	st, err := store.OpenOrCreate(sessDir, filepath.Base(sessDir), prof.Fingerprint)
	if err != nil {
		t.Fatalf("OpenOrCreate: %v", err)
	}
	drv, ready, err := driver.Open(driver.OpenOptions{
		Profile:  prof,
		Store:    st,
		Provider: mustHTTPProvider(t, profDir),
	})
	if err != nil {
		t.Fatalf("driver.Open: %v", err)
	}
	defer drv.Close()

	// Ready() returns the same ReadyInfo captured at Open().
	if drv.Ready().SessionID != ready.SessionID || drv.Ready().ProfileFingerprint != ready.ProfileFingerprint {
		t.Fatalf("Ready() mismatch: got=%+v want=%+v", drv.Ready(), ready)
	}

	// Prompt() appends a user observation and executes a default turn.
	res, err := drv.Prompt(context.Background(), "hi")
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if res.Text != "hello back" {
		t.Fatalf("unexpected Prompt text: %q", res.Text)
	}
	leaf, ok := st.ActiveLeaf()
	if !ok || leaf.ID == "" {
		t.Fatalf("expected non-empty active leaf after Prompt")
	}

	// CheckoutRoot() resets active head to nil; Checkout(id) restores it.
	if head, _, err := drv.CheckoutRoot(); err != nil || head != nil {
		t.Fatalf("CheckoutRoot: head=%v err=%v", head, err)
	}
	head, _, err := drv.Checkout(leaf.ID)
	if err != nil || head == nil || *head != leaf.ID {
		t.Fatalf("Checkout(%s): head=%v err=%v", leaf.ID, head, err)
	}
}
