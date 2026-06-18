package profile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMaterializeEffectiveProfileResolvesDeclaredSkillsFromStore(t *testing.T) {
	root := t.TempDir()
	agentsRoot := filepath.Join(root, "agents")
	skillsRoot := filepath.Join(root, "skills")
	effectiveRoot := filepath.Join(root, "effective")
	agentDir := filepath.Join(agentsRoot, "coder")

	writeFile(t, filepath.Join(agentDir, "agent.json"), `{"name":"coder","skills":["my-skill"]}`)
	writeFile(t, filepath.Join(agentDir, "model.json"), `{"model":"test-model"}`)
	writeFile(t, filepath.Join(agentDir, "SYSTEM.d", "10-base.md"), "Base system.\n")
	writeFile(t, filepath.Join(agentDir, "prompts", "compaction-summary.md"), "summary prompt\n")
	writeFile(t, filepath.Join(skillsRoot, "my-skill", "SKILL.md"), `---
name: my-skill
description: Does <something> & useful
---
# Body
`)
	writeFile(t, filepath.Join(skillsRoot, "my-skill", "assets", "large.bin"), "not copied")

	effective, err := MaterializeEffectiveProfileFromScope("coder", ScopeSearchPath{
		Agents: SearchPath{agentsRoot},
		Skills: SearchPath{skillsRoot},
	}, effectiveRoot)
	if err != nil {
		t.Fatalf("MaterializeEffectiveProfileFromScope: %v", err)
	}

	registry := readFile(t, filepath.Join(effective, "registry", "skills.json"))
	if strings.Contains(registry, "source") || strings.Contains(registry, "entry") {
		t.Fatalf("registry must not contain source or entry fields: %s", registry)
	}
	assertContains(t, registry, `"name": "my-skill"`)
	assertContains(t, registry, `"description": "Does \u003csomething\u003e \u0026 useful"`)
	assertContains(t, registry, `"location": "`+filepath.Join(skillsRoot, "my-skill", "SKILL.md")+`"`)

	system := readFile(t, filepath.Join(effective, "system.md"))
	assertContains(t, system, "Base system.")
	assertContains(t, system, "<available_skills>")
	assertContains(t, system, "<name>my-skill</name>")
	assertContains(t, system, "<description>Does &lt;something&gt; &amp; useful</description>")
	assertContains(t, system, "<location>"+filepath.Join(skillsRoot, "my-skill", "SKILL.md")+"</location>")

	if _, err := os.Stat(filepath.Join(effective, "skills", "my-skill", "assets", "large.bin")); !os.IsNotExist(err) {
		t.Fatalf("skill assets should not be copied into effective profile")
	}
	if prompt := readFile(t, filepath.Join(effective, "prompts", "compaction-summary.md")); prompt != "summary prompt\n" {
		t.Fatalf("prompt = %q", prompt)
	}
}

func TestMaterializeEffectiveProfileIgnoresUnknownSkillFrontmatterYAML(t *testing.T) {
	root := t.TempDir()
	agentsRoot := filepath.Join(root, "agents")
	skillsRoot := filepath.Join(root, "skills")
	effectiveRoot := filepath.Join(root, "effective")
	agentDir := filepath.Join(agentsRoot, "coder")

	writeFile(t, filepath.Join(agentDir, "agent.json"), `{"name":"coder","skills":["bio-reproducer"]}`)
	writeFile(t, filepath.Join(agentDir, "model.json"), `{"model":"test-model"}`)
	writeFile(t, filepath.Join(agentDir, "SYSTEM.d", "10-base.md"), "Base system.\n")
	writeFile(t, filepath.Join(skillsRoot, "bio-reproducer", "SKILL.md"), `---
name: bio-reproducer
description: Reproduce bioinformatics papers.
compatibility: Requires Bash and Python 3.
metadata:
  skit:
    version: 0.4.2
    requires:
      bins:
        - bash
        - python3
    keywords:
      - reproducibility
---
# Bio-Reproducer
`)

	effective, err := MaterializeEffectiveProfileFromScope("coder", ScopeSearchPath{
		Agents: SearchPath{agentsRoot},
		Skills: SearchPath{skillsRoot},
	}, effectiveRoot)
	if err != nil {
		t.Fatalf("MaterializeEffectiveProfileFromScope: %v", err)
	}

	registry := readFile(t, filepath.Join(effective, "registry", "skills.json"))
	assertContains(t, registry, `"name": "bio-reproducer"`)
	assertContains(t, registry, `"description": "Reproduce bioinformatics papers."`)
}

