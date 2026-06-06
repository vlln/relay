package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSessionIDCreatesMissingSessionWhenAgentProvided(t *testing.T) {
	tmp := t.TempDir()
	agentDir := filepath.Join(tmp, "home", "agents", "smoke")
	if err := os.MkdirAll(filepath.Join(agentDir, "SYSTEM.d"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "model.json"), []byte(`{"model":"missing-gateway-model"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "SYSTEM.d", "10-base.md"), []byte("Smoke.\n"), 0644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("RELAY_HOME", filepath.Join(tmp, "home"))
	t.Setenv("RELAY_SYSTEM_BUILDER", filepath.Join("..", "..", "tools", "system_builder.py"))
	t.Setenv("RELAY_PROVIDER_GATEWAY_CONFIG", filepath.Join(tmp, "missing-provider-config.json"))

	oldArgs := os.Args
	oldStdin := os.Stdin
	oldStderr := os.Stderr
	defer func() {
		os.Args = oldArgs
		os.Stdin = oldStdin
		os.Stderr = oldStderr
	}()

	os.Args = []string{
		"relay-kernel",
		"--agent", "smoke",
		"--session-id", "new-session",
		"--output-format=stream-json",
		"-p",
		"hello",
	}
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	os.Stdin = stdin

	errRead, errWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = errWrite

	code := run()
	errWrite.Close()
	var stderr bytes.Buffer
	_, _ = stderr.ReadFrom(errRead)
	errRead.Close()

	if code != 1 {
		t.Fatalf("run exit code = %d, want 1", code)
	}
	if strings.Contains(stderr.String(), "session profile link") {
		t.Fatalf("unexpected resume failure: %s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "cannot read gateway config") {
		t.Fatalf("stderr = %s, want provider config failure after session creation", stderr.String())
	}
	if _, err := os.Stat(filepath.Join(tmp, "home", "sessions", "new-session", "kernel", "session-layout.json")); err != nil {
		t.Fatalf("expected new session layout marker: %v", err)
	}
}
