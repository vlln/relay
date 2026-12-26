package integration_test

import (
	"bytes"
	"errors"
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
	"time"

	"relay/ext/compiler"
	"relay/tests/testutil"
)

func TestCLIHelpGroupingAndHelpTopics(t *testing.T) {
	bin := testutil.BuildRelay(t)
	run := func(args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Env = append(os.Environ(), "HOME="+t.TempDir())
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	exitCode := func(err error) int {
		if err == nil {
			return 0
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		return -1
	}

	out, err := run("help")
	if err != nil {
		t.Fatalf("relay help failed: %v\n%s", err, out)
	}
	for _, want := range []string{"Interactive & one-shot:", "Trace & profile (Relay-specific):", "relay help <command>", "resume", "exec"} {
		if !strings.Contains(out, want) {
			t.Fatalf("relay help missing %q:\n%s", want, out)
		}
	}

	for _, args := range [][]string{{"help", "chat"}, {"chat", "-h"}, {"chat", "--help"}} {
		out, err = run(args...)
		if exitCode(err) != 0 {
			t.Fatalf("%v expected exit 0, got %d:\n%s", args, exitCode(err), out)
		}
		for _, want := range []string{"Common options:", "Profile & tools:", "Runtime & compaction:", "-m, --model", "-C, --cd, --cwd", "--resume", "--session", "-c, --continue", "-p, --print", "--prompt <text>"} {
			if !strings.Contains(out, want) {
				t.Fatalf("%v help missing %q:\n%s", args, want, out)
			}
		}
		if strings.Contains(out, "Additional options:") || strings.Contains(out, "\n  -model ") {
			t.Fatalf("%v help has ungrouped/default-flat flags:\n%s", args, out)
		}
	}

	for _, args := range [][]string{
		{"help", "resume"}, {"resume", "-h"},
		{"help", "exec"}, {"exec", "--help"},
		{"help", "rpc"}, {"help", "build"}, {"help", "fork"},
		{"help", "project"}, {"help", "verify"}, {"help", "acp"},
	} {
		out, err = run(args...)
		if exitCode(err) != 0 || !strings.Contains(strings.ToLower(out), "usage") {
			t.Fatalf("%v expected help output + exit 0, got code=%d err=%v:\n%s", args, exitCode(err), err, out)
		}
	}

	out, err = run("help", "not-a-command")
	if exitCode(err) != 2 || !strings.Contains(out, "unknown help topic") {
		t.Fatalf("help not-a-command expected exit 2 + unknown topic, got code=%d out=%s", exitCode(err), out)
	}
}

func TestCLIShortModelAndWorkDirFlags(t *testing.T) {
	bin := testutil.BuildRelay(t)
	var mu sync.Mutex
	var bodies []string
	srv := newAnthropicMockServer(t, "short-flag-reply-ok", &mu, &bodies)

	tmp := t.TempDir()
	baseEnv := []string{
		"HOME=" + filepath.Join(tmp, "home"),
		"RELAY_HOME=" + filepath.Join(tmp, "relay-home"),
		"ANTHROPIC_API_KEY=test-key",
		"ANTHROPIC_BASE_URL=" + srv.URL,
		"PATH=" + os.Getenv("PATH"),
	}
	run := func(args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Dir = tmp
		cmd.Env = baseEnv
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	dir1 := filepath.Join(tmp, "work-c")
	out, err := run("chat", "multi word prompt", "-m", "anthropic/claude-test-short", "-C", dir1)
	if err != nil || !strings.Contains(out, "short-flag-reply-ok") {
		t.Fatalf("-m/-C run failed: err=%v\n%s", err, out)
	}
	mu.Lock()
	b0 := bodies[len(bodies)-1]
	mu.Unlock()
	if !strings.Contains(b0, "claude-test-short") || !strings.Contains(b0, "multi word prompt") {
		t.Fatalf("request body missing model override or prompt:\n%s", b0)
	}
	if _, err := os.Stat(filepath.Join(dir1, ".relay", "sessions")); err != nil {
		t.Fatalf("-C did not place sessions under target dir: %v", err)
	}

	dir2 := filepath.Join(tmp, "work-cd")
	out, err = run("-C", dir2, "-m", "anthropic/claude-test-cd2", "flag before prompt")
	if err != nil {
		t.Fatalf("--cd/-C before prompt failed: err=%v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir2, ".relay", "sessions")); err != nil {
		t.Fatalf("-C before prompt not honored: %v", err)
	}

	dir3 := filepath.Join(tmp, "work-long-cd")
	out, err = run("chat", "trailing cd prompt", "--cd", dir3)
	if err != nil {
		t.Fatalf("trailing --cd failed: err=%v\n%s", err, out)
	}
	mu.Lock()
	bLast := bodies[len(bodies)-1]
	mu.Unlock()
	if !strings.Contains(bLast, "trailing cd prompt") || strings.Contains(bLast, "--cd") {
		t.Fatalf("trailing --cd leaked into prompt: %s", bLast)
	}
	if _, err := os.Stat(filepath.Join(dir3, ".relay", "sessions")); err != nil {
		t.Fatalf("--cd not honored: %v", err)
	}
}

func TestCLISessionResumeAndExec(t *testing.T) {
	bin := testutil.BuildRelay(t)
	var mu sync.Mutex
	var bodies []string
	srv := newAnthropicMockServer(t, "resume-exec-reply-ok", &mu, &bodies)

	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "proj")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessionsRoot := filepath.Join(workDir, ".relay", "sessions")
	alphaDir := filepath.Join(sessionsRoot, "20260101-task-alpha")
	betaDir := filepath.Join(sessionsRoot, "20260102-task-beta")

	baseEnv := []string{
		"HOME=" + filepath.Join(tmp, "home"),
		"RELAY_HOME=" + filepath.Join(tmp, "relay-home"),
		"ANTHROPIC_API_KEY=test-key",
		"ANTHROPIC_BASE_URL=" + srv.URL,
		"PATH=" + os.Getenv("PATH"),
	}

	run := func(stdin string, args ...string) (string, string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Dir = workDir
		cmd.Env = baseEnv
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		return stdout.String(), stderr.String(), err
	}
	exitCode := func(err error) int {
		if err == nil {
			return 0
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		return -1
	}
	lastBody := func() string {
		mu.Lock()
		defer mu.Unlock()
		if len(bodies) == 0 {
			return ""
		}
		return bodies[len(bodies)-1]
	}
	setSessionMTime := func(dir string, tm time.Time) {
		for _, p := range []string{filepath.Join(dir, "manifest.json"), filepath.Join(dir, "records"), dir} {
			if _, err := os.Stat(p); err == nil {
				_ = os.Chtimes(p, tm, tm)
			}
		}
	}

	// Seed two named sessions with distinct conversation markers.
	for _, tc := range []struct{ dir, prompt string }{
		{alphaDir, "alpha-first-marker"},
		{betaDir, "beta-first-marker"},
	} {
		out, errOut, err := run("", "-p", tc.prompt, "--cwd", workDir, "--session", tc.dir)
		if err != nil {
			t.Fatalf("seed session %s failed: %v\nstdout=%s\nstderr=%s", tc.dir, err, out, errOut)
		}
	}
	baseT := time.Now().Add(-2 * time.Hour)
	setSessionMTime(alphaDir, baseT.Add(time.Hour)) // alpha is newest (now-1h)
	setSessionMTime(betaDir, baseT)                 // beta is older (now-2h)

	t.Run("resume flag by prefix index and session selector", func(t *testing.T) {
		_, errOut, err := run("", "--resume", "task-alpha", "-p", "alpha-followup-flag", "--cwd", workDir)
		if err != nil {
			t.Fatalf("--resume by name failed: %v\n%s", err, errOut)
		}
		body := lastBody()
		if !strings.Contains(body, "alpha-first-marker") || !strings.Contains(body, "alpha-followup-flag") || strings.Contains(body, "beta-first-marker") {
			t.Fatalf("--resume did not load alpha's history cleanly:\n%s", body)
		}
		items, err := compiler.ListSessions(sessionsRoot)
		if err != nil || len(items) != 2 {
			t.Fatalf("resume should reuse target session (2 sessions expected), got %d (err=%v)", len(items), err)
		}

		// Index 2 with alpha newest = beta session.
		_, errOut, err = run("", "--resume", "2", "-p", "resume-index-two-beta", "--cwd", workDir)
		if err != nil || !strings.Contains(lastBody(), "beta-first-marker") {
			t.Fatalf("--resume index 2 did not open beta: err=%v body=%s stderr=%s", err, lastBody(), errOut)
		}

		// --session with bare unique prefix also resolves existing session.
		_, errOut, err = run("", "--session", "task-beta", "-p", "session-name-beta", "--cwd", workDir)
		if err != nil || !strings.Contains(lastBody(), "beta-first-marker") || !strings.Contains(lastBody(), "session-name-beta") {
			t.Fatalf("--session by bare name failed: err=%v body=%s stderr=%s", err, lastBody(), errOut)
		}
	})

	t.Run("resume subcommand target latest and interactive", func(t *testing.T) {
		_, errOut, err := run("", "resume", "task-alpha", "--cwd", workDir, "-p", "resume-cmd-alpha")
		if err != nil || !strings.Contains(lastBody(), "alpha-first-marker") || !strings.Contains(lastBody(), "resume-cmd-alpha") {
			t.Fatalf("relay resume <target> failed: err=%v body=%s stderr=%s", err, lastBody(), errOut)
		}

		// Bare `relay resume` resumes most recent session (make beta newest).
		setSessionMTime(alphaDir, baseT)
		setSessionMTime(betaDir, baseT.Add(2*time.Hour))
		_, errOut, err = run("", "resume", "--cwd", workDir, "-p", "resume-cmd-latest")
		if err != nil || !strings.Contains(lastBody(), "beta-first-marker") || !strings.Contains(lastBody(), "resume-cmd-latest") {
			t.Fatalf("bare relay resume (latest) failed: err=%v body=%s stderr=%s", err, lastBody(), errOut)
		}

		// Interactive `relay resume <target>` with piped stdin.
		_, errOut, err = run("interactive-resume-marker\n/quit\n", "resume", "task-alpha", "--cwd", workDir)
		if err != nil || !strings.Contains(lastBody(), "alpha-first-marker") || !strings.Contains(lastBody(), "interactive-resume-marker") {
			t.Fatalf("interactive relay resume failed: err=%v body=%s stderr=%s", err, lastBody(), errOut)
		}
	})

	t.Run("resume and exec usage errors exit 2", func(t *testing.T) {
		cases := []struct {
			args    []string
			wantSub string
		}{
			{[]string{"--resume", "task-alpha", "-c", "-p", "x"}, "cannot combine --resume with -c/--continue"},
			{[]string{"--resume", "task-alpha", "--session", "./other", "-p", "x"}, "cannot combine --resume with --session"},
			{[]string{"--resume", "nonexistent-xyz", "-p", "x"}, "no session matching"},
			{[]string{"resume", "--last", "task-alpha"}, "cannot combine --last"},
		}
		for _, tc := range cases {
			_, errOut, err := run("", tc.args...)
			if exitCode(err) != 2 || !strings.Contains(errOut, tc.wantSub) {
				t.Errorf("%v: expected exit 2 containing %q, got code=%d stderr=%s", tc.args, tc.wantSub, exitCode(err), errOut)
			}
		}
		_, errOut, err := run("", "exec")
		if exitCode(err) != 2 || !strings.Contains(errOut, "-p/--print requires a prompt") {
			t.Errorf("bare relay exec with empty stdin expected exit 2, got code=%d stderr=%s", exitCode(err), errOut)
		}
	})

	t.Run("exec positional and stdin dash", func(t *testing.T) {
		mu.Lock()
		before := len(bodies)
		mu.Unlock()
		execDir := filepath.Join(tmp, "exec-work")
		out, errOut, err := run("", "exec", "exec-positional-ok", "--cwd", execDir)
		if err != nil || !strings.Contains(out, "resume-exec-reply-ok") || !strings.Contains(lastBody(), "exec-positional-ok") {
			t.Fatalf("relay exec positional failed: err=%v out=%s stderr=%s body=%s", err, out, errOut, lastBody())
		}
		_, errOut, err = run("exec-stdin-dash-ok\n", "exec", "-", "--cwd", execDir)
		if err != nil || !strings.Contains(lastBody(), "exec-stdin-dash-ok") {
			t.Fatalf("relay exec - stdin failed: err=%v body=%s stderr=%s", err, lastBody(), errOut)
		}
		mu.Lock()
		gotCalls := len(bodies) - before
		mu.Unlock()
		if gotCalls != 2 {
			t.Fatalf("expected exactly 2 LLM calls for two exec runs, got %d", gotCalls)
		}
	})
}

func newAnthropicMockServer(t *testing.T, replyText string, mu *sync.Mutex, bodies *[]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		*bodies = append(*bodies, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":3}}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", replyText)
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		fl.Flush()
	}))
	t.Cleanup(srv.Close)
	return srv
}