func TestMaterializeEffectiveProfileChildSkillReferenceOverridesParent(t *testing.T) {
	root := t.TempDir()
	agentsRoot := filepath.Join(root, "agents")
	skillsRoot := filepath.Join(root, "skills")
	effectiveRoot := filepath.Join(root, "effective")
	parentDir := filepath.Join(agentsRoot, "base")
	childDir := filepath.Join(agentsRoot, "child")

	writeFile(t, filepath.Join(parentDir, "agent.json"), `{"name":"base","skills":[{"name":"shared","path":"`+filepath.ToSlash(filepath.Join(skillsRoot, "parent-shared"))+`"}]}`)
	writeFile(t, filepath.Join(parentDir, "model.json"), `{"model":"parent-model"}`)
	writeFile(t, filepath.Join(parentDir, "prompts", "compaction-summary.md"), "parent prompt\n")
	writeFile(t, filepath.Join(skillsRoot, "parent-shared", "SKILL.md"), `---
name: shared
description: parent skill
---
`)
	writeFile(t, filepath.Join(childDir, "agent.json"), `{"name":"child","extends":"base","skills":[{"name":"shared","path":"./child-shared"}]}`)
	writeFile(t, filepath.Join(childDir, "model.json"), `{"model":"child-model"}`)
	writeFile(t, filepath.Join(childDir, "prompts", "compaction-summary.md"), "child prompt\n")
	writeFile(t, filepath.Join(childDir, "child-shared", "SKILL.md"), `---
name: shared
description: child skill
---
`)

	effective, err := MaterializeEffectiveProfileFromScope("child", ScopeSearchPath{
		Agents: SearchPath{agentsRoot},
		Skills: SearchPath{skillsRoot},
	}, effectiveRoot)
	if err != nil {
		t.Fatalf("MaterializeEffectiveProfileFromScope: %v", err)
	}

	registry := readFile(t, filepath.Join(effective, "registry", "skills.json"))
	assertContains(t, registry, `"description": "child skill"`)
	assertContains(t, registry, `"location": "`+filepath.Join(childDir, "child-shared", "SKILL.md")+`"`)
	if strings.Contains(registry, "parent skill") {
		t.Fatalf("parent skill should be overridden: %s", registry)
	}
	if prompt := readFile(t, filepath.Join(effective, "prompts", "compaction-summary.md")); prompt != "child prompt\n" {
		t.Fatalf("prompt = %q", prompt)
	}
}

func TestMaterializeEffectiveProfileSkillStorePrecedenceAndPreload(t *testing.T) {
	root := t.TempDir()
	projectAgents := filepath.Join(root, "project", ".relay", "agents")
	projectSkills := filepath.Join(root, "project", ".relay", "skills")
	userSkills := filepath.Join(root, "home", ".relay", "skills")
	effectiveRoot := filepath.Join(root, "effective")
	agentDir := filepath.Join(projectAgents, "coder")

	writeFile(t, filepath.Join(agentDir, "agent.json"), `{"name":"coder","skills":[{"name":"shared","preload":true}]}`)
	writeFile(t, filepath.Join(agentDir, "model.json"), `{"model":"test-model"}`)
	writeFile(t, filepath.Join(userSkills, "shared", "SKILL.md"), `---
name: shared
description: user skill
---
# User Skill
`)
	writeFile(t, filepath.Join(projectSkills, "shared", "SKILL.md"), `---
name: shared
description: project skill
---
# Project Skill
Use project conventions.
`)

	effective, err := MaterializeEffectiveProfileFromScope("coder", ScopeSearchPath{
		Agents: SearchPath{projectAgents},
		Skills: SearchPath{projectSkills, userSkills},
	}, effectiveRoot)
	if err != nil {
		t.Fatalf("MaterializeEffectiveProfileFromScope: %v", err)
	}

	registry := readFile(t, filepath.Join(effective, "registry", "skills.json"))
	assertContains(t, registry, `"description": "project skill"`)
	if strings.Contains(registry, "user skill") {
		t.Fatalf("user skill should be shadowed by project skill: %s", registry)
	}

	system := readFile(t, filepath.Join(effective, "system.md"))
	assertContains(t, system, "<available_skills>")
	assertContains(t, system, "<preloaded_skill>")
	assertContains(t, system, "# Project Skill")
	if strings.Contains(system, "# User Skill") {
		t.Fatalf("user skill should not be preloaded: %s", system)
	}
}

