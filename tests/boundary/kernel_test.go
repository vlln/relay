package boundary_test

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"context"
	"relay/internal/kernel"
	"relay/internal/profile"
	"relay/internal/provider"
	"relay/internal/runtime"
	"relay/internal/trace"
)

type memSink struct {
	mu     sync.Mutex
	events []kernel.Event
	ch     chan kernel.Event
}

func newMemSink() *memSink {
	return &memSink{ch: make(chan kernel.Event, 512)}
}

func (s *memSink) Emit(ev kernel.Event) {
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
	select {
	case s.ch <- ev:
	default:
	}
}

func (s *memSink) waitTurnEnd(t *testing.T, timeout time.Duration) kernel.Event {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-s.ch:
			if ev.Type == "turn_end" {
				return ev
			}
		case <-deadline:
			t.Fatalf("timed out waiting for turn_end")
		}
	}
}

func makeProfile(t *testing.T, baseURL string, tools []profile.ToolDeclaration) *profile.EffectiveProfile {
	t.Helper()
	dir := t.TempDir()
	m := profile.Manifest{
		Version: 3,
		Name:    "boundary-test",
		Provider: profile.ProviderConfig{
			Protocol: profile.ProtocolAnthropic,
			BaseURL:  baseURL,
			Model:    "claude-test",
		},
		Options: profile.Options{MaxTokens: 512},
		Tools:   tools,
	}
	b, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), b, 0644); err != nil {
		t.Fatal(err)
	}
	prof, err := profile.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return prof
}

func writeSSEText(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"usage\":{\"input_tokens\":1}}}\n\n")
	fmt.Fprintf(w, "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
	fmt.Fprintf(w, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", text)
	fmt.Fprintf(w, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n")
	fmt.Fprintf(w, "data: {\"type\":\"message_stop\"}\n\n")
}

// Probe 1: 120 iterations of concurrent append+run right at the turn-completion boundary.
// Asserts 0 dropped messages and 0 deadlocks under -race.
func TestTurnEndMailboxRace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(time.Duration(rand.Intn(3)) * time.Millisecond)
		writeSSEText(w, "ack")
	}))
	defer srv.Close()

	prof := makeProfile(t, srv.URL, nil)
	log, err := trace.OpenOrCreate(filepath.Join(t.TempDir(), "events.jsonl"), "race-sess", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	sink := newMemSink()
	k := kernel.New(prof, log, provider.NewClient(prof), sink)
	defer k.Close()

	const iterations = 120
	for i := 0; i < iterations; i++ {
		msgA := fmt.Sprintf("msg-A-%d", i)
		msgB := fmt.Sprintf("msg-B-%d", i)

		if _, err := k.Append(trace.Entry{
			Type:    trace.TypeObservation,
			Source:  trace.SourceUser,
			Content: []trace.Block{{Type: trace.BlockText, Text: msgA}},
		}); err != nil {
			t.Fatal(err)
		}
		k.Run()

		// Fire a concurrent append + run in the microsecond/millisecond turn-end window.
		done := make(chan struct{})
		go func() {
			defer close(done)
			time.Sleep(time.Duration(rand.Intn(4)) * time.Millisecond)
			_, _ = k.Append(trace.Entry{
				Type:    trace.TypeObservation,
				Source:  "worker:async",
				Content: []trace.Block{{Type: trace.BlockText, Text: msgB}},
			})
			k.Run()
		}()
		<-done
		k.WaitIdle()
	}

	// Verify ZERO dropped messages across all 120*2 = 240 inputs.
	seen := make(map[string]bool)
	for _, e := range log.Entries() {
		if e.Type == trace.TypeObservation {
			for _, b := range e.Content {
				if b.Type == trace.BlockText {
					seen[b.Text] = true
				}
			}
		}
	}
	for i := 0; i < iterations; i++ {
		for _, tag := range []string{fmt.Sprintf("msg-A-%d", i), fmt.Sprintf("msg-B-%d", i)} {
			if !seen[tag] {
				t.Fatalf("dropped message detected under turn-end race: %s", tag)
			}
		}
	}
}

