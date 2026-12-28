// Package compiler compiles raw agent source directories (manifest.json + SYSTEM.d/*.md
// + optional AGENTS.md / skills/*/SKILL.md + extends) into frozen EffectiveProfile directories
// with deterministic SHA-256 fingerprints.
package compiler

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"relay/ext/provider"
	"relay/ext/store"
	"relay/internal/profile"
)

// ProviderConfig extends Layer 0 semantic ProviderConfig with build-time HTTP transport fields.
type ProviderConfig struct {
	Protocol            string                 `json:"protocol,omitempty"`
	BaseURL             string                 `json:"base_url,omitempty"`
	APIKeyEnv           string                 `json:"api_key_env,omitempty"`
	Model               string                 `json:"model"`
	Headers             map[string]string      `json:"headers,omitempty"`
	Modalities          []string               `json:"modalities,omitempty"`
	MaxMediaBytes       int                    `json:"max_media_bytes,omitempty"`
	ContextWindow       int64                  `json:"context_window,omitempty"`
	StreamIdleTimeoutMs int                    `json:"stream_idle_timeout_ms,omitempty"`
	Compat              *provider.CompatConfig `json:"compat,omitempty"`
}

// Options extends Layer 0 semantic Options with build-time HTTP timeout settings.
type Options struct {
	MaxTokens           int                       `json:"max_tokens,omitempty"`
	Temperature         *float64                  `json:"temperature,omitempty"`
	TopP                *float64                  `json:"top_p,omitempty"`
	StopSequences       []string                  `json:"stop_sequences,omitempty"`
	Reasoning           *profile.ReasoningOptions `json:"reasoning,omitempty"`
	TimeoutMs           int                       `json:"timeout_ms,omitempty"`
	StreamIdleTimeoutMs int                       `json:"stream_idle_timeout_ms,omitempty"`
}

// CompiledManifest is the single-file manifest.json written by Layer 1 compiler.
type CompiledManifest struct {
	Version  int                       `json:"version"`
	Name     string                    `json:"name"`
	Provider ProviderConfig            `json:"provider"`
	Options  Options                   `json:"options,omitempty"`
	Tools    []profile.ToolDeclaration `json:"tools,omitempty"`
}

type SourceManifest struct {
	Extends  string                    `json:"extends,omitempty"`
	Version  int                       `json:"version,omitempty"`
	Name     string                    `json:"name,omitempty"`
	Provider *ProviderConfig           `json:"provider,omitempty"`
	Options  *Options                  `json:"options,omitempty"`
	Tools    []profile.ToolDeclaration `json:"tools,omitempty"`
	ToolSets []string                  `json:"tool_sets,omitempty"`
}

// BuildOptions configures optional compile-time context files (e.g. AGENTS.md) and skill directories.
type BuildOptions struct {
	ContextFiles []string
	SkillsDirs   []string
	ToolSets     []string
}

type BuildResult struct {
	OutDir      string `json:"out_dir"`
	Fingerprint string `json:"profile_fingerprint"`
}

type skillMeta struct {
	Name        string
	Description string
	SHA256      string
	Location    string
}

// Build compiles srcDir into a frozen EffectiveProfile at outDir with default options.
func Build(srcDir, outDir string) (BuildResult, error) {
	return BuildWithOptions(srcDir, outDir, BuildOptions{})
}

