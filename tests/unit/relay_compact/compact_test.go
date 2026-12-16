package relay_compact_test

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"relay/tests/testutil"
	"strings"
	"testing"
)

func TestRelayCompactCooldownAndPreserveUserTurn(t *testing.T) {
	compactBin := testutil.BuildCompact(t)

	// Turn 1 below threshold (20), turns 2..4 above threshold (100) with --cooldown 2:
	// - turn 2 compacts prior turn 1 while keeping u2 (first_kept_id="u2")
	// - turn 3 is skipped by cooldown (1/2)
	// - turn 4 compacts prior turns while keeping u4 (first_kept_id="u4")
	var lines []string
	toks := []int{20, 100, 100, 100}
	for i := 1; i <= 4; i++ {
		lines = append(lines, fmt.Sprintf(`{"type":"trace","entry":{"type":"observation","id":"u%d","source":"user","content":[{"type":"text","text":"q%d"}]}}`, i, i))
		lines = append(lines, fmt.Sprintf(`{"type":"trace","entry":{"type":"action","id":"a%d","content":[{"type":"text","text":"r%d"}],"usage":{"total_tokens":%d}}}`, i, i, toks[i-1]))
	}
	cmd := exec.Command(compactBin, "--threshold", "50", "--cooldown", "2")
	cmd.Stdin = strings.NewReader(strings.Join(lines, "\n") + "\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("relay-compact failed: %v\n%s", err, string(out))
	}

	var emitted []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("bad json: %v", err)
		}
		emitted = append(emitted, m)
	}
	if len(emitted) != 2 {
		t.Fatalf("expected 2 compactions with cooldown=2, got %d: %#v", len(emitted), emitted)
	}
	if emitted[0]["first_kept_id"] != "u2" || emitted[1]["first_kept_id"] != "u4" {
		t.Fatalf("expected first_kept_id to preserve preceding user observation (u2, u4), got %v and %v", emitted[0]["first_kept_id"], emitted[1]["first_kept_id"])
	}
}

func TestRelayCompactSingleTurnToolLoopCompaction(t *testing.T) {
	compactBin := testutil.BuildCompact(t)

	// Single user prompt followed by 8 consecutive tool_use + tool_result pairs crossing threshold=100.
	// With --keep-steps 2 --cooldown 1, relay-compact must still compact prior tool pairs
	// and anchor first_kept_id on a tool_use action (never a tool_result).
	var lines []string
	lines = append(lines, `{"type":"trace","entry":{"type":"observation","id":"u1","source":"user","content":[{"type":"text","text":"fix all bugs"}]}}`)
	for i := 1; i <= 8; i++ {
		lines = append(lines, fmt.Sprintf(`{"type":"trace","entry":{"type":"action","id":"a%d","content":[{"type":"tool_use","id":"c%d","name":"bash","input":{"cmd":"echo %d"}}],"usage":{"input":%d,"output":10}}}`, i, i, i, i*30))
		lines = append(lines, fmt.Sprintf(`{"type":"trace","entry":{"type":"observation","id":"r%d","source":"tool","content":[{"type":"tool_result","tool_use_id":"c%d","content":"ok"}]}}`, i, i))
	}
	cmd := exec.Command(compactBin, "--threshold", "100", "--keep-steps", "2", "--cooldown", "1")
	cmd.Stdin = strings.NewReader(strings.Join(lines, "\n") + "\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("relay-compact failed: %v\n%s", err, string(out))
	}
	var emitted []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("bad json: %v", err)
		}
		emitted = append(emitted, m)
	}
	if len(emitted) == 0 {
		t.Fatalf("expected mid-tool-loop compaction frames, got 0")
	}
	for idx, f := range emitted {
		fk, _ := f["first_kept_id"].(string)
		if !strings.HasPrefix(fk, "a") {
			t.Fatalf("frame %d first_kept_id=%q must point to tool_use action (a*), not tool_result", idx, fk)
		}
	}
}
