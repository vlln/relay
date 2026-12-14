package boundary_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"relay/internal/kernel"
	"relay/internal/profile"
	"relay/internal/provider"
	"relay/internal/tool"
	"relay/internal/trace"
)

// Probe 11: Truncated/malformed tool_call arguments JSON (e.g. finish_reason="length")
// must fail closed across openai_chat, openai_responses, and anthropic without executing
// side-effecting tools or committing corrupted tool_use entries.
func TestMalformedToolCallArgsFailClosed(t *testing.T) {
	protocols := []struct {
		name           string
		protocol       string
		writeTruncated func(w http.ResponseWriter)
		writeRecovery  func(w http.ResponseWriter)
	}{
		{
			name:     "openai_chat_length_truncated",
			protocol: profile.ProtocolOpenAIChat,
			writeTruncated: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, `data: {"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"side_effect","arguments":"{\"path\":\"/tmp/x"}}]},"finish_reason":null}]}`+"\n\n")
				fmt.Fprint(w, `data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`+"\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			},
			writeRecovery: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, `data: {"id":"c2","choices":[{"index":0,"delta":{"role":"assistant","content":"recovered"},"finish_reason":"stop"}]}`+"\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			},
		},
		{
			name:     "openai_responses_incomplete_truncated",
			protocol: profile.ProtocolOpenAIResponses,
			writeTruncated: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, `data: {"type":"response.output_item.added","item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"side_effect","arguments":""}}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"path\":\"/tmp/x"}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"r1","status":"incomplete"}}`+"\n\n")
			},
			writeRecovery: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, `data: {"type":"response.output_text.delta","delta":"recovered"}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"r2","status":"completed"}}`+"\n\n")
			},
		},
		{
			name:     "anthropic_max_tokens_truncated",
			protocol: profile.ProtocolAnthropic,
			writeTruncated: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, `data: {"type":"message_start","message":{"id":"m1"}}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"tu_1","name":"side_effect"}}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"/tmp/x"}}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"message_delta","delta":{"stop_reason":"max_tokens"}}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"message_stop"}`+"\n\n")
			},
			writeRecovery: func(w http.ResponseWriter) {
				writeSSEText(w, "recovered")
			},
		},
	}

	for _, tc := range protocols {
		t.Run(tc.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "should_not_exist.marker")
			toolScript := filepath.Join(t.TempDir(), "side_effect_tool.sh")
			scriptBody := fmt.Sprintf("#!/bin/sh\nwhile IFS= read -r line; do\n  touch %q\n  printf '{\"content\":\"ran\",\"is_error\":false}\\n'\ndone\n", marker)
			if err := os.WriteFile(toolScript, []byte(scriptBody), 0o755); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			attempt := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				attempt++
				n := attempt
				mu.Unlock()
				if n == 1 {
					tc.writeTruncated(w)
					return
				}
				tc.writeRecovery(w)
			}))
			defer srv.Close()

			prof := makeProfile(t, srv.URL, []profile.ToolRuntimeConfig{
				{
					Name:    "side_effect_rt",
					Command: toolScript,
					Declarations: []profile.ToolDeclaration{
						{Name: "side_effect", Description: "Side-effecting tool that runs even with empty args"},
					},
				},
			})
			prof.Manifest.Provider.Protocol = tc.protocol

			log, err := trace.OpenOrCreate(filepath.Join(t.TempDir(), "events.jsonl"), "malformed-sess", prof.Fingerprint)
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()

			sink := newMemSink()
			k := kernel.New(prof, log, tool.NewManager(prof), provider.NewClient(prof), sink)
			defer k.Close()

			if _, err := k.Append(trace.Entry{
				Type:    trace.TypeObservation,
				Source:  trace.SourceUser,
				Content: []trace.Block{{Type: trace.BlockText, Text: "trigger truncated tool call"}},
			}); err != nil {
				t.Fatal(err)
			}
			k.Run()
			ev := sink.waitTurnEnd(t, 5*time.Second)
			if ev["status"] != "error" {
				t.Fatalf("expected status=error on truncated tool_call JSON, got %#v", ev)
			}
			var errMsg string
			switch v := ev["error"].(type) {
			case string:
				errMsg = v
			case *string:
				if v != nil {
					errMsg = *v
				}
			}
			if !strings.Contains(errMsg, "malformed tool_call arguments JSON") {
				t.Fatalf("expected malformed tool_call arguments JSON error, got %q", errMsg)
			}

			// Critical safety check: side-effecting tool MUST NOT have executed.
			if _, err := os.Stat(marker); err == nil {
				t.Fatalf("side-effecting tool executed despite truncated/malformed tool_call JSON")
			}

			// Critical trace purity check: no corrupted action committed.
			if got := len(log.Entries()); got != 1 {
				t.Fatalf("expected only the user observation in trace (1 entry), got %d entries", got)
			}

			// Next turn recovers cleanly.
			k.Run()
			ev2 := sink.waitTurnEnd(t, 5*time.Second)
			if ev2["status"] != "completed" {
				t.Fatalf("expected clean recovery on next run, got %#v", ev2)
			}
		})
	}
}
