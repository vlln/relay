package external_host_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"relay/ext/provider"
	"relay/ext/store"
	"relay/pkg/relay"
)

// TestExternalModulePkgRelayContract verifies that an independent Go module
// importing only relay/pkg/relay can:
//  1. Inspect trace (entry.id, entry.usage) and turn_end (pending_tool_uses) as
//     standard JSON-normalized maps/slices without any internal/* type leakage.
//  2. Recover pending_tool_uses across Close/Open.
//  3. Isolate ephemeral observations and reset via Checkout(nil).
func TestExternalModulePkgRelayContract(t *testing.T) {
	var step atomic.Int32
	var turn2SawEphemeral, postResetSawMainSecret atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodyStr := string(raw)
		n := step.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		switch n {
		case 1:
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tc_ext_1\",\"name\":\"lookup\",\"input\":{\"k\":\"v\"}}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		case 2:
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":42,\"output_tokens\":7}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ext_ok\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		case 3:
			if strings.Contains(bodyStr, "EPHEMERAL_TURN1_ONLY") {
				turn2SawEphemeral.Store(true)
			}
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"turn2_ok\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		default:
			if strings.Contains(bodyStr, "MAIN_BRANCH_SECRET") {
				postResetSawMainSecret.Store(true)
			}
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"reset_ok\"}}\n\n")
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
  "version": 3, "name": "ext-contract",
  "provider": {"protocol": "anthropic", "base_url": %q, "api_key_env": "RELAY_TEST_KEY", "model": "m"},
  "tools": [{"name":"lookup","description":"lookup","parameters":{"type":"object"}}]
}`, srv.URL)
	if err := os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RELAY_TEST_KEY", "k")

	var mu sync.Mutex
	var sawNormalizedPending, sawNormalizedUsage bool
	var lastLeafID string
	sink := relay.SinkFunc(func(ev relay.Event) {
		mu.Lock()
		defer mu.Unlock()
		switch ev.Type {
		case "trace":
			if ev.Entry != nil {
				if ev.Entry.ID != "" {
					lastLeafID = ev.Entry.ID
				}
				if ev.Entry.Usage != nil && ev.Entry.Usage.Input == 42 {
					sawNormalizedUsage = true
				}
			}
		case "turn_end":
			if ev.Status == "awaiting_tool" && len(ev.PendingToolUses) == 1 && ev.PendingToolUses[0].ID == "tc_ext_1" {
				sawNormalizedPending = true
			}
		}
	})

	prov, err := provider.NewClientFromProfileDir(profDir)
	if err != nil {
		t.Fatal(err)
	}
_prof, _perr := store.LoadProfile(profDir); if _perr != nil { t.Fatal(_perr) }
	_st, _serr := store.OpenOrCreate(sessDir, filepath.Base(sessDir), _prof.Fingerprint); if _serr != nil { t.Fatal(_serr) }
		eng, _, err := relay.Open(relay.OpenOptions{Profile: _prof, Store: _st, Provider: prov, Egress: sink})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.AppendObservation("system", true, []relay.Block{{Type: "text", Text: "EPHEMERAL_TURN1_ONLY"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.AppendObservation("user", false, []relay.Block{{Type: "text", Text: "MAIN_BRANCH_SECRET"}}); err != nil {
		t.Fatal(err)
	}
	eng.Run()
	eng.WaitIdle()
	eng.Close()

	mu.Lock()
	if !sawNormalizedPending {
		t.Fatalf("expected turn_end.pending_tool_uses to be JSON-normalized []any/map[string]any")
	}
	mu.Unlock()

_prof, _perr = store.LoadProfile(profDir); if _perr != nil { t.Fatal(_perr) }
	_st, _serr = store.OpenOrCreate(sessDir, filepath.Base(sessDir), _prof.Fingerprint); if _serr != nil { t.Fatal(_serr) }
		eng2, ready2, err := relay.Open(relay.OpenOptions{Profile: _prof, Store: _st, Provider: prov, Egress: sink})
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close()
	if len(ready2.PendingToolUses) != 1 || ready2.PendingToolUses[0].ID != "tc_ext_1" {
		t.Fatalf("expected recovered tc_ext_1, got %+v", ready2.PendingToolUses)
	}
	if _, err := eng2.AppendObservation("tool", false, []relay.Block{{
		Type: "tool_result", ToolUseID: "tc_ext_1", Content: "found",
	}}); err != nil {
		t.Fatal(err)
	}
	eng2.Run()
	eng2.WaitIdle()

	mu.Lock()
	if !sawNormalizedUsage || lastLeafID == "" {
		t.Fatalf("expected normalized trace.entry.usage and id, got usage=%v leaf=%q", sawNormalizedUsage, lastLeafID)
	}
	mu.Unlock()

	// Turn 2 must not see EPHEMERAL_TURN1_ONLY.
	if _, err := eng2.AppendObservation("user", false, []relay.Block{{Type: "text", Text: "turn 2"}}); err != nil {
		t.Fatal(err)
	}
	eng2.Run()
	eng2.WaitIdle()
	if turn2SawEphemeral.Load() {
		t.Fatalf("ephemeral observation leaked into turn 2")
	}

	// Checkout(nil) must isolate away MAIN_BRANCH_SECRET.
	if _, _, err := eng2.Checkout(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := eng2.AppendObservation("user", false, []relay.Block{{Type: "text", Text: "after reset"}}); err != nil {
		t.Fatal(err)
	}
	eng2.Run()
	eng2.WaitIdle()
	if postResetSawMainSecret.Load() {
		t.Fatalf("MAIN_BRANCH_SECRET leaked past Checkout(nil)")
	}
}

// TestExternalModuleBudgetCompactionAndNonStreamOpenAI verifies OpenAI
// non-streaming application/json responses and Level-2 compaction from an
// external Go module.
func TestExternalModuleBudgetCompactionAndNonStreamOpenAI(t *testing.T) {
	var turn atomic.Int32
	var turn2SawSummary, turn2SawSecret atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		s := string(raw)
		n := turn.Add(1)
		if n == 2 {
			if strings.Contains(s, "COMPACTED_SUMMARY_MARKER") {
				turn2SawSummary.Store(true)
			}
			if strings.Contains(s, "TURN1_SECRET_TO_COMPACT") {
				turn2SawSecret.Store(true)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "c", "object": "chat.completion", "model": "m",
			"choices": []any{map[string]any{
				"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": "ok"},
			}},
			"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 5, "total_tokens": 105},
		})
	}))
	defer srv.Close()

	tmp := t.TempDir()
	profDir := filepath.Join(tmp, "prof")
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{
  "version": 3, "name": "ext-openai-compact",
  "provider": {"protocol": "openai_chat", "base_url": %q, "api_key_env": "RELAY_TEST_KEY", "model": "m"}
}`, srv.URL)
	if err := os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RELAY_TEST_KEY", "k")

	var mu sync.Mutex
	var leafID string
	prov, err := provider.NewClientFromProfileDir(profDir)
	if err != nil {
		t.Fatal(err)
	}
	prof, err := store.LoadProfile(profDir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.OpenOrCreate(filepath.Join(tmp, "sess"), "sess", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	eng, _, err := relay.Open(relay.OpenOptions{
		Profile:  prof,
		Store:    st,
		Provider: prov,
		Egress: relay.SinkFunc(func(ev relay.Event) {
			if ev.Type == "turn_end" && ev.ActiveLeafID != nil {
				mu.Lock()
				leafID = *ev.ActiveLeafID
				mu.Unlock()
			}
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if _, err := eng.AppendObservation("user", false, []relay.Block{{Type: "text", Text: "TURN1_SECRET_TO_COMPACT"}}); err != nil {
		t.Fatal(err)
	}
	eng.Run()
	eng.WaitIdle()

	mu.Lock()
	kept := leafID
	mu.Unlock()
	if kept == "" {
		t.Fatalf("expected active_leaf_id after turn 1")
	}
	if _, err := eng.AppendCompaction("COMPACTED_SUMMARY_MARKER", kept); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.AppendObservation("user", false, []relay.Block{{Type: "text", Text: "turn 2"}}); err != nil {
		t.Fatal(err)
	}
	eng.Run()
	eng.WaitIdle()

	if !turn2SawSummary.Load() {
		t.Fatalf("expected COMPACTED_SUMMARY_MARKER in turn 2")
	}
	if turn2SawSecret.Load() {
		t.Fatalf("TURN1_SECRET_TO_COMPACT leaked past Level-2 compaction")
	}
}
