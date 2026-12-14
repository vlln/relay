package boundary_test

import (
	"context"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relay/internal/kernel"
	"relay/internal/profile"
	"relay/internal/provider"
	"relay/internal/runtime"
	"relay/internal/trace"
)

// Fuzz target 3: Fuzz arbitrary SSE byte streams across all 3 v3 provider protocols
// (anthropic, openai_chat, openai_responses) using a single reused httptest.Server for high throughput.
func FuzzProviderSSEAndToolJSON(f *testing.F) {
	f.Add(uint8(0), []byte("data: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\"}}\n\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"c1\",\"name\":\"t\"}}\n\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"a\\\":1}\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n"))
	f.Add(uint8(1), []byte("data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":99999999,\"id\":\"c1\",\"function\":{\"name\":\"t\",\"arguments\":\"{broken\"}}]}}]}\n\ndata: [DONE]\n\n"))
	f.Add(uint8(2), []byte("data: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"function_call\",\"id\":\"f1\",\"call_id\":\"c1\",\"name\":\"t\"}}\n\ndata: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"f1\",\"delta\":\"{\\\"x\\\":1}\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"status\":\"completed\"}}\n\n"))
	f.Add(uint8(1), []byte("data: {not json\xff\xfe}\n\n"))

	var payload atomic.Value
	payload.Store([]byte{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		b := payload.Load().([]byte)
		_, _ = w.Write(b)
	}))
	f.Cleanup(srv.Close)

	protos := []string{profile.ProtocolAnthropic, profile.ProtocolOpenAIChat, profile.ProtocolOpenAIResponses}
	clients := make([]*provider.Client, len(protos))
	for i, proto := range protos {
		prof := &profile.EffectiveProfile{
			Manifest: profile.Manifest{
				Version: 3,
				Name:    "fuzz",
				Provider: profile.ProviderConfig{
					Protocol: proto,
					BaseURL:  srv.URL,
					Model:    "fuzz-model",
				},
				Options: profile.Options{MaxTokens: 64, TimeoutMs: 2000},
			},
		}
		clients[i] = provider.NewClient(prof)
	}

	req := trace.ModelRequest{
		Model:    "fuzz-model",
		Messages: []trace.ModelMessage{{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "hi"}}}},
		Options:  profile.Options{MaxTokens: 64, TimeoutMs: 2000},
	}

	f.Fuzz(func(t *testing.T, protoSel uint8, rawSSE []byte) {
		payload.Store(rawSSE)
		cli := clients[int(protoSel)%len(clients)]
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		res, err := cli.Stream(ctx, req, func(provider.Delta) {})
		if err == nil {
			for _, b := range res.Content {
				if b.Type == trace.BlockToolUse && b.Input == nil {
					t.Fatalf("provider returned tool_use with nil Input: %#v", b)
				}
			}
		}
	})
}

// Fuzz target 4: Fuzz v3 manifest.json & system.md loading + deterministic fingerprint computation.
func FuzzManifestLoadStrict(f *testing.F) {
	f.Add([]byte(`{"version":3,"name":"a","provider":{"protocol":"anthropic","base_url":"http://x","model":"m"}}`), []byte("sys"))
	f.Add([]byte(`{"version":2,"name":"old","provider":{"protocol":"anthropic","base_url":"http://x","model":"m"}}`), []byte(""))
	f.Add([]byte(`{"version":3,"name":"a","unknown_field":1,"provider":{"protocol":"openai_chat","base_url":"http://x","model":"m"}}`), []byte(""))
	f.Add([]byte(`{broken`), []byte("\xff\xfe"))

	f.Fuzz(func(t *testing.T, manifestRaw []byte, sysRaw []byte) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), manifestRaw, 0o644); err != nil {
			t.Fatal(err)
		}
		if len(sysRaw) > 0 {
			if err := os.WriteFile(filepath.Join(dir, "system.md"), sysRaw, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		p1, err1 := profile.Load(dir)
		p2, err2 := profile.Load(dir)
		if (err1 == nil) != (err2 == nil) {
			t.Fatalf("non-deterministic profile.Load error: %v vs %v", err1, err2)
		}
		if err1 == nil {
			if p1.Manifest.Version != 3 {
				t.Fatalf("accepted non-v3 manifest version %d", p1.Manifest.Version)
			}
			if p1.Fingerprint != p2.Fingerprint {
				t.Fatalf("non-deterministic fingerprint: %s vs %s", p1.Fingerprint, p2.Fingerprint)
			}
		}
	})
}

