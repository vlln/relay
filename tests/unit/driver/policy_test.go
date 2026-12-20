package driver_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relay/ext/driver"
	"relay/ext/store"
	"relay/pkg/relay"
)

type seqProvider struct {
	mu      sync.Mutex
	results []relay.ActionResult
	reqs    []relay.ModelRequest
	idx     int
}

func (p *seqProvider) Stream(_ context.Context, req relay.ModelRequest, emit func(relay.Delta)) (relay.ActionResult, error) {
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	res := p.results[p.idx]
	p.idx++
	p.mu.Unlock()
	for i, b := range res.Content {
		if b.Type == "text" && b.Text != "" {
			emit(relay.Delta{BlockIndex: i, BlockType: "text", Text: b.Text})
		}
	}
	return res, nil
}

func testProfile(t *testing.T, names ...string) *relay.Profile {
	t.Helper()
	tools := make([]relay.ToolDeclaration, len(names))
	for i, n := range names {
		tools[i] = relay.ToolDeclaration{Name: n}
	}
	prof, err := relay.NewProfile(relay.Manifest{
		Version:  3,
		Provider: relay.ProviderConfig{Model: "test-model"},
		Tools:    tools,
	}, "sys")
	if err != nil {
		t.Fatal(err)
	}
	return prof
}