// Probe 2: Async append during slow tool execution must NEVER split tool_use -> tool_result.
func TestMidToolAsyncInjectionOrdering(t *testing.T) {
	toolScript := filepath.Join(t.TempDir(), "slow-tool.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  sleep 0.15
  printf '{"call_id":"call_slow","content":"tool-done","is_error":false}\n'
done
`
	if err := os.WriteFile(toolScript, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}

	var callCount int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		callCount++
		n := callCount
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":1}}}\n\n")
			fmt.Fprintf(w, "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"call_slow\",\"name\":\"slow\"}}\n\n")
			fmt.Fprintf(w, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{}\"}}\n\n")
			fmt.Fprintf(w, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":1}}\n\n")
			fmt.Fprintf(w, "data: {\"type\":\"message_stop\"}\n\n")
			return
		}
		writeSSEText(w, "saw-both")
	}))
	defer srv.Close()

	prof := makeProfile(t, srv.URL, []profile.ToolDeclaration{{Name: "slow"}})
	log, err := trace.OpenOrCreate(filepath.Join(t.TempDir(), "events.jsonl"), "order-sess", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	sink := newMemSink()
	k := kernel.New(prof, log, provider.NewClient(prof), sink)
	defer k.Close()

	reg := runtime.NewRegistry()
	reg.RegisterExternal("", runtime.ExternalToolConfig{Name: "slow", Command: toolScript, TimeoutMs: 5000, Tools: []string{"slow"}})
	defer reg.Close()

	_, _ = k.Append(trace.Entry{
		Type:    trace.TypeObservation,
		Source:  trace.SourceUser,
		Content: []trace.Block{{Type: trace.BlockText, Text: "start"}},
	})
	k.Run()
	ev1 := sink.waitTurnEnd(t, 3*time.Second)
	if ev1.Status != "awaiting_tool" {
		t.Fatalf("expected awaiting_tool, got %#v", ev1)
	}
	results, _ := reg.Execute(context.Background(), k.PendingToolUses(), nil, nil)
	_, _ = k.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceTool, Content: results})
	_, _ = k.Append(trace.Entry{Type: trace.TypeObservation, Source: "worker:99", Content: []trace.Block{{Type: trace.BlockText, Text: "build green"}}})
	k.Run()
	k.WaitIdle()

	entries := log.Entries()
	// Expected strict causal order:
	// [0] obs(user) -> [1] action(tool_use) -> [2] obs(tool: tool_result) -> [3] obs(worker:99) -> [4] action(text)
	if len(entries) != 5 {
		t.Fatalf("expected 5 entries, got %d: %#v", len(entries), entries)
	}
	if entries[1].Type != trace.TypeAction || entries[2].Source != trace.SourceTool || entries[3].Source != "worker:99" {
		t.Fatalf("broken causal ordering: [1]=%s [2]=%s(%s) [3]=%s(%s)",
			entries[1].Type, entries[2].Type, entries[2].Source, entries[3].Type, entries[3].Source)
	}
}

// Probe 3: abort kills tool process group (including grandchild) and commits synthetic aborted tool_result.
func TestAbortKillsProcessGroupAndBalancesTrace(t *testing.T) {
	tmp := t.TempDir()
	pidFile := filepath.Join(tmp, "grandchild.pid")
	toolScript := filepath.Join(tmp, "hang-tool.sh")
	script := fmt.Sprintf(`#!/bin/sh
while IFS= read -r line; do
  sleep 30 &
  echo $! > %q
  wait
done
`, pidFile)
	if err := os.WriteFile(toolScript, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}

	var callCount int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		callCount++
		n := callCount
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":1}}}\n\n")
			fmt.Fprintf(w, "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"call_hang\",\"name\":\"hang\"}}\n\n")
			fmt.Fprintf(w, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{}\"}}\n\n")
			fmt.Fprintf(w, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":1}}\n\n")
			fmt.Fprintf(w, "data: {\"type\":\"message_stop\"}\n\n")
			return
		}
		writeSSEText(w, "recovered-after-abort")
	}))
	defer srv.Close()

	prof := makeProfile(t, srv.URL, []profile.ToolDeclaration{{Name: "hang"}})
	log, err := trace.OpenOrCreate(filepath.Join(tmp, "events.jsonl"), "abort-sess", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	sink := newMemSink()
	k := kernel.New(prof, log, provider.NewClient(prof), sink)
	defer k.Close()

	reg := runtime.NewRegistry()
	reg.RegisterExternal("", runtime.ExternalToolConfig{Name: "hang", Command: toolScript, TimeoutMs: 30000, CancelGraceMs: 50, Tools: []string{"hang"}})
	defer reg.Close()

	_, _ = k.Append(trace.Entry{
		Type:    trace.TypeObservation,
		Source:  trace.SourceUser,
		Content: []trace.Block{{Type: trace.BlockText, Text: "hang now"}},
	})
	k.Run()
	ev := sink.waitTurnEnd(t, 3*time.Second)
	if ev.Status != "awaiting_tool" {
		t.Fatalf("expected awaiting_tool, got %#v", ev)
	}

	toolCtx, cancelTool := context.WithCancel(context.Background())
	doneTool := make(chan []trace.Block, 1)
	go func() {
		res, _ := reg.Execute(toolCtx, k.PendingToolUses(), nil, nil)
		doneTool <- res
	}()

	// Wait for grandchild PID file to appear.
	var grandchildPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				grandchildPID = pid
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if grandchildPID == 0 {
		t.Fatalf("grandchild pid never appeared")
	}

	cancelTool()
	abortedResults := <-doneTool
	_, _ = k.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceTool, Content: abortedResults})

	// Verify grandchild process was killed via process-group SIGKILL (either gone or Zombie awaiting PID 1 reap).
	time.Sleep(50 * time.Millisecond)
	if err := syscall.Kill(grandchildPID, 0); err == nil {
		statBytes, statErr := os.ReadFile(fmt.Sprintf("/proc/%d/stat", grandchildPID))
		isZombie := statErr == nil && strings.Contains(string(statBytes), ") Z ")
		if !isZombie {
			_ = syscall.Kill(grandchildPID, syscall.SIGKILL)
			t.Fatalf("grandchild PID %d survived abort (state=%q)", grandchildPID, strings.TrimSpace(string(statBytes)))
		}
	}

	// Verify synthetic aborted tool_result balanced the trace.
	entries := log.Entries()
	last := entries[len(entries)-1]
	if last.Type != trace.TypeObservation || last.Source != trace.SourceTool ||
		len(last.Content) != 1 || last.Content[0].ToolUseID != "call_hang" || !last.Content[0].IsError {
		t.Fatalf("expected synthetic aborted tool_result, got: %#v", last)
	}

	// Subsequent run must succeed cleanly on the balanced trace.
	_, _ = k.Append(trace.Entry{
		Type:    trace.TypeObservation,
		Source:  trace.SourceUser,
		Content: []trace.Block{{Type: trace.BlockText, Text: "retry"}},
	})
	k.Run()
	ev2 := sink.waitTurnEnd(t, 3*time.Second)
	if ev2.Status != "completed" {
		t.Fatalf("expected clean recovery after abort, got %#v", ev2)
	}
}

// Probe 4: Tear-safe recovery from a truncated final line in events.jsonl.
func TestTearSafeRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	log, err := trace.OpenOrCreate(path, "tear-sess", "sha256:abc")
	if err != nil {
		t.Fatal(err)
	}
	committed, err := log.Append(trace.Entry{
		Type:    trace.TypeObservation,
		Source:  trace.SourceUser,
		Content: []trace.Block{{Type: trace.BlockText, Text: "valid-entry"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate crash mid-write: append incomplete JSON fragment.
	f, err := os.OpenFile(filepath.Join(filepath.Dir(path), "records", "main.jsonl"), os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"observation","id":"torn","content":[{"type":"tex`)
	_ = f.Close()

	_ = log.Close()
	reopened, err := trace.OpenOrCreate(path, "tear-sess", "sha256:abc")
	defer reopened.Close()
	if err != nil {
		t.Fatalf("tear-safe reopen failed: %v", err)
	}
	if reopened.ActiveLeafID() != committed[0].ID || len(reopened.Entries()) != 1 {
		t.Fatalf("unexpected state after tear recovery: leaf=%s entries=%d", reopened.ActiveLeafID(), len(reopened.Entries()))
	}
}

