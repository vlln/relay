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
	"relay/tests/testutil"
	"strings"
	"sync"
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
	if !seenDenied.Load() || !strings.Contains(errOut.String(), `[approve] allow bash (command="echo hi")?`) || !strings.Contains(out.String(), "ok-denied") {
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
	// macOS limits sockaddr_un sun_path to 104 bytes; t.TempDir() embeds the
	// long test name and overflows it. Keep the socket in a short-lived,
	// short-named directory while tmp continues to hold session fixtures.
	sockDir, err := os.MkdirTemp("", "h")
	if err != nil {
		t.Fatalf("socket dir: %v", err)
	}
	defer os.RemoveAll(sockDir)
	sockPath := filepath.Join(sockDir, "s")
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
		cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "RELAY_HOME="+filepath.Join(home, ".relay"), "OPENAI_API_KEY=k")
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

func TestChatUX_SlashCommandValidationAndRecovery(t *testing.T) {
	bin := testutil.BuildRelay(t)
	var seenPrompts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seenPrompts = append(seenPrompts, string(b))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "c_ux",
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok-alive"}}},
		})
	}))
	defer srv.Close()

	profDir := testutil.WriteCLITestProfile(t, srv.URL)
	var out, errOut bytes.Buffer
	in := strings.NewReader("/checkout\n/fork\n/hlep\n/checkout nonexistent-id\n//escaped\n/quit\n")
	err := cli.RunChat(cli.ChatConfig{
		BinaryPath: bin,
		ProfileDir: profDir,
		SessionDir: filepath.Join(t.TempDir(), "s-ux"),
		In:         in,
		Out:        &out,
		ErrOut:     &errOut,
	})
	if err != nil {
		t.Fatalf("RunChat exited with error on recoverable slash commands: %v\nerr=%s", err, errOut.String())
	}
	if len(seenPrompts) != 1 {
		t.Fatalf("expected only //escaped to reach LLM (1 request), got %d requests", len(seenPrompts))
	}
	if !strings.Contains(seenPrompts[0], "/escaped") {
		t.Fatalf("expected //escaped to unescape to /escaped, got: %s", seenPrompts[0])
	}
	if !strings.Contains(out.String(), "[chat] usage: /checkout") || !strings.Contains(out.String(), "[chat] usage: /fork") {
		t.Fatalf("expected usage hints for bare /checkout and /fork, out=%q", out.String())
	}
	if !strings.Contains(errOut.String(), `[chat] unknown command "/hlep"`) {
		t.Fatalf("expected unknown command hint, err=%q", errOut.String())
	}
	if !strings.Contains(errOut.String(), "[error:not_found] checkout target") || !strings.Contains(out.String(), "ok-alive") {
		t.Fatalf("expected recoverable checkout error and continued session, out=%q err=%q", out.String(), errOut.String())
	}
}

func TestChatUX_ThinkingToolCallStreamingAndToolErrorVisibility(t *testing.T) {
	bin := testutil.BuildRelay(t)
	var step atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":10}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"hmm\"}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tc1\",\"name\":\"read_file\",\"input\":{}}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"/nonexistent/ux_missing.txt\\\"}\"}}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":5}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			return
		}
		testutil.WriteAnthropicTextSSE(w, "m2", 12, 4, "handled missing file")
	}))
	defer srv.Close()

	profDir := filepath.Join(t.TempDir(), "prof-anth")
	_ = os.MkdirAll(profDir, 0o755)
	_ = os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(fmt.Sprintf(`{
  "version": 3,
  "name": "anth-ux",
  "provider": {"protocol":"anthropic","base_url":%q,"model":"claude-test"},
  "tools": [{"name":"read_file","description":"read","parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}}]
}`, srv.URL)), 0o644)

	var out, errOut bytes.Buffer
	err := cli.RunChat(cli.ChatConfig{
		BinaryPath: bin,
		ProfileDir: profDir,
		SessionDir: filepath.Join(t.TempDir(), "s-stream"),
		Prompt:     "read missing",
		Out:        &out,
		ErrOut:     &errOut,
	})
	if err != nil {
		t.Fatalf("RunChat failed: %v\nerr=%s", err, errOut.String())
	}
	errStr := errOut.String()
	for _, want := range []string{"[thinking...]", "[call:read_file]", "[tool:read_file]", "[tool:read_file] error:"} {
		if !strings.Contains(errStr, want) {
			t.Fatalf("expected %q in stderr, got:\n%s", want, errStr)
		}
	}
	if strings.TrimSpace(out.String()) != "handled missing file" {
		t.Fatalf("expected clean stdout with only assistant text, got: %q", out.String())
	}
}

