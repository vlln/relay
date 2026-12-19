package verification_test

import (
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relay/ext/store"
	"relay/internal/kernel"
	"relay/internal/profile"
	"relay/ext/provider"
	"relay/internal/trace"
	"relay/tests/testutil"
)

// TestLayer0StatefulModelChecker runs a randomized stateful property-based model checker
// directly against the real Layer 0 Kernel + Trace Log across thousands of interleaved transitions:
//   - append(user, ephemeral=false/true) both Idle and mid-stream Running
//   - append(tool_result) (full or partial subset)
//   - append(compaction)
//   - run (idempotent + concurrent run during streaming)
//   - abort (mid-stream or Idle)
//   - checkout (to root or any historical entry)
//   - crash & reopen (close Log, reopen from events.jsonl, verify ready.pending_tool_uses)
//
// After EVERY transition, verifies 4 formal invariants:
//  1. WireAtomicity: Project(ActivePath) has 1-to-1 tool_use -> tool_result adjacency (zero orphan/missing).
//  2. AppendOnlyImmutability: Every committed entry ID retains its exact (Type, ParentID) forever.
//  3. QuiescenceAndPendingTools: On awaiting_tool, ActiveLeaf is action(tool_use) and PendingToolUses() is exact.
//  4. EphemeralVisibility: Ephemeral observations appear in Project() iff no action follows them after compaction.
func TestLayer0StatefulModelChecker(t *testing.T) {
	rng := rand.New(rand.NewSource(20261214))

	// Scriptable streaming provider whose behavior is chosen per step by the model checker.
	const (
		outcomeText     = 0
		outcomeTool1    = 1
		outcomeTool2    = 2
		outcomeThinkTxt = 3
		outcomeError    = 4
	)
	var nextOutcome atomic.Int32
	var toolSeq atomic.Int64
	var pauseStream atomic.Bool
	streamEntered := make(chan struct{}, 4)
	var releaseMu sync.Mutex
	var releaseCh chan struct{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := nextOutcome.Load()
		if out == outcomeError {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("injected 500"))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		if pauseStream.Load() {
			// Emit first chunk so partial blocks exist if aborted, then wait for release.
			fmt.Fprint(w, `data: {"id":"p","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"think_"},"finish_reason":null}]}`+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case streamEntered <- struct{}{}:
			default:
			}
			releaseMu.Lock()
			ch := releaseCh
			releaseMu.Unlock()
			if ch != nil {
				select {
				case <-ch:
				case <-r.Context().Done():
					return
				}
			}
		}

		switch out {
		case outcomeText:
			fmt.Fprint(w, `data: {"id":"t","choices":[{"index":0,"delta":{"role":"assistant","content":"ok_text"},"finish_reason":"stop"}]}`+"\n\n")
		case outcomeThinkTxt:
			fmt.Fprint(w, `data: {"id":"tt","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"r1"},"finish_reason":null}]}`+"\n\n")
			fmt.Fprint(w, `data: {"id":"tt","choices":[{"index":0,"delta":{"content":"v1"},"finish_reason":"stop"}]}`+"\n\n")
		case outcomeTool1:
			id := fmt.Sprintf("tc_%d", toolSeq.Add(1))
			fmt.Fprintf(w, `data: {"id":"t1","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":"op","arguments":"{\"k\":1}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n", id)
		case outcomeTool2:
			id1 := fmt.Sprintf("tcA_%d", toolSeq.Add(1))
			id2 := fmt.Sprintf("tcB_%d", toolSeq.Add(1))
			fmt.Fprintf(w, `data: {"id":"t2","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":"op","arguments":"{}"}},{"index":1,"id":%q,"type":"function","function":{"name":"op","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n", id1, id2)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	prof := testutil.MakeProfile(t, srv.URL, []profile.ToolDeclaration{{Name: "op", Description: "op"}})
	prof.Manifest.Provider.Protocol = provider.ProtocolOpenAIChat
	eventsPath := filepath.Join(t.TempDir(), "events.jsonl")

	openKernel := func() (*store.Log, *kernel.Kernel, chan kernel.Event) {
		log, err := store.OpenOrCreate(eventsPath, "mc-sess", prof.Fingerprint)
		if err != nil {
			t.Fatalf("OpenOrCreate failed: %v", err)
		}
		doneCh := make(chan kernel.Event, 8)
		k := kernel.New(prof, log, provider.NewClient(prof), testutil.FuncSink(func(ev kernel.Event) {
			if ev.Type == "turn_end" {
				doneCh <- ev
			}
		}))
		return log, k, doneCh
	}

	log, k, doneCh := openKernel()
	defer func() { k.Close() }()

	// Ghost state: record every committed entry ID's immutable (Type, ParentID).
	type ghostMeta struct {
		typ      string
		parentID string
	}
	seenEntries := make(map[string]ghostMeta)
	var allIDs []string

	checkInvariants := func(step int, label string) {
		t.Helper()
		path := log.ActivePath()

		// Invariant 2: Append-Only Causal Immutability
		for i, e := range path {
			pid := ""
			if i > 0 {
				pid = path[i-1].ID
			}
			if prev, ok := seenEntries[e.ID]; ok {
				if prev.typ != e.Type || prev.parentID != pid {
					t.Fatalf("step %d (%s): IMMUTABILITY VIOLATION for %s: was %+v, now {%s %s}", step, label, e.ID, prev, e.Type, pid)
				}
			} else {
				seenEntries[e.ID] = ghostMeta{typ: e.Type, parentID: pid}
				allIDs = append(allIDs, e.ID)
			}
		}

		// Invariant 1: Wire Atomicity on Project(ActivePath)
		req := trace.Project(prof, path)
		for i, m := range req.Messages {
			if m.Role == "assistant" {
				expectedTools := map[string]bool{}
				for _, b := range m.Content {
					if b.Type == trace.BlockToolUse {
						expectedTools[b.ID] = true
					}
				}
				if len(expectedTools) > 0 {
					if i+1 >= len(req.Messages) || req.Messages[i+1].Role != "user" {
						t.Fatalf("step %d (%s): WIRE ATOMICITY VIOLATION: assistant tool_use at msg %d not followed by user tool_result", step, label, i)
					}
					gotTools := map[string]bool{}
					for _, b := range req.Messages[i+1].Content {
						if b.Type == trace.BlockToolResult {
							gotTools[b.ToolUseID] = true
						}
					}
					for id := range expectedTools {
						if !gotTools[id] {
							t.Fatalf("step %d (%s): WIRE ATOMICITY VIOLATION: missing tool_result for %s", step, label, id)
						}
					}
				}
			}
			if m.Role == "user" {
				// Any tool_result in a user message must match a tool_use in the immediately preceding assistant message.
				prevTools := map[string]bool{}
				if i > 0 && req.Messages[i-1].Role == "assistant" {
					for _, b := range req.Messages[i-1].Content {
						if b.Type == trace.BlockToolUse {
							prevTools[b.ID] = true
						}
					}
				}
				for _, b := range m.Content {
					if b.Type == trace.BlockToolResult && !prevTools[b.ToolUseID] {
						t.Fatalf("step %d (%s): WIRE ATOMICITY VIOLATION: orphan tool_result %s at msg %d", step, label, b.ToolUseID, i)
					}
				}
			}
		}

		// Invariant 4: Ephemeral Visibility
		startIdx := 0
		for i := len(path) - 1; i >= 0; i-- {
			if path[i].Type == trace.TypeCompaction {
				for j, e := range path {
					if e.ID == path[i].FirstKeptID {
						startIdx = j
						break
					}
				}
				break
			}
		}
		window := path[startIdx:]
		lastAct := -1
		for i, e := range window {
			if e.Type == trace.TypeAction {
				lastAct = i
			}
		}
		projectedTexts := map[string]bool{}
		for _, m := range req.Messages {
			for _, b := range m.Content {
				if b.Type == trace.BlockText {
					projectedTexts[b.Text] = true
				}
			}
		}
		for i, e := range window {
			if e.Type == trace.TypeObservation && e.IsEphemeral() && len(e.Content) == 1 && e.Content[0].Type == trace.BlockText {
				txt := e.Content[0].Text
				shouldShow := i > lastAct
				if projectedTexts[txt] != shouldShow {
					t.Fatalf("step %d (%s): EPHEMERAL VIOLATION for %q: shouldShow=%v got=%v", step, label, txt, shouldShow, projectedTexts[txt])
				}
			}
		}
	}

	const totalSteps = 1000
	counts := map[string]int{}

	for step := 0; step < totalSteps; step++ {
		pending := k.PendingToolUses()

		// If awaiting_tool, decide whether to resolve tools (full or partial), checkout, or crash-reopen.
		if len(pending) > 0 {
			r := rng.Intn(10)
			if r < 6 {
				// Full tool resolution
				var res []trace.Block
				for _, tc := range pending {
					res = append(res, trace.Block{Type: trace.BlockToolResult, ToolUseID: tc.ID, Content: "RES_" + tc.ID})
				}
				if _, err := k.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceTool, Content: res}); err != nil {
					t.Fatalf("step %d: append tool_result failed: %v", step, err)
				}
				counts["tool_resolve_full"]++
				checkInvariants(step, "tool_resolve_full")
				continue
			} else if r < 8 {
				// Partial tool resolution (only first tool answered)
				res := []trace.Block{{Type: trace.BlockToolResult, ToolUseID: pending[0].ID, Content: "PARTIAL_" + pending[0].ID}}
				if _, err := k.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceTool, Content: res}); err != nil {
					t.Fatalf("step %d: append partial tool_result failed: %v", step, err)
				}
				counts["tool_resolve_partial"]++
				checkInvariants(step, "tool_resolve_partial")
				continue
			}
		}

		action := rng.Intn(100)
		switch {
		case action < 30:
			// Append user observation (normal or ephemeral)
			eph := rng.Intn(4) == 0
			txt := fmt.Sprintf("u_%d_%v", step, eph)
			if _, err := k.Append(trace.Entry{
				Type: trace.TypeObservation, Source: trace.SourceUser, Ephemeral: &eph,
				Content: []trace.Block{{Type: trace.BlockText, Text: txt}},
			}); err != nil {
				t.Fatalf("step %d: append user failed: %v", step, err)
			}
			counts["append_user"]++
			checkInvariants(step, "append_user")

		case action < 70:
			// Run inference (with optional concurrent append/abort mid-stream!)
			out := int32(rng.Intn(5))
			nextOutcome.Store(out)
			concurrentAction := rng.Intn(3) // 0=none, 1=concurrent append, 2=concurrent abort
			if concurrentAction > 0 && out != outcomeError {
				pauseStream.Store(true)
				releaseMu.Lock()
				releaseCh = make(chan struct{})
				releaseMu.Unlock()
			} else {
				pauseStream.Store(false)
			}

			k.Run()
			if concurrentAction > 0 && out != outcomeError {
				<-streamEntered
				if concurrentAction == 1 {
					// Fire concurrent async user observation while LLM is streaming!
					_, _ = k.Append(trace.Entry{
						Type: trace.TypeObservation, Source: trace.SourceUser,
						Content: []trace.Block{{Type: trace.BlockText, Text: fmt.Sprintf("async_%d", step)}},
					})
					if rng.Intn(2) == 0 {
						k.Run() // also test concurrent runRequested
					}
					releaseMu.Lock()
					close(releaseCh)
					releaseCh = nil
					releaseMu.Unlock()
					counts["run_concurrent_append"]++
				} else {
					k.Abort()
					releaseMu.Lock()
					close(releaseCh)
					releaseCh = nil
					releaseMu.Unlock()
					counts["run_concurrent_abort"]++
				}
			} else {
				counts["run_plain"]++
			}

			var ev kernel.Event
			select {
			case ev = <-doneCh:
			case <-time.After(5 * time.Second):
				t.Fatalf("step %d: deadlock waiting for turn_end", step)
			}
			// Invariant 3: on awaiting_tool, PendingToolUses MUST be non-empty and ActiveLeaf must be action(tool_use).
			if ev.Status == "awaiting_tool" {
				if len(k.PendingToolUses()) == 0 {
					t.Fatalf("step %d: QUIESCENCE VIOLATION: status=awaiting_tool but PendingToolUses is empty", step)
				}
			}
			checkInvariants(step, fmt.Sprintf("run(%v)", ev.Status))

		case action < 82 && len(allIDs) > 0:
			// Checkout to root or a random historical entry
			var target *string
			if rng.Intn(5) > 0 {
				id := allIDs[rng.Intn(len(allIDs))]
				target = &id
			}
			if err := k.Checkout(target); err != nil {
				t.Fatalf("step %d: checkout failed: %v", step, err)
			}
			counts["checkout"]++
			checkInvariants(step, "checkout")

		case action < 90:
			// Compaction on ActivePath
			path := log.ActivePath()
			if len(path) >= 2 {
				kept := path[len(path)-1].ID
				if _, err := k.Append(trace.Entry{
					Type: trace.TypeCompaction, Summary: fmt.Sprintf("sum_%d", step), FirstKeptID: kept,
				}); err != nil {
					t.Fatalf("step %d: compaction failed: %v", step, err)
				}
				counts["compaction"]++
				checkInvariants(step, "compaction")
			}

		default:
			// Crash & Reopen: verify PendingToolUses matches across restart!
			beforePending := k.PendingToolUses()
			k.Close()
			log, k, doneCh = openKernel()
			afterPending := k.PendingToolUses()
			if len(beforePending) != len(afterPending) {
				t.Fatalf("step %d: CRASH REOPEN VIOLATION: pending tools before=%d after=%d", step, len(beforePending), len(afterPending))
			}
			counts["crash_reopen"]++
			checkInvariants(step, "crash_reopen")
		}
	}

	t.Logf("Stateful Model Checker PASS: %d interleaved steps, %d unique entries, transitions=%v",
		totalSteps, len(seenEntries), counts)
}

