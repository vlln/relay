package relay_tool_pi_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	piapp "relay/ext/relay-tool-pi/app"
)

func TestPiReadAndEditRejectOversizedFiles(t *testing.T) {
	workDir := t.TempDir()
	hugePath := filepath.Join(workDir, "huge.bin")
	f, err := os.Create(hugePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(20 << 20); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	h := piapp.NewHandler(workDir)
	outR, isErrR := h(context.Background(), "read", map[string]any{"path": "huge.bin"}, nil)
	if !isErrR || !strings.Contains(outR, "too large") {
		t.Fatalf("expected oversized read error, got isErr=%v out=%q", isErrR, outR)
	}
	outE, isErrE := h(context.Background(), "edit", map[string]any{
		"path":  "huge.bin",
		"edits": []any{map[string]any{"oldText": "a", "newText": "b"}},
	}, nil)
	if !isErrE || !strings.Contains(outE, "too large") {
		t.Fatalf("expected oversized edit error, got isErr=%v out=%q", isErrE, outE)
	}
}