// BuildWithOptions compiles srcDir into a frozen EffectiveProfile at outDir,
// optionally folding in project context files (e.g. AGENTS.md) and progressive-disclosure
// skill catalogs (skills/*/SKILL.md).
func BuildWithOptions(srcDir, outDir string, opts BuildOptions) (BuildResult, error) {
	chain, err := resolveChain(srcDir, map[string]bool{})
	if err != nil {
		return BuildResult{}, err
	}

	var merged CompiledManifest
	merged.Version = 3
	var toolSets []string
	systemParts := make(map[string]string)
	skills := make(map[string]skillMeta)

	for _, dir := range chain {
		raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
		if err != nil && !os.IsNotExist(err) {
			return BuildResult{}, fmt.Errorf("read %s/manifest.json: %w", dir, err)
		}
		if len(raw) > 0 {
			var sm SourceManifest
			if err := json.Unmarshal(raw, &sm); err != nil {
				return BuildResult{}, fmt.Errorf("parse %s/manifest.json: %w", dir, err)
			}
			if sm.Version != 0 {
				merged.Version = sm.Version
			}
			if sm.Name != "" {
				merged.Name = sm.Name
			}
			if sm.Provider != nil {
				if sm.Provider.Protocol != "" {
					merged.Provider.Protocol = sm.Provider.Protocol
				}
				if sm.Provider.BaseURL != "" {
					merged.Provider.BaseURL = sm.Provider.BaseURL
				}
				if sm.Provider.APIKeyEnv != "" {
					merged.Provider.APIKeyEnv = sm.Provider.APIKeyEnv
				}
				if sm.Provider.Model != "" {
					merged.Provider.Model = sm.Provider.Model
				}
				if len(sm.Provider.Headers) > 0 {
					if merged.Provider.Headers == nil {
						merged.Provider.Headers = make(map[string]string)
					}
					for k, v := range sm.Provider.Headers {
						merged.Provider.Headers[k] = v
					}
				}
				if len(sm.Provider.Modalities) > 0 {
					merged.Provider.Modalities = append([]string(nil), sm.Provider.Modalities...)
				}
				if sm.Provider.MaxMediaBytes > 0 {
					merged.Provider.MaxMediaBytes = sm.Provider.MaxMediaBytes
				}
				if sm.Provider.ContextWindow > 0 {
					merged.Provider.ContextWindow = sm.Provider.ContextWindow
				}
				if sm.Provider.StreamIdleTimeoutMs > 0 {
					merged.Provider.StreamIdleTimeoutMs = sm.Provider.StreamIdleTimeoutMs
				}
				if sm.Provider.Compat != nil {
					merged.Provider.Compat = merged.Provider.Compat.Merge(sm.Provider.Compat)
				}
			}
			if sm.Options != nil {
				if sm.Options.MaxTokens != 0 {
					merged.Options.MaxTokens = sm.Options.MaxTokens
				}
				if sm.Options.Temperature != nil {
					merged.Options.Temperature = sm.Options.Temperature
				}
				if sm.Options.TopP != nil {
					merged.Options.TopP = sm.Options.TopP
				}
				if len(sm.Options.StopSequences) > 0 {
					merged.Options.StopSequences = sm.Options.StopSequences
				}
				if sm.Options.Reasoning != nil {
					merged.Options.Reasoning = sm.Options.Reasoning
				}
				if sm.Options.TimeoutMs != 0 {
					merged.Options.TimeoutMs = sm.Options.TimeoutMs
				}
				if sm.Options.StreamIdleTimeoutMs != 0 {
					merged.Options.StreamIdleTimeoutMs = sm.Options.StreamIdleTimeoutMs
				}
			}
			if len(sm.Tools) > 0 {
				merged.Tools = sm.Tools
			}
			if len(sm.ToolSets) > 0 {
				toolSets = append(toolSets, sm.ToolSets...)
			}
		}

		sysDir := filepath.Join(dir, "SYSTEM.d")
		if entries, err := os.ReadDir(sysDir); err == nil {
			for _, ent := range entries {
				if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".md") {
					continue
				}
				b, err := os.ReadFile(filepath.Join(sysDir, ent.Name()))
				if err != nil {
					return BuildResult{}, err
				}
				systemParts[ent.Name()] = strings.TrimRight(string(b), "\n")
			}
		} else if b, err := os.ReadFile(filepath.Join(dir, "system.md")); err == nil {
			systemParts["00-system.md"] = strings.TrimRight(string(b), "\n")
		}

		// Auto-load AGENTS.md inside source profile directory if present.
		if b, err := os.ReadFile(filepath.Join(dir, "AGENTS.md")); err == nil {
			body := strings.TrimSpace(string(b))
			if body != "" {
				systemParts["90-agents.md"] = fmt.Sprintf("<project-context file=\"AGENTS.md\">\n%s\n</project-context>", body)
			}
		}

		// Auto-load skills/*/SKILL.md inside source profile directory if present.
		if err := loadSkillsDir(filepath.Join(dir, "skills"), skills); err != nil {
			return BuildResult{}, err
		}
	}

	return finalizeProfile(merged, systemParts, skills, toolSets, opts, outDir)
}

