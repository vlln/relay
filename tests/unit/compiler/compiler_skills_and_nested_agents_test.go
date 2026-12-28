package compiler_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"relay/ext/compiler"
)

func TestSkillDiscoveryPrecedenceSymlinkAndTraversalRejection(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()

	// Global skill "alpha"
	globalAlpha := filepath.Join(home, ".relay", "skills", "alpha")
	if err := os.MkdirAll(globalAlpha, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalAlpha, "SKILL.md"), []byte("---\ndescription: global alpha\n---\nGLOBAL_BODY"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Project skill "alpha" overrides global, plus symlinked skill "beta"
	projAlpha := filepath.Join(work, ".agents", "skills", "alpha")
	if err := os.MkdirAll(projAlpha, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projAlpha, "SKILL.md"), []byte("---\ndescription: project alpha\n---\nPROJECT_BODY"), 0o644); err != nil {
		t.Fatal(err)
	}
	realBeta := filepath.Join(t.TempDir(), "real-beta")
	if err := os.MkdirAll(realBeta, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realBeta, "SKILL.md"), []byte("First line beta desc\nBody"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realBeta, filepath.Join(work, ".agents", "skills", "beta")); err != nil {
		t.Fatal(err)
	}

	skills := compiler.ListAvailableSkills(work, home)
	if len(skills) != 2 || skills[0].Name != "alpha" || skills[0].Description != "project alpha" || skills[1].Name != "beta" {
		t.Fatalf("unexpected discovered skills: %+v", skills)
	}

	expanded, err := compiler.ExpandSkillCommand(work, home, "/skill:alpha do the thing")
	if err != nil {
		t.Fatalf("ExpandSkillCommand: %v", err)
	}
	if !strings.Contains(expanded, "PROJECT_BODY") || strings.Contains(expanded, "GLOBAL_BODY") || !strings.HasSuffix(expanded, "do the thing") {
		t.Fatalf("unexpected expanded skill: %q", expanded)
	}

	for _, bad := range []string{"/skill:../escape", "/skill:a/b", "/skill:.", "/skill:..", "/skill:"} {
		if _, err := compiler.ExpandSkillCommand(work, home, bad); err == nil {
			t.Fatalf("expected traversal/invalid skill %q to fail", bad)
		}
	}
}

func TestNestedAgentsTrackerDeduplicationAndWorkspaceBoundary(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "AGENTS.md"), []byte("OUTSIDE_SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("ROOT_RULE"), 0o644); err != nil {
		t.Fatal(err)
	}
	deep := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "AGENTS.md"), []byte("A_RULE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, "AGENTS.md"), []byte("B_RULE"), 0o644); err != nil {
		t.Fatal(err)
	}

	tr := compiler.NewNestedAgentsTracker(root)
	tr.MarkSeen(filepath.Join(root, "AGENTS.md"))

	// Outside workspace must never leak.
	if got := tr.DiscoverForToolCall("read", map[string]any{"path": filepath.Join(outside, "f.txt")}); got != "" {
		t.Fatalf("expected outside path to return empty, got %q", got)
	}
	// Non-file tool must be ignored.
	if got := tr.DiscoverForToolCall("bash", map[string]any{"path": "a/b/f.txt"}); got != "" {
		t.Fatalf("expected non-file tool to return empty, got %q", got)
	}
	// First access to a/b/f.txt returns a/AGENTS.md then a/b/AGENTS.md (never root).
	got := tr.DiscoverForToolCall("read", map[string]any{"path": "a/b/f.txt"})
	if !strings.Contains(got, "A_RULE") || !strings.Contains(got, "B_RULE") || strings.Contains(got, "ROOT_RULE") {
		t.Fatalf("unexpected nested context: %q", got)
	}
	if strings.Index(got, "A_RULE") > strings.Index(got, "B_RULE") {
		t.Fatalf("expected ancestor AGENTS.md ordered before child: %q", got)
	}
	// Second access is deduplicated.
	if again := tr.DiscoverForToolCall("edit", map[string]any{"file_path": "a/b/other.go"}); again != "" {
		t.Fatalf("expected deduplicated second access to return empty, got %q", again)
	}
}

