// Package profile handles agent profile loading: resolving overlay chains from
// ~/.relay/agents/<name>/, materializing effective profiles with hash-based caching.
package profile

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// AgentProfileError indicates an issue with the agent profile configuration.
type AgentProfileError struct {
	Message string
}

func (e *AgentProfileError) Error() string {
	return e.Message
}

var rootMetadataKeys = map[string]bool{
	"name": true, "extends": true, "description": true, "version": true,
}
var rootScalarKeys = []string{"name", "description", "version"}

// DirectoryOverlay is one layer in the profile inheritance chain.
type DirectoryOverlay struct {
	SourceRoot string
	Metadata   map[string]string
	SystemDir  string
	ModelFile  string
	Components map[string]string
	PromptsDir string
	Skills     map[string]SkillDefinition
	TempRoot   string
}

// SkillDefinition is a discovered skill visible to the materialized profile.
type SkillDefinition struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Location    string `json:"location"`
}

// EffectiveProfile is the fully-resolved profile after merging the overlay chain.
type EffectiveProfile struct {
	Metadata        map[string]string
	SystemFragments map[string]string // name -> source path (intermediate, compiled to SystemFile)
	SystemFile      string            // path to compiled system.md in effective profile
	ModelFile       string
	Components      map[string]string
	PromptsDir      string
	Skills          map[string]SkillDefinition
	TempRoots       []string
}

// MaterializeEffectiveProfile resolves a profile by name and writes it to the
// effective-root cache, keyed by content hash. Returns the final directory path.
func MaterializeEffectiveProfile(profileName string, agentsRoot string, effectiveRoot string) (string, error) {
	source, err := resolveProfileSource(profileName, agentsRoot)
	if err != nil {
		return "", err
	}
	effective, err := buildEffectiveProfile(source, agentsRoot)
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(effectiveRoot, 0755); err != nil {
		return "", fmt.Errorf("create effective root: %w", err)
	}
	tempRoot, err := os.MkdirTemp(effectiveRoot, "relay-effective-")
	if err != nil {
		return "", fmt.Errorf("create temp dir: %w", err)
	}

	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(tempRoot)
		}
		for _, p := range effective.TempRoots {
			os.RemoveAll(p)
		}
	}()

	if err := writeEffectiveProfile(tempRoot, effective, profileName); err != nil {
		return "", fmt.Errorf("write effective profile: %w", err)
	}

	digest, err := hashTree(tempRoot)
	if err != nil {
		return "", fmt.Errorf("hash tree: %w", err)
	}

	finalRoot := filepath.Join(effectiveRoot, digest)
	if info, err := os.Stat(finalRoot); err == nil && info.IsDir() {
		os.RemoveAll(tempRoot)
		ok = true
		return finalRoot, nil
	}

	if err := os.Rename(tempRoot, finalRoot); err != nil {
		return "", fmt.Errorf("rename temp to final: %w", err)
	}
	ok = true
	return finalRoot, nil
}

func resolveProfileSource(profileName, agentsRoot string) (string, error) {
	direct := filepath.Join(agentsRoot, profileName)
	if info, err := os.Stat(direct); err == nil && info.IsDir() {
		return direct, nil
	}
	markdown := filepath.Join(agentsRoot, profileName+".md")
	if info, err := os.Stat(markdown); err == nil && !info.IsDir() {
		return markdown, nil
	}
	return "", &AgentProfileError{fmt.Sprintf("agent profile %q not found under %s", profileName, agentsRoot)}
}

func buildEffectiveProfile(source, agentsRoot string) (*EffectiveProfile, error) {
	overlays, err := resolveOverlayChain(source, agentsRoot)
	if err != nil {
		return nil, err
	}
	effective := &EffectiveProfile{
		Metadata:        make(map[string]string),
		SystemFragments: make(map[string]string),
		Components:      make(map[string]string),
		Skills:          make(map[string]SkillDefinition),
	}
	for _, overlay := range overlays {
		mergeOverlay(effective, overlay)
	}
	return effective, nil
}

func resolveOverlayChain(source, agentsRoot string) ([]*DirectoryOverlay, error) {
	var chain []*DirectoryOverlay
	visiting := make(map[string]bool)

	var visit func(current string) error
	visit = func(current string) error {
		resolved, err := filepath.EvalSymlinks(current)
		if err != nil {
			return err
		}
		if visiting[resolved] {
			return &AgentProfileError{fmt.Sprintf("cyclic profile extends detected at %s", resolved)}
		}
		visiting[resolved] = true
		defer delete(visiting, resolved)

		overlay, err := loadOverlay(current)
		if err != nil {
			return err
		}
		extends := strings.TrimSpace(overlay.Metadata["extends"])
		if extends != "" {
			parent, err := resolveProfileSource(extends, agentsRoot)
			if err != nil {
				return err
			}
			if err := visit(parent); err != nil {
				return err
			}
		}
		chain = append(chain, overlay)
		return nil
	}

	if err := visit(source); err != nil {
		return nil, err
	}
	return chain, nil
}

