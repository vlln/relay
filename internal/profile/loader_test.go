package profile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMaterializeEffectiveProfileWritesSkillsRegistryAndSystemXML(t *testing.T) {
	root := t.TempDir()
	agentsRoot := filepath.Join(root, "agents")
	effectiveRoot := filepath.Join(root, "effective")
	agentDir := filepath.Join(agentsRoot, "coder")

	writeFile(t, filepath.Join(agentDir, "agent.json"), `{"name":"coder"}`)
	writeFile(t, filepath.Join(agentDir, "model.json"), `{"model":"test-model"}`)
	writeFile(t, filepath.Join(agentDir, "SYSTEM.d", "10-base.md"), "Base system.\n")
	writeFile(t, filepath.Join(agentDir, "prompts", "compaction-summary.md"), "summary prompt\n")
	writeFile(t, filepath.Join(agentDir, "skills", "my-skill", "SKILL.md"), `---
name: my-skill
description: Does <something> & useful
---
# Body
`)
	writeFile(t, filepath.Join(agentDir, "skills", "my-skill", "assets", "large.bin"), "not copied")

	effective, err := MaterializeEffectiveProfile("coder", agentsRoot, effectiveRoot)
	if err != nil {
		t.Fatalf("MaterializeEffectiveProfile: %v", err)
	}

	registry := readFile(t, filepath.Join(effective, "registry", "skills.json"))
	if strings.Contains(registry, "source") || strings.Contains(registry, "entry") {
		t.Fatalf("registry must not contain source or entry fields: %s", registry)
	}
	assertContains(t, registry, `"name": "my-skill"`)
	assertContains(t, registry, `"description": "Does \u003csomething\u003e \u0026 useful"`)
	assertContains(t, registry, `"location": "`+filepath.Join(agentDir, "skills", "my-skill", "SKILL.md")+`"`)

	system := readFile(t, filepath.Join(effective, "system.md"))
	assertContains(t, system, "Base system.")
	assertContains(t, system, "<available_skills>")
	assertContains(t, system, "<name>my-skill</name>")
	assertContains(t, system, "<description>Does &lt;something&gt; &amp; useful</description>")
	assertContains(t, system, "<location>"+filepath.Join(agentDir, "skills", "my-skill", "SKILL.md")+"</location>")

	if _, err := os.Stat(filepath.Join(effective, "skills", "my-skill", "assets", "large.bin")); !os.IsNotExist(err) {
		t.Fatalf("skill assets should not be copied into effective profile")
	}
	if prompt := readFile(t, filepath.Join(effective, "prompts", "compaction-summary.md")); prompt != "summary prompt\n" {
		t.Fatalf("prompt = %q", prompt)
	}
}

func TestMaterializeEffectiveProfileChildSkillOverridesParent(t *testing.T) {
	root := t.TempDir()
	agentsRoot := filepath.Join(root, "agents")
	effectiveRoot := filepath.Join(root, "effective")
	parentDir := filepath.Join(agentsRoot, "base")
	childDir := filepath.Join(agentsRoot, "child")

	writeFile(t, filepath.Join(parentDir, "agent.json"), `{"name":"base"}`)
	writeFile(t, filepath.Join(parentDir, "model.json"), `{"model":"parent-model"}`)
	writeFile(t, filepath.Join(parentDir, "prompts", "compaction-summary.md"), "parent prompt\n")
	writeFile(t, filepath.Join(parentDir, "skills", "shared", "SKILL.md"), `---
description: parent skill
---
`)
	writeFile(t, filepath.Join(childDir, "agent.json"), `{"name":"child","extends":"base"}`)
	writeFile(t, filepath.Join(childDir, "model.json"), `{"model":"child-model"}`)
	writeFile(t, filepath.Join(childDir, "prompts", "compaction-summary.md"), "child prompt\n")
	writeFile(t, filepath.Join(childDir, "skills", "shared", "SKILL.md"), `---
description: child skill
---
`)

	effective, err := MaterializeEffectiveProfile("child", agentsRoot, effectiveRoot)
	if err != nil {
		t.Fatalf("MaterializeEffectiveProfile: %v", err)
	}

	registry := readFile(t, filepath.Join(effective, "registry", "skills.json"))
	assertContains(t, registry, `"description": "child skill"`)
	assertContains(t, registry, `"location": "`+filepath.Join(childDir, "skills", "shared", "SKILL.md")+`"`)
	if strings.Contains(registry, "parent skill") {
		t.Fatalf("parent skill should be overridden: %s", registry)
	}
	if prompt := readFile(t, filepath.Join(effective, "prompts", "compaction-summary.md")); prompt != "child prompt\n" {
		t.Fatalf("prompt = %q", prompt)
	}
}

