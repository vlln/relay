//go:build linux || darwin

package relay_tool_pty_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"relay/tests/testutil"
	"strings"
	"sync"
	"testing"
	"time"

	"relay/ext/runtime"
	"relay/internal/trace"
)

func TestRelayToolPTYInteractiveREPLCtrlCAndCleanup(t *testing.T) {
	ptyBin := testutil.BuildBinary(t, "ext/relay-tool-pty")

	// 1. --list-tools exports valid ToolDeclarations for all 4 primitives.
	listOut, err := exec.Command(ptyBin, "--list-tools").Output()
	if err != nil {
		t.Fatalf("--list-tools failed: %v", err)
	}
	var decls []map[string]any
	if err := json.Unmarshal(listOut, &decls); err != nil || len(decls) != 5 {
		t.Fatalf("expected 5 PTY tool declarations, got %d (%v): %s", len(decls), err, string(listOut))
	}

	reg := runtime.NewRegistry()
	defer reg.Close()
	reg.RegisterExternal("", runtime.ExternalToolConfig{
		Name:          "pty",
		Command:       ptyBin,
		Args:          []string{"--max-sessions", "2", "--max-buffer", "4096"},
		TimeoutMs:     15000,
		CancelGraceMs: 500,
		Tools:         []string{"pty_open", "pty_send", "pty_read", "pty_list", "pty_close"},
	})

	callPTY := func(id, name string, input map[string]any, onProg func(string)) map[string]any {
		t.Helper()
		res, ab := reg.Execute(context.Background(), []trace.Block{{
			Type: trace.BlockToolUse, ID: id, Name: name, Input: input,
		}}, nil, func(_, _, chunk string) {
			if onProg != nil {
				onProg(chunk)
			}
		})
		if ab || len(res) != 1 {
			t.Fatalf("%s aborted=%v res=%#v", name, ab, res)
		}
		if res[0].IsError {
			t.Fatalf("%s returned error: %s", name, res[0].Content)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(res[0].Content), &out); err != nil {
			t.Fatalf("%s invalid json %q: %v", name, res[0].Content, err)
		}
		return out
	}

	// 2. Open interactive python3 REPL and verify real TTY + expect prompt matching.
	var progMu sync.Mutex
	var progChunks []string
	opened := callPTY("c1", "pty_open", map[string]any{
		"command":     "python3",
		"args":        []string{"-i", "-q"},
		"expect":      ">>> ",
		"idle_ms":     150,
		"max_wait_ms": 5000,
	}, func(c string) {
		progMu.Lock()
		progChunks = append(progChunks, c)
		progMu.Unlock()
	})
	ptyID, _ := opened["pty_id"].(string)
	if ptyID == "" || opened["running"] != true || opened["matched"] != true {
		t.Fatalf("unexpected pty_open result: %#v", opened)
	}

	// 3. Stateful REPL interaction + verify sys.stdin.isatty() == True.
	r2 := callPTY("c2", "pty_send", map[string]any{
		"pty_id":         ptyID,
		"input":          "import sys, time; x = 41; print('TTY=', sys.stdin.isatty())",
		"append_newline": true,
		"expect":         "TTY= True",
		"idle_ms":        150,
	}, nil)
	if !strings.Contains(r2["output"].(string), "TTY= True") {
		t.Fatalf("expected real TTY inside python3 REPL, got: %#v", r2)
	}

	r3 := callPTY("c3", "pty_send", map[string]any{
		"pty_id":         ptyID,
		"input":          "print('SUM=', x + 1)",
		"append_newline": true,
		"expect":         "SUM= 42",
		"idle_ms":        150,
	}, nil)
	if !strings.Contains(r3["output"].(string), "SUM= 42") {
		t.Fatalf("expected stateful variable SUM= 42, got: %#v", r3)
	}

	// 4. Start blocking sleep inside REPL, then interrupt via named key ctrl+c!
	_ = callPTY("c4", "pty_send", map[string]any{
		"pty_id":         ptyID,
		"input":          "time.sleep(30)",
		"append_newline": true,
		"idle_ms":        150,
		"max_wait_ms":    400,
	}, nil)
	r5 := callPTY("c5", "pty_send", map[string]any{
		"pty_id":      ptyID,
		"keys":        []string{"ctrl+c"},
		"expect":      "KeyboardInterrupt",
		"idle_ms":     200,
		"max_wait_ms": 4000,
	}, nil)
	if !strings.Contains(r5["output"].(string), "KeyboardInterrupt") || r5["running"] != true {
		t.Fatalf("expected ctrl+c to raise KeyboardInterrupt and keep REPL alive, got: %#v", r5)
	}

	// 4b. Verify pty_list reports the active python3 session with accurate fields.
	listed := callPTY("c5b", "pty_list", map[string]any{}, nil)
	sessions, _ := listed["sessions"].([]any)
	if len(sessions) != 1 {
		t.Fatalf("expected 1 active session in pty_list, got: %#v", listed)
	}
	entry, _ := sessions[0].(map[string]any)
	if entry["pty_id"] != ptyID || entry["command"] != "python3" || entry["running"] != true {
		t.Fatalf("unexpected pty_list entry: %#v", entry)
	}

	// 5. Close REPL cleanly and confirm pty_list is now empty.
	closed := callPTY("c6", "pty_close", map[string]any{"pty_id": ptyID}, nil)
	if closed["closed"] != true {
		t.Fatalf("unexpected pty_close result: %#v", closed)
	}
	after := callPTY("c7", "pty_list", map[string]any{}, nil)
	if rem, _ := after["sessions"].([]any); len(rem) != 0 {
		t.Fatalf("expected 0 sessions in pty_list after pty_close, got: %#v", after)
	}
}

