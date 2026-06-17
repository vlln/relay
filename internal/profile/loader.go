// Package profile handles agent profile loading: resolving overlay chains from
// the agent search path, materializing effective profiles with hash-based caching.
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
var frontmatterMetadataKeys = map[string]bool{
	"name": true, "extends": true, "description": true, "model": true, "skills": true,
}
var rootScalarKeys = []string{"name", "description", "version"}

// SearchPath lists agent profile roots in priority order.
type SearchPath []string

// ScopeSearchPath lists profile and skill stores in priority order.
type ScopeSearchPath struct {
	Agents SearchPath
	Skills SearchPath
}

// DirectoryOverlay is one layer in the profile inheritance chain.
type DirectoryOverlay struct {
	SourceRoot string
	Metadata   map[string]string
	SystemDir  string
	ModelFile  string
	Components map[string]string
	PromptsDir string
	SkillRefs  map[string]SkillReference
	TempRoot   string
}

// SkillReference is a profile-declared reference to a centralized skill.
type SkillReference struct {
	Name    string
	Path    string
	Preload bool
	BaseDir string
}

// SkillDefinition is a discovered skill visible to the materialized profile.
type SkillDefinition struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Location    string `json:"location"`
	Preload     bool   `json:"-"`
	Content     string `json:"-"`
}

// EffectiveProfile is the fully-resolved profile after merging the overlay chain.
type EffectiveProfile struct {
	Metadata        map[string]string
	SystemFragments map[string]string // name -> source path (intermediate, compiled to SystemFile)
	SystemFile      string            // path to compiled system.md in effective profile
	ModelFile       string
	Components      map[string]string
	ComponentNames  []string
	PromptsDir      string
	SkillRefs       map[string]SkillReference
	Skills          map[string]SkillDefinition
	TempRoots       []string
}

// MaterializeEffectiveProfile resolves a profile by name under agentsRoot and
// writes it to the effective-root cache, keyed by content hash. Returns the
// final directory path.
func MaterializeEffectiveProfile(profileName string, agentsRoot string, effectiveRoot string) (string, error) {
	return MaterializeEffectiveProfileFromSearchPath(profileName, SearchPath{agentsRoot}, effectiveRoot)
}

// MaterializeEffectiveProfileFromSearchPath resolves a profile by name from the
// search path and writes it to the effective-root cache, keyed by content hash.
// Returns the final directory path.
func MaterializeEffectiveProfileFromSearchPath(profileName string, searchPath SearchPath, effectiveRoot string) (string, error) {
	return MaterializeEffectiveProfileFromScope(profileName, ScopeSearchPath{
		Agents: searchPath,
		Skills: skillSearchPathFromAgentRoots(searchPath),
	}, effectiveRoot)
}