func TestDeriveModelProfileNamedProvidersAndCustomGateway(t *testing.T) {
	home := t.TempDir()
	relayDir := filepath.Join(home, ".relay")
	if err := os.MkdirAll(relayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgJSON := `{
  "providers": {
    "gw": {
      "protocol": "openai_chat",
      "base_url": "https://gw.internal/v1",
      "api_key_env": "GW_KEY",
      "headers": {"X-Env": "prod"}
    }
  }
}`
	if err := os.WriteFile(filepath.Join(relayDir, "config.json"), []byte(cfgJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	srcDir := t.TempDir()
	baseManifest := `{"version":3,"name":"base","provider":{"protocol":"openai_chat","base_url":"https://custom.local/v1","api_key_env":"CUSTOM_KEY","model":"m0","headers":{"X-Custom":"1"}}}`
	if err := os.WriteFile(filepath.Join(srcDir, "manifest.json"), []byte(baseManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "system.md"), []byte("sys"), 0o644); err != nil {
		t.Fatal(err)
	}
	baseProf := filepath.Join(t.TempDir(), "base-prof")
	if _, err := compiler.Build(srcDir, baseProf); err != nil {
		t.Fatal(err)
	}

	// 1. Slash-delimited model on custom gateway preserves custom BaseURL and Headers.
	derived1, err := compiler.DeriveModelProfile(baseProf, "qwen/qwen3-coder", t.TempDir(), home)
	if err != nil {
		t.Fatalf("DeriveModelProfile custom slash failed: %v", err)
	}
	raw1, _ := os.ReadFile(filepath.Join(derived1.OutDir, "manifest.json"))
	if !strings.Contains(string(raw1), "https://custom.local/v1") || !strings.Contains(string(raw1), "qwen/qwen3-coder") || !strings.Contains(string(raw1), "X-Custom") {
		t.Fatalf("custom gateway settings lost on DeriveModelProfile: %s", raw1)
	}

	// 2. Named provider switch via gw:anthropic/claude-sonnet-4 switches cleanly to gw.
	derived2, err := compiler.DeriveModelProfile(baseProf, "gw:anthropic/claude-sonnet-4", t.TempDir(), home)
	if err != nil {
		t.Fatalf("DeriveModelProfile named provider failed: %v", err)
	}
	raw2, _ := os.ReadFile(filepath.Join(derived2.OutDir, "manifest.json"))
	if !strings.Contains(string(raw2), "https://gw.internal/v1") || !strings.Contains(string(raw2), "anthropic/claude-sonnet-4") || !strings.Contains(string(raw2), "X-Env") {
		t.Fatalf("named provider settings missing in DeriveModelProfile: %s", raw2)
	}
}

func TestSkillFrontmatterBlockScalarDescriptions(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()

	writeSkill := func(dirName, content string) {
		t.Helper()
		dir := filepath.Join(work, ".agents", "skills", dirName)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeSkill("figure-to-code", "---\nname: figure-to-code\ndescription: >\n  Convert a scientific figure\n  into reproducible code.\nmetadata:\n  name: nested-should-not-override\n---\nBody text\n")
	writeSkill("literal-strip", "---\ndescription: |-\n  Line one.\n  Line two.\n---\nBody text\n")
	writeSkill("folded-plain", "---\ndescription: First part\n  second part\n---\nBody text\n")

	skills := compiler.ListAvailableSkills(work, home)
	byName := make(map[string]string, len(skills))
	for _, sk := range skills {
		byName[sk.Name] = sk.Description
	}
	if got := byName["figure-to-code"]; got != "Convert a scientific figure into reproducible code." {
		t.Fatalf("folded block scalar parsed as %q", got)
	}
	if got := byName["literal-strip"]; got != "Line one. Line two." {
		t.Fatalf("literal-strip block scalar parsed as %q", got)
	}
	if got := byName["folded-plain"]; got != "First part second part" {
		t.Fatalf("multiline plain scalar parsed as %q", got)
	}

	// Verify compiled profile <available_skills> catalog uses the same parsed descriptions
	// and never lets nested `metadata.name` clobber the top-level skill name.
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "manifest.json"), []byte(`{"version":3,"name":"test","provider":{"protocol":"openai_chat","base_url":"https://example.local/v1","api_key_env":"K","model":"m"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "system.md"), []byte("sys"), 0o644); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(t.TempDir(), "out")
	if _, err := compiler.BuildWithOptions(srcDir, outDir, compiler.BuildOptions{
		SkillsDirs: []string{filepath.Join(work, ".agents", "skills")},
	}); err != nil {
		t.Fatalf("BuildWithOptions: %v", err)
	}
	sysBytes, err := os.ReadFile(filepath.Join(outDir, "system.md"))
	if err != nil {
		t.Fatal(err)
	}
	sys := string(sysBytes)
	if !strings.Contains(sys, "figure-to-code") || strings.Contains(sys, "nested-should-not-override") {
		t.Fatalf("nested metadata.name clobbered skill name in system.md:\n%s", sys)
	}
	if !strings.Contains(sys, "Convert a scientific figure into reproducible code.") || !strings.Contains(sys, "Line one. Line two.") {
		t.Fatalf("compiled <available_skills> missing block-scalar descriptions:\n%s", sys)
	}
}

