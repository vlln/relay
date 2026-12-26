package compiler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"relay/ext/compiler"
	"relay/ext/provider"
	"relay/ext/store"
	"relay/internal/trace"
)

func TestAgentsSkillsDiscoveryAndBundledResources(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	if err := os.MkdirAll(filepath.Join(work, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Global ~/.agents/skills/global-s
	gSkill := filepath.Join(home, ".agents", "skills", "global-s")
	if err := os.MkdirAll(gSkill, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gSkill, "SKILL.md"), []byte("---\nname: global-s\ndescription: global skill\n---\n# Global\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Project .agents/skills/proj-s with bundled references/spec.md
	pSkill := filepath.Join(work, ".agents", "skills", "proj-s")
	if err := os.MkdirAll(filepath.Join(pSkill, "references"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pSkill, "SKILL.md"), []byte("---\nname: proj-s\ndescription: project skill\n---\n# Proj\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pSkill, "references", "spec.md"), []byte("SPEC_BODY_42"), 0o644); err != nil {
		t.Fatal(err)
	}

	// .claude/skills MUST NOT be scanned (user explicitly scoped to .agents only).
	cSkill := filepath.Join(work, ".claude", "skills", "claude-only")
	if err := os.MkdirAll(cSkill, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cSkill, "SKILL.md"), []byte("---\nname: claude-only\ndescription: should be ignored\n---\n# Ignored\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("OPENAI_API_KEY", "sk-test")
	res, err := compiler.BuildAuto(compiler.AutoConfig{
		WorkDir: work,
		HomeDir: home,
	})
	if err != nil {
		t.Fatalf("BuildAuto: %v", err)
	}
	prof, err := store.LoadProfile(res.OutDir)
	if err != nil {
		t.Fatalf("LoadProfile: %v", err)
	}
	if !strings.Contains(prof.System, "- global-s ") || !strings.Contains(prof.System, "- proj-s ") {
		t.Fatalf("expected global-s and proj-s in system.md:\n%s", prof.System)
	}
	if strings.Contains(prof.System, "claude-only") {
		t.Fatalf(".claude/skills should NOT be discovered, got:\n%s", prof.System)
	}

	// Verify location paths are listed, read_skill is NOT injected, and no skills/ copy is written.
	if !strings.Contains(prof.System, filepath.Join(pSkill, "SKILL.md")) {
		t.Fatalf("expected proj-s SKILL.md location in system.md:\n%s", prof.System)
	}
	for _, td := range prof.Manifest.Tools {
		if td.Name == "read_skill" {
			t.Fatalf("read_skill must not be auto-injected: %#v", prof.Manifest.Tools)
		}
	}
	if _, err := os.Stat(filepath.Join(res.OutDir, "skills")); !os.IsNotExist(err) {
		t.Fatalf("skills must not be copied into cached profile: stat err=%v", err)
	}
	// Verify --tool-sets pi stays strictly 4 tools even when skills exist!
	piRes, err := compiler.BuildAuto(compiler.AutoConfig{WorkDir: work, HomeDir: home, ToolSets: []string{"pi"}})
	if err != nil {
		t.Fatalf("BuildAuto pi: %v", err)
	}
	piProf, err := store.LoadProfile(piRes.OutDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(piProf.Manifest.Tools) != 4 {
		t.Fatalf("expected strictly 4 tools for --tool-sets pi, got %d: %#v", len(piProf.Manifest.Tools), piProf.Manifest.Tools)
	}
}

func TestThinkingLevelsAndProviderWirePayload(t *testing.T) {
	if _, _, err := compiler.ParseThinking("turbo"); err == nil {
		t.Fatal("expected invalid --thinking error")
	}
	var gotPayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotPayload)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer srv.Close()

	t.Setenv("OPENAI_API_KEY", "sk-test")
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	res, err := compiler.BuildAuto(compiler.AutoConfig{
		WorkDir:  t.TempDir(),
		HomeDir:  t.TempDir(),
		Thinking: "high",
	})
	if err != nil {
		t.Fatalf("BuildAuto thinking=high: %v", err)
	}
	prof, err := store.LoadProfile(res.OutDir)
	if err != nil {
		t.Fatal(err)
	}
	if prof.Manifest.Options.Reasoning == nil || prof.Manifest.Options.Reasoning.Effort != "high" || prof.Manifest.Options.MaxTokens <= prof.Manifest.Options.Reasoning.BudgetTokens {
		t.Fatalf("unexpected reasoning options: %+v max_tokens=%d", prof.Manifest.Options.Reasoning, prof.Manifest.Options.MaxTokens)
	}
	client := provider.NewClient(prof)
	_, err = client.Stream(context.Background(), trace.ModelRequest{
		Model:    prof.Manifest.Provider.Model,
		Options:  prof.Manifest.Options,
		Messages: []trace.ModelMessage{{Role: "user", Content: []trace.Block{{Type: trace.BlockText, Text: "hi"}}}},
	}, nil)
	if err != nil {
		t.Fatalf("provider.Stream: %v", err)
	}
	if gotPayload["reasoning_effort"] != "high" {
		t.Fatalf("expected reasoning_effort=high in OpenAI chat payload, got %v", gotPayload["reasoning_effort"])
	}
}

func TestSkillSymlinkAndFrontmatterQuotes(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	extSkill := filepath.Join(t.TempDir(), "external-sym")
	if err := os.MkdirAll(extSkill, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extSkill, "SKILL.md"), []byte("---\nname: symskill\ndescription: \"quoted sym desc\"\n---\nSYM_BODY\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	skillsRoot := filepath.Join(work, ".agents", "skills")
	if err := os.MkdirAll(skillsRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extSkill, filepath.Join(skillsRoot, "symskill")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	quoteDir := filepath.Join(skillsRoot, "spec")
	if err := os.MkdirAll(quoteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(quoteDir, "SKILL.md"), []byte("---\nname: spec\ndescription: Special chars <x> & \"y\"\n---\nSPEC\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("OPENAI_API_KEY", "sk-test")
	res, err := compiler.BuildAuto(compiler.AutoConfig{WorkDir: work, HomeDir: home})
	if err != nil {
		t.Fatalf("BuildAuto: %v", err)
	}
	prof, err := store.LoadProfile(res.OutDir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prof.System, "- symskill ") || !strings.Contains(prof.System, "quoted sym desc") {
		t.Fatalf("symlinked skill not discovered or outer quotes not stripped:\n%s", prof.System)
	}
	if !strings.Contains(prof.System, `Special chars <x> & "y"`) {
		t.Fatalf("trailing quote in unquoted description was stripped:\n%s", prof.System)
	}
}

func TestConfigJSONThinkingAndOverride(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".relay"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENAI_API_KEY", "sk-test")

	// Valid thinking in config.json applies when CLI --thinking is omitted.
	if err := os.WriteFile(filepath.Join(home, ".relay", "config.json"), []byte(`{"thinking":"high"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := compiler.BuildAuto(compiler.AutoConfig{WorkDir: work, HomeDir: home})
	if err != nil {
		t.Fatalf("BuildAuto with config thinking=high: %v", err)
	}
	prof, err := store.LoadProfile(res.OutDir)
	if err != nil {
		t.Fatal(err)
	}
	if prof.Manifest.Options.Reasoning == nil || prof.Manifest.Options.Reasoning.Effort != "high" || prof.Manifest.Options.MaxTokens != 24576 {
		t.Fatalf("expected thinking=high from config.json, got reasoning=%+v max_tokens=%d", prof.Manifest.Options.Reasoning, prof.Manifest.Options.MaxTokens)
	}

	// Explicit CLI --thinking off overrides config.json thinking=high.
	resOff, err := compiler.BuildAuto(compiler.AutoConfig{WorkDir: work, HomeDir: home, Thinking: "off"})
	if err != nil {
		t.Fatalf("BuildAuto thinking=off override: %v", err)
	}
	profOff, err := store.LoadProfile(resOff.OutDir)
	if err != nil {
		t.Fatal(err)
	}
	if profOff.Manifest.Options.Reasoning != nil {
		t.Fatalf("expected CLI --thinking off to override config.json, got %+v", profOff.Manifest.Options.Reasoning)
	}

	// Invalid thinking in config.json must fail explicitly rather than being silently ignored.
	if err := os.WriteFile(filepath.Join(home, ".relay", "config.json"), []byte(`{"thinking":"bogus"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := compiler.BuildAuto(compiler.AutoConfig{WorkDir: work, HomeDir: home}); err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("expected invalid config.json thinking error, got %v", err)
	}
}