// MaterializeEffectiveProfileFromScope resolves a profile and its skill
// references from the configured scopes and writes a cached effective profile.
func MaterializeEffectiveProfileFromScope(profileName string, searchPath ScopeSearchPath, effectiveRoot string) (string, error) {
	source, err := resolveProfileSource(profileName, searchPath.Agents)
	if err != nil {
		return "", err
	}
	effective, err := buildEffectiveProfile(source, searchPath)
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

func DefaultSearchPath(cwd, relayHome string) SearchPath {
	return DefaultScopeSearchPath(cwd, relayHome).Agents
}

func DefaultScopeSearchPath(cwd, relayHome string) ScopeSearchPath {
	var projectRoot string
	for dir := filepath.Clean(cwd); ; dir = filepath.Dir(dir) {
		relayDir := filepath.Join(dir, ".relay")
		if info, err := os.Stat(relayDir); err == nil && info.IsDir() {
			projectRoot = relayDir
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
	}

	var roots SearchPath
	var skillRoots SearchPath
	if projectRoot != "" {
		roots = append(roots, filepath.Join(projectRoot, "agents"))
		skillRoots = append(skillRoots, filepath.Join(projectRoot, "skills"))
	}
	if relayHome != "" {
		roots = append(roots, filepath.Join(relayHome, "agents"))
		skillRoots = append(skillRoots, filepath.Join(relayHome, "skills"))
	}
	roots = append(roots, filepath.Join(string(os.PathSeparator), "etc", "relay", "agents"))
	skillRoots = append(skillRoots, filepath.Join(string(os.PathSeparator), "etc", "relay", "skills"))
	return ScopeSearchPath{Agents: roots, Skills: skillRoots}
}

func skillSearchPathFromAgentRoots(agentRoots SearchPath) SearchPath {
	roots := make(SearchPath, 0, len(agentRoots))
	for _, root := range agentRoots {
		if filepath.Base(root) == "agents" {
			roots = append(roots, filepath.Join(filepath.Dir(root), "skills"))
			continue
		}
		roots = append(roots, filepath.Join(root, "skills"))
	}
	return roots
}

func resolveProfileSource(profileName string, searchPath SearchPath) (string, error) {
	for _, agentsRoot := range searchPath {
		if strings.TrimSpace(agentsRoot) == "" {
			continue
		}
		direct := filepath.Join(agentsRoot, profileName)
		if info, err := os.Stat(direct); err == nil && info.IsDir() {
			return direct, nil
		}
		markdown := filepath.Join(agentsRoot, profileName+".md")
		if info, err := os.Stat(markdown); err == nil && !info.IsDir() {
			return markdown, nil
		}
	}
	return "", &AgentProfileError{fmt.Sprintf("agent profile %q not found in search path %s", profileName, strings.Join(searchPath, string(os.PathListSeparator)))}
}

func buildEffectiveProfile(source string, searchPath ScopeSearchPath) (*EffectiveProfile, error) {
	overlays, err := resolveOverlayChain(source, searchPath)
	if err != nil {
		return nil, err
	}
	effective := &EffectiveProfile{
		Metadata:        make(map[string]string),
		SystemFragments: make(map[string]string),
		Components:      make(map[string]string),
		SkillRefs:       make(map[string]SkillReference),
		Skills:          make(map[string]SkillDefinition),
	}
	for _, overlay := range overlays {
		mergeOverlay(effective, overlay)
	}
	if err := resolveEffectiveSkills(effective, searchPath.Skills); err != nil {
		return nil, err
	}
	return effective, nil
}

func resolveOverlayChain(source string, searchPath ScopeSearchPath) ([]*DirectoryOverlay, error) {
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
			parent, err := resolveProfileSource(extends, searchPath.Agents)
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
		metadata, skills, err := readAgentJSON(metadataFile, source)
		if err != nil {
			return nil, err
		}
		overlay.Metadata = metadata
		overlay.SkillRefs = skills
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

	return overlay, nil
}

func loadMarkdownOverlay(source string) (*DirectoryOverlay, error) {
	metadata, skills, body, err := parseAgentMarkdown(source)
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
		SkillRefs:  skills,
	}

	if strings.TrimSpace(body) != "" {
		tempRoot, err := os.MkdirTemp("", "relay-profile-md-")
		if err != nil {
			return nil, err
		}
		overlay.TempRoot = tempRoot
		systemDir := filepath.Join(tempRoot, "SYSTEM.d")
		if err := os.MkdirAll(systemDir, 0755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(systemDir, "50-agent.md"), []byte(strings.TrimRight(body, "\n")+"\n"), 0644); err != nil {
			return nil, err
		}
		overlay.SystemDir = systemDir
	}
	if model := strings.TrimSpace(metadata["model"]); model != "" {
		tempRoot := overlay.TempRoot
		if tempRoot == "" {
			var err error
			tempRoot, err = os.MkdirTemp("", "relay-profile-md-")
			if err != nil {
				return nil, err
			}
			overlay.TempRoot = tempRoot
		}
		modelPayload := map[string]string{"model": model}
		data, _ := json.MarshalIndent(modelPayload, "", "  ")
		modelFile := filepath.Join(tempRoot, "model.json")
		if err := os.WriteFile(modelFile, append(data, '\n'), 0644); err != nil {
			return nil, err
		}
		overlay.ModelFile = modelFile
	}

	return overlay, nil
}

func readAgentJSON(path, baseDir string) (map[string]string, map[string]SkillReference, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	content := strings.TrimSpace(string(raw))
	if content == "" {
		return nil, nil, &AgentProfileError{fmt.Sprintf("agent metadata file is empty: %s", path)}
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(content), &payload); err != nil {
		return nil, nil, &AgentProfileError{fmt.Sprintf("agent metadata file is invalid JSON: %s", path)}
	}
	metadata := make(map[string]string)
	skills := make(map[string]SkillReference)
	for key, value := range payload {
		if key == "skills" {
			refs, err := parseSkillReferencesJSON(value, path, baseDir)
			if err != nil {
				return nil, nil, err
			}
			for name, ref := range refs {
				skills[name] = ref
			}
			continue
		}
		if !rootMetadataKeys[key] {
			continue
		}
		s, ok := value.(string)
		if !ok {
			return nil, nil, &AgentProfileError{fmt.Sprintf("agent metadata field %q must be a string in %s", key, path)}
		}
		metadata[key] = strings.TrimSpace(s)
	}
	return metadata, skills, nil
}

func parseAgentMarkdown(path string) (map[string]string, map[string]SkillReference, string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, "", err
	}
	content := string(raw)
	if !strings.HasPrefix(content, "---\n") {
		return map[string]string{"name": strings.TrimSuffix(filepath.Base(path), ".md")}, nil, content, nil
	}
	closing := strings.Index(content[4:], "\n---\n")
	if closing == -1 {
		return nil, nil, "", &AgentProfileError{fmt.Sprintf("agent markdown frontmatter is not closed in %s", path)}
	}
	header := content[4 : 4+closing]
	body := content[4+closing+5:]

	metadata := make(map[string]string)
	lines := strings.Split(header, "\n")
	skills := make(map[string]SkillReference)
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			return nil, nil, "", &AgentProfileError{fmt.Sprintf("invalid frontmatter line in %s: %q", path, line)}
		}
		key := strings.TrimSpace(parts[0])
		value := strings.TrimSpace(parts[1])
		if key == "skills" {
			if value != "" {
				return nil, nil, "", &AgentProfileError{fmt.Sprintf("frontmatter skills field must be a list in %s", path)}
			}
			refs, next, err := parseSkillReferencesYAMLList(lines, i+1, path, filepath.Dir(path))
			if err != nil {
				return nil, nil, "", err
			}
			for name, ref := range refs {
				skills[name] = ref
			}
			i = next - 1
			continue
		}
		if !frontmatterMetadataKeys[key] {
			continue
		}
		metadata[key] = value
	}
	return metadata, skills, body, nil
}

