package daemon_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relay/ext/compiler"
	"relay/ext/daemon"
	"relay/ext/rpcclient"
	"relay/ext/store"
)

func newMockAnthropicServer(t *testing.T, replyFn func(userText string) string) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var reqCount atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		lastText := ""
		for _, m := range body.Messages {
			if m.Role != "user" {
				continue
			}
			switch v := m.Content.(type) {
			case string:
				lastText = v
			case []any:
				for _, item := range v {
					if mp, ok := item.(map[string]any); ok {
						if txt, ok := mp["text"].(string); ok {
							lastText = txt
						}
					}
				}
			}
		}
		reply := replyFn(lastText)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		writeSSE := func(ev string, payload any) {
			b, _ := json.Marshal(payload)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev, b)
			if flusher != nil {
				flusher.Flush()
			}
		}
		writeSSE("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":    "msg_mock",
				"type":  "message",
				"role":  "assistant",
				"model": "mock-model",
				"usage": map[string]any{"input_tokens": 12, "output_tokens": 0},
			},
		})
		writeSSE("content_block_start", map[string]any{
			"type":          "content_block_start",
			"index":         0,
			"content_block": map[string]any{"type": "text", "text": ""},
		})
		writeSSE("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": 0,
			"delta": map[string]any{"type": "text_delta", "text": reply},
		})
		writeSSE("content_block_stop", map[string]any{
			"type":  "content_block_stop",
			"index": 0,
		})
		writeSSE("message_delta", map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": "end_turn"},
			"usage": map[string]any{"output_tokens": 5},
		})
		writeSSE("message_stop", map[string]any{"type": "message_stop"})
	}))
	t.Cleanup(srv.Close)
	return srv, &reqCount
}

