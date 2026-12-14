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

	"relay/pkg/relay"
)

func TestPkgRelayEmbeddedNarrowWaist(t *testing.T) {
	var step int
	var sawSecretAfterReset bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		step++
		w.Header().Set("Content-Type", "text/event-stream")
		switch step {
		case 1:
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tc_emb_1\",\"name\":\"echo\",\"input\":{\"msg\":\"hi\"}}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		case 2:
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"embedded_ok\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		default:
			var buf [16 * 1024]byte
			n, _ := r.Body.Read(buf[:])
			if strings.Contains(string(buf[:n]), "SECRET_BRANCH_MAIN") {
				sawSecretAfterReset = true
			}
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"fresh_branch_ok\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	profDir := filepath.Join(tmp, "prof")
	sessDir := filepath.Join(tmp, "sess")
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{
  "version": 3, "name": "pkg-relay-test",
  "provider": {"protocol": "anthropic", "base_url": %q, "api_key_env": "RELAY_TEST_KEY", "model": "m"},
  "tools": [{"name":"echo","description":"echo","parameters":{"type":"object"}}]
}`, srv.URL)
	if err := os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RELAY_TEST_KEY", "k")

	var mu sync.Mutex
	var reply strings.Builder
	sink := relay.SinkFunc(func(ev map[string]any) {
		if ev["type"] == "delta" && ev["block_type"] == "text" {
			mu.Lock()
			if s, ok := ev["text"].(string); ok {
				reply.WriteString(s)
			}
			mu.Unlock()
		}
	})

	eng, ready, err := relay.Open(relay.OpenOptions{ProfileDir: profDir, SessionDir: sessDir, Egress: sink})
	if err != nil {
		t.Fatal(err)
	}
	if ready.ActiveBranch != "main" {
		t.Fatalf("expected main branch, got %q", ready.ActiveBranch)
	}

	if _, err := eng.AppendObservation("user", false, []relay.Block{{Type: "text", Text: "SECRET_BRANCH_MAIN"}}); err != nil {
		t.Fatal(err)
	}
	eng.Run()
	eng.WaitIdle()
	eng.Close()

	// Reopen in-process: PendingToolUses must recover tc_emb_1.
	eng2, ready2, err := relay.Open(relay.OpenOptions{ProfileDir: profDir, SessionDir: sessDir, Egress: sink})
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close()
	if len(ready2.PendingToolUses) != 1 || ready2.PendingToolUses[0].ID != "tc_emb_1" {
		t.Fatalf("expected recovered tc_emb_1, got %+v", ready2.PendingToolUses)
	}
	if _, err := eng2.AppendObservation("tool", false, []relay.Block{{
		Type: "tool_result", ToolUseID: "tc_emb_1", Content: "echoed",
	}}); err != nil {
		t.Fatal(err)
	}
	eng2.Run()
	eng2.WaitIdle()

	mu.Lock()
	got := reply.String()
	reply.Reset()
	mu.Unlock()
	if got != "embedded_ok" {
		t.Fatalf("expected embedded_ok, got %q", got)
	}

	// Checkout(nil) mints a fresh root branch without leaking SECRET_BRANCH_MAIN.
	leaf, br, err := eng2.Checkout(nil)
	if err != nil || leaf != nil {
		t.Fatalf("expected nil leaf after Checkout(nil), got leaf=%v br=%q err=%v", leaf, br, err)
	}
	if _, err := eng2.AppendObservation("user", false, []relay.Block{{Type: "text", Text: "hello"}}); err != nil {
		t.Fatal(err)
	}
	eng2.Run()
	eng2.WaitIdle()
	if sawSecretAfterReset {
		t.Fatalf("SECRET_BRANCH_MAIN leaked across Checkout(nil)")
	}
}
