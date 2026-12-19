package verification_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"relay/ext/store"
	"relay/internal/trace"
	"relay/pkg/relay"
	"relay/tests/testutil"
)

type scriptedProvider struct {
	mu      sync.Mutex
	results []relay.ActionResult
	idx     int
}

func (p *scriptedProvider) Stream(_ context.Context, _ relay.ModelRequest, _ func(relay.Delta)) (relay.ActionResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	res := p.results[p.idx]
	p.idx++
	return res, nil
}

type traceRow struct {
	Action       string
	State        string
	AwaitingTool bool
	BranchCount  int
	HeadBranch   int
	HeadRecord   int
	ActiveLeaf   int
	NextRecID    int
	MailboxLen   int
}

type traceMapper struct {
	recIDs    map[string]int
	branchIDs map[string]int
	nextRec   int
	nextBr    int
}

func newTraceMapper() *traceMapper {
	return &traceMapper{
		recIDs:    make(map[string]int),
		branchIDs: map[string]int{"main": 1},
		nextRec:   1,
		nextBr:    2,
	}
}

func (m *traceMapper) branchNum(name string) int {
	if id, ok := m.branchIDs[name]; ok {
		return id
	}
	id := m.nextBr
	m.nextBr++
	m.branchIDs[name] = id
	return id
}

func (m *traceMapper) observePath(entries []relay.Entry) {
	for _, e := range entries {
		if _, ok := m.recIDs[e.ID]; !ok {
			m.recIDs[e.ID] = m.nextRec
			m.nextRec++
		}
	}
}

func (m *traceMapper) snapshot(eng *relay.Engine, action, state string, mailboxLen int) traceRow {
	path := eng.ActivePath()
	m.observePath(path)
	hdr := eng.Header()
	for br := range hdr.Branches {
		m.branchNum(br)
	}
	headBranch := m.branchNum(hdr.HEAD.Branch)
	headRecord := 0
	if hdr.HEAD.RecordID != nil {
		if *hdr.HEAD.RecordID == "" {
			headRecord = -1
		} else {
			headRecord = m.recIDs[*hdr.HEAD.RecordID]
		}
	}
	activeLeaf := 0
	if len(path) > 0 {
		activeLeaf = m.recIDs[path[len(path)-1].ID]
	}
	return traceRow{
		Action:       action,
		State:        state,
		AwaitingTool: len(eng.PendingToolUses()) > 0,
		BranchCount:  len(hdr.Branches),
		HeadBranch:   headBranch,
		HeadRecord:   headRecord,
		ActiveLeaf:   activeLeaf,
		NextRecID:    m.nextRec,
		MailboxLen:   mailboxLen,
	}
}

func formatTraceDataTLA(rows []traceRow) string {
	var b strings.Builder
	b.WriteString("----------------------------- MODULE TraceData -----------------------------\n")
	b.WriteString("EXTENDS Integers, Sequences\n\n")
	b.WriteString("Trace == <<\n")
	for i, r := range rows {
		comma := ","
		if i == len(rows)-1 {
			comma = ""
		}
		awaitStr := "FALSE"
		if r.AwaitingTool {
			awaitStr = "TRUE"
		}
		fmt.Fprintf(&b,
			"    [action |-> %q, state |-> %q, awaitingTool |-> %s, branchCount |-> %d, headBranch |-> %d, headRecord |-> %d, activeLeaf |-> %d, nextRecID |-> %d, mailboxLen |-> %d]%s\n",
			r.Action, r.State, awaitStr, r.BranchCount, r.HeadBranch, r.HeadRecord, r.ActiveLeaf, r.NextRecID, r.MailboxLen, comma)
	}
	b.WriteString(">>\n")
	b.WriteString("=============================================================================\n")
	return b.String()
}