func parseSkillReferencesJSON(value any, source, baseDir string) (map[string]SkillReference, error) {
	items, ok := value.([]any)
	if !ok {
		return nil, &AgentProfileError{fmt.Sprintf("skills field must be an array in %s", source)}
	}
	refs := make(map[string]SkillReference)
	for _, item := range items {
		ref, err := parseSkillReferenceJSON(item, source, baseDir)
		if err != nil {
			return nil, err
		}
		refs[ref.Name] = ref
	}
	return refs, nil
}

func parseSkillReferenceJSON(value any, source, baseDir string) (SkillReference, error) {
	switch v := value.(type) {
	case string:
		name := strings.TrimSpace(v)
		if name == "" {
			return SkillReference{}, &AgentProfileError{fmt.Sprintf("skill reference name must be non-empty in %s", source)}
		}
		return SkillReference{Name: name, BaseDir: baseDir}, nil
	case map[string]any:
		var ref SkillReference
		ref.BaseDir = baseDir
		for key, field := range v {
			switch key {
			case "name":
				name, ok := field.(string)
				if !ok {
					return SkillReference{}, &AgentProfileError{fmt.Sprintf("skill reference field %q must be a string in %s", key, source)}
				}
				ref.Name = strings.TrimSpace(name)
			case "path":
				path, ok := field.(string)
				if !ok {
					return SkillReference{}, &AgentProfileError{fmt.Sprintf("skill reference field %q must be a string in %s", key, source)}
				}
				ref.Path = strings.TrimSpace(path)
			case "preload":
				preload, ok := field.(bool)
				if !ok {
					return SkillReference{}, &AgentProfileError{fmt.Sprintf("skill reference field %q must be a boolean in %s", key, source)}
				}
				ref.Preload = preload
			default:
				continue
			}
		}
		if ref.Name == "" {
			return SkillReference{}, &AgentProfileError{fmt.Sprintf("skill reference name must be non-empty in %s", source)}
		}
		return ref, nil
	default:
		return SkillReference{}, &AgentProfileError{fmt.Sprintf("skill reference must be a string or object in %s", source)}
	}
}

