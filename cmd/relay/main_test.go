package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"relay/internal/session"
	"relay/internal/storage"
)

func writeSmokeAgent(t *testing.T, relayHome string) {
	t.Helper()
	agentDir := filepath.Join(relayHome, "agents", "smoke")
	if err := os.MkdirAll(filepath.Join(agentDir, "SYSTEM.d"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "model.json"), []byte(`{"model":"missing-gateway-model"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "SYSTEM.d", "10-base.md"), []byte("Smoke.\n"), 0644); err != nil {
		t.Fatal(err)
	}
}

func writeEffectiveSmokeProfile(t *testing.T, relayHome string) string {
	t.Helper()
	profileDir := filepath.Join(relayHome, ".cache", "effective-profiles", "smokehash")
	if err := os.MkdirAll(profileDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "model.json"), []byte(`{"model":"missing-gateway-model"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "system.md"), []byte("Smoke.\n"), 0644); err != nil {
		t.Fatal(err)
	}
	return profileDir
}

func captureRun(t *testing.T, args []string, stdinText string) (int, string) {
	t.Helper()
	oldArgs := os.Args
	oldStdin := os.Stdin
	oldStderr := os.Stderr
	defer func() {
		os.Args = oldArgs
		os.Stdin = oldStdin
		os.Stderr = oldStderr
	}()

	os.Args = args
	stdinRead, stdinWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stdinWrite.WriteString(stdinText); err != nil {
		t.Fatal(err)
	}
	stdinWrite.Close()
	defer stdinRead.Close()
	os.Stdin = stdinRead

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
	return code, stderr.String()
}

func TestSessionIDCreatesMissingSessionWhenAgentProvided(t *testing.T) {
	tmp := t.TempDir()
	relayHome := filepath.Join(tmp, "home")
	writeSmokeAgent(t, relayHome)

	t.Setenv("RELAY_HOME", relayHome)
	t.Setenv("RELAY_PROVIDER_GATEWAY_CONFIG", filepath.Join(tmp, "missing-provider-config.json"))

	code, stderr := captureRun(t, []string{
		"relay",
		"--agent", "smoke",
		"--session", "new-session",
	}, `{"type":"prompt","content":"hello"}`+"\n")

	if code != 1 {
		t.Fatalf("run exit code = %d, want 1", code)
	}
	if strings.Contains(stderr, "session profile link") {
		t.Fatalf("unexpected resume failure: %s", stderr)
	}
	if !strings.Contains(stderr, "cannot read gateway config") {
		t.Fatalf("stderr = %s, want provider config failure after session creation", stderr)
	}
	if _, err := os.Stat(filepath.Join(tmp, "home", "sessions", "new-session", "session.json")); err != nil {
		t.Fatalf("expected new session metadata: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tmp, "home", "sessions", "new-session", "events.jsonl")); err != nil {
		t.Fatalf("expected root event log: %v", err)
	}
}

func TestSessionAliasCreatesMissingSessionWhenAgentProvided(t *testing.T) {
	tmp := t.TempDir()
	relayHome := filepath.Join(tmp, "home")
	writeSmokeAgent(t, relayHome)

	t.Setenv("RELAY_HOME", relayHome)
	t.Setenv("RELAY_PROVIDER_GATEWAY_CONFIG", filepath.Join(tmp, "missing-provider-config.json"))

	code, stderr := captureRun(t, []string{
		"relay",
		"--agent", "smoke",
		"--session", "new-session",
	}, `{"type":"prompt","content":"hello"}`+"\n")

	if code != 1 {
		t.Fatalf("run exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr, "cannot read gateway config") {
		t.Fatalf("stderr = %s, want provider config failure after session creation", stderr)
	}
	if _, err := os.Stat(filepath.Join(tmp, "home", "sessions", "new-session", "session.json")); err != nil {
		t.Fatalf("expected new session metadata: %v", err)
	}
}

func TestLatestSessionIDUsesNewestSessionMetadata(t *testing.T) {
	root := filepath.Join(t.TempDir(), "sessions")
	oldSession := filepath.Join(root, "old")
	newSession := filepath.Join(root, "new")
	if err := os.MkdirAll(oldSession, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(newSession, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldSession, "session.json"), []byte(`{}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newSession, "session.json"), []byte(`{}`), 0644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-time.Hour)
	newTime := time.Now()
	if err := os.Chtimes(filepath.Join(oldSession, "session.json"), oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(newSession, "session.json"), newTime, newTime); err != nil {
		t.Fatal(err)
	}

	id, err := latestSessionID(root)
	if err != nil {
		t.Fatalf("latestSessionID: %v", err)
	}
	if id != "new" {
		t.Fatalf("id = %q, want new", id)
	}
}

func TestResolveSessionIDSupportsUniquePrefix(t *testing.T) {
	root := filepath.Join(t.TempDir(), "sessions")
	if err := os.MkdirAll(filepath.Join(root, "abcdef"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "xyz"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "abcdef", "session.json"), []byte(`{}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "xyz", "session.json"), []byte(`{}`), 0644); err != nil {
		t.Fatal(err)
	}

	id, err := resolveSessionID(root, "abc")
	if err != nil {
		t.Fatalf("resolveSessionID: %v", err)
	}
	if id != "abcdef" {
		t.Fatalf("id = %q, want abcdef", id)
	}
}

func TestResolveSessionIDPrefersExactMatch(t *testing.T) {
	root := filepath.Join(t.TempDir(), "sessions")
	for _, id := range []string{"abc", "abcdef"} {
		if err := os.MkdirAll(filepath.Join(root, id), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, id, "session.json"), []byte(`{}`), 0644); err != nil {
			t.Fatal(err)
		}
	}

	id, err := resolveSessionID(root, "abc")
	if err != nil {
		t.Fatalf("resolveSessionID: %v", err)
	}
	if id != "abc" {
		t.Fatalf("id = %q, want exact abc", id)
	}
}

func TestResolveSessionIDRejectsAmbiguousPrefix(t *testing.T) {
	root := filepath.Join(t.TempDir(), "sessions")
	for _, id := range []string{"abcdef", "abcxyz"} {
		if err := os.MkdirAll(filepath.Join(root, id), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, id, "session.json"), []byte(`{}`), 0644); err != nil {
			t.Fatal(err)
		}
	}

	_, err := resolveSessionID(root, "abc")
	if err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("err = %v, want ambiguous prefix", err)
	}
}

