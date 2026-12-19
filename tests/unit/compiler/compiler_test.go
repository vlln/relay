package compiler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"relay/ext/provider"
	"relay/ext/store"
	"relay/tests/testutil"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cli "relay/ext/chat"
	"relay/ext/compiler"
	"relay/ext/runtime"
	"relay/internal/trace"
)

func TestCompileAgentsMDAndProgressiveSkills(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	skillDir := filepath.Join(tmp, "extra-skills", "go-audit")
	unclosedDir := filepath.Join(tmp, "extra-skills", "unclosed")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(unclosedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{
  "version": 3,
  "name": "coder",
  "provider": {"protocol":"anthropic","base_url":"http://127.0.0.1","api_key_env":"TEST_KEY","model":"claude-test"},
  "options": {"max_tokens": 1024}
}`
	if err := os.WriteFile(filepath.Join(srcDir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	agentsMD := filepath.Join(tmp, "AGENTS.md")
	if err := os.WriteFile(agentsMD, []byte("Always run go test -race before committing."), 0o644); err != nil {
		t.Fatal(err)
	}
	skillBody := "---\nname: go-audit\ndescription: Audit Go concurrency and race conditions.\n---\n# Detailed Audit Steps\nSECRET_FULL_BODY_MARKER\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillBody), 0o644); err != nil {
		t.Fatal(err)
	}
	// Counterexample (Bug #6a): unclosed frontmatter must NOT scrape name/description from body.
	if err := os.WriteFile(filepath.Join(unclosedDir, "SKILL.md"), []byte("---\nname: hijacked\ndescription: wrong\n# no closing delimiter\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out1 := filepath.Join(tmp, "out1")
	res1, err := compiler.BuildWithOptions(srcDir, out1, compiler.BuildOptions{
		ContextFiles: []string{agentsMD},
		SkillsDirs:   []string{filepath.Join(tmp, "extra-skills")},
	})
	if err != nil {
		t.Fatalf("BuildWithOptions failed: %v", err)
	}
	sysBytes, err := os.ReadFile(filepath.Join(out1, "system.md"))
	if err != nil {
		t.Fatalf("read system.md: %v", err)
	}
	sysText := string(sysBytes)
	if !strings.Contains(sysText, `<project-context file="AGENTS.md">`) || !strings.Contains(sysText, "Always run go test -race") {
		t.Fatalf("AGENTS.md missing from compiled system.md: %q", sysText)
	}
	if !strings.Contains(sysText, "<available_skills>") || !strings.Contains(sysText, "go-audit [sha256:") {
		t.Fatalf("skill catalog with sha256 missing from compiled system.md: %q", sysText)
	}
	if strings.Contains(sysText, "SECRET_FULL_BODY_MARKER") {
		t.Fatalf("skill body leaked into system.md (violates progressive disclosure)")
	}
	if strings.Contains(sysText, "hijacked") {
		t.Fatalf("unclosed frontmatter scraped body metadata: %q", sysText)
	}

	// Counterexample (Bug #2): read_skill MUST be auto-declared in compiled manifest.json.
	prof1, err := store.LoadProfile(out1)
	if err != nil {
		t.Fatalf("store.LoadProfile(out1): %v", err)
	}
	foundReadSkill := false
	for _, td := range prof1.Manifest.Tools {
		if td.Name == "read_skill" {
			foundReadSkill = true
			break
		}
	}
	if !foundReadSkill {
		t.Fatalf("read_skill tool declaration missing from compiled manifest.json: %#v", prof1.Manifest.Tools)
	}

	// Verify Layer 1 read_skill loads full body and blocks path traversal.
	reg := runtime.NewRegistry()
	defer reg.Close()
	reg.RegisterSkills(filepath.Join(out1, "skills"))

	r1, ab := reg.Execute(context.Background(), []trace.Block{{
		Type: trace.BlockToolUse, ID: "s1", Name: "read_skill", Input: map[string]any{"name": "go-audit"},
	}}, nil, nil)
	if ab || len(r1) != 1 || r1[0].IsError || !strings.Contains(r1[0].Content, "SECRET_FULL_BODY_MARKER") {
		t.Fatalf("read_skill failed: ab=%v res=%#v", ab, r1)
	}

	rBad, _ := reg.Execute(context.Background(), []trace.Block{{
		Type: trace.BlockToolUse, ID: "s2", Name: "read_skill", Input: map[string]any{"name": "../manifest.json"},
	}}, nil, nil)
	if len(rBad) != 1 || !rBad[0].IsError {
		t.Fatalf("expected path traversal rejection, got %#v", rBad)
	}

	// Counterexample (Bug #1): editing ONLY SKILL.md body (same description) MUST mutate profile_fingerprint.
	skillBodyEdited := "---\nname: go-audit\ndescription: Audit Go concurrency and race conditions.\n---\n# Detailed Audit Steps\nMODIFIED_BODY_CONTENT\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillBodyEdited), 0o644); err != nil {
		t.Fatal(err)
	}
	out2 := filepath.Join(tmp, "out2")
	res2, err := compiler.BuildWithOptions(srcDir, out2, compiler.BuildOptions{
		ContextFiles: []string{agentsMD},
		SkillsDirs:   []string{filepath.Join(tmp, "extra-skills")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res1.Fingerprint == res2.Fingerprint {
		t.Fatalf("editing SKILL.md body did not mutate profile_fingerprint (both=%s)", res1.Fingerprint)
	}
}

func TestCompilerToolSetsContractAndUnknownRejection(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	outDir := filepath.Join(tmp, "out")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{"name":"coder","provider":{"protocol":"anthropic","base_url":"https://api.anthropic.com","api_key_env":"ANTHROPIC_API_KEY","model":"claude-sonnet-4-20250514"},"tool_sets":["fs","shell"]}`
	_ = os.WriteFile(filepath.Join(srcDir, "manifest.json"), []byte(manifest), 0o644)
	_ = os.WriteFile(filepath.Join(srcDir, "system.md"), []byte("You are a coding agent."), 0o644)

	// Unknown toolset must fail closed.
	if _, err := compiler.BuildWithOptions(srcDir, filepath.Join(tmp, "bad"), compiler.BuildOptions{ToolSets: []string{"nonexistent_toolset"}}); err == nil {
		t.Fatal("expected error for unknown tool_set")
	}

	// Overlapping "fs" across manifest + BuildOptions must deduplicate cleanly.
	res, err := compiler.BuildWithOptions(srcDir, outDir, compiler.BuildOptions{ToolSets: []string{"pty", "fs"}})
	if err != nil {
		t.Fatalf("BuildWithOptions: %v", err)
	}
	if res.Fingerprint == "" {
		t.Fatal("expected non-empty fingerprint")
	}
	raw, err := os.ReadFile(filepath.Join(outDir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var compiled struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &compiled); err != nil {
		t.Fatal(err)
	}
	got := make(map[string]int)
	for _, td := range compiled.Tools {
		got[td.Name]++
	}
	// Cross-check against real --list-tools output from each ext binary (anti-drift contract).
	for _, pkg := range []string{"ext/relay-tool-fs", "ext/relay-tool-shell", "ext/relay-tool-pty"} {
		bin := testutil.BuildBinary(t, pkg)
		out, err := exec.Command(bin, "--list-tools").Output()
		if err != nil {
			t.Fatalf("%s --list-tools: %v", pkg, err)
		}
		var decls []struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(out, &decls); err != nil {
			t.Fatalf("%s --list-tools json: %v", pkg, err)
		}
		for _, d := range decls {
			if got[d.Name] != 1 {
				t.Fatalf("expected tool %q from %s exactly once in compiled manifest, got count=%d", d.Name, pkg, got[d.Name])
			}
		}
	}
}

func TestZeroConfigAutoProfileAndContinue(t *testing.T) {
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	sub := filepath.Join(repo, "sub")
	home := filepath.Join(tmp, "home")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".relay", "skills", "demo-skill"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".relay"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".relay", "config.json"), []byte(`{"provider":{"protocol":"anthropic","base_url":"http://127.0.0.1:9","api_key_env":"TEST_KEY","model":"claude-sonnet-4-5"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte("ROOT_AGENTS_RULE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "CLAUDE.md"), []byte("SUB_CLAUDE_RULE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".relay", "skills", "demo-skill", "SKILL.md"), []byte("---\nname: demo-skill\ndescription: Demo auto-discovered skill.\n---\nBODY\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res1, err := compiler.BuildAuto(compiler.AutoConfig{
		WorkDir: sub,
		HomeDir: home,
	})
	if err != nil {
		t.Fatalf("BuildAuto failed: %v", err)
	}
	res2, err := compiler.BuildAuto(compiler.AutoConfig{
		WorkDir: sub,
		HomeDir: home,
	})
	if err != nil {
		t.Fatalf("BuildAuto cached failed: %v", err)
	}
	if res1.OutDir != res2.OutDir || res1.Fingerprint != res2.Fingerprint {
		t.Fatalf("expected deterministic cache hit: %+v vs %+v", res1, res2)
	}
	prof, err := store.LoadProfile(res1.OutDir)
	if err != nil {
		t.Fatalf("profile.Load: %v", err)
	}
	if !strings.Contains(prof.System, "ROOT_AGENTS_RULE") || !strings.Contains(prof.System, "SUB_CLAUDE_RULE") || !strings.Contains(prof.System, "demo-skill") {
		t.Fatalf("expected discovered context & skills in system.md, got:\n%s", prof.System)
	}
	toolNames := make(map[string]bool)
	for _, td := range prof.Manifest.Tools {
		toolNames[td.Name] = true
	}
	for _, want := range []string{"read_file", "bash", "pty_open", "subagent", "web_fetch", "read_skill"} {
		if !toolNames[want] {
			t.Fatalf("missing auto tool %q in %v", want, toolNames)
		}
	}

	// Verify LatestSession picks newest valid session directory.
	sessRoot := filepath.Join(tmp, "sessions")
	sOld := filepath.Join(sessRoot, "20260101-000001")
	sNew := filepath.Join(sessRoot, "20260101-000002")
	_ = os.MkdirAll(sOld, 0o755)
	_ = os.MkdirAll(sNew, 0o755)
	_ = os.WriteFile(filepath.Join(sOld, "manifest.json"), []byte("{}\n"), 0o644)
	oldTime := time.Now().Add(-1 * time.Hour)
	_ = os.Chtimes(filepath.Join(sOld, "manifest.json"), oldTime, oldTime)
	_ = os.WriteFile(filepath.Join(sNew, "manifest.json"), []byte("{}\n"), 0o644)
	latest, err := compiler.LatestSession(sessRoot)
	if err != nil || latest != sNew {
		t.Fatalf("LatestSession = %q, err=%v (want %q)", latest, err, sNew)
	}
}

// TestPropertyConcurrentBuildAuto verifies 16-way concurrent zero-config profile
// compilation + caching into the same CacheRoot never races or exposes partial state.
func TestPropertyConcurrentBuildAuto(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	cacheRoot := filepath.Join(tmp, "cache")
	_ = os.MkdirAll(filepath.Join(home, ".relay"), 0o755)
	_ = os.WriteFile(filepath.Join(home, ".relay", "config.json"), []byte(`{"provider":{"protocol":"anthropic","base_url":"http://127.0.0.1:9","api_key_env":"TEST_KEY","model":"claude-sonnet-4-5"}}`), 0o644)
	_ = os.WriteFile(filepath.Join(tmp, "AGENTS.md"), []byte("CONCURRENT_RULE"), 0o644)

	const workers = 16
	var wg sync.WaitGroup
	results := make([]compiler.BuildResult, workers)
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, err := compiler.BuildAuto(compiler.AutoConfig{
				WorkDir:   tmp,
				HomeDir:   home,
				CacheRoot: cacheRoot,
			})
			results[idx] = res
			errs[idx] = err
			if err == nil {
				if _, lerr := store.LoadProfile(res.OutDir); lerr != nil {
					errs[idx] = fmt.Errorf("profile.Load after BuildAuto: %w", lerr)
				}
			}
		}(i)
	}
	wg.Wait()

	fp0 := results[0].Fingerprint
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if results[i].Fingerprint != fp0 || results[i].OutDir != results[0].OutDir {
			t.Fatalf("worker %d mismatch: %+v vs %+v", i, results[i], results[0])
		}
	}
}

func TestEdgeCasesModelVendorSwitchCustomProxyAndPunctuatedRefs(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	cacheRoot := filepath.Join(tmp, "cache")
	_ = os.MkdirAll(home, 0o755)
	t.Setenv("DEEPSEEK_API_KEY", "ds-k")
	t.Setenv("OPENAI_API_KEY", "oai-k")
	t.Setenv("OPENAI_BASE_URL", "")

	// 1. Same-protocol cross-vendor switch: deepseek-chat -> gpt-4o must update BaseURL, APIKeyEnv, Modalities.
	dsRes, err := compiler.BuildAuto(compiler.AutoConfig{
		WorkDir:   tmp,
		HomeDir:   home,
		ModelSpec: "deepseek/deepseek-chat",
		CacheRoot: cacheRoot,
	})
	if err != nil {
		t.Fatalf("BuildAuto deepseek failed: %v", err)
	}
	oaiRes, err := compiler.DeriveModelProfile(dsRes.OutDir, "gpt-4o", cacheRoot, home)
	if err != nil {
		t.Fatalf("DeriveModelProfile gpt-4o failed: %v", err)
	}
	oaiProf, err := store.LoadProfile(oaiRes.OutDir)
	if err != nil {
		t.Fatalf("profile.Load oai: %v", err)
	}
	oaiTr := provider.ParseTransport(oaiProf.RawManifest)
	if oaiTr.BaseURL != "https://api.openai.com/v1" || oaiTr.APIKeyEnv != "OPENAI_API_KEY" || !oaiProf.Manifest.Provider.SupportsMedia("image/png") {
		t.Fatalf("expected vendor switch to OpenAI, got %+v", oaiProf.Manifest.Provider)
	}

	// 2. Custom proxy model switch must preserve custom BaseURL and APIKeyEnv.
	customSrc := filepath.Join(tmp, "custom-src")
	customOut := filepath.Join(tmp, "custom-out")
	_ = os.MkdirAll(customSrc, 0o755)
	_ = os.WriteFile(filepath.Join(customSrc, "manifest.json"), []byte(`{
  "version": 3,
  "name": "local",
  "provider": {"protocol":"openai_chat","base_url":"http://127.0.0.1:11434/v1","api_key_env":"LOCAL_KEY","model":"qwen2.5-coder"}
}`), 0o644)
	if _, err := compiler.Build(customSrc, customOut); err != nil {
		t.Fatalf("Build custom: %v", err)
	}
	derivedCustom, err := compiler.DeriveModelProfile(customOut, "llama3.3", cacheRoot, home)
	if err != nil {
		t.Fatalf("DeriveModelProfile custom: %v", err)
	}
	customProf, _ := store.LoadProfile(derivedCustom.OutDir)
	customTr := provider.ParseTransport(customProf.RawManifest)
	if customTr.BaseURL != "http://127.0.0.1:11434/v1" || customTr.APIKeyEnv != "LOCAL_KEY" || customProf.Manifest.Provider.Model != "llama3.3" {
		t.Fatalf("custom proxy should preserve BaseURL/APIKeyEnv, got %+v", customProf.Manifest.Provider)
	}

	// 3. Punctuated @file in prose: "check (@notes.txt), please."
	bin := testutil.BuildRelay(t)
	_ = os.WriteFile(filepath.Join(tmp, "notes.txt"), []byte("PUNCTUATED_NOTE_OK"), 0o644)
	var seenNote atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), "PUNCTUATED_NOTE_OK") {
			seenNote.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "c1",
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok"}}},
		})
	}))
	defer srv.Close()
	profDir := testutil.WriteCLITestProfile(t, srv.URL)
	var out, errOut bytes.Buffer
	err = cli.RunChat(cli.ChatConfig{
		BinaryPath: bin,
		ProfileDir: profDir,
		SessionDir: filepath.Join(tmp, "sess-punct"),
		WorkDir:    tmp,
		Prompt:     "check (@notes.txt), please.",
		Out:        &out,
		ErrOut:     &errOut,
	})
	if err != nil || !seenNote.Load() {
		t.Fatalf("expected punctuated @notes.txt to resolve, err=%v seen=%v stderr=%s", err, seenNote.Load(), errOut.String())
	}
}

func TestCompilerExtendsInheritanceAndCycleRejection(t *testing.T) {
	tmp := t.TempDir()
	baseDir := filepath.Join(tmp, "base")
	childDir := filepath.Join(tmp, "child")
	_ = os.MkdirAll(baseDir, 0o755)
	_ = os.MkdirAll(childDir, 0o755)

	_ = os.WriteFile(filepath.Join(baseDir, "manifest.json"), []byte(`{
  "version": 3,
  "name": "base",
  "provider": {"protocol":"openai_chat","base_url":"http://127.0.0.1:9","api_key_env":"K","model":"gpt-4o"}
}`), 0o644)
	_ = os.WriteFile(filepath.Join(baseDir, "system.md"), []byte("BASE_SYS\n"), 0o644)

	_ = os.WriteFile(filepath.Join(childDir, "manifest.json"), []byte(`{
  "extends": "../base",
  "name": "child",
  "tool_sets": ["fs"]
}`), 0o644)

	outDir := filepath.Join(tmp, "out")
	if _, err := compiler.Build(childDir, outDir); err != nil {
		t.Fatalf("Build with extends failed: %v", err)
	}
	prof, err := store.LoadProfile(outDir)
	if err != nil || prof.Manifest.Name != "child" || !strings.Contains(prof.System, "BASE_SYS") {
		t.Fatalf("unexpected compiled child profile: %+v err=%v", prof, err)
	}

	// Cyclic extends must fail cleanly.
	_ = os.WriteFile(filepath.Join(baseDir, "manifest.json"), []byte(`{"extends": "../child"}`), 0o644)
	if _, err := compiler.Build(childDir, filepath.Join(tmp, "out-cyc")); err == nil || !strings.Contains(err.Error(), "cyclic extends") {
		t.Fatalf("expected cyclic extends error, got %v", err)
	}

}

func TestRelayHomeEnvOverrideAndExplicitPrecedence(t *testing.T) {
	tmp := t.TempDir()
	relayHome := filepath.Join(tmp, "custom-relay-home")
	explicitHome := filepath.Join(tmp, "explicit-home")
	workDir := filepath.Join(tmp, "work")
	if err := os.MkdirAll(filepath.Join(relayHome, "skills", "home-skill"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(explicitHome, ".relay", "skills", "explicit-skill"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(relayHome, "config.json"), []byte(`{"provider":{"protocol":"anthropic","base_url":"http://127.0.0.1:9","api_key_env":"RELAY_HOME_KEY","model":"claude-home"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(relayHome, "AGENTS.md"), []byte("RELAY_HOME_AGENTS"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(explicitHome, ".relay", "config.json"), []byte(`{"provider":{"protocol":"openai_chat","base_url":"http://127.0.0.1:8","api_key_env":"EXPLICIT_KEY","model":"gpt-explicit"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(explicitHome, ".relay", "AGENTS.md"), []byte("EXPLICIT_AGENTS"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("RELAY_HOME", relayHome)
	if got := compiler.RelayHome(""); got != filepath.Clean(relayHome) {
		t.Fatalf("RelayHome(\"\") = %q, want %q", got, filepath.Clean(relayHome))
	}
	if got := compiler.RelayHome(explicitHome); got != filepath.Join(explicitHome, ".relay") {
		t.Fatalf("RelayHome(explicitHome) = %q, want %q", got, filepath.Join(explicitHome, ".relay"))
	}

	prov, err := compiler.DetectProvider("", "")
	if err != nil {
		t.Fatalf("DetectProvider with RELAY_HOME failed: %v", err)
	}
	if prov.Protocol != "anthropic" || prov.Model != "claude-home" || prov.APIKeyEnv != "RELAY_HOME_KEY" {
		t.Fatalf("unexpected provider from RELAY_HOME: %+v", prov)
	}
	ctxFiles, skillDirs := compiler.DiscoverContextAndSkills(workDir, "")
	wantAgents := filepath.Join(relayHome, "AGENTS.md")
	wantSkills := filepath.Join(relayHome, "skills")
	if len(ctxFiles) != 1 || ctxFiles[0] != wantAgents {
		t.Fatalf("DiscoverContextAndSkills ctxFiles = %v, want [%q]", ctxFiles, wantAgents)
	}
	if len(skillDirs) != 1 || skillDirs[0] != wantSkills {
		t.Fatalf("DiscoverContextAndSkills skillDirs = %v, want [%q]", skillDirs, wantSkills)
	}

	// Explicit homeDir takes precedence over RELAY_HOME.
	provExp, err := compiler.DetectProvider("", explicitHome)
	if err != nil {
		t.Fatalf("DetectProvider with explicitHome failed: %v", err)
	}
	if provExp.Protocol != "openai_chat" || provExp.Model != "gpt-explicit" || provExp.APIKeyEnv != "EXPLICIT_KEY" {
		t.Fatalf("unexpected provider from explicitHome: %+v", provExp)
	}
	ctxExp, skillsExp := compiler.DiscoverContextAndSkills(workDir, explicitHome)
	wantExpAgents := filepath.Join(explicitHome, ".relay", "AGENTS.md")
	wantExpSkills := filepath.Join(explicitHome, ".relay", "skills")
	if len(ctxExp) != 1 || ctxExp[0] != wantExpAgents {
		t.Fatalf("DiscoverContextAndSkills(explicit) ctxFiles = %v, want [%q]", ctxExp, wantExpAgents)
	}
	if len(skillsExp) != 1 || skillsExp[0] != wantExpSkills {
		t.Fatalf("DiscoverContextAndSkills(explicit) skillDirs = %v, want [%q]", skillsExp, wantExpSkills)
	}

	// Empty RELAY_HOME falls back to os.UserHomeDir()/.relay.
	t.Setenv("RELAY_HOME", "")
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if got := compiler.RelayHome(""); got != filepath.Join(home, ".relay") {
			t.Fatalf("RelayHome fallback = %q, want %q", got, filepath.Join(home, ".relay"))
		}
	}
}
