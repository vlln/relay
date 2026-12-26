package compiler

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// piSystemPromptTemplate is pi 0.73.1's verbatim buildSystemPrompt output for the
// default 4 tools (read, bash, edit, write), matching examples/profiles/pi/system.md
// and toolschema.Pi(). Only pi's own dynamic fields (DATE, CWD, PI_*_PATH) are
// substituted at compile time; no custom tool names are hardcoded here.
const piSystemPromptTemplate = `You are an expert coding assistant operating inside pi, a coding agent harness. You help users by reading files, executing commands, editing code, and writing new files.

Available tools:
- read: Read file contents
- bash: Execute bash commands (ls, grep, find, etc.)
- edit: Make precise file edits with exact text replacement, including multiple disjoint edits in one call
- write: Create or overwrite files

In addition to the tools above, you may have access to other custom tools depending on the project.

Guidelines:
- Use bash for file operations like ls, rg, find
- Use read to examine files instead of cat or sed.
- Use edit for precise changes (edits[].oldText must match exactly)
- When changing multiple separate locations in one file, use one edit call with multiple entries in edits[] instead of multiple edit calls
- Each edits[].oldText is matched against the original file, not after earlier edits are applied. Do not emit overlapping or nested edits. Merge nearby changes into one edit.
- Keep edits[].oldText as small as possible while still being unique in the file. Do not pad with large unchanged regions.
- Use write only for new files or complete rewrites.
- Be concise in your responses
- Show file paths clearly when working with files`

const piSystemPromptDocs = `Pi documentation (read only when the user asks about pi itself, its SDK, extensions, themes, skills, or TUI):
- Main documentation: {{PI_README_PATH}}
- Additional docs: {{PI_DOCS_PATH}}
- Examples: {{PI_EXAMPLES_PATH}} (extensions, custom tools, SDK)
- When asked about: extensions (docs/extensions.md, examples/extensions/), themes (docs/themes.md), skills (docs/skills.md), prompt templates (docs/prompt-templates.md), TUI components (docs/tui.md), keybindings (docs/keybindings.md), SDK integrations (docs/sdk.md), custom providers (docs/custom-provider.md), adding models (docs/models.md), pi packages (docs/packages.md)
- When working on pi topics, read the docs and examples, and follow .md cross-references before implementing
- Always read pi .md files completely and follow links to related docs (e.g., tui.md for TUI API details)`

const piSystemPromptFooter = `Current date: {{DATE}}
Current working directory: {{CWD}}`

// autoSystemPrompt renders pi's default system prompt for the zero-config profile.
// When a local pi-coding-agent installation is discoverable via PATH, its README,
// docs/ and examples/ paths are injected; otherwise the Pi documentation block is
// omitted so no unresolved placeholders or bogus paths reach the model. Date and
// CWD footer lines are always included regardless of pi availability.
func autoSystemPrompt(workDir string) string {
	if abs, err := filepath.Abs(workDir); err == nil && abs != "" {
		workDir = abs
	}
	piDir, foundPi := findPiPackageDir()
	parts := []string{piSystemPromptTemplate}
	if foundPi {
		parts = append(parts, piSystemPromptDocs)
	}
	out := strings.Join(parts, "\n\n") + "\n" + piSystemPromptFooter
	if foundPi {
		out = strings.Replace(out, "{{PI_README_PATH}}", filepath.Join(piDir, "README.md"), 1)
		out = strings.Replace(out, "{{PI_DOCS_PATH}}", filepath.Join(piDir, "docs"), 1)
		out = strings.Replace(out, "{{PI_EXAMPLES_PATH}}", filepath.Join(piDir, "examples"), 1)
	}
	out = strings.Replace(out, "{{DATE}}", time.Now().Format("2006-01-02"), 1)
	out = strings.Replace(out, "{{CWD}}", filepath.ToSlash(workDir), 1)
	return out
}

// findPiPackageDir locates a local pi-coding-agent package root by following the
// `pi` executable symlink (e.g. .../node_modules/@mariozechner/pi-coding-agent/dist/cli.js)
// and walking up to the directory that holds package.json, README.md and docs/.
func findPiPackageDir() (string, bool) {
	piBin, err := exec.LookPath("pi")
	if err != nil || piBin == "" {
		return "", false
	}
	if resolved, rerr := filepath.EvalSymlinks(piBin); rerr == nil {
		piBin = resolved
	} else if abs, aerr := filepath.Abs(piBin); aerr == nil {
		piBin = abs
	}
	dir := filepath.Dir(piBin)
	for i := 0; i < 12; i++ {
		if isPiPackageDir(dir) {
			return dir, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", false
}

func isPiPackageDir(dir string) bool {
	pkgJSON, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return false
	}
	var meta struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(pkgJSON, &meta) != nil || !strings.Contains(meta.Name, "pi-coding-agent") {
		return false
	}
	for _, sub := range []string{"README.md", "docs", "examples"} {
		if _, err := os.Stat(filepath.Join(dir, sub)); err != nil {
			return false
		}
	}
	return true
}
