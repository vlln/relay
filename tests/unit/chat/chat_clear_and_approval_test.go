package chat_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	cli "relay/ext/chat"
	"relay/ext/store"
	"relay/tests/testutil"
)

func TestChatClearStartsFreshSessionWithoutHistory(t *testing.T) {
	bin := testutil.BuildRelay(t)
	t.Setenv("TEST_KEY", "test-key")

	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "c_clear",
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok-clear"}}},
		})
	}))
	defer srv.Close()

	profDir := testutil.WriteCLITestProfile(t, srv.URL)
	sessionsRoot := filepath.Join(t.TempDir(), ".relay", "sessions")
	sessDir := filepath.Join(sessionsRoot, "s1")
	var out, errOut bytes.Buffer
	in := strings.NewReader("remember marker-secret-xyz\n/clear\nsecond turn\n/quit\n")

	err := cli.RunChat(cli.ChatConfig{
		BinaryPath: bin,
		ProfileDir: profDir,
		SessionDir: sessDir,
		WorkDir:    filepath.Dir(filepath.Dir(sessionsRoot)),
		In:         in,
		Out:        &out,
		ErrOut:     &errOut,
	})
	if err != nil {
		t.Fatalf("RunChat failed: %v\nstderr=%s", err, errOut.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("expected 2 LLM requests, got %d", len(bodies))
	}
	if !strings.Contains(bodies[0], "marker-secret-xyz") {
		t.Fatalf("first request missing turn-1 marker: %s", bodies[0])
	}
	if strings.Contains(bodies[1], "marker-secret-xyz") {
		t.Fatalf("/clear did NOT clear conversation context; second request still contains marker:\n%s", bodies[1])
	}
	if !strings.Contains(out.String(), "[clear] new session=") || !strings.Contains(out.String(), "(fresh context)") {
		t.Fatalf("missing fresh-session confirmation in output: %q", out.String())
	}

	entries, err := os.ReadDir(sessionsRoot)
	if err != nil || len(entries) != 2 {
		t.Fatalf("expected original session preserved + 1 new session dir, entries=%v err=%v", entries, err)
	}
	var newDir string
	for _, e := range entries {
		if e.Name() != "s1" {
			newDir = filepath.Join(sessionsRoot, e.Name())
		}
	}
	l, err := store.Open(newDir)
	if err != nil {
		t.Fatalf("open new session: %v", err)
	}
	defer l.Close()
	if got := len(l.PathToRoot(l.ActiveLeafID())); got < 2 {
		t.Fatalf("new session should contain the post-clear turn (>=2 entries), got %d", got)
	}
}

func TestChatApproveAlwaysScopesToExactCommand(t *testing.T) {
	bin := testutil.BuildRelay(t)
	t.Setenv("RELAY_TOOL_SHELL", testutil.BuildShell(t))
	t.Setenv("TEST_KEY", "test-key")

	var step atomic.Int32
	var lastBody atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		lastBody.Store(string(b))
		n := step.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1, 3, 5:
			cmd := "echo AAA_ONE"
			id := "tc1"
			if n == 3 {
				id = "tc2"
			}
			if n == 5 {
				cmd, id = "echo BBB_TWO", "tc3"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "c_tool",
				"choices": []any{map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []any{map[string]any{
							"id": id, "type": "function",
							"function": map[string]any{"name": "bash", "arguments": `{"command":"` + cmd + `"}`},
						}},
					},
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "c_done",
				"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "turn-done"}}},
			})
		}
	}))
	defer srv.Close()

	profDir := testutil.WriteCLITestProfile(t, srv.URL)
	var out, errOut bytes.Buffer
	// Non-TTY scanner is shared by the main loop and approval prompts.
	in := strings.NewReader("first\nalways\nsecond\nthird\ny\n/quit\n")

	err := cli.RunChat(cli.ChatConfig{
		BinaryPath:  bin,
		ProfileDir:  profDir,
		SessionDir:  filepath.Join(t.TempDir(), "sess"),
		WorkDir:     t.TempDir(),
		ApproveMode: "ask",
		In:          in,
		Out:         &out,
		ErrOut:      &errOut,
	})
	if err != nil {
		t.Fatalf("RunChat failed: %v\nstderr=%s", err, errOut.String())
	}

	if got := strings.Count(errOut.String(), "[approve] allow bash"); got != 2 {
		t.Fatalf("expected 2 approval prompts (same command must reuse 'always', new command must ask), got %d\nstderr:\n%s", got, errOut.String())
	}
	if !strings.Contains(errOut.String(), "auto-allow for this session only: bash echo AAA_ONE") {
		t.Fatalf("expected scope confirmation on stderr:\n%s", errOut.String())
	}
	var payload struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(lastBody.Load().(string)), &payload); err != nil {
		t.Fatalf("decode last request: %v", err)
	}
	var toolContents []string
	for _, m := range payload.Messages {
		if m.Role == "tool" {
			toolContents = append(toolContents, m.Content)
		}
	}
	joined := strings.Join(toolContents, "\n")
	if len(toolContents) != 3 || strings.Contains(joined, "denied") || !strings.Contains(joined, "AAA_ONE") || !strings.Contains(joined, "BBB_TWO") {
		t.Fatalf("expected 3 executed bash results (AAA_ONE twice, BBB_TWO once, no denials), got %q", toolContents)
	}
	if strings.Count(joined, "AAA_ONE") < 2 {
		t.Fatalf("expected repeated AAA_ONE executions in tool results: %q", toolContents)
	}
}
