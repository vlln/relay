// End-to-end benchmark for Relay v3:
//  1. Multi-branch rollout throughput & disk footprint (zero-copy Checkout vs full session dir copy).
//  2. Crash-injection recovery sweep (dangling action(tool_use) -> cold reopen -> fail-closed AbortPendingTools).
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"relay/ext/driver"
	"relay/ext/store"
	"relay/pkg/relay"
)

type stubProvider struct {
	step int
}

func (p *stubProvider) Stream(_ context.Context, _ relay.ModelRequest, _ func(relay.Delta)) (relay.ActionResult, error) {
	p.step++
	if p.step%2 == 1 {
		return relay.ActionResult{
			Content: []relay.Block{{
				Type:  "tool_use",
				ID:    fmt.Sprintf("call_%d", p.step),
				Name:  "check",
				Input: map[string]any{"q": "status"},
			}},
			StopReason: "tool_use",
		}, nil
	}
	return relay.ActionResult{
		Content:    []relay.Block{{Type: "text", Text: "verified"}},
		StopReason: "end_turn",
	}, nil
}

type danglingProvider struct{}

func (danglingProvider) Stream(_ context.Context, _ relay.ModelRequest, _ func(relay.Delta)) (relay.ActionResult, error) {
	return relay.ActionResult{
		Content: []relay.Block{{
			Type:  "tool_use",
			ID:    "crash_call_1",
			Name:  "dangerous_op",
			Input: map[string]any{"target": "prod"},
		}},
		StopReason: "tool_use",
	}, nil
}

type textProvider struct{}

func (textProvider) Stream(_ context.Context, _ relay.ModelRequest, _ func(relay.Delta)) (relay.ActionResult, error) {
	return relay.ActionResult{
		Content:    []relay.Block{{Type: "text", Text: "recovered_ok"}},
		StopReason: "end_turn",
	}, nil
}

func dirSize(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if d.Name() == ".lock" {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o644)
	})
}

func mustProfile() *relay.Profile {
	prof, err := relay.NewProfile(relay.Manifest{
		Version: 3,
		Name:    "e2e-bench",
		Provider: relay.ProviderConfig{
			Model:      "stub-model",
			Modalities: []string{"text/*"},
		},
		Tools: []relay.ToolDeclaration{{
			Name:        "check",
			Description: "stub check tool",
			Parameters:  map[string]any{"type": "object"},
		}},
	}, "You are an end-to-end benchmark agent.")
	if err != nil {
		panic(err)
	}
	return prof
}

type rolloutResult struct {
	Branches         int     `json:"branches"`
	BaseEntries      int     `json:"base_entries"`
	ZeroCopyWallMs   float64 `json:"zero_copy_wall_ms"`
	ZeroCopyPerBrMs  float64 `json:"zero_copy_per_branch_ms"`
	ZeroCopyDiskB    int64   `json:"zero_copy_disk_bytes"`
	ZeroCopyDeltaB   int64   `json:"zero_copy_disk_delta_bytes"`
	ZeroCopyHeapMiB  float64 `json:"zero_copy_heap_mib"`
	CopyBaseWallMs   float64 `json:"copy_baseline_wall_ms"`
	CopyBasePerBrMs  float64 `json:"copy_baseline_per_branch_ms"`
	CopyBaseDiskB    int64   `json:"copy_baseline_disk_bytes"`
	CopyBaseDeltaB   int64   `json:"copy_baseline_disk_delta_bytes"`
	DiskSavingsRatio float64 `json:"disk_savings_ratio"`
	WallSpeedup      float64 `json:"wall_speedup"`
}

