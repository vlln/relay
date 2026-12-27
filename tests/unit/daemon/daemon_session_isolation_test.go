package daemon_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"relay/ext/daemon"
	"relay/ext/rpcclient"
)

// TestDaemonMultiSessionNoHeadOfLineBlocking verifies that a slow streaming
// provider turn on Session A does not block concurrent appends or fast turns
// on Session B sharing the same daemon.Server and HTTP transport.
func TestDaemonMultiSessionNoHeadOfLineBlocking(t *testing.T) {
	aStreaming := make(chan struct{}, 1)
	var aOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		bodyStr := string(bodyBytes)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)

		if strings.Contains(bodyStr, "SLOW_STREAM_A") {
			// Windows CI (NTFS + race detector) has noticeably higher per-append
			// latency; stretch Session A's stream so Session B's budget stays
			// meaningful without becoming a timing flake.
			chunkDelay := 80 * time.Millisecond
			if runtime.GOOS == "windows" {
				chunkDelay = 150 * time.Millisecond
			}
			for i := 0; i < 6; i++ {
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"chunk%d \"}}]}\n\n", i)
				fl.Flush()
				if i == 0 {
					aOnce.Do(func() { aStreaming <- struct{}{} })
				}
				time.Sleep(chunkDelay)
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			fl.Flush()
			return
		}

		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"fast_B\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		fl.Flush()
	}))
	defer srv.Close()

	t.Setenv("OPENAI_API_KEY", "test-key")
	profDir := buildOpenAIProfile(t, srv.URL)

	sock := filepath.Join(shortSocketDir(t), "daemon.sock")
	ds := daemon.NewServer(daemon.Config{SocketPath: sock, IdleTTL: time.Minute})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	doneCh := make(chan error, 1)
	go func() { doneCh <- ds.ListenAndServe(ctx) }()
	defer func() {
		cancel()
		_ = ds.Close()
		<-doneCh
	}()

	time.Sleep(30 * time.Millisecond)
	sessADir := filepath.Join(t.TempDir(), "sessA")
	sessBDir := filepath.Join(t.TempDir(), "sessB")

	cA, err := rpcclient.Start(rpcclient.Config{DaemonSocket: sock, ProfileDir: profDir, SessionDir: sessADir})
	if err != nil {
		t.Fatalf("attach A: %v", err)
	}
	defer cA.Stop()

	cB, err := rpcclient.Start(rpcclient.Config{DaemonSocket: sock, ProfileDir: profDir, SessionDir: sessBDir})
	if err != nil {
		t.Fatalf("attach B: %v", err)
	}
	defer cB.Stop()

	if err := cA.AppendUser("SLOW_STREAM_A"); err != nil {
		t.Fatalf("append A: %v", err)
	}
	if err := cA.Run(); err != nil {
		t.Fatalf("run A: %v", err)
	}
	aDone := make(chan rpcclient.TurnEnd, 1)
	go func() { aDone <- cA.WaitTurnEnd() }()

	select {
	case <-aStreaming:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Session A stream start")
	}

	// While Session A is mid-stream (~480ms), run 20 appends + 1 fast Run on Session B.
	t0 := time.Now()
	for i := 0; i < 20; i++ {
		if err := cB.AppendUser(fmt.Sprintf("fast_append_%d", i)); err != nil {
			t.Fatalf("append B %d: %v", i, err)
		}
	}
	if err := cB.Run(); err != nil {
		t.Fatalf("run B: %v", err)
	}
	endB := cB.WaitTurnEnd()
	bElapsed := time.Since(t0)
	if endB.Status != "completed" {
		t.Fatalf("Session B expected completed, got %+v", endB)
	}

	// Verify Session A was still in flight when Session B finished.
	select {
	case endA := <-aDone:
		t.Fatalf("Session A already finished before Session B completed (bElapsed=%v, endA=%+v)", bElapsed, endA)
	default:
	}
	bBudget := 250 * time.Millisecond
	if runtime.GOOS == "windows" {
		bBudget = 500 * time.Millisecond
	}
	if bElapsed > bBudget {
		t.Fatalf("Session B (20 appends + 1 run) took %v during Session A stream (want <= %v)", bElapsed, bBudget)
	}

	select {
	case endA := <-aDone:
		if endA.Status != "completed" {
			t.Fatalf("Session A expected completed, got %+v", endA)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Session A completion")
	}
	t.Logf("Daemon isolation OK: Session B (20 appends + 1 run) finished in %v while Session A streamed", bElapsed)
}
