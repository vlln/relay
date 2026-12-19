package pkg_relay_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"relay/ext/store"
	"relay/ext/provider"
	"relay/pkg/relay"
)

func openDiskEngine(t *testing.T, profDir, sessDir string, prov relay.StreamProvider, sink relay.EgressSink) (*relay.Engine, relay.ReadyInfo) {
	t.Helper()
	prof, err := store.LoadProfile(profDir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.OpenOrCreate(sessDir, filepath.Base(sessDir), prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	eng, ready, err := relay.Open(relay.OpenOptions{Profile: prof, Store: st, Provider: prov, Egress: sink})
	if err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	return eng, ready
}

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

	prov, err := provider.NewClientFromProfileDir(profDir)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var reply strings.Builder
	sink := relay.SinkFunc(func(ev relay.Event) {
		if ev.Type == "delta" && ev.BlockType == "text" {
			mu.Lock()
			if ev.Text != "" {
				reply.WriteString(ev.Text)
			}
			mu.Unlock()
		}
	})

	eng, ready := openDiskEngine(t, profDir, sessDir, prov, sink)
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
	eng2, ready2 := openDiskEngine(t, profDir, sessDir, prov, sink)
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

func TestPkgRelayReadViewsAndFork(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"plan\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"sig_secret_123\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"done\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	tmp := t.TempDir()
	profA := filepath.Join(tmp, "profA")
	profB := filepath.Join(tmp, "profB")
	sessA := filepath.Join(tmp, "sessA")
	sessB := filepath.Join(tmp, "sessB")
	for _, d := range []string{profA, profB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeManifest := func(dir, model string) {
		m := fmt.Sprintf(`{"version":3,"name":%q,"provider":{"protocol":"anthropic","base_url":%q,"api_key_env":"RELAY_TEST_KEY","model":%q}}`, model, srv.URL, model)
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(m), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeManifest(profA, "model-a")
	writeManifest(profB, "model-b")
	t.Setenv("RELAY_TEST_KEY", "k")

	provA, err := provider.NewClientFromProfileDir(profA)
	if err != nil {
		t.Fatal(err)
	}
	provB, err := provider.NewClientFromProfileDir(profB)
	if err != nil {
		t.Fatal(err)
	}

	eng, ready := openDiskEngine(t, profA, sessA, provA, nil)
	largeText := strings.Repeat("Z", 70*1024) // exceeds 64 KiB CAS blob threshold
	if _, err := eng.AppendObservation("user", false, []relay.Block{{Type: "text", Text: largeText}}); err != nil {
		t.Fatal(err)
	}
	eng.Run()
	eng.WaitIdle()

	hdr := eng.Header()
	if hdr.ID != ready.SessionID || hdr.ProfileFingerprint != ready.ProfileFingerprint {
		t.Fatalf("header mismatch: %+v vs ready %+v", hdr, ready)
	}
	path := eng.ActivePath()
	if len(path) != 2 {
		t.Fatalf("expected 2 entries on ActivePath, got %d", len(path))
	}
	var blobSHA string
	for _, b := range path[0].Content {
		if b.BlobRef != nil {
			blobSHA = b.BlobRef.SHA256
		}
	}
	if blobSHA == "" {
		t.Fatalf("expected large observation to be externalized to CAS blob")
	}
	raw, err := eng.ReadBlob(blobSHA)
	if err != nil {
		t.Fatalf("ReadBlob(%s): %v", blobSHA, err)
	}
	if string(raw) != largeText {
		t.Fatalf("ReadBlob mismatch: len=%d want=%d", len(raw), len(largeText))
	}
	if _, err := eng.ReadBlob("invalid"); err == nil {
		t.Fatalf("expected error for invalid sha256")
	}
	eng.Close()

	// Fork to profB with stripThinking=true.
	fres, err := store.Fork(sessA, sessB, "", profB, true)
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if fres.ParentSession != ready.SessionID || fres.ParentProfileFingerprint != ready.ProfileFingerprint || fres.ProfileFingerprint == ready.ProfileFingerprint {
		t.Fatalf("unexpected ForkResult: %+v", fres)
	}
	engB, _ := openDiskEngine(t, profB, sessB, provB, nil)
	defer engB.Close()
	if engB.Header().ProfileFingerprint == ready.ProfileFingerprint {
		t.Fatalf("expected forked session to bind to profB fingerprint")
	}
	for _, e := range engB.ActivePath() {
		for _, b := range e.Content {
			if b.Type == "thinking" && len(b.Opaque) > 0 {
				t.Fatalf("expected thinking opaque metadata to be stripped on Fork, got %v", b.Opaque)
			}
		}
	}
	if _, err := engB.ReadBlob(blobSHA); err != nil {
		t.Fatalf("expected CAS blob to be accessible in forked session: %v", err)
	}
}

func TestPkgRelayRetryAfterHeader(t *testing.T) {
	var step int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		step++
		switch step {
		case 1:
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":"slow down"}`)
		case 2:
			w.Header().Set("Retry-After", time.Now().UTC().Add(10*time.Second).Format(http.TimeFormat))
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"error":"overloaded"}`)
		default:
			w.Header().Set("Retry-After", "9")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":"context_length_exceeded"}`)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	profDir := filepath.Join(tmp, "prof")
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		t.Fatal(err)
	}
	m := fmt.Sprintf(`{"version":3,"name":"ra","provider":{"protocol":"anthropic","base_url":%q,"api_key_env":"RELAY_TEST_KEY","model":"m"}}`, srv.URL)
	if err := os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(m), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RELAY_TEST_KEY", "k")

	prov, err := provider.NewClientFromProfileDir(profDir)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var errEvents []relay.Event
	eng, _ := openDiskEngine(t, profDir, filepath.Join(tmp, "sess"), prov, relay.SinkFunc(func(ev relay.Event) {
		if ev.Type == "error" {
			mu.Lock()
			errEvents = append(errEvents, ev)
			mu.Unlock()
		}
	}))
	defer eng.Close()

	for i := 0; i < 3; i++ {
		if _, err := eng.AppendObservation("user", false, []relay.Block{{Type: "text", Text: "hi"}}); err != nil {
			t.Fatal(err)
		}
		eng.Run()
		eng.WaitIdle()
	}

	mu.Lock()
	defer mu.Unlock()
	if len(errEvents) != 3 {
		t.Fatalf("expected 3 error events, got %d", len(errEvents))
	}
	if errEvents[0].Code != "rate_limit" || !errEvents[0].Retryable || errEvents[0].RetryAfterMs != 7000 {
		t.Fatalf("case 1 unexpected: %+v", errEvents[0])
	}
	if errEvents[1].Code != "upstream_error" || !errEvents[1].Retryable || errEvents[1].RetryAfterMs < 5000 || errEvents[1].RetryAfterMs > 12000 {
		t.Fatalf("case 2 unexpected: %+v", errEvents[1])
	}
	if errEvents[2].Code != "invalid_request" || errEvents[2].Retryable || errEvents[2].RetryAfterMs != 0 || !strings.Contains(errEvents[2].Message, "context_length_exceeded") {
		t.Fatalf("case 3 unexpected: %+v", errEvents[2])
	}
}

type inProcessProvider struct {
	fn func(ctx context.Context, req relay.ModelRequest, onDelta func(relay.Delta)) (relay.ActionResult, error)
}

func (p inProcessProvider) Stream(ctx context.Context, req relay.ModelRequest, onDelta func(relay.Delta)) (relay.ActionResult, error) {
	return p.fn(ctx, req, onDelta)
}

// TestPkgRelayCustomInProcessStreamProvider verifies that Layer 0 (pkg/relay)
// operates end-to-end with a custom zero-HTTP StreamProvider implementation,
// including streaming text deltas and transport-agnostic ProviderError classification.
func TestPkgRelayCustomInProcessStreamProvider(t *testing.T) {
	tmp := t.TempDir()
	profDir := filepath.Join(tmp, "prof")
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		t.Fatal(err)
	}
	m := `{"version":3,"name":"inproc","provider":{"protocol":"anthropic","base_url":"http://unused","api_key_env":"RELAY_TEST_KEY","model":"local-inproc"}}`
	if err := os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(m), 0o644); err != nil {
		t.Fatal(err)
	}

	var calls int
	custom := inProcessProvider{
		fn: func(ctx context.Context, req relay.ModelRequest, onDelta func(relay.Delta)) (relay.ActionResult, error) {
			calls++
			if calls == 1 {
				onDelta(relay.Delta{BlockIndex: 0, BlockType: "text", Text: "zero_http_ok"})
				return relay.ActionResult{
					Content:    []relay.Block{{Type: "text", Text: "zero_http_ok"}},
					StopReason: "end_turn",
				}, nil
			}
			return relay.ActionResult{}, &relay.ProviderError{
				Code:         "rate_limit",
				Message:      "local quota hit",
				Retryable:    true,
				RetryAfterMs: 1234,
			}
		},
	}

	var mu sync.Mutex
	var gotText strings.Builder
	var gotErr relay.Event
	eng, _ := openDiskEngine(t, profDir, filepath.Join(tmp, "sess"), custom, relay.SinkFunc(func(ev relay.Event) {
		mu.Lock()
		defer mu.Unlock()
		if ev.Type == "delta" && ev.BlockType == "text" {
			gotText.WriteString(ev.Text)
		}
		if ev.Type == "error" {
			gotErr = ev
		}
	}))
	defer eng.Close()

	if _, err := eng.AppendObservation("user", false, []relay.Block{{Type: "text", Text: "ping"}}); err != nil {
		t.Fatal(err)
	}
	eng.Run()
	eng.WaitIdle()
	if gotText.String() != "zero_http_ok" {
		t.Fatalf("expected zero_http_ok, got %q", gotText.String())
	}

	if _, err := eng.AppendObservation("user", false, []relay.Block{{Type: "text", Text: "trigger error"}}); err != nil {
		t.Fatal(err)
	}
	eng.Run()
	eng.WaitIdle()
	if gotErr.Code != "rate_limit" || !gotErr.Retryable || gotErr.RetryAfterMs != 1234 {
		t.Fatalf("unexpected ProviderError event: %+v", gotErr)
	}
}