func TestCLI_ContinueWithDifferentModelAutoForks(t *testing.T) {
	bin := testutil.BuildRelay(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(r.URL.Path, "/v1/messages") {
			testutil.WriteAnthropicTextSSE(w, "m_anth", 5, 3, "anth-ok")
			return
		}
		fmt.Fprint(w, "data: {\"id\":\"oa_1\",\"choices\":[{\"delta\":{\"content\":\"oa-ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	workDir := t.TempDir()
	t.Setenv("ANTHROPIC_API_KEY", "ak")
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
	t.Setenv("OPENAI_API_KEY", "ok")
	t.Setenv("OPENAI_BASE_URL", srv.URL)

	// Run 1: zero-config Anthropic session
	cmd1 := exec.Command(bin, "chat", "--cwd", workDir, "--model", "anthropic/claude-sonnet-4-5", "-p", "hello")
	out1, err := cmd1.CombinedOutput()
	if err != nil {
		t.Fatalf("run1 failed: %v\n%s", err, out1)
	}

	// Run 2: continue (-c) while switching to OpenAI model -> must auto-fork cleanly without fingerprint mismatch
	cmd2 := exec.Command(bin, "chat", "--cwd", workDir, "-c", "--model", "openai/gpt-4o", "-p", "follow up")
	out2, err := cmd2.CombinedOutput()
	if err != nil {
		t.Fatalf("run2 (-c --model openai/gpt-4o) failed: %v\n%s", err, out2)
	}
	if !strings.Contains(string(out2), "oa-ok") || !strings.Contains(string(out2), "forked session=") {
		t.Fatalf("expected auto-fork and oa-ok output, got:\n%s", out2)
	}
}

func TestHerdrBlockedStateSeqAndResumeArgv(t *testing.T) {
	t.Setenv("RELAY_TOOL_SHELL", testutil.BuildShell(t))
	bin := testutil.BuildRelay(t)
	tmp := t.TempDir()

	sockDir, err := os.MkdirTemp("", "hb")
	if err != nil {
		t.Fatalf("socket dir: %v", err)
	}
	defer os.RemoveAll(sockDir)
	sockPath := filepath.Join(sockDir, "s")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	type herdrMsg struct {
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	var mu sync.Mutex
	var msgs []herdrMsg
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var buf [2048]byte
			n, _ := conn.Read(buf[:])
			if n > 0 {
				var m herdrMsg
				if json.Unmarshal(bytes.TrimSpace(buf[:n]), &m) == nil {
					mu.Lock()
					msgs = append(msgs, m)
					mu.Unlock()
				}
			}
			_, _ = conn.Write([]byte("{}\n"))
			_ = conn.Close()
		}
	}()
	t.Setenv("HERDR_SOCKET_PATH", sockPath)
	t.Setenv("HERDR_PANE_ID", "pane-42")

	var step atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "c1",
				"choices": []any{map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []any{map[string]any{
							"id":       "tc_1",
							"type":     "function",
							"function": map[string]any{"name": "bash", "arguments": `{"command":"echo herdr-ok"}`},
						}},
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "c2",
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "all-done"}}},
		})
	}))
	defer srv.Close()

	profDir := testutil.WriteCLITestProfile(t, srv.URL)
	sessDir := filepath.Join(tmp, "sess-herdr")
	var out, errOut bytes.Buffer
	in := strings.NewReader("run bash\ny\n/quit\n")

	err = cli.RunChat(cli.ChatConfig{
		BinaryPath:  bin,
		ProfileDir:  profDir,
		SessionDir:  sessDir,
		WorkDir:     tmp,
		ApproveMode: "ask",
		In:          in,
		Out:         &out,
		ErrOut:      &errOut,
	})
	if err != nil {
		t.Fatalf("RunChat failed: %v\nstderr=%s", err, errOut.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(msgs) < 5 {
		t.Fatalf("expected >= 5 Herdr RPC messages, got %d: %#v", len(msgs), msgs)
	}
	var prevSeq int64
	sawBlocked, sawResume, sawRelease := false, false, false
	for _, m := range msgs {
		seqF, ok := m.Params["seq"].(float64)
		if !ok || int64(seqF) <= prevSeq {
			t.Fatalf("expected strictly increasing seq, prev=%d got=%v in %#v", prevSeq, m.Params["seq"], m)
		}
		prevSeq = int64(seqF)
		if m.Method == "pane.report_agent" {
			if m.Params["state"] == "blocked" {
				if msg, _ := m.Params["message"].(string); strings.Contains(msg, "bash") {
					sawBlocked = true
				}
			}
			if argv, ok := m.Params["resume_argv"].([]any); ok && len(argv) >= 4 && argv[0] == "relay" && argv[1] == "chat" {
				if m.Params["agent_session_id"] == "sess-herdr" {
					sawResume = true
				}
			}
		}
		if m.Method == "pane.release_agent" {
			sawRelease = true
		}
	}
	if !sawBlocked {
		t.Fatalf("expected blocked state with bash message in Herdr RPCs: %#v", msgs)
	}
	if !sawResume {
		t.Fatalf("expected agent_session_id and resume_argv in Herdr RPCs: %#v", msgs)
	}
	if !sawRelease {
		t.Fatalf("expected pane.release_agent on exit: %#v", msgs)
	}
}
