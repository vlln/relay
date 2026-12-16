package boundary_test

import (
	"bytes"
	"context"
	"encoding/json"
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
	"unicode/utf8"

	cli "relay/ext/chat"
	"relay/ext/compiler"
	"relay/ext/runtime"
	"relay/internal/profile"
	"relay/internal/trace"
)

// TestPropertyConcurrentBuildAuto verifies 16-way concurrent zero-config profile
// compilation + caching into the same CacheRoot never races or exposes partial state.
func TestPropertyConcurrentBuildAuto(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	cacheRoot := filepath.Join(tmp, "cache")
	_ = os.MkdirAll(filepath.Join(home, ".relay"), 0o755)
	_ = os.WriteFile(filepath.Join(home, ".relay", "config.json"), []byte(`{"provider":{"protocol":"anthropic","base_url":"http://127.0.0.1:9","api_key_env":"TEST_KEY","model":"claude-sonnet-4-5"}}`), 0o644)
	_ = os.WriteFile(filepath.Join(tmp, "AGENTS.md"), []byte("CONCURRENT_RULE"), 0o644)

	const workers = 16
	var wg sync.WaitGroup
	results := make([]compiler.BuildResult, workers)
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, err := compiler.BuildAuto(compiler.AutoConfig{
				WorkDir:   tmp,
				HomeDir:   home,
				CacheRoot: cacheRoot,
			})
			results[idx] = res
			errs[idx] = err
			if err == nil {
				if _, lerr := profile.Load(res.OutDir); lerr != nil {
					errs[idx] = fmt.Errorf("profile.Load after BuildAuto: %w", lerr)
				}
			}
		}(i)
	}
	wg.Wait()

	fp0 := results[0].Fingerprint
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if results[i].Fingerprint != fp0 || results[i].OutDir != results[0].OutDir {
			t.Fatalf("worker %d mismatch: %+v vs %+v", i, results[i], results[0])
		}
	}
}

// TestPropertyAtRefsAdversarial tests adversarial @ref inputs (dirs, invalid UTF-8,
// oversized files, duplicates, empty @, quoted/punctuated paths).
func TestPropertyAtRefsAdversarial(t *testing.T) {
	bin := buildTestRelayBinary(t)
	tmp := t.TempDir()
	_ = os.MkdirAll(filepath.Join(tmp, "subdir"), 0o755)
	_ = os.WriteFile(filepath.Join(tmp, "ok.txt"), []byte("OK_REF_DATA"), 0o644)
	_ = os.WriteFile(filepath.Join(tmp, "bin.dat"), []byte{0xff, 0xfe, 0x00, 0x80}, 0o644)
	_ = os.WriteFile(filepath.Join(tmp, "big.txt"), bytes.Repeat([]byte("A"), 70*1024), 0o644)

	var lastBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		lastBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "c1",
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok"}}},
		})
	}))
	defer srv.Close()

	profDir := writeCLITestProfile(t, srv.URL)
	var out, errOut bytes.Buffer
	prompt := `check @ @"" @. @.. @subdir @missing.txt @bin.dat @big.txt @ok.txt (@ok.txt), @"ok.txt"`
	err := cli.RunChat(cli.ChatConfig{
		BinaryPath: bin,
		ProfileDir: profDir,
		SessionDir: filepath.Join(tmp, "sess"),
		WorkDir:    tmp,
		Prompt:     prompt,
		Out:        &out,
		ErrOut:     &errOut,
	})
	if err != nil {
		t.Fatalf("RunChat failed: %v\nstderr=%s", err, errOut.String())
	}
	if strings.Count(lastBody, "OK_REF_DATA") != 1 {
		t.Fatalf("expected ok.txt deduplicated to 1 occurrence, got count=%d", strings.Count(lastBody, "OK_REF_DATA"))
	}
	if !strings.Contains(lastBody, `omitted=\"binary file\"`) || !strings.Contains(lastBody, `exceeds 64KiB`) {
		t.Fatalf("expected binary & oversized omission markers, got body=%s", lastBody)
	}
	if !utf8.ValidString(lastBody) {
		t.Fatalf("provider request body is not valid UTF-8")
	}
}