func compileProfileBytes(merged CompiledManifest, systemParts map[string]string, skills map[string]skillMeta, toolSets []string, opts BuildOptions) ([]byte, string, string, error) {
	// Explicit --context files (e.g. project AGENTS.md).
	for i, cf := range opts.ContextFiles {
		cf = strings.TrimSpace(cf)
		if cf == "" {
			continue
		}
		b, err := os.ReadFile(cf)
		if err != nil {
			return nil, "", "", fmt.Errorf("read context file %s: %w", cf, err)
		}
		body := strings.TrimSpace(string(b))
		if body == "" {
			continue
		}
		base := filepath.Base(cf)
		key := fmt.Sprintf("95-context-%02d-%s", i, base)
		systemParts[key] = fmt.Sprintf("<project-context file=%q>\n%s\n</project-context>", base, body)
	}

	toolSets = append(toolSets, opts.ToolSets...)
	for _, rawTS := range toolSets {
		for _, part := range strings.Split(rawTS, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			decls, err := builtinToolSet(part)
			if err != nil {
				return nil, "", "", err
			}
			merged.Tools = appendUniqueTools(merged.Tools, decls)
		}
	}

	// Explicit --skills directories.
	for _, sd := range opts.SkillsDirs {
		sd = strings.TrimSpace(sd)
		if sd == "" {
			continue
		}
		if err := loadSkillsDir(sd, skills); err != nil {
			return nil, "", "", err
		}
	}

	// Compile progressive-disclosure <available_skills> catalog into system.md
	// (including each skill's location and content SHA-256 so body edits mutate profile_fingerprint).
	if len(skills) > 0 {
		names := make([]string, 0, len(skills))
		for n := range skills {
			names = append(names, n)
		}
		sort.Strings(names)
		var sb strings.Builder
		sb.WriteString("<available_skills>\n")
		sb.WriteString("Read the skill's SKILL.md file at the listed location when relevant before using it.\n")
		for _, n := range names {
			sm := skills[n]
			desc := sm.Description
			if desc == "" {
				desc = "(no description)"
			}
			fmt.Fprintf(&sb, "- %s [location:%s sha256:%s]: %s\n", sm.Name, sm.Location, sm.SHA256, desc)
		}
		sb.WriteString("</available_skills>")
		systemParts["99-skills.md"] = sb.String()
	}

	keys := make([]string, 0, len(systemParts))
	for k := range systemParts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var ordered []string
	for _, k := range keys {
		if strings.TrimSpace(systemParts[k]) != "" {
			ordered = append(ordered, systemParts[k])
		}
	}
	systemText := strings.Join(ordered, "\n\n")
	if systemText != "" {
		systemText += "\n"
	}

	manifestBytes, err := profile.CanonicalJSON(merged)
	if err != nil {
		return nil, "", "", err
	}
	manifestBytes = append(manifestBytes, '\n')

	loaded, err := profile.Parse(manifestBytes, []byte(systemText))
	if err != nil {
		return nil, "", "", fmt.Errorf("compiled profile invalid: %w", err)
	}
	return manifestBytes, systemText, loaded.Fingerprint, nil
}

func writeCompiledProfile(outDir string, manifestBytes []byte, systemText string) (BuildResult, error) {
	if err := os.MkdirAll(outDir, 0755); err != nil {
		return BuildResult{}, err
	}
	if err := os.WriteFile(filepath.Join(outDir, "manifest.json"), manifestBytes, 0644); err != nil {
		return BuildResult{}, err
	}
	if systemText != "" {
		if err := os.WriteFile(filepath.Join(outDir, "system.md"), []byte(systemText), 0644); err != nil {
			return BuildResult{}, err
		}
	}
	loaded, err := store.LoadProfile(outDir)
	if err != nil {
		return BuildResult{}, fmt.Errorf("compiled profile invalid: %w", err)
	}
	absOut, _ := filepath.Abs(outDir)
	return BuildResult{OutDir: absOut, Fingerprint: loaded.Fingerprint}, nil
}

func finalizeProfile(merged CompiledManifest, systemParts map[string]string, skills map[string]skillMeta, toolSets []string, opts BuildOptions, outDir string) (BuildResult, error) {
	manifestBytes, systemText, _, err := compileProfileBytes(merged, systemParts, skills, toolSets, opts)
	if err != nil {
		return BuildResult{}, err
	}
	return writeCompiledProfile(outDir, manifestBytes, systemText)
}

