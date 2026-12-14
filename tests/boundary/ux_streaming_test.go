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

// Probe 12: UX streaming primitives — tool_use argument deltas (all 3 protocols)
// and ephemeral tool_delta progress streaming during tool execution (zero trace pollution).
func TestUXStreamingToolArgsAndToolDelta(t *testing.T) {
	protocols := []struct {
		name      string
		protocol  string
		writeCall func(w http.ResponseWriter)
		writeDone func(w http.ResponseWriter)
	}{
		{
			name:     "openai_chat",
			protocol: profile.ProtocolOpenAIChat,
			writeCall: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, `data: {"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_ux","type":"function","function":{"name":"prog_tool","arguments":"{\"step\":"}}]},"finish_reason":null}]}`+"\n\n")
				fmt.Fprint(w, `data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"3}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			},
			writeDone: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, `data: {"id":"c2","choices":[{"index":0,"delta":{"role":"assistant","content":"all done"},"finish_reason":"stop"}]}`+"\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			},
		},
		{
			name:     "openai_responses",
			protocol: profile.ProtocolOpenAIResponses,
			writeCall: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, `data: {"type":"response.output_item.added","item":{"type":"function_call","id":"fc_1","call_id":"call_ux","name":"prog_tool","arguments":""}}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"step\":"}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"3}"}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"r1","status":"completed"}}`+"\n\n")
			},
			writeDone: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, `data: {"type":"response.output_text.delta","delta":"all done"}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"r2","status":"completed"}}`+"\n\n")
			},
		},
		{
			name:     "anthropic",
			protocol: profile.ProtocolAnthropic,
			writeCall: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, `data: {"type":"message_start","message":{"id":"m1"}}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_ux","name":"prog_tool"}}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"step\":"}}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"3}"}}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"message_delta","delta":{"stop_reason":"tool_use"}}`+"\n\n")
				fmt.Fprint(w, `data: {"type":"message_stop"}`+"\n\n")
			},
			writeDone: func(w http.ResponseWriter) {
				writeSSEText(w, "all done")
			},
		},
	}

	for _, tc := range protocols {
		t.Run(tc.name, func(t *testing.T) {
			toolScript := filepath.Join(t.TempDir(), "prog_tool.sh")
			scriptBody := `#!/bin/sh
while IFS= read -r line; do
  printf '{"type":"progress","call_id":"call_ux","chunk":"step 1\\n"}\n'
  printf '{"type":"progress","call_id":"call_ux","chunk":"step 2\\n"}\n'
  printf '{"call_id":"call_ux","content":"step 1\\nstep 2\\n","is_error":false}\n'
done
`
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
					tc.writeCall(w)
					return
				}
				tc.writeDone(w)
			}))
			defer srv.Close()

			prof := makeProfile(t, srv.URL, []profile.ToolRuntimeConfig{
				{
					Name:    "prog_rt",
					Command: toolScript,
					Declarations: []profile.ToolDeclaration{
						{Name: "prog_tool", Description: "Streaming progress tool"},
					},
				},
			})
			prof.Manifest.Provider.Protocol = tc.protocol

			eventsPath := filepath.Join(t.TempDir(), "events.jsonl")
			log, err := trace.OpenOrCreate(eventsPath, "ux-sess", prof.Fingerprint)
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()

			var evMu sync.Mutex
			var allEvents []map[string]any
			doneCh := make(chan map[string]any, 1)
			recSink := funcSink(func(ev map[string]any) {
				evMu.Lock()
				allEvents = append(allEvents, ev)
				evMu.Unlock()
				if ev["type"] == "turn_end" {
					select {
					case doneCh <- ev:
					default:
					}
				}
			})

			k := kernel.New(prof, log, tool.NewManager(prof), provider.NewClient(prof), recSink)
			defer k.Close()

			if _, err := k.Append(trace.Entry{
				Type:    trace.TypeObservation,
				Source:  trace.SourceUser,
				Content: []trace.Block{{Type: trace.BlockText, Text: "run progress tool"}},
			}); err != nil {
				t.Fatal(err)
			}
			k.Run()

			select {
			case ev := <-doneCh:
				if ev["status"] != "completed" {
					t.Fatalf("expected completed, got %#v", ev)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for turn_end")
			}

			var toolArgBuf strings.Builder
			var toolDeltaBuf strings.Builder
			sawToolName := false
			for _, ev := range allEvents {
				switch ev["type"] {
				case "delta":
					if ev["block_type"] == trace.BlockToolUse {
						if ev["tool_name"] == "prog_tool" && ev["tool_use_id"] == "call_ux" {
							sawToolName = true
						}
						if txt, ok := ev["text"].(string); ok {
							toolArgBuf.WriteString(txt)
						}
					}
				case "tool_delta":
					if ev["tool_use_id"] == "call_ux" && ev["name"] == "prog_tool" {
						if ch, ok := ev["chunk"].(string); ok {
							toolDeltaBuf.WriteString(ch)
						}
					}
				}
			}

			if !sawToolName || toolArgBuf.String() != `{"step":3}` {
				t.Fatalf("expected streamed tool_use delta for prog_tool with args {\"step\":3}, sawToolName=%v args=%q", sawToolName, toolArgBuf.String())
			}
			if toolDeltaBuf.String() != "step 1\nstep 2\n" {
				t.Fatalf("expected streamed tool_delta chunks 'step 1\\nstep 2\\n', got %q", toolDeltaBuf.String())
			}

			// Verify zero trace pollution: events.jsonl must never contain tool_delta.
			rawTrace, err := os.ReadFile(eventsPath)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(rawTrace), "tool_delta") {
				t.Fatalf("ephemeral tool_delta leaked into persistent events.jsonl")
			}
		})
	}
}

type funcSink func(map[string]any)

func (f funcSink) Emit(ev map[string]any) { f(ev) }
