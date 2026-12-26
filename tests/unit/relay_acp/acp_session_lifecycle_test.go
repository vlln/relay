package relay_acp_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"relay/ext/store"
	"relay/tests/testutil"
	"strings"
	"testing"
)

func TestACPSessionResumeListAndDelete(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	cwdA := t.TempDir()
	cwdB := t.TempDir()
	sessionsDir := t.TempDir()
	relayHome := t.TempDir()

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		msgs, _ := req["messages"].([]any)
		userCount := 0
		for _, raw := range msgs {
			m, _ := raw.(map[string]any)
			if m["role"] == "user" {
				userCount++
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		c1, _ := json.Marshal(map[string]any{
			"id": "chatcmpl-life", "object": "chat.completion.chunk", "model": "gpt-4o",
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{"role": "assistant", "content": fmt.Sprintf("turn-count=%d", userCount)}}},
		})
		c2, _ := json.Marshal(map[string]any{
			"id": "chatcmpl-life", "object": "chat.completion.chunk", "model": "gpt-4o",
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 20, "completion_tokens": 5, "total_tokens": 25},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", c1, c2)
		fl.Flush()
	}))
	defer stub.Close()

	cmd := exec.Command(relayBin, "acp",
		"-model", "openai/gpt-4o",
		"-sessions-dir", sessionsDir,
		"-tool-sets", "fs",
	)
	cmd.Dir = cwdA
	cmd.Env = append(os.Environ(),
		"OPENAI_API_KEY=test-key",
		"OPENAI_BASE_URL="+stub.URL+"/v1",
		"RELAY_HOME="+relayHome,
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}()

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	send := func(msg map[string]any) {
		t.Helper()
		b, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := stdin.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
	}

	var updates []map[string]any
	readResp := func(expectID int) map[string]any {
		t.Helper()
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Fatalf("bad json: %v (%s)", err, sc.Text())
			}
			if method, _ := m["method"].(string); method == "session/update" {
				if p, ok := m["params"].(map[string]any); ok {
					if u, ok := p["update"].(map[string]any); ok {
						updates = append(updates, u)
					}
				}
				continue
			}
			if idVal, ok := m["id"].(float64); ok && int(idVal) == expectID {
				return m
			}
		}
		t.Fatalf("EOF waiting for response id=%d", expectID)
		return nil
	}

	// 1. initialize -> verify sessionCapabilities.{close,resume,list,delete}
	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}})
	initRes := readResp(1)["result"].(map[string]any)
	caps := initRes["agentCapabilities"].(map[string]any)
	sessCaps, _ := caps["sessionCapabilities"].(map[string]any)
	for _, capKey := range []string{"close", "resume", "list", "delete"} {
		if _, ok := sessCaps[capKey]; !ok {
			t.Fatalf("expected agentCapabilities.sessionCapabilities.%s, got %+v", capKey, sessCaps)
		}
	}

	// 2. Create two sessions in different CWDs, run Turn 1 on sess1
	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": cwdA, "mcpServers": []any{}}})
	sess1 := readResp(2)["result"].(map[string]any)["sessionId"].(string)

	send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{
		"sessionId": sess1,
		"prompt":    []map[string]any{{"type": "text", "text": "alpha first turn"}},
	}})
	if r := readResp(3); r["error"] != nil {
		t.Fatalf("turn 1 error: %+v", r["error"])
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 4, "method": "session/new", "params": map[string]any{"cwd": cwdB, "mcpServers": []any{}}})
	sess2 := readResp(4)["result"].(map[string]any)["sessionId"].(string)

	// 3. Close sess1, then call session/resume -> MUST NOT replay history chunks, MUST preserve history
	send(map[string]any{"jsonrpc": "2.0", "id": 5, "method": "session/close", "params": map[string]any{"sessionId": sess1}})
	if r := readResp(5); r["error"] != nil {
		t.Fatalf("session/close error: %+v", r["error"])
	}

	updates = nil
	send(map[string]any{"jsonrpc": "2.0", "id": 6, "method": "session/resume", "params": map[string]any{"sessionId": sess1, "cwd": cwdA, "mcpServers": []any{}}})
	resResp := readResp(6)
	if resResp["error"] != nil {
		t.Fatalf("session/resume error: %+v", resResp["error"])
	}
	resResult := resResp["result"].(map[string]any)
	if _, ok := resResult["modes"]; !ok {
		t.Fatalf("expected modes in session/resume result, got %+v", resResult)
	}
	if _, ok := resResult["configOptions"]; !ok {
		t.Fatalf("expected configOptions in session/resume result, got %+v", resResult)
	}
	for _, u := range updates {
		kind, _ := u["sessionUpdate"].(string)
		if kind == "user_message_chunk" || kind == "agent_message_chunk" || kind == "tool_call" {
			t.Fatalf("session/resume must NOT replay history chunks, got %+v", u)
		}
	}

	// Prompt Turn 2 on resumed sess1 -> stub must see 2 user messages
	updates = nil
	send(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "session/prompt", "params": map[string]any{
		"sessionId": sess1,
		"prompt":    []map[string]any{{"type": "text", "text": "alpha second turn"}},
	}})
	if r := readResp(7); r["error"] != nil {
		t.Fatalf("turn 2 error: %+v", r["error"])
	}
	var replyText strings.Builder
	for _, u := range updates {
		if u["sessionUpdate"] == "agent_message_chunk" {
			if c, ok := u["content"].(map[string]any); ok {
				if txt, ok := c["text"].(string); ok {
					replyText.WriteString(txt)
				}
			}
		}
	}
	if !strings.Contains(replyText.String(), "turn-count=2") {
		t.Fatalf("expected resumed session to preserve Turn 1 history (turn-count=2), got %q", replyText.String())
	}

	// 4. session/resume on missing session -> -32002
	send(map[string]any{"jsonrpc": "2.0", "id": 8, "method": "session/resume", "params": map[string]any{"sessionId": "sess_does_not_exist", "cwd": cwdA}})
	missResp := readResp(8)
	missErr, _ := missResp["error"].(map[string]any)
	if missErr == nil || int(missErr["code"].(float64)) != -32002 {
		t.Fatalf("expected -32002 for missing session/resume, got %+v", missResp)
	}

	// 5. session/list with cwd filter and title check
	send(map[string]any{"jsonrpc": "2.0", "id": 9, "method": "session/list", "params": map[string]any{"cwd": cwdA}})
	listARes := readResp(9)["result"].(map[string]any)
	listA := listARes["sessions"].([]any)
	if len(listA) != 1 {
		t.Fatalf("expected 1 session for cwdA, got %+v", listA)
	}
	s1Item := listA[0].(map[string]any)
	if s1Item["sessionId"] != sess1 || s1Item["title"] != "alpha first turn" || s1Item["updatedAt"] == "" {
		t.Fatalf("unexpected session/list entry: %+v", s1Item)
	}
	if _, hasNext := listARes["nextCursor"]; hasNext {
		t.Fatalf("expected no nextCursor on last page, got %+v", listARes)
	}

	// 6. Pagination check: create 21 extra dummy sessions on disk (total = 23 -> 20 + 3)
	for i := 0; i < 21; i++ {
		d := filepath.Join(sessionsDir, fmt.Sprintf("sess_page_%02d", i))
		l, err := store.OpenOrCreate(d, filepath.Base(d), "fp-page")
		if err != nil {
			t.Fatalf("store.Create(%s): %v", d, err)
		}
		_ = l.Close()
	}
	send(map[string]any{"jsonrpc": "2.0", "id": 10, "method": "session/list", "params": map[string]any{}})
	page1 := readResp(10)["result"].(map[string]any)
	p1Items := page1["sessions"].([]any)
	cursor, _ := page1["nextCursor"].(string)
	if len(p1Items) != 20 || cursor == "" {
		t.Fatalf("expected 20 items + nextCursor on page 1, got len=%d cursor=%q", len(p1Items), cursor)
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 11, "method": "session/list", "params": map[string]any{"cursor": cursor}})
	page2 := readResp(11)["result"].(map[string]any)
	p2Items := page2["sessions"].([]any)
	if len(p2Items) != 3 {
		t.Fatalf("expected 3 items on page 2, got %d", len(p2Items))
	}
	if _, hasNext := page2["nextCursor"]; hasNext {
		t.Fatalf("expected no nextCursor on final page, got %+v", page2)
	}

	// Invalid cursor -> -32602
	send(map[string]any{"jsonrpc": "2.0", "id": 12, "method": "session/list", "params": map[string]any{"cursor": "!!!bad!!!"}})
	badCur := readResp(12)
	badCurErr, _ := badCur["error"].(map[string]any)
	if badCurErr == nil || int(badCurErr["code"].(float64)) != -32602 {
		t.Fatalf("expected -32602 for invalid cursor, got %+v", badCur)
	}

	// 7. session/delete on active sess1 and sess2
	send(map[string]any{"jsonrpc": "2.0", "id": 13, "method": "session/delete", "params": map[string]any{"sessionId": sess1}})
	if r := readResp(13); r["error"] != nil {
		t.Fatalf("session/delete sess1 error: %+v", r["error"])
	}
	if _, err := os.Stat(filepath.Join(sessionsDir, sess1)); !os.IsNotExist(err) {
		t.Fatalf("expected deleted session dir %s to be removed, stat err=%v", sess1, err)
	}

	// Deleting again -> -32002
	send(map[string]any{"jsonrpc": "2.0", "id": 14, "method": "session/delete", "params": map[string]any{"sessionId": sess1}})
	delAgain := readResp(14)
	delErr, _ := delAgain["error"].(map[string]any)
	if delErr == nil || int(delErr["code"].(float64)) != -32002 {
		t.Fatalf("expected -32002 deleting missing session, got %+v", delAgain)
	}

	// Ensure sess2 is still listed under cwdB
	send(map[string]any{"jsonrpc": "2.0", "id": 15, "method": "session/list", "params": map[string]any{"cwd": cwdB}})
	listB := readResp(15)["result"].(map[string]any)["sessions"].([]any)
	if len(listB) != 1 || listB[0].(map[string]any)["sessionId"] != sess2 {
		t.Fatalf("expected sess2 under cwdB, got %+v", listB)
	}
}
