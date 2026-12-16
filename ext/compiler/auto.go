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

	"relay/internal/profile"
)

type AutoConfig struct {
	WorkDir   string
	HomeDir   string
	ModelSpec string
	CacheRoot string
}

type userConfigFile struct {
	Provider *profile.ProviderConfig `json:"provider,omitempty"`
}

func DetectProvider(modelSpec, homeDir string) (profile.ProviderConfig, error) {
	var cfg profile.ProviderConfig

	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}
	if homeDir != "" {
		if raw, err := os.ReadFile(filepath.Join(homeDir, ".relay", "config.json")); err == nil {
			var uc userConfigFile
			if err := json.Unmarshal(raw, &uc); err == nil && uc.Provider != nil {
				cfg = *uc.Provider
			}
		}
	}

	specProto, specModel := parseModelSpec(modelSpec)
	if specProto != "" {
		cfg.Protocol = specProto
		cfg.BaseURL = ""
		cfg.APIKeyEnv = ""
		cfg.Modalities = nil
	}
	if specModel != "" {
		cfg.Model = specModel
		if specProto == "" {
			if inferred := inferProtocolFromModel(specModel); inferred != "" && inferred != cfg.Protocol {
				cfg.Protocol = inferred
				cfg.BaseURL = ""
				cfg.APIKeyEnv = ""
				cfg.Modalities = nil
			}
		}
	}

	if cfg.Protocol == "" {
		switch {
		case os.Getenv("ANTHROPIC_API_KEY") != "":
			cfg.Protocol = profile.ProtocolAnthropic
		case os.Getenv("OPENAI_API_KEY") != "":
			cfg.Protocol = profile.ProtocolOpenAIChat
		case os.Getenv("DEEPSEEK_API_KEY") != "":
			cfg.Protocol = profile.ProtocolOpenAIChat
			cfg.BaseURL = "https://api.deepseek.com"
			cfg.APIKeyEnv = "DEEPSEEK_API_KEY"
			if cfg.Model == "" {
				cfg.Model = "deepseek-chat"
			}
		default:
			return profile.ProviderConfig{}, fmt.Errorf("no provider configured: pass --profile, --model, set ANTHROPIC_API_KEY/OPENAI_API_KEY, or create ~/.relay/config.json")
		}
	}

	switch cfg.Protocol {
	case profile.ProtocolAnthropic:
		if cfg.BaseURL == "" {
			if u := strings.TrimSpace(os.Getenv("ANTHROPIC_BASE_URL")); u != "" {
				cfg.BaseURL = u
			} else {
				cfg.BaseURL = "https://api.anthropic.com"
			}
		}
		if cfg.APIKeyEnv == "" {
			cfg.APIKeyEnv = "ANTHROPIC_API_KEY"
		}
		if cfg.Model == "" {
			cfg.Model = "claude-sonnet-4-5"
		}
		if len(cfg.Modalities) == 0 {
			cfg.Modalities = []string{"text/*", "image/*"}
		}
	case profile.ProtocolOpenAIChat, profile.ProtocolOpenAIResponses:
		isDeepSeek := strings.HasPrefix(strings.ToLower(cfg.Model), "deepseek")
		if cfg.BaseURL == "" {
			if u := strings.TrimSpace(os.Getenv("OPENAI_BASE_URL")); u != "" {
				cfg.BaseURL = u
			} else if isDeepSeek && os.Getenv("DEEPSEEK_API_KEY") != "" {
				cfg.BaseURL = "https://api.deepseek.com"
			} else {
				cfg.BaseURL = "https://api.openai.com/v1"
			}
		}
		if cfg.APIKeyEnv == "" {
			if isDeepSeek && os.Getenv("DEEPSEEK_API_KEY") != "" {
				cfg.APIKeyEnv = "DEEPSEEK_API_KEY"
			} else {
				cfg.APIKeyEnv = "OPENAI_API_KEY"
			}
		}
		if cfg.Model == "" {
			cfg.Model = "gpt-4o"
		}
		if len(cfg.Modalities) == 0 && !isDeepSeek {
			cfg.Modalities = []string{"text/*", "image/*"}
		}
	default:
		return profile.ProviderConfig{}, fmt.Errorf("unsupported provider protocol %q", cfg.Protocol)
	}

	return cfg, nil
}

func parseModelSpec(spec string) (protocol, model string) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return "", ""
	}
	if p, m, ok := strings.Cut(spec, "/"); ok {
		switch strings.ToLower(strings.TrimSpace(p)) {
		case "anthropic":
			return profile.ProtocolAnthropic, strings.TrimSpace(m)
		case "openai", "openai_chat":
			return profile.ProtocolOpenAIChat, strings.TrimSpace(m)
		case "openai_responses", "responses":
			return profile.ProtocolOpenAIResponses, strings.TrimSpace(m)
		}
	}
	return "", spec
}