func seedBase(prof *relay.Profile, dir string, turns int) string {
	log, err := store.OpenOrCreate(dir, filepath.Base(dir), prof.Fingerprint)
	if err != nil {
		panic(err)
	}
	drv, _, err := driver.Open(driver.OpenOptions{
		Profile:  prof,
		Store:    log,
		Provider: &stubProvider{},
		Tool: func(_ context.Context, call relay.Block) relay.Block {
			return relay.Block{Type: "tool_result", ToolUseID: call.ID, Content: "ok"}
		},
	})
	if err != nil {
		panic(err)
	}
	ctx := context.Background()
	for i := 0; i < turns; i++ {
		if _, err := drv.Prompt(ctx, fmt.Sprintf("seed turn %d payload %s", i, "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx")); err != nil {
			panic(err)
		}
	}
	leaf := drv.Engine().ActivePath()[len(drv.Engine().ActivePath())-1].ID
	drv.Close()
	return leaf
}

func runRollout(prof *relay.Profile, branches, seedTurns int) rolloutResult {
	tmp, err := os.MkdirTemp("", "relay-e2e-rollout-*")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(tmp)

	zcDir := filepath.Join(tmp, "zc")
	baseLeaf := seedBase(prof, zcDir, seedTurns)
	baseBytes := dirSize(zcDir)
	baseEntries := seedTurns * 4

	// Snapshot pristine base for copy baseline before zero-copy appends.
	cpBase := filepath.Join(tmp, "cp-base")
	if err := copyDir(zcDir, cpBase); err != nil {
		panic(err)
	}

	// 1. Zero-copy in-session rollouts (Checkout + Prompt with tool call).
	runtime.GC()
	log, err := store.Open(zcDir)
	if err != nil {
		panic(err)
	}
	drv, _, err := driver.Open(driver.OpenOptions{
		Profile:  prof,
		Store:    log,
		Provider: &stubProvider{},
		Tool: func(_ context.Context, call relay.Block) relay.Block {
			return relay.Block{Type: "tool_result", ToolUseID: call.ID, Content: "ok"}
		},
	})
	if err != nil {
		panic(err)
	}
	ctx := context.Background()
	t0 := time.Now()
	for i := 0; i < branches; i++ {
		if _, _, err := drv.Checkout(baseLeaf); err != nil {
			panic(err)
		}
		if _, err := drv.Prompt(ctx, fmt.Sprintf("rollout branch %d", i)); err != nil {
			panic(err)
		}
	}
	zcWall := float64(time.Since(t0).Microseconds()) / 1000.0
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	drv.Close()
	zcTotal := dirSize(zcDir)
	zcDelta := zcTotal - baseBytes

	// 2. Directory-copy baseline (copy base session dir per rollout, then Prompt).
	cpRoot := filepath.Join(tmp, "cp-rollouts")
	_ = os.MkdirAll(cpRoot, 0o755)
	t1 := time.Now()
	for i := 0; i < branches; i++ {
		bdir := filepath.Join(cpRoot, fmt.Sprintf("b-%04d", i))
		if err := copyDir(cpBase, bdir); err != nil {
			panic(err)
		}
		bl, err := store.Open(bdir)
		if err != nil {
			panic(err)
		}
		bd, _, err := driver.Open(driver.OpenOptions{
			Profile:  prof,
			Store:    bl,
			Provider: &stubProvider{},
			Tool: func(_ context.Context, call relay.Block) relay.Block {
				return relay.Block{Type: "tool_result", ToolUseID: call.ID, Content: "ok"}
			},
		})
		if err != nil {
			panic(err)
		}
		if _, err := bd.Prompt(ctx, fmt.Sprintf("rollout branch %d", i)); err != nil {
			panic(err)
		}
		bd.Close()
	}
	cpWall := float64(time.Since(t1).Microseconds()) / 1000.0
	cpTotal := dirSize(cpRoot)
	cpDelta := cpTotal - baseBytes

	return rolloutResult{
		Branches:         branches,
		BaseEntries:      baseEntries,
		ZeroCopyWallMs:   zcWall,
		ZeroCopyPerBrMs:  zcWall / float64(branches),
		ZeroCopyDiskB:    zcTotal,
		ZeroCopyDeltaB:   zcDelta,
		ZeroCopyHeapMiB:  float64(ms.HeapAlloc) / (1024 * 1024),
		CopyBaseWallMs:   cpWall,
		CopyBasePerBrMs:  cpWall / float64(branches),
		CopyBaseDiskB:    cpTotal,
		CopyBaseDeltaB:   cpDelta,
		DiskSavingsRatio: float64(cpTotal) / float64(zcTotal),
		WallSpeedup:      cpWall / zcWall,
	}
}

