package compiler

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// SkillInfo describes a discovered skill directory containing SKILL.md.
type SkillInfo struct {
	Name        string
	Description string
	Path        string
}

// ListAvailableSkills returns all valid skills discovered across global and
// project skill directories, sorted by name. Project skills override global
// skills of the same name.
func ListAvailableSkills(workDir, homeDir string) []SkillInfo {
	_, dirs := DiscoverContextAndSkills(workDir, homeDir)
	byName := make(map[string]SkillInfo)
	// dirs is ordered lowest-to-highest priority (global -> project),
	// so later entries overwrite earlier ones.
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if !isSkillDirEntry(dir, ent) {
				continue
			}
			skillPath := filepath.Join(dir, ent.Name(), "SKILL.md")
			b, err := os.ReadFile(skillPath)
			if err != nil {
				continue
			}
			desc := extractSkillDescription(string(b))
			byName[ent.Name()] = SkillInfo{
				Name:        ent.Name(),
				Description: desc,
				Path:        skillPath,
			}
		}
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]SkillInfo, 0, len(names))
	for _, name := range names {
		out = append(out, byName[name])
	}
	return out
}

func isSkillDirEntry(parent string, ent os.DirEntry) bool {
	if ent.IsDir() {
		return true
	}
	if ent.Type()&os.ModeSymlink != 0 {
		if info, err := os.Stat(filepath.Join(parent, ent.Name())); err == nil && info.IsDir() {
			return true
		}
	}
	return false
}

func extractSkillDescription(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "---") {
		rest := strings.TrimPrefix(trimmed, "---")
		if idx := strings.Index(rest, "\n---"); idx >= 0 {
			fm := rest[:idx]
			for _, line := range strings.Split(fm, "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "description:") {
					val := strings.TrimSpace(strings.TrimPrefix(line, "description:"))
					val = strings.Trim(val, `"'`)
					if val != "" {
						return val
					}
				}
			}
		}
	}
	for _, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line == "---" || strings.HasPrefix(line, "#") {
			continue
		}
		if len(line) > 120 {
			return line[:120] + "..."
		}
		return line
	}
	return "Invoke project or user skill"
}

// ExpandSkillCommand expands `/skill:<name> [message]` into an inline `<skill>`
// block using project-over-global precedence.
func ExpandSkillCommand(workDir, homeDir, line string) (string, error) {
	rest := strings.TrimPrefix(strings.TrimSpace(line), "/skill:")
	name, args, _ := strings.Cut(rest, " ")
	name = strings.TrimSpace(name)
	args = strings.TrimSpace(args)
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("invalid skill name %q (usage: /skill:<name> [message])", name)
	}
	_, dirs := DiscoverContextAndSkills(workDir, homeDir)

	// dirs is ordered lowest-to-highest priority (global -> project); scan in reverse so project overrides global.
	for i := len(dirs) - 1; i >= 0; i-- {
		skillPath := filepath.Join(dirs[i], name, "SKILL.md")
		b, err := os.ReadFile(skillPath)
		if err != nil {
			continue
		}
		out := fmt.Sprintf("<skill name=%q>\n%s\n</skill>", name, strings.TrimSpace(string(b)))
		if args != "" {
			out += "\n\n" + args
		}
		return out, nil
	}
	availInfos := ListAvailableSkills(workDir, homeDir)
	if len(availInfos) > 0 {
		names := make([]string, len(availInfos))
		for i, info := range availInfos {
			names[i] = info.Name
		}
		return "", fmt.Errorf("skill %q not found (available: %s)", name, strings.Join(names, ", "))
	}
	return "", fmt.Errorf("skill %q not found (no skills found in .agents/skills or .relay/skills)", name)
}

// NestedAgentsTracker lazily discovers and deduplicates subdirectory AGENTS.md
// files touched by file-access tools within a workspace root.
type NestedAgentsTracker struct {
	rootAbs string
	mu      sync.Mutex
	seen    map[string]bool
}

// NewNestedAgentsTracker creates a tracker rooted at workDir.
func NewNestedAgentsTracker(workDir string) *NestedAgentsTracker {
	wd := strings.TrimSpace(workDir)
	if wd == "" {
		wd = "."
	}
	if abs, err := filepath.Abs(wd); err == nil {
		wd = abs
	}
	return &NestedAgentsTracker{
		rootAbs: filepath.Clean(wd),
		seen:    make(map[string]bool),
	}
}

// DiscoverForToolCall returns any unseen nested AGENTS.md blocks along the path
// from the workspace root down to the directory of a file-access tool call.
func (t *NestedAgentsTracker) DiscoverForToolCall(toolName string, input map[string]any) string {
	if t == nil {
		return ""
	}
	switch toolName {
	case "read", "read_file", "edit", "edit_file", "write", "write_file":
	default:
		return ""
	}
	var rawPath string
	for _, k := range []string{"path", "file_path"} {
		if v, ok := input[k].(string); ok && strings.TrimSpace(v) != "" {
			rawPath = strings.TrimSpace(v)
			break
		}
	}
	if rawPath == "" {
		return ""
	}
	target := rawPath
	if !filepath.IsAbs(target) {
		target = filepath.Join(t.rootAbs, target)
	}
	target = filepath.Clean(target)
	dir := filepath.Dir(target)
	relDir, err := filepath.Rel(t.rootAbs, dir)
	if err != nil || relDir == "." || relDir == ".." || strings.HasPrefix(relDir, ".."+string(filepath.Separator)) {
		return ""
	}

	var chain []string
	for cur := dir; ; {
		if cur == t.rootAbs {
			break
		}
		chain = append(chain, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	var blocks []string
	for i := len(chain) - 1; i >= 0; i-- {
		cand := filepath.Join(chain[i], "AGENTS.md")
		t.mu.Lock()
		already := t.seen[cand]
		t.mu.Unlock()
		if already {
			continue
		}
		info, err := os.Stat(cand)
		if err != nil || info.IsDir() {
			continue
		}
		b, err := os.ReadFile(cand)
		if err != nil {
			continue
		}
		t.mu.Lock()
		t.seen[cand] = true
		t.mu.Unlock()
		text := strings.TrimSpace(string(b))
		if text == "" {
			continue
		}
		if len(text) > 32*1024 {
			text = text[:32*1024] + "\n... (truncated)"
		}
		relFile, err := filepath.Rel(t.rootAbs, cand)
		if err != nil {
			relFile = cand
		}
		blocks = append(blocks, fmt.Sprintf("<nested-context file=%q>\n%s\n</nested-context>", filepath.ToSlash(relFile), text))
	}
	return strings.Join(blocks, "\n\n")
}

// MarkSeen marks pre-loaded context files so they are never re-injected on tool access.
func (t *NestedAgentsTracker) MarkSeen(paths ...string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, p := range paths {
		if abs, err := filepath.Abs(p); err == nil {
			t.seen[filepath.Clean(abs)] = true
		}
	}
}
