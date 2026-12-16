package bench_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"relay/internal/trace"
	"relay/tests/testutil"
	"strings"
	"testing"
)

type sweCorpusRow struct {
	InstanceID string `json:"instance_id"`
	ExitStatus string `json:"exit_status"`
	EvalLogs   string `json:"eval_logs"`
	Trajectory []struct {
		Role string `json:"role"`
		Text string `json:"text"`
	} `json:"trajectory"`
}

func loadSWECorpus(t testing.TB) []sweCorpusRow {
	t.Helper()
	path := os.Getenv("RELAY_SWE_CORPUS")
	if path == "" {
		t.Skip("RELAY_SWE_CORPUS not set (run scripts/fetch_swe_corpus.py to test against real SWE-agent trajectories)")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open RELAY_SWE_CORPUS %s: %v", path, err)
	}
	defer f.Close()

	var rows []sweCorpusRow
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 32*1024*1024)
	for sc.Scan() {
		var r sweCorpusRow
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("decode corpus row: %v", err)
		}
		rows = append(rows, r)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan corpus: %v", err)
	}
	if len(rows) == 0 {
		t.Fatalf("empty corpus at %s", path)
	}
	return rows
}

func TestSWECorpusReplayAndCompactionInvariants(t *testing.T) {
	rows := loadSWECorpus(t)
	prof := testutil.MakeProfile(t, "http://127.0.0.1:9", nil)
	compactBin := testutil.BuildCompact(t)

	for i, row := range rows {
		if len(row.Trajectory) < 4 {
			continue
		}
		sessDir := filepath.Join(t.TempDir(), fmt.Sprintf("swe-%02d", i))
		log, err := trace.OpenOrCreate(sessDir, row.InstanceID, prof.Fingerprint)
		if err != nil {
			t.Fatalf("row %d (%s) OpenOrCreate: %v", i, row.InstanceID, err)
		}
		log.SetBlobThreshold(4096)

		var compactInput strings.Builder
		var keptIDs []string
		for step, m := range row.Trajectory {
			if m.Role == "system" || strings.TrimSpace(m.Text) == "" {
				continue
			}
			ent := trace.Entry{
				Type:    trace.TypeObservation,
				Source:  trace.SourceUser,
				Content: []trace.Block{{Type: trace.BlockText, Text: m.Text}},
			}
			if m.Role == "ai" {
				ent.Type = trace.TypeAction
				ent.Source = ""
				ent.Usage = &trace.Usage{Input: 150 + step*20, Output: 40}
			}
			committed, err := log.Append(ent)
			if err != nil {
				t.Fatalf("row %d step %d Append: %v", i, step, err)
			}
			ev, _ := json.Marshal(map[string]any{"type": "trace", "entry": committed[0]})
			compactInput.Write(ev)
			compactInput.WriteByte('\n')

			if step == len(row.Trajectory)/2 {
				keptIDs = append(keptIDs, committed[0].ID)
				if _, err := log.Append(trace.Entry{
					Type:        trace.TypeCompaction,
					Summary:     "midpoint swe compaction",
					FirstKeptID: committed[0].ID,
				}); err != nil {
					t.Fatalf("row %d compaction: %v", i, err)
				}
			}
		}
		if row.EvalLogs != "" {
			if _, err := log.Append(trace.Entry{
				Type:    trace.TypeObservation,
				Source:  trace.SourceTool,
				Content: []trace.Block{{Type: trace.BlockText, Text: row.EvalLogs}},
			}); err != nil {
				t.Fatalf("row %d eval_logs Append: %v", i, err)
			}
		}
		activeCount := len(log.ActivePath())
		_ = log.Close()

		// Cold reopen + CAS hydration projection must succeed with zero errors.
		reopened, err := trace.Open(sessDir)
		if err != nil {
			t.Fatalf("row %d (%s) cold Open: %v", i, row.InstanceID, err)
		}
		if len(reopened.ActivePath()) != activeCount {
			t.Fatalf("row %d active len mismatch: got %d want %d", i, len(reopened.ActivePath()), activeCount)
		}
		req := trace.ProjectWithBlobStrings(prof, reopened.ActivePath(), reopened.ReadBlobStringCached)
		if len(req.Messages) == 0 {
			t.Fatalf("row %d projected 0 messages", i)
		}
		if len(keptIDs) > 0 && len(reopened.ActivePath()) < 2 {
			t.Fatalf("row %d unexpectedly lost post-compaction entries", i)
		}
		_ = reopened.Close()

		// Pipe real trajectory trace through relay-compact and verify valid JSON compaction frames.
		cmd := exec.Command(compactBin, "--threshold", "1000", "--keep-steps", "4", "--cooldown", "2")
		cmd.Stdin = strings.NewReader(compactInput.String())
		var outBuf bytes.Buffer
		cmd.Stdout = &outBuf
		if err := cmd.Run(); err != nil {
			t.Fatalf("row %d relay-compact failed: %v", i, err)
		}
		for _, line := range strings.Split(strings.TrimSpace(outBuf.String()), "\n") {
			if line == "" {
				continue
			}
			var frame map[string]any
			if err := json.Unmarshal([]byte(line), &frame); err != nil {
				t.Fatalf("row %d invalid compact frame %q: %v", i, line, err)
			}
			if frame["type"] != "append" || frame["kind"] != "compaction" || frame["first_kept_id"] == "" {
				t.Fatalf("row %d unexpected compact frame: %#v", i, frame)
			}
		}
	}
}

func BenchmarkSWECorpusProject(b *testing.B) {
	rows := loadSWECorpus(b)
	prof := mustLoadBenchProfile(b)
	// Pick the longest trajectory in the sample.
	best := rows[0]
	for _, r := range rows[1:] {
		if len(r.Trajectory) > len(best.Trajectory) {
			best = r
		}
	}
	sessDir := filepath.Join(b.TempDir(), "swe-bench")
	log, err := trace.OpenOrCreate(sessDir, best.InstanceID, prof.Fingerprint)
	if err != nil {
		b.Fatal(err)
	}
	log.SetBlobThreshold(4096)
	for _, m := range best.Trajectory {
		if m.Role == "system" || strings.TrimSpace(m.Text) == "" {
			continue
		}
		ent := trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: m.Text}}}
		if m.Role == "ai" {
			ent = trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockText, Text: m.Text}}}
		}
		if _, err := log.Append(ent); err != nil {
			b.Fatal(err)
		}
	}
	_ = log.Close()

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		reopened, err := trace.Open(sessDir)
		if err != nil {
			b.Fatal(err)
		}
		_ = trace.ProjectWithBlobStrings(prof, reopened.ActivePath(), reopened.ReadBlobStringCached)
		_ = reopened.Close()
	}
}
