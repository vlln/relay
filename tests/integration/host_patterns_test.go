package integration_test

import (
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

// TestHostPatternsConcurrentSessionsAndHeartbeatRollback exercises two key
// personal-agent host patterns distilled from real-world core-swap testing:
//  1. 10 concurrent sessions + 2 serialized turns on the same session key under -race.
//  2. Heartbeat isolation: HEARTBEAT_OK rolls back via Checkout(preTurnLeaf) so
//     the automated check leaves zero noise on the main causal branch.
func TestHostPatternsConcurrentSessionsAndHeartbeatRollback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		s := string(raw)
		reply := "ok"
		for i := 0; i < 10; i++ {
			k := fmt.Sprintf("ping_%d", i)
			if strings.Contains(s, k) {
				reply = "pong_" + k
				break
			}
		}
		if strings.Contains(s, "HEARTBEAT_CHECK") {
			reply = "HEARTBEAT_OK"
		}
		if strings.Contains(s, "AFTER_HEARTBEAT") && strings.Contains(s, "HEARTBEAT_CHECK") {
			reply = "LEAKED_HEARTBEAT"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", reply)
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	tmp := t.TempDir()
	profDir := filepath.Join(tmp, "prof")
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{
  "version": 3, "name": "host-patterns",
  "provider": {"protocol": "anthropic", "base_url": %q, "api_key_env": "RELAY_TEST_KEY", "model": "m"}
}`, srv.URL)
	if err := os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RELAY_TEST_KEY", "k")

	prov, err := provider.NewClientFromProfileDir(profDir)
	if err != nil {
		t.Fatal(err)
	}

	sessRoot := filepath.Join(tmp, "sessions")
	var sessMu sync.Mutex
	sessLocks := map[string]*sync.Mutex{}
	lockSess := func(k string) func() {
		sessMu.Lock()
		mu, ok := sessLocks[k]
		if !ok {
			mu = &sync.Mutex{}
			sessLocks[k] = mu
		}
		sessMu.Unlock()
		mu.Lock()
		return mu.Unlock
	}

	runTurn := func(sessKey, source, text string, rollbackOnHeartbeat bool) (string, error) {
		unlock := lockSess(sessKey)
		defer unlock()

		var bufMu sync.Mutex
		var reply strings.Builder
		prof, err := store.LoadProfile(profDir)
		if err != nil {
			return "", err
		}
		st, err := store.OpenOrCreate(filepath.Join(sessRoot, sessKey), sessKey, prof.Fingerprint)
		if err != nil {
			return "", err
		}
		eng, ready, err := relay.Open(relay.OpenOptions{
			Profile:  prof,
			Store:    st,
			Provider: prov,
			Egress: relay.SinkFunc(func(ev relay.Event) {
				if ev.Type == "delta" && ev.BlockType == "text" {
					if ev.Text != "" {
						bufMu.Lock()
						reply.WriteString(ev.Text)
						bufMu.Unlock()
					}
				}
			}),
		})
		if err != nil {
			return "", err
		}
		defer eng.Close()

		preTurnLeaf := ready.ActiveLeafID
		if _, err := eng.AppendObservation(source, false, []relay.Block{{Type: "text", Text: text}}); err != nil {
			return "", err
		}
		eng.Run()
		eng.WaitIdle()

		bufMu.Lock()
		out := strings.TrimSpace(reply.String())
		bufMu.Unlock()

		if rollbackOnHeartbeat && out == "HEARTBEAT_OK" {
			if _, _, err := eng.Checkout(preTurnLeaf); err != nil {
				return "", err
			}
		}
		return out, nil
	}

	// 1. 10 concurrent sessions + 2 contending turns on s0.
	var wg sync.WaitGroup
	var errCount atomic.Int32
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			got, err := runTurn(fmt.Sprintf("s%d", idx), "user", fmt.Sprintf("ping_%d", idx), false)
			if err != nil || got != fmt.Sprintf("pong_ping_%d", idx) {
				errCount.Add(1)
				t.Errorf("s%d: got=%q err=%v", idx, got, err)
			}
		}(i)
	}
	for j := 0; j < 2; j++ {
		wg.Add(1)
		go func(seq int) {
			defer wg.Done()
			got, err := runTurn("s0", "user", fmt.Sprintf("ping_%d", seq), false)
			if err != nil || !strings.HasPrefix(got, "pong_ping_") {
				errCount.Add(1)
				t.Errorf("s0 contend %d: got=%q err=%v", seq, got, err)
			}
		}(j)
	}
	wg.Wait()
	if errCount.Load() > 0 {
		t.FailNow()
	}

	// 2. Heartbeat isolation via Checkout(preTurnLeaf).
	if _, err := runTurn("hb", "user", "real user msg", false); err != nil {
		t.Fatal(err)
	}
	hbReply, err := runTurn("hb", "heartbeat", "HEARTBEAT_CHECK", true)
	if err != nil || hbReply != "HEARTBEAT_OK" {
		t.Fatalf("heartbeat failed: reply=%q err=%v", hbReply, err)
	}
	after, err := runTurn("hb", "user", "AFTER_HEARTBEAT", false)
	if err != nil || after == "LEAKED_HEARTBEAT" {
		t.Fatalf("heartbeat leaked past Checkout(preTurnLeaf): reply=%q err=%v", after, err)
	}
}
