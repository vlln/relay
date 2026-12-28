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

func TestBuildAutoDefaultsToRelayPromptAndMinimalTools(t *testing.T) {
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

	// Default startup (no explicit ToolSets): minimal 4 tools + self-contained Relay prompt.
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
		"You are an expert coding assistant operating inside relay",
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
	for _, notWant := range []string{"{{", "}}", "read_file", "edit_file", "write_file", "operating inside pi", "Pi documentation", "PI_README_PATH", "pi-coding-agent"} {
		if strings.Contains(prof.System, notWant) {
			t.Fatalf("expected system prompt NOT to contain %q, got:\n%s", notWant, prof.System)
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

	// Model switches via DeriveModelProfile keep the default prompt and 4 tools.
	derived, err := compiler.DeriveModelProfile(res.OutDir, "gpt-4o-mini", t.TempDir(), home)
	if err != nil {
		t.Fatalf("DeriveModelProfile: %v", err)
	}
	dProf, err := store.LoadProfile(derived.OutDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(dProf.Manifest.Tools) != 4 || !strings.Contains(dProf.System, "operating inside relay") && !strings.Contains(dProf.System, "operating inside pi") || !strings.Contains(dProf.System, "CUSTOM_PROJECT_RULE") {
		t.Fatalf("derived profile lost default prompt or tools: tools=%v", dProf.Manifest.Tools)
	}
}

// TestBuildAutoIgnoresExternalPiOnPath verifies complete independence from any local
// pi installation: even a fully valid pi-coding-agent package placed on PATH must
// produce byte-identical system prompt and identical profile fingerprint to a host
// with no pi executable at all.
func TestBuildAutoIgnoresExternalPiOnPath(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	workDir := filepath.Join(tmp, "repo")
	writeAutoTestProviderConfig(t, home)
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Construct a realistic decoy pi-coding-agent package and put its binary on PATH.
	pkgRoot := filepath.Join(tmp, "node_modules", "@earendil-works", "pi-coding-agent")
	binDir := filepath.Join(pkgRoot, "bin")
	for _, d := range []string{binDir, filepath.Join(pkgRoot, "docs"), filepath.Join(pkgRoot, "examples")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(pkgRoot, "package.json"), []byte(`{"name":"@earendil-works/pi-coding-agent"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgRoot, "README.md"), []byte("UNIQUE_DECOY_PI_DOC_SENTINEL"), 0o644); err != nil {
		t.Fatal(err)
	}
	piExe := filepath.Join(binDir, "pi")
	if err := os.WriteFile(piExe, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1) With decoy pi on PATH (fresh cache root).
	t.Setenv("PATH", binDir)
	cacheWithPi := filepath.Join(tmp, "cache-with-pi")
	resA, err := compiler.BuildAuto(compiler.AutoConfig{WorkDir: workDir, HomeDir: home, CacheRoot: cacheWithPi})
	if err != nil {
		t.Fatalf("BuildAuto (with decoy pi on PATH): %v", err)
	}
	profA, err := store.LoadProfile(resA.OutDir)
	if err != nil {
		t.Fatal(err)
	}

	// 2) With empty PATH (fresh cache root).
	t.Setenv("PATH", t.TempDir())
	cacheWithoutPi := filepath.Join(tmp, "cache-without-pi")
	resB, err := compiler.BuildAuto(compiler.AutoConfig{WorkDir: workDir, HomeDir: home, CacheRoot: cacheWithoutPi})
	if err != nil {
		t.Fatalf("BuildAuto (without pi on PATH): %v", err)
	}
	profB, err := store.LoadProfile(resB.OutDir)
	if err != nil {
		t.Fatal(err)
	}

	if profA.System != profB.System {
		t.Fatalf("system prompt depends on external pi availability:\nwith pi:\n%s\nwithout pi:\n%s", profA.System, profB.System)
	}
	if resA.Fingerprint != resB.Fingerprint {
		t.Fatalf("profile fingerprint depends on external pi availability: %s vs %s", resA.Fingerprint, resB.Fingerprint)
	}

	absWork, _ := filepath.Abs(workDir)
	for _, want := range []string{
		"operating inside relay",
		"Current date: " + time.Now().Format("2006-01-02"),
		"Current working directory: " + filepath.ToSlash(absWork),
	} {
		if !strings.Contains(profA.System, want) {
			t.Fatalf("default system prompt missing %q, got:\n%s", want, profA.System)
		}
	}
	for _, notWant := range []string{"{{", "}}", "Pi documentation", "PI_README_PATH", pkgRoot, "pi-coding-agent", "operating inside pi"} {
		if strings.Contains(profA.System, notWant) {
			t.Fatalf("default system prompt must not contain %q, got:\n%s", notWant, profA.System)
		}
	}
}

func TestBuildAutoCustomSystemPromptPrecedenceAndVariables(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	workDir := filepath.Join(tmp, "repo")
	writeAutoTestProviderConfig(t, home)
	if err := os.MkdirAll(filepath.Join(workDir, ".relay"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "AGENTS.md"), []byte("ORTHOGONAL_AGENTS_RULE"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. User-global ~/.relay/SYSTEM.md overrides built-in default while preserving AGENTS.md.
	globalSys := filepath.Join(home, ".relay", "SYSTEM.md")
	if err := os.WriteFile(globalSys, []byte("GLOBAL_CUSTOM_SYSTEM cwd={{CWD}} date={{DATE}}"), 0o644); err != nil {
		t.Fatal(err)
	}
	resGlobal, err := compiler.BuildAuto(compiler.AutoConfig{WorkDir: workDir, HomeDir: home})
	if err != nil {
		t.Fatalf("BuildAuto (global SYSTEM.md): %v", err)
	}
	profGlobal, err := store.LoadProfile(resGlobal.OutDir)
	if err != nil {
		t.Fatal(err)
	}
	absWork, _ := filepath.Abs(workDir)
	for _, want := range []string{"GLOBAL_CUSTOM_SYSTEM", filepath.ToSlash(absWork), time.Now().Format("2006-01-02"), "ORTHOGONAL_AGENTS_RULE"} {
		if !strings.Contains(profGlobal.System, want) {
			t.Fatalf("global SYSTEM.md missing %q, got:\n%s", want, profGlobal.System)
		}
	}
	if strings.Contains(profGlobal.System, "operating inside relay") {
		t.Fatalf("global SYSTEM.md should replace default prompt, got:\n%s", profGlobal.System)
	}

	// 2. Project-local <workDir>/.relay/SYSTEM.md overrides global ~/.relay/SYSTEM.md.
	localSys := filepath.Join(workDir, ".relay", "SYSTEM.md")
	if err := os.WriteFile(localSys, []byte("LOCAL_CUSTOM_SYSTEM"), 0o644); err != nil {
		t.Fatal(err)
	}
	resLocal, err := compiler.BuildAuto(compiler.AutoConfig{WorkDir: workDir, HomeDir: home})
	if err != nil {
		t.Fatalf("BuildAuto (local SYSTEM.md): %v", err)
	}
	profLocal, err := store.LoadProfile(resLocal.OutDir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(profLocal.System, "LOCAL_CUSTOM_SYSTEM") || strings.Contains(profLocal.System, "GLOBAL_CUSTOM_SYSTEM") {
		t.Fatalf("local SYSTEM.md should win over global, got:\n%s", profLocal.System)
	}
	if resLocal.Fingerprint == resGlobal.Fingerprint {
		t.Fatalf("expected different profile fingerprints for different SYSTEM.md files")
	}

	// 3. Explicit --system-prompt (file or inline text) overrides both.
	cliFile := filepath.Join(tmp, "explicit.md")
	if err := os.WriteFile(cliFile, []byte("CLI_FILE_SYSTEM"), 0o644); err != nil {
		t.Fatal(err)
	}
	resFile, err := compiler.BuildAuto(compiler.AutoConfig{WorkDir: workDir, HomeDir: home, SystemPrompt: cliFile})
	if err != nil {
		t.Fatalf("BuildAuto (CLI file): %v", err)
	}
	profFile, err := store.LoadProfile(resFile.OutDir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(profFile.System, "CLI_FILE_SYSTEM") || !strings.Contains(profFile.System, "ORTHOGONAL_AGENTS_RULE") {
		t.Fatalf("CLI file override unexpected:\n%s", profFile.System)
	}

	resInline, err := compiler.BuildAuto(compiler.AutoConfig{WorkDir: workDir, HomeDir: home, SystemPrompt: "INLINE_PROMPT_ONLY"})
	if err != nil {
		t.Fatalf("BuildAuto (CLI inline): %v", err)
	}
	profInline, err := store.LoadProfile(resInline.OutDir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(profInline.System, "INLINE_PROMPT_ONLY") {
		t.Fatalf("CLI inline override unexpected:\n%s", profInline.System)
	}

	// 4. Missing explicit .md path fails loudly instead of silently passing the path string as prompt text.
	if _, err := compiler.BuildAuto(compiler.AutoConfig{WorkDir: workDir, HomeDir: home, SystemPrompt: "./nonexistent-system.md"}); err == nil {
		t.Fatalf("expected error for missing explicit .md system prompt path")
	}
}
