package integration_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"relay/tests/testutil"
)

func TestCLIPrintFlagAndStdinPrompt(t *testing.T) {
	bin := testutil.BuildRelay(t)
	var mu sync.Mutex
	var bodies []string
	srv := newAnthropicMockServer(t, "print-stdin-reply-ok", &mu, &bodies)

	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	baseEnv := []string{
		"HOME=" + filepath.Join(tmp, "home"),
		"RELAY_HOME=" + filepath.Join(tmp, "relay-home"),
		"ANTHROPIC_API_KEY=test-key",
		"ANTHROPIC_BASE_URL=" + srv.URL,
		"PATH=" + os.Getenv("PATH"),
	}

	type result struct {
		out     string
		errOut  string
		err     error
		code    int
		calls   int
		lastReq string
	}

	runWithStdin := func(stdin io.Reader, args ...string) result {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Dir = workDir
		cmd.Env = baseEnv
		if stdin != nil {
			cmd.Stdin = stdin
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		mu.Lock()
		before := len(bodies)
		mu.Unlock()
		err := cmd.Run()
		mu.Lock()
		after := len(bodies)
		lastReq := ""
		if after > before {
			lastReq = bodies[after-1]
		}
		mu.Unlock()
		code := 0
		if err != nil {
			code = -1
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
			}
		}
		if ctx.Err() != nil {
			t.Fatalf("command timed out (possible unexpected REPL hang): %v\nstdout=%s\nstderr=%s", args, stdout.String(), stderr.String())
		}
		return result{out: stdout.String(), errOut: stderr.String(), err: err, code: code, calls: after - before, lastReq: lastReq}
	}
	// run executes with piped stdin content (empty string = closed empty pipe).
	run := func(stdinContent string, args ...string) result {
		return runWithStdin(strings.NewReader(stdinContent), args...)
	}

	t.Run("bare -p and --print read piped stdin", func(t *testing.T) {
		r := run("prompt from bare -p\n", "-p")
		if r.code != 0 || !strings.Contains(r.out, "print-stdin-reply-ok") || !strings.Contains(r.lastReq, "prompt from bare -p") {
			t.Fatalf("bare relay -p with stdin failed: code=%d err=%v out=%s errOut=%s req=%s", r.code, r.err, r.out, r.errOut, r.lastReq)
		}
		if r.calls != 1 {
			t.Fatalf("expected 1 LLM call for bare -p, got %d", r.calls)
		}

		// -p must not swallow --model and its value.
		r = run("stdin text with model flag\n", "-p", "--model", "anthropic/claude-stdin-model")
		if r.code != 0 || !strings.Contains(r.lastReq, "claude-stdin-model") || !strings.Contains(r.lastReq, "stdin text with model flag") || strings.Contains(r.lastReq, "--model") {
			t.Fatalf("-p swallowed flags or missed stdin: code=%d req=%s errOut=%s", r.code, r.lastReq, r.errOut)
		}

		// --print alias + `-` stdin marker.
		r = run("dash marker stdin\n", "--print", "-")
		if r.code != 0 || !strings.Contains(r.lastReq, "dash marker stdin") {
			t.Fatalf("--print - with stdin failed: code=%d req=%s errOut=%s", r.code, r.lastReq, r.errOut)
		}
	})

	t.Run("explicit prompts ignore stdin and keep backwards compatibility", func(t *testing.T) {
		r := run("stdin that must NOT be used", "-p", "inline after p")
		if r.code != 0 || !strings.Contains(r.lastReq, "inline after p") || strings.Contains(r.lastReq, "stdin that must NOT be used") {
			t.Fatalf("-p <prompt> failed: code=%d req=%s errOut=%s", r.code, r.lastReq, r.errOut)
		}

		r = run("", "positional words", "-p", "--thinking", "low")
		if r.code != 0 || !strings.Contains(r.lastReq, "positional words") || strings.Contains(r.lastReq, "--thinking") {
			t.Fatalf("positional words -p failed: code=%d req=%s errOut=%s", r.code, r.lastReq, r.errOut)
		}

		r = run("", "-p", "--", "-starts-with-dash")
		if r.code != 0 || !strings.Contains(r.lastReq, "-starts-with-dash") {
			t.Fatalf("-p -- -dash failed: code=%d req=%s errOut=%s", r.code, r.lastReq, r.errOut)
		}

		// Legacy --prompt string flag still works on its own.
		r = run("", "--prompt", "legacy prompt flag")
		if r.code != 0 || !strings.Contains(r.lastReq, "legacy prompt flag") {
			t.Fatalf("--prompt legacy form failed: code=%d req=%s errOut=%s", r.code, r.lastReq, r.errOut)
		}
	})

	t.Run("print combined with session continuation", func(t *testing.T) {
		seed := run("", "-p", "seed before -c -p", "--cwd", workDir)
		if seed.code != 0 {
			t.Fatalf("seed failed: %s", seed.errOut)
		}
		// `relay -c -p` (flags only, no positional prompt) must read stdin and continue the session.
		r := run("stdin followup after -c\n", "-c", "-p", "--cwd", workDir)
		if r.code != 0 || !strings.Contains(r.lastReq, "seed before -c -p") || !strings.Contains(r.lastReq, "stdin followup after -c") {
			t.Fatalf("-c -p with stdin failed: code=%d req=%s errOut=%s", r.code, r.lastReq, r.errOut)
		}

		// `relay resume -p <prompt>`: first positional is not a session name -> prompt on latest session.
		r = run("", "resume", "-p", "resume prompt words", "--cwd", workDir)
		if r.code != 0 || !strings.Contains(r.lastReq, "seed before -c -p") || !strings.Contains(r.lastReq, "resume prompt words") {
			t.Fatalf("relay resume -p <prompt words> failed: code=%d req=%s errOut=%s", r.code, r.lastReq, r.errOut)
		}

		// `relay resume -p` with no positional words -> latest session + piped stdin.
		r = run("resume latest via stdin", "resume", "-p", "--cwd", workDir)
		if r.code != 0 || !strings.Contains(r.lastReq, "resume prompt words") || !strings.Contains(r.lastReq, "resume latest via stdin") {
			t.Fatalf("relay resume -p with stdin failed: code=%d req=%s errOut=%s", r.code, r.lastReq, r.errOut)
		}
	})

	t.Run("error cases exit 2 without LLM calls or hangs", func(t *testing.T) {
		// Empty pipe stdin + bare -p -> usage error.
		r := run("", "-p")
		if r.code != 2 || !strings.Contains(r.errOut, "-p/--print requires a prompt") || r.calls != 0 {
			t.Fatalf("bare -p with empty stdin should exit 2: code=%d calls=%d errOut=%s", r.code, r.calls, r.errOut)
		}
		// Char device stdin (like /dev/null or a terminal) must never block waiting for input.
		devNull, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		defer devNull.Close()
		r = runWithStdin(devNull, "-p")
		if r.code != 2 || r.calls != 0 {
			t.Fatalf("bare -p with char-device stdin should exit 2 without hanging: code=%d errOut=%s", r.code, r.errOut)
		}
		// Ambiguous --prompt + positional prompt.
		r = run("", "pos prompt", "--prompt", "explicit")
		if r.code != 2 || !strings.Contains(r.errOut, "cannot combine --prompt with positional prompt") || r.calls != 0 {
			t.Fatalf("ambiguous --prompt + positional should exit 2: code=%d errOut=%s", r.code, r.errOut)
		}
	})
}
