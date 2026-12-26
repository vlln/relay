package session_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"relay/ext/compiler"
	"relay/ext/hooks"
	"relay/ext/rpcclient"
	"relay/ext/runtime"
	"relay/ext/session"
	"relay/ext/store"
	"relay/internal/trace"
	"relay/tests/testutil"
)

func TestSessionHostTurnCallbackOrderHooksAndNestedAgents(t *testing.T) {
	testutil.SkipIfWindowsNoShell(t, "hook commands use POSIX sh syntax")
	relayBin := testutil.BuildRelay(t)
	workDir := t.TempDir()
	subDir := filepath.Join(workDir, "pkg")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "AGENTS.md"), []byte("SUBDIR_RULE_42"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "hello.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Write a Layer 2 pre_tool_use + post_tool_use + turn_end hook config.
	hookLog := filepath.Join(t.TempDir(), "hooks.log")
	relayCfgDir := filepath.Join(workDir, ".relay")
	if err := os.MkdirAll(relayCfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgJSON := fmt.Sprintf(`{"hooks":{"post_tool_use":[{"command":"sh -c 'echo POST >> %s'"}],"turn_end":[{"command":"sh -c 'echo END >> %s'"}]}}`, hookLog, hookLog)
	if err := os.WriteFile(filepath.Join(relayCfgDir, "config.json"), []byte(cfgJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	var seenReq2 string
	var mu sync.Mutex
	turn := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		turn++
		cur := turn
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if cur == 1 {
			fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"pkg/hello.txt\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		b, _ := json.Marshal(body)
		seenReq2 = string(b)
		fmt.Fprint(w, "data: {\"id\":\"c2\",\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	srcDir := t.TempDir()
	manifest := fmt.Sprintf(`{"version":3,"name":"sess-test","provider":{"protocol":"openai_chat","base_url":%q,"model":"gpt-4o"},"tools":[{"name":"read","description":"read","parameters":{"type":"object"}}]}`, srv.URL)
	if err := os.WriteFile(filepath.Join(srcDir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "system.md"), []byte("sys"), 0o644); err != nil {
		t.Fatal(err)
	}
	profDir := filepath.Join(t.TempDir(), "prof")
	if _, err := compiler.Build(srcDir, profDir); err != nil {
		t.Fatal(err)
	}
	sessDir := filepath.Join(t.TempDir(), "sess")

	rpc, err := rpcclient.Start(rpcclient.Config{
		BinaryPath: relayBin,
		ProfileDir: profDir,
		SessionDir: sessDir,
	})
	if err != nil {
		t.Fatalf("rpcclient.Start: %v", err)
	}
	defer rpc.Stop()

	reg := runtime.NewRegistry()
	reg.Register("read", func(_ context.Context, _ string, _ map[string]any, onProgress func(string)) (string, bool, error) {
		onProgress("chunk1")
		return "file-body", false, nil
	})
	hr, err := hooks.Load("", workDir)
	if err != nil {
		t.Fatalf("hooks.Load: %v", err)
	}
	host := &session.Host{
		SessionDir:   sessDir,
		WorkDir:      workDir,
		RPC:          rpc,
		Registry:     reg,
		Hooks:        hr,
		NestedAgents: compiler.NewNestedAgentsTracker(workDir),
	}

	var order []string
	var toolDoneContent string
	res := host.RunTurn(context.Background(), []trace.Block{{Type: trace.BlockText, Text: "read file"}}, nil, session.TurnCallbacks{
		OnToolsStart: func(calls []trace.Block) { order = append(order, "start") },
		RequestApproval: func(_ context.Context, _ trace.Block) (bool, string) {
			order = append(order, "approve")
			return true, ""
		},
		OnToolProgress: func(_, _, chunk string) { order = append(order, "progress:"+chunk) },
		OnToolsDone: func(_ []trace.Block, results []trace.Block, _ bool) {
			order = append(order, "done")
			toolDoneContent = results[0].Content
		},
	})
	if res.Status != "completed" || res.Err != nil {
		t.Fatalf("expected completed turn, got %+v", res)
	}
	if strings.Join(order, ",") != "start,approve,progress:chunk1,done" {
		t.Fatalf("unexpected callback order: %v", order)
	}
	// OnToolsDone must see clean tool output BEFORE nested AGENTS.md is appended for the LLM.
	if toolDoneContent != "file-body" {
		t.Fatalf("expected clean toolDoneContent 'file-body', got %q", toolDoneContent)
	}
	if !strings.Contains(seenReq2, "SUBDIR_RULE_42") {
		t.Fatalf("expected nested AGENTS.md injected into turn 2 model request, got %s", seenReq2)
	}
	hookBytes, err := os.ReadFile(hookLog)
	if err != nil || !strings.Contains(string(hookBytes), "POST") || !strings.Contains(string(hookBytes), "END") {
		t.Fatalf("expected post_tool_use and turn_end hooks to fire, got %q err=%v", string(hookBytes), err)
	}

	// Verify FormatTree & ResolveEntryID on the populated session.
	treeOut := session.FormatTree(sessDir, session.TreeOptions{Color: false})
	if !strings.Contains(treeOut, "[tree] session=") || !strings.Contains(treeOut, "<- HEAD") {
		t.Fatalf("unexpected FormatTree output:\n%s", treeOut)
	}
	l, err := store.Open(sessDir)
	if err != nil {
		t.Fatal(err)
	}
	leaf := l.ActiveLeafID()
	l.Close()
	resolved, err := session.ResolveEntryID(sessDir, leaf[:6])
	if err != nil || resolved != leaf {
		t.Fatalf("expected ResolveEntryID(%q) = %q, got %q err=%v", leaf[:6], leaf, resolved, err)
	}
}