func TestMaterializeEffectiveProfileParsesMarkdownSkillReferences(t *testing.T) {
	root := t.TempDir()
	agentsRoot := filepath.Join(root, "agents")
	skillsRoot := filepath.Join(root, "skills")
	effectiveRoot := filepath.Join(root, "effective")

	writeFile(t, filepath.Join(agentsRoot, "coder.md"), `---
name: coder
model: test-model
skills:
  - code-review
  - name: deploy-runbook
    preload: true
---
System body.
`)
	writeFile(t, filepath.Join(skillsRoot, "code-review", "SKILL.md"), `---
name: code-review
description: Review code
---
# Code Review
`)
	writeFile(t, filepath.Join(skillsRoot, "deploy-runbook", "SKILL.md"), `---
name: deploy-runbook
description: Deploy safely
---
# Deploy Runbook
`)

	effective, err := MaterializeEffectiveProfileFromScope("coder", ScopeSearchPath{
		Agents: SearchPath{agentsRoot},
		Skills: SearchPath{skillsRoot},
	}, effectiveRoot)
	if err != nil {
		t.Fatalf("MaterializeEffectiveProfileFromScope: %v", err)
	}

	registry := readFile(t, filepath.Join(effective, "registry", "skills.json"))
	assertContains(t, registry, `"name": "code-review"`)
	assertContains(t, registry, `"name": "deploy-runbook"`)

	system := readFile(t, filepath.Join(effective, "system.md"))
	assertContains(t, system, "System body.")
	assertContains(t, system, "<preloaded_skill>")
	assertContains(t, system, "# Deploy Runbook")
}

func TestMaterializeEffectiveProfileCompilesComponentsByKind(t *testing.T) {
	root := t.TempDir()
	agentsRoot := filepath.Join(root, "agents")
	effectiveRoot := filepath.Join(root, "effective")
	parentDir := filepath.Join(agentsRoot, "base")
	childDir := filepath.Join(agentsRoot, "child")

	writeFile(t, filepath.Join(parentDir, "agent.json"), `{"name":"base"}`)
	writeFile(t, filepath.Join(parentDir, "model.json"), `{"model":"parent-model"}`)
	writeFile(t, filepath.Join(parentDir, "components", "pty", "tools.json"), `{
  "toolRuntimes": {
    "pty": {
      "type": "resident-jsonl",
      "command": "./bin/pty",
      "cwd": "./work",
      "tools": {
        "pty_exec": {"description": "Run command", "parameters": {"type": "object"}}
      }
    }
  }
}`)
	writeFile(t, filepath.Join(parentDir, "components", "safety", "hooks.json"), `{
  "hooks": {
    "SessionStart": {
      "parentGuard": {"command": "./parent-guard"}
    }
  }
}`)
	writeFile(t, filepath.Join(childDir, "agent.json"), `{"name":"child","extends":"base"}`)
	writeFile(t, filepath.Join(childDir, "components", "figma", "mcps.json"), `{
  "mcpServers": {
    "figma": {"type": "stdio", "command": "npx", "args": ["figma"], "cwd": "./mcp"}
  }
}`)
	writeFile(t, filepath.Join(childDir, "components", "safety", "hooks.json"), `{
  "hooks": {
    "SessionStart": {
      "childGuard": {"command": "./child-guard", "cwd": "."}
    }
  }
}`)

	effective, err := MaterializeEffectiveProfile("child", agentsRoot, effectiveRoot)
	if err != nil {
		t.Fatalf("MaterializeEffectiveProfile: %v", err)
	}

	tools := readFile(t, filepath.Join(effective, "tools.json"))
	assertContains(t, tools, `"pty"`)
	assertContains(t, tools, `"component": "pty"`)
	assertContains(t, tools, filepath.Join(parentDir, "components", "pty", "bin", "pty"))
	assertContains(t, tools, filepath.Join(parentDir, "components", "pty", "work"))

	hooks := readFile(t, filepath.Join(effective, "hooks.json"))
	assertContains(t, hooks, `"childGuard"`)
	assertContains(t, hooks, `"component": "safety"`)
	assertContains(t, hooks, filepath.Join(childDir, "components", "safety", "child-guard"))
	if strings.Contains(hooks, "parentGuard") {
		t.Fatalf("child component should override parent component with the same name: %s", hooks)
	}

	mcps := readFile(t, filepath.Join(effective, "mcps.json"))
	assertContains(t, mcps, `"figma"`)
	assertContains(t, mcps, `"command": "npx"`)
	assertContains(t, mcps, filepath.Join(childDir, "components", "figma", "mcp"))

	manifest := readFile(t, filepath.Join(effective, "components.json"))
	assertContains(t, manifest, `"name": "pty"`)
	assertContains(t, manifest, `"name": "figma"`)
	assertContains(t, manifest, `"name": "safety"`)
	if _, err := os.Stat(filepath.Join(effective, "components")); !os.IsNotExist(err) {
		t.Fatalf("effective profile should not copy components directory")
	}
}

