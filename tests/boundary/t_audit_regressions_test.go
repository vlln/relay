package boundary_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"relay/internal/kernel"
	"relay/internal/profile"
	"relay/internal/provider"
	"relay/internal/runtime"
	"relay/internal/trace"
)

// Regression 1 (P0 from T-shaped audit): Async user observation appended during LLM streaming
// must NOT be drained ahead of observation(source="tool") when turn_end yields awaiting_tool.
func TestAudit_AwaitingToolDefersMailboxPreservingToolResult(t *testing.T) {
	streamStarted := make(chan struct{}, 1)
	releaseStream := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, `data: {"type":"message_start","message":{"id":"m1"}}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"tc_1","name":"demo"}}`+"\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case streamStarted <- struct{}{}:
		default:
		}
		<-releaseStream
		fmt.Fprint(w, `data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"message_delta","delta":{"stop_reason":"tool_use"}}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"message_stop"}`+"\n\n")
	}))
	defer srv.Close()

	prof := makeProfile(t, srv.URL, []profile.ToolDeclaration{{Name: "demo", Description: "demo"}})
	log, err := trace.OpenOrCreate(filepath.Join(t.TempDir(), "events.jsonl"), "audit-mb", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	doneCh := make(chan map[string]any, 2)
	k := kernel.New(prof, log, provider.NewClient(prof), funcSink(func(ev map[string]any) {
		if ev["type"] == "turn_end" {
			doneCh <- ev
		}
	}))
	defer k.Close()

	_, _ = k.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "go"}}})
	k.Run()
	<-streamStarted

	// Enqueue async user observation while LLM is streaming a tool_use action.
	queued, err := k.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "URGENT_INTERJECTION"}}})
	if err != nil || !queued {
		t.Fatalf("expected queued=true, got queued=%v err=%v", queued, err)
	}
	close(releaseStream)

	ev := <-doneCh
	if ev["status"] != "awaiting_tool" {
		t.Fatalf("expected awaiting_tool, got %#v", ev)
	}
	// PendingToolUses must still see tc_1 (active leaf MUST be action(tool_use), not URGENT_INTERJECTION).
	pending := k.PendingToolUses()
	if len(pending) != 1 || pending[0].ID != "tc_1" {
		t.Fatalf("expected PendingToolUses=[tc_1], got %#v", pending)
	}

	// Host appends tool_result -> deferred URGENT_INTERJECTION must flush AFTER tool_result.
	_, err = k.Append(trace.Entry{
		Type:    trace.TypeObservation,
		Source:  trace.SourceTool,
		Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: "tc_1", Content: "REAL_TOOL_OUTPUT_42"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := trace.Project(prof, log.ActivePath())
	foundReal := false
	for _, m := range req.Messages {
		for _, b := range m.Content {
			if b.Type == trace.BlockToolResult && b.ToolUseID == "tc_1" && b.Content == "REAL_TOOL_OUTPUT_42" {
				foundReal = true
			}
		}
	}
	if !foundReal {
		t.Fatalf("real tool_result was dropped from projection: %#v", req.Messages)
	}
}

// Regression 2 (P0 from T-shaped audit): Partial tool_result recovery must preserve answered
// tool_result blocks and synthesize interrupted only for missing tool_use IDs.
func TestAudit_PartialToolResultPreservesAnswered(t *testing.T) {
	prof := makeProfile(t, "http://127.0.0.1:1", nil)
	path := []trace.Entry{
		{Type: trace.TypeObservation, ID: "e1", Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "run two"}}},
		{Type: trace.TypeAction, ID: "e2", Content: []trace.Block{
			{Type: trace.BlockToolUse, ID: "c1", Name: "t1", Input: map[string]any{}},
			{Type: trace.BlockToolUse, ID: "c2", Name: "t2", Input: map[string]any{}},
		}},
		{Type: trace.TypeObservation, ID: "e3", Source: trace.SourceTool, Content: []trace.Block{
			{Type: trace.BlockToolResult, ToolUseID: "c1", Content: "RESULT_C1"},
		}},
	}
	req := trace.Project(prof, path)
	results := map[string]string{}
	for _, m := range req.Messages {
		for _, b := range m.Content {
			if b.Type == trace.BlockToolResult {
				results[b.ToolUseID] = b.Content
			}
		}
	}
	if results["c1"] != "RESULT_C1" || results["c2"] != "interrupted" {
		t.Fatalf("expected c1=RESULT_C1 and c2=interrupted, got %#v", results)
	}
}