func TestMaterializeEffectiveProfileMergesComponentsByName(t *testing.T) {
	root := t.TempDir()
	agentsRoot := filepath.Join(root, "agents")
	effectiveRoot := filepath.Join(root, "effective")
	parentDir := filepath.Join(agentsRoot, "base")
	childDir := filepath.Join(agentsRoot, "child")

	writeFile(t, filepath.Join(parentDir, "agent.json"), `{"name":"base"}`)
	writeFile(t, filepath.Join(parentDir, "model.json"), `{"model":"parent-model"}`)
	writeFile(t, filepath.Join(parentDir, "components", "pty", "tools.json"), `{"from":"parent-pty"}`)
	writeFile(t, filepath.Join(parentDir, "components", "safety", "hooks.json"), `{"from":"parent-safety"}`)
	writeFile(t, filepath.Join(childDir, "agent.json"), `{"name":"child","extends":"base"}`)
	writeFile(t, filepath.Join(childDir, "components", "figma", "mcps.json"), `{"from":"child-figma"}`)
	writeFile(t, filepath.Join(childDir, "components", "safety", "hooks.json"), `{"from":"child-safety"}`)

	effective, err := MaterializeEffectiveProfile("child", agentsRoot, effectiveRoot)
	if err != nil {
		t.Fatalf("MaterializeEffectiveProfile: %v", err)
	}

	assertContains(t, readFile(t, filepath.Join(effective, "components", "pty", "tools.json")), "parent-pty")
	assertContains(t, readFile(t, filepath.Join(effective, "components", "figma", "mcps.json")), "child-figma")
	assertContains(t, readFile(t, filepath.Join(effective, "components", "safety", "hooks.json")), "child-safety")
	if strings.Contains(readFile(t, filepath.Join(effective, "components", "safety", "hooks.json")), "parent-safety") {
		t.Fatalf("child component should override parent component with the same name")
	}
}

func TestMaterializeEffectiveProfileBuildsSystemPromptInKernel(t *testing.T) {
	root := t.TempDir()
	agentsRoot := filepath.Join(root, "agents")
	effectiveRoot := filepath.Join(root, "effective")
	agentDir := filepath.Join(agentsRoot, "coder")

	writeFile(t, filepath.Join(agentDir, "agent.json"), `{"name":"coder"}`)
	writeFile(t, filepath.Join(agentDir, "model.json"), `{"model":"test-model"}`)
	writeFile(t, filepath.Join(agentDir, "SYSTEM.d", "20-later.md"), "Later.\n\n")
	writeFile(t, filepath.Join(agentDir, "SYSTEM.d", "10-base.md"), "Base.\n")
	writeFile(t, filepath.Join(agentDir, "SYSTEM.d", "30-empty.md"), "\n\n")
	writeFile(t, filepath.Join(agentDir, "SYSTEM.d", ".ignored.md"), "Ignored.\n")

	effective, err := MaterializeEffectiveProfile("coder", agentsRoot, effectiveRoot)
	if err != nil {
		t.Fatalf("MaterializeEffectiveProfile: %v", err)
	}

	system := readFile(t, filepath.Join(effective, "system.md"))
	if system != "Base.\n\nLater.\n" {
		t.Fatalf("system.md = %q", system)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func assertContains(t *testing.T, haystack, needle string) {
	t.Helper()
	if !strings.Contains(haystack, needle) {
		t.Fatalf("expected %q to contain %q", haystack, needle)
	}
}
