package session_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relay/ext/compiler"
	"relay/ext/driver"
	"relay/ext/hooks"
	"relay/ext/rpcclient"
	"relay/ext/runtime"
	"relay/ext/session"
	"relay/ext/store"
	"relay/internal/trace"
	"relay/tests/testutil"
)

func buildTestProfile(t *testing.T, baseURL string, extraTools string) string {
	t.Helper()
	srcDir := t.TempDir()
	toolsJSON := `[{"name":"read","description":"read","parameters":{"type":"object"}}]`
	if extraTools != "" {
		toolsJSON = extraTools
	}
	manifest := fmt.Sprintf(`{"version":3,"name":"sess-obs","provider":{"protocol":"openai_chat","base_url":%q,"model":"gpt-4o"},"tools":%s}`, baseURL, toolsJSON)
	if err := os.WriteFile(filepath.Join(srcDir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "system.md"), []byte("sys"), 0o644); err != nil {
		t.Fatal(err)
	}
	profDir := filepath.Join(t.TempDir(), "prof")
	if _, err := compiler.Build(srcDir, profDir); err != nil {
		t.Fatal(err)
	}
	return profDir
}

func TestSessionHostPreToolHookBlocksBeforeApproval(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	workDir := t.TempDir()
	relayCfgDir := filepath.Join(workDir, ".relay")
	if err := os.MkdirAll(relayCfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgJSON := `{"hooks":{"pre_tool_use":[{"command":"sh -c 'echo BLOCKED_BY_POLICY >&2; exit 2'"}]}}`
	if err := os.WriteFile(filepath.Join(relayCfgDir, "config.json"), []byte(cfgJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	var req2Body string
	var turn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := turn.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if cur == 1 {
			fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"a.txt\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		b, _ := json.Marshal(body)
		req2Body = string(b)
		fmt.Fprint(w, "data: {\"id\":\"c2\",\"choices\":[{\"delta\":{\"content\":\"acknowledged\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	profDir := buildTestProfile(t, srv.URL, "")
	sessDir := filepath.Join(t.TempDir(), "sess")
	rpc, err := rpcclient.Start(rpcclient.Config{BinaryPath: relayBin, ProfileDir: profDir, SessionDir: sessDir})
	if err != nil {
		t.Fatal(err)
	}
	defer rpc.Stop()

	var approvalCalled, toolExecuted atomic.Bool
	reg := runtime.NewRegistry()
	reg.Register("read", func(_ context.Context, _ string, _ map[string]any, _ func(string)) (string, bool, error) {
		toolExecuted.Store(true)
		return "secret", false, nil
	})
	hr, err := hooks.Load("", workDir)
	if err != nil {
		t.Fatal(err)
	}
	host := &session.Host{SessionDir: sessDir, WorkDir: workDir, RPC: rpc, Registry: reg, Hooks: hr}
	res := host.RunTurn(context.Background(), []trace.Block{{Type: trace.BlockText, Text: "read a.txt"}}, nil, session.TurnCallbacks{
		RequestApproval: func(_ context.Context, _ trace.Block) (bool, string) {
			approvalCalled.Store(true)
			return true, ""
		},
	})
	if res.Status != "completed" {
		t.Fatalf("expected completed turn after hook denial, got %+v", res)
	}
	if approvalCalled.Load() {
		t.Fatalf("RequestApproval must not be called when pre_tool_use hook denies")
	}
	if toolExecuted.Load() {
		t.Fatalf("tool handler must not execute when pre_tool_use hook denies")
	}
	if !strings.Contains(req2Body, "BLOCKED_BY_POLICY") {
		t.Fatalf("expected denial reason delivered to model on turn 2, got %s", req2Body)
	}
}

func TestSessionHostRetryAndCancelDuringBackoff(t *testing.T) {
	relayBin := testutil.BuildRelay(t)

	t.Run("retries_transient_429_and_completes", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, `{"error":{"message":"rate limited"}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"id\":\"ok\",\"choices\":[{\"delta\":{\"content\":\"recovered\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		profDir := buildTestProfile(t, srv.URL, "")
		sessDir := filepath.Join(t.TempDir(), "sess")
		rpc, err := rpcclient.Start(rpcclient.Config{BinaryPath: relayBin, ProfileDir: profDir, SessionDir: sessDir})
		if err != nil {
			t.Fatal(err)
		}
		defer rpc.Stop()

		var retryCount atomic.Int32
		host := &session.Host{SessionDir: sessDir, WorkDir: t.TempDir(), RPC: rpc, Registry: runtime.NewRegistry()}
		retry := driver.RetryPolicy{MaxRetries: 2, BaseDelay: 5 * time.Millisecond, MaxDelay: 25 * time.Millisecond}
		res := host.RunTurn(context.Background(), []trace.Block{{Type: trace.BlockText, Text: "hi"}}, &retry, session.TurnCallbacks{
			OnRetry: func(_, _ int, _ string, _ time.Duration) { retryCount.Add(1) },
		})
		if res.Status != "completed" || retryCount.Load() != 1 || calls.Load() != 2 {
			t.Fatalf("expected 1 retry and completed status, got res=%+v retries=%d calls=%d", res, retryCount.Load(), calls.Load())
		}
	})

	t.Run("cancel_during_retry_backoff_aborts_promptly", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"message":"rate limited"}}`)
		}))
		defer srv.Close()

		profDir := buildTestProfile(t, srv.URL, "")
		sessDir := filepath.Join(t.TempDir(), "sess")
		rpc, err := rpcclient.Start(rpcclient.Config{BinaryPath: relayBin, ProfileDir: profDir, SessionDir: sessDir})
		if err != nil {
			t.Fatal(err)
		}
		defer rpc.Stop()

		ctx, cancel := context.WithCancel(context.Background())
		host := &session.Host{SessionDir: sessDir, WorkDir: t.TempDir(), RPC: rpc, Registry: runtime.NewRegistry()}
		retry := driver.RetryPolicy{MaxRetries: 3, BaseDelay: 5 * time.Second, MaxDelay: 10 * time.Second}
		start := time.Now()
		res := host.RunTurn(ctx, []trace.Block{{Type: trace.BlockText, Text: "hi"}}, &retry, session.TurnCallbacks{
			OnRetry: func(_, _ int, _ string, _ time.Duration) { cancel() },
		})
		if res.Status != "aborted" {
			t.Fatalf("expected aborted status on cancel during backoff, got %+v", res)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("expected prompt abort during backoff, took %v", elapsed)
		}
	})
}