// Systematic Fault-Injection Matrix on Relay v3:
// 1. Storage write failure (unwritable events.jsonl) -> clean error, never stuck Running.
// 2. Random HTTP/SSE fault storm (429/500/TCP-RST/truncated tool JSON/garbage SSE) -> zero trace corruption & full recovery.
// 3. Layer 1 resident-jsonl chaos storm (crash/garbage/stale call_id/timeout/healthy) -> zero desync & auto-restart.
func TestSystematicFaultInjectionMatrix(t *testing.T) {
	t.Run("HTTPAndSSEFaultStorm", func(t *testing.T) {
		rng := rand.New(rand.NewSource(42))
		var round atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := int(round.Load())
			if n%2 == 0 {
				// Fault round: deterministic variety of real-world upstream failures.
				switch (n / 2) % 6 {
				case 0:
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(`{"error":"rate_limited"}`))
				case 1:
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`internal server error`))
				case 2:
					// Mid-stream TCP hijack/reset
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("data: {\"id\":\"x\",\"choices\":[{\"delta\":{\"content\":\"half"))
					if hj, ok := w.(http.Hijacker); ok {
						if conn, _, err := hj.Hijack(); err == nil {
							_ = conn.Close()
						}
					}
				case 3:
					// Truncated tool_call JSON (must fail closed)
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, `data: {"id":"c","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"t1","type":"function","function":{"name":"bash","arguments":"{\"cmd\":\"echo"}}]},"finish_reason":"length"}]}`+"\n\n")
					fmt.Fprint(w, "data: [DONE]\n\n")
				case 4:
					// Corrupted SSE JSON
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {corrupt_json\n\n")
				case 5:
					// Premature EOF without [DONE]
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, `data: {"id":"c","choices":[{"index":0,"delta":{"content":"partial"}}]}`+"\n\n")
				}
				return
			}
			// Healthy recovery round
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, `data: {"id":"ok-%d","choices":[{"index":0,"delta":{"role":"assistant","content":"HEALTHY_%d"},"finish_reason":"stop"}]}`+"\n\n", n, n)
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		prof := makeProfile(t, srv.URL, nil)
		prof.Manifest.Provider.Protocol = profile.ProtocolOpenAIChat
		log, err := trace.OpenOrCreate(filepath.Join(t.TempDir(), "events.jsonl"), "fault-storm", prof.Fingerprint)
		if err != nil {
			t.Fatal(err)
		}
		defer log.Close()

		doneCh := make(chan map[string]any, 4)
		k := kernel.New(prof, log, provider.NewClient(prof), funcSink(func(ev map[string]any) {
			if ev["type"] == "turn_end" {
				doneCh <- ev
			}
		}))
		defer k.Close()

		for i := 0; i < 24; i++ {
			round.Store(int32(i))
			if i%2 == 0 {
				if _, err := k.Append(trace.Entry{
					Type:    trace.TypeObservation,
					Source:  trace.SourceUser,
					Content: []trace.Block{{Type: trace.BlockText, Text: fmt.Sprintf("turn-%d-%d", i, rng.Intn(100))}},
				}); err != nil {
					t.Fatal(err)
				}
			}
			k.Run()
			var ev map[string]any
			select {
			case ev = <-doneCh:
			case <-time.After(5 * time.Second):
				t.Fatalf("round %d timed out", i)
			}
			wantStatus := "completed"
			if i%2 == 0 {
				wantStatus = "error"
			}
			if ev["status"] != wantStatus {
				t.Fatalf("round %d: want status=%s, got %#v", i, wantStatus, ev)
			}
			// Verify projection remains valid after every single fault and recovery.
			req := trace.Project(prof, log.ActivePath())
			if len(req.Messages) == 0 {
				t.Fatalf("round %d: empty projection", i)
			}
		}
	})

	t.Run("ResidentToolChaosStorm", func(t *testing.T) {
		toolScript := filepath.Join(t.TempDir(), "chaos_tool.py")
		script := `#!/usr/bin/env python3
import json, os, signal, sys, time
for line in sys.stdin:
    msg = json.loads(line)
    if msg.get("type") == "cancel":
        continue
    cid = msg["call_id"]
    mode = (msg.get("input") or {}).get("mode")
    if mode == "crash":
        os._exit(1)
    elif mode == "garbage":
        sys.stdout.write("GARBAGE_NO_JSON\n")
        sys.stdout.write(json.dumps({"call_id": cid, "content": "SHOULD_NOT_LEAK", "is_error": False}) + "\n")
        sys.stdout.flush()
    elif mode == "stale":
        sys.stdout.write(json.dumps({"call_id": "old_wrong_id", "content": "WRONG", "is_error": False}) + "\n")
        sys.stdout.write(json.dumps({"call_id": cid, "content": "OK:" + cid, "is_error": False}) + "\n")
        sys.stdout.flush()
    elif mode == "timeout":
        time.sleep(5)
    else:
        sys.stdout.write(json.dumps({"call_id": cid, "content": "OK:" + cid, "is_error": False}) + "\n")
        sys.stdout.flush()
`
		if err := os.WriteFile(toolScript, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		reg := runtime.NewRegistry()
		defer reg.Close()
		reg.RegisterExternal("", runtime.ExternalToolConfig{
			Name:          "chaos_rt",
			Command:       "python3",
			Args:          []string{toolScript},
			TimeoutMs:     180,
			CancelGraceMs: 60,
			Tools:         []string{"chaos"},
		})

		modes := []string{"crash", "ok", "garbage", "ok", "stale", "timeout", "ok", "crash", "garbage", "ok"}
		for i, m := range modes {
			cid := fmt.Sprintf("call_%d", i)
			res, aborted := reg.Execute(context.Background(), []trace.Block{{
				Type: trace.BlockToolUse, ID: cid, Name: "chaos", Input: map[string]any{"mode": m},
			}}, nil, nil)
			if aborted {
				t.Fatalf("step %d (%s): unexpected aborted=true (parent ctx was not cancelled)", i, m)
			}
			if len(res) != 1 || res[0].ToolUseID != cid {
				t.Fatalf("step %d (%s): unexpected result %#v", i, m, res)
			}
			if m == "ok" || m == "stale" {
				if res[0].IsError || res[0].Content != "OK:"+cid {
					t.Fatalf("step %d (%s): desync! want OK:%s, got %#v", i, m, cid, res[0])
				}
			} else {
				if !res[0].IsError {
					t.Fatalf("step %d (%s): expected error result, got %#v", i, m, res[0])
				}
			}
		}
	})

	t.Run("StorageReadOnlyFailure", func(t *testing.T) {
		dir := t.TempDir()
		eventsPath := filepath.Join(dir, "events.jsonl")
		prof := makeProfile(t, "http://127.0.0.1:1", nil)
		log, err := trace.OpenOrCreate(eventsPath, "ro-sess", prof.Fingerprint)
		if err != nil {
			t.Fatal(err)
		}
		defer log.Close()
		recordsDir := filepath.Join(dir, "records")
		if err := os.Chmod(recordsDir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(recordsDir, 0o755) })

		k := kernel.New(prof, log, provider.NewClient(prof), funcSink(func(map[string]any) {}))
		_, err = k.Append(trace.Entry{
			Type:    trace.TypeObservation,
			Source:  trace.SourceUser,
			Content: []trace.Block{{Type: trace.BlockText, Text: "should fail cleanly"}},
		})
		if err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("expected permission denied storage error, got %v", err)
		}
	})
}
