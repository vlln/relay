package boundary_test

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"relay/internal/kernel"
	"relay/internal/provider"
	"relay/internal/tool"
	"relay/internal/trace"
)

// Probe 6: Multi-session randomized chaos (append/run/abort/checkout) + goroutine leak assertion.
func TestMultiSessionChaosAndZeroGoroutineLeak(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(time.Duration(rand.Intn(5)) * time.Millisecond)
		writeSSEText(w, "chaos-ok")
	}))
	defer srv.Close()

	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	const numSessions = 10
	const opsPerSession = 30
	var wg sync.WaitGroup
	wg.Add(numSessions)

	for s := 0; s < numSessions; s++ {
		go func(idx int) {
			defer wg.Done()
			prof := makeProfile(t, srv.URL, nil)
			log, err := trace.OpenOrCreate(filepath.Join(t.TempDir(), "events.jsonl"), "chaos", prof.Fingerprint)
			if err != nil {
				t.Errorf("session %d open: %v", idx, err)
				return
			}
			k := kernel.New(prof, log, tool.NewManager(prof), provider.NewClient(prof), newMemSink())
			defer k.Close()

			rng := rand.New(rand.NewSource(int64(idx + 1)))
			for op := 0; op < opsPerSession; op++ {
				switch rng.Intn(4) {
				case 0:
					_, _ = k.Append(trace.Entry{
						Type:      trace.TypeObservation,
						Source:    "worker:chaos",
						Ephemeral: trace.BoolPtr(rng.Intn(2) == 0),
						Content:   []trace.Block{{Type: trace.BlockText, Text: "ping"}},
					})
				case 1:
					k.Run()
				case 2:
					k.Abort()
				case 3:
					entries := log.Entries()
					if len(entries) > 0 {
						id := entries[rng.Intn(len(entries))].ID
						_ = k.Checkout(&id) // may return ErrBusy if running; never panic
					}
				}
			}
			k.WaitIdle()
		}(s)
	}
	wg.Wait()

	// Allow HTTP idle connection goroutines to settle, then verify no leaked kernel/worker goroutines.
	srv.CloseClientConnections()
	runtime.GC()
	time.Sleep(100 * time.Millisecond)
	afterGoroutines := runtime.NumGoroutine()
	if afterGoroutines > baseGoroutines+6 {
		t.Fatalf("goroutine leak detected: before=%d after=%d", baseGoroutines, afterGoroutines)
	}
}

// Fuzz 1: Hammer trace.Open with arbitrary corrupted/truncated bytes (must never panic).
func FuzzTraceOpenTearSafe(f *testing.F) {
	f.Add(`{"type":"session","version":2,"id":"s1","ts":"2026-01-01T00:00:00Z","profile_fingerprint":"sha256:abc"}` + "\n")
	f.Add(`{"type":"session","version":2,"id":"s1","ts":"2026-01-01T00:00:00Z","profile_fingerprint":"sha256:abc"}` + "\n" + `{"type":"observation","id":"1","content":[{"type":"tex`)
	f.Add(`not json at all`)
	f.Fuzz(func(t *testing.T, data string) {
		p := filepath.Join(t.TempDir(), "events.jsonl")
		if err := os.WriteFile(p, []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
		_, _ = trace.Open(p)
	})
}

// Fuzz 2: Hammer RPC ingress frame parser with arbitrary NDJSON lines (must never panic).
func FuzzRPCFrameHandling(f *testing.F) {
	f.Add(`{"type":"append","content":"hi"}` + "\n")
	f.Add(`{"type":"checkout","target_id":null}` + "\n")
	f.Add(`{"type":"unknown","content":[1,2,3]}` + "\n")
	f.Add(`{{{broken` + "\n")
	f.Fuzz(func(t *testing.T, stream string) {
		prof := makeProfile(t, "http://127.0.0.1:1", nil)
		log, err := trace.OpenOrCreate(filepath.Join(t.TempDir(), "events.jsonl"), "fuzz", prof.Fingerprint)
		if err != nil {
			t.Fatal(err)
		}
		k := kernel.New(prof, log, tool.NewManager(prof), provider.NewClient(prof), newMemSink())
		defer k.Close()
		// Avoid triggering real network calls in fuzz loop by stripping "run" frames.
		safe := strings.ReplaceAll(stream, `"run"`, `"noop"`)
		k.ServeRPC(strings.NewReader(safe))
	})
}

// Probe 7: Simulated SIGKILL right after action(tool_use) is committed (no tool_result on disk).
// Verifies Project() deterministically synthesizes an interrupted tool_result so restart + run succeeds.
func TestSIGKILLOrphanToolUseRecovery(t *testing.T) {
	var capturedReq string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 32*1024)
		n, _ := r.Body.Read(b)
		capturedReq = string(b[:n])
		writeSSEText(w, "recovered-from-sigkill")
	}))
	defer srv.Close()

	prof := makeProfile(t, srv.URL, nil)
	path := filepath.Join(t.TempDir(), "events.jsonl")
	log, err := trace.OpenOrCreate(path, "sigkill-sess", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate state left on disk by kill -9 right after action(tool_use) was fsynced.
	if _, err := log.Append(
		trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "run tool"}}},
		trace.Entry{Type: trace.TypeAction, StopReason: "tool_use", Content: []trace.Block{{Type: trace.BlockToolUse, ID: "call_orphan", Name: "bash", Input: map[string]any{"cmd": "sleep 99"}}}},
	); err != nil {
		t.Fatal(err)
	}

	// Reopen as a brand-new process and run.
	_ = log.Close()
	reopened, err := trace.OpenOrCreate(path, "sigkill-sess", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	sink := newMemSink()
	k := kernel.New(prof, reopened, tool.NewManager(prof), provider.NewClient(prof), sink)
	defer k.Close()

	k.Run()
	ev := sink.waitTurnEnd(t, 3*time.Second)
	if ev["status"] != "completed" {
		t.Fatalf("expected clean recovery after SIGKILL orphan tool_use, got %#v", ev)
	}
	if !strings.Contains(capturedReq, "call_orphan") || !strings.Contains(capturedReq, "interrupted") {
		t.Fatalf("expected synthesized interrupted tool_result for call_orphan, got: %s", capturedReq)
	}
}