func inferProtocolFromModel(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.HasPrefix(m, "claude"):
		return profile.ProtocolAnthropic
	case strings.HasPrefix(m, "gpt-"), strings.HasPrefix(m, "o1"), strings.HasPrefix(m, "o3"), strings.HasPrefix(m, "o4"), strings.HasPrefix(m, "deepseek"):
		return profile.ProtocolOpenAIChat
	default:
		return ""
	}
}

// DiscoverContextAndSkills walks upward from workDir to the .git root (or filesystem root)
// and also checks ~/.relay/, returning ordered context files and skills directories.
func DiscoverContextAndSkills(workDir, homeDir string) (contextFiles []string, skillsDirs []string) {
	if workDir == "" {
		workDir = "."
	}
	absWork, err := filepath.Abs(workDir)
	if err != nil {
		absWork = workDir
	}
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}

	var dirs []string
	cur := absWork
	for {
		dirs = append(dirs, cur)
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	// Reverse so root-most comes first, project leaf overrides last.
	for i, j := 0, len(dirs)-1; i < j; i, j = i+1, j-1 {
		dirs[i], dirs[j] = dirs[j], dirs[i]
	}

	seenCtx := make(map[string]bool)
	seenSkills := make(map[string]bool)
	addCtx := func(p string) {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			if !seenCtx[p] {
				seenCtx[p] = true
				contextFiles = append(contextFiles, p)
			}
		}
	}
	addSkillDir := func(p string) {
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			if !seenSkills[p] {
				seenSkills[p] = true
				skillsDirs = append(skillsDirs, p)
			}
		}
	}

	if homeDir != "" {
		addCtx(filepath.Join(homeDir, ".relay", "AGENTS.md"))
		addSkillDir(filepath.Join(homeDir, ".relay", "skills"))
	}
	for _, d := range dirs {
		addCtx(filepath.Join(d, "AGENTS.md"))
		addCtx(filepath.Join(d, "CLAUDE.md"))
		addSkillDir(filepath.Join(d, ".relay", "skills"))
	}
	return contextFiles, skillsDirs
}

// BuildAuto compiles a zero-config frozen EffectiveProfile for coding-agent sessions
// and caches it under CacheRoot/<short-fingerprint>.
func BuildAuto(cfg AutoConfig) (BuildResult, error) {
	workDir := cfg.WorkDir
	if workDir == "" {
		workDir = "."
	}
	prov, err := DetectProvider(cfg.ModelSpec, cfg.HomeDir)
	if err != nil {
		return BuildResult{}, err
	}
	ctxFiles, skillDirs := DiscoverContextAndSkills(workDir, cfg.HomeDir)

	tmpSrc, err := os.MkdirTemp("", "relay-auto-src-*")
	if err != nil {
		return BuildResult{}, err
	}
	defer os.RemoveAll(tmpSrc)

	sm := SourceManifest{
		Version:  3,
		Name:     "relay-auto",
		Provider: &prov,
		Options:  &profile.Options{MaxTokens: 8192},
		ToolSets: []string{"fs", "shell", "pty", "subagent", "web"},
	}
	rawManifest, err := json.MarshalIndent(sm, "", "  ")
	if err != nil {
		return BuildResult{}, err
	}
	if err := os.WriteFile(filepath.Join(tmpSrc, "manifest.json"), rawManifest, 0644); err != nil {
		return BuildResult{}, err
	}
	const defaultSys = "You are Relay, a concise, accurate coding agent. Inspect files before editing, verify changes with tests, and keep responses direct.\n"
	if err := os.WriteFile(filepath.Join(tmpSrc, "system.md"), []byte(defaultSys), 0644); err != nil {
		return BuildResult{}, err
	}

	tmpOut, err := os.MkdirTemp("", "relay-auto-out-*")
	if err != nil {
		return BuildResult{}, err
	}
	defer os.RemoveAll(tmpOut)

	res, err := BuildWithOptions(tmpSrc, tmpOut, BuildOptions{
		ContextFiles: ctxFiles,
		SkillsDirs:   skillDirs,
	})
	if err != nil {
		return BuildResult{}, err
	}

	cacheRoot := cfg.CacheRoot
	if cacheRoot == "" {
		cacheRoot = filepath.Join(workDir, ".relay", "profiles")
	}
	return cacheCompiledProfile(tmpOut, res, cacheRoot)
}

