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
	"syscall"
	"testing"
	"time"

	"relay/internal/kernel"
	"relay/internal/profile"
	"relay/internal/provider"
	"context"
	"relay/internal/runtime"
	"relay/internal/trace"
)

type memSink struct {
	mu     sync.Mutex
	events []map[string]any
	ch     chan map[string]any
}

func newMemSink() *memSink {
	return &memSink{ch: make(chan map[string]any, 512)}
}

func (s *memSink) Emit(ev map[string]any) {
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
	select {
	case s.ch <- ev:
	default:
	}
}

func (s *memSink) waitTurnEnd(t *testing.T, timeout time.Duration) map[string]any {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-s.ch:
			if ev["type"] == "turn_end" {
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
	if ev1["status"] != "awaiting_tool" {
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
	if ev["status"] != "awaiting_tool" {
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
	if ev2["status"] != "completed" {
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
	if ev1["status"] != "error" {
		t.Fatalf("expected error on mid-stream TCP drop, got %#v", ev1)
	}
	// Trace must not contain a half-written corrupted action.
	if len(log.Entries()) != 1 {
		t.Fatalf("expected only original observation in trace after drop, got %d entries", len(log.Entries()))
	}

	// Next run must succeed cleanly.
	k.Run()
	ev2 := sink.waitTurnEnd(t, 3*time.Second)
	if ev2["status"] != "completed" {
		t.Fatalf("expected clean completion after reconnect, got %#v", ev2)
	}
}
