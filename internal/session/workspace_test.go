package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewWorkspaceCreatesSessionMetadataAndRootEventLogPath(t *testing.T) {
	root := t.TempDir()
	cacheRoot := filepath.Join(root, "effective-profile")
	profileDir := filepath.Join(cacheRoot, "abcdef1234567890")
	if err := os.MkdirAll(profileDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(profileDir, "model.json"), `{"model":"test-model"}`)
	writeFile(t, filepath.Join(profileDir, "system.md"), "System.\n")
	t.Setenv("RELAY_EFFECTIVE_PROFILE_ROOT", cacheRoot)

	sessionDir := filepath.Join(root, "sessions", "session-a")
	w, err := NewWorkspace(profileDir, sessionDir)
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}

	if w.KernelEventsFile != filepath.Join(sessionDir, "events.jsonl") {
		t.Fatalf("KernelEventsFile = %q", w.KernelEventsFile)
	}
	if w.KernelLogFile != filepath.Join(sessionDir, "kernel.log") {
		t.Fatalf("KernelLogFile = %q", w.KernelLogFile)
	}
	if w.KernelProviderStreamFile != filepath.Join(sessionDir, "kernel", "provider-stream.jsonl") {
		t.Fatalf("KernelProviderStreamFile = %q", w.KernelProviderStreamFile)
	}
	if w.KernelProviderLogFile != filepath.Join(sessionDir, "kernel", "provider.err.log") {
		t.Fatalf("KernelProviderLogFile = %q", w.KernelProviderLogFile)
	}
	for _, path := range []string{
		filepath.Join(sessionDir, "session.json"),
		filepath.Join(sessionDir, "kernel.log"),
		filepath.Join(sessionDir, "kernel", "provider-stream.jsonl"),
		filepath.Join(sessionDir, "private"),
		filepath.Join(sessionDir, "shared"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("expected %s: %v", path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(sessionDir, "provider")); !os.IsNotExist(err) {
		t.Fatalf("provider directory should not be created, stat err = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(sessionDir, "profile")); !os.IsNotExist(err) {
		t.Fatalf("new v2 session should not create profile symlink, stat err = %v", err)
	}

	sessionJSON := readTextFile(t, filepath.Join(sessionDir, "session.json"))
	assertTextContains(t, sessionJSON, `"effectiveProfileHash": "abcdef1234567890"`)
	assertTextNotContains(t, sessionJSON, `"effectiveProfile":`)
}

func TestNewWorkspaceCanResumeLegacyLayout(t *testing.T) {
	root := t.TempDir()
	profileDir := filepath.Join(root, "effective-profile")
	if err := os.MkdirAll(profileDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(profileDir, "model.json"), `{"model":"test-model"}`)
	writeFile(t, filepath.Join(profileDir, "system.md"), "System.\n")

	sessionDir := filepath.Join(root, "sessions", "legacy")
	if err := os.MkdirAll(filepath.Join(sessionDir, "kernel"), 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(sessionDir, "kernel", "session-layout.json"), `{"version":2}`)
	if err := os.Symlink(profileDir, filepath.Join(sessionDir, "profile")); err != nil {
		t.Fatal(err)
	}

	w, err := NewWorkspace("", sessionDir)
	if err != nil {
		t.Fatalf("NewWorkspace legacy: %v", err)
	}
	if w.KernelEventsFile != filepath.Join(sessionDir, "kernel", "events.jsonl") {
		t.Fatalf("KernelEventsFile = %q", w.KernelEventsFile)
	}
}

func TestNewWorkspaceResumesProfileFromSessionMetadataWithoutSymlink(t *testing.T) {
	root := t.TempDir()
	cacheRoot := filepath.Join(root, "effective-profile")
	profileDir := filepath.Join(cacheRoot, "hash123")
	if err := os.MkdirAll(profileDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(profileDir, "model.json"), `{"model":"test-model"}`)
	writeFile(t, filepath.Join(profileDir, "system.md"), "System.\n")
	t.Setenv("RELAY_EFFECTIVE_PROFILE_ROOT", cacheRoot)

	sessionDir := filepath.Join(root, "sessions", "session-a")
	if _, err := NewWorkspace(profileDir, sessionDir); err != nil {
		t.Fatalf("NewWorkspace create: %v", err)
	}

	resumed, err := NewWorkspace("", sessionDir)
	if err != nil {
		t.Fatalf("NewWorkspace resume: %v", err)
	}
	if resumed.SourceProfileDir != profileDir {
		t.Fatalf("SourceProfileDir = %q, want %q", resumed.SourceProfileDir, profileDir)
	}
	if resumed.ProfileDir != profileDir {
		t.Fatalf("ProfileDir = %q, want %q", resumed.ProfileDir, profileDir)
	}
	if resumed.SystemFile != filepath.Join(profileDir, "system.md") {
		t.Fatalf("SystemFile = %q", resumed.SystemFile)
	}
	if _, err := os.Lstat(filepath.Join(sessionDir, "profile")); !os.IsNotExist(err) {
		t.Fatalf("profile symlink should not be required, stat err = %v", err)
	}
}

func TestNewWorkspaceResumesProfileByHashFromCacheRoot(t *testing.T) {
	root := t.TempDir()
	cacheRoot := filepath.Join(root, "effective-profiles")
	profileDir := filepath.Join(cacheRoot, "hash123")
	if err := os.MkdirAll(profileDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(profileDir, "model.json"), `{"model":"test-model"}`)
	writeFile(t, filepath.Join(profileDir, "system.md"), "System.\n")
	t.Setenv("RELAY_EFFECTIVE_PROFILE_ROOT", cacheRoot)

	sessionDir := filepath.Join(root, "sessions", "session-a")
	if err := os.MkdirAll(sessionDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(sessionDir, "session.json"), `{"version":2,"effectiveProfileHash":"hash123"}`)

	resumed, err := NewWorkspace("", sessionDir)
	if err != nil {
		t.Fatalf("NewWorkspace resume: %v", err)
	}
	if resumed.ProfileDir != profileDir {
		t.Fatalf("ProfileDir = %q, want %q", resumed.ProfileDir, profileDir)
	}
}

func TestNewWorkspaceRejectsEffectiveProfilePathHashMismatch(t *testing.T) {
	root := t.TempDir()
	profileDir := filepath.Join(root, "effective-profile", "hash123")
	if err := os.MkdirAll(profileDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(profileDir, "model.json"), `{"model":"test-model"}`)
	writeFile(t, filepath.Join(profileDir, "system.md"), "System.\n")

	sessionDir := filepath.Join(root, "sessions", "session-a")
	if err := os.MkdirAll(sessionDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(sessionDir, "session.json"), `{"version":2,"effectiveProfile":"`+profileDir+`","effectiveProfileHash":"other"}`)

	_, err := NewWorkspace("", sessionDir)
	if err == nil || !strings.Contains(err.Error(), "does not match hash") {
		t.Fatalf("err = %v", err)
	}
}

func TestForkProfileSourceUsesMetadataBoundProfileWithoutSymlink(t *testing.T) {
	root := t.TempDir()
	cacheRoot := filepath.Join(root, "effective-profile")
	profileDir := filepath.Join(cacheRoot, "hash123")
	if err := os.MkdirAll(profileDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(profileDir, "model.json"), `{"model":"test-model"}`)
	writeFile(t, filepath.Join(profileDir, "system.md"), "System.\n")
	t.Setenv("RELAY_EFFECTIVE_PROFILE_ROOT", cacheRoot)

	sessionDir := filepath.Join(root, "sessions", "session-a")
	if _, err := NewWorkspace(profileDir, sessionDir); err != nil {
		t.Fatalf("NewWorkspace create: %v", err)
	}
	resumed, err := NewWorkspace("", sessionDir)
	if err != nil {
		t.Fatalf("NewWorkspace resume: %v", err)
	}

	source, err := forkProfileSource(resumed)
	if err != nil {
		t.Fatalf("forkProfileSource: %v", err)
	}
	if source != profileDir {
		t.Fatalf("fork source = %q, want %q", source, profileDir)
	}
}

func readTextFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func assertTextContains(t *testing.T, haystack, needle string) {
	t.Helper()
	if !strings.Contains(haystack, needle) {
		t.Fatalf("expected %q to contain %q", haystack, needle)
	}
}

func assertTextNotContains(t *testing.T, haystack, needle string) {
	t.Helper()
	if strings.Contains(haystack, needle) {
		t.Fatalf("expected %q not to contain %q", haystack, needle)
	}
}