// Probe 8: Cross-platform stdin EOF cleanup contract — when parent relay process is
// killed with SIGKILL mid-tool, ext/relay-tool-shell observes stdin EOF, kills its
// active bash child process group (including background grandchild), and exits cleanly.
func TestSIGKILLParentCleansUpToolViaStdinEOF(t *testing.T) {
	tmp := t.TempDir()
	relayBin := filepath.Join(tmp, "relay")
	toolBin := filepath.Join(tmp, "relay-tool-shell")
	if out, err := exec.Command("go", "build", "-o", relayBin, "../../cmd/relay").CombinedOutput(); err != nil {
		t.Fatalf("build relay: %v\n%s", err, out)
	}
	if out, err := exec.Command("go", "build", "-o", toolBin, "../../ext/relay-tool-shell").CombinedOutput(); err != nil {
		t.Fatalf("build relay-tool-shell: %v\n%s", err, out)
	}

	pidFile := filepath.Join(tmp, "grandchild.pid")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		cmdStr := fmt.Sprintf("sleep 30 & echo $! > %s; wait", pidFile)
		inJSON, _ := json.Marshal(map[string]any{"cmd": cmdStr})
		partialJSON, _ := json.Marshal(string(inJSON))
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"call_eof\",\"name\":\"bash\",\"input\":{}}}\n\n")
		fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":%s}}\n\n", partialJSON)
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	profDir := filepath.Join(tmp, "prof")
	sessDir := filepath.Join(tmp, "sess")
	_ = os.MkdirAll(profDir, 0755)
	manifest := map[string]any{
		"version": 2, "name": "eof-test",
		"provider": map[string]any{"protocol": "anthropic", "base_url": srv.URL, "model": "m"},
		"tools": []map[string]any{{
			"name": "shell", "command": toolBin, "timeout_ms": 15000,
			"declarations": []map[string]any{{"name": "bash"}},
		}},
	}
	mb, _ := json.Marshal(manifest)
	_ = os.WriteFile(filepath.Join(profDir, "manifest.json"), mb, 0644)

	cmd := exec.Command(relayBin, "rpc", "-profile", profDir, "-session", sessDir)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}()

	// Drain ready frame.
	var ready map[string]any
	if err := json.NewDecoder(stdout).Decode(&ready); err != nil {
		t.Fatalf("read ready: %v", err)
	}
	enc := json.NewEncoder(stdin)
	_ = enc.Encode(map[string]any{"id": "1", "type": "append", "content": "spawn sleep"})
	_ = enc.Encode(map[string]any{"id": "2", "type": "run"})

	// Wait for grandchild PID to be written.
	var gcPID int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(pidFile); err == nil && strings.TrimSpace(string(b)) != "" {
			_, _ = fmt.Sscanf(strings.TrimSpace(string(b)), "%d", &gcPID)
			if gcPID > 0 {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if gcPID == 0 {
		t.Fatalf("grandchild pid never appeared")
	}

	// Hard SIGKILL relay itself!
	if err := syscall.Kill(cmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL relay: %v", err)
	}
	_ = cmd.Wait()

	// Grandchild must die automatically via ext/relay-tool-shell's stdin EOF watchdog (zero manual kill).
	deadDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadDeadline) {
		if err := syscall.Kill(gcPID, 0); err != nil {
			return
		}
		if stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", gcPID)); err == nil && strings.Contains(string(stat), ") Z ") {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(gcPID, syscall.SIGKILL)
	t.Fatalf("grandchild PID %d survived parent SIGKILL (stdin EOF watchdog failed)", gcPID)
}

