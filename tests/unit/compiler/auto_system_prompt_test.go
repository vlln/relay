package compiler_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"relay/ext/compiler"
	"relay/ext/store"
)

func writeAutoTestProviderConfig(t *testing.T, home string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(home, ".relay"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := `{"provider":{"protocol":"openai_chat","base_url":"http://127.0.0.1:9/v1","api_key_env":"TEST_KEY","model":"test-model"}}`
	if err := os.WriteFile(filepath.Join(home, ".relay", "config.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestBuildAutoDefaultsToPiPromptAndToolSet(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	workDir := filepath.Join(tmp, "repo")
	writeAutoTestProviderConfig(t, home)
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "AGENTS.md"), []byte("CUSTOM_PROJECT_RULE"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Default startup (no explicit ToolSets) must be pi: 4 tools + pi system prompt.
	res, err := compiler.BuildAuto(compiler.AutoConfig{
		WorkDir: workDir,
		HomeDir: home,
	})
	if err != nil {
		t.Fatalf("BuildAuto: %v", err)
	}
	prof, err := store.LoadProfile(res.OutDir)
	if err != nil {
		t.Fatal(err)
	}

	var toolNames []string
	for _, td := range prof.Manifest.Tools {
		toolNames = append(toolNames, td.Name)
	}
	if strings.Join(toolNames, ",") != "read,bash,edit,write" {
		t.Fatalf("expected default tools [read bash edit write], got %v", toolNames)
	}

	absWork, _ := filepath.Abs(workDir)
	for _, want := range []string{
		"You are an expert coding assistant operating inside pi",
		"- read: Read file contents",
		"edits[].oldText must match exactly",
		"Current date: " + time.Now().Format("2006-01-02"),
		"Current working directory: " + filepath.ToSlash(absWork),
		"CUSTOM_PROJECT_RULE",
	} {
		if !strings.Contains(prof.System, want) {
			t.Fatalf("expected system prompt to contain %q, got:\n%s", want, prof.System)
		}
	}
	for _, notWant := range []string{"{{", "}}", "read_file", "edit_file", "write_file"} {
		if strings.Contains(prof.System, notWant) {
			t.Fatalf("expected system prompt NOT to contain %q, got:\n%s", notWant, prof.System)
		}
	}
	// If a local pi installation is on PATH, docs paths must point at real files.
	if strings.Contains(prof.System, "Pi documentation (") {
		foundReadme := false
		for _, line := range strings.Split(prof.System, "\n") {
			if strings.HasPrefix(line, "- Main documentation: ") {
				foundReadme = true
				p := strings.TrimSpace(strings.TrimPrefix(line, "- Main documentation: "))
				if _, err := os.Stat(p); err != nil {
					t.Fatalf("pi README path %q does not exist: %v", p, err)
				}
			}
		}
		if !foundReadme {
			t.Fatal("expected Main documentation line when Pi documentation block is present")
		}
	}

	// Determinism: cached profile fingerprint must be stable on repeated builds.
	res2, err := compiler.BuildAuto(compiler.AutoConfig{
		WorkDir: workDir,
		HomeDir: home,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Fingerprint != res2.Fingerprint {
		t.Fatalf("BuildAuto prompt not deterministic: %+v vs %+v", res, res2)
	}

	// Explicit --tool-sets override still mounts custom tool sets.
	fsRes, err := compiler.BuildAuto(compiler.AutoConfig{
		WorkDir:  workDir,
		HomeDir:  home,
		ToolSets: []string{"fs"},
	})
	if err != nil {
		t.Fatal(err)
	}
	fsProf, err := store.LoadProfile(fsRes.OutDir)
	if err != nil {
		t.Fatal(err)
	}
	foundReadFile := false
	for _, td := range fsProf.Manifest.Tools {
		if td.Name == "read_file" {
			foundReadFile = true
		}
	}
	if !foundReadFile {
		t.Fatalf("expected explicit --tool-sets fs to mount read_file, got %#v", fsProf.Manifest.Tools)
	}

	// Model switches via DeriveModelProfile keep pi system prompt and pi tools.
	derived, err := compiler.DeriveModelProfile(res.OutDir, "gpt-4o-mini", t.TempDir(), home)
	if err != nil {
		t.Fatalf("DeriveModelProfile: %v", err)
	}
	dProf, err := store.LoadProfile(derived.OutDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(dProf.Manifest.Tools) != 4 || !strings.Contains(dProf.System, "operating inside pi") || !strings.Contains(dProf.System, "CUSTOM_PROJECT_RULE") {
		t.Fatalf("derived profile lost pi system prompt or pi tools: tools=%v", dProf.Manifest.Tools)
	}
}

// TestBuildAutoPiPromptWithoutPiOnPath guards machines that do not have the pi CLI
// installed (e.g. release-archive users and CI runners): omitting the Pi docs block
// must never drop the Current date / Current working directory footer lines.
func TestBuildAutoPiPromptWithoutPiOnPath(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no pi executable discoverable

	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	workDir := filepath.Join(tmp, "repo")
	writeAutoTestProviderConfig(t, home)
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	res, err := compiler.BuildAuto(compiler.AutoConfig{WorkDir: workDir, HomeDir: home})
	if err != nil {
		t.Fatalf("BuildAuto: %v", err)
	}
	prof, err := store.LoadProfile(res.OutDir)
	if err != nil {
		t.Fatal(err)
	}

	absWork, _ := filepath.Abs(workDir)
	for _, want := range []string{
		"You are an expert coding assistant operating inside pi",
		"Current date: " + time.Now().Format("2006-01-02"),
		"Current working directory: " + filepath.ToSlash(absWork),
	} {
		if !strings.Contains(prof.System, want) {
			t.Fatalf("pi-less system prompt missing %q, got:\n%s", want, prof.System)
		}
	}
	for _, notWant := range []string{"{{", "}}", "Pi documentation (", "PI_README_PATH"} {
		if strings.Contains(prof.System, notWant) {
			t.Fatalf("pi-less system prompt must not contain %q, got:\n%s", notWant, prof.System)
		}
	}
}