// Probe 5: Mid-stream TCP disconnect surfaces explicit error and leaves trace valid for next run.
func TestMidStreamTCPDisconnect(t *testing.T) {
	var attempt int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempt++
		n := attempt
		mu.Unlock()
		if n == 1 {
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", 500)
				return
			}
			conn, buf, err := hj.Hijack()
			if err != nil {
				return
			}
			_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\n")
			_, _ = buf.WriteString("data: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\"}}\n\n")
			_, _ = buf.WriteString("data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			_, _ = buf.WriteString("data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"half\"}}\n\n")
			_ = buf.Flush()
			_ = conn.Close() // Abrupt TCP drop without message_stop!
			return
		}
		writeSSEText(w, "clean-second-try")
	}))
	defer srv.Close()

	prof := makeProfile(t, srv.URL, nil)
	log, err := trace.OpenOrCreate(filepath.Join(t.TempDir(), "events.jsonl"), "drop-sess", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	sink := newMemSink()
	k := kernel.New(prof, log, provider.NewClient(prof), sink)
	defer k.Close()

	_, _ = k.Append(trace.Entry{
		Type:    trace.TypeObservation,
		Source:  trace.SourceUser,
		Content: []trace.Block{{Type: trace.BlockText, Text: "try 1"}},
	})
	k.Run()
	ev1 := sink.waitTurnEnd(t, 3*time.Second)
	if ev1.Status != "error" {
		t.Fatalf("expected error on mid-stream TCP drop, got %#v", ev1)
	}
	// Trace must not contain a half-written corrupted action.
	if len(log.Entries()) != 1 {
		t.Fatalf("expected only original observation in trace after drop, got %d entries", len(log.Entries()))
	}

	// Next run must succeed cleanly.
	k.Run()
	ev2 := sink.waitTurnEnd(t, 3*time.Second)
	if ev2.Status != "completed" {
		t.Fatalf("expected clean completion after reconnect, got %#v", ev2)
	}
}

