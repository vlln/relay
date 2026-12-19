package driver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relay/ext/driver"
	"relay/pkg/relay"
)

func FuzzDriverRetryDelay(f *testing.F) {
	f.Add(int64(500), int64(30000), 0, 0)
	f.Add(int64(500), int64(30000), 1000, 0)
	f.Add(int64(0), int64(30000), 100000000, 0)
	f.Add(int64(-500), int64(30000), 100, 5000)
	f.Add(int64(500), int64(-10), 5, 5000)
	f.Add(int64(500), int64(30000), 0, math.MaxInt)
	f.Add(int64(math.MaxInt64/2), int64(math.MaxInt64), math.MaxInt, math.MaxInt)

	f.Fuzz(func(t *testing.T, baseMs, maxMs int64, attempt, retryAfterMs int) {
		// Clamp millisecond inputs to avoid caller-side multiplication overflow
		// while still testing extreme positive/negative durations.
		const limit = int64(math.MaxInt64 / int64(time.Millisecond))
		if baseMs > limit {
			baseMs = limit
		} else if baseMs < -limit {
			baseMs = -limit
		}
		if maxMs > limit {
			maxMs = limit
		} else if maxMs < -limit {
			maxMs = -limit
		}
		base := time.Duration(baseMs) * time.Millisecond
		maxDelay := time.Duration(maxMs) * time.Millisecond

		got := driver.RetryDelay(base, maxDelay, attempt, retryAfterMs)
		if maxDelay <= 0 {
			if got != 0 {
				t.Fatalf("expected 0 for maxDelay=%v, got %v", maxDelay, got)
			}
			return
		}
		if got < 0 || got > maxDelay {
			t.Fatalf("RetryDelay(%v, %v, %d, %d) = %v out of [0, %v]", base, maxDelay, attempt, retryAfterMs, got, maxDelay)
		}
	})
}

func FuzzDriverEventQueueCoalescing(f *testing.F) {
	f.Add([]byte{0, 1, 0, 2, 1, 1, 0, 0, 2, 2, 0})
	f.Add([]byte{0, 0, 0, 0, 0, 0, 0, 0})
	f.Add([]byte{1, 0, 1, 0, 1, 0, 1, 0})

	var payload atomic.Value
	payload.Store([]byte{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		seq := payload.Load().([]byte)
		// Emit Anthropic SSE with interleaved content blocks (text/thinking)
		// across distinct block indices to stress eventQueue coalescing boundaries.
		_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":1}}}\n\n")
		started := map[int]bool{}
		for i, b := range seq {
			idx := int(b % 3)
			blockType := "text"
			deltaType := "text_delta"
			field := "text"
			if idx == 1 {
				blockType = "thinking"
				deltaType = "thinking_delta"
				field = "thinking"
			}
			if !started[idx] {
				started[idx] = true
				startObj := map[string]any{
					"type":          "content_block_start",
					"index":         idx,
					"content_block": map[string]any{"type": blockType, field: ""},
				}
				raw, _ := json.Marshal(startObj)
				_, _ = fmt.Fprintf(w, "event: content_block_start\ndata: %s\n\n", raw)
			}
			tok := fmt.Sprintf("<%d:%d>", idx, i)
			deltaObj := map[string]any{
				"type":  "content_block_delta",
				"index": idx,
				"delta": map[string]any{"type": deltaType, field: tok},
			}
			raw, _ := json.Marshal(deltaObj)
			_, _ = fmt.Fprintf(w, "event: content_block_delta\ndata: %s\n\n", raw)
		}
		_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n")
		_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	f.Cleanup(srv.Close)

	profDir := filepath.Join(f.TempDir(), "prof")
	if err := writeAnthropicProfileDir(profDir, srv.URL); err != nil {
		f.Fatal(err)
	}
	f.Setenv("RELAY_DRIVER_FUZZ_KEY", "k")

	f.Fuzz(func(t *testing.T, seq []byte) {
		if len(seq) == 0 || len(seq) > 64 {
			return
		}
		payload.Store(append([]byte(nil), seq...))

		// Build expected text per block index.
		wantByIdx := map[int]*strings.Builder{}
		for i, b := range seq {
			idx := int(b % 3)
			sb := wantByIdx[idx]
			if sb == nil {
				sb = &strings.Builder{}
				wantByIdx[idx] = sb
			}
			fmt.Fprintf(sb, "<%d:%d>", idx, i)
		}

		drv, _, err := driver.Open(driver.OpenOptions{
			ProfileDir: profDir,
			SessionDir: filepath.Join(t.TempDir(), "sess"),
			Provider:   mustHTTPProvider(t, profDir),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer drv.Close()

		if _, err := drv.Engine().AppendObservation("user", false, []relay.Block{{Type: "text", Text: "go"}}); err != nil {
			t.Fatal(err)
		}

		var mu sync.Mutex
		gotByIdx := map[int]*strings.Builder{}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res, err := drv.RunTurn(ctx, driver.TurnOptions{
			Callbacks: driver.TurnCallbacks{
				OnDelta: func(ev relay.Event) {
					if ev.BlockIndex == nil {
						t.Errorf("missing BlockIndex on delta %+v", ev)
						return
					}
					mu.Lock()
					sb := gotByIdx[*ev.BlockIndex]
					if sb == nil {
						sb = &strings.Builder{}
						gotByIdx[*ev.BlockIndex] = sb
					}
					sb.WriteString(ev.Text)
					mu.Unlock()
				},
			},
		})
		if err != nil || res.Status != "completed" {
			t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
		}
		for idx, want := range wantByIdx {
			got := ""
			if sb := gotByIdx[idx]; sb != nil {
				got = sb.String()
			}
			if got != want.String() {
				t.Fatalf("block %d delta corruption/loss:\ngot:  %q\nwant: %q", idx, got, want.String())
			}
		}
	})
}

func writeAnthropicProfileDir(dir, baseURL string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	manifest := fmt.Sprintf(`{
  "version": 3, "name": "driver-fuzz",
  "provider": {"protocol": "anthropic", "base_url": %q, "api_key_env": "RELAY_DRIVER_FUZZ_KEY", "model": "claude-test"}
}`, baseURL)
	return os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0o644)
}
