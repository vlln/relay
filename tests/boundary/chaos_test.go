package boundary_test

import (
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"relay/internal/kernel"
	"relay/internal/provider"
	"relay/internal/tool"
	"relay/internal/trace"
)

// Probe 6: Multi-session randomized chaos (append/run/abort/checkout) + goroutine leak assertion.
func TestMultiSessionChaosAndZeroGoroutineLeak(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(time.Duration(rand.Intn(5)) * time.Millisecond)
		writeSSEText(w, "chaos-ok")
	}))
	defer srv.Close()

	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	const numSessions = 10
	const opsPerSession = 30
	var wg sync.WaitGroup
	wg.Add(numSessions)

	for s := 0; s < numSessions; s++ {
		go func(idx int) {
			defer wg.Done()
			prof := makeProfile(t, srv.URL, nil)
			log, err := trace.OpenOrCreate(filepath.Join(t.TempDir(), "events.jsonl"), "chaos", prof.Fingerprint)
			if err != nil {
				t.Errorf("session %d open: %v", idx, err)
				return
			}
			k := kernel.New(prof, log, tool.NewManager(prof), provider.NewClient(prof), newMemSink())
			defer k.Close()

			rng := rand.New(rand.NewSource(int64(idx + 1)))
			for op := 0; op < opsPerSession; op++ {
				switch rng.Intn(4) {
				case 0:
					_, _ = k.Append(trace.Entry{
						Type:      trace.TypeObservation,
						Source:    "worker:chaos",
						Ephemeral: trace.BoolPtr(rng.Intn(2) == 0),
						Content:   []trace.Block{{Type: trace.BlockText, Text: "ping"}},
					})
				case 1:
					k.Run()
				case 2:
					k.Abort()
				case 3:
					entries := log.Entries()
					if len(entries) > 0 {
						id := entries[rng.Intn(len(entries))].ID
						_ = k.Checkout(&id) // may return ErrBusy if running; never panic
					}
				}
			}
			k.WaitIdle()
		}(s)
	}
	wg.Wait()

	// Allow HTTP idle connection goroutines to settle, then verify no leaked kernel/worker goroutines.
	srv.CloseClientConnections()
	runtime.GC()
	time.Sleep(100 * time.Millisecond)
	afterGoroutines := runtime.NumGoroutine()
	if afterGoroutines > baseGoroutines+6 {
		t.Fatalf("goroutine leak detected: before=%d after=%d", baseGoroutines, afterGoroutines)
	}
}

// Fuzz 1: Hammer trace.Open with arbitrary corrupted/truncated bytes (must never panic).
func FuzzTraceOpenTearSafe(f *testing.F) {
	f.Add(`{"type":"session","version":2,"id":"s1","ts":"2026-01-01T00:00:00Z","profile_fingerprint":"sha256:abc"}` + "\n")
	f.Add(`{"type":"session","version":2,"id":"s1","ts":"2026-01-01T00:00:00Z","profile_fingerprint":"sha256:abc"}` + "\n" + `{"type":"observation","id":"1","content":[{"type":"tex`)
	f.Add(`not json at all`)
	f.Fuzz(func(t *testing.T, data string) {
		p := filepath.Join(t.TempDir(), "events.jsonl")
		if err := os.WriteFile(p, []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
		_, _ = trace.Open(p)
	})
}

// Fuzz 2: Hammer RPC ingress frame parser with arbitrary NDJSON lines (must never panic).
func FuzzRPCFrameHandling(f *testing.F) {
	f.Add(`{"type":"append","content":"hi"}` + "\n")
	f.Add(`{"type":"checkout","target_id":null}` + "\n")
	f.Add(`{"type":"unknown","content":[1,2,3]}` + "\n")
	f.Add(`{{{broken` + "\n")
	f.Fuzz(func(t *testing.T, stream string) {
		prof := makeProfile(t, "http://127.0.0.1:1", nil)
		log, err := trace.OpenOrCreate(filepath.Join(t.TempDir(), "events.jsonl"), "fuzz", prof.Fingerprint)
		if err != nil {
			t.Fatal(err)
		}
		k := kernel.New(prof, log, tool.NewManager(prof), provider.NewClient(prof), newMemSink())
		defer k.Close()
		// Avoid triggering real network calls in fuzz loop by stripping "run" frames.
		safe := strings.ReplaceAll(stream, `"run"`, `"noop"`)
		k.ServeRPC(strings.NewReader(safe))
	})
}

// Probe 7: Simulated SIGKILL right after action(tool_use) is committed (no tool_result on disk).
// Verifies Project() deterministically synthesizes an interrupted tool_result so restart + run succeeds.
func TestSIGKILLOrphanToolUseRecovery(t *testing.T) {
	var capturedReq string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 32*1024)
		n, _ := r.Body.Read(b)
		capturedReq = string(b[:n])
		writeSSEText(w, "recovered-from-sigkill")
	}))
	defer srv.Close()

	prof := makeProfile(t, srv.URL, nil)
	path := filepath.Join(t.TempDir(), "events.jsonl")
	log, err := trace.OpenOrCreate(path, "sigkill-sess", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate state left on disk by kill -9 right after action(tool_use) was fsynced.
	if _, err := log.Append(
		trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "run tool"}}},
		trace.Entry{Type: trace.TypeAction, StopReason: "tool_use", Content: []trace.Block{{Type: trace.BlockToolUse, ID: "call_orphan", Name: "bash", Input: map[string]any{"cmd": "sleep 99"}}}},
	); err != nil {
		t.Fatal(err)
	}

	// Reopen as a brand-new process and run.
	reopened, err := trace.OpenOrCreate(path, "sigkill-sess", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	sink := newMemSink()
	k := kernel.New(prof, reopened, tool.NewManager(prof), provider.NewClient(prof), sink)
	defer k.Close()

	k.Run()
	ev := sink.waitTurnEnd(t, 3*time.Second)
	if ev["status"] != "completed" {
		t.Fatalf("expected clean recovery after SIGKILL orphan tool_use, got %#v", ev)
	}
	if !strings.Contains(capturedReq, "call_orphan") || !strings.Contains(capturedReq, "interrupted") {
		t.Fatalf("expected synthesized interrupted tool_result for call_orphan, got: %s", capturedReq)
	}
}
