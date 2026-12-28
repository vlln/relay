package compiler

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// defaultSystemPromptTemplate is Relay's built-in zero-config system prompt for
// the minimalist 4-tool preset (read, bash, edit, write). It is fully self-contained:
// no external agent installation is probed on PATH, and no third-party identity or
// documentation paths are embedded. Only {{DATE}} and {{CWD}} are substituted.
const defaultSystemPromptTemplate = `You are an expert coding assistant operating inside relay, a coding agent harness. You help users by reading files, executing commands, editing code, and writing new files.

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
- Show file paths clearly when working with files

Current date: {{DATE}}
Current working directory: {{CWD}}`

// DiscoverSystemPrompt locates a user-provided base system prompt override file
// in precedence order:
//  1. <workDir>/.relay/SYSTEM.md (project-local override)
//  2. <RelayHome>/SYSTEM.md (user-global override, default ~/.relay/SYSTEM.md)
//
// Returns the path of the first existing file, or "" if none is present.
func DiscoverSystemPrompt(workDir, homeDir string) string {
	if strings.TrimSpace(workDir) == "" {
		workDir = "."
	}
	absWork, err := filepath.Abs(workDir)
	if err != nil {
		absWork = workDir
	}
	candidates := []string{filepath.Join(absWork, ".relay", "SYSTEM.md")}
	if rh := RelayHome(homeDir); rh != "" {
		candidates = append(candidates, filepath.Join(rh, "SYSTEM.md"))
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return filepath.Clean(p)
		}
	}
	return ""
}

// ResolveSystemPrompt resolves the base system prompt (00-system.md) in order:
//  1. explicit override (file path or inline text)
//  2. <workDir>/.relay/SYSTEM.md
//  3. <RelayHome>/SYSTEM.md
//  4. built-in defaultSystemPromptTemplate
//
// Returns the rendered prompt text (with {{DATE}} and {{CWD}} expanded if present)
// and a non-empty source label when a custom override is active ("" for built-in default).
func ResolveSystemPrompt(workDir, homeDir, override string) (string, string, error) {
	tmpl := defaultSystemPromptTemplate
	source := ""

	if ov := strings.TrimSpace(override); ov != "" {
		pathCand := expandLeadingTilde(ov, homeDir)
		if info, err := os.Stat(pathCand); err == nil && !info.IsDir() {
			raw, rerr := os.ReadFile(pathCand)
			if rerr != nil {
				return "", "", fmt.Errorf("read --system-prompt %s: %w", pathCand, rerr)
			}
			absPath, aerr := filepath.Abs(pathCand)
			if aerr != nil {
				absPath = filepath.Clean(pathCand)
			}
			tmpl = strings.TrimRight(string(raw), "\n")
			source = absPath
		} else if looksLikePromptFilePath(ov) {
			return "", "", fmt.Errorf("read --system-prompt %s: %w", pathCand, err)
		} else {
			tmpl = strings.TrimRight(ov, "\n")
			source = "(inline --system-prompt)"
		}
	} else if p := DiscoverSystemPrompt(workDir, homeDir); p != "" {
		raw, rerr := os.ReadFile(p)
		if rerr != nil {
			return "", "", fmt.Errorf("read system prompt %s: %w", p, rerr)
		}
		tmpl = strings.TrimRight(string(raw), "\n")
		source = p
	}

	return renderSystemPromptTemplate(tmpl, workDir), source, nil
}

func expandLeadingTilde(p, homeDir string) string {
	if !strings.HasPrefix(p, "~/") && p != "~" {
		return p
	}
	h := homeDir
	if h == "" {
		h, _ = os.UserHomeDir()
	}
	if h == "" {
		return p
	}
	if p == "~" {
		return h
	}
	return filepath.Join(h, p[2:])
}

func looksLikePromptFilePath(s string) bool {
	if strings.ContainsAny(s, "\r\n") {
		return false
	}
	return strings.HasPrefix(s, "/") ||
		strings.HasPrefix(s, "./") ||
		strings.HasPrefix(s, "../") ||
		strings.HasPrefix(s, "~/") ||
		strings.HasSuffix(strings.ToLower(s), ".md")
}

func renderSystemPromptTemplate(tmpl, workDir string) string {
	if abs, err := filepath.Abs(workDir); err == nil && abs != "" {
		workDir = abs
	}
	out := strings.ReplaceAll(tmpl, "{{DATE}}", time.Now().Format("2006-01-02"))
	out = strings.ReplaceAll(out, "{{CWD}}", filepath.ToSlash(workDir))
	return out
}

// autoSystemPrompt renders the deterministic base system prompt for the
// zero-config profile, parameterized only by date and working directory.
func autoSystemPrompt(workDir string) string {
	return renderSystemPromptTemplate(defaultSystemPromptTemplate, workDir)
}