func TestDriverToolPolicyParallelWaveBarriers(t *testing.T) {
	prof := testProfile(t, "read_file", "write_file")
	prov := &seqProvider{
		results: []relay.ActionResult{
			{
				StopReason: "tool_use",
				Content: []relay.Block{
					{Type: "tool_use", ID: "c1", Name: "read_file"},
					{Type: "tool_use", ID: "c2", Name: "read_file"},
					{Type: "tool_use", ID: "c3", Name: "write_file"},
					{Type: "tool_use", ID: "c4", Name: "read_file"},
					{Type: "tool_use", ID: "c5", Name: "read_file"},
				},
			},
			{
				StopReason: "end_turn",
				Content:    []relay.Block{{Type: "text", Text: "all done"}},
			},
		},
	}

	// Deterministic 2-party barriers prove Wave 1 (c1, c2) and Wave 3 (c4, c5)
	// genuinely run in parallel, while c3 runs exclusively with active == 1.
	var active atomic.Int32
	var writeOverlap atomic.Bool
	wave1Arrived := make(chan struct{}, 2)
	wave3Arrived := make(chan struct{}, 2)

	drv, _, err := driver.Open(driver.OpenOptions{
		Profile:  prof,
		Provider: prov,
		ToolPolicies: map[string]driver.ToolPolicy{
			"read_file": {ParallelSafe: true, ReplaySafe: true},
			// write_file omitted -> zero-value default: ParallelSafe=false, Replay=never
		},
		Tool: func(ctx context.Context, call relay.Block) relay.Block {
			cur := active.Add(1)
			defer active.Add(-1)

			switch call.ID {
			case "c1", "c2":
				wave1Arrived <- struct{}{}
				for len(wave1Arrived) < 2 {
					select {
					case <-ctx.Done():
						return relay.Block{Type: "tool_result", ToolUseID: call.ID, Content: "timeout", IsError: true}
					case <-time.After(time.Millisecond):
					}
				}
			case "c3":
				if cur != 1 {
					writeOverlap.Store(true)
				}
			case "c4", "c5":
				wave3Arrived <- struct{}{}
				for len(wave3Arrived) < 2 {
					select {
					case <-ctx.Done():
						return relay.Block{Type: "tool_result", ToolUseID: call.ID, Content: "timeout", IsError: true}
					case <-time.After(time.Millisecond):
					}
				}
			}
			return relay.Block{Type: "tool_result", ToolUseID: call.ID, Content: "ok:" + call.ID}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer drv.Close()

	if _, err := drv.Engine().AppendObservation("user", false, []relay.Block{{Type: "text", Text: "go"}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := drv.RunTurn(ctx, driver.TurnOptions{})
	if err != nil || res.Status != "completed" || res.Text != "all done" {
		t.Fatalf("unexpected RunTurn result: res=%+v err=%v", res, err)
	}
	if writeOverlap.Load() {
		t.Fatalf("exclusive barrier tool c3 overlapped with parallel wave")
	}

	// Verify exact original tool_result ordering in committed trace.
	path := drv.Engine().ActivePath()
	var toolEntry *relay.Entry
	for i := range path {
		if path[i].Source == "tool" {
			toolEntry = &path[i]
			break
		}
	}
	if toolEntry == nil || len(toolEntry.Content) != 5 {
		t.Fatalf("expected 5 committed tool_result blocks, got %+v", toolEntry)
	}
	wantIDs := []string{"c1", "c2", "c3", "c4", "c5"}
	for i, want := range wantIDs {
		if toolEntry.Content[i].ToolUseID != want || toolEntry.Content[i].Content != "ok:"+want {
			t.Fatalf("slot %d: got (%q, %q), want (%q, %q)", i, toolEntry.Content[i].ToolUseID, toolEntry.Content[i].Content, want, "ok:"+want)
		}
	}
}

func TestDriverToolPolicyCrashRecoveryAutoReplayAndNever(t *testing.T) {
	prof := testProfile(t, "read_file", "send_email")
	sessDir := t.TempDir()

	// Phase 1: Simulate a crash right after the model yielded 3 tool_use calls
	// (2 ReplaySafe+ParallelSafe reads and 1 ReplayNever send_email).
	diskLog1, err := store.OpenOrCreate(sessDir, "crash-policy", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := diskLog1.Append(
		relay.Entry{Type: "observation", Source: "user", Content: []relay.Block{{Type: "text", Text: "check and email"}}},
		relay.Entry{
			Type: "action",
			Content: []relay.Block{
				{Type: "tool_use", ID: "r1", Name: "read_file"},
				{Type: "tool_use", ID: "e1", Name: "send_email"},
				{Type: "tool_use", ID: "r2", Name: "read_file"},
			},
		},
	); err != nil {
		t.Fatal(err)
	}
	if err := diskLog1.Close(); err != nil {
		t.Fatal(err)
	}

	// Phase 2: Cold reopen with ToolPolicies; RunTurn must auto-replay r1 & r2
	// in parallel and NEVER execute e1 (synthesizing interrupted outcome unknown).
	diskLog2, err := store.OpenOrCreate(sessDir, "crash-policy", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer diskLog2.Close()

	prov := &seqProvider{
		results: []relay.ActionResult{
			{
				StopReason: "end_turn",
				Content:    []relay.Block{{Type: "text", Text: "recovered cleanly"}},
			},
		},
	}

	var emailCalls atomic.Int32
	var readCalls atomic.Int32
	safeArrived := make(chan struct{}, 2)

	drv, ready, err := driver.Open(driver.OpenOptions{
		Profile:  prof,
		Store:    diskLog2,
		Provider: prov,
		ToolPolicies: map[string]driver.ToolPolicy{
			"read_file":  {ParallelSafe: true, ReplaySafe: true},
			"send_email": {ParallelSafe: false, ReplaySafe: false},
		},
		Tool: func(ctx context.Context, call relay.Block) relay.Block {
			if call.Name == "send_email" {
				emailCalls.Add(1)
				return relay.Block{Type: "tool_result", ToolUseID: call.ID, Content: "SENT"}
			}
			readCalls.Add(1)
			safeArrived <- struct{}{}
			for len(safeArrived) < 2 {
				select {
				case <-ctx.Done():
					return relay.Block{Type: "tool_result", ToolUseID: call.ID, Content: "timeout", IsError: true}
				case <-time.After(time.Millisecond):
				}
			}
			return relay.Block{Type: "tool_result", ToolUseID: call.ID, Content: "replayed:" + call.ID}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer drv.Close()
	if len(ready.PendingToolUses) != 3 {
		t.Fatalf("expected 3 pending tool uses on cold reopen, got %d", len(ready.PendingToolUses))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := drv.RunTurn(ctx, driver.TurnOptions{})
	if err != nil || res.Status != "completed" || res.Text != "recovered cleanly" {
		t.Fatalf("unexpected RunTurn result after crash recovery: res=%+v err=%v", res, err)
	}
	if emailCalls.Load() != 0 {
		t.Fatalf("ReplayNever tool send_email must NEVER be re-executed on recovery, got %d calls", emailCalls.Load())
	}
	if readCalls.Load() != 2 {
		t.Fatalf("expected 2 ReplaySafe read_file auto-replays, got %d", readCalls.Load())
	}

	// Verify exact ordering and error semantics in committed tool_result entry.
	path := drv.Engine().ActivePath()
	var toolEntry *relay.Entry
	for i := range path {
		if path[i].Source == "tool" {
			toolEntry = &path[i]
			break
		}
	}
	if toolEntry == nil || len(toolEntry.Content) != 3 {
		t.Fatalf("expected 3 recovered tool_result blocks, got %+v", toolEntry)
	}
	if toolEntry.Content[0].ToolUseID != "r1" || toolEntry.Content[0].Content != "replayed:r1" || toolEntry.Content[0].IsError {
		t.Fatalf("unexpected r1 result: %+v", toolEntry.Content[0])
	}
	if toolEntry.Content[1].ToolUseID != "e1" || !toolEntry.Content[1].IsError || !strings.Contains(toolEntry.Content[1].Content, "outcome unknown") {
		t.Fatalf("unexpected e1 result: %+v", toolEntry.Content[1])
	}
	if toolEntry.Content[2].ToolUseID != "r2" || toolEntry.Content[2].Content != "replayed:r2" || toolEntry.Content[2].IsError {
		t.Fatalf("unexpected r2 result: %+v", toolEntry.Content[2])
	}
}

func TestDriverRecoverByPolicyExplicitReport(t *testing.T) {
	prof := testProfile(t, "read_file", "undeclared_tool")
	mem := relay.NewMemStore("report-sess", prof.Fingerprint)
	if _, err := mem.Append(
		relay.Entry{Type: "observation", Source: "user", Content: []relay.Block{{Type: "text", Text: "hi"}}},
		relay.Entry{
			Type: "action",
			Content: []relay.Block{
				{Type: "tool_use", ID: "t1", Name: "read_file"},
				{Type: "tool_use", ID: "t2", Name: "undeclared_tool"},
			},
		},
	); err != nil {
		t.Fatal(err)
	}

	drv, _, err := driver.Open(driver.OpenOptions{
		Profile: prof,
		Store:   mem,
		ToolPolicies: map[string]driver.ToolPolicy{
			"read_file": {ReplaySafe: true},
		},
		Tool: func(_ context.Context, call relay.Block) relay.Block {
			return relay.Block{Type: "tool_result", ToolUseID: call.ID, Content: "ok"}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer drv.Close()

	rep, err := drv.RecoverByPolicy(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if rep.Total != 2 || rep.Replayed != 1 || rep.Interrupted != 1 {
		t.Fatalf("unexpected RecoveryReport: %+v", rep)
	}
	if len(drv.Engine().PendingToolUses()) != 0 {
		t.Fatalf("expected 0 pending tool uses after RecoverByPolicy")
	}
}

func TestDriverMaxParallelToolsCap(t *testing.T) {
	runCase := func(t *testing.T, maxParallel int, wantMaxPeak int32) {
		t.Helper()
		prof := testProfile(t, "read_file")
		calls := make([]relay.Block, 6)
		for i := range calls {
			calls[i] = relay.Block{Type: "tool_use", ID: "c" + string(rune('1'+i)), Name: "read_file"}
		}
		prov := &seqProvider{
			results: []relay.ActionResult{
				{StopReason: "tool_use", Content: calls},
				{StopReason: "end_turn", Content: []relay.Block{{Type: "text", Text: "done"}}},
			},
		}

		var active, peak atomic.Int32
		drv, _, err := driver.Open(driver.OpenOptions{
			Profile:          prof,
			Provider:         prov,
			MaxParallelTools: maxParallel,
			ToolPolicies: map[string]driver.ToolPolicy{
				"read_file": {ParallelSafe: true, ReplaySafe: true},
			},
			Tool: func(_ context.Context, call relay.Block) relay.Block {
				cur := active.Add(1)
				for {
					prev := peak.Load()
					if cur <= prev || peak.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(15 * time.Millisecond)
				active.Add(-1)
				return relay.Block{Type: "tool_result", ToolUseID: call.ID, Content: "ok:" + call.ID}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer drv.Close()

		if _, err := drv.Engine().AppendObservation("user", false, []relay.Block{{Type: "text", Text: "go"}}); err != nil {
			t.Fatal(err)
		}
		res, err := drv.RunTurn(context.Background(), driver.TurnOptions{})
		if err != nil || res.Status != "completed" {
			t.Fatalf("unexpected result: res=%+v err=%v", res, err)
		}
		if got := peak.Load(); got > wantMaxPeak || (wantMaxPeak > 1 && got < 2) {
			t.Fatalf("MaxParallelTools=%d: peak concurrency=%d, want in [%d..%d]", maxParallel, got, min(2, int(wantMaxPeak)), wantMaxPeak)
		}
	}

	t.Run("cap_2", func(t *testing.T) { runCase(t, 2, 2) })
	t.Run("cap_1_serial", func(t *testing.T) { runCase(t, 1, 1) })
}

func TestDriverToolPolicyPanicIsolated(t *testing.T) {
	prof := testProfile(t, "read_file")
	prov := &seqProvider{
		results: []relay.ActionResult{
			{
				StopReason: "tool_use",
				Content: []relay.Block{
					{Type: "tool_use", ID: "ok1", Name: "read_file"},
					{Type: "tool_use", ID: "boom", Name: "read_file"},
				},
			},
			{
				StopReason: "end_turn",
				Content:    []relay.Block{{Type: "text", Text: "survived panic"}},
			},
		},
	}

	drv, _, err := driver.Open(driver.OpenOptions{
		Profile:  prof,
		Provider: prov,
		ToolPolicies: map[string]driver.ToolPolicy{
			"read_file": {ParallelSafe: true, ReplaySafe: true},
		},
		Tool: func(_ context.Context, call relay.Block) relay.Block {
			if call.ID == "boom" {
				panic("simulated nil deref")
			}
			return relay.Block{Type: "tool_result", ToolUseID: call.ID, Content: "ok"}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer drv.Close()

	if _, err := drv.Engine().AppendObservation("user", false, []relay.Block{{Type: "text", Text: "go"}}); err != nil {
		t.Fatal(err)
	}
	res, err := drv.RunTurn(context.Background(), driver.TurnOptions{})
	if err != nil || res.Status != "completed" || res.Text != "survived panic" {
		t.Fatalf("unexpected result: res=%+v err=%v", res, err)
	}

	path := drv.Engine().ActivePath()
	var toolEntry *relay.Entry
	for i := range path {
		if path[i].Source == "tool" {
			toolEntry = &path[i]
			break
		}
	}
	if toolEntry == nil || len(toolEntry.Content) != 2 {
		t.Fatalf("expected 2 tool results, got %+v", toolEntry)
	}
	if toolEntry.Content[0].IsError || toolEntry.Content[0].Content != "ok" {
		t.Fatalf("expected ok1 to succeed, got %+v", toolEntry.Content[0])
	}
	if !toolEntry.Content[1].IsError || !strings.Contains(toolEntry.Content[1].Content, "tool panic: simulated nil deref") {
		t.Fatalf("expected boom panic to be captured as error result, got %+v", toolEntry.Content[1])
	}
}

func TestDriverToolPolicyCancelShortCircuitsQueuedCalls(t *testing.T) {
	prof := testProfile(t, "read_file")
	calls := make([]relay.Block, 6)
	for i := range calls {
		calls[i] = relay.Block{Type: "tool_use", ID: "q" + string(rune('1'+i)), Name: "read_file"}
	}
	prov := &seqProvider{
		results: []relay.ActionResult{
			{StopReason: "tool_use", Content: calls},
			{StopReason: "end_turn", Content: []relay.Block{{Type: "text", Text: "unreachable"}}},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var invoked atomic.Int32
	drv, _, err := driver.Open(driver.OpenOptions{
		Profile:          prof,
		Provider:         prov,
		MaxParallelTools: 2,
		ToolPolicies: map[string]driver.ToolPolicy{
			"read_file": {ParallelSafe: true, ReplaySafe: true},
		},
		Tool: func(tctx context.Context, call relay.Block) relay.Block {
			if invoked.Add(1) == 1 {
				cancel()
			}
			<-tctx.Done()
			return relay.Block{Type: "tool_result", ToolUseID: call.ID, Content: "canceled", IsError: true}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer drv.Close()

	if _, err := drv.Engine().AppendObservation("user", false, []relay.Block{{Type: "text", Text: "go"}}); err != nil {
		t.Fatal(err)
	}
	res, err := drv.RunTurn(ctx, driver.TurnOptions{})
	if res.Status != "aborted" || err == nil {
		t.Fatalf("expected aborted turn, got res=%+v err=%v", res, err)
	}
	if got := invoked.Load(); got > 2 {
		t.Fatalf("expected queued calls to short-circuit on cancel (invoked <= 2), got %d", got)
	}
}

func TestDriverAutoRecoverResetDoesNotAppendDirtyResults(t *testing.T) {
	prof := testProfile(t, "read_file")
	sessDir := t.TempDir()
	diskLog, err := store.OpenOrCreate(sessDir, "reset-recover", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer diskLog.Close()
	if _, err := diskLog.Append(
		relay.Entry{Type: "observation", Source: "user", Content: []relay.Block{{Type: "text", Text: "hi"}}},
		relay.Entry{
			Type:    "action",
			Content: []relay.Block{{Type: "tool_use", ID: "r1", Name: "read_file"}},
		},
	); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	drv, _, err := driver.Open(driver.OpenOptions{
		Profile: prof,
		Store:   diskLog,
		ToolPolicies: map[string]driver.ToolPolicy{
			"read_file": {ParallelSafe: true, ReplaySafe: true},
		},
		Tool: func(ctx context.Context, call relay.Block) relay.Block {
			close(started)
			<-ctx.Done()
			return relay.Block{Type: "tool_result", ToolUseID: call.ID, Content: "aborted", IsError: true}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer drv.Close()

	done := make(chan driver.TurnResult, 1)
	go func() {
		res, _ := drv.RunTurn(context.Background(), driver.TurnOptions{})
		done <- res
	}()

	<-started
	if _, _, err := drv.Reset(); err != nil {
		t.Fatalf("Reset failed: %v", err)
	}
	res := <-done
	if res.Status != "reset" {
		t.Fatalf("expected RunTurn status=reset, got %+v", res)
	}
	if len(drv.Engine().ActivePath()) != 0 {
		t.Fatalf("expected clean empty root after Reset, got %d entries", len(drv.Engine().ActivePath()))
	}
	// Verify records/main.jsonl on disk still has ONLY the original 2 entries (no dirty tool_result appended).
	raw, err := os.ReadFile(filepath.Join(sessDir, "records", "main.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("Reset during auto-recovery appended dirty entries: expected 2 lines on disk, got %d:\n%s", len(lines), string(raw))
	}
}