// TestPropertyCLIContinueProfileContinuity tests end-to-end `relay chat` -> edit AGENTS.md -> `relay chat -c`
// to prove `-c` resumes with the session's original cached profile fingerprint without mismatch.
func TestPropertyCLIContinueProfileContinuity(t *testing.T) {
	bin := buildTestRelayBinary(t)
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	_ = os.MkdirAll(filepath.Join(home, ".relay"), 0o755)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "c1",
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok-cont"}}},
		})
	}))
	defer srv.Close()

	_ = os.WriteFile(filepath.Join(home, ".relay", "config.json"), []byte(fmt.Sprintf(`{"provider":{"protocol":"openai_chat","base_url":%q,"api_key_env":"OPENAI_API_KEY","model":"gpt-4o"}}`, srv.URL)), 0o644)
	_ = os.WriteFile(filepath.Join(tmp, "AGENTS.md"), []byte("V1_CONTEXT"), 0o644)

	runCLI := func(args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Env = append(os.Environ(), "HOME="+home, "OPENAI_API_KEY=k")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// 1. `-c` on empty workspace must fail cleanly with clear message.
	if out, err := runCLI("chat", "-cwd", tmp, "-c", "-p", "hi"); err == nil || !strings.Contains(out, "no previous session") {
		t.Fatalf("expected clear error on empty -c, err=%v out=%q", err, out)
	}

	// 2. First zero-config run creates session + cached profile.
	if out, err := runCLI("chat", "-cwd", tmp, "-p", "turn1"); err != nil {
		t.Fatalf("first zero-config chat failed: %v\nout=%s", err, out)
	}

	// 3. Mutate AGENTS.md (which would change BuildAuto fingerprint) and run `-c`.
	_ = os.WriteFile(filepath.Join(tmp, "AGENTS.md"), []byte("V2_CONTEXT_CHANGED"), 0o644)
	if out, err := runCLI("chat", "-cwd", tmp, "-c", "-p", "turn2"); err != nil {
		t.Fatalf("relay chat -c failed after AGENTS.md edit: %v\nout=%s", err, out)
	}
}

// TestPropertyFSAndShellInvariants probes edge cases in relay-tool-fs (empty files,
// binary files in grep, read_file offset beyond EOF) and runtime.
func TestPropertyFSAndShellInvariants(t *testing.T) {
	fsBin := filepath.Join(t.TempDir(), "relay-tool-fs")
	if out, err := exec.Command("go", "build", "-o", fsBin, "../../ext/relay-tool-fs").CombinedOutput(); err != nil {
		t.Fatalf("build relay-tool-fs: %v\n%s", err, out)
	}
	workDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(workDir, "empty.txt"), nil, 0o644)
	_ = os.WriteFile(filepath.Join(workDir, "two.txt"), []byte("line1\nline2\n"), 0o644)
	_ = os.WriteFile(filepath.Join(workDir, "bin.png"), []byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0x00}, 0o644)

	t.Setenv("RELAY_TOOL_FS", fsBin)
	reg := runtime.NewRegistry()
	reg.RegisterDefaultFS(5*time.Second, workDir)
	defer reg.Close()

	calls := []trace.Block{
		{Type: trace.BlockToolUse, ID: "1", Name: "read_file", Input: map[string]any{"path": "empty.txt"}},
		{Type: trace.BlockToolUse, ID: "2", Name: "read_file", Input: map[string]any{"path": "two.txt", "offset": 999}},
		{Type: trace.BlockToolUse, ID: "3", Name: "grep", Input: map[string]any{"pattern": "PNG"}},
		{Type: trace.BlockToolUse, ID: "4", Name: "edit_file", Input: map[string]any{"path": "two.txt", "old_string": "", "new_string": "x"}},
	}
	res, ab := reg.Execute(context.Background(), calls, nil, nil)
	if ab || len(res) != 4 {
		t.Fatalf("unexpected execute result: ab=%v len=%d", ab, len(res))
	}
	if res[0].IsError {
		t.Fatalf("reading empty.txt should succeed, got %#v", res[0])
	}
	if !res[3].IsError {
		t.Fatalf("edit_file with empty old_string must fail, got %#v", res[3])
	}
}