func parseSkillReferencesYAMLList(lines []string, start int, source, baseDir string) (map[string]SkillReference, int, error) {
	refs := make(map[string]SkillReference)
	i := start
	for i < len(lines) {
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			i++
			continue
		}
		if countLeadingSpaces(line) == 0 {
			break
		}
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "-") {
			return nil, i, &AgentProfileError{fmt.Sprintf("invalid skills list item in %s: %q", source, line)}
		}
		first := strings.TrimSpace(strings.TrimPrefix(trimmed, "-"))
		ref := SkillReference{BaseDir: baseDir}
		if first == "" {
			i++
			for i < len(lines) {
				child := lines[i]
				if strings.TrimSpace(child) == "" {
					i++
					continue
				}
				if countLeadingSpaces(child) <= countLeadingSpaces(line) {
					break
				}
				key, value, ok := splitYAMLKeyValue(child)
				if !ok {
					return nil, i, &AgentProfileError{fmt.Sprintf("invalid skill reference field in %s: %q", source, child)}
				}
				if err := setSkillReferenceYAMLField(&ref, key, value, source); err != nil {
					return nil, i, err
				}
				i++
			}
		} else if key, value, ok := splitYAMLKeyValue(first); ok && key == "name" {
			if err := setSkillReferenceYAMLField(&ref, key, value, source); err != nil {
				return nil, i, err
			}
			i++
			for i < len(lines) {
				child := lines[i]
				if strings.TrimSpace(child) == "" {
					i++
					continue
				}
				if countLeadingSpaces(child) <= countLeadingSpaces(line) {
					break
				}
				key, value, ok := splitYAMLKeyValue(child)
				if !ok {
					return nil, i, &AgentProfileError{fmt.Sprintf("invalid skill reference field in %s: %q", source, child)}
				}
				if err := setSkillReferenceYAMLField(&ref, key, value, source); err != nil {
					return nil, i, err
				}
				i++
			}
		} else {
			ref.Name = strings.TrimSpace(strings.Trim(first, `"'`))
			i++
		}
		if ref.Name == "" {
			return nil, i, &AgentProfileError{fmt.Sprintf("skill reference name must be non-empty in %s", source)}
		}
		refs[ref.Name] = ref
	}
	return refs, i, nil
}

func splitYAMLKeyValue(line string) (string, string, bool) {
	parts := strings.SplitN(strings.TrimSpace(line), ":", 2)
	if len(parts) != 2 {
		return "", "", false
	}
	return strings.TrimSpace(parts[0]), strings.TrimSpace(strings.Trim(parts[1], `"'`)), true
}

func setSkillReferenceYAMLField(ref *SkillReference, key, value, source string) error {
	switch key {
	case "name":
		ref.Name = strings.TrimSpace(value)
	case "path":
		ref.Path = strings.TrimSpace(value)
	case "preload":
		switch value {
		case "true":
			ref.Preload = true
		case "false":
			ref.Preload = false
		default:
			return &AgentProfileError{fmt.Sprintf("skill reference field %q must be a boolean in %s", key, source)}
		}
	default:
		return nil
	}
	return nil
}

func countLeadingSpaces(value string) int {
	return len(value) - len(strings.TrimLeft(value, " "))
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
	for name, ref := range overlay.SkillRefs {
		effective.SkillRefs[name] = ref
	}
}

