package bench_test

import (
	"fmt"
	"os"
	"path/filepath"
	"relay/ext/store"
	"relay/internal/profile"
	"relay/internal/trace"
	"strings"
	"testing"
)

func BenchmarkSessionV3Append5000(b *testing.B) {
	tmp := b.TempDir()
	prof := mustLoadBenchProfile(b)
	sessDir := filepath.Join(tmp, "sess")
	log, err := store.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
	if err != nil {
		b.Fatal(err)
	}
	defer log.Close()

	// Pre-populate 5,000 entries to measure long-tail append cost at N=5000.
	seed := make([]trace.Entry, 5000)
	for i := range seed {
		seed[i] = trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "seed"}}}
	}
	if _, err := log.Append(seed...); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := log.Append(trace.Entry{
			Type: trace.TypeObservation, Source: trace.SourceUser,
			Content: []trace.Block{{Type: trace.BlockText, Text: "tail-msg"}},
		}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSessionV3ProjectFoldedVsUnfolded(b *testing.B) {
	tmp := b.TempDir()
	prof := mustLoadBenchProfile(b)
	sessDir := filepath.Join(tmp, "sess")
	log, err := store.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
	if err != nil {
		b.Fatal(err)
	}
	defer log.Close()

	// 100 turns, each with a 128 KiB tool result (~12.8 MB of blobs).
	var lastTurnUserID string
	for i := 0; i < 100; i++ {
		p := fmt.Sprintf("TURN_%03d_", i) + strings.Repeat("d", 128*1024)
		tid := fmt.Sprintf("t%d", i)
		ents, err := log.Append(
			trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "q"}}},
			trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockToolUse, ID: tid, Name: "sh"}}},
			trace.Entry{Type: trace.TypeObservation, Source: trace.SourceTool, Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: tid, Content: p}}},
			trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockText, Text: "a"}}},
		)
		if err != nil {
			b.Fatal(err)
		}
		lastTurnUserID = ents[0].ID
	}

	unfoldedPath := log.ActivePath()
	b.Run("Unfolded_100x128KiB_ColdDisk", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = trace.Project(prof, unfoldedPath, func(h string) (string, error) { b, err := log.ReadBlob(h); return string(b), err })
		}
	})
	b.Run("Unfolded_100x128KiB_Cached", func(b *testing.B) {
		// Warm once (verifies SHA-256 on first read)
		_ = trace.Project(prof, unfoldedPath, log.ReadBlobStringCached)
		b.ResetTimer()
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = trace.Project(prof, unfoldedPath, log.ReadBlobStringCached)
		}
	})

	// Apply compaction keeping only the last turn.
	if _, err := log.Append(trace.Entry{Type: trace.TypeCompaction, Summary: "bench-cut", FirstKeptID: lastTurnUserID}); err != nil {
		b.Fatal(err)
	}
	foldedPath := log.ActivePath()
	b.Run("Level1Folded_99of100_Cached", func(b *testing.B) {
		_ = trace.Project(prof, foldedPath, log.ReadBlobStringCached)
		b.ResetTimer()
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = trace.Project(prof, foldedPath, log.ReadBlobStringCached)
		}
	})
}

// TestSessionV3AppendBranchRollbackOnWriteFailure verifies that if minting a new branch
// succeeds in manifest.json but writing records/b00N.jsonl fails (e.g. read-only records/),
// both in-memory state and manifest.json roll back cleanly with no phantom branch left behind.

func BenchmarkSessionV3ColdOpenWithDeadBranchesAndBlobs(b *testing.B) {
	tmp := b.TempDir()
	prof := mustLoadBenchProfile(b)
	sessDir := filepath.Join(tmp, "sess")
	log, err := store.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
	if err != nil {
		b.Fatal(err)
	}

	// Seed 1,000 active entries on main.
	active := make([]trace.Entry, 1000)
	for i := range active {
		active[i] = trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: fmt.Sprintf("active-%d", i)}}}
	}
	committed, err := log.Append(active...)
	if err != nil {
		b.Fatal(err)
	}

	// Create 100 dead branches with 100 entries each + 30 MB of CAS blobs (60 x 512 KiB).
	for d := 0; d < 100; d++ {
		if err := log.Checkout(&committed[0].ID); err != nil {
			b.Fatal(err)
		}
		dead := make([]trace.Entry, 100)
		for j := range dead {
			if j == 0 && d < 60 {
				dead[j] = trace.Entry{
					Type: trace.TypeObservation, Source: trace.SourceTool,
					Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: "t", Content: fmt.Sprintf("DEAD_%02d_", d) + strings.Repeat("x", 512*1024)}},
				}
			} else {
				dead[j] = trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "dead"}}}
			}
		}
		if _, err := log.Append(dead...); err != nil {
			b.Fatal(err)
		}
	}
	// Return HEAD to main tail.
	if err := log.Checkout(&committed[len(committed)-1].ID); err != nil {
		b.Fatal(err)
	}
	_ = log.Close()

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		reopened, err := store.Open(sessDir)
		if err != nil {
			b.Fatal(err)
		}
		if len(reopened.ActivePath()) != 1000 {
			b.Fatalf("unexpected active path len %d", len(reopened.ActivePath()))
		}
	}
}

// TestSessionV3MonotonicCompactionPreventsResurrection verifies that a later compaction
// referencing an OLDER fold_before_id or first_kept_id cannot un-fold or resurrect
// entries already folded/truncated by an earlier compaction.

func mustLoadBenchProfile(b *testing.B) *profile.EffectiveProfile {
	b.Helper()
	dir := b.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{"version":3,"name":"bench","provider":{"protocol":"anthropic","base_url":"https://api.anthropic.com","model":"claude-test"},"options":{"max_tokens":512}}`), 0o644)
	p, err := store.LoadProfile(dir)
	if err != nil {
		b.Fatal(err)
	}
	return p
}