func TestMaterializeEffectiveProfileRejectsDuplicateComponentDeclarations(t *testing.T) {
	root := t.TempDir()
	agentsRoot := filepath.Join(root, "agents")
	effectiveRoot := filepath.Join(root, "effective")
	agentDir := filepath.Join(agentsRoot, "coder")

	writeFile(t, filepath.Join(agentDir, "agent.json"), `{"name":"coder"}`)
	writeFile(t, filepath.Join(agentDir, "model.json"), `{"model":"test-model"}`)
	writeFile(t, filepath.Join(agentDir, "components", "one", "tools.json"), `{
  "toolRuntimes": {
    "shared": {
      "type": "resident-jsonl",
      "command": "tool-one",
      "tools": {"one": {"parameters": {"type": "object"}}}
    }
  }
}`)
	writeFile(t, filepath.Join(agentDir, "components", "two", "tools.json"), `{
  "toolRuntimes": {
    "shared": {
      "type": "resident-jsonl",
      "command": "tool-two",
      "tools": {"two": {"parameters": {"type": "object"}}}
    }
  }
}`)

	_, err := MaterializeEffectiveProfile("coder", agentsRoot, effectiveRoot)
	if err == nil {
		t.Fatalf("MaterializeEffectiveProfile unexpectedly succeeded")
	}
	assertContains(t, err.Error(), `duplicate tool runtime "shared"`)
}

func TestMaterializeEffectiveProfileRejectsDuplicateMCPServers(t *testing.T) {
	root := t.TempDir()
	agentsRoot := filepath.Join(root, "agents")
	effectiveRoot := filepath.Join(root, "effective")
	agentDir := filepath.Join(agentsRoot, "coder")

	writeFile(t, filepath.Join(agentDir, "agent.json"), `{"name":"coder"}`)
	writeFile(t, filepath.Join(agentDir, "model.json"), `{"model":"test-model"}`)
	writeFile(t, filepath.Join(agentDir, "components", "one", "mcps.json"), `{
  "mcpServers": {"figma": {"type": "stdio", "command": "one"}}
}`)
	writeFile(t, filepath.Join(agentDir, "components", "two", "mcps.json"), `{
  "mcpServers": {"figma": {"type": "stdio", "command": "two"}}
}`)

	_, err := MaterializeEffectiveProfile("coder", agentsRoot, effectiveRoot)
	if err == nil {
		t.Fatalf("MaterializeEffectiveProfile unexpectedly succeeded")
	}
	assertContains(t, err.Error(), `duplicate MCP server "figma"`)
}

