package runtime_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	rt "relay/ext/runtime"
)

func TestFindExtBinaryIgnoresCWDBinAndSiblingDirs(t *testing.T) {
	// Windows exec.LookPath only resolves executable extensions from PATHEXT.
	exeName := "relay-tool-pi"
	if runtime.GOOS == "windows" {
		exeName += ".exe"
	}

	workDir := t.TempDir()
	cwdBinDir := filepath.Join(workDir, "bin")
	if err := os.MkdirAll(cwdBinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	decoy := filepath.Join(cwdBinDir, exeName)
	if err := os.WriteFile(decoy, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Chdir(workDir)
	emptyPath := t.TempDir()
	t.Setenv("PATH", emptyPath)
	t.Setenv("RELAY_TOOL_PI", "")

	if got := rt.FindExtBinary("RELAY_TOOL_PI", "relay-tool-pi"); got != "" {
		t.Fatalf("FindExtBinary must not resolve CWD-relative ./bin decoy %q, got %q", decoy, got)
	}

	// PATH lookup is still honored for external/no_ext fallback mode.
	pathDir := t.TempDir()
	pathBin := filepath.Join(pathDir, exeName)
	if err := os.WriteFile(pathBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", pathDir)
	if got := rt.FindExtBinary("RELAY_TOOL_PI", "relay-tool-pi"); got != pathBin {
		t.Fatalf("expected PATH fallback to %q, got %q", pathBin, got)
	}

	// Explicit env override always wins.
	t.Setenv("RELAY_TOOL_PI", "/explicit/override-tool")
	if got := rt.FindExtBinary("RELAY_TOOL_PI", "relay-tool-pi"); got != "/explicit/override-tool" {
		t.Fatalf("explicit env override ignored, got %q", got)
	}
}

func TestSelfExtCommandNotUsedFromTestProcess(t *testing.T) {
	// Inside `go test`, os.Executable() is a *.test binary without multicall dispatch;
	// SelfExtCommand must report ok=false rather than spawning itself with _ext args.
	if exe, _, ok := rt.SelfExtCommand("relay-tool-pi"); ok {
		t.Fatalf("SelfExtCommand must be false inside a Go .test binary, got exe=%q", exe)
	}
}

func TestFindExtBinaryNameArgIsExact(t *testing.T) {
	t.Setenv("RELAY_COMPACT", "  ")
	pathDir := t.TempDir()
	other := filepath.Join(pathDir, "relay-compact-other")
	if err := os.WriteFile(other, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", pathDir)
	if got := rt.FindExtBinary("RELAY_COMPACT", "relay-compact"); got != "" && strings.HasPrefix(got, pathDir) {
		t.Fatalf("should not match differently named binary in PATH, got %q", got)
	}
}
