package integration_test

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"relay/tests/testutil"
)

func TestCLIBareRelayAndPositionalPrompt(t *testing.T) {
	bin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	relayHome := filepath.Join(tmp, "relay-home")
	if err := os.MkdirAll(relayHome, 0o755); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":3}}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"cli-positional-ok\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	defer srv.Close()

	baseEnv := []string{
		"HOME=" + filepath.Join(tmp, "home"),
		"RELAY_HOME=" + relayHome,
		"ANTHROPIC_API_KEY=test-key",
		"ANTHROPIC_BASE_URL=" + srv.URL,
		"PATH=" + os.Getenv("PATH"),
	}

	run := func(stdin string, args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Dir = tmp
		cmd.Env = baseEnv
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// 1. Bare `relay` with no subcommand must start interactive chat (not exit 2 with usage).
	out, err := run("hello from bare relay\n/quit\n")
	if err != nil || !strings.Contains(out, "cli-positional-ok") {
		t.Fatalf("bare relay did not enter chat cleanly: err=%v\nout=%s", err, out)
	}

	// 2. `relay "prompt"` (no `chat` subcommand) runs the prompt once and exits.
	mu.Lock()
	bodies = nil
	mu.Unlock()
	out, err = run("", "root-level positional prompt", "--cwd", filepath.Join(tmp, "case2"))
	if err != nil || !strings.Contains(out, "cli-positional-ok") {
		t.Fatalf("relay <prompt> failed: err=%v\nout=%s", err, out)
	}

	// 3. `relay chat "multi word" --model ...` with flags AFTER positional prompt words.
	mu.Lock()
	bodies = nil
	mu.Unlock()
	case3Dir := filepath.Join(tmp, "case3")
	out, err = run("", "chat", "word1", "word2", "word3", "--cwd", case3Dir)
	if err != nil || !strings.Contains(out, "cli-positional-ok") {
		t.Fatalf("relay chat positional + trailing flags failed: err=%v\nout=%s", err, out)
	}
	mu.Lock()
	gotBodies := append([]string(nil), bodies...)
	mu.Unlock()
	if len(gotBodies) != 1 {
		t.Fatalf("expected exactly 1 LLM request for positional one-shot, got %d", len(gotBodies))
	}
	if !strings.Contains(gotBodies[0], "word1 word2 word3") || strings.Contains(gotBodies[0], "--cwd") {
		t.Fatalf("positional prompt or trailing flag parsing wrong: %s", gotBodies[0])
	}
	if _, err := os.Stat(filepath.Join(case3Dir, ".relay", "sessions")); err != nil {
		t.Fatalf("--cwd after positional prompt was not honored: %v", err)
	}

	// 4. Like pi/Claude, -p is a boolean non-interactive switch: positional words around it form the prompt.
	mu.Lock()
	bodies = nil
	mu.Unlock()
	out, err = run("", "chat", "pos", "-p", "explicit")
	if err != nil || !strings.Contains(out, "cli-positional-ok") {
		t.Fatalf("relay chat pos -p explicit should run one-shot, err=%v\nout=%s", err, out)
	}
	mu.Lock()
	gotBodies = append([]string(nil), bodies...)
	mu.Unlock()
	if len(gotBodies) != 1 || !strings.Contains(gotBodies[0], "pos explicit") {
		t.Fatalf("-p must combine positional words into one non-interactive prompt, got %d bodies: %v", len(gotBodies), gotBodies)
	}

	// 5. Explicit --prompt text combined with positional prompt is ambiguous and must fail (exit 2).
	cmd := exec.Command(bin, "chat", "pos", "--prompt", "explicit")
	cmd.Dir = tmp
	cmd.Env = baseEnv
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err == nil || stderr.String() == "" || !strings.Contains(stderr.String(), "cannot combine --prompt with positional prompt") {
		t.Fatalf("expected usage error for --prompt + positional prompt, err=%v stderr=%s", err, stderr.String())
	}
}