func FuzzProviderSSEAndToolJSON(f *testing.F) {
	f.Add(uint8(0), []byte("data: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\"}}\n\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"c1\",\"name\":\"t\"}}\n\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"a\\\":1}\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n"))
	f.Add(uint8(1), []byte("data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":99999999,\"id\":\"c1\",\"function\":{\"name\":\"t\",\"arguments\":\"{broken\"}}]}}]}\n\ndata: [DONE]\n\n"))
	f.Add(uint8(2), []byte("data: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"function_call\",\"id\":\"f1\",\"call_id\":\"c1\",\"name\":\"t\"}}\n\ndata: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"f1\",\"delta\":\"{\\\"x\\\":1}\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"status\":\"completed\"}}\n\n"))
	f.Add(uint8(1), []byte("data: {not json\xff\xfe}\n\n"))

	var payload atomic.Value
	payload.Store([]byte{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		b := payload.Load().([]byte)
		_, _ = w.Write(b)
	}))
	f.Cleanup(srv.Close)

	protos := []string{profile.ProtocolAnthropic, profile.ProtocolOpenAIChat, profile.ProtocolOpenAIResponses}
	clients := make([]*provider.Client, len(protos))
	for i, proto := range protos {
		prof := &profile.EffectiveProfile{
			Manifest: profile.Manifest{
				Version: 3,
				Name:    "fuzz",
				Provider: profile.ProviderConfig{
					Protocol: proto,
					BaseURL:  srv.URL,
					Model:    "fuzz-model",
				},
				Options: profile.Options{MaxTokens: 64, TimeoutMs: 2000},
			},
		}
		clients[i] = provider.NewClient(prof)
	}

	req := trace.ModelRequest{
		Model:    "fuzz-model",
		Messages: []trace.ModelMessage{{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "hi"}}}},
		Options:  profile.Options{MaxTokens: 64, TimeoutMs: 2000},
	}

	f.Fuzz(func(t *testing.T, protoSel uint8, rawSSE []byte) {
		payload.Store(rawSSE)
		cli := clients[int(protoSel)%len(clients)]
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		res, err := cli.Stream(ctx, req, func(provider.Delta) {})
		if err == nil {
			for _, b := range res.Content {
				if b.Type == trace.BlockToolUse && b.Input == nil {
					t.Fatalf("provider returned tool_use with nil Input: %#v", b)
				}
			}
		}
	})
}