type crashResult struct {
	Trials            int     `json:"trials"`
	DetectedPending   int     `json:"detected_pending"`
	RecoveredCleanly  int     `json:"recovered_cleanly"`
	ContinuedOK       int     `json:"continued_ok"`
	AdjacencyViolated int     `json:"adjacency_violated"`
	ReopenRecoverP50  float64 `json:"reopen_recover_avg_ms"`
}

func runCrashSweep(prof *relay.Profile, trials int) crashResult {
	tmp, err := os.MkdirTemp("", "relay-e2e-crash-*")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(tmp)

	res := crashResult{Trials: trials}
	ctx := context.Background()
	var totalRecoverUs int64

	for i := 0; i < trials; i++ {
		dir := filepath.Join(tmp, fmt.Sprintf("t-%03d", i))
		// Phase 1: commit dangling action(tool_use) via raw Engine without executing tool.
		l1, err := store.OpenOrCreate(dir, filepath.Base(dir), prof.Fingerprint)
		if err != nil {
			panic(err)
		}
		e1, _, err := relay.Open(relay.OpenOptions{
			Profile:  prof,
			Store:    l1,
			Provider: danglingProvider{},
		})
		if err != nil {
			panic(err)
		}
		if _, err := e1.AppendObservation("user", false, []relay.Block{{Type: "text", Text: "do op"}}); err != nil {
			panic(err)
		}
		e1.Run()
		e1.WaitIdle()
		e1.Close()

		// Phase 2: cold reopen and fail-closed recovery.
		t0 := time.Now()
		l2, err := store.OpenOrCreate(dir, filepath.Base(dir), prof.Fingerprint)
		if err != nil {
			panic(err)
		}
		d2, ready, err := driver.Open(driver.OpenOptions{
			Profile:  prof,
			Store:    l2,
			Provider: textProvider{},
		})
		if err != nil {
			panic(err)
		}
		if len(ready.PendingToolUses) == 1 {
			res.DetectedPending++
		}
		rep, err := d2.AbortPendingTools("simulated process crash")
		if err == nil && rep == 1 {
			res.RecoveredCleanly++
		}
		totalRecoverUs += time.Since(t0).Microseconds()

		// Phase 3: verify subsequent Prompt succeeds and causal adjacency holds.
		tr, err := d2.Prompt(ctx, "continue after crash")
		if err == nil && tr.Status == "completed" {
			res.ContinuedOK++
		}
		path := d2.Engine().ActivePath()
		for j := 0; j < len(path); j++ {
			if path[j].Type == "action" {
				hasTU := false
				for _, b := range path[j].Content {
					if b.Type == "tool_use" {
						hasTU = true
						break
					}
				}
				if hasTU {
					if j+1 >= len(path) || path[j+1].Type != "observation" || path[j+1].Source != "tool" {
						res.AdjacencyViolated++
					}
				}
			}
		}
		d2.Close()
	}
	res.ReopenRecoverP50 = float64(totalRecoverUs) / float64(trials) / 1000.0
	return res
}

func main() {
	prof := mustProfile()
	out := struct {
		CapturedUTC string          `json:"captured_utc"`
		GoVersion   string          `json:"go_version"`
		OSArch      string          `json:"os_arch"`
		Rollouts    []rolloutResult `json:"rollouts"`
		CrashSweep  crashResult     `json:"crash_sweep"`
	}{
		CapturedUTC: time.Now().UTC().Format(time.RFC3339),
		GoVersion:   runtime.Version(),
		OSArch:      runtime.GOOS + "/" + runtime.GOARCH,
		Rollouts: []rolloutResult{
			runRollout(prof, 100, 25),
			runRollout(prof, 1000, 25),
		},
		CrashSweep: runCrashSweep(prof, 100),
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(b))
}
