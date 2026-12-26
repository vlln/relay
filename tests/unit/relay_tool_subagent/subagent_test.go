package relay_tool_subagent_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"relay/ext/runtime"
	"relay/internal/trace"
	"relay/tests/testutil"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRelayToolSubagent(t *testing.T) {
	tmp := t.TempDir()
	relayBin := testutil.BuildRelay(t)
	subBin := testutil.BuildBinary(t, "ext/relay-tool-subagent")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "sub1",
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 4, "total_tokens": 14},
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "subagent-ok"}}},
		})
	}))
	defer srv.Close()

	profDir := testutil.WriteCLITestProfile(t, srv.URL)
	t.Setenv("RELAY_TOOL_SUBAGENT", subBin)

	reg := runtime.NewRegistry()
	reg.RegisterDefaultSubagent(15*time.Second, profDir, tmp, relayBin)
	defer reg.Close()

	res, aborted := reg.Execute(context.Background(), []trace.Block{{
		Type:  trace.BlockToolUse,
		ID:    "s1",
		Name:  "subagent",
		Input: map[string]any{"prompt": "do child work"},
	}}, nil, nil)
	if aborted || len(res) != 1 || res[0].IsError || !strings.Contains(res[0].Content, "subagent-ok") {
		t.Fatalf("subagent failed: aborted=%v res=%#v", aborted, res)
	}

	// Verify recursion guard at RELAY_SUBAGENT_DEPTH=2
	t.Setenv("RELAY_SUBAGENT_DEPTH", "2")
	reg2 := runtime.NewRegistry()
	reg2.RegisterDefaultSubagent(5*time.Second, profDir, tmp, relayBin)
	defer reg2.Close()

	res2, _ := reg2.Execute(context.Background(), []trace.Block{{
		Type:  trace.BlockToolUse,
		ID:    "s2",
		Name:  "subagent",
		Input: map[string]any{"prompt": "too deep"},
	}}, nil, nil)
	if len(res2) != 1 || !res2[0].IsError || !strings.Contains(res2[0].Content, "recursion limit") {
		t.Fatalf("expected recursion limit error, got %#v", res2)
	}
}

func TestRelayToolSubagentStreamingProgressDaemonAndOverrides(t *testing.T) {
	testutil.SkipIfWindowsNoShell(t, "fake relay script uses #!/bin/sh")
	tmp := t.TempDir()
	subBin := testutil.BuildBinary(t, "ext/relay-tool-subagent")
	t.Setenv("RELAY_TOOL_SUBAGENT", subBin)

	// Fake relay binary that streams two chunks with a short pause and prints its argv.
	fakeRelay := filepath.Join(tmp, "fake-relay.sh")
	script := "#!/bin/sh\nprintf 'chunk1:'\nsleep 0.05\nprintf '%s\\n' \"$*\"\n"
	if err := os.WriteFile(fakeRelay, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	reg := runtime.NewRegistry()
	reg.SetDaemonSocket("/tmp/test-relay-daemon.sock")
	reg.RegisterDefaultSubagent(10*time.Second, "/tmp/default-prof", tmp, fakeRelay)
	defer reg.Close()

	var mu sync.Mutex
	var chunks []string
	res, aborted := reg.Execute(context.Background(), []trace.Block{{
		Type: trace.BlockToolUse,
		ID:   "sub-stream-1",
		Name: "subagent",
		Input: map[string]any{
			"prompt":   "analyze logs",
			"model":    "deepseek/deepseek-chat",
			"thinking": "low",
		},
	}}, nil, func(_, _, chunk string) {
		mu.Lock()
		chunks = append(chunks, chunk)
		mu.Unlock()
	})
	if aborted || len(res) != 1 || res[0].IsError {
		t.Fatalf("subagent failed: aborted=%v res=%#v", aborted, res)
	}
	out := res[0].Content
	for _, want := range []string{"--daemon /tmp/test-relay-daemon.sock", "--model deepseek/deepseek-chat", "--thinking low", "-p analyze logs"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected argv to contain %q, got %q", want, out)
		}
	}
	if strings.Contains(out, "--profile") {
		t.Fatalf("expected model/thinking override to omit --profile, got %q", out)
	}
	mu.Lock()
	gotProgress := strings.Join(chunks, "")
	mu.Unlock()
	if !strings.Contains(gotProgress, "chunk1:") {
		t.Fatalf("expected streaming onProgress chunks, got %q", gotProgress)
	}

	// Invalid thinking level must fail closed before spawning child.
	resBad, _ := reg.Execute(context.Background(), []trace.Block{{
		Type:  trace.BlockToolUse,
		ID:    "sub-bad-think",
		Name:  "subagent",
		Input: map[string]any{"prompt": "hi", "thinking": "ultra"},
	}}, nil, nil)
	if len(resBad) != 1 || !resBad[0].IsError || !strings.Contains(resBad[0].Content, "invalid thinking level") {
		t.Fatalf("expected invalid thinking error, got %#v", resBad)
	}
}
