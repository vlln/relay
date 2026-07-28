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

	if w.ManifestFile != filepath.Join(sessionDir, "manifest.json") {
		t.Fatalf("ManifestFile = %q", w.ManifestFile)
	}
	if w.RecordsDir != filepath.Join(sessionDir, "records") {
		t.Fatalf("RecordsDir = %q", w.RecordsDir)
	}
	if w.KernelLogFile != filepath.Join(sessionDir, "kernel.log") {
		t.Fatalf("KernelLogFile = %q", w.KernelLogFile)
	}
	if w.KernelModelStreamFile != filepath.Join(sessionDir, "kernel", "model-stream.jsonl") {
		t.Fatalf("KernelModelStreamFile = %q", w.KernelModelStreamFile)
	}
	if w.KernelModelLogFile != filepath.Join(sessionDir, "kernel", "model.err.log") {
		t.Fatalf("KernelModelLogFile = %q", w.KernelModelLogFile)
	}
	for _, path := range []string{
		filepath.Join(sessionDir, "session.json"),
		filepath.Join(sessionDir, "kernel.log"),
		filepath.Join(sessionDir, "kernel", "model-stream.jsonl"),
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
	expectedDir, _ := filepath.EvalSymlinks(profileDir)
	if resumed.SourceProfileDir != expectedDir {
		t.Fatalf("SourceProfileDir = %q, want %q", resumed.SourceProfileDir, expectedDir)
	}
	if resumed.ProfileDir != expectedDir {
		t.Fatalf("ProfileDir = %q, want %q", resumed.ProfileDir, expectedDir)
	}
	if resumed.SystemFile != filepath.Join(expectedDir, "system.md") {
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
	writeFile(t, filepath.Join(sessionDir, "session.json"), `{"version":3,"effectiveProfileHash":"hash123"}`)

	resumed, err := NewWorkspace("", sessionDir)
	if err != nil {
		t.Fatalf("NewWorkspace resume: %v", err)
	}
	expectedDir, _ := filepath.EvalSymlinks(profileDir)
	if resumed.ProfileDir != expectedDir {
		t.Fatalf("ProfileDir = %q, want %q", resumed.ProfileDir, expectedDir)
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
	writeFile(t, filepath.Join(sessionDir, "session.json"), `{"version":3,"effectiveProfile":"`+profileDir+`","effectiveProfileHash":"other"}`)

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
	expectedDir, _ := filepath.EvalSymlinks(profileDir)
	if source != expectedDir {
		t.Fatalf("fork source = %q, want %q", source, expectedDir)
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

// AC-0006-E-1: 旧布局（version 2 + events.jsonl）会话以 v2 存储二进制打开时报错，不做迁移。
func TestNewWorkspaceRejectsLegacyLayoutV2(t *testing.T) {
	root := t.TempDir()
	sessionDir := filepath.Join(root, "sessions", "legacy")
	if err := os.MkdirAll(sessionDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(sessionDir, "session.json"), `{"version":2,"effectiveProfileHash":"hash123"}`)
	writeFile(t, filepath.Join(sessionDir, "events.jsonl"), "{}\n")

	_, err := NewWorkspace("", sessionDir)
	if err == nil || !strings.Contains(err.Error(), "unsupported session layout version") {
		t.Fatalf("err = %v, want unsupported layout version", err)
	}
}
