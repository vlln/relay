//go:build ignore

package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"relay/ext/store"
	"relay/internal/profile"
	"relay/internal/trace"
)

const posixFadvDontNeed = 4

func evictPageCache(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	_, _, _ = syscall.Syscall6(syscall.SYS_FADVISE64, f.Fd(), 0, 0, posixFadvDontNeed, 0, 0)
}

func dirBytes(root string) int64 {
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

func writeCanonicalRelaySession(dir string, n int, seed uint64, tail int, compacted bool) (int64, string, error) {
	recDir := filepath.Join(dir, "records")
	if err := os.MkdirAll(recDir, 0o755); err != nil {
		return 0, "", err
	}
	manifest := `{"type":"session","version":3,"id":"bench-relay","ts":"2026-12-19T00:00:00Z","profile_fingerprint":"sha256:bench","branches":{"main":{"parent_branch":null,"parent_record_id":null,"created_at":"2026-12-19T00:00:00Z"}},"head":{"branch":"main"}}`
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		return 0, "", err
	}
	logPath := filepath.Join(recDir, "main.jsonl")
	f, err := os.Create(logPath)
	if err != nil {
		return 0, "", err
	}
	bw := bufio.NewWriterSize(f, 512*1024)
	keptAt := n - tail
	if keptAt < 0 {
		keptAt = 0
	}
	keptID := fmt.Sprintf("e%07d", keptAt)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("e%07d", i)
		if compacted && n >= 100 && i == n-1 {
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
		return 0, "", err
	}
	_ = f.Sync()
	if err := f.Close(); err != nil {
		return 0, "", err
	}
	st, err := os.Stat(logPath)
	if err != nil {
		return 0, "", err
	}
	return st.Size(), keptID, nil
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
	IQR  float64 `json:"iqr"`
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
		IQR:  pct(75) - pct(25),
	}
}

