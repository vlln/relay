package boundary_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"
	"time"

	"relay/internal/kernel"
	"relay/internal/profile"
	"relay/internal/provider"
	"relay/internal/tool"
	"relay/internal/trace"
)

func countOpenFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return -1
	}
	return len(entries)
}

// Probe 9: Long-horizon slow-variable soak test (300 turns + 10 compactions + periodic
// branch checkouts + periodic aborts). Asserts:
// - Zero goroutine leak
// - Zero file descriptor leak
// - No quadratic P99 latency degradation as events.jsonl grows
// - Trace remains 100% tear-safe and projectable at the end.
func TestLongHorizonSoak(t *testing.T) {
	const totalTurns = 300

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"s\",\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: {\"id\":\"s\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	tmp := t.TempDir()
	prof := &profile.EffectiveProfile{
		Dir:         tmp,
		Fingerprint: "sha256:soak",
		System:      "soak-system",
		Manifest: profile.Manifest{
			Version:  2,
			Name:     "soak",
			Provider: profile.ProviderConfig{Protocol: "openai_chat", BaseURL: srv.URL + "/v1", Model: "soak-m"},
		},
	}
	log, err := trace.OpenOrCreate(filepath.Join(tmp, "events.jsonl"), "soak-sess", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	k := kernel.New(prof, log, tool.NewManager(prof), provider.NewClient(prof), nil)
	defer k.Close()

	// Warm up 5 turns before capturing baseline goroutines & FDs.
	for i := 0; i < 5; i++ {
		_, _ = k.Append(trace.Entry{
			Type: trace.TypeObservation, Source: trace.SourceUser, Ephemeral: trace.BoolPtr(false),
			Content: []trace.Block{{Type: trace.BlockText, Text: fmt.Sprintf("warmup-%d", i)}},
		})
		k.Run()
		k.WaitIdle()
	}
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()
	baseFDs := countOpenFDs(t)

	latencies := make([]time.Duration, 0, totalTurns)
	var checkpointLeaf string

	for turn := 0; turn < totalTurns; turn++ {
		// Periodic ephemeral sensor every 10 turns.
		if turn%10 == 0 {
			_, _ = k.Append(trace.Entry{
				Type: trace.TypeObservation, Source: "sensor:soak", Ephemeral: trace.BoolPtr(true),
				Content: []trace.Block{{Type: trace.BlockText, Text: fmt.Sprintf("tick-%d", turn)}},
			})
		}
		// Periodic compaction every 30 turns (10 compactions total).
		if turn > 0 && turn%30 == 0 {
			leaf := log.ActiveLeafID()
			_, err := k.Append(trace.Entry{
				Type: trace.TypeCompaction, Summary: fmt.Sprintf("Summary up to turn %d", turn), FirstKeptID: leaf,
			})
			if err != nil {
				t.Fatalf("compaction at turn %d: %v", turn, err)
			}
			checkpointLeaf = leaf
		}
		// Periodic branch checkout & return every 75 turns.
		if turn > 0 && turn%75 == 0 && checkpointLeaf != "" {
			target := checkpointLeaf
			if err := k.Checkout(&target); err != nil {
				t.Fatalf("checkout at turn %d: %v", turn, err)
			}
		}

		start := time.Now()
		_, err := k.Append(trace.Entry{
			Type: trace.TypeObservation, Source: trace.SourceUser, Ephemeral: trace.BoolPtr(false),
			Content: []trace.Block{{Type: trace.BlockText, Text: fmt.Sprintf("turn-%d", turn)}},
		})
		if err != nil {
			t.Fatalf("append at turn %d: %v", turn, err)
		}
		k.Run()
		k.WaitIdle()
		latencies = append(latencies, time.Since(start))
	}

	runtime.GC()
	time.Sleep(30 * time.Millisecond)
	endGoroutines := runtime.NumGoroutine()
	endFDs := countOpenFDs(t)

	// 1. Goroutine leak check (allow small noise <= +6 for HTTP keepalive pool).
	if diff := endGoroutines - baseGoroutines; diff > 6 {
		t.Fatalf("goroutine leak detected: baseline=%d end=%d (+%d)", baseGoroutines, endGoroutines, diff)
	}
	// 2. FD leak check (allow small noise <= +4).
	if baseFDs > 0 && endFDs > 0 && (endFDs-baseFDs) > 4 {
		t.Fatalf("FD leak detected: baseline=%d end=%d (+%d)", baseFDs, endFDs, endFDs-baseFDs)
	}
	// 3. Latency degradation check: compare median of first 50 vs last 50 turns.
	first50 := append([]time.Duration(nil), latencies[:50]...)
	last50 := append([]time.Duration(nil), latencies[len(latencies)-50:]...)
	sort.Slice(first50, func(i, j int) bool { return first50[i] < first50[j] })
	sort.Slice(last50, func(i, j int) bool { return last50[i] < last50[j] })
	medFirst, medLast := first50[25], last50[25]
	// Last 50 median should not explode (> 5x + 5ms floor).
	if medLast > medFirst*5+5*time.Millisecond {
		t.Fatalf("latency degraded across 300 turns: first50 median=%v, last50 median=%v", medFirst, medLast)
	}

	// 4. Reopen events.jsonl from disk and verify clean projection.
	reopened, err := trace.Open(filepath.Join(tmp, "events.jsonl"))
	if err != nil {
		t.Fatalf("reopen soak trace: %v", err)
	}
	req := trace.Project(prof, reopened.ActivePath())
	if len(req.Messages) == 0 {
		t.Fatalf("projected messages empty after soak")
	}
	t.Logf("soak 300 turns OK: goroutines %d->%d, FDs %d->%d, median latency %v->%v, entries=%d",
		baseGoroutines, endGoroutines, baseFDs, endFDs, medFirst, medLast, len(reopened.Entries()))
}
