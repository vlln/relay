package relay_tool_subagent_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"relay/ext/runtime"
	"relay/internal/trace"
	"relay/tests/testutil"
	"strings"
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
