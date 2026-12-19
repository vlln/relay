//go:build ignore

package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"time"

	"relay/ext/store"
	"relay/internal/profile"
	"relay/internal/trace"
)

func splitmix64(x uint64) uint64 {
	x += 0x9E3779B97F4A7C15
	z := x
	z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
	z = (z ^ (z >> 27)) * 0x94D049BB133111EB
	return z ^ (z >> 31)
}

func canonicalText(idx int, seed uint64) (kind string, text string, callID string) {
	h := splitmix64(seed + uint64(idx))
	tok := fmt.Sprintf("%016x", h)
	switch idx % 4 {
	case 0:
		return "user", fmt.Sprintf("Turn %d: inspect module_%s.go and verify invariant check_%s against spec hash %s.", idx/4, tok[:6], tok[6:12], tok), ""
	case 1:
		return "assistant_tool_call", fmt.Sprintf("Reading module_%s.go around offset %d to confirm guard_%s (trace=%s).", tok[:6], h%4096, tok[6:12], tok), fmt.Sprintf("call_%08d", idx)
	case 2:
		return "tool_result", fmt.Sprintf("ok: module_%s.go lines %d..%d digest=%s status=verified bytes=%d.", tok[:6], (h%500)+1, (h%500)+25, tok, 1024+(h%4096)), fmt.Sprintf("call_%08d", idx-1)
	default:
		return "assistant", fmt.Sprintf("Verified invariant check_%s in module_%s.go; no drift detected (digest=%s).", tok[6:12], tok[:6], tok), ""
	}
}