func loadOverlay(source string) (*DirectoryOverlay, error) {
	info, err := os.Stat(source)
	if err != nil {
		return nil, fmt.Errorf("stat profile source: %w", err)
	}
	if info.IsDir() {
		return loadDirectoryOverlay(source)
	}
	if filepath.Ext(source) == ".md" {
		return loadMarkdownOverlay(source)
	}
	return nil, &AgentProfileError{fmt.Sprintf("unsupported profile source: %s", source)}
}

func loadDirectoryOverlay(source string) (*DirectoryOverlay, error) {
	overlay := &DirectoryOverlay{
		SourceRoot: source,
		Metadata:   map[string]string{"name": filepath.Base(source)},
	}

	metadataFile := filepath.Join(source, "agent.json")
	if info, err := os.Stat(metadataFile); err == nil && !info.IsDir() {
		metadata, err := readAgentJSON(metadataFile)
		if err != nil {
			return nil, err
		}
		overlay.Metadata = metadata
		if _, ok := overlay.Metadata["name"]; !ok {
			overlay.Metadata["name"] = filepath.Base(source)
		}
	}

	systemDir := filepath.Join(source, "SYSTEM.d")
	if info, err := os.Stat(systemDir); err == nil && info.IsDir() {
		overlay.SystemDir = systemDir
	}

	modelFile := filepath.Join(source, "model.json")
	if info, err := os.Stat(modelFile); err == nil && !info.IsDir() {
		overlay.ModelFile = modelFile
	}

	componentsDir := filepath.Join(source, "components")
	if info, err := os.Stat(componentsDir); err == nil && info.IsDir() {
		components, err := discoverComponents(componentsDir)
		if err != nil {
			return nil, err
		}
		overlay.Components = components
	}

	promptsDir := filepath.Join(source, "prompts")
	if info, err := os.Stat(promptsDir); err == nil && info.IsDir() {
		overlay.PromptsDir = promptsDir
	}

	skillsDir := filepath.Join(source, "skills")
	if info, err := os.Stat(skillsDir); err == nil && info.IsDir() {
		skills, err := discoverSkills(skillsDir)
		if err != nil {
			return nil, err
		}
		overlay.Skills = skills
	}

	return overlay, nil
}

func loadMarkdownOverlay(source string) (*DirectoryOverlay, error) {
	metadata, body, err := parseAgentMarkdown(source)
	if err != nil {
		return nil, err
	}
	if _, ok := metadata["name"]; !ok {
		name := filepath.Base(source)
		metadata["name"] = name[:len(name)-len(filepath.Ext(name))]
	}

	overlay := &DirectoryOverlay{
		SourceRoot: source,
		Metadata:   metadata,
	}

	if strings.TrimSpace(body) != "" {
		tempRoot, err := os.MkdirTemp("", "relay-profile-md-")
		if err != nil {
			return nil, err
		}
		systemDir := filepath.Join(tempRoot, "SYSTEM.d")
		if err := os.MkdirAll(systemDir, 0755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(systemDir, "50-agent.md"), []byte(strings.TrimRight(body, "\n")+"\n"), 0644); err != nil {
			return nil, err
		}
		overlay.SystemDir = systemDir
		overlay.TempRoot = tempRoot
	}

	return overlay, nil
}

func readAgentJSON(path string) (map[string]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	content := strings.TrimSpace(string(raw))
	if content == "" {
		return nil, &AgentProfileError{fmt.Sprintf("agent metadata file is empty: %s", path)}
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(content), &payload); err != nil {
		return nil, &AgentProfileError{fmt.Sprintf("agent metadata file is invalid JSON: %s", path)}
	}
	metadata := make(map[string]string)
	for key, value := range payload {
		if !rootMetadataKeys[key] {
			return nil, &AgentProfileError{fmt.Sprintf("unsupported agent metadata field %q in %s", key, path)}
		}
		s, ok := value.(string)
		if !ok {
			return nil, &AgentProfileError{fmt.Sprintf("agent metadata field %q must be a string in %s", key, path)}
		}
		metadata[key] = strings.TrimSpace(s)
	}
	return metadata, nil
}

