package boundary_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	cli "relay/ext/chat"
	"relay/ext/compiler"
	"relay/ext/runtime"
	"relay/internal/profile"
	"relay/internal/provider"
	"relay/internal/trace"
)

// TestCoverageChatSlashCommandsAndHerdr exercises /help, /status, /tree, /compact,
// /checkout, invalid /fork recovery, and HERDR_SOCKET_PATH unix IPC in RunChat.
func TestCoverageChatSlashCommandsAndHerdr(t *testing.T) {
	bin := buildTestRelayBinary(t)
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

	profDir := writeCLITestProfile(t, srv.URL)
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

// TestCoverageCompilerExtendsCycleAndRuntimeExternalFile covers compiler `extends`
// inheritance + cycle rejection and runtime.LoadExternalFile.
func TestCoverageCompilerExtendsCycleAndRuntimeExternalFile(t *testing.T) {
	tmp := t.TempDir()
	baseDir := filepath.Join(tmp, "base")
	childDir := filepath.Join(tmp, "child")
	_ = os.MkdirAll(baseDir, 0o755)
	_ = os.MkdirAll(childDir, 0o755)

	_ = os.WriteFile(filepath.Join(baseDir, "manifest.json"), []byte(`{
  "version": 3,
  "name": "base",
  "provider": {"protocol":"openai_chat","base_url":"http://127.0.0.1:9","api_key_env":"K","model":"gpt-4o"}
}`), 0o644)
	_ = os.WriteFile(filepath.Join(baseDir, "system.md"), []byte("BASE_SYS\n"), 0o644)

	_ = os.WriteFile(filepath.Join(childDir, "manifest.json"), []byte(`{
  "extends": "../base",
  "name": "child",
  "tool_sets": ["fs"]
}`), 0o644)

	outDir := filepath.Join(tmp, "out")
	if _, err := compiler.Build(childDir, outDir); err != nil {
		t.Fatalf("Build with extends failed: %v", err)
	}
	prof, err := profile.Load(outDir)
	if err != nil || prof.Manifest.Name != "child" || !strings.Contains(prof.System, "BASE_SYS") {
		t.Fatalf("unexpected compiled child profile: %+v err=%v", prof, err)
	}

	// Cyclic extends must fail cleanly.
	_ = os.WriteFile(filepath.Join(baseDir, "manifest.json"), []byte(`{"extends": "../child"}`), 0o644)
	if _, err := compiler.Build(childDir, filepath.Join(tmp, "out-cyc")); err == nil || !strings.Contains(err.Error(), "cyclic extends") {
		t.Fatalf("expected cyclic extends error, got %v", err)
	}

	// runtime.LoadExternalFile valid + invalid.
	reg := runtime.NewRegistry()
	defer reg.Close()
	if err := reg.LoadExternalFile(filepath.Join(tmp, "missing.json")); err == nil {
		t.Fatal("expected error for missing external tools file")
	}
	extCfg := filepath.Join(tmp, "tools.json")
	_ = os.WriteFile(extCfg, []byte(`[{"name":"echo_tool","command":"cat","tools":["echo_tool"]}]`), 0o644)
	if err := reg.LoadExternalFile(extCfg); err != nil {
		t.Fatalf("LoadExternalFile valid failed: %v", err)
	}
}

// TestCoverageTraceCompactedColdOpenAndResponsesJSON covers compacted-tail cold open,
// PathToRoot prefix loading across compaction cut, SetBlobThreshold, and OpenAI Responses JSON fallback.
func TestCoverageTraceCompactedColdOpenAndResponsesJSON(t *testing.T) {
	tmp := t.TempDir()
	sessDir := filepath.Join(tmp, "sess")
	log, err := trace.OpenOrCreate(sessDir, "s1", "sha256:test")
	if err != nil {
		t.Fatal(err)
	}
	log.SetBlobThreshold(32)
	e1, err := log.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: strings.Repeat("x", 64)}}})
	if err != nil {
		t.Fatal(err)
	}
	e2, err := log.Append(trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockText, Text: "a1"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(trace.Entry{Type: trace.TypeCompaction, Summary: "sum", FirstKeptID: e2[0].ID}); err != nil {
		t.Fatal(err)
	}
	e3, err := log.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "after"}}})
	if err != nil {
		t.Fatal(err)
	}

	// Reopen cold to exercise tryLoadBranchCompactedTailLocked + PathToRoot prefix loading.
	reopened, err := trace.Open(sessDir)
	if err != nil {
		t.Fatalf("trace.Open compacted failed: %v", err)
	}
	fullPath := reopened.PathToRoot(e3[0].ID)
	if len(fullPath) != 4 || fullPath[0].ID != e1[0].ID {
		t.Fatalf("expected 4 entries from root via prefix load, got %d", len(fullPath))
	}

	// OpenAI Responses non-streaming JSON fallback.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "resp-1",
			"output": []any{
				map[string]any{
					"type": "message",
					"content": []any{
						map[string]any{"type": "output_text", "text": "ok-responses-json"},
					},
				},
			},
			"usage": map[string]any{"input_tokens": 3, "output_tokens": 2},
		})
	}))
	defer srv.Close()

	t.Setenv("RESP_KEY", "rk")
	profDir := filepath.Join(tmp, "prof-resp")
	_ = os.MkdirAll(profDir, 0o755)
	_ = os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(fmt.Sprintf(`{
  "version": 3,
  "name": "resp",
  "provider": {"protocol":"openai_responses","base_url":%q,"api_key_env":"RESP_KEY","model":"gpt-4o"}
}`, srv.URL)), 0o644)
	prof, err := profile.Load(profDir)
	if err != nil {
		t.Fatal(err)
	}
	client := provider.NewClient(prof)
	var out strings.Builder
	req := trace.ModelRequest{Messages: []trace.ModelMessage{{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "hi"}}}}}
	res, err := client.Stream(context.Background(), req, func(ev provider.Delta) {
		if ev.BlockType == trace.BlockText {
			out.WriteString(ev.Text)
		}
	})
	if err != nil {
		t.Fatalf("OpenAI Responses JSON stream failed: %v", err)
	}
	if !strings.Contains(out.String(), "ok-responses-json") || res.Usage.Input != 3 {
		t.Fatalf("unexpected responses JSON result: out=%q usage=%+v", out.String(), res.Usage)
	}
}