func TestMaterializeEffectiveProfilePreservesHTTPMCPServerDeclaration(t *testing.T) {
	root := t.TempDir()
	agentsRoot := filepath.Join(root, "agents")
	effectiveRoot := filepath.Join(root, "effective")
	agentDir := filepath.Join(agentsRoot, "coder")

	writeFile(t, filepath.Join(agentDir, "agent.json"), `{"name":"coder"}`)
	writeFile(t, filepath.Join(agentDir, "model.json"), `{"model":"test-model"}`)
	writeFile(t, filepath.Join(agentDir, "components", "remote", "mcps.json"), `{
  "mcpServers": {
    "remote": {
      "type": "http",
      "url": " https://mcp.example.com/mcp ",
      "headers": {"Authorization": "Bearer token"}
    }
  }
}`)

	effective, err := MaterializeEffectiveProfile("coder", agentsRoot, effectiveRoot)
	if err != nil {
		t.Fatalf("MaterializeEffectiveProfile: %v", err)
	}

	mcps := readFile(t, filepath.Join(effective, "mcps.json"))
	assertContains(t, mcps, `"type": "http"`)
	assertContains(t, mcps, `"url": "https://mcp.example.com/mcp"`)
	assertContains(t, mcps, `"Authorization": "Bearer token"`)
	assertContains(t, mcps, `"component": "remote"`)
}

func TestMaterializeEffectiveProfileValidatesHookMatcherToolNames(t *testing.T) {
	root := t.TempDir()
	agentsRoot := filepath.Join(root, "agents")
	effectiveRoot := filepath.Join(root, "effective")
	agentDir := filepath.Join(agentsRoot, "coder")

	writeFile(t, filepath.Join(agentDir, "agent.json"), `{"name":"coder"}`)
	writeFile(t, filepath.Join(agentDir, "model.json"), `{"model":"test-model"}`)
	writeFile(t, filepath.Join(agentDir, "components", "tools", "tools.json"), `{
  "toolRuntimes": {
    "shell": {
      "type": "resident-jsonl",
      "command": "tool-runtime",
      "tools": {
        "bash": {"parameters": {"type": "object"}}
      }
    }
  }
}`)
	writeFile(t, filepath.Join(agentDir, "components", "safety", "hooks.json"), `{
  "hooks": {
    "PreToolUse": {
      "guard": {
        "command": "guard",
        "matcher": "bash"
      }
    }
  }
}`)

	effective, err := MaterializeEffectiveProfile("coder", agentsRoot, effectiveRoot)
	if err != nil {
		t.Fatalf("MaterializeEffectiveProfile: %v", err)
	}
	hooks := readFile(t, filepath.Join(effective, "hooks.json"))
	assertContains(t, hooks, `"matcher": "bash"`)
}

func TestMaterializeEffectiveProfileRejectsUnknownHookMatcherTool(t *testing.T) {
	root := t.TempDir()
	agentsRoot := filepath.Join(root, "agents")
	effectiveRoot := filepath.Join(root, "effective")
	agentDir := filepath.Join(agentsRoot, "coder")

	writeFile(t, filepath.Join(agentDir, "agent.json"), `{"name":"coder"}`)
	writeFile(t, filepath.Join(agentDir, "model.json"), `{"model":"test-model"}`)
	writeFile(t, filepath.Join(agentDir, "components", "tools", "tools.json"), `{
  "toolRuntimes": {
    "shell": {
      "type": "resident-jsonl",
      "command": "tool-runtime",
      "tools": {
        "bash": {"parameters": {"type": "object"}}
      }
    }
  }
}`)
	writeFile(t, filepath.Join(agentDir, "components", "safety", "hooks.json"), `{
  "hooks": {
    "PreToolUse": {
      "guard": {
        "command": "guard",
        "matcher": "write"
      }
    }
  }
}`)

	_, err := MaterializeEffectiveProfile("coder", agentsRoot, effectiveRoot)
	if err == nil {
		t.Fatalf("MaterializeEffectiveProfile unexpectedly succeeded")
	}
	assertContains(t, err.Error(), `matcher references unknown tool "write"`)
}