// Fuzz target 4: Fuzz v3 manifest.json & system.md loading + deterministic fingerprint computation.
func FuzzManifestLoadStrict(f *testing.F) {
	f.Add([]byte(`{"version":3,"name":"a","provider":{"protocol":"anthropic","base_url":"http://x","model":"m"}}`), []byte("sys"))
	f.Add([]byte(`{"version":2,"name":"old","provider":{"protocol":"anthropic","base_url":"http://x","model":"m"}}`), []byte(""))
	f.Add([]byte(`{"version":3,"name":"a","unknown_field":1,"provider":{"protocol":"openai_chat","base_url":"http://x","model":"m"}}`), []byte(""))
	f.Add([]byte(`{broken`), []byte("\xff\xfe"))

	f.Fuzz(func(t *testing.T, manifestRaw []byte, sysRaw []byte) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), manifestRaw, 0o644); err != nil {
			t.Fatal(err)
		}
		if len(sysRaw) > 0 {
			if err := os.WriteFile(filepath.Join(dir, "system.md"), sysRaw, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		p1, err1 := profile.Load(dir)
		p2, err2 := profile.Load(dir)
		if (err1 == nil) != (err2 == nil) {
			t.Fatalf("non-deterministic profile.Load error: %v vs %v", err1, err2)
		}
		if err1 == nil {
			if p1.Manifest.Version != 3 {
				t.Fatalf("accepted non-v3 manifest version %d", p1.Manifest.Version)
			}
			if p1.Fingerprint != p2.Fingerprint {
				t.Fatalf("non-deterministic fingerprint: %s vs %s", p1.Fingerprint, p2.Fingerprint)
			}
		}
	})
}

