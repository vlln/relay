package chat_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"relay/tests/boundary/testutil"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	cli "relay/ext/chat"
	"relay/ext/compiler"
)

func TestChatTreeAndFork(t *testing.T) {
	bin := testutil.BuildRelay(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "c1",
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 3, "total_tokens": 13},
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "pong"}}},
		})
	}))
	defer srv.Close()

	profDir := testutil.WriteCLITestProfile(t, srv.URL)
	sessDir := filepath.Join(t.TempDir(), "s1")
	forkedDir := filepath.Join(t.TempDir(), "s2-forked")

	var out, errOut bytes.Buffer
	in := strings.NewReader("ping\n/tree\n/fork " + profDir + " " + forkedDir + "\n/quit\n")
	err := cli.RunChat(cli.ChatConfig{
		BinaryPath: bin,
		ProfileDir: profDir,
		SessionDir: sessDir,
		In:         in,
		Out:        &out,
		ErrOut:     &errOut,
	})
	if err != nil {
		t.Fatalf("RunChat failed: %v\nstderr=%s", err, errOut.String())
	}
	got := out.String()
	if !strings.Contains(got, "[tree] session=") || !strings.Contains(got, "<- HEAD") {
		t.Fatalf("expected /tree output, got: %s", got)
	}
	if !strings.Contains(got, "[forked] session=") {
		t.Fatalf("expected /fork output, got: %s", got)
	}
	if _, err := os.Stat(filepath.Join(forkedDir, "manifest.json")); err != nil {
		t.Fatalf("expected forked session manifest.json: %v", err)
	}
}

func TestChatApprovalAsk(t *testing.T) {
	bin := testutil.BuildRelay(t)
	var step atomic.Int32
	var seenDenied atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), "permission_denied") {
			seenDenied.Store(true)
		}
		n := step.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "a1",
				"choices": []any{map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []any{map[string]any{
							"id":       "tc1",
							"type":     "function",
							"function": map[string]any{"name": "bash", "arguments": `{"command":"echo hi"}`},
						}},
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "a2",
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok-denied"}}},
		})
	}))
	defer srv.Close()

	// Declare bash in profile manifest
	profDir := testutil.WriteCLITestProfile(t, srv.URL)
	var out, errOut bytes.Buffer
	in := strings.NewReader("run bash\nn\n/quit\n")
	err := cli.RunChat(cli.ChatConfig{
		BinaryPath:  bin,
		ProfileDir:  profDir,
		SessionDir:  filepath.Join(t.TempDir(), "s"),
		ApproveMode: "ask",
		In:          in,
		Out:         &out,
		ErrOut:      &errOut,
	})
	if err != nil {
		t.Fatalf("RunChat failed: %v\nstderr=%s", err, errOut.String())
	}
	if !seenDenied.Load() || !strings.Contains(errOut.String(), "[approve] allow bash?") || !strings.Contains(out.String(), "ok-denied") {
		t.Fatalf("expected interactive denial flow, seenDenied=%v out=%q err=%q", seenDenied.Load(), out.String(), errOut.String())
	}
}

