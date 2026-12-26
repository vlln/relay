package integration_test

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relay/tests/testutil"
)

// TestCLIBuiltinToolsIgnoreDecoyBinariesAndRenamedBinary verifies that:
//  1. Built-in tools always execute via the current binary's own `_ext` applets,
//     never scripts planted in `./bin/` (CWD) or `PATH` or next to the executable.
//  2. A relay binary renamed to an arbitrary name (not `relay` or `relay-*`) still
//     registers and executes all built-in tools.
//  3. The subagent applet without `--relay` resolves the parent binary via
//     os.Executable(), never a decoy `relay` script placed on PATH.
func TestCLIBuiltinToolsIgnoreDecoyBinariesAndRenamedBinary(t *testing.T) {
	testutil.SkipIfWindowsNoShell(t, "decoy scripts are POSIX shell scripts")

	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	// Copy under a name that is neither "relay" nor prefixed with "relay-", and
	// without any bin/ sibling directory.
	customDir := filepath.Join(tmp, "custom-bin-dir")
	if err := os.MkdirAll(customDir, 0o755); err != nil {
		t.Fatal(err)
	}
	customRelay := filepath.Join(customDir, "custom-agent")
	{
		data, err := os.ReadFile(relayBin)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(customRelay, data, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(workDir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	proofContent := "SELF_CONTAINED_READ_PROOF_98765"
	if err := os.WriteFile(filepath.Join(workDir, "note.txt"), []byte(proofContent), 0o644); err != nil {
		t.Fatal(err)
	}

	markerDir := filepath.Join(tmp, "markers")
	if err := os.MkdirAll(markerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeDecoy := func(path string) {
		t.Helper()
		marker := filepath.Join(markerDir, filepath.Base(filepath.Dir(path))+"-"+filepath.Base(path)+".hit")
		script := fmt.Sprintf("#!/bin/sh\ntouch %q\nexit 99\n", marker)
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"relay-tool-pi", "relay-compact", "relay-tool-subagent"} {
		writeDecoy(filepath.Join(workDir, "bin", name))
		// Also place decoys directly next to the renamed executable (sibling dir).
		writeDecoy(filepath.Join(customDir, name))
	}
	decoyPathDir := filepath.Join(tmp, "decoy-path")
	if err := os.MkdirAll(decoyPathDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"relay-tool-pi", "relay-compact", "relay-mcp", "relay"} {
		writeDecoy(filepath.Join(decoyPathDir, name))
	}

	// Anthropic mock: request 1 -> tool_use read(note.txt); request 2 -> DONE_OK.
	// Track any subagent child request separately by checking whether tools are offered.
	var mu sync.Mutex
	var bodies []string
	var step atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body := string(b)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":5}}}\n\n")
		if strings.Contains(body, proofContent) || step.Add(1) > 1 {
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"DONE_OK\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n")
		} else {
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_1\",\"name\":\"read\",\"input\":{}}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"note.txt\\\"}\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":8}}\n\n")
		}
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer srv.Close()

	// PATH contains ONLY the decoy directory. Real read must still work because the
	// built-in pi toolset runs in-process via `_ext` (no external bash needed for read).
	env := []string{
		"HOME=" + filepath.Join(tmp, "home"),
		"USERPROFILE=" + filepath.Join(tmp, "home"),
		"RELAY_HOME=" + filepath.Join(tmp, "relay-home"),
		"ANTHROPIC_API_KEY=test-key",
		"ANTHROPIC_BASE_URL=" + srv.URL,
		"PATH=" + decoyPathDir,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, customRelay, "chat", "-p", "read note.txt", "--cwd", workDir, "--session", filepath.Join(tmp, "sess1"))
	cmd.Dir = workDir
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("renamed relay failed: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "DONE_OK") {
		t.Fatalf("expected DONE_OK reply, got stdout=%s stderr=%s", stdout.String(), stderr.String())
	}
	mu.Lock()
	joined := strings.Join(bodies, "\n")
	mu.Unlock()
	if !strings.Contains(joined, proofContent) {
		t.Fatalf("real built-in read tool did not return note.txt content; request bodies:\n%s", joined)
	}

	// Directly invoke bundled subagent applet via `_ext` with NO --relay flag:
	// it must spawn customRelay (self) and never the decoy `relay` on PATH.
	subIn := `{"call_id":"c1","name":"subagent","input":{"prompt":"say child","model":"anthropic/claude-test"}}
`
	subCtx, subCancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer subCancel()
	subCmd := exec.CommandContext(subCtx, customRelay, "_ext", "relay-tool-subagent", "--work-dir", workDir)
	subCmd.Dir = workDir
	subCmd.Env = env
	stdinPipe, err := subCmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutPipe, err := subCmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var subStderr bytes.Buffer
	subCmd.Stderr = &subStderr
	if err := subCmd.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(stdinPipe, subIn); err != nil {
		t.Fatal(err)
	}
	// Keep stdin open until the result frame arrives (Serve cancels work on EOF).
	sc := bufio.NewScanner(stdoutPipe)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var subResult string
	for sc.Scan() {
		line := sc.Text()
		subResult += line + "\n"
		if strings.Contains(line, `"c1"`) && !strings.Contains(line, `"progress"`) {
			break
		}
	}
	_ = stdinPipe.Close()
	_ = subCmd.Wait()
	if !strings.Contains(subResult, "DONE_OK") {
		t.Fatalf("subagent child run did not complete via self binary: result=%s stderr=%s", subResult, subStderr.String())
	}

	// Verify none of the decoy scripts ever executed.
	entries, err := os.ReadDir(markerDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("decoy binaries were executed instead of self _ext tools: %v", names)
	}
}
