package bench_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"relay/ext/rpcclient"
	"relay/internal/trace"
	"relay/tests/testutil"
	"strings"
	"sync"
	"testing"
	"time"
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
	totalCompactions := 0

	for i, row := range rows {
		if len(row.Trajectory) < 4 {
			continue
		}
		sessDir := filepath.Join(t.TempDir(), fmt.Sprintf("swe-%02d", i))
		log, err := trace.OpenOrCreate(sessDir, row.InstanceID, prof.Fingerprint)
		if err != nil {
			t.Fatalf("row %d (%s) OpenOrCreate: %v", i, row.InstanceID, err)
		}
		log.SetBlobThreshold(512)

		var compactInput strings.Builder
		var pendingCallID string
		for step, m := range row.Trajectory {
			if m.Role == "system" || strings.TrimSpace(m.Text) == "" {
				continue
			}
			var ent trace.Entry
			if m.Role == "ai" {
				callID := fmt.Sprintf("call_%d_%d", i, step)
				pendingCallID = callID
				ent = trace.Entry{
					Type:    trace.TypeAction,
					Content: []trace.Block{{Type: trace.BlockToolUse, ID: callID, Name: "bash", Input: map[string]any{"cmd": m.Text}}},
					Usage:   &trace.Usage{Input: 150 + step*20, Output: 40},
				}
			} else if pendingCallID != "" {
				ent = trace.Entry{
					Type:    trace.TypeObservation,
					Source:  trace.SourceTool,
					Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: pendingCallID, Content: m.Text}},
				}
				pendingCallID = ""
			} else {
				ent = trace.Entry{
					Type:    trace.TypeObservation,
					Source:  trace.SourceUser,
					Content: []trace.Block{{Type: trace.BlockText, Text: m.Text}},
				}
			}
			committed, err := log.Append(ent)
			if err != nil {
				t.Fatalf("row %d step %d Append: %v", i, step, err)
			}
			ev, _ := json.Marshal(map[string]any{"type": "trace", "entry": committed[0]})
			compactInput.Write(ev)
			compactInput.WriteByte('\n')
		}
		if pendingCallID != "" {
			committed, err := log.Append(trace.Entry{
				Type:    trace.TypeObservation,
				Source:  trace.SourceTool,
				Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: pendingCallID, Content: row.EvalLogs + "\ndone"}},
			})
			if err != nil {
				t.Fatalf("row %d final tool_result Append: %v", i, err)
			}
			ev, _ := json.Marshal(map[string]any{"type": "trace", "entry": committed[0]})
			compactInput.Write(ev)
			compactInput.WriteByte('\n')
		}

		// Pipe real trajectory trace through relay-compact and apply emitted frames BACK into trace.Log!
		cmd := exec.Command(compactBin, "--threshold", "1000", "--keep-steps", "3", "--cooldown", "2")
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
			var frame struct {
				Type        string `json:"type"`
				Kind        string `json:"kind"`
				Summary     string `json:"summary"`
				FirstKeptID string `json:"first_kept_id"`
			}
			if err := json.Unmarshal([]byte(line), &frame); err != nil {
				t.Fatalf("row %d invalid compact frame %q: %v", i, line, err)
			}
			if frame.Type != "append" || frame.Kind != "compaction" || frame.FirstKeptID == "" {
				t.Fatalf("row %d unexpected compact frame: %+v", i, frame)
			}
			if _, err := log.Append(trace.Entry{
				Type:        trace.TypeCompaction,
				Summary:     frame.Summary,
				FirstKeptID: frame.FirstKeptID,
			}); err != nil {
				t.Fatalf("row %d append relay-compact frame: %v", i, err)
			}
			totalCompactions++
		}

		activeCount := len(log.ActivePath())
		_ = log.Close()

		// Cold reopen + CAS hydration projection must preserve tool_use / tool_result pairing invariant.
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
		// Verify strict tool_use -> tool_result pairing invariant after compaction cut!
		declaredCalls := make(map[string]bool)
		for _, msg := range req.Messages {
			for _, b := range msg.Content {
				if b.Type == trace.BlockToolUse {
					declaredCalls[b.ID] = true
				}
				if b.Type == trace.BlockToolResult && !declaredCalls[b.ToolUseID] {
					t.Fatalf("row %d (%s) ORPHANED tool_result %q after relay-compact cut!", i, row.InstanceID, b.ToolUseID)
				}
			}
		}
		_ = reopened.Close()
	}
	if totalCompactions == 0 {
		t.Fatalf("expected non-zero compactions across SWE corpus")
	}
}