// DeriveModelProfile creates a frozen EffectiveProfile derived from baseProfileDir
// with an updated model/provider configuration, preserving system.md, tools, and skills.
func DeriveModelProfile(baseProfileDir, modelSpec, cacheRoot, homeDir string) (BuildResult, error) {
	base, err := profile.Load(baseProfileDir)
	if err != nil {
		return BuildResult{}, err
	}
	specProto, specModel := parseModelSpec(modelSpec)
	if specModel == "" {
		return BuildResult{}, fmt.Errorf("model name is required")
	}
	prov := base.Manifest.Provider
	targetProto := specProto
	if targetProto == "" {
		targetProto = inferProtocolFromModel(specModel)
	}
	if targetProto != "" && targetProto != prov.Protocol {
		detected, err := DetectProvider(modelSpec, homeDir)
		if err != nil {
			return BuildResult{}, err
		}
		prov = detected
	} else {
		prov.Model = specModel
	}

	m := base.Manifest
	m.Provider = prov
	manifestBytes, err := profile.CanonicalJSON(m)
	if err != nil {
		return BuildResult{}, err
	}
	manifestBytes = append(manifestBytes, '\n')

	tmpOut, err := os.MkdirTemp("", "relay-model-out-*")
	if err != nil {
		return BuildResult{}, err
	}
	defer os.RemoveAll(tmpOut)

	if err := os.WriteFile(filepath.Join(tmpOut, "manifest.json"), manifestBytes, 0644); err != nil {
		return BuildResult{}, err
	}
	if base.System != "" {
		if err := os.WriteFile(filepath.Join(tmpOut, "system.md"), []byte(base.System+"\n"), 0644); err != nil {
			return BuildResult{}, err
		}
	}
	srcSkills := filepath.Join(base.Dir, "skills")
	if info, err := os.Stat(srcSkills); err == nil && info.IsDir() {
		if err := copyDir(srcSkills, filepath.Join(tmpOut, "skills")); err != nil {
			return BuildResult{}, err
		}
	}

	loaded, err := profile.Load(tmpOut)
	if err != nil {
		return BuildResult{}, err
	}
	if cacheRoot == "" {
		cacheRoot = filepath.Join(filepath.Dir(base.Dir))
	}
	return cacheCompiledProfile(tmpOut, BuildResult{OutDir: loaded.Dir, Fingerprint: loaded.Fingerprint}, cacheRoot)
}

func cacheCompiledProfile(srcOut string, res BuildResult, cacheRoot string) (BuildResult, error) {
	short := strings.TrimPrefix(res.Fingerprint, "sha256:")
	if len(short) > 16 {
		short = short[:16]
	}
	if short == "" {
		sum := sha256.Sum256([]byte(res.OutDir))
		short = hex.EncodeToString(sum[:8])
	}
	target := filepath.Join(cacheRoot, short)
	if existing, err := profile.Load(target); err == nil && existing.Fingerprint == res.Fingerprint {
		return BuildResult{OutDir: existing.Dir, Fingerprint: existing.Fingerprint}, nil
	}
	if err := os.MkdirAll(cacheRoot, 0755); err != nil {
		return BuildResult{}, err
	}
	_ = os.RemoveAll(target)
	if err := copyDir(srcOut, target); err != nil {
		return BuildResult{}, err
	}
	loaded, err := profile.Load(target)
	if err != nil {
		return BuildResult{}, err
	}
	return BuildResult{OutDir: loaded.Dir, Fingerprint: loaded.Fingerprint}, nil
}

func copyDir(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0644)
	})
}

// LatestSession returns the most recently modified valid session directory under sessionsRoot.
func LatestSession(sessionsRoot string) (string, error) {
	entries, err := os.ReadDir(sessionsRoot)
	if err != nil {
		return "", fmt.Errorf("no previous session found in %s", sessionsRoot)
	}
	type cand struct {
		path    string
		modTime int64
	}
	var cands []cand
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		dir := filepath.Join(sessionsRoot, ent.Name())
		var st os.FileInfo
		if s, err := os.Stat(filepath.Join(dir, "manifest.json")); err == nil {
			st = s
		} else if s, err := os.Stat(filepath.Join(dir, "records")); err == nil {
			st = s
		} else {
			continue
		}
		cands = append(cands, cand{path: dir, modTime: st.ModTime().UnixNano()})
	}
	if len(cands) == 0 {
		return "", fmt.Errorf("no previous session found in %s", sessionsRoot)
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].modTime > cands[j].modTime })
	return cands[0].path, nil
}