func parseAgentMarkdown(path string) (map[string]string, string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	content := string(raw)
	if !strings.HasPrefix(content, "---\n") {
		return map[string]string{"name": strings.TrimSuffix(filepath.Base(path), ".md")}, content, nil
	}
	closing := strings.Index(content[4:], "\n---\n")
	if closing == -1 {
		return nil, "", &AgentProfileError{fmt.Sprintf("agent markdown frontmatter is not closed in %s", path)}
	}
	header := content[4 : 4+closing]
	body := content[4+closing+5:]

	metadata := make(map[string]string)
	for _, line := range strings.Split(header, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			return nil, "", &AgentProfileError{fmt.Sprintf("invalid frontmatter line in %s: %q", path, line)}
		}
		key := strings.TrimSpace(parts[0])
		value := strings.TrimSpace(parts[1])
		if !rootMetadataKeys[key] {
			return nil, "", &AgentProfileError{fmt.Sprintf("unsupported frontmatter field %q in %s", key, path)}
		}
		metadata[key] = value
	}
	return metadata, body, nil
}

func mergeOverlay(effective *EffectiveProfile, overlay *DirectoryOverlay) {
	if overlay.TempRoot != "" {
		effective.TempRoots = append(effective.TempRoots, overlay.TempRoot)
	}
	for _, key := range rootScalarKeys {
		value := strings.TrimSpace(overlay.Metadata[key])
		if value != "" {
			effective.Metadata[key] = value
		}
	}
	if overlay.SystemDir != "" {
		entries, err := os.ReadDir(overlay.SystemDir)
		if err == nil {
			sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), ".") || entry.IsDir() {
					continue
				}
				effective.SystemFragments[entry.Name()] = filepath.Join(overlay.SystemDir, entry.Name())
			}
		}
	}
	if overlay.ModelFile != "" {
		effective.ModelFile = overlay.ModelFile
	}
	for name, componentDir := range overlay.Components {
		effective.Components[name] = componentDir
	}
	if overlay.PromptsDir != "" {
		effective.PromptsDir = overlay.PromptsDir
	}
	for name, skill := range overlay.Skills {
		effective.Skills[name] = skill
	}
}

func writeEffectiveProfile(target string, effective *EffectiveProfile, profileName string) error {
	if err := os.MkdirAll(target, 0755); err != nil {
		return err
	}
	if err := writeAgentMetadata(filepath.Join(target, "agent.json"), effective.Metadata, profileName); err != nil {
		return err
	}
	if err := compileSystemPrompt(filepath.Join(target, "system.md"), effective.SystemFragments, effective.Skills); err != nil {
		return err
	}
	effective.SystemFile = filepath.Join(target, "system.md")
	if err := writeSkillsRegistry(filepath.Join(target, "registry", "skills.json"), effective.Skills); err != nil {
		return err
	}
	if effective.ModelFile == "" {
		return &AgentProfileError{"effective profile is missing required model.json"}
	}
	if err := copyFile(effective.ModelFile, filepath.Join(target, "model.json")); err != nil {
		return err
	}
	if err := writeComponents(filepath.Join(target, "components"), effective.Components); err != nil {
		return err
	}
	if err := copyOptionalDir(effective.PromptsDir, filepath.Join(target, "prompts")); err != nil {
		return err
	}
	return nil
}

func writeAgentMetadata(path string, metadata map[string]string, profileName string) error {
	payload := map[string]string{"name": profileName}
	if v, ok := metadata["name"]; ok && v != "" {
		payload["name"] = v
	}
	for _, key := range []string{"description", "version"} {
		if v := strings.TrimSpace(metadata[key]); v != "" {
			payload[key] = v
		}
	}
	data, _ := json.MarshalIndent(payload, "", "  ")
	return os.WriteFile(path, append(data, '\n'), 0644)
}

func compileSystemPrompt(outputPath string, fragments map[string]string, skills map[string]SkillDefinition) error {
	names := make([]string, 0, len(fragments))
	for name := range fragments {
		names = append(names, name)
	}
	sort.Strings(names)

	parts := make([]string, 0, len(names)+1)
	for _, name := range names {
		raw, err := os.ReadFile(fragments[name])
		if err != nil {
			return err
		}
		text := strings.TrimRight(string(raw), " \t\r\n")
		if text != "" {
			parts = append(parts, text)
		}
	}
	if xml := strings.TrimRight(renderAvailableSkillsXML(skills), "\n"); xml != "" {
		parts = append(parts, xml)
	}
	content := strings.Join(parts, "\n\n")
	if content != "" {
		content += "\n"
	}
	return os.WriteFile(outputPath, []byte(content), 0644)
}

func discoverComponents(componentsDir string) (map[string]string, error) {
	entries, err := os.ReadDir(componentsDir)
	if err != nil {
		return nil, err
	}
	components := make(map[string]string)
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		components[entry.Name()] = filepath.Join(componentsDir, entry.Name())
	}
	return components, nil
}

func writeComponents(target string, components map[string]string) error {
	if err := os.MkdirAll(target, 0755); err != nil {
		return err
	}
	names := make([]string, 0, len(components))
	for name := range components {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := copyDir(components[name], filepath.Join(target, name)); err != nil {
			return err
		}
	}
	return nil
}