func TestMaterializeEffectiveProfileAllowsMCPHookMatcherWhenServerExists(t *testing.T) {
	root := t.TempDir()
	agentsRoot := filepath.Join(root, "agents")
	effectiveRoot := filepath.Join(root, "effective")
	agentDir := filepath.Join(agentsRoot, "coder")

	writeFile(t, filepath.Join(agentDir, "agent.json"), `{"name":"coder"}`)
	writeFile(t, filepath.Join(agentDir, "model.json"), `{"model":"test-model"}`)
	writeFile(t, filepath.Join(agentDir, "components", "figma", "mcps.json"), `{
  "mcpServers": {
    "figma": {"type": "stdio", "command": "figma-mcp"}
  }
}`)
	writeFile(t, filepath.Join(agentDir, "components", "safety", "hooks.json"), `{
  "hooks": {
    "PreToolUse": {
      "guard": {
        "command": "guard",
        "matcher": "mcp__figma__inspect"
      }
    }
  }
}`)

	effective, err := MaterializeEffectiveProfile("coder", agentsRoot, effectiveRoot)
	if err != nil {
		t.Fatalf("MaterializeEffectiveProfile: %v", err)
	}
	hooks := readFile(t, filepath.Join(effective, "hooks.json"))
	assertContains(t, hooks, `"matcher": "mcp__figma__inspect"`)
}

func TestMaterializeEffectiveProfileRejectsMCPHookMatcherUnknownServer(t *testing.T) {
	root := t.TempDir()
	agentsRoot := filepath.Join(root, "agents")
	effectiveRoot := filepath.Join(root, "effective")
	agentDir := filepath.Join(agentsRoot, "coder")

	writeFile(t, filepath.Join(agentDir, "agent.json"), `{"name":"coder"}`)
	writeFile(t, filepath.Join(agentDir, "model.json"), `{"model":"test-model"}`)
	writeFile(t, filepath.Join(agentDir, "components", "safety", "hooks.json"), `{
  "hooks": {
    "PreToolUse": {
      "guard": {
        "command": "guard",
        "matcher": "mcp__figma__inspect"
      }
    }
  }
}`)

	_, err := MaterializeEffectiveProfile("coder", agentsRoot, effectiveRoot)
	if err == nil {
		t.Fatalf("MaterializeEffectiveProfile unexpectedly succeeded")
	}
	assertContains(t, err.Error(), `matcher references unknown MCP server "figma"`)
}