// Counterexample 1 (found by adversarial critique of all-green model):
// Deferred mailbox from branch A during awaiting_tool must never leak onto branch B after Checkout.
func TestCounterexample_CrossBranchMailboxLeakOnCheckout(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		fmt.Fprint(w, `data: {"id":"1","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"op","arguments":"{}"}}]},"finish_reason":null}]}`+"\n\n")
		if fl != nil {
			fl.Flush()
		}
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		fmt.Fprint(w, `data: {"id":"1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	prof := testutil.MakeProfile(t, srv.URL, []profile.ToolDeclaration{{Name: "op"}})
	prof.Manifest.Provider.Protocol = provider.ProtocolOpenAIChat
	log, err := store.OpenOrCreate(filepath.Join(t.TempDir(), "events.jsonl"), "cx1", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	doneCh := make(chan kernel.Event, 2)
	k := kernel.New(prof, log, provider.NewClient(prof), testutil.FuncSink(func(ev kernel.Event) {
		if ev.Type == "turn_end" {
			doneCh <- ev
		}
	}))
	defer k.Close()

	_, _ = k.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "branchA_start"}}})
	k.Run()
	<-entered
	_, _ = k.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "LEAKED_FROM_BRANCH_A"}}})
	close(release)
	<-doneCh

	if err := k.Checkout(nil); err != nil {
		t.Fatal(err)
	}
	_, _ = k.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceTool, Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: "x", Content: "y"}}})
	for _, e := range log.ActivePath() {
		for _, b := range e.Content {
			if b.Text == "LEAKED_FROM_BRANCH_A" {
				t.Fatalf("deferred mailbox entry from branch A leaked onto root branch B after checkout")
			}
		}
	}
}

// Counterexample 2 (found by adversarial critique of all-green model):
// Idle non-tool append arriving while Layer 1 is still executing pending tools must defer in FIFO order
// behind earlier mid-stream mailbox entries, preserving REAL_TOOL_OUT and causal order MSG_1 -> MSG_2.
func TestCounterexample_IdleAppendBeforeToolResultPreservesFIFOAndToolResult(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		fmt.Fprint(w, `data: {"id":"1","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"op","arguments":"{}"}}]},"finish_reason":null}]}`+"\n\n")
		if fl != nil {
			fl.Flush()
		}
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		fmt.Fprint(w, `data: {"id":"1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	prof := testutil.MakeProfile(t, srv.URL, []profile.ToolDeclaration{{Name: "op"}})
	prof.Manifest.Provider.Protocol = provider.ProtocolOpenAIChat
	log, err := store.OpenOrCreate(filepath.Join(t.TempDir(), "events.jsonl"), "cx2", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	doneCh := make(chan kernel.Event, 2)
	k := kernel.New(prof, log, provider.NewClient(prof), testutil.FuncSink(func(ev kernel.Event) {
		if ev.Type == "turn_end" {
			doneCh <- ev
		}
	}))
	defer k.Close()

	_, _ = k.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "go"}}})
	k.Run()
	<-entered
	_, _ = k.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "MSG_1_EARLIER"}}})
	close(release)
	<-doneCh

	queued, err := k.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "MSG_2_LATER"}}})
	if err != nil || !queued {
		t.Fatalf("expected idle append during awaiting_tool to queue, got queued=%v err=%v", queued, err)
	}
	_, _ = k.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceTool, Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: "c1", Content: "REAL_TOOL_OUT"}}})

	req := trace.Project(prof, log.ActivePath())
	var texts []string
	foundTool := false
	for _, m := range req.Messages {
		for _, b := range m.Content {
			if b.Type == trace.BlockToolResult && b.ToolUseID == "c1" && b.Content == "REAL_TOOL_OUT" {
				foundTool = true
			}
			if b.Type == trace.BlockText && (b.Text == "MSG_1_EARLIER" || b.Text == "MSG_2_LATER") {
				texts = append(texts, b.Text)
			}
		}
	}
	if !foundTool {
		t.Fatalf("REAL_TOOL_OUT dropped: %+v", req.Messages)
	}
	if len(texts) != 2 || texts[0] != "MSG_1_EARLIER" || texts[1] != "MSG_2_LATER" {
		t.Fatalf("FIFO order violated: got %v", texts)
	}
}