func TestOpenRejectsStoreProfileFingerprintMismatch(t *testing.T) {
	profA, err := relay.NewProfile(relay.Manifest{
		Version:  3,
		Name:     "a",
		Provider: relay.ProviderConfig{Model: "model-a"},
	}, "sys-a")
	if err != nil {
		t.Fatal(err)
	}
	profB, err := relay.NewProfile(relay.Manifest{
		Version:  3,
		Name:     "b",
		Provider: relay.ProviderConfig{Model: "model-b"},
	}, "sys-b")
	if err != nil {
		t.Fatal(err)
	}

	mem := relay.NewMemStore("sess-mem", profA.Fingerprint)
	if _, _, err := relay.Open(relay.OpenOptions{Profile: profB, Store: mem}); !errors.Is(err, relay.ErrProfileMismatch) {
		t.Fatalf("expected ErrProfileMismatch for mismatched MemStore, got %v", err)
	}
	eng, ready, err := relay.Open(relay.OpenOptions{Profile: profA, Store: mem})
	if err != nil {
		t.Fatalf("expected matching MemStore to open cleanly, got %v", err)
	}
	defer eng.Close()
	if ready.ProfileFingerprint != profA.Fingerprint {
		t.Fatalf("unexpected fingerprint: %s", ready.ProfileFingerprint)
	}
}