func resolveEffectiveSkills(effective *EffectiveProfile, skillRoots SearchPath) error {
	effective.Skills = make(map[string]SkillDefinition)
	for name, ref := range effective.SkillRefs {
		resolved, err := resolveSkillReference(ref, skillRoots)
		if err != nil {
			return err
		}
		effective.Skills[name] = resolved
	}
	return nil
}

func resolveSkillReference(ref SkillReference, skillRoots SearchPath) (SkillDefinition, error) {
	skillDir := ref.Path
	if skillDir != "" {
		if !filepath.IsAbs(skillDir) {
			skillDir = filepath.Join(ref.BaseDir, skillDir)
		}
	} else {
		var found bool
		for _, root := range skillRoots {
			if strings.TrimSpace(root) == "" {
				continue
			}
			candidate := filepath.Join(root, ref.Name)
			if info, err := os.Stat(filepath.Join(candidate, "SKILL.md")); err == nil && !info.IsDir() {
				skillDir = candidate
				found = true
				break
			}
		}
		if !found {
			return SkillDefinition{}, &AgentProfileError{fmt.Sprintf("skill %q not found in search path %s", ref.Name, strings.Join(skillRoots, string(os.PathListSeparator)))}
		}
	}

	skillFile := filepath.Join(skillDir, "SKILL.md")
	info, err := os.Stat(skillFile)
	if err != nil || info.IsDir() {
		return SkillDefinition{}, &AgentProfileError{fmt.Sprintf("skill %q does not contain SKILL.md at %s", ref.Name, skillFile)}
	}
	metadata, err := readSkillMetadata(skillFile)
	if err != nil {
		return SkillDefinition{}, err
	}
	name := strings.TrimSpace(metadata["name"])
	if name == "" {
		name = ref.Name
	}
	if name == "" {
		return SkillDefinition{}, &AgentProfileError{fmt.Sprintf("skill name must be non-empty in %s", skillFile)}
	}
	skill := SkillDefinition{
		Name:        name,
		Description: strings.TrimSpace(metadata["description"]),
		Location:    skillFile,
		Preload:     ref.Preload,
	}
	if ref.Preload {
		data, err := os.ReadFile(skillFile)
		if err != nil {
			return SkillDefinition{}, err
		}
		skill.Content = strings.TrimRight(string(data), " \t\r\n")
	}
	return skill, nil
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
	if err := writeCompiledComponents(target, effective.Components); err != nil {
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
	if preloaded := strings.TrimRight(renderPreloadedSkills(skills), "\n"); preloaded != "" {
		parts = append(parts, preloaded)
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

func writeCompiledComponents(target string, components map[string]string) error {
	names := sortedComponentNames(components)
	tools := map[string]any{"toolRuntimes": map[string]any{}}
	hooks := map[string]any{"hooks": map[string]any{}}
	mcps := map[string]any{"mcpServers": map[string]any{}}
	manifest := map[string]any{"components": []map[string]string{}}

	for _, name := range names {
		componentDir := components[name]
		manifest["components"] = append(manifest["components"].([]map[string]string), map[string]string{
			"name":   name,
			"source": componentDir,
		})
		if err := mergeToolsJSON(tools, name, componentDir); err != nil {
			return err
		}
	}

	for _, name := range names {
		componentDir := components[name]
		if err := mergeMCPsJSON(mcps, name, componentDir); err != nil {
			return err
		}
	}

	toolNames := compiledToolNames(tools)
	mcpServerNames := compiledMCPServerNames(mcps)
	for _, name := range names {
		componentDir := components[name]
		if err := mergeHooksJSON(hooks, name, componentDir, toolNames, mcpServerNames); err != nil {
			return err
		}
	}

	if err := writeJSONFile(filepath.Join(target, "components.json"), manifest); err != nil {
		return err
	}
	if len(tools["toolRuntimes"].(map[string]any)) > 0 {
		if err := writeJSONFile(filepath.Join(target, "tools.json"), tools); err != nil {
			return err
		}
	}
	if len(hooks["hooks"].(map[string]any)) > 0 {
		if err := writeJSONFile(filepath.Join(target, "hooks.json"), hooks); err != nil {
			return err
		}
	}
	if len(mcps["mcpServers"].(map[string]any)) > 0 {
		if err := writeJSONFile(filepath.Join(target, "mcps.json"), mcps); err != nil {
			return err
		}
	}
	return nil
}

func mergeToolsJSON(target map[string]any, componentName, componentDir string) error {
	path := filepath.Join(componentDir, "tools.json")
	payload, ok, err := readOptionalJSONObject(path)
	if err != nil || !ok {
		return err
	}
	runtimes, ok := payload["toolRuntimes"].(map[string]any)
	if !ok {
		return &AgentProfileError{fmt.Sprintf("component %s tools.json must provide toolRuntimes object", componentName)}
	}
	targetRuntimes := target["toolRuntimes"].(map[string]any)
	for _, name := range sortedMapKeys(runtimes) {
		if _, exists := targetRuntimes[name]; exists {
			return &AgentProfileError{fmt.Sprintf("duplicate tool runtime %q while compiling component %s", name, componentName)}
		}
		runtime, ok := runtimes[name].(map[string]any)
		if !ok {
			return &AgentProfileError{fmt.Sprintf("tool runtime %s in component %s must be an object", name, componentName)}
		}
		normalized, err := normalizeComponentProcess(runtime, componentName, componentDir, "tool runtime "+name)
		if err != nil {
			return err
		}
		normalized["component"] = componentName
		targetRuntimes[name] = normalized
	}
	return nil
}

func mergeHooksJSON(target map[string]any, componentName, componentDir string, toolNames, mcpServerNames map[string]bool) error {
	path := filepath.Join(componentDir, "hooks.json")
	payload, ok, err := readOptionalJSONObject(path)
	if err != nil || !ok {
		return err
	}
	hooks, ok := payload["hooks"].(map[string]any)
	if !ok {
		return &AgentProfileError{fmt.Sprintf("component %s hooks.json must provide hooks object", componentName)}
	}
	targetHooks := target["hooks"].(map[string]any)
	for _, slot := range sortedMapKeys(hooks) {
		if !isAllowedHookSlot(slot) {
			return &AgentProfileError{fmt.Sprintf("component %s hooks.%s is not a supported hook slot", componentName, slot)}
		}
		slotHooks, ok := hooks[slot].(map[string]any)
		if !ok {
			return &AgentProfileError{fmt.Sprintf("component %s hooks.%s must be an object", componentName, slot)}
		}
		targetSlot, ok := targetHooks[slot].(map[string]any)
		if !ok {
			targetSlot = make(map[string]any)
			targetHooks[slot] = targetSlot
		}
		for _, name := range sortedMapKeys(slotHooks) {
			if _, exists := targetSlot[name]; exists {
				return &AgentProfileError{fmt.Sprintf("duplicate hook %s.%s while compiling component %s", slot, name, componentName)}
			}
			hook, ok := slotHooks[name].(map[string]any)
			if !ok {
				return &AgentProfileError{fmt.Sprintf("hook %s.%s in component %s must be an object", slot, name, componentName)}
			}
			normalized, err := normalizeComponentProcess(hook, componentName, componentDir, "hook "+slot+"."+name)
			if err != nil {
				return err
			}
			if err := validateHookMatcher(slot, name, componentName, normalized, toolNames, mcpServerNames); err != nil {
				return err
			}
			normalized["component"] = componentName
			targetSlot[name] = normalized
		}
	}
	return nil
}

func isAllowedHookSlot(slot string) bool {
	switch slot {
	case "SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "Stop", "PreCompact", "SessionEnd":
		return true
	case "session_start", "user_prompt_submit", "pre_tool", "post_tool", "should_stop", "pre_compact", "session_end":
		return true
	default:
		return false
	}
}

func compiledToolNames(tools map[string]any) map[string]bool {
	names := make(map[string]bool)
	runtimes, _ := tools["toolRuntimes"].(map[string]any)
	for _, runtimeRaw := range runtimes {
		runtime, _ := runtimeRaw.(map[string]any)
		toolsRaw, _ := runtime["tools"].(map[string]any)
		for toolName := range toolsRaw {
			names[toolName] = true
		}
	}
	return names
}

func compiledMCPServerNames(mcps map[string]any) map[string]bool {
	names := make(map[string]bool)
	servers, _ := mcps["mcpServers"].(map[string]any)
	for serverName := range servers {
		names[serverName] = true
	}
	return names
}

func validateHookMatcher(slot, hookName, componentName string, hook map[string]any, toolNames, mcpServerNames map[string]bool) error {
	matcherRaw, ok := hook["matcher"]
	if !ok {
		return nil
	}
	matcher, ok := matcherRaw.(string)
	if !ok {
		return &AgentProfileError{fmt.Sprintf("hook %s.%s in component %s matcher must be a string", slot, hookName, componentName)}
	}
	if slot != "PreToolUse" && slot != "PostToolUse" && slot != "pre_tool" && slot != "post_tool" {
		return &AgentProfileError{fmt.Sprintf("hook %s.%s in component %s matcher is only valid for PreToolUse/PostToolUse", slot, hookName, componentName)}
	}
	for _, name := range strings.Split(matcher, "|") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if server, ok := mcpMatcherServer(name); ok {
			if !mcpServerNames[server] {
				return &AgentProfileError{fmt.Sprintf("hook %s.%s in component %s matcher references unknown MCP server %q", slot, hookName, componentName, server)}
			}
			continue
		}
		if !toolNames[name] {
			return &AgentProfileError{fmt.Sprintf("hook %s.%s in component %s matcher references unknown tool %q", slot, hookName, componentName, name)}
		}
	}
	return nil
}

func mcpMatcherServer(name string) (string, bool) {
	if !strings.HasPrefix(name, "mcp__") {
		return "", false
	}
	rest := strings.TrimPrefix(name, "mcp__")
	parts := strings.SplitN(rest, "__", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return "", false
	}
	return parts[0], true
}

func mergeMCPsJSON(target map[string]any, componentName, componentDir string) error {
	path := filepath.Join(componentDir, "mcps.json")
	payload, ok, err := readOptionalJSONObject(path)
	if err != nil || !ok {
		return err
	}
	servers, ok := payload["mcpServers"].(map[string]any)
	if !ok {
		return &AgentProfileError{fmt.Sprintf("component %s mcps.json must provide mcpServers object", componentName)}
	}
	targetServers := target["mcpServers"].(map[string]any)
	for _, name := range sortedMapKeys(servers) {
		if _, exists := targetServers[name]; exists {
			return &AgentProfileError{fmt.Sprintf("duplicate MCP server %q while compiling component %s", name, componentName)}
		}
		server, ok := servers[name].(map[string]any)
		if !ok {
			return &AgentProfileError{fmt.Sprintf("MCP server %s in component %s must be an object", name, componentName)}
		}
		normalized, err := normalizeComponentMCPServer(server, componentName, componentDir, "MCP server "+name)
		if err != nil {
			return err
		}
		normalized["component"] = componentName
		targetServers[name] = normalized
	}
	return nil
}

func normalizeComponentMCPServer(input map[string]any, componentName, componentDir, label string) (map[string]any, error) {
	out := make(map[string]any, len(input)+1)
	for key, value := range input {
		out[key] = value
	}

	transport := "stdio"
	if v, ok := out["type"]; ok {
		s, ok := v.(string)
		if !ok {
			return nil, &AgentProfileError{fmt.Sprintf("%s in component %s type must be a string", label, componentName)}
		}
		transport = strings.TrimSpace(s)
		if transport == "" {
			transport = "stdio"
		}
	}
	out["type"] = transport

	switch transport {
	case "stdio":
		for key := range out {
			switch key {
			case "type", "command", "args", "cwd", "env", "component":
			default:
				return nil, &AgentProfileError{fmt.Sprintf("%s in component %s contains unsupported field %q", label, componentName, key)}
			}
		}
		return normalizeComponentProcess(out, componentName, componentDir, label)
	case "http", "sse":
		for key := range out {
			switch key {
			case "type", "url", "headers", "component":
			default:
				return nil, &AgentProfileError{fmt.Sprintf("%s in component %s contains unsupported field %q", label, componentName, key)}
			}
		}
		url, ok := out["url"].(string)
		if !ok || strings.TrimSpace(url) == "" {
			return nil, &AgentProfileError{fmt.Sprintf("%s in component %s url must be non-empty", label, componentName)}
		}
		out["url"] = strings.TrimSpace(url)
		if v, ok := out["headers"]; ok {
			raw, ok := v.(map[string]any)
			if !ok {
				return nil, &AgentProfileError{fmt.Sprintf("%s in component %s headers must be an object of string values", label, componentName)}
			}
			headers := make(map[string]string)
			for key, value := range raw {
				s, ok := value.(string)
				if !ok {
					return nil, &AgentProfileError{fmt.Sprintf("%s in component %s headers.%s must be a string", label, componentName, key)}
				}
				headers[key] = s
			}
			out["headers"] = headers
		}
		return out, nil
	default:
		return nil, &AgentProfileError{fmt.Sprintf("%s in component %s type must be stdio, http, or sse", label, componentName)}
	}
}

func normalizeComponentProcess(input map[string]any, componentName, componentDir, label string) (map[string]any, error) {
	out := make(map[string]any, len(input)+1)
	for key, value := range input {
		out[key] = value
	}
	if command, ok := out["command"].(string); ok {
		out["command"] = normalizeComponentPath(command, componentDir)
	}
	if cwd, ok := out["cwd"].(string); ok && strings.TrimSpace(cwd) != "" {
		out["cwd"] = normalizeComponentPath(cwd, componentDir)
	}
	if strings.TrimSpace(fmt.Sprint(out["command"])) == "" {
		processType, _ := out["type"].(string)
		if processType == "" || processType == "stdio" || processType == "resident-jsonl" {
			return nil, &AgentProfileError{fmt.Sprintf("%s in component %s command must be non-empty", label, componentName)}
		}
	}
	return out, nil
}

func normalizeComponentPath(value, componentDir string) string {
	value = strings.TrimSpace(value)
	if value == "" || filepath.IsAbs(value) || !isExplicitRelativeProfilePath(value) {
		return value
	}
	return filepath.Clean(filepath.Join(componentDir, value))
}

func isExplicitRelativeProfilePath(value string) bool {
	return strings.HasPrefix(value, "./") || strings.HasPrefix(value, "../")
}

func readOptionalJSONObject(path string) (map[string]any, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, false, &AgentProfileError{fmt.Sprintf("%s must be a JSON object", path)}
	}
	if payload == nil {
		return nil, false, &AgentProfileError{fmt.Sprintf("%s must be a JSON object", path)}
	}
	return payload, true, nil
}

func writeJSONFile(path string, payload any) error {
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0644)
}

func sortedComponentNames(components map[string]string) []string {
	names := make([]string, 0, len(components))
	for name := range components {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func sortedMapKeys(values map[string]any) []string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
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

func renderPreloadedSkills(skills map[string]SkillDefinition) string {
	var b strings.Builder
	for _, name := range sortedSkillNames(skills) {
		skill := skills[name]
		if !skill.Preload || strings.TrimSpace(skill.Content) == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("<preloaded_skill>\n")
		b.WriteString("  <name>")
		b.WriteString(escapeXML(skill.Name))
		b.WriteString("</name>\n")
		b.WriteString("  <location>")
		b.WriteString(escapeXML(skill.Location))
		b.WriteString("</location>\n")
		b.WriteString("  <content><![CDATA[\n")
		b.WriteString(skill.Content)
		b.WriteString("\n]]></content>\n")
		b.WriteString("</preloaded_skill>\n")
	}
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