func buildMockProfile(t *testing.T, baseURL string) string {
	t.Helper()
	srcDir := filepath.Join(t.TempDir(), "src-profile")
	outDir := filepath.Join(t.TempDir(), "out-profile")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := map[string]any{
		"schema_version": 3,
		"name":           "daemon-test",
		"provider": map[string]any{
			"protocol":    "anthropic",
			"base_url":    baseURL,
			"model":       "mock-model",
			"api_key_env": "",
		},
		"options": map[string]any{"max_tokens": 256, "timeout_ms": 10000},
	}
	b, _ := json.MarshalIndent(manifest, "", "  ")
	if err := os.WriteFile(filepath.Join(srcDir, "manifest.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "system.md"), []byte("You are a test model."), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := compiler.Build(srcDir, outDir); err != nil {
		t.Fatalf("compiler.Build: %v", err)
	}
	return outDir
}

// shortSocketDir returns a temp directory whose socket paths stay below the
// 104-byte macOS sun_path limit (GitHub macOS runners use long /var/folders TMPDIRs).
func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if len(filepath.Join(dir, "relay.sock")) < 90 {
		return dir
	}
	base := "/tmp"
	prefix := "rs"
	if runtime.GOOS == "windows" {
		base = os.Getenv("SystemDrive") + "\\"
		if base == "\\" {
			base = "C:\\"
		}
	}
	shortDir, err := os.MkdirTemp(base, prefix)
	if err != nil {
		t.Fatalf("short socket temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortDir) })
	return shortDir
}

func startTestDaemon(t *testing.T, idleTTL time.Duration) (*daemon.Server, string) {
	t.Helper()
	sock := filepath.Join(shortSocketDir(t), "relay.sock")
	srv := daemon.NewServer(daemon.Config{
		SocketPath: sock,
		IdleTTL:    idleTTL,
	})
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.ListenAndServe(ctx)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := net.DialTimeout("unix", sock, 50*time.Millisecond); err == nil {
			_ = c.Close()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Cleanup(func() {
		cancel()
		_ = srv.Close()
		select {
		case err := <-errCh:
			if err != nil {
				t.Errorf("daemon ListenAndServe error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Errorf("daemon did not shut down within 3s")
		}
	})
	return srv, sock
}

func sendControlFrame(t *testing.T, sock string, frame map[string]any) map[string]any {
	t.Helper()
	conn, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", sock, err)
	}
	defer conn.Close()
	b, _ := json.Marshal(frame)
	if _, err := conn.Write(append(b, '\n')); err != nil {
		t.Fatalf("write control frame: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("read control response: %v", err)
	}
	var resp map[string]any
	if err := json.Unmarshal([]byte(line), &resp); err != nil {
		t.Fatalf("unmarshal control response %q: %v", line, err)
	}
	return resp
}

func TestDaemonMultiSessionConcurrency(t *testing.T) {
	mockSrv, reqCount := newMockAnthropicServer(t, func(userText string) string {
		return "echo:" + userText
	})
	profDir := buildMockProfile(t, mockSrv.URL)
	srv, sock := startTestDaemon(t, 30*time.Second)

	const numSessions = 20
	sessRoot := t.TempDir()
	var wg sync.WaitGroup
	errs := make(chan error, numSessions)

	for i := 0; i < numSessions; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sessDir := filepath.Join(sessRoot, fmt.Sprintf("sess-%02d", idx))
			var buf strings.Builder
			var mu sync.Mutex
			c, err := rpcclient.Start(rpcclient.Config{
				DaemonSocket: sock,
				ProfileDir:   profDir,
				SessionDir:   sessDir,
				OnDelta: func(blockType, text string) {
					if blockType == "text" {
						mu.Lock()
						buf.WriteString(text)
						mu.Unlock()
					}
				},
			})
			if err != nil {
				errs <- fmt.Errorf("sess-%02d start: %w", idx, err)
				return
			}
			defer c.Stop()

			prompt := fmt.Sprintf("hello-worker-%02d", idx)
			if err := c.AppendUser(prompt); err != nil {
				errs <- fmt.Errorf("sess-%02d append: %w", idx, err)
				return
			}
			if err := c.Run(); err != nil {
				errs <- fmt.Errorf("sess-%02d run: %w", idx, err)
				return
			}
			te := c.WaitTurnEnd()
			if te.Status != "completed" {
				errs <- fmt.Errorf("sess-%02d status=%q err=%v", idx, te.Status, te.Error)
				return
			}
			mu.Lock()
			got := buf.String()
			mu.Unlock()
			want := "echo:" + prompt
			if got != want {
				errs <- fmt.Errorf("sess-%02d got %q want %q", idx, got, want)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if reqCount.Load() != numSessions {
		t.Fatalf("expected %d provider requests, got %d", numSessions, reqCount.Load())
	}
	if got := srv.SessionCount(); got != numSessions {
		t.Fatalf("expected %d live sessions in daemon, got %d", numSessions, got)
	}
	listResp := sendControlFrame(t, sock, map[string]any{"type": "list"})
	if listResp["type"] != "sessions" {
		t.Fatalf("expected list response type=sessions, got %v", listResp)
	}
	if arr, ok := listResp["sessions"].([]any); !ok || len(arr) != numSessions {
		t.Fatalf("expected %d listed sessions, got %v", numSessions, listResp["sessions"])
	}
}

func TestDaemonExclusiveWriterAndReadOnlyObserver(t *testing.T) {
	mockSrv, _ := newMockAnthropicServer(t, func(userText string) string {
		return "observed:" + userText
	})
	profDir := buildMockProfile(t, mockSrv.URL)
	_, sock := startTestDaemon(t, 30*time.Second)
	sessDir := filepath.Join(t.TempDir(), "shared-sess")

	var writerText strings.Builder
	writer1, err := rpcclient.Start(rpcclient.Config{
		DaemonSocket: sock,
		ProfileDir:   profDir,
		SessionDir:   sessDir,
		OnDelta: func(bt, txt string) {
			if bt == "text" {
				writerText.WriteString(txt)
			}
		},
	})
	if err != nil {
		t.Fatalf("writer1 attach: %v", err)
	}

	// Second rw writer must be rejected with busy.
	if _, err := rpcclient.Start(rpcclient.Config{
		DaemonSocket: sock,
		ProfileDir:   profDir,
		SessionDir:   sessDir,
		Mode:         "rw",
	}); err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("expected busy error for second rw attach, got %v", err)
	}

	// Read-only observer attaches cleanly even without specifying profile_dir.
	var obsMu sync.Mutex
	var obsText strings.Builder
	obsErrCh := make(chan string, 4)
	observer, err := rpcclient.Start(rpcclient.Config{
		DaemonSocket: sock,
		SessionDir:   sessDir,
		Mode:         "ro",
		OnDelta: func(bt, txt string) {
			if bt == "text" {
				obsMu.Lock()
				obsText.WriteString(txt)
				obsMu.Unlock()
			}
		},
		OnError: func(code, msg string, retryable bool) {
			obsErrCh <- code
		},
	})
	if err != nil {
		writer1.Stop()
		t.Fatalf("observer attach: %v", err)
	}
	defer observer.Stop()

	// Observer attempting mutating verb must receive read_only error.
	if err := observer.AppendUser("illegal-mutation"); err != nil {
		t.Fatalf("observer send: %v", err)
	}
	select {
	case code := <-obsErrCh:
		if code != "read_only" {
			t.Fatalf("expected read_only error code, got %q", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for read_only error on observer")
	}

	// Writer triggers a turn; both writer and observer must receive streamed delta + turn_end.
	if err := writer1.AppendUser("broadcast-check"); err != nil {
		t.Fatal(err)
	}
	if err := writer1.Run(); err != nil {
		t.Fatal(err)
	}
	if te := writer1.WaitTurnEnd(); te.Status != "completed" {
		t.Fatalf("writer1 turn status=%q", te.Status)
	}
	if te := observer.WaitTurnEnd(); te.Status != "completed" {
		t.Fatalf("observer turn status=%q", te.Status)
	}
	if writerText.String() != "observed:broadcast-check" {
		t.Fatalf("writer text=%q", writerText.String())
	}
	obsMu.Lock()
	gotObs := obsText.String()
	obsMu.Unlock()
	if gotObs != "observed:broadcast-check" {
		t.Fatalf("observer text=%q", gotObs)
	}

	// After writer1 detaches, a new rw writer can attach cleanly.
	writer1.Stop()
	writer2, err := rpcclient.Start(rpcclient.Config{
		DaemonSocket: sock,
		ProfileDir:   profDir,
		SessionDir:   sessDir,
		Mode:         "rw",
	})
	if err != nil {
		t.Fatalf("writer2 attach after writer1 detach: %v", err)
	}
	writer2.Stop()
}

func TestDaemonIdleHibernationAndReopen(t *testing.T) {
	mockSrv, _ := newMockAnthropicServer(t, func(userText string) string {
		return "reply:" + userText
	})
	profDir := buildMockProfile(t, mockSrv.URL)
	srv, sock := startTestDaemon(t, 120*time.Millisecond)
	sessDir := filepath.Join(t.TempDir(), "hibernate-sess")

	c1, err := rpcclient.Start(rpcclient.Config{
		DaemonSocket: sock,
		ProfileDir:   profDir,
		SessionDir:   sessDir,
	})
	if err != nil {
		t.Fatalf("c1 start: %v", err)
	}
	if err := c1.AppendUser("turn-1"); err != nil {
		t.Fatal(err)
	}
	if err := c1.Run(); err != nil {
		t.Fatal(err)
	}
	te1 := c1.WaitTurnEnd()
	if te1.Status != "completed" || te1.ActiveLeafID == "" {
		t.Fatalf("unexpected te1: %+v", te1)
	}
	c1.Stop()

	// Wait for idle hibernation to evict the session and release the OS .lock.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if srv.SessionCount() == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if srv.SessionCount() != 0 {
		t.Fatalf("expected session to hibernate to 0, still %d", srv.SessionCount())
	}

	// Verify OS .lock is actually released by opening the store directly.
	directLog, err := store.Open(sessDir)
	if err != nil {
		t.Fatalf("store.Open after hibernation failed (lock leaked?): %v", err)
	}
	if directLog.ActiveLeafID() != te1.ActiveLeafID {
		_ = directLog.Close()
		t.Fatalf("persisted leaf mismatch: got %q want %q", directLog.ActiveLeafID(), te1.ActiveLeafID)
	}
	_ = directLog.Close()

	// Transparent cold reopen via daemon preserves leaf and accepts turn-2.
	c2, err := rpcclient.Start(rpcclient.Config{
		DaemonSocket: sock,
		ProfileDir:   profDir,
		SessionDir:   sessDir,
	})
	if err != nil {
		t.Fatalf("c2 reopen: %v", err)
	}
	defer c2.Stop()
	_, leaf2 := c2.Status()
	if leaf2 != te1.ActiveLeafID {
		t.Fatalf("reopened leaf=%q want %q", leaf2, te1.ActiveLeafID)
	}
	if err := c2.AppendUser("turn-2"); err != nil {
		t.Fatal(err)
	}
	if err := c2.Run(); err != nil {
		t.Fatal(err)
	}
	if te2 := c2.WaitTurnEnd(); te2.Status != "completed" {
		t.Fatalf("turn-2 failed: %+v", te2)
	}
}

func TestDaemonPingListShutdownAndStaleSocket(t *testing.T) {
	sock := filepath.Join(shortSocketDir(t), "stale.sock")
	// Create a stale Unix socket by binding and closing without removing (via raw listener).
	staleLn, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	// Duplicate the socket path check: net.UnixListener removes on Close by default unless SetUnlinkOnClose(false).
	staleLn.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = staleLn.Close()
	if _, err := os.Lstat(sock); err != nil {
		t.Fatalf("expected stale socket file to exist: %v", err)
	}

	srv := daemon.NewServer(daemon.Config{SocketPath: sock, IdleTTL: time.Minute})
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe(context.Background()) }()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := net.DialTimeout("unix", sock, 50*time.Millisecond); err == nil {
			_ = c.Close()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	fi, err := os.Lstat(sock)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected socket mode 0600, got %o", fi.Mode().Perm())
	}

	// Second daemon on the same live socket must fail cleanly.
	dup := daemon.NewServer(daemon.Config{SocketPath: sock})
	if err := dup.ListenAndServe(context.Background()); err == nil || !strings.Contains(err.Error(), "already listening") {
		t.Fatalf("expected already listening error, got %v", err)
	}

	pingResp := sendControlFrame(t, sock, map[string]any{"id": "p1", "type": "ping"})
	if pingResp["type"] != "pong" || pingResp["id"] != "p1" {
		t.Fatalf("unexpected ping response: %v", pingResp)
	}

	shutResp := sendControlFrame(t, sock, map[string]any{"id": "s1", "type": "shutdown"})
	if shutResp["type"] != "ack" || shutResp["verb"] != "shutdown" {
		t.Fatalf("unexpected shutdown response: %v", shutResp)
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("server exit after shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not exit after shutdown frame")
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Fatalf("expected socket to be unlinked on clean shutdown, stat err=%v", err)
	}
}

func TestDaemonCLIServeAndChat(t *testing.T) {
	mockSrv, _ := newMockAnthropicServer(t, func(userText string) string {
		return "cli-daemon-ok:" + userText
	})
	profDir := buildMockProfile(t, mockSrv.URL)

	binName := "relay"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(t.TempDir(), binName)
	buildCmd := exec.Command("go", "build", "-o", binPath, "relay/cmd/relay")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build relay: %v\n%s", err, out)
	}

	sock := filepath.Join(shortSocketDir(t), "cli.sock")
	serveCmd := exec.Command(binPath, "serve", "--socket", sock, "--idle-ttl", "10s")
	if err := serveCmd.Start(); err != nil {
		t.Fatalf("start relay serve: %v", err)
	}
	defer func() {
		if err := serveCmd.Process.Signal(os.Interrupt); err != nil {
			_ = serveCmd.Process.Kill()
		}
		_ = serveCmd.Wait()
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := net.DialTimeout("unix", sock, 50*time.Millisecond); err == nil {
			_ = c.Close()
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	sessDir := filepath.Join(t.TempDir(), "chat-sess")
	chatCmd := exec.Command(binPath, "chat", "--daemon", sock, "--profile", profDir, "--session", sessDir, "-p", "ping-cli")
	var stdout, stderr bytes.Buffer
	chatCmd.Stdout = &stdout
	chatCmd.Stderr = &stderr
	if err := chatCmd.Run(); err != nil {
		t.Fatalf("relay chat --daemon failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "cli-daemon-ok:ping-cli") {
		t.Fatalf("unexpected chat stdout: %q (stderr: %q)", stdout.String(), stderr.String())
	}
}