func TestMaterializeEffectiveProfileRejectsUnsupportedHookSlot(t *testing.T) {
	root := t.TempDir()
	agentsRoot := filepath.Join(root, "agents")
	effectiveRoot := filepath.Join(root, "effective")
	agentDir := filepath.Join(agentsRoot, "coder")

	writeFile(t, filepath.Join(agentDir, "agent.json"), `{"name":"coder"}`)
	writeFile(t, filepath.Join(agentDir, "model.json"), `{"model":"test-model"}`)
	writeFile(t, filepath.Join(agentDir, "components", "unsupported", "hooks.json"), `{
  "hooks": {
    "pre_provider": {
      "unsupported": {"command": "unsupported-hook"}
    }
  }
}`)

	_, err := MaterializeEffectiveProfile("coder", agentsRoot, effectiveRoot)
	if err == nil {
		t.Fatalf("MaterializeEffectiveProfile unexpectedly succeeded")
	}
	assertContains(t, err.Error(), `hooks.pre_provider is not a supported hook slot`)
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

func TestDefaultSearchPathUsesNearestProjectScope(t *testing.T) {
	root := t.TempDir()
	outerProjectAgents := filepath.Join(root, ".relay", "agents")
	innerProjectAgents := filepath.Join(root, "work", ".relay", "agents")
	userAgents := filepath.Join(root, "home", ".relay", "agents")
	cwd := filepath.Join(root, "work", "src")

	for _, dir := range []string{outerProjectAgents, innerProjectAgents, userAgents, cwd} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	searchPath := DefaultSearchPath(cwd, filepath.Join(root, "home", ".relay"))
	if len(searchPath) < 2 {
		t.Fatalf("searchPath = %#v", searchPath)
	}
	if searchPath[0] != innerProjectAgents {
		t.Fatalf("project scope = %q, want nearest %q; full path %#v", searchPath[0], innerProjectAgents, searchPath)
	}
	if strings.Contains(strings.Join(searchPath, string(os.PathListSeparator)), outerProjectAgents) {
		t.Fatalf("search path should not include outer project scope when nearest exists: %#v", searchPath)
	}
	if searchPath[1] != userAgents {
		t.Fatalf("user scope = %q, want %q; full path %#v", searchPath[1], userAgents, searchPath)
	}
}

func TestMaterializeEffectiveProfileSearchPathPrecedenceAndCrossLayerExtends(t *testing.T) {
	root := t.TempDir()
	projectAgents := filepath.Join(root, "project", ".relay", "agents")
	userAgents := filepath.Join(root, "home", ".relay", "agents")
	effectiveRoot := filepath.Join(root, "effective")

	writeFile(t, filepath.Join(userAgents, "base", "agent.json"), `{"name":"base"}`)
	writeFile(t, filepath.Join(userAgents, "base", "model.json"), `{"model":"user-base-model"}`)
	writeFile(t, filepath.Join(userAgents, "base", "SYSTEM.d", "10-base.md"), "User base.\n")

	writeFile(t, filepath.Join(userAgents, "coder", "agent.json"), `{"name":"coder"}`)
	writeFile(t, filepath.Join(userAgents, "coder", "model.json"), `{"model":"user-coder-model"}`)
	writeFile(t, filepath.Join(userAgents, "coder", "SYSTEM.d", "10-user.md"), "User coder.\n")

	writeFile(t, filepath.Join(projectAgents, "coder", "agent.json"), `{"name":"coder","extends":"base"}`)
	writeFile(t, filepath.Join(projectAgents, "coder", "SYSTEM.d", "20-project.md"), "Project coder.\n")

	effective, err := MaterializeEffectiveProfileFromSearchPath("coder", SearchPath{projectAgents, userAgents}, effectiveRoot)
	if err != nil {
		t.Fatalf("MaterializeEffectiveProfileFromSearchPath: %v", err)
	}

	system := readFile(t, filepath.Join(effective, "system.md"))
	if system != "User base.\n\nProject coder.\n" {
		t.Fatalf("system.md = %q", system)
	}
	model := readFile(t, filepath.Join(effective, "model.json"))
	assertContains(t, model, "user-base-model")
}

func TestMaterializeEffectiveProfileIgnoresUnknownMetadataFields(t *testing.T) {
	root := t.TempDir()
	agentsRoot := filepath.Join(root, "agents")
	effectiveRoot := filepath.Join(root, "effective")
	agentDir := filepath.Join(agentsRoot, "coder")

	writeFile(t, filepath.Join(agentDir, "agent.json"), `{"name":"coder","unknown":{"nested":true}}`)
	writeFile(t, filepath.Join(agentDir, "model.json"), `{"model":"test-model"}`)

	effective, err := MaterializeEffectiveProfile("coder", agentsRoot, effectiveRoot)
	if err != nil {
		t.Fatalf("MaterializeEffectiveProfile: %v", err)
	}

	metadata := readFile(t, filepath.Join(effective, "agent.json"))
	assertContains(t, metadata, `"name": "coder"`)
	if strings.Contains(metadata, "unknown") {
		t.Fatalf("unknown metadata should not be materialized: %s", metadata)
	}
}

func TestMaterializeEffectiveProfileRejectsInvalidKnownMetadataField(t *testing.T) {
	root := t.TempDir()
	agentsRoot := filepath.Join(root, "agents")
	effectiveRoot := filepath.Join(root, "effective")
	agentDir := filepath.Join(agentsRoot, "coder")

	writeFile(t, filepath.Join(agentDir, "agent.json"), `{"name":["coder"]}`)
	writeFile(t, filepath.Join(agentDir, "model.json"), `{"model":"test-model"}`)

	_, err := MaterializeEffectiveProfile("coder", agentsRoot, effectiveRoot)
	if err == nil {
		t.Fatalf("MaterializeEffectiveProfile unexpectedly succeeded")
	}
	assertContains(t, err.Error(), `agent metadata field "name" must be a string`)
}

func TestMaterializeEffectiveProfileDoesNotTreatAgentJSONModelAsModelConfig(t *testing.T) {
	root := t.TempDir()
	agentsRoot := filepath.Join(root, "agents")
	effectiveRoot := filepath.Join(root, "effective")
	agentDir := filepath.Join(agentsRoot, "coder")

	writeFile(t, filepath.Join(agentDir, "agent.json"), `{"name":"coder","model":"ignored-model"}`)

	_, err := MaterializeEffectiveProfile("coder", agentsRoot, effectiveRoot)
	if err == nil {
		t.Fatalf("MaterializeEffectiveProfile unexpectedly succeeded")
	}
	assertContains(t, err.Error(), "effective profile is missing required model.json")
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