func loadSkillsDir(dir string, out map[string]skillMeta) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read skills dir %s: %w", dir, err)
	}
	for _, ent := range entries {
		if !ent.IsDir() {
			if ent.Type()&os.ModeSymlink == 0 {
				continue
			}
			info, serr := os.Stat(filepath.Join(dir, ent.Name()))
			if serr != nil || !info.IsDir() {
				continue
			}
		}
		skillPath := filepath.Join(dir, ent.Name(), "SKILL.md")
		raw, err := os.ReadFile(skillPath)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("read %s: %w", skillPath, err)
		}
		name, desc := parseSkillFrontmatter(string(raw), ent.Name())
		if strings.ContainsAny(name, `/\`) || name == "" || name == "." || name == ".." {
			return fmt.Errorf("invalid skill name %q in %s", name, skillPath)
		}
		sum := sha256.Sum256(raw)
		absSkillPath, aerr := filepath.Abs(skillPath)
		if aerr != nil {
			absSkillPath = skillPath
		}
		out[name] = skillMeta{
			Name:        name,
			Description: desc,
			SHA256:      hex.EncodeToString(sum[:]),
			Location:    absSkillPath,
		}
	}
	return nil
}

// parseSkillFrontmatter extracts `name` and `description` from leading YAML frontmatter.
// Requires an explicit closing `---` delimiter; unclosed delimiters are ignored.
// Supports single-line scalars, YAML block scalars (`>`, `>-`, `>+`, `|`, `|-`, `|+`),
// and indented multi-line continuation lines.
func parseSkillFrontmatter(content, fallbackName string) (name, desc string) {
	name = fallbackName
	trimmed := strings.TrimPrefix(content, "\ufeff")
	if !strings.HasPrefix(trimmed, "---\n") && !strings.HasPrefix(trimmed, "---\r\n") {
		return name, ""
	}
	lines := strings.Split(trimmed, "\n")
	endIdx := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			endIdx = i
			break
		}
	}
	if endIdx == -1 {
		return name, ""
	}
	for i := 1; i < endIdx; i++ {
		rawLine := strings.TrimRight(lines[i], "\r")
		if rawLine == "" || rawLine[0] == ' ' || rawLine[0] == '\t' || strings.HasPrefix(rawLine, "#") {
			continue
		}
		k, rawV, ok := strings.Cut(rawLine, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		val := strings.TrimSpace(rawV)
		switch k {
		case "name":
			if v := unquoteFrontmatterValue(val); v != "" {
				name = v
			}
		case "description":
			if val == "" || isYAMLBlockScalar(val) {
				var parts []string
				j := i + 1
				for ; j < endIdx; j++ {
					cont := strings.TrimRight(lines[j], "\r")
					if strings.TrimSpace(cont) == "" {
						continue
					}
					if cont[0] != ' ' && cont[0] != '\t' {
						break
					}
					parts = append(parts, strings.TrimSpace(cont))
				}
				desc = strings.Join(parts, " ")
				i = j - 1
			} else {
				unq := unquoteFrontmatterValue(val)
				if unq == val {
					parts := []string{unq}
					j := i + 1
					for ; j < endIdx; j++ {
						cont := strings.TrimRight(lines[j], "\r")
						if strings.TrimSpace(cont) == "" {
							continue
						}
						if cont[0] != ' ' && cont[0] != '\t' {
							break
						}
						parts = append(parts, strings.TrimSpace(cont))
					}
					desc = strings.Join(parts, " ")
					i = j - 1
				} else {
					desc = unq
				}
			}
		}
	}
	return name, desc
}

func isYAMLBlockScalar(v string) bool {
	v = strings.TrimSpace(v)
	if v == "" || (v[0] != '>' && v[0] != '|') {
		return false
	}
	rest := v[1:]
	if idx := strings.IndexByte(rest, '#'); idx >= 0 {
		if idx == 0 || (rest[idx-1] != ' ' && rest[idx-1] != '\t') {
			return false
		}
		rest = strings.TrimSpace(rest[:idx])
	}
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c != '-' && c != '+' && (c < '1' || c > '9') {
			return false
		}
	}
	return true
}

func unquoteFrontmatterValue(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
		return v[1 : len(v)-1]
	}
	return v
}

func resolveChain(dir string, visiting map[string]bool) ([]string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if visiting[abs] {
		return nil, fmt.Errorf("cyclic extends detected at %s", abs)
	}
	visiting[abs] = true
	defer delete(visiting, abs)

	var parent string
	if raw, err := os.ReadFile(filepath.Join(abs, "manifest.json")); err == nil {
		var sm SourceManifest
		if err := json.Unmarshal(raw, &sm); err == nil && strings.TrimSpace(sm.Extends) != "" {
			if filepath.IsAbs(sm.Extends) {
				parent = sm.Extends
			} else {
				parent = filepath.Join(abs, sm.Extends)
			}
		}
	}
	if parent == "" {
		return []string{abs}, nil
	}
	base, err := resolveChain(parent, visiting)
	if err != nil {
		return nil, err
	}
	return append(base, abs), nil
}