// Probe 10: Multi-process single-writer session lock — a second `relay rpc` attaching to
// the same session directory fails fast with lock error, read-only `relay project` still
// succeeds concurrently, and SIGKILL of process 1 immediately frees the lock for process 2.
func TestMultiProcessSessionLockAndSIGKILLRelease(t *testing.T) {
	tmp := t.TempDir()
	relayBin := filepath.Join(tmp, "relay")
	if out, err := exec.Command("go", "build", "-o", relayBin, "../../cmd/relay").CombinedOutput(); err != nil {
		t.Fatalf("build relay: %v\n%s", err, out)
	}

	profDir := filepath.Join(tmp, "prof")
	sessDir := filepath.Join(tmp, "sess")
	_ = os.MkdirAll(profDir, 0755)
	manifest := map[string]any{
		"version": 2, "name": "lock-test",
		"provider": map[string]any{"protocol": "openai_chat", "base_url": "http://127.0.0.1:1/v1", "model": "m"},
	}
	mb, _ := json.Marshal(manifest)
	_ = os.WriteFile(filepath.Join(profDir, "manifest.json"), mb, 0644)

	// Start process 1 and wait for ready frame.
	cmd1 := exec.Command(relayBin, "rpc", "-profile", profDir, "-session", sessDir)
	stdin1, err := cmd1.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout1, err := cmd1.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd1.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin1.Close()
		if cmd1.Process != nil {
			_ = cmd1.Process.Kill()
		}
		_ = cmd1.Wait()
	}()

	var ready1 map[string]any
	if err := json.NewDecoder(stdout1).Decode(&ready1); err != nil {
		t.Fatalf("proc1 ready: %v", err)
	}

	// Process 2 attaching to the same session MUST fail fast with lock error.
	out2, err := exec.Command(relayBin, "rpc", "-profile", profDir, "-session", sessDir).CombinedOutput()
	if err == nil {
		t.Fatalf("expected second relay rpc to fail with session lock error, but it succeeded")
	}
	if !strings.Contains(string(out2), "already locked") {
		t.Fatalf("expected 'already locked' error, got: %s", out2)
	}

	// Read-only `relay project` MUST still succeed while process 1 holds the write lock.
	if outProj, err := exec.Command(relayBin, "project", "-profile", profDir, "-session", sessDir).CombinedOutput(); err != nil {
		t.Fatalf("read-only relay project should succeed while locked: %v\n%s", err, outProj)
	}

	// Hard SIGKILL process 1 -> OS kernel releases flock immediately (zero stale lock).
	if err := syscall.Kill(cmd1.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL proc1: %v", err)
	}
	_ = cmd1.Wait()

	// Process 3 attaching to the same session MUST now succeed immediately.
	cmd3 := exec.Command(relayBin, "rpc", "-profile", profDir, "-session", sessDir)
	stdin3, _ := cmd3.StdinPipe()
	stdout3, _ := cmd3.StdoutPipe()
	if err := cmd3.Start(); err != nil {
		t.Fatalf("proc3 start after SIGKILL: %v", err)
	}
	var ready3 map[string]any
	if err := json.NewDecoder(stdout3).Decode(&ready3); err != nil {
		t.Fatalf("proc3 ready after SIGKILL: %v", err)
	}
	_ = stdin3.Close()
	_ = cmd3.Wait()
}