func BenchmarkSWECorpusProject(b *testing.B) {
	rows := loadSWECorpus(b)
	prof := mustLoadBenchProfile(b)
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

// TestSWECorpusFullStackInteractiveReplay converts real SWE-agent trajectories into
// chunked Anthropic SSE tool_use streams, drives the real `relay` binary over rpcclient,
// feeds trajectory observations back via AppendTool, and runs real `relay-compact` mid-loop.
func TestSWECorpusFullStackInteractiveReplay(t *testing.T) {
	rows := loadSWECorpus(t)
	relayBin := testutil.BuildRelay(t)
	compactBin := testutil.BuildCompact(t)

	// Replay up to 3 multi-step trajectories end-to-end through the full relay RPC + SSE stack.
	replayed := 0
	for i, row := range rows {
		if len(row.Trajectory) < 20 || replayed >= 3 {
			continue
		}
		replayed++
		var aiSteps []string
		var obsSteps []string
		var firstPrompt string
		for _, m := range row.Trajectory {
			if m.Role == "system" || strings.TrimSpace(m.Text) == "" {
				continue
			}
			if firstPrompt == "" && m.Role == "user" {
				firstPrompt = m.Text
				continue
			}
			if m.Role == "ai" {
				aiSteps = append(aiSteps, m.Text)
			} else {
				obsSteps = append(obsSteps, m.Text)
			}
		}
		if len(aiSteps) < 6 {
			continue
		}
		if len(aiSteps) > 25 {
			aiSteps = aiSteps[:25]
		}

		var mu sync.Mutex
		turnIdx := 0
		maxMsgs := 0
		lastMsgs := 0

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Messages []json.RawMessage `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			idx := turnIdx
			turnIdx++
			if len(req.Messages) > maxMsgs {
				maxMsgs = len(req.Messages)
			}
			lastMsgs = len(req.Messages)
			mu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream")
			inTok := 500 + idx*300
			fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m_%d\",\"usage\":{\"input_tokens\":%d}}}\n\n", idx, inTok)
			if idx < len(aiSteps)-1 {
				callID := fmt.Sprintf("swe_c_%d_%d", i, idx)
				argsJSON, _ := json.Marshal(map[string]any{"cmd": aiSteps[idx]})
				fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":%q,\"name\":\"bash\",\"input\":{}}}\n\n", callID)
				mid := len(argsJSON) / 2
				for _, part := range []string{string(argsJSON[:mid]), string(argsJSON[mid:])} {
					pj, _ := json.Marshal(part)
					fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":%s}}\n\n", pj)
				}
				fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
				fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":12}}\n\n")
				fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
				return
			}
			tj, _ := json.Marshal(aiSteps[len(aiSteps)-1])
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%s}}\n\n", tj)
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":15}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		}))
		defer srv.Close()

		tmp := t.TempDir()
		profDir := filepath.Join(tmp, "prof")
		_ = os.MkdirAll(profDir, 0o755)
		manifest := fmt.Sprintf(`{"version":3,"name":"swe-replay","provider":{"protocol":"anthropic","base_url":%q,"api_key_env":"SWE_KEY","model":"m"},"options":{"max_tokens":256},"tools":[{"name":"bash","description":"run","parameters":{"type":"object","properties":{"cmd":{"type":"string"}}}}]}`, srv.URL)
		_ = os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(manifest), 0o644)
		t.Setenv("SWE_KEY", "k")

		// Start live relay-compact sidecar.
		compCmd := exec.Command(compactBin, "--threshold", "1800", "--keep-steps", "2", "--cooldown", "1")
		compIn, _ := compCmd.StdinPipe()
		compOut, _ := compCmd.StdoutPipe()
		if err := compCmd.Start(); err != nil {
			t.Fatal(err)
		}
		compFrames := make(chan map[string]any, 16)
		go func() {
			sc := bufio.NewScanner(compOut)
			sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
			for sc.Scan() {
				var f map[string]any
				if json.Unmarshal(sc.Bytes(), &f) == nil {
					compFrames <- f
				}
			}
		}()

		sessDir := filepath.Join(tmp, "sess")
		client, err := rpcclient.Start(rpcclient.Config{
			BinaryPath: relayBin,
			ProfileDir: profDir,
			SessionDir: sessDir,
			OnTrace: func(raw []byte) {
				_, _ = compIn.Write(append(append([]byte(nil), raw...), '\n'))
			},
		})
		if err != nil {
			t.Fatalf("rpcclient.Start: %v", err)
		}

		if err := client.AppendUser(firstPrompt); err != nil {
			t.Fatal(err)
		}
		obsIdx := 0
		compactions := 0
		for {
			if err := client.Run(); err != nil {
				t.Fatalf("row %d Run: %v", i, err)
			}
			end := client.WaitTurnEnd()
			if end.Status == "error" || end.Status == "closed" {
				t.Fatalf("row %d unexpected turn end: %+v", i, end)
			}
			if end.Status != "awaiting_tool" {
				break
			}
			var results []trace.Block
			for _, tc := range end.PendingToolUses {
				txt := "ok"
				if obsIdx < len(obsSteps) {
					txt = obsSteps[obsIdx]
					obsIdx++
				}
				results = append(results, trace.Block{Type: trace.BlockToolResult, ToolUseID: tc.ID, Content: txt})
			}
			if err := client.AppendTool(results); err != nil {
				t.Fatalf("row %d AppendTool: %v", i, err)
			}
			timer := time.NewTimer(15 * time.Millisecond)
		drainLoop:
			for {
				select {
				case f := <-compFrames:
					if err := client.Send(f); err != nil {
						t.Fatalf("row %d Send compact: %v", i, err)
					}
					compactions++
				case <-timer.C:
					break drainLoop
				}
			}
		}
		_ = compIn.Close()
		_ = compCmd.Wait()
		client.Stop()

		if compactions == 0 {
			t.Fatalf("row %d expected live mid-loop compactions > 0", i)
		}
		mu.Lock()
		mm, lm := maxMsgs, lastMsgs
		mu.Unlock()
		if lm >= mm {
			t.Fatalf("row %d expected live compaction to shrink SSE messages: last=%d max=%d", i, lm, mm)
		}
	}
}