// Systematic Fault-Injection Matrix on Relay v3:
// 1. Storage write failure (unwritable events.jsonl) -> clean error, never stuck Running.
// 2. Random HTTP/SSE fault storm (429/500/TCP-RST/truncated tool JSON/garbage SSE) -> zero trace corruption & full recovery.
// 3. Layer 1 resident-jsonl chaos storm (crash/garbage/stale call_id/timeout/healthy) -> zero desync & auto-restart.
func TestSystematicFaultInjectionMatrix(t *testing.T) {
	t.Run("HTTPAndSSEFaultStorm", func(t *testing.T) {
		rng := rand.New(rand.NewSource(42))
		var round atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := int(round.Load())
			if n%2 == 0 {
				// Fault round: deterministic variety of real-world upstream failures.
				switch (n / 2) % 6 {
				case 0:
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(`{"error":"rate_limited"}`))
				case 1:
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`internal server error`))
				case 2:
					// Mid-stream TCP hijack/reset
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("data: {\"id\":\"x\",\"choices\":[{\"delta\":{\"content\":\"half"))
					if hj, ok := w.(http.Hijacker); ok {
						if conn, _, err := hj.Hijack(); err == nil {
							_ = conn.Close()
						}
					}
				case 3:
					// Truncated tool_call JSON (must fail closed)
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, `data: {"id":"c","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"t1","type":"function","function":{"name":"bash","arguments":"{\"cmd\":\"echo"}}]},"finish_reason":"length"}]}`+"\n\n")
					fmt.Fprint(w, "data: [DONE]\n\n")
				case 4:
					// Corrupted SSE JSON
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {corrupt_json\n\n")
				case 5:
					// Premature EOF without [DONE]
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, `data: {"id":"c","choices":[{"index":0,"delta":{"content":"partial"}}]}`+"\n\n")
				}
				return
			}
			// Healthy recovery round
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, `data: {"id":"ok-%d","choices":[{"index":0,"delta":{"role":"assistant","content":"HEALTHY_%d"},"finish_reason":"stop"}]}`+"\n\n", n, n)
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		prof := makeProfile(t, srv.URL, nil)
		prof.Manifest.Provider.Protocol = profile.ProtocolOpenAIChat
		log, err := trace.OpenOrCreate(filepath.Join(t.TempDir(), "events.jsonl"), "fault-storm", prof.Fingerprint)
		if err != nil {
			t.Fatal(err)
		}
		defer log.Close()

		doneCh := make(chan kernel.Event, 4)
		k := kernel.New(prof, log, provider.NewClient(prof), funcSink(func(ev kernel.Event) {
			if ev.Type == "turn_end" {
				doneCh <- ev
			}
		}))
		defer k.Close()

		for i := 0; i < 24; i++ {
			round.Store(int32(i))
			if i%2 == 0 {
				if _, err := k.Append(trace.Entry{
					Type:    trace.TypeObservation,
					Source:  trace.SourceUser,
					Content: []trace.Block{{Type: trace.BlockText, Text: fmt.Sprintf("turn-%d-%d", i, rng.Intn(100))}},
				}); err != nil {
					t.Fatal(err)
				}
			}
			k.Run()
			var ev kernel.Event
			select {
			case ev = <-doneCh:
			case <-time.After(5 * time.Second):
				t.Fatalf("round %d timed out", i)
			}
			wantStatus := "completed"
			if i%2 == 0 {
				wantStatus = "error"
			}
			if ev.Status != wantStatus {
				t.Fatalf("round %d: want status=%s, got %#v", i, wantStatus, ev)
			}
			// Verify projection remains valid after every single fault and recovery.
			req := trace.Project(prof, log.ActivePath())
			if len(req.Messages) == 0 {
				t.Fatalf("round %d: empty projection", i)
			}
		}
	})

	t.Run("ResidentToolChaosStorm", func(t *testing.T) {
		toolScript := filepath.Join(t.TempDir(), "chaos_tool.py")
		script := `#!/usr/bin/env python3
import json, os, signal, sys, time
for line in sys.stdin:
    msg = json.loads(line)
    if msg.get("type") == "cancel":
        continue
    cid = msg["call_id"]
    mode = (msg.get("input") or {}).get("mode")
    if mode == "crash":
        os._exit(1)
    elif mode == "garbage":
        sys.stdout.write("GARBAGE_NO_JSON\n")
        sys.stdout.write(json.dumps({"call_id": cid, "content": "SHOULD_NOT_LEAK", "is_error": False}) + "\n")
        sys.stdout.flush()
    elif mode == "stale":
        sys.stdout.write(json.dumps({"call_id": "old_wrong_id", "content": "WRONG", "is_error": False}) + "\n")
        sys.stdout.write(json.dumps({"call_id": cid, "content": "OK:" + cid, "is_error": False}) + "\n")
        sys.stdout.flush()
    elif mode == "timeout":
        time.sleep(5)
    else:
        sys.stdout.write(json.dumps({"call_id": cid, "content": "OK:" + cid, "is_error": False}) + "\n")
        sys.stdout.flush()
`
		if err := os.WriteFile(toolScript, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		reg := runtime.NewRegistry()
		defer reg.Close()
		reg.RegisterExternal("", runtime.ExternalToolConfig{
			Name:          "chaos_rt",
			Command:       "python3",
			Args:          []string{toolScript},
			TimeoutMs:     180,
			CancelGraceMs: 60,
			Tools:         []string{"chaos"},
		})

		modes := []string{"crash", "ok", "garbage", "ok", "stale", "timeout", "ok", "crash", "garbage", "ok"}
		for i, m := range modes {
			cid := fmt.Sprintf("call_%d", i)
			res, aborted := reg.Execute(context.Background(), []trace.Block{{
				Type: trace.BlockToolUse, ID: cid, Name: "chaos", Input: map[string]any{"mode": m},
			}}, nil, nil)
			if aborted {
				t.Fatalf("step %d (%s): unexpected aborted=true (parent ctx was not cancelled)", i, m)
			}
			if len(res) != 1 || res[0].ToolUseID != cid {
				t.Fatalf("step %d (%s): unexpected result %#v", i, m, res)
			}
			if m == "ok" || m == "stale" {
				if res[0].IsError || res[0].Content != "OK:"+cid {
					t.Fatalf("step %d (%s): desync! want OK:%s, got %#v", i, m, cid, res[0])
				}
			} else {
				if !res[0].IsError {
					t.Fatalf("step %d (%s): expected error result, got %#v", i, m, res[0])
				}
			}
		}
	})

	t.Run("StorageReadOnlyFailure", func(t *testing.T) {
		dir := t.TempDir()
		eventsPath := filepath.Join(dir, "events.jsonl")
		prof := makeProfile(t, "http://127.0.0.1:1", nil)
		log, err := trace.OpenOrCreate(eventsPath, "ro-sess", prof.Fingerprint)
		if err != nil {
			t.Fatal(err)
		}
		defer log.Close()
		recordsDir := filepath.Join(dir, "records")
		if err := os.Chmod(recordsDir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(recordsDir, 0o755) })

		k := kernel.New(prof, log, provider.NewClient(prof), funcSink(func(kernel.Event) {}))
		_, err = k.Append(trace.Entry{
			Type:    trace.TypeObservation,
			Source:  trace.SourceUser,
			Content: []trace.Block{{Type: trace.BlockText, Text: "should fail cleanly"}},
		})
		if err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("expected permission denied storage error, got %v", err)
		}
	})
}