func TestSessionHostMidToolCancelPairsInterruptedTool(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_hang\",\"type\":\"function\",\"function\":{\"name\":\"read\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	profDir := buildTestProfile(t, srv.URL, "")
	sessDir := filepath.Join(t.TempDir(), "sess")
	rpc, err := rpcclient.Start(rpcclient.Config{BinaryPath: relayBin, ProfileDir: profDir, SessionDir: sessDir})
	if err != nil {
		t.Fatal(err)
	}
	defer rpc.Stop()

	ctx, cancel := context.WithCancel(context.Background())
	reg := runtime.NewRegistry()
	reg.Register("read", func(tctx context.Context, _ string, _ map[string]any, _ func(string)) (string, bool, error) {
		cancel()
		<-tctx.Done()
		return "", true, tctx.Err()
	})
	host := &session.Host{SessionDir: sessDir, WorkDir: t.TempDir(), RPC: rpc, Registry: reg}
	res := host.RunTurn(ctx, []trace.Block{{Type: trace.BlockText, Text: "run"}}, nil, session.TurnCallbacks{})
	if res.Status != "aborted" {
		t.Fatalf("expected aborted status, got %+v", res)
	}
	rpc.Stop()

	// Verify the persisted session has zero dangling tool_use blocks (tool_result was paired).
	l, err := store.Open(sessDir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	path := l.PathToRoot(l.ActiveLeafID())
	if len(path) == 0 || path[len(path)-1].Source != "tool" {
		t.Fatalf("expected last persisted entry to be paired tool observation, got %+v", path)
	}
}

func TestSessionHostDoesNotDuplicateOutputOnMidStreamRetryableError(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"id\":\"m1\",\"choices\":[{\"delta\":{\"content\":\"already-printed \"}}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		// Stall past stream_idle_timeout_ms so provider returns retryable upstream_error AFTER emitting visible delta.
		<-r.Context().Done()
	}))
	defer srv.Close()

	srcDir := t.TempDir()
	manifest := fmt.Sprintf(`{"version":3,"name":"mid-stream","provider":{"protocol":"openai_chat","base_url":%q,"model":"gpt-4o","stream_idle_timeout_ms":80}}`, srv.URL)
	if err := os.WriteFile(filepath.Join(srcDir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "system.md"), []byte("sys"), 0o644); err != nil {
		t.Fatal(err)
	}
	profDir := filepath.Join(t.TempDir(), "prof")
	if _, err := compiler.Build(srcDir, profDir); err != nil {
		t.Fatal(err)
	}
	sessDir := filepath.Join(t.TempDir(), "sess")

	var mu sync.Mutex
	var deltas []string
	rpc, err := rpcclient.Start(rpcclient.Config{
		BinaryPath: relayBin,
		ProfileDir: profDir,
		SessionDir: sessDir,
		OnDelta: func(_, txt string) {
			mu.Lock()
			deltas = append(deltas, txt)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rpc.Stop()

	host := &session.Host{SessionDir: sessDir, WorkDir: t.TempDir(), RPC: rpc, Registry: runtime.NewRegistry()}
	retry := driver.RetryPolicy{MaxRetries: 2, BaseDelay: 5 * time.Millisecond, MaxDelay: 10 * time.Millisecond}
	res := host.RunTurn(context.Background(), []trace.Block{{Type: trace.BlockText, Text: "go"}}, &retry, session.TurnCallbacks{})
	if res.Status != "error" {
		t.Fatalf("expected error on stalled stream, got %+v", res)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected zero retries after visible output was already streamed (got %d calls, deltas=%v)", got, deltas)
	}
}

func TestSessionHostPropagatesPromptCacheKeyAndCacheUsage(t *testing.T) {
	var gotCacheKey string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		gotCacheKey, _ = body["prompt_cache_key"].(string)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"chatcmpl-cache\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"cached ok\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"chatcmpl-cache\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":25,\"prompt_tokens_details\":{\"cached_tokens\":800}}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	workDir := t.TempDir()
	srcDir := t.TempDir()
	t.Setenv("HTTP_PROXY", srv.URL)
	t.Setenv("NO_PROXY", "")
	manifest := `{"version":3,"name":"cache-test","provider":{"protocol":"openai_chat","base_url":"http://api.openai.com/v1","model":"gpt-4o-mini"},"tools":[]}`
	if err := os.WriteFile(filepath.Join(srcDir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "system.md"), []byte("You are a test assistant.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	profileDir := filepath.Join(t.TempDir(), "profile")
	if _, err := compiler.Build(srcDir, profileDir); err != nil {
		t.Fatalf("compiler.Build: %v", err)
	}

	sessionDir := filepath.Join(t.TempDir(), "sess-cache-affinity-42")
	proc, err := rpcclient.Start(rpcclient.Config{
		BinaryPath: testutil.BuildRelay(t),
		ProfileDir: profileDir,
		SessionDir: sessionDir,
	})
	if err != nil {
		t.Fatalf("rpcclient.Start: %v", err)
	}
	defer proc.Stop()

	host := &session.Host{
		SessionDir: sessionDir,
		WorkDir:    workDir,
		RPC:        proc,
		Registry:   runtime.NewRegistry(),
	}
	res := host.RunTurn(context.Background(), []trace.Block{{Type: trace.BlockText, Text: "ping"}}, nil, session.TurnCallbacks{})
	if res.Status != "completed" {
		t.Fatalf("expected completed, got %+v", res)
	}
	mu.Lock()
	ck := gotCacheKey
	mu.Unlock()
	if ck != "sess-cache-affinity-42" {
		t.Fatalf("expected relay rpc to forward prompt_cache_key=sess-cache-affinity-42, got %q", ck)
	}
	if res.InTokens != 1000 || res.OutTokens != 25 || res.CacheReadTokens != 800 {
		t.Fatalf("unexpected usage propagation: %+v", res)
	}
	if got := res.FormatUsage(); got != "in=1000 out=25 cache_read=800" {
		t.Fatalf("unexpected FormatUsage: %q", got)
	}
}

func TestSessionHostAutoCompactsOnceOnContextOverflow(t *testing.T) {
	t.Run("compacts_history_on_413_and_completes", func(t *testing.T) {
		var calls atomic.Int32
		var sawCompaction atomic.Bool
		var sawOldTurnAfterCompact atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			raw, _ := json.Marshal(body)
			payload := string(raw)

			switch n {
			case 1:
				// Turn 1 succeeds and establishes prior history.
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"id\":\"t1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"turn1-reply\"}}]}\n\n")
				fmt.Fprint(w, "data: {\"id\":\"t1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			case 2:
				// Turn 2 first attempt overflows with HTTP 413.
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				fmt.Fprint(w, `{"error":{"message":"prompt too long"}}`)
			default:
				// Turn 2 retried after compaction: should contain compaction summary and omit raw turn1-reply.
				if strings.Contains(payload, "kind=\\\"compaction\\\"") || strings.Contains(payload, `kind="compaction"`) || strings.Contains(payload, "Compacted ") {
					sawCompaction.Store(true)
				}
				if strings.Contains(payload, "OLD_UNIQUE_TURN1_PAYLOAD") {
					sawOldTurnAfterCompact.Store(true)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"id\":\"t2\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"recovered-ok\"}}]}\n\n")
				fmt.Fprint(w, "data: {\"id\":\"t2\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			}
		}))
		defer srv.Close()

		profDir := buildTestProfile(t, srv.URL, "[]")
		sessDir := filepath.Join(t.TempDir(), "sess-overflow-ok")
		proc, err := rpcclient.Start(rpcclient.Config{
			BinaryPath: testutil.BuildRelay(t),
			ProfileDir: profDir,
			SessionDir: sessDir,
		})
		if err != nil {
			t.Fatalf("rpcclient.Start: %v", err)
		}
		defer proc.Stop()

		host := &session.Host{
			SessionDir: sessDir,
			WorkDir:    t.TempDir(),
			RPC:        proc,
			Registry:   runtime.NewRegistry(),
		}
		// Turn 1
		r1 := host.RunTurn(context.Background(), []trace.Block{{Type: trace.BlockText, Text: "OLD_UNIQUE_TURN1_PAYLOAD " + strings.Repeat("x", 200)}}, nil, session.TurnCallbacks{})
		if r1.Status != "completed" {
			t.Fatalf("turn 1 failed: %+v", r1)
		}
		// Turn 2 triggers 413 -> auto-compact -> retry -> completed
		var compactedKept string
		r2 := host.RunTurn(context.Background(), []trace.Block{{Type: trace.BlockText, Text: "turn2-follow-up"}}, nil, session.TurnCallbacks{
			OnContextOverflow: func(_ context.Context) (string, string, bool) {
				return session.BuildCompactionSummary(sessDir, 1)
			},
			OnCompacted: func(firstKeptID string) {
				compactedKept = firstKeptID
			},
		})
		if r2.Status != "completed" {
			t.Fatalf("turn 2 expected completed after compaction, got %+v", r2)
		}
		if compactedKept == "" {
			t.Fatalf("expected OnCompacted callback with non-empty firstKeptID")
		}
		if !sawCompaction.Load() {
			t.Fatalf("expected post-compaction provider request to include compaction summary")
		}
		if calls.Load() != 3 {
			t.Fatalf("expected 3 total provider calls (t1 + t2-413 + t2-recovered), got %d", calls.Load())
		}
	})

	t.Run("single_attempt_guard_prevents_infinite_loop", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			if n == 1 {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"id\":\"t1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n")
				fmt.Fprint(w, "data: {\"id\":\"t1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
				return
			}
			// Always overflow on Turn 2 even after compaction.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			fmt.Fprint(w, `{"error":{"message":"still too long"}}`)
		}))
		defer srv.Close()

		profDir := buildTestProfile(t, srv.URL, "[]")
		sessDir := filepath.Join(t.TempDir(), "sess-overflow-loop")
		proc, err := rpcclient.Start(rpcclient.Config{
			BinaryPath: testutil.BuildRelay(t),
			ProfileDir: profDir,
			SessionDir: sessDir,
		})
		if err != nil {
			t.Fatalf("rpcclient.Start: %v", err)
		}
		defer proc.Stop()

		host := &session.Host{
			SessionDir: sessDir,
			WorkDir:    t.TempDir(),
			RPC:        proc,
			Registry:   runtime.NewRegistry(),
		}
		r1 := host.RunTurn(context.Background(), []trace.Block{{Type: trace.BlockText, Text: "turn1"}}, nil, session.TurnCallbacks{})
		if r1.Status != "completed" {
			t.Fatalf("turn 1 failed: %+v", r1)
		}
		var compactCalls atomic.Int32
		r2 := host.RunTurn(context.Background(), []trace.Block{{Type: trace.BlockText, Text: "turn2"}}, nil, session.TurnCallbacks{
			OnContextOverflow: func(_ context.Context) (string, string, bool) {
				compactCalls.Add(1)
				return session.BuildCompactionSummary(sessDir, 1)
			},
		})
		if r2.Status != "error" || r2.Err == nil || !driver.IsContextOverflow(r2.Err.Code, r2.Err.Message) {
			t.Fatalf("expected terminal context_overflow error after single compaction, got %+v", r2)
		}
		if compactCalls.Load() != 1 {
			t.Fatalf("expected exactly 1 compaction attempt, got %d", compactCalls.Load())
		}
		if calls.Load() != 3 {
			t.Fatalf("expected 3 total provider calls (t1 + t2-413 + t2-post-compact-413), got %d", calls.Load())
		}
	})
}
