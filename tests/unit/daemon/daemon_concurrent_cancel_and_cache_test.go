package daemon_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"relay/ext/compiler"
	"relay/ext/rpcclient"
)

func buildOpenAIProfile(t *testing.T, baseURL string) string {
	t.Helper()
	srcDir := t.TempDir()
	manifest := fmt.Sprintf(`{"version":3,"name":"daemon-obs","provider":{"protocol":"openai_chat","base_url":%q,"model":"gpt-4o-mini"},"tools":[]}`, baseURL)
	if err := os.WriteFile(filepath.Join(srcDir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "system.md"), []byte("sys"), 0o644); err != nil {
		t.Fatal(err)
	}
	profDir := filepath.Join(t.TempDir(), "prof")
	if _, err := compiler.Build(srcDir, profDir); err != nil {
		t.Fatalf("compiler.Build: %v", err)
	}
	return profDir
}

func TestDaemonConcurrentSharedTransportCancelIsolation(t *testing.T) {
	sessionAStarted := make(chan struct{})
	sessionACanceled := make(chan struct{})
	var startOnce, cancelOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		isA := strings.Contains(string(raw), "SESSION_A_SLOW")

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if isA {
			fmt.Fprint(w, "data: {\"id\":\"a1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a-part1\"}}]}\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			startOnce.Do(func() { close(sessionAStarted) })
			// Hold open until client aborts or test times out.
			select {
			case <-r.Context().Done():
				cancelOnce.Do(func() { close(sessionACanceled) })
			case <-time.After(5 * time.Second):
			}
			return
		}

		// Session B waits until Session A has started streaming, then finishes cleanly.
		select {
		case <-sessionAStarted:
		case <-time.After(3 * time.Second):
		}
		fmt.Fprint(w, "data: {\"id\":\"b1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"b-part1-\"}}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		time.Sleep(80 * time.Millisecond)
		fmt.Fprint(w, "data: {\"id\":\"b1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"b-part2\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"b1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":20,\"prompt_tokens_details\":{\"cached_tokens\":60}}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	profDir := buildOpenAIProfile(t, srv.URL)
	_, sockPath := startTestDaemon(t, 30*time.Second)

	var muB sync.Mutex
	var textB strings.Builder

	cA, err := rpcclient.Start(rpcclient.Config{
		DaemonSocket: sockPath,
		ProfileDir:   profDir,
		SessionDir:   filepath.Join(t.TempDir(), "sess-a"),
	})
	if err != nil {
		t.Fatalf("start session A: %v", err)
	}
	defer cA.Stop()

	cB, err := rpcclient.Start(rpcclient.Config{
		DaemonSocket: sockPath,
		ProfileDir:   profDir,
		SessionDir:   filepath.Join(t.TempDir(), "sess-b"),
		OnDelta: func(bt, txt string) {
			if bt == "text" {
				muB.Lock()
				textB.WriteString(txt)
				muB.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatalf("start session B: %v", err)
	}
	defer cB.Stop()

	if err := cA.AppendUser("SESSION_A_SLOW"); err != nil {
		t.Fatal(err)
	}
	if err := cB.AppendUser("SESSION_B_FAST"); err != nil {
		t.Fatal(err)
	}
	if err := cA.Run(); err != nil {
		t.Fatal(err)
	}
	if err := cB.Run(); err != nil {
		t.Fatal(err)
	}

	// Wait for Session A to start streaming, then abort Session A mid-stream.
	select {
	case <-sessionAStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for session A to start streaming")
	}
	if err := cA.Abort(); err != nil {
		t.Fatalf("abort session A: %v", err)
	}

	endA := cA.WaitTurnEnd()
	endB := cB.WaitTurnEnd()
	if endA.Status != "aborted" {
		t.Fatalf("expected session A aborted, got %+v", endA)
	}
	if endB.Status != "completed" {
		t.Fatalf("expected session B completed despite sibling abort on shared transport, got %+v", endB)
	}
	muB.Lock()
	gotB := textB.String()
	muB.Unlock()
	if gotB != "b-part1-b-part2" {
		t.Fatalf("session B output corrupted: got %q", gotB)
	}
	uB := cB.TakeUsageDetail()
	if uB.Input != 100 || uB.Output != 20 || uB.CacheRead != 60 {
		t.Fatalf("session B cache usage mismatch: %+v", uB)
	}

}
