package compiler

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"relay/internal/profile"
)

type AutoConfig struct {
	WorkDir   string
	HomeDir   string
	ModelSpec string
	CacheRoot string
}

type SessionInfo struct {
	Name    string
	Path    string
	ModTime time.Time
}

type providerPreset struct {
	protocol   string
	aliases    []string
	prefixes   []string
	apiKeyEnv  string
	baseURLEnv string
	baseURL    string
	model      string
	modalities []string
}

var providerPresets = []providerPreset{
	{
		protocol:   profile.ProtocolAnthropic,
		aliases:    []string{"anthropic"},
		prefixes:   []string{"claude"},
		apiKeyEnv:  "ANTHROPIC_API_KEY",
		baseURLEnv: "ANTHROPIC_BASE_URL",
		baseURL:    "https://api.anthropic.com",
		model:      "claude-sonnet-4-5",
		modalities: []string{"text/*", "image/*"},
	},
	{
		protocol:   profile.ProtocolOpenAIChat,
		aliases:    []string{"deepseek"},
		prefixes:   []string{"deepseek"},
		apiKeyEnv:  "DEEPSEEK_API_KEY",
		baseURL:    "https://api.deepseek.com",
		model:      "deepseek-chat",
		modalities: []string{"text/*"},
	},
	{
		protocol:   profile.ProtocolOpenAIChat,
		aliases:    []string{"openai", "openai_chat"},
		prefixes:   []string{"gpt-", "o1", "o3", "o4"},
		apiKeyEnv:  "OPENAI_API_KEY",
		baseURLEnv: "OPENAI_BASE_URL",
		baseURL:    "https://api.openai.com/v1",
		model:      "gpt-4o",
		modalities: []string{"text/*", "image/*"},
	},
	{
		protocol:   profile.ProtocolOpenAIResponses,
		aliases:    []string{"openai_responses", "responses"},
		apiKeyEnv:  "OPENAI_API_KEY",
		baseURLEnv: "OPENAI_BASE_URL",
		baseURL:    "https://api.openai.com/v1",
		model:      "gpt-4o",
		modalities: []string{"text/*", "image/*"},
	},
}

func matchPreset(alias, model, protocol string) *providerPreset {
	al, ml := strings.ToLower(strings.TrimSpace(alias)), strings.ToLower(strings.TrimSpace(model))
	for i := range providerPresets {
		p := &providerPresets[i]
		if al != "" && slices.Contains(p.aliases, al) {
			return p
		}
		for _, pre := range p.prefixes {
			if ml != "" && strings.HasPrefix(ml, pre) {
				return p
			}
		}
	}
	for i := range providerPresets {
		if protocol != "" && providerPresets[i].protocol == protocol {
			return &providerPresets[i]
		}
	}
	return nil
}

func DetectProvider(modelSpec, homeDir string) (profile.ProviderConfig, error) {
	var cfg profile.ProviderConfig
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}
	if raw, err := os.ReadFile(filepath.Join(homeDir, ".relay", "config.json")); err == nil && homeDir != "" {
		var uc struct {
			Provider *profile.ProviderConfig `json:"provider"`
		}
		if json.Unmarshal(raw, &uc) == nil && uc.Provider != nil {
			cfg = *uc.Provider
		}
	}

	alias, model := "", strings.TrimSpace(modelSpec)
	if a, m, ok := strings.Cut(model, "/"); ok {
		if p := matchPreset(a, "", ""); p != nil {
			alias, model = a, strings.TrimSpace(m)
		}
	}
	preset := matchPreset(alias, model, "")
	if preset != nil && (alias != "" || preset.protocol != cfg.Protocol) {
		cfg = profile.ProviderConfig{Protocol: preset.protocol}
	}
	if model != "" {
		cfg.Model = model
	}
	if cfg.Protocol == "" {
		for i := range providerPresets {
			if os.Getenv(providerPresets[i].apiKeyEnv) != "" {
				preset = &providerPresets[i]
				cfg.Protocol = preset.protocol
				break
			}
		}
	}
	if cfg.Protocol == "" {
		return profile.ProviderConfig{}, fmt.Errorf("no provider configured: pass --profile, --model, set ANTHROPIC_API_KEY/OPENAI_API_KEY, or create ~/.relay/config.json")
	}
	if preset == nil {
		preset = matchPreset("", cfg.Model, cfg.Protocol)
	}
	if preset == nil {
		return profile.ProviderConfig{}, fmt.Errorf("unsupported provider protocol %q", cfg.Protocol)
	}
	if cfg.BaseURL == "" {
		if preset.baseURLEnv != "" {
			cfg.BaseURL = strings.TrimSpace(os.Getenv(preset.baseURLEnv))
		}
		if cfg.BaseURL == "" {
			cfg.BaseURL = preset.baseURL
		}
	}
	if cfg.APIKeyEnv == "" {
		cfg.APIKeyEnv = preset.apiKeyEnv
	}
	if cfg.Model == "" {
		cfg.Model = preset.model
	}
	if len(cfg.Modalities) == 0 {
		cfg.Modalities = append([]string(nil), preset.modalities...)
	}
	return cfg, nil
}