func discoverSkills(skillsDir string) (map[string]SkillDefinition, error) {
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	skills := make(map[string]SkillDefinition)
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		skillDir := filepath.Join(skillsDir, entry.Name())
		skillFile := filepath.Join(skillDir, "SKILL.md")
		info, err := os.Stat(skillFile)
		if err != nil || info.IsDir() {
			continue
		}
		metadata, err := readSkillMetadata(skillFile)
		if err != nil {
			return nil, err
		}
		name := strings.TrimSpace(metadata["name"])
		if name == "" {
			name = entry.Name()
		}
		if name == "" {
			return nil, &AgentProfileError{fmt.Sprintf("skill name must be non-empty in %s", skillFile)}
		}
		skills[name] = SkillDefinition{
			Name:        name,
			Description: strings.TrimSpace(metadata["description"]),
			Location:    skillFile,
		}
	}
	return skills, nil
}

func readSkillMetadata(path string) (map[string]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	content := string(raw)
	metadata := make(map[string]string)
	if !strings.HasPrefix(content, "---\n") {
		return metadata, nil
	}
	closing := strings.Index(content[4:], "\n---\n")
	if closing == -1 {
		return nil, &AgentProfileError{fmt.Sprintf("skill frontmatter is not closed in %s", path)}
	}
	header := content[4 : 4+closing]
	for _, line := range strings.Split(header, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			return nil, &AgentProfileError{fmt.Sprintf("invalid skill frontmatter line in %s: %q", path, line)}
		}
		key := strings.TrimSpace(parts[0])
		value := strings.TrimSpace(parts[1])
		switch key {
		case "name", "description":
			metadata[key] = value
		default:
			continue
		}
	}
	return metadata, nil
}

func writeSkillsRegistry(path string, skills map[string]SkillDefinition) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	names := sortedSkillNames(skills)
	items := make([]SkillDefinition, 0, len(names))
	for _, name := range names {
		items = append(items, skills[name])
	}
	payload := map[string]any{"skills": items}
	data, _ := json.MarshalIndent(payload, "", "  ")
	return os.WriteFile(path, append(data, '\n'), 0644)
}

func appendAvailableSkillsXML(path string, skills map[string]SkillDefinition) error {
	xml := renderAvailableSkillsXML(skills)
	if strings.TrimSpace(xml) == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	content := strings.TrimRight(string(data), "\n")
	if content != "" {
		content += "\n\n"
	}
	content += xml
	return os.WriteFile(path, []byte(content), 0644)
}

func renderAvailableSkillsXML(skills map[string]SkillDefinition) string {
	if len(skills) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("<available_skills>\n")
	for _, name := range sortedSkillNames(skills) {
		skill := skills[name]
		b.WriteString("  <skill>\n")
		b.WriteString("    <name>")
		b.WriteString(escapeXML(skill.Name))
		b.WriteString("</name>\n")
		b.WriteString("    <description>")
		b.WriteString(escapeXML(skill.Description))
		b.WriteString("</description>\n")
		b.WriteString("    <location>")
		b.WriteString(escapeXML(skill.Location))
		b.WriteString("</location>\n")
		b.WriteString("  </skill>\n")
	}
	b.WriteString("</available_skills>\n")
	return b.String()
}

func sortedSkillNames(skills map[string]SkillDefinition) []string {
	names := make([]string, 0, len(skills))
	for name := range skills {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func escapeXML(value string) string {
	var b strings.Builder
	for _, r := range value {
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			b.WriteString("&quot;")
		case '\'':
			b.WriteString("&apos;")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func copyOptionalDir(source, target string) error {
	if source == "" {
		return os.MkdirAll(target, 0755)
	}
	if err := copyDir(source, target); err != nil {
		return err
	}
	return nil
}

func hashTree(root string) (string, error) {
	h := sha256.New()
	var paths []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			rel, _ := filepath.Rel(root, path)
			paths = append(paths, rel)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(paths)
	for _, rel := range paths {
		h.Write([]byte(rel))
		h.Write([]byte{0})
		data, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			return "", err
		}
		h.Write(data)
		h.Write([]byte{0})
	}
	return fmt.Sprintf("%x", h.Sum(nil)[:8]), nil // first 8 bytes = 16 hex chars
}

func copyFile(src, dst string) error {
	s, err := os.Open(src)
	if err != nil {
		return err
	}
	defer s.Close()
	info, err := s.Stat()
	if err != nil {
		return err
	}
	d, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode())
	if err != nil {
		return err
	}
	defer d.Close()
	if _, err := io.Copy(d, s); err != nil {
		return err
	}
	return os.Chmod(dst, info.Mode())
}

func copyDir(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode())
		}
		return copyFile(path, target)
	})
}
