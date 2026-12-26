package relay_tool_shell_test

import (
	"context"
	"strings"
	"testing"

	"relay/ext/runtime"
	"relay/internal/trace"
	"relay/tests/testutil"
)

func TestRelayToolShellFloodOutputBoundsMemoryAndPreservesHeadTail(t *testing.T) {
	workDir := t.TempDir()
	shellBin := testutil.BuildBinary(t, "ext/relay-tool-shell")

	reg := runtime.NewRegistry()
	reg.RegisterExternal("shell", runtime.ExternalToolConfig{
		Name:      "shell",
		Command:   shellBin,
		Args:      []string{"--work-dir", workDir},
		TimeoutMs: 15000,
		Tools:     []string{"bash"},
	})
	defer reg.Close()

	// Emit ~4 MiB of output bracketed by distinct HEAD and TAIL markers.
	cmd := `printf 'HEAD_MARKER_START\n'; dd if=/dev/zero bs=4096 count=1024 2>/dev/null | tr '\0' 'A'; printf '\nTAIL_MARKER_END\n'`
	res, aborted := reg.Execute(context.Background(), []trace.Block{{
		Type:  trace.BlockToolUse,
		ID:    "sh-flood-1",
		Name:  "bash",
		Input: map[string]any{"command": cmd},
	}}, nil, nil)
	if aborted || len(res) != 1 || res[0].IsError {
		t.Fatalf("bash flood command failed: aborted=%v res=%#v", aborted, res)
	}
	out := res[0].Content
	if !strings.Contains(out, "HEAD_MARKER_START") {
		t.Fatalf("expected HEAD_MARKER_START preserved in truncated output")
	}
	if !strings.Contains(out, "TAIL_MARKER_END") {
		t.Fatalf("expected TAIL_MARKER_END preserved in truncated output")
	}
	if !strings.Contains(out, `event="truncated"`) {
		t.Fatalf("expected truncation control event in output")
	}
	if len(out) > 20*1024 {
		t.Fatalf("expected returned output bounded <= 20 KiB, got %d bytes", len(out))
	}
}
