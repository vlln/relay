//go:build linux || darwin

package relay_tool_pty_test

import (
	"context"
	"encoding/json"
	"relay/ext/runtime"
	"relay/internal/trace"
	"relay/tests/testutil"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestRelayToolPTYUTF8RingBufferAndExtendedANSIStripping(t *testing.T) {
	ptyBin := testutil.BuildBinary(t, "ext/relay-tool-pty")

	reg := runtime.NewRegistry()
	defer reg.Close()
	reg.RegisterExternal("", runtime.ExternalToolConfig{
		Name:      "pty",
		Command:   ptyBin,
		Args:      []string{"--max-sessions", "2", "--max-buffer", "512"},
		TimeoutMs: 15000,
		Tools:     []string{"pty_open", "pty_close"},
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
		if ab || len(res) != 1 || res[0].IsError {
			t.Fatalf("%s failed: aborted=%v res=%#v", name, ab, res)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(res[0].Content), &out); err != nil {
			t.Fatalf("%s invalid json %q: %v", name, res[0].Content, err)
		}
		return out
	}

	// 1. Multi-byte UTF-8 ring-buffer overflow (3-byte CJK + 4-byte emoji) must never split a rune
	//    in either the final bounded output or live streamed progress chunks.
	var chunkMu sync.Mutex
	var chunks []string
	r1 := callPTY("u1", "pty_open", map[string]any{
		"command": "python3",
		"args": []string{
			"-c",
			`import sys, time; payload = ("中文测试🚀" * 1200) + "\nTAIL_OK_终点\n"; sys.stdout.write(payload); sys.stdout.flush(); time.sleep(0.05)`,
		},
		"idle_ms":     120,
		"max_wait_ms": 3000,
	}, func(c string) {
		chunkMu.Lock()
		chunks = append(chunks, c)
		chunkMu.Unlock()
	})
	defer callPTY("u1c", "pty_close", map[string]any{"pty_id": r1["pty_id"]}, nil)

	out1, _ := r1["output"].(string)
	trunc1, _ := r1["truncated_bytes"].(float64)
	if trunc1 <= 0 {
		t.Fatalf("expected truncated_bytes > 0 under multi-byte flood, got %#v", r1)
	}
	if len(out1) > 512 {
		t.Fatalf("expected output <= 512 bytes, got %d", len(out1))
	}
	if !utf8.ValidString(out1) || strings.ContainsRune(out1, '\ufffd') {
		t.Fatalf("ring buffer truncation corrupted UTF-8: %q", out1)
	}
	if !strings.Contains(out1, "TAIL_OK_终点") {
		t.Fatalf("expected tail marker preserved, got: %q", out1)
	}

	chunkMu.Lock()
	for i, c := range chunks {
		if !utf8.ValidString(c) || strings.ContainsRune(c, '\ufffd') {
			t.Fatalf("streamed progress chunk[%d] contains invalid UTF-8: %q", i, c)
		}
	}
	chunkMu.Unlock()

	// 2. DCS, APC, PM, SOS, OSC, CSI, CR overwrite, and multi-byte UTF-8 backspace must all be cleanly handled.
	r2 := callPTY("u2", "pty_open", map[string]any{
		"command": "python3",
		"args": []string{
			"-c",
			`import sys; sys.stdout.write("\x1bP+q544e\x1b\\\x1b_Ga=1,f=100;AAAA\x1b\\\x1b^PM_SECRET\x1b\\\x1bXSOS_SECRET\x1b\\\x1b]0;WinTitle\x07\x1b[32mOK\x1b[0m 你\b好\n"); sys.stdout.flush()`,
		},
		"idle_ms":     120,
		"max_wait_ms": 2000,
	}, nil)
	defer callPTY("u2c", "pty_close", map[string]any{"pty_id": r2["pty_id"]}, nil)

	out2, _ := r2["output"].(string)
	for _, forbidden := range []string{"544e", "AAAA", "PM_SECRET", "SOS_SECRET", "WinTitle", "\x1b", "你"} {
		if strings.Contains(out2, forbidden) {
			t.Fatalf("expected %q to be stripped from output, got %q", forbidden, out2)
		}
	}
	if !strings.Contains(out2, "OK 好") {
		t.Fatalf("expected clean output containing 'OK 好', got %q", out2)
	}
}