func writeCanonicalRelaySession(dir string, n int, seed uint64, tail int) (int64, error) {
	recDir := filepath.Join(dir, "records")
	if err := os.MkdirAll(recDir, 0o755); err != nil {
		return 0, err
	}
	manifest := `{"type":"session","version":3,"id":"bench-relay","ts":"2026-12-19T00:00:00Z","profile_fingerprint":"sha256:bench","branches":{"main":{"parent_branch":null,"parent_record_id":null,"created_at":"2026-12-19T00:00:00Z"}},"head":{"branch":"main"}}`
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		return 0, err
	}
	logPath := filepath.Join(recDir, "main.jsonl")
	f, err := os.Create(logPath)
	if err != nil {
		return 0, err
	}
	bw := bufio.NewWriterSize(f, 512*1024)
	keptAt := n - tail
	if keptAt < 0 {
		keptAt = 0
	}
	keptID := fmt.Sprintf("e%07d", keptAt)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("e%07d", i)
		if n >= 100 && i == n-1 {
			fmt.Fprintf(bw, `{"type":"compaction","id":%q,"ts":"2026-12-19T00:00:00Z","summary":"Compacted %d prior events","first_kept_id":%q}`+"\n", id, keptAt, keptID)
			continue
		}
		kind, text, callID := canonicalText(i, seed)
		switch kind {
		case "user":
			fmt.Fprintf(bw, `{"type":"observation","id":%q,"ts":"2026-12-19T00:00:00Z","source":"user","content":[{"type":"text","text":%q}]}`+"\n", id, text)
		case "assistant_tool_call":
			fmt.Fprintf(bw, `{"type":"action","id":%q,"ts":"2026-12-19T00:00:00Z","content":[{"type":"text","text":%q},{"type":"tool_use","id":%q,"name":"read_file","input":{"path":"module.go"}}]}`+"\n", id, text, callID)
		case "tool_result":
			fmt.Fprintf(bw, `{"type":"observation","id":%q,"ts":"2026-12-19T00:00:00Z","source":"tool","content":[{"type":"tool_result","tool_use_id":%q,"text":%q}]}`+"\n", id, callID, text)
		default:
			fmt.Fprintf(bw, `{"type":"action","id":%q,"ts":"2026-12-19T00:00:00Z","content":[{"type":"text","text":%q}]}`+"\n", id, text)
		}
	}
	if err := bw.Flush(); err != nil {
		_ = f.Close()
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	st, err := os.Stat(logPath)
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

type stats struct {
	N    int     `json:"n"`
	Unit string  `json:"unit"`
	Min  float64 `json:"min"`
	P50  float64 `json:"p50"`
	P95  float64 `json:"p95"`
	P99  float64 `json:"p99"`
	Max  float64 `json:"max"`
	Mean float64 `json:"mean"`
}

func summarize(vals []float64, unit string) stats {
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	pct := func(p float64) float64 {
		if len(cp) == 1 {
			return cp[0]
		}
		k := float64(len(cp)-1) * (p / 100.0)
		f := int(k)
		c := f + 1
		if c >= len(cp) {
			return cp[f]
		}
		return cp[f] + (cp[c]-cp[f])*(k-float64(f))
	}
	sum := 0.0
	for _, v := range cp {
		sum += v
	}
	return stats{
		N: len(cp), Unit: unit,
		Min: cp[0], P50: pct(50), P95: pct(95), P99: pct(99), Max: cp[len(cp)-1],
		Mean: sum / float64(len(cp)),
	}
}

func main() {
	scale := flag.Int("n", 10000, "number of canonical events")
	seed := flag.Uint64("seed", 20261219, "prng seed")
	tail := flag.Int("tail", 50, "compaction active tail size")
	dir := flag.String("dir", "", "working directory for fixture")
	openRuns := flag.Int("open-runs", 10, "cold open iterations")
	projRuns := flag.Int("proj-runs", 20, "project iterations")
	appendRuns := flag.Int("append-runs", 20, "append iterations")
	flag.Parse()

	if *dir == "" {
		fmt.Fprintln(os.Stderr, "--dir is required")
		os.Exit(2)
	}
	fixtureBytes, err := writeCanonicalRelaySession(*dir, *scale, *seed, *tail)
	if err != nil {
		fmt.Fprintf(os.Stderr, "write fixture: %v\n", err)
		os.Exit(1)
	}

	if l, err := store.Open(*dir); err != nil {
		fmt.Fprintf(os.Stderr, "warmup open: %v\n", err)
		os.Exit(1)
	} else {
		_ = l.Close()
	}

	openMs := make([]float64, 0, *openRuns)
	for i := 0; i < *openRuns; i++ {
		t0 := time.Now()
		l, err := store.Open(*dir)
		dt := float64(time.Since(t0).Nanoseconds()) / 1e6
		if err != nil {
			fmt.Fprintf(os.Stderr, "open: %v\n", err)
			os.Exit(1)
		}
		_ = l.Close()
		openMs = append(openMs, dt)
	}

	l, err := store.Open(*dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open for project: %v\n", err)
		os.Exit(1)
	}
	defer l.Close()

	prof := &profile.EffectiveProfile{
		System:   "sys",
		Manifest: profile.Manifest{Provider: profile.ProviderConfig{Model: "bench-model"}},
	}
	projMs := make([]float64, 0, *projRuns)
	projMsgs := 0
	for i := 0; i < *projRuns; i++ {
		t0 := time.Now()
		req := l.Project(prof)
		dt := float64(time.Since(t0).Nanoseconds()) / 1e6
		projMsgs = len(req.Messages)
		projMs = append(projMs, dt)
	}

	appendMs := make([]float64, 0, *appendRuns)
	for i := 0; i < *appendRuns; i++ {
		t0 := time.Now()
		_, err := l.Append(trace.Entry{
			Type:    trace.TypeObservation,
			Source:  trace.SourceUser,
			Content: []trace.Block{{Type: trace.BlockText, Text: fmt.Sprintf("bench append %d", i)}},
		})
		dt := float64(time.Since(t0).Nanoseconds()) / 1e6
		if err != nil {
			fmt.Fprintf(os.Stderr, "append: %v\n", err)
			os.Exit(1)
		}
		appendMs = append(appendMs, dt)
	}

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	out := map[string]any{
		"status":             "ok",
		"event_count":        *scale,
		"fixture_bytes":      fixtureBytes,
		"projected_messages": projMsgs,
		"cold_open":          summarize(openMs, "ms"),
		"project":            summarize(projMs, "ms"),
		"append_durable":     summarize(appendMs, "ms"),
		"go_heap_alloc_kib":  ms.HeapAlloc / 1024,
		"go_sys_kib":         ms.Sys / 1024,
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
}
