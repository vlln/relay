package relay_mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relay/ext/runtime"
	"relay/internal/trace"
	"relay/tests/testutil"
)

func TestRelayMCPHTTPSessionExpiryAutoReinitializes(t *testing.T) {
	var initCount atomic.Int32
	var expiredOnce atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		switch req.Method {
		case "initialize":
			n := initCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", fmt.Sprintf("sess-%d", n))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"protocolVersion": "2024-11-05"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			sid := r.Header.Get("Mcp-Session-Id")
			if sid == "sess-1" && expiredOnce.CompareAndSwap(false, true) {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte("session expired"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "recovered-on-" + sid}},
				},
			})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	mcpBin := testutil.BuildBinary(t, "ext/relay-mcp")
	reg := runtime.NewRegistry()
	reg.RegisterExternal("mcp-http", runtime.ExternalToolConfig{
		Name:      "mcp-http",
		Command:   mcpBin,
		Args:      []string{"--url", srv.URL, "--timeout", "5s"},
		TimeoutMs: 10000,
		Tools:     []string{"ping"},
	})
	defer reg.Close()

	res, aborted := reg.Execute(context.Background(), []trace.Block{{
		Type:  trace.BlockToolUse,
		ID:    "mcp-reinit-1",
		Name:  "ping",
		Input: map[string]any{},
	}}, nil, nil)
	if aborted || len(res) != 1 || res[0].IsError {
		t.Fatalf("expected HTTP MCP call to recover from 404 session expiry, got aborted=%v res=%#v", aborted, res)
	}
	if res[0].Content != "recovered-on-sess-2" {
		t.Fatalf("expected response from re-initialized sess-2, got %q", res[0].Content)
	}
	if initCount.Load() != 2 {
		t.Fatalf("expected 2 initialize handshakes, got %d", initCount.Load())
	}
}

func TestRelayMCPStartupHandshakeHonorsTimeout(t *testing.T) {
	mcpBin := testutil.BuildBinary(t, "ext/relay-mcp")
	start := time.Now()
	cmd := exec.Command(mcpBin, "--timeout", "200ms", "--list-tools", "--", "sh", "-c", "sleep 10")
	out, err := cmd.CombinedOutput()
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected stalled stdio MCP server to fail handshake timeout, got ok: %s", string(out))
	}
	if elapsed > 3*time.Second {
		t.Fatalf("handshake timeout took too long: %v", elapsed)
	}
	if !strings.Contains(string(out), "deadline exceeded") && !strings.Contains(string(out), "initialize") {
		t.Fatalf("expected initialize timeout error, got: %s", string(out))
	}
}
