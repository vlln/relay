package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"relay/ext/store"
)

type pctStats struct {
	Count int     `json:"count"`
	P50Ms float64 `json:"p50_ms"`
	P95Ms float64 `json:"p95_ms"`
	P99Ms float64 `json:"p99_ms"`
	MaxMs float64 `json:"max_ms"`
	AvgMs float64 `json:"avg_ms"`
}

type workerDensityRow struct {
	Workers     int     `json:"workers"`
	WallMs      float64 `json:"wall_ms"`
	ReadyP50Ms  float64 `json:"ready_p50_ms"`
	ReadyP99Ms  float64 `json:"ready_p99_ms"`
	TotalRSSMiB float64 `json:"total_rss_mib"`
	AvgRSSMiB   float64 `json:"avg_rss_mib"`
}

type appendRow struct {
	BaseEntries int      `json:"base_entries"`
	Measured    pctStats `json:"measured"`
}

type forkRow struct {
	Forks           int     `json:"forks"`
	EntriesPerFork  int     `json:"entries_per_fork"`
	TotalMs         float64 `json:"total_ms"`
	PerForkMs       float64 `json:"per_fork_ms"`
	BaseBytes       int64   `json:"base_bytes"`
	DeltaBytes      int64   `json:"delta_bytes"`
	DeltaBytesPFork int64   `json:"delta_bytes_per_fork"`
}

type deepTreeRow struct {
	Depth          int     `json:"depth"`
	EntriesPerLvl  int     `json:"entries_per_level"`
	TotalEntries   int     `json:"total_entries"`
	OpenMs         float64 `json:"open_ms"`
	PathToRootMs   float64 `json:"path_to_root_ms"`
	PathLen        int     `json:"path_len"`
	CheckoutRootMs float64 `json:"checkout_root_ms"`
	CheckoutTipMs  float64 `json:"checkout_tip_ms"`
}

type report struct {
	Timestamp     string             `json:"timestamp"`
	Workers       []workerDensityRow `json:"worker_density"`
	AppendLatency []appendRow        `json:"append_latency"`
	ForkThrpt     []forkRow          `json:"mcts_fork_throughput"`
	DeepTree      deepTreeRow        `json:"deep_branch_tree"`
}

func makeObs(text string) store.Entry {
	return store.Entry{
		Type:    store.TypeObservation,
		Source:  "user",
		Content: []store.Block{{Type: store.BlockText, Text: text}},
	}
}

func calcStats(durs []time.Duration) pctStats {
	cp := make([]time.Duration, len(durs))
	copy(cp, durs)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	var sum time.Duration
	for _, d := range cp {
		sum += d
	}
	at := func(q float64) float64 {
		idx := int(q * float64(len(cp)-1))
		return float64(cp[idx].Microseconds()) / 1000.0
	}
	return pctStats{
		Count: len(cp),
		P50Ms: at(0.50),
		P95Ms: at(0.95),
		P99Ms: at(0.99),
		MaxMs: float64(cp[len(cp)-1].Microseconds()) / 1000.0,
		AvgMs: float64(sum.Microseconds()) / float64(len(cp)) / 1000.0,
	}
}

func dirSize(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, e := d.Info(); e == nil {
			total += fi.Size()
		}
		return nil
	})
	return total
}

func procRSSBytes(pid int) int64 {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				kb, err := strconv.ParseInt(fields[1], 10, 64)
				if err == nil {
					return kb * 1024
				}
			}
		}
	}
	return 0
}

func benchWorkerDensity(bin, prof, tmpRoot string, counts []int) []workerDensityRow {
	var rows []workerDensityRow
	for _, n := range counts {
		type res struct {
			ready time.Duration
			rss   int64
			cmd   *exec.Cmd
			stdin interface{ Close() error }
			err   error
		}
		results := make([]res, n)
		var wg sync.WaitGroup
		startAll := time.Now()
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				sessDir := filepath.Join(tmpRoot, fmt.Sprintf("w_%d_%d", n, idx))
				cmd := exec.Command(bin, "rpc", "--profile", prof, "--session", sessDir)
				stdin, err := cmd.StdinPipe()
				if err != nil {
					results[idx].err = err
					return
				}
				stdout, err := cmd.StdoutPipe()
				if err != nil {
					results[idx].err = err
					return
				}
				t0 := time.Now()
				if err := cmd.Start(); err != nil {
					results[idx].err = err
					return
				}
				sc := bufio.NewScanner(stdout)
				if sc.Scan() {
					results[idx].ready = time.Since(t0)
				}
				results[idx].rss = procRSSBytes(cmd.Process.Pid)
				results[idx].cmd = cmd
				results[idx].stdin = stdin
			}(i)
		}
		wg.Wait()
		wall := time.Since(startAll)

		var durs []time.Duration
		var totalRSS int64
		for i := range results {
			r := results[i]
			if r.err != nil {
				panic(r.err)
			}
			durs = append(durs, r.ready)
			totalRSS += r.rss
			if r.stdin != nil {
				_ = r.stdin.Close()
			}
			if r.cmd != nil {
				_ = r.cmd.Wait()
			}
		}
		st := calcStats(durs)
		totMiB := float64(totalRSS) / (1024 * 1024)
		rows = append(rows, workerDensityRow{
			Workers:     n,
			WallMs:      float64(wall.Microseconds()) / 1000.0,
			ReadyP50Ms:  st.P50Ms,
			ReadyP99Ms:  st.P99Ms,
			TotalRSSMiB: totMiB,
			AvgRSSMiB:   totMiB / float64(n),
		})
	}
	return rows
}