func TestResolveSessionIDKeepsMissingSelectorForCreation(t *testing.T) {
	root := filepath.Join(t.TempDir(), "sessions")
	id, err := resolveSessionID(root, "new-session")
	if err != nil {
		t.Fatalf("resolveSessionID: %v", err)
	}
	if id != "new-session" {
		t.Fatalf("id = %q, want new-session", id)
	}
}

func TestForkFlagCreatesForkedSessionBeforeProviderInit(t *testing.T) {
	tmp := t.TempDir()
	relayHome := filepath.Join(tmp, "home")
	profileDir := writeEffectiveSmokeProfile(t, relayHome)
	t.Setenv("RELAY_HOME", relayHome)
	t.Setenv("RELAY_PROVIDER_GATEWAY_CONFIG", filepath.Join(tmp, "missing-provider-config.json"))
	sourceSessionDir := filepath.Join(relayHome, "sessions", "source")
	ws, err := session.NewWorkspace(profileDir, sourceSessionDir)
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	log, err := storage.NewKernelEventLog(ws.KernelEventsFile, "source", "")
	if err != nil {
		t.Fatalf("NewKernelEventLog: %v", err)
	}
	if err := log.AppendMessage(map[string]any{"role": "user", "content": "root"}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	code, stderr := captureRun(t, []string{
		"relay",
		"--fork", "source",
	}, `{"type":"prompt","content":"hello"}`+"\n")
	if code != 1 {
		t.Fatalf("run exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr, "cannot read gateway config") {
		t.Fatalf("stderr = %s, want provider config failure after fork creation", stderr)
	}

	entries, err := os.ReadDir(filepath.Join(relayHome, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	var forked []string
	for _, entry := range entries {
		if entry.IsDir() && entry.Name() != "source" {
			forked = append(forked, entry.Name())
		}
	}
	if len(forked) != 1 {
		t.Fatalf("forked sessions = %#v", forked)
	}
	forkLog, err := storage.NewKernelEventLog(filepath.Join(relayHome, "sessions", forked[0], "events.jsonl"), forked[0], "")
	if err != nil {
		t.Fatalf("fork log: %v", err)
	}
	header := forkLog.Header()
	if header["parentSession"] != sourceSessionDir {
		t.Fatalf("fork header = %#v", header)
	}
}

func TestNoSessionUsesTemporarySessionDirectory(t *testing.T) {
	tmp := t.TempDir()
	relayHome := filepath.Join(tmp, "home")
	writeSmokeAgent(t, relayHome)
	t.Setenv("RELAY_HOME", relayHome)
	t.Setenv("RELAY_PROVIDER_GATEWAY_CONFIG", filepath.Join(tmp, "missing-provider-config.json"))

	code, stderr := captureRun(t, []string{
		"relay",
		"--agent", "smoke",
		"--no-session",
	}, `{"type":"prompt","content":"hello"}`+"\n")
	if code != 1 {
		t.Fatalf("run exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr, "cannot read gateway config") {
		t.Fatalf("stderr = %s, want provider config failure after temporary session creation", stderr)
	}
	if entries, err := os.ReadDir(filepath.Join(relayHome, "sessions")); err == nil && len(entries) > 0 {
		t.Fatalf("persistent sessions created despite --no-session: %#v", entries)
	}
}

func TestNoSessionRejectsResumeFlags(t *testing.T) {
	tmp := t.TempDir()
	relayHome := filepath.Join(tmp, "home")
	t.Setenv("RELAY_HOME", relayHome)

	code, stderr := captureRun(t, []string{
		"relay",
		"--no-session",
		"--session", "existing",
	}, "")
	if code != 1 {
		t.Fatalf("run exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr, "--no-session cannot be combined") {
		t.Fatalf("stderr = %s", stderr)
	}
}

func TestResumeFlagUsesLatestSession(t *testing.T) {
	assertLatestSessionFlag(t, "--resume")
}

func TestContinueFlagUsesLatestSession(t *testing.T) {
	assertLatestSessionFlag(t, "--continue")
}

func assertLatestSessionFlag(t *testing.T, flagName string) {
	t.Helper()
	tmp := t.TempDir()
	relayHome := filepath.Join(tmp, "home")
	profileDir := writeEffectiveSmokeProfile(t, relayHome)
	t.Setenv("RELAY_HOME", relayHome)
	t.Setenv("RELAY_PROVIDER_GATEWAY_CONFIG", filepath.Join(tmp, "missing-provider-config.json"))

	oldSession := filepath.Join(relayHome, "sessions", "old")
	newSession := filepath.Join(relayHome, "sessions", "new")
	for _, dir := range []string{oldSession, newSession} {
		if _, err := session.NewWorkspace(profileDir, dir); err != nil {
			t.Fatalf("NewWorkspace %s: %v", dir, err)
		}
	}
	oldTime := time.Now().Add(-time.Hour)
	newTime := time.Now()
	if err := os.Chtimes(filepath.Join(oldSession, "session.json"), oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(newSession, "session.json"), newTime, newTime); err != nil {
		t.Fatal(err)
	}

	code, stderr := captureRun(t, []string{
		"relay",
		flagName,
	}, `{"type":"prompt","content":"hello"}`+"\n")
	if code != 1 {
		t.Fatalf("run exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr, "cannot read gateway config") {
		t.Fatalf("stderr = %s", stderr)
	}
	latest, err := latestSessionID(filepath.Join(relayHome, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	if latest != "new" {
		t.Fatalf("latest = %q, want new", latest)
	}
}

func TestRejectsUnsupportedMode(t *testing.T) {
	code, stderr := captureRun(t, []string{
		"relay",
		"--mode", "bogus",
	}, "")
	if code != 1 {
		t.Fatalf("run exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr, "unsupported mode") {
		t.Fatalf("stderr = %s", stderr)
	}
}

func TestPrintModeRequiresPrompt(t *testing.T) {
	code, stderr := captureRun(t, []string{
		"relay",
		"--agent", "smoke",
		"--mode", "print",
	}, "")
	if code != 1 {
		t.Fatalf("run exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr, "print mode requires a non-empty prompt") {
		t.Fatalf("stderr = %s", stderr)
	}
}

func TestRPCModeRejectsPositionalPrompt(t *testing.T) {
	code, stderr := captureRun(t, []string{
		"relay",
		"--mode", "rpc",
		"hello",
	}, "")
	if code != 1 {
		t.Fatalf("run exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr, "rpc mode does not accept positional prompts") {
		t.Fatalf("stderr = %s", stderr)
	}
}