func main() {
	scale := flag.Int("n", 10000, "number of canonical events")
	seed := flag.Uint64("seed", 20261219, "prng seed")
	tail := flag.Int("tail", 50, "compaction active tail size")
	mode := flag.String("mode", "compacted", "compacted or uncompacted")
	dir := flag.String("dir", "", "working directory for fixture")
	openRuns := flag.Int("open-runs", 10, "cold open iterations")
	projRuns := flag.Int("proj-runs", 20, "project iterations")
	appendRuns := flag.Int("append-runs", 20, "append iterations")
	extra := flag.Bool("extra", false, "also run 128 KiB large append and torn-tail crash recovery")
	flag.Parse()

	if *dir == "" {
		fmt.Fprintln(os.Stderr, "--dir is required")
		os.Exit(2)
	}
	compacted := *mode == "compacted"
	fixtureBytes, keptID, err := writeCanonicalRelaySession(*dir, *scale, *seed, *tail, compacted)
	if err != nil {
		fmt.Fprintf(os.Stderr, "write fixture: %v\n", err)
		os.Exit(1)
	}
	logPath := filepath.Join(*dir, "records", "main.jsonl")

	// 1. Cold open with OS page cache evicted via posix_fadvise(POSIX_FADV_DONTNEED)
	coldEvictedMs := make([]float64, 0, *openRuns)
	for i := 0; i < *openRuns; i++ {
		evictPageCache(logPath)
		t0 := time.Now()
		l, err := store.Open(*dir)
		dt := float64(time.Since(t0).Nanoseconds()) / 1e6
		if err != nil {
			fmt.Fprintf(os.Stderr, "evicted open: %v\n", err)
			os.Exit(1)
		}
		_ = l.Close()
		coldEvictedMs = append(coldEvictedMs, dt)
	}

	// 2. Cold open on warm OS page cache (no app cache)
	openWarmMs := make([]float64, 0, *openRuns)
	for i := 0; i < *openRuns; i++ {
		t0 := time.Now()
		l, err := store.Open(*dir)
		dt := float64(time.Since(t0).Nanoseconds()) / 1e6
		if err != nil {
			fmt.Fprintf(os.Stderr, "warm open: %v\n", err)
			os.Exit(1)
		}
		_ = l.Close()
		openWarmMs = append(openWarmMs, dt)
	}

	l, err := store.Open(*dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open for project: %v\n", err)
		os.Exit(1)
	}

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

	// 3. Zero-copy in-session branch (Checkout at keptID + Append 1 entry on new branch)
	beforeBranchBytes := dirBytes(*dir)
	branchTarget := keptID
	tBranch := time.Now()
	if err := l.Checkout(&branchTarget); err != nil {
		fmt.Fprintf(os.Stderr, "checkout branch: %v\n", err)
		os.Exit(1)
	}
	if _, err := l.Append(trace.Entry{
		Type:    trace.TypeObservation,
		Source:  trace.SourceUser,
		Content: []trace.Block{{Type: trace.BlockText, Text: "branched turn"}},
	}); err != nil {
		fmt.Fprintf(os.Stderr, "append on branch: %v\n", err)
		os.Exit(1)
	}
	branchMs := float64(time.Since(tBranch).Nanoseconds()) / 1e6
	branchDeltaBytes := dirBytes(*dir) - beforeBranchBytes

	// 4. Durable append (fdatasync)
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

	var largeAppend map[string]any
	var tornTail map[string]any
	if *extra {
		// 5. Large 128 KiB tool-output append (tests CAS blob offload)
		bigText := strings.Repeat("0123456789abcdef", 8*1024) // 131,072 bytes
		beforeTotal := dirBytes(*dir)
		branchLog := filepath.Join(*dir, "records", l.ActiveBranch()+".jsonl")
		beforeLogInfo, _ := os.Stat(branchLog)
		var beforeLog int64
		if beforeLogInfo != nil {
			beforeLog = beforeLogInfo.Size()
		}
		tBig := time.Now()
		_, err := l.Append(trace.Entry{
			Type:   trace.TypeObservation,
			Source: trace.SourceTool,
			Content: []trace.Block{{
				Type:      trace.BlockToolResult,
				ToolUseID: "call_big_128k",
				Content:   bigText,
			}},
		})
		bigMs := float64(time.Since(tBig).Nanoseconds()) / 1e6
		afterLogInfo, _ := os.Stat(branchLog)
		var afterLog int64
		if afterLogInfo != nil {
			afterLog = afterLogInfo.Size()
		}
		afterTotal := dirBytes(*dir)
		if err == nil {
			largeAppend = map[string]any{
				"status":            "ok",
				"payload_bytes":     len(bigText),
				"elapsed_ms":        bigMs,
				"delta_log_bytes":   afterLog - beforeLog,
				"delta_total_bytes": afterTotal - beforeTotal,
			}
		} else {
			largeAppend = map[string]any{"status": "error", "error": err.Error()}
		}

		// 6. Torn-tail crash recovery test
		_ = l.Close()
		tornDir := filepath.Join(filepath.Dir(*dir), "relay_torn_test")
		_ = os.RemoveAll(tornDir)
		_, _, _ = writeCanonicalRelaySession(tornDir, *scale, *seed, *tail, false)
		tornLog := filepath.Join(tornDir, "records", "main.jsonl")
		tf, err := os.OpenFile(tornLog, os.O_WRONLY|os.O_APPEND, 0o644)
		if err == nil {
			_, _ = tf.WriteString(`{"type":"observation","id":"torn_crash","source":"user","content":[{"type":"text","text":"truncated`)
			_ = tf.Close()
		}
		tRec := time.Now()
		rl, err := store.Open(tornDir)
		if err != nil {
			tornTail = map[string]any{"status": "rejected_error", "error": err.Error()}
		} else {
			_, appErr := rl.Append(trace.Entry{
				Type:    trace.TypeObservation,
				Source:  trace.SourceUser,
				Content: []trace.Block{{Type: trace.BlockText, Text: "post-recovery valid event"}},
			})
			_ = rl.Close()
			recMs := float64(time.Since(tRec).Nanoseconds()) / 1e6
			// Re-open to verify the repaired log parses cleanly with the new entry intact
			rl2, err2 := store.Open(tornDir)
			if appErr != nil || err2 != nil {
				tornTail = map[string]any{"status": "error", "append_err": fmt.Sprint(appErr), "reopen_err": fmt.Sprint(err2)}
			} else {
				finalCount := len(rl2.Entries())
				_ = rl2.Close()
				tornTail = map[string]any{
					"status":         "auto_repaired_and_appended",
					"recovery_ms":    recMs,
					"entries_after":  finalCount,
					"expected_count": *scale + 1,
				}
			}
		}
		_ = os.RemoveAll(tornDir)
	} else {
		_ = l.Close()
	}

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	out := map[string]any{
		"status":                    "ok",
		"mode":                      *mode,
		"event_count":               *scale,
		"fixture_bytes":             fixtureBytes,
		"projected_messages":        projMsgs,
		"cold_open_warm_cache":      summarize(openWarmMs, "ms"),
		"cold_open_fadvise_evicted": summarize(coldEvictedMs, "ms"),
		"project":                   summarize(projMs, "ms"),
		"append_durable":            summarize(appendMs, "ms"),
		"branch_zero_copy": map[string]any{
			"elapsed_ms":  branchMs,
			"delta_bytes": branchDeltaBytes,
		},
		"go_heap_alloc_kib": ms.HeapAlloc / 1024,
		"go_sys_kib":        ms.Sys / 1024,
	}
	if largeAppend != nil {
		out["large_append_128k"] = largeAppend
	}
	if tornTail != nil {
		out["torn_tail_recovery"] = tornTail
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
}