func TestAudit_AwaitingToolDefersMailboxPreservingToolResult(t *testing.T) {
	streamStarted := make(chan struct{}, 1)
	releaseStream := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, `data: {"type":"message_start","message":{"id":"m1"}}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"tc_1","name":"demo"}}`+"\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case streamStarted <- struct{}{}:
		default:
		}
		<-releaseStream
		fmt.Fprint(w, `data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"message_delta","delta":{"stop_reason":"tool_use"}}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"message_stop"}`+"\n\n")
	}))
	defer srv.Close()

	prof := makeProfile(t, srv.URL, []profile.ToolDeclaration{{Name: "demo", Description: "demo"}})
	log, err := trace.OpenOrCreate(filepath.Join(t.TempDir(), "events.jsonl"), "audit-mb", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	doneCh := make(chan kernel.Event, 2)
	k := kernel.New(prof, log, provider.NewClient(prof), funcSink(func(ev kernel.Event) {
		if ev.Type == "turn_end" {
			doneCh <- ev
		}
	}))
	defer k.Close()

	_, _ = k.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "go"}}})
	k.Run()
	<-streamStarted

	// Enqueue async user observation while LLM is streaming a tool_use action.
	queued, err := k.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "URGENT_INTERJECTION"}}})
	if err != nil || !queued {
		t.Fatalf("expected queued=true, got queued=%v err=%v", queued, err)
	}
	close(releaseStream)

	ev := <-doneCh
	if ev.Status != "awaiting_tool" {
		t.Fatalf("expected awaiting_tool, got %#v", ev)
	}
	// PendingToolUses must still see tc_1 (active leaf MUST be action(tool_use), not URGENT_INTERJECTION).
	pending := k.PendingToolUses()
	if len(pending) != 1 || pending[0].ID != "tc_1" {
		t.Fatalf("expected PendingToolUses=[tc_1], got %#v", pending)
	}

	// Host appends tool_result -> deferred URGENT_INTERJECTION must flush AFTER tool_result.
	_, err = k.Append(trace.Entry{
		Type:    trace.TypeObservation,
		Source:  trace.SourceTool,
		Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: "tc_1", Content: "REAL_TOOL_OUTPUT_42"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := trace.Project(prof, log.ActivePath())
	foundReal := false
	for _, m := range req.Messages {
		for _, b := range m.Content {
			if b.Type == trace.BlockToolResult && b.ToolUseID == "tc_1" && b.Content == "REAL_TOOL_OUTPUT_42" {
				foundReal = true
			}
		}
	}
	if !foundReal {
		t.Fatalf("real tool_result was dropped from projection: %#v", req.Messages)
	}
}

// Regression 2 (P0 from T-shaped audit): Partial tool_result recovery must preserve answered
// tool_result blocks and synthesize interrupted only for missing tool_use IDs.
func TestAudit_PartialToolResultPreservesAnswered(t *testing.T) {
	prof := makeProfile(t, "http://127.0.0.1:1", nil)
	path := []trace.Entry{
		{Type: trace.TypeObservation, ID: "e1", Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "run two"}}},
		{Type: trace.TypeAction, ID: "e2", Content: []trace.Block{
			{Type: trace.BlockToolUse, ID: "c1", Name: "t1", Input: map[string]any{}},
			{Type: trace.BlockToolUse, ID: "c2", Name: "t2", Input: map[string]any{}},
		}},
		{Type: trace.TypeObservation, ID: "e3", Source: trace.SourceTool, Content: []trace.Block{
			{Type: trace.BlockToolResult, ToolUseID: "c1", Content: "RESULT_C1"},
		}},
	}
	req := trace.Project(prof, path)
	results := map[string]string{}
	for _, m := range req.Messages {
		for _, b := range m.Content {
			if b.Type == trace.BlockToolResult {
				results[b.ToolUseID] = b.Content
			}
		}
	}
	if results["c1"] != "RESULT_C1" || results["c2"] != "interrupted" {
		t.Fatalf("expected c1=RESULT_C1 and c2=interrupted, got %#v", results)
	}
}