func TestRelayToolPTYANSICleanupEchoOffRingBufferAndOrphanReap(t *testing.T) {
	ptyBin := testutil.BuildBinary(t, "ext/relay-tool-pty")

	reg := runtime.NewRegistry()
	reg.RegisterExternal("", runtime.ExternalToolConfig{
		Name:      "pty",
		Command:   ptyBin,
		Args:      []string{"--max-sessions", "2", "--max-buffer", "512"},
		TimeoutMs: 15000,
		Tools:     []string{"pty_open", "pty_send", "pty_read", "pty_close"},
	})

	execRaw := func(id, name string, input map[string]any) (map[string]any, bool, string) {
		res, ab := reg.Execute(context.Background(), []trace.Block{{
			Type: trace.BlockToolUse, ID: id, Name: name, Input: input,
		}}, nil, nil)
		if ab || len(res) != 1 {
			t.Fatalf("%s aborted=%v res=%#v", name, ab, res)
		}
		if res[0].IsError {
			return nil, true, res[0].Content
		}
		var out map[string]any
		_ = json.Unmarshal([]byte(res[0].Content), &out)
		return out, false, res[0].Content
	}

	// 1. ANSI color codes + \r progress bar overwrite sanitization.
	r1, isErr, raw1 := execRaw("a1", "pty_open", map[string]any{
		"command": "python3",
		"args":    []string{"-c", `import sys; sys.stdout.write("\x1b[31mRED\x1b[0m\n10%\r50%\r100% DONE\n"); sys.stdout.flush()`},
		"idle_ms": 150,
	})
	if isErr {
		t.Fatalf("ansi test error: %s", raw1)
	}
	out1 := r1["output"].(string)
	if strings.Contains(out1, "\x1b[") || strings.Contains(out1, "10%") || strings.Contains(out1, "50%") || !strings.Contains(out1, "RED") || !strings.Contains(out1, "100% DONE") {
		t.Fatalf("ANSI/CR sanitization failed, got: %q", out1)
	}
	_, _, _ = execRaw("a1c", "pty_close", map[string]any{"pty_id": r1["pty_id"]})

	// 2. echo_off detection on password prompt (getpass disables terminal ECHO).
	r2, isErr, raw2 := execRaw("a2", "pty_open", map[string]any{
		"command": "python3",
		"args":    []string{"-c", `import getpass; p = getpass.getpass("Secret: "); print("GOT_LEN=", len(p))`},
		"expect":  "Secret:",
		"idle_ms": 150,
	})
	if isErr {
		t.Fatalf("echo_off open error: %s", raw2)
	}
	if r2["echo_off"] != true {
		t.Fatalf("expected echo_off=true during getpass prompt, got: %#v", r2)
	}
	r2b, isErr, raw2b := execRaw("a2b", "pty_send", map[string]any{
		"pty_id":         r2["pty_id"],
		"input":          "hunter2",
		"append_newline": true,
		"expect":         "GOT_LEN= 7",
	})
	if isErr || !strings.Contains(r2b["output"].(string), "GOT_LEN= 7") {
		t.Fatalf("password send failed: err=%v raw=%s", isErr, raw2b)
	}
	_, _, _ = execRaw("a2c", "pty_close", map[string]any{"pty_id": r2["pty_id"]})

	// 3. Ring buffer cap (--max-buffer 512) under 20KB flood: must truncate instead of OOM.
	r3, isErr, raw3 := execRaw("a3", "pty_open", map[string]any{
		"command":     "python3",
		"args":        []string{"-c", `import time; print("A" * 20000); time.sleep(0.05)`},
		"idle_ms":     100,
		"max_wait_ms": 2000,
	})
	if isErr {
		t.Fatalf("flood test error: %s", raw3)
	}
	if len(r3["output"].(string)) > 1024 {
		t.Fatalf("expected output bounded by ring buffer, got len=%d", len(r3["output"].(string)))
	}
	_, _, _ = execRaw("a3c", "pty_close", map[string]any{"pty_id": r3["pty_id"]})

	// 4. Max concurrent sessions cap (2) + zero orphan leak on reg.Close().
	marker := fmt.Sprintf("relay_pty_orphan_%d", time.Now().UnixNano())
	s1, isErr, _ := execRaw("m1", "pty_open", map[string]any{
		"command":     "python3",
		"args":        []string{"-c", "import time; time.sleep(60)", marker},
		"idle_ms":     50,
		"max_wait_ms": 150,
	})
	if isErr || s1["running"] != true {
		t.Fatalf("open s1 failed: %#v", s1)
	}
	s2, isErr, _ := execRaw("m2", "pty_open", map[string]any{
		"command":     "python3",
		"args":        []string{"-c", "import time; time.sleep(60)", marker},
		"idle_ms":     50,
		"max_wait_ms": 150,
	})
	if isErr || s2["running"] != true {
		t.Fatalf("open s2 failed: %#v", s2)
	}
	// 3rd concurrent session must be rejected by --max-sessions 2.
	_, isErr3, msg3 := execRaw("m3", "pty_open", map[string]any{
		"command": "python3",
		"args":    []string{"-c", "print(1)"},
	})
	if !isErr3 || !strings.Contains(msg3, "max concurrent PTY") {
		t.Fatalf("expected max-sessions rejection, got isErr=%v msg=%q", isErr3, msg3)
	}

	// Closing registry shuts down relay-tool-pty stdin -> all PTY process groups must be reaped!
	reg.Close()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		out, _ := exec.Command("pgrep", "-f", marker).Output()
		if strings.TrimSpace(string(out)) == "" {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	out, _ := exec.Command("pgrep", "-af", marker).Output()
	t.Fatalf("orphan PTY child processes leaked after reg.Close():\n%s", string(out))
}