func benchAppendLatency(tmpRoot string) []appendRow {
	var rows []appendRow
	for _, base := range []int{100, 1000, 10000} {
		dir := filepath.Join(tmpRoot, fmt.Sprintf("app_%d", base))
		l, err := store.OpenOrCreate(dir, "bench-app", "sha256:bench")
		if err != nil {
			panic(err)
		}
		for i := 0; i < base; i++ {
			if _, err := l.Append(makeObs(fmt.Sprintf("warmup entry %d", i))); err != nil {
				panic(err)
			}
		}
		const nMeasure = 1000
		durs := make([]time.Duration, nMeasure)
		for i := 0; i < nMeasure; i++ {
			t0 := time.Now()
			if _, err := l.Append(makeObs(fmt.Sprintf("measured entry %d", i))); err != nil {
				panic(err)
			}
			durs[i] = time.Since(t0)
		}
		_ = l.Close()
		rows = append(rows, appendRow{BaseEntries: base, Measured: calcStats(durs)})
	}
	return rows
}

func benchForkThroughput(tmpRoot string) []forkRow {
	var rows []forkRow
	const baseN = 100
	const perFork = 10
	for _, forks := range []int{100, 1000} {
		dir := filepath.Join(tmpRoot, fmt.Sprintf("fork_%d", forks))
		l, err := store.OpenOrCreate(dir, "bench-fork", "sha256:bench")
		if err != nil {
			panic(err)
		}
		var midID string
		for i := 0; i < baseN; i++ {
			es, err := l.Append(makeObs(fmt.Sprintf("base %d", i)))
			if err != nil {
				panic(err)
			}
			if i == baseN/2 {
				midID = es[0].ID
			}
		}
		baseBytes := dirSize(dir)
		t0 := time.Now()
		for f := 0; f < forks; f++ {
			if err := l.Checkout(&midID); err != nil {
				panic(err)
			}
			for j := 0; j < perFork; j++ {
				if _, err := l.Append(makeObs(fmt.Sprintf("f%d_e%d", f, j))); err != nil {
					panic(err)
				}
			}
		}
		elapsed := time.Since(t0)
		_ = l.Close()
		totalBytes := dirSize(dir)
		delta := totalBytes - baseBytes
		rows = append(rows, forkRow{
			Forks:           forks,
			EntriesPerFork:  perFork,
			TotalMs:         float64(elapsed.Microseconds()) / 1000.0,
			PerForkMs:       float64(elapsed.Microseconds()) / float64(forks) / 1000.0,
			BaseBytes:       baseBytes,
			DeltaBytes:      delta,
			DeltaBytesPFork: delta / int64(forks),
		})
	}
	return rows
}

func benchDeepTree(tmpRoot string) deepTreeRow {
	const depth = 20
	const perLvl = 5
	dir := filepath.Join(tmpRoot, "deep_tree")
	l, err := store.OpenOrCreate(dir, "bench-deep", "sha256:bench")
	if err != nil {
		panic(err)
	}
	var firstID, tipID string
	for lvl := 0; lvl < depth; lvl++ {
		if lvl > 0 {
			// Checkout parent entry to force a real nested child branch
			parent := tipID
			if err := l.Checkout(&parent); err != nil {
				panic(err)
			}
		}
		for j := 0; j < perLvl; j++ {
			es, err := l.Append(makeObs(fmt.Sprintf("lvl%d_e%d", lvl, j)))
			if err != nil {
				panic(err)
			}
			if lvl == 0 && j == 0 {
				firstID = es[0].ID
			}
			tipID = es[0].ID
		}
	}
	_ = l.Close()

	tOpen := time.Now()
	l2, err := store.Open(dir)
	if err != nil {
		panic(err)
	}
	openDur := time.Since(tOpen)

	tPath := time.Now()
	path := l2.PathToRoot(tipID)
	pathDur := time.Since(tPath)

	tCoRoot := time.Now()
	if err := l2.Checkout(&firstID); err != nil {
		panic(err)
	}
	coRootDur := time.Since(tCoRoot)

	tCoTip := time.Now()
	if err := l2.Checkout(&tipID); err != nil {
		panic(err)
	}
	coTipDur := time.Since(tCoTip)
	_ = l2.Close()

	return deepTreeRow{
		Depth:          depth,
		EntriesPerLvl:  perLvl,
		TotalEntries:   depth * perLvl,
		OpenMs:         float64(openDur.Microseconds()) / 1000.0,
		PathToRootMs:   float64(pathDur.Microseconds()) / 1000.0,
		PathLen:        len(path),
		CheckoutRootMs: float64(coRootDur.Microseconds()) / 1000.0,
		CheckoutTipMs:  float64(coTipDur.Microseconds()) / 1000.0,
	}
}

func main() {
	bin := flag.String("bin", "./relay", "path to relay binary")
	prof := flag.String("profile", "", "path to compiled profile dir")
	out := flag.String("out", "", "optional JSON output path")
	flag.Parse()

	if *prof == "" {
		fmt.Fprintln(os.Stderr, "--profile is required")
		os.Exit(2)
	}
	tmpRoot, err := os.MkdirTemp("", "relay_micro_")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(tmpRoot)

	rep := report{
		Timestamp:     time.Now().UTC().Format(time.RFC3339),
		Workers:       benchWorkerDensity(*bin, *prof, tmpRoot, []int{1, 10, 25, 50}),
		AppendLatency: benchAppendLatency(tmpRoot),
		ForkThrpt:     benchForkThroughput(tmpRoot),
		DeepTree:      benchDeepTree(tmpRoot),
	}

	b, _ := json.MarshalIndent(rep, "", "  ")
	if *out != "" {
		if err := os.WriteFile(*out, b, 0o644); err != nil {
			panic(err)
		}
	}
	fmt.Println(string(b))
}