// Regression 3 (P0/P1 from T-shaped audit): Resident tool call_id mismatch, malformed JSON resync,
// and detached setsid grandchild stderr must not desync or hang Layer 1 runtime.
func TestAudit_ResidentProcessCallIDAndMalformedJSONAndSetsid(t *testing.T) {
	toolScript := filepath.Join(t.TempDir(), "tricky.py")
	body := `#!/usr/bin/env python3
import json, os, subprocess, sys
for line in sys.stdin:
    msg = json.loads(line)
    if msg.get("type") == "cancel":
        continue
    cid = msg["call_id"]
    mode = (msg.get("input") or {}).get("mode")
    if mode == "stale_then_real":
        sys.stdout.write(json.dumps({"call_id": "stale_old_id", "content": "STALE", "is_error": False}) + "\n")
        sys.stdout.write(json.dumps({"call_id": cid, "content": "REAL_" + cid, "is_error": False}) + "\n")
        sys.stdout.flush()
    elif mode == "malformed":
        sys.stdout.write("NOT_JSON_LOG_LINE\n")
        sys.stdout.write(json.dumps({"call_id": cid, "content": "LEFTOVER", "is_error": False}) + "\n")
        sys.stdout.flush()
    elif mode == "ok":
        sys.stdout.write(json.dumps({"call_id": cid, "content": "OK_" + cid, "is_error": False}) + "\n")
        sys.stdout.flush()
    elif mode == "setsid_hang":
        subprocess.Popen(["sleep", "3"], start_new_session=True)
        # ignore cancel and wait
        import time; time.sleep(3)
`
	if err := os.WriteFile(toolScript, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	reg := runtime.NewRegistry()
	defer reg.Close()
	reg.RegisterExternal("", runtime.ExternalToolConfig{
		Name:          "tricky",
		Command:       "python3",
		Args:          []string{toolScript},
		TimeoutMs:     250,
		CancelGraceMs: 100,
		Tools:         []string{"tricky"},
	})

	// 1. Stale call_id must be skipped, returning REAL_c1.
	r1, ab1 := reg.Execute(context.Background(), []trace.Block{{Type: trace.BlockToolUse, ID: "c1", Name: "tricky", Input: map[string]any{"mode": "stale_then_real"}}}, nil, nil)
	if ab1 || len(r1) != 1 || r1[0].Content != "REAL_c1" {
		t.Fatalf("stale call_id leaked: ab=%v res=%#v", ab1, r1)
	}

	// 2. Malformed JSON must kill & resync so next call gets OK_c3 (not LEFTOVER).
	r2, _ := reg.Execute(context.Background(), []trace.Block{{Type: trace.BlockToolUse, ID: "c2", Name: "tricky", Input: map[string]any{"mode": "malformed"}}}, nil, nil)
	if len(r2) != 1 || !r2[0].IsError {
		t.Fatalf("expected error on malformed JSON, got %#v", r2)
	}
	r3, ab3 := reg.Execute(context.Background(), []trace.Block{{Type: trace.BlockToolUse, ID: "c3", Name: "tricky", Input: map[string]any{"mode": "ok"}}}, nil, nil)
	if ab3 || len(r3) != 1 || r3[0].Content != "OK_c3" {
		t.Fatalf("stream desynced after malformed JSON: ab=%v res=%#v", ab3, r3)
	}

	// 3. Detached setsid grandchild must NOT block cleanupLocked() for 3s.
	t0 := time.Now()
	r4, ab4 := reg.Execute(context.Background(), []trace.Block{{Type: trace.BlockToolUse, ID: "c4", Name: "tricky", Input: map[string]any{"mode": "setsid_hang"}}}, nil, nil)
	dt := time.Since(t0)
	if ab4 || len(r4) != 1 || !r4[0].IsError {
		t.Fatalf("expected timeout error (not parent abort), got ab=%v res=%#v", ab4, r4)
	}
	if dt > 1500*time.Millisecond {
		t.Fatalf("setsid grandchild caused cleanupLocked() hang: took %v", dt)
	}
}

// Regression 4 (P1 from T-shaped audit): OpenAI reasoning + text abort must keep thinking and text separate.
func TestAudit_OpenAIReasoningAbortSeparatesBlocks(t *testing.T) {
	streamed := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, `data: {"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"SECRET_THOUGHT"},"finish_reason":null}]}`+"\n\n")
		fmt.Fprint(w, `data: {"id":"c1","choices":[{"index":0,"delta":{"content":"VISIBLE_ANSWER"},"finish_reason":null}]}`+"\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case streamed <- struct{}{}:
		default:
		}
		<-release
	}))
	defer srv.Close()
	defer close(release)

	prof := makeProfile(t, srv.URL, nil)
	prof.Manifest.Provider.Protocol = profile.ProtocolOpenAIChat
	log, err := trace.OpenOrCreate(filepath.Join(t.TempDir(), "events.jsonl"), "audit-oa", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	doneCh := make(chan map[string]any, 1)
	k := kernel.New(prof, log, provider.NewClient(prof), funcSink(func(ev map[string]any) {
		if ev["type"] == "turn_end" {
			doneCh <- ev
		}
	}))
	defer k.Close()

	_, _ = k.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "hi"}}})
	k.Run()
	<-streamed
	time.Sleep(30 * time.Millisecond)
	k.Abort()
	<-doneCh

	path := log.ActivePath()
	last := path[len(path)-1]
	if last.Type != trace.TypeAction || len(last.Content) != 2 {
		t.Fatalf("expected 2 separate blocks (thinking + text), got %#v", last.Content)
	}
	if last.Content[0].Type != trace.BlockThinking || last.Content[0].Text != "SECRET_THOUGHT" ||
		last.Content[1].Type != trace.BlockText || last.Content[1].Text != "VISIBLE_ANSWER" {
		t.Fatalf("unexpected aborted blocks: %#v", last.Content)
	}
}
