package boundary_test

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"relay/internal/profile"
	"relay/internal/trace"
)

// writeSyntheticSession writes a valid AHS v4 session with n entries directly to disk
// (outside benchmark timing) so multi-scale benchmarks at N=1e2, 1e4, 1e6 stay fast.
func writeSyntheticSession(b *testing.B, dir string, n int, withTrailingCompaction bool) string {
	b.Helper()
	recDir := filepath.Join(dir, "records")
	if err := os.MkdirAll(recDir, 0o755); err != nil {
		b.Fatal(err)
	}
	manifest := `{"type":"session","version":3,"id":"pareto","ts":"2026-12-14T00:00:00Z","profile_fingerprint":"sha256:pareto","branches":{"main":{"parent_branch":null,"parent_record_id":null,"created_at":"2026-12-14T00:00:00Z"}},"head":{"branch":"main"}}`
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		b.Fatal(err)
	}
	f, err := os.Create(filepath.Join(recDir, "main.jsonl"))
	if err != nil {
		b.Fatal(err)
	}
	bw := bufio.NewWriterSize(f, 256*1024)
	keptID := ""
	keptAt := n - 10
	if keptAt < 0 {
		keptAt = 0
	}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("e%07d", i)
		if i == keptAt {
			keptID = id
		}
		if withTrailingCompaction && i == n-1 && keptID != "" {
			fmt.Fprintf(bw, `{"type":"compaction","id":%q,"ts":"2026-12-14T00:00:00Z","summary":"compacted","first_kept_id":%q}`+"\n", id, keptID)
		} else {
			fmt.Fprintf(bw, `{"type":"observation","id":%q,"ts":"2026-12-14T00:00:00Z","source":"user","content":[{"type":"text","text":"m"}]}`+"\n", id)
		}
	}
	if err := bw.Flush(); err != nil {
		b.Fatal(err)
	}
	if err := f.Close(); err != nil {
		b.Fatal(err)
	}
	return keptID
}

func BenchmarkParetoColdOpen(b *testing.B) {
	for _, n := range []int{100, 10_000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			dir := b.TempDir()
			writeSyntheticSession(b, dir, n, true)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				l, err := trace.Open(dir)
				if err != nil {
					b.Fatal(err)
				}
				_ = l.Close()
			}
		})
	}
}

func BenchmarkParetoColdOpen1M(b *testing.B) {
	dir := b.TempDir()
	writeSyntheticSession(b, dir, 1_000_000, true)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		l, err := trace.Open(dir)
		if err != nil {
			b.Fatal(err)
		}
		_ = l.Close()
	}
}

func BenchmarkParetoAppend(b *testing.B) {
	for _, n := range []int{100, 10_000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			dir := b.TempDir()
			writeSyntheticSession(b, dir, n, false)
			l, err := trace.Open(dir)
			if err != nil {
				b.Fatal(err)
			}
			defer l.Close()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := l.Append(trace.Entry{
					Type: trace.TypeObservation, Source: trace.SourceUser,
					Content: []trace.Block{{Type: trace.BlockText, Text: "step"}},
				}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkParetoProjectCompacted(b *testing.B) {
	prof := &profile.EffectiveProfile{System: "sys", Manifest: profile.Manifest{Provider: profile.ProviderConfig{Model: "m"}}}
	for _, n := range []int{100, 10_000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			dir := b.TempDir()
			writeSyntheticSession(b, dir, n, true)
			l, err := trace.Open(dir)
			if err != nil {
				b.Fatal(err)
			}
			defer l.Close()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				req := l.Project(prof)
				if len(req.Messages) == 0 {
					b.Fatal("empty projection")
				}
			}
		})
	}
}

func BenchmarkParetoProjectCompacted1M(b *testing.B) {
	prof := &profile.EffectiveProfile{System: "sys", Manifest: profile.Manifest{Provider: profile.ProviderConfig{Model: "m"}}}
	dir := b.TempDir()
	writeSyntheticSession(b, dir, 1_000_000, true)
	l, err := trace.Open(dir)
	if err != nil {
		b.Fatal(err)
	}
	defer l.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := l.Project(prof)
		if len(req.Messages) == 0 {
			b.Fatal("empty projection")
		}
	}
}