// DiscoverContextAndSkills walks upward from workDir to .git root and checks ~/.relay/.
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
	for cur := absWork; ; {
		dirs = append(dirs, cur)
		parent := filepath.Dir(cur)
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil || parent == cur {
			break
		}
		cur = parent
	}
	slices.Reverse(dirs)

	seen := make(map[string]bool)
	addIf := func(dst *[]string, wantDir bool, p string) {
		if info, err := os.Stat(p); err == nil && info.IsDir() == wantDir && !seen[p] {
			seen[p] = true
			*dst = append(*dst, p)
		}
	}
	if homeDir != "" {
		addIf(&contextFiles, false, filepath.Join(homeDir, ".relay", "AGENTS.md"))
		addIf(&skillsDirs, true, filepath.Join(homeDir, ".relay", "skills"))
	}
	for _, d := range dirs {
		addIf(&contextFiles, false, filepath.Join(d, "AGENTS.md"))
		addIf(&contextFiles, false, filepath.Join(d, "CLAUDE.md"))
		addIf(&skillsDirs, true, filepath.Join(d, ".relay", "skills"))
	}
	return contextFiles, skillsDirs
}

// BuildAuto compiles a zero-config frozen EffectiveProfile and caches it under CacheRoot.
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
	merged := profile.Manifest{
		Version:  3,
		Name:     "relay-auto",
		Provider: prov,
		Options:  profile.Options{MaxTokens: 8192},
	}
	systemParts := map[string]string{
		"00-system.md": "You are Relay, a concise, accurate coding agent. Inspect files before editing, verify changes with tests, and keep responses direct.",
	}
	skills := make(map[string]skillMeta)
	tmpOut, err := os.MkdirTemp("", "relay-auto-out-*")
	if err != nil {
		return BuildResult{}, err
	}
	defer os.RemoveAll(tmpOut)
	res, err := finalizeProfile(merged, systemParts, skills, []string{"fs", "shell", "pty", "subagent", "web"}, BuildOptions{
		ContextFiles: ctxFiles,
		SkillsDirs:   skillDirs,
	}, tmpOut)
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
	spec := strings.TrimSpace(modelSpec)
	if spec == "" {
		return BuildResult{}, fmt.Errorf("model name is required")
	}
	prov := base.Manifest.Provider
	alias, model := "", spec
	if a, m, ok := strings.Cut(spec, "/"); ok {
		if matchPreset(a, "", "") != nil {
			alias, model = a, strings.TrimSpace(m)
		}
	}
	if p := matchPreset(alias, model, ""); p != nil && p.protocol != prov.Protocol {
		prov, err = DetectProvider(spec, homeDir)
		if err != nil {
			return BuildResult{}, err
		}
	} else {
		prov.Model = model
	}

	m := base.Manifest
	m.Provider = prov
	tmpOut, err := os.MkdirTemp("", "relay-model-out-*")
	if err != nil {
		return BuildResult{}, err
	}
	defer os.RemoveAll(tmpOut)
	systemParts := map[string]string{}
	if base.System != "" {
		systemParts["00-system.md"] = base.System
	}
	res, err := finalizeProfile(m, systemParts, nil, nil, BuildOptions{}, tmpOut)
	if err != nil {
		return BuildResult{}, err
	}
	if info, err := os.Stat(filepath.Join(base.Dir, "skills")); err == nil && info.IsDir() {
		if err := copyDir(filepath.Join(base.Dir, "skills"), filepath.Join(tmpOut, "skills")); err != nil {
			return BuildResult{}, err
		}
	}
	if cacheRoot == "" {
		cacheRoot = filepath.Dir(base.Dir)
	}
	return cacheCompiledProfile(tmpOut, res, cacheRoot)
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

// ListSessions returns valid session directories under sessionsRoot sorted newest-first.
func ListSessions(sessionsRoot string) ([]SessionInfo, error) {
	entries, err := os.ReadDir(sessionsRoot)
	if err != nil {
		return nil, err
	}
	var out []SessionInfo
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
		out = append(out, SessionInfo{Name: ent.Name(), Path: dir, ModTime: st.ModTime()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ModTime.After(out[j].ModTime) })
	return out, nil
}

// LatestSession returns the most recently modified valid session directory under sessionsRoot.
func LatestSession(sessionsRoot string) (string, error) {
	items, err := ListSessions(sessionsRoot)
	if err != nil || len(items) == 0 {
		return "", fmt.Errorf("no previous session found in %s", sessionsRoot)
	}
	return items[0].Path, nil
}
