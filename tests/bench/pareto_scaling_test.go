package bench_test

import (
	"bufio"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"relay/ext/store"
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
				l, err := store.Open(dir)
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
		l, err := store.Open(dir)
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
			l, err := store.Open(dir)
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
			l, err := store.Open(dir)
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
	l, err := store.Open(dir)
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

type procIOStats struct {
	rchar, wchar, syscr, syscw float64
}

func readProcIOStats() procIOStats {
	data, err := os.ReadFile("/proc/self/io")
	if err != nil {
		return procIOStats{}
	}
	var st procIOStats
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		v, err := strconv.ParseFloat(f[1], 64)
		if err != nil {
			continue
		}
		switch f[0] {
		case "rchar:":
			st.rchar = v
		case "wchar:":
			st.wchar = v
		case "syscr:":
			st.syscr = v
		case "syscw:":
			st.syscw = v
		}
	}
	return st
}

func sessionDiskBytes(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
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

func reportIOMetrics(b *testing.B, before, after procIOStats, diskBytes int64, entries int) {
	b.Helper()
	n := float64(b.N)
	b.ReportMetric((after.rchar-before.rchar)/n, "io_rB/op")
	b.ReportMetric((after.wchar-before.wchar)/n, "io_wB/op")
	b.ReportMetric((after.syscr-before.syscr)/n, "syscr/op")
	b.ReportMetric((after.syscw-before.syscw)/n, "syscw/op")
	if entries > 0 {
		b.ReportMetric(float64(diskBytes)/float64(entries), "disk_B/entry")
	}
}

func BenchmarkParetoIO_ColdOpen(b *testing.B) {
	for _, n := range []int{100, 10_000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			dir := b.TempDir()
			writeSyntheticSession(b, dir, n, true)
			disk := sessionDiskBytes(dir)
			before := readProcIOStats()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				l, err := store.Open(dir)
				if err != nil {
					b.Fatal(err)
				}
				_ = l.Close()
			}
			b.StopTimer()
			reportIOMetrics(b, before, readProcIOStats(), disk, n)
		})
	}
}

func BenchmarkParetoIO_ColdOpen1M(b *testing.B) {
	dir := b.TempDir()
	writeSyntheticSession(b, dir, 1_000_000, true)
	disk := sessionDiskBytes(dir)
	before := readProcIOStats()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		l, err := store.Open(dir)
		if err != nil {
			b.Fatal(err)
		}
		_ = l.Close()
	}
	b.StopTimer()
	reportIOMetrics(b, before, readProcIOStats(), disk, 1_000_000)
}

func BenchmarkParetoIO_Append(b *testing.B) {
	for _, n := range []int{100, 10_000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			dir := b.TempDir()
			writeSyntheticSession(b, dir, n, false)
			l, err := store.Open(dir)
			if err != nil {
				b.Fatal(err)
			}
			defer l.Close()
			before := readProcIOStats()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := l.Append(trace.Entry{
					Type: trace.TypeObservation, Source: trace.SourceUser,
					Content: []trace.Block{{Type: trace.BlockText, Text: "step"}},
				}); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			reportIOMetrics(b, before, readProcIOStats(), sessionDiskBytes(dir), n+b.N)
		})
	}
}
