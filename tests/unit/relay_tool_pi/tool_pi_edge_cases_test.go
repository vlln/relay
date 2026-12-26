package relay_tool_pi_test

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"relay/ext/relay-tool-pi/app"
)

// TestPiBashProcessGroupCleanupOnCancel verifies that canceling a running `bash`
// tool call whose command spawns a background grandchild holding stdout open returns
// promptly (within 2s) rather than blocking until the grandchild exits.
func TestPiBashProcessGroupCleanupOnCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process-group cancellation is not applicable on Windows")
	}
	dir := t.TempDir()
	h := app.NewHandler(dir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started := make(chan struct{}, 1)
	done := make(chan struct{})
	var out string
	var isErr bool

	go func() {
		defer close(done)
		out, isErr = h(ctx, "bash", map[string]any{
			"command": "sleep 30 & echo SUBSHELL_STARTED; wait",
		}, func(chunk string) {
			if strings.Contains(chunk, "SUBSHELL_STARTED") {
				select {
				case started <- struct{}{}:
				default:
				}
			}
		})
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatalf("timed out waiting for bash subshell to start")
	}

	cancelAt := time.Now()
	cancel()

	select {
	case <-done:
		elapsed := time.Since(cancelAt)
		if elapsed > 2*time.Second {
			t.Fatalf("bash cancel took %v (expected <2s; grandchild likely held stdout pipe open)", elapsed)
		}
		if !isErr || !strings.Contains(out, "aborted") {
			t.Fatalf("expected aborted error after cancel, got isErr=%v out=%q", isErr, out)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("bash hung >3s after ctx cancel because grandchild process group was not killed")
	}
}

// TestPiEditPreservesModeAndHandlesEdgeCases verifies that `edit`:
// 1. Preserves executable file permissions (0755) instead of clobbering to 0644.
// 2. Preserves UTF-8 BOM + CRLF line endings verbatim.
// 3. Rejects ambiguous non-unique oldText without modifying the file.
func TestPiEditPreservesModeAndHandlesEdgeCases(t *testing.T) {
	dir := t.TempDir()
	h := app.NewHandler(dir)
	ctx := context.Background()

	// 1. Executable script mode preservation
	scriptPath := filepath.Join(dir, "run.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\necho old\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scriptPath, 0o755); err != nil {
		t.Fatal(err)
	}
	msg, isErr := h(ctx, "edit", map[string]any{
		"path": "run.sh",
		"edits": []any{
			map[string]any{"oldText": "echo old", "newText": "echo new"},
		},
	}, nil)
	if isErr {
		t.Fatalf("edit on run.sh failed: %s", msg)
	}
	fi, err := os.Stat(scriptPath)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o111 == 0 {
		t.Fatalf("edit clobbered executable permission on run.sh: got mode %o, want executable bits preserved (0755)", fi.Mode().Perm())
	}

	// 2. UTF-8 BOM + CRLF preservation
	crlfPath := filepath.Join(dir, "win.txt")
	origCRLF := "\ufeffalpha\r\nbeta\r\ngamma\r\n"
	if err := os.WriteFile(crlfPath, []byte(origCRLF), 0o644); err != nil {
		t.Fatal(err)
	}
	msg, isErr = h(ctx, "edit", map[string]any{
		"path": "win.txt",
		"edits": []any{
			map[string]any{"oldText": "beta", "newText": "BETA"},
		},
	}, nil)
	if isErr {
		t.Fatalf("edit on win.txt failed: %s", msg)
	}
	gotCRLF, _ := os.ReadFile(crlfPath)
	if string(gotCRLF) != "\ufeffalpha\r\nBETA\r\ngamma\r\n" {
		t.Fatalf("BOM/CRLF not preserved: got %q", string(gotCRLF))
	}

	// 3. Non-unique oldText must fail atomically without modifying file
	dupPath := filepath.Join(dir, "dup.txt")
	origDup := "foo\nbar\nfoo\n"
	if err := os.WriteFile(dupPath, []byte(origDup), 0o644); err != nil {
		t.Fatal(err)
	}
	_, isErr = h(ctx, "edit", map[string]any{
		"path": "dup.txt",
		"edits": []any{
			map[string]any{"oldText": "foo", "newText": "FOO"},
		},
	}, nil)
	if !isErr {
		t.Fatalf("expected error on non-unique oldText")
	}
	afterDup, _ := os.ReadFile(dupPath)
	if string(afterDup) != origDup {
		t.Fatalf("file was modified on failed non-unique edit: %q", string(afterDup))
	}
}

// TestPiReadBinaryImage verifies that `read` does not dump raw binary PNG bytes
// as garbled UTF-8 text when reading an image file declared supported by toolschema.Pi().
func TestPiReadBinaryImage(t *testing.T) {
	dir := t.TempDir()
	h := app.NewHandler(dir)
	ctx := context.Background()

	// Valid 1x1 transparent PNG
	pngBytes, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pixel.png"), pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	out, isErr := h(ctx, "read", map[string]any{"path": "pixel.png"}, nil)
	if isErr {
		t.Fatalf("read on valid PNG failed: %s", out)
	}
	if strings.Contains(out, "\x89PNG") {
		t.Fatalf("pi read dumped raw binary PNG header as text instead of structured image/base64 handling: %q", out)
	}
}