func TestChatAtFileMediaSessionsAndModelSwitch(t *testing.T) {
	bin := testutil.BuildRelay(t)
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "notes.txt"), []byte("SECRET_NOTE_CONTENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	pngBytes := []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
		0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
		0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
		0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
		0x42, 0x60, 0x82,
	}
	if err := os.WriteFile(filepath.Join(workDir, "pixel.png"), pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	var seenNote, seenImage, seenOpenAI atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body := string(b)
		if strings.Contains(body, "SECRET_NOTE_CONTENT") {
			seenNote.Store(true)
		}
		if strings.Contains(body, "image/png") {
			seenImage.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "chat/completions") {
			seenOpenAI.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "oai-1",
				"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok-openai"}}},
			})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"ant-1\",\"usage\":{\"input_tokens\":10}}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok-anthropic\"}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n")
		_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	t.Setenv("TEST_KEY", "k")
	t.Setenv("OPENAI_API_KEY", "k2")
	t.Setenv("OPENAI_BASE_URL", srv.URL)

	srcProf := filepath.Join(workDir, "src-prof")
	outProf := filepath.Join(workDir, "out-prof")
	_ = os.MkdirAll(srcProf, 0o755)
	manifest := fmt.Sprintf(`{
  "version": 3,
  "name": "mm",
  "provider": {
    "protocol": "anthropic",
    "base_url": %q,
    "api_key_env": "TEST_KEY",
    "model": "claude-sonnet-4-5",
    "modalities": ["text/*", "image/*"]
  },
  "options": {"max_tokens": 512}
}`, srv.URL)
	_ = os.WriteFile(filepath.Join(srcProf, "manifest.json"), []byte(manifest), 0o644)
	if _, err := compiler.Build(srcProf, outProf); err != nil {
		t.Fatalf("compiler.Build: %v", err)
	}

	sessDir := filepath.Join(workDir, ".relay", "sessions", "s1")
	var out, errOut bytes.Buffer
	in := strings.NewReader("inspect @notes.txt and @pixel.png\n/sessions\n/model openai_chat/gpt-4o\nhello after switch\n/quit\n")
	err := cli.RunChat(cli.ChatConfig{
		BinaryPath: bin,
		ProfileDir: outProf,
		SessionDir: sessDir,
		WorkDir:    workDir,
		In:         in,
		Out:        &out,
		ErrOut:     &errOut,
	})
	if err != nil {
		t.Fatalf("RunChat failed: %v\nstderr=%s", err, errOut.String())
	}
	if !seenNote.Load() || !seenImage.Load() || !seenOpenAI.Load() {
		t.Fatalf("expected note=%v image=%v openai=%v; out=%q err=%q",
			seenNote.Load(), seenImage.Load(), seenOpenAI.Load(), out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "[sessions]") || !strings.Contains(out.String(), "* s1") {
		t.Fatalf("expected /sessions output, got %q", out.String())
	}
	if !strings.Contains(out.String(), "[model] switched=openai_chat/gpt-4o") || !strings.Contains(out.String(), "ok-openai") {
		t.Fatalf("expected /model switch output, got %q", out.String())
	}
	blobEntries, err := os.ReadDir(filepath.Join(sessDir, "blobs"))
	if err != nil || len(blobEntries) == 0 {
		t.Fatalf("expected CAS blob for @pixel.png in blobs/, err=%v entries=%v", err, blobEntries)
	}
}

// TestCoverageChatSlashCommandsAndHerdr exercises /help, /status, /tree, /compact,
// /checkout, invalid /fork recovery, and HERDR_SOCKET_PATH unix IPC in RunChat.
func TestCoverageChatSlashCommandsAndHerdr(t *testing.T) {
	bin := testutil.BuildRelay(t)
	tmp := t.TempDir()

	// Start a mock Herdr unix socket server to verify pane.report_agent & pane.release_agent.
	sockPath := filepath.Join(tmp, "herdr.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()
	var herdrHits atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			herdrHits.Add(1)
			var buf [512]byte
			_, _ = conn.Read(buf[:])
			_, _ = conn.Write([]byte("{}\n"))
			_ = conn.Close()
		}
	}()
	t.Setenv("HERDR_SOCKET_PATH", sockPath)
	t.Setenv("HERDR_PANE_ID", "pane-1")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "c1",
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok-cmd"}}},
		})
	}))
	defer srv.Close()

	profDir := testutil.WriteCLITestProfile(t, srv.URL)
	sessDir := filepath.Join(tmp, "sess")
	var out, errOut bytes.Buffer
	in := strings.NewReader(strings.Join([]string{
		"/help",
		"/status",
		"hello",
		"/tree",
		"/compact manual summary",
		"/checkout root",
		"/fork only-one-arg",
		"/quit",
	}, "\n") + "\n")

	err = cli.RunChat(cli.ChatConfig{
		BinaryPath: bin,
		ProfileDir: profDir,
		SessionDir: sessDir,
		WorkDir:    tmp,
		In:         in,
		Out:        &out,
		ErrOut:     &errOut,
	})
	if err != nil {
		t.Fatalf("RunChat failed: %v\nstderr=%s", err, errOut.String())
	}
	gotOut := out.String()
	for _, want := range []string{"[chat] commands:", "[status]", "[tree]", "[checkout] branch=", "usage: /fork"} {
		if !strings.Contains(gotOut, want) {
			t.Fatalf("missing %q in chat output:\n%s", want, gotOut)
		}
	}
	if !strings.Contains(errOut.String(), "[compact] first_kept_id=") {
		t.Fatalf("expected [compact] ack on stderr, got %q", errOut.String())
	}
	if herdrHits.Load() < 2 {
		t.Fatalf("expected herdr unix RPC calls, got %d", herdrHits.Load())
	}
}

// TestPropertyAtRefsAdversarial tests adversarial @ref inputs (dirs, invalid UTF-8,
// oversized files, duplicates, empty @, quoted/punctuated paths).
func TestPropertyAtRefsAdversarial(t *testing.T) {
	bin := testutil.BuildRelay(t)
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

	profDir := testutil.WriteCLITestProfile(t, srv.URL)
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
	bin := testutil.BuildRelay(t)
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