func runTLCTraceValidation(t *testing.T, tlaJar string, rows []traceRow, maxEntries, maxBranches int) (bool, string) {
	t.Helper()
	specDir := filepath.Join(testutil.RepoRoot(), "docs", "spec")
	workDir := t.TempDir()

	for _, name := range []string{"kernel.tla", "KernelTrace.tla"} {
		raw, err := os.ReadFile(filepath.Join(specDir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(workDir, name), raw, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := os.WriteFile(filepath.Join(workDir, "TraceData.tla"), []byte(formatTraceDataTLA(rows)), 0o644); err != nil {
		t.Fatalf("write TraceData.tla: %v", err)
	}
	cfg := fmt.Sprintf(`SPECIFICATION TraceSpec
CONSTANTS
    MaxEntries = %d
    MaxBranches = %d
    MaxMailbox = 2
    MaxBlobs = 1
INVARIANTS
    TypeOK
    BranchTopologyInv
    BlobClosureInv
    CompactionCausalInv
    PendingToolsExactInv
    QuiescenceInv
PROPERTIES
    TraceReachedEnd
`, maxEntries, maxBranches)
	cfgPath := filepath.Join(workDir, "KernelTrace.cfg")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		t.Fatalf("write KernelTrace.cfg: %v", err)
	}

	cmd := exec.Command("java", "-XX:+UseParallelGC", "-cp", tlaJar, "tlc2.TLC", "-workers", "1", "-cleanup", "-config", cfgPath, "KernelTrace.tla")
	cmd.Dir = workDir
	out, err := cmd.CombinedOutput()
	return err == nil, string(out)
}

// TestTLAKernelTraceValidation drives a full multi-branch, tool-yield, mailbox-deferral,
// compaction, checkout, and crash/reopen trace through the real pkg/relay + ext/store
// implementation and validates every step against docs/spec/kernel.tla via TLC.
func TestTLAKernelTraceValidation(t *testing.T) {
	prof, err := relay.NewProfile(relay.Manifest{
		Version:  3,
		Provider: relay.ProviderConfig{Model: "test-model"},
		Tools:    []relay.ToolDeclaration{{Name: "echo"}},
	}, "system prompt")
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	diskLog, err := store.OpenOrCreate(dir, "tla-trace", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}

	prov := &scriptedProvider{
		results: []relay.ActionResult{
			{
				Content:    []relay.Block{{Type: trace.BlockText, Text: "hello back"}},
				StopReason: "end_turn",
			},
			{
				Content:    []relay.Block{{Type: trace.BlockToolUse, ID: "call_1", Name: "echo", Input: map[string]any{"msg": "hi"}}},
				StopReason: "tool_use",
			},
		},
	}

	eng, _, err := relay.Open(relay.OpenOptions{
		Profile:  prof,
		Store:    diskLog,
		Provider: prov,
		Egress:   relay.SinkFunc(func(relay.Event) {}),
	})
	if err != nil {
		t.Fatal(err)
	}

	m := newTraceMapper()
	var rows []traceRow

	// Step 1: Init
	rows = append(rows, m.snapshot(eng, "Init", "Idle", 0))

	// Step 2: Append user message while Idle
	if _, err := eng.AppendObservation(trace.SourceUser, false, []relay.Block{{Type: trace.BlockText, Text: "u1"}}); err != nil {
		t.Fatal(err)
	}
	rows = append(rows, m.snapshot(eng, "AppendIdle", "Idle", 0))

	// Step 3-4: Run -> plain text completion
	runningSnap := rows[len(rows)-1]
	runningSnap.Action = "RunIdle"
	runningSnap.State = "Running"
	rows = append(rows, runningSnap)
	eng.Run()
	eng.WaitIdle()
	rows = append(rows, m.snapshot(eng, "StepCompleteText", "Idle", 0))
	entry2ID := eng.ActivePath()[1].ID

	// Step 5: Append second user message
	if _, err := eng.AppendObservation(trace.SourceUser, false, []relay.Block{{Type: trace.BlockText, Text: "u2"}}); err != nil {
		t.Fatal(err)
	}
	rows = append(rows, m.snapshot(eng, "AppendIdle", "Idle", 0))

	// Step 6-7: Run -> tool_use yield (awaitingTool = TRUE)
	runningSnap = rows[len(rows)-1]
	runningSnap.Action = "RunIdle"
	runningSnap.State = "Running"
	rows = append(rows, runningSnap)
	eng.Run()
	eng.WaitIdle()
	rows = append(rows, m.snapshot(eng, "StepYieldToolUse", "Idle", 0))

	// Step 8: Append user message while awaitingTool -> deferred to mailbox
	queued, err := eng.AppendObservation(trace.SourceUser, false, []relay.Block{{Type: trace.BlockText, Text: "deferred-u3"}})
	if err != nil || !queued {
		t.Fatalf("expected deferred mailbox enqueue, got queued=%v err=%v", queued, err)
	}
	rows = append(rows, m.snapshot(eng, "AppendIdle", "Idle", 1))

	// Step 9: Append tool_result -> commits tool_result first, flushes deferred mailbox after
	if _, err := eng.AppendObservation(trace.SourceTool, false, []relay.Block{{Type: trace.BlockToolResult, ToolUseID: "call_1", Content: "ok"}}); err != nil {
		t.Fatal(err)
	}
	rows = append(rows, m.snapshot(eng, "AppendToolResult", "Idle", 0))

	// Step 10: Checkout interior entry 2
	if _, _, err := eng.Checkout(&entry2ID); err != nil {
		t.Fatal(err)
	}
	rows = append(rows, m.snapshot(eng, "CheckoutRecord", "Idle", 0))

	// Step 11: Append user message from interior entry -> mints branch 2
	if _, err := eng.AppendObservation(trace.SourceUser, false, []relay.Block{{Type: trace.BlockText, Text: "branch2-u1"}}); err != nil {
		t.Fatal(err)
	}
	rows = append(rows, m.snapshot(eng, "AppendIdle", "Idle", 0))

	// Step 12: Append compaction with causal firstKept on active path
	if _, err := eng.AppendCompaction("summary", entry2ID); err != nil {
		t.Fatal(err)
	}
	rows = append(rows, m.snapshot(eng, "AppendIdle", "Idle", 0))

	// Step 13: Checkout root (empty)
	empty := ""
	if _, _, err := eng.Checkout(&empty); err != nil {
		t.Fatal(err)
	}
	rows = append(rows, m.snapshot(eng, "CheckoutRoot", "Idle", 0))

	// Step 14: Crash & cold reopen from disk
	eng.Close()
	_ = diskLog.Close()

	reopenedLog, err := store.OpenOrCreate(dir, "tla-trace", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer reopenedLog.Close()
	eng2, _, err := relay.Open(relay.OpenOptions{
		Profile:  prof,
		Store:    reopenedLog,
		Provider: prov,
		Egress:   relay.SinkFunc(func(relay.Event) {}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close()
	rows = append(rows, m.snapshot(eng2, "CrashAndReopen", "Idle", 0))

	tlaJar := os.Getenv("TLA2TOOLS")
	if tlaJar == "" {
		tlaJar = "/tmp/tla2tools.jar"
	}
	if _, err := os.Stat(tlaJar); err != nil {
		t.Skipf("TLA2TOOLS jar not found at %s (Go trace assertions passed; install tla2tools.jar or run `make tlc` for TLC replay)", tlaJar)
	}

	ok, out := runTLCTraceValidation(t, tlaJar, rows, 10, 3)
	if !ok {
		t.Fatalf("TLC rejected real Go execution trace against kernel.tla:\n%s", out)
	}

	// Negative check: corrupt a single trace step (awaitingTool=FALSE after StepYieldToolUse)
	// and verify TLC rejects the diverged trace.
	badRows := append([]traceRow(nil), rows...)
	badRows[6].AwaitingTool = false
	badOK, badOut := runTLCTraceValidation(t, tlaJar, badRows, 10, 3)
	if badOK {
		t.Fatalf("expected TLC to reject mutated trace, but it passed:\n%s", badOut)
	}
}