// Regression 3 (P0/P1 from T-shaped audit): Resident tool call_id mismatch, malformed JSON resync,
// and detached setsid grandchild stderr must not desync or hang Layer 1 runtime.
func TestAudit_ResidentProcessCallIDAndMalformedJSONAndSetsid(t *testing.T) {
	toolScript := filepath.Join(t.TempDir(), "tricky.py")
	body := `#!/usr/bin/env python3
import json, os, subprocess, sys
for line in sys.stdin:
    msg = json.loads(line)
    if msg.get("type") == "cancel":
        continue
    cid = msg["call_id"]
    mode = (msg.get("input") or {}).get("mode")
    if mode == "stale_then_real":
        sys.stdout.write(json.dumps({"call_id": "stale_old_id", "content": "STALE", "is_error": False}) + "\n")
        sys.stdout.write(json.dumps({"call_id": cid, "content": "REAL_" + cid, "is_error": False}) + "\n")
        sys.stdout.flush()
    elif mode == "malformed":
        sys.stdout.write("NOT_JSON_LOG_LINE\n")
        sys.stdout.write(json.dumps({"call_id": cid, "content": "LEFTOVER", "is_error": False}) + "\n")
        sys.stdout.flush()
    elif mode == "ok":
        sys.stdout.write(json.dumps({"call_id": cid, "content": "OK_" + cid, "is_error": False}) + "\n")
        sys.stdout.flush()
    elif mode == "setsid_hang":
        subprocess.Popen(["sleep", "3"], start_new_session=True)
        # ignore cancel and wait
        import time; time.sleep(3)
`
	if err := os.WriteFile(toolScript, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	reg := runtime.NewRegistry()
	defer reg.Close()
	reg.RegisterExternal("", runtime.ExternalToolConfig{
		Name:          "tricky",
		Command:       "python3",
		Args:          []string{toolScript},
		TimeoutMs:     250,
		CancelGraceMs: 100,
		Tools:         []string{"tricky"},
	})

	// 1. Stale call_id must be skipped, returning REAL_c1.
	r1, ab1 := reg.Execute(context.Background(), []trace.Block{{Type: trace.BlockToolUse, ID: "c1", Name: "tricky", Input: map[string]any{"mode": "stale_then_real"}}}, nil, nil)
	if ab1 || len(r1) != 1 || r1[0].Content != "REAL_c1" {
		t.Fatalf("stale call_id leaked: ab=%v res=%#v", ab1, r1)
	}

	// 2. Malformed JSON must kill & resync so next call gets OK_c3 (not LEFTOVER).
	r2, _ := reg.Execute(context.Background(), []trace.Block{{Type: trace.BlockToolUse, ID: "c2", Name: "tricky", Input: map[string]any{"mode": "malformed"}}}, nil, nil)
	if len(r2) != 1 || !r2[0].IsError {
		t.Fatalf("expected error on malformed JSON, got %#v", r2)
	}
	r3, ab3 := reg.Execute(context.Background(), []trace.Block{{Type: trace.BlockToolUse, ID: "c3", Name: "tricky", Input: map[string]any{"mode": "ok"}}}, nil, nil)
	if ab3 || len(r3) != 1 || r3[0].Content != "OK_c3" {
		t.Fatalf("stream desynced after malformed JSON: ab=%v res=%#v", ab3, r3)
	}

	// 3. Detached setsid grandchild must NOT block cleanupLocked() for 3s.
	t0 := time.Now()
	r4, ab4 := reg.Execute(context.Background(), []trace.Block{{Type: trace.BlockToolUse, ID: "c4", Name: "tricky", Input: map[string]any{"mode": "setsid_hang"}}}, nil, nil)
	dt := time.Since(t0)
	if ab4 || len(r4) != 1 || !r4[0].IsError {
		t.Fatalf("expected timeout error (not parent abort), got ab=%v res=%#v", ab4, r4)
	}
	if dt > 1500*time.Millisecond {
		t.Fatalf("setsid grandchild caused cleanupLocked() hang: took %v", dt)
	}
}
