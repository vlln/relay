package compiler

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"relay/ext/store"
	"relay/ext/toolschema"
	"relay/internal/profile"
)

type AutoConfig struct {
	WorkDir      string
	HomeDir      string
	ModelSpec    string
	Thinking     string // off | low | medium | high
	ToolSets     []string
	SystemPrompt string // optional override file path or inline text
	CacheRoot    string
}

// ParseThinking maps a CLI thinking level (off|low|medium|high) to L0 ReasoningOptions
// and a matching max_tokens floor (Anthropic requires max_tokens > budget_tokens).
func ParseThinking(level string) (*profile.ReasoningOptions, int, error) {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "", "off":
		return nil, 0, nil
	case "low":
		return &profile.ReasoningOptions{Enabled: true, Effort: "low", BudgetTokens: 2048}, 10240, nil
	case "medium":
		return &profile.ReasoningOptions{Enabled: true, Effort: "medium", BudgetTokens: 8192}, 16384, nil
	case "high":
		return &profile.ReasoningOptions{Enabled: true, Effort: "high", BudgetTokens: 16384}, 24576, nil
	default:
		return nil, 0, fmt.Errorf("invalid --thinking %q (supported: off, low, medium, high)", level)
	}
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
		protocol:   "anthropic",
		aliases:    []string{"anthropic"},
		prefixes:   []string{"claude"},
		apiKeyEnv:  "ANTHROPIC_API_KEY",
		baseURLEnv: "ANTHROPIC_BASE_URL",
		baseURL:    "https://api.anthropic.com",
		model:      "claude-sonnet-4-5",
		modalities: []string{"text/*", "image/*"},
	},
	{
		protocol:   "openai_chat",
		aliases:    []string{"deepseek"},
		prefixes:   []string{"deepseek"},
		apiKeyEnv:  "DEEPSEEK_API_KEY",
		baseURLEnv: "DEEPSEEK_BASE_URL",
		baseURL:    "https://api.deepseek.com",
		model:      "deepseek-chat",
		modalities: []string{"text/*"},
	},
	{
		protocol:   "openai_chat",
		aliases:    []string{"openai", "openai_chat"},
		prefixes:   []string{"gpt-", "o1", "o3", "o4"},
		apiKeyEnv:  "OPENAI_API_KEY",
		baseURLEnv: "OPENAI_BASE_URL",
		baseURL:    "https://api.openai.com/v1",
		model:      "gpt-4o",
		modalities: []string{"text/*", "image/*"},
	},
	{
		protocol:   "openai_responses",
		aliases:    []string{"openai_responses", "responses"},
		apiKeyEnv:  "OPENAI_API_KEY",
		baseURLEnv: "OPENAI_BASE_URL",
		baseURL:    "https://api.openai.com/v1",
		model:      "gpt-4o",
		modalities: []string{"text/*", "image/*"},
	},
	{
		protocol:   "google_genai",
		aliases:    []string{"gemini", "google", "google_genai"},
		prefixes:   []string{"gemini-"},
		apiKeyEnv:  "GEMINI_API_KEY",
		baseURLEnv: "GEMINI_BASE_URL",
		baseURL:    "https://generativelanguage.googleapis.com",
		model:      "gemini-2.5-pro",
		modalities: []string{"text/*", "image/*"},
	},
	{
		protocol:   "openai_chat",
		aliases:    []string{"openrouter"},
		apiKeyEnv:  "OPENROUTER_API_KEY",
		baseURLEnv: "OPENROUTER_BASE_URL",
		baseURL:    "https://openrouter.ai/api/v1",
		model:      "anthropic/claude-sonnet-4",
		modalities: []string{"text/*", "image/*"},
	},
}

func matchPreset(alias, model, protocol string) *providerPreset {
	al, ml := strings.ToLower(strings.TrimSpace(alias)), strings.ToLower(strings.TrimSpace(model))
	for i := range providerPresets {
		p := &providerPresets[i]
		if (al != "" && slices.Contains(p.aliases, al)) || slices.ContainsFunc(p.prefixes, func(pre string) bool { return ml != "" && strings.HasPrefix(ml, pre) }) {
			return p
		}
	}
	for i := range providerPresets {
		if protocol != "" && providerPresets[i].protocol == protocol {
			return &providerPresets[i]
		}
	}
	return nil
}

func lookupNamedProvider(providers map[string]ProviderConfig, name string) (ProviderConfig, bool) {
	if len(providers) == 0 || name == "" {
		return ProviderConfig{}, false
	}
	if p, ok := providers[name]; ok {
		return p, true
	}
	for k, v := range providers {
		if strings.EqualFold(k, name) {
			return v, true
		}
	}
	return ProviderConfig{}, false
}

func matchNamedProvider(providers map[string]ProviderConfig, spec string) (ProviderConfig, bool, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" || len(providers) == 0 {
		return ProviderConfig{}, false, nil
	}
	for _, sep := range []string{":", "/"} {
		if name, rest, ok := strings.Cut(spec, sep); ok {
			if np, found := lookupNamedProvider(providers, strings.TrimSpace(name)); found {
				rest = strings.TrimSpace(rest)
				if rest == "" {
					return ProviderConfig{}, true, fmt.Errorf("missing model name after %q in --model %q", name+sep, spec)
				}
				np.Model = rest
				return np, true, nil
			}
		}
	}
	if np, found := lookupNamedProvider(providers, spec); found {
		return np, true, nil
	}
	return ProviderConfig{}, false, nil
}

func isPresetBaseURL(baseURL string) bool {
	for i := range providerPresets {
		if baseURL == providerPresets[i].baseURL {
			return true
		}
	}
	return false
}

func splitModelSpec(spec string, allowLiteralSlash bool) (preset *providerPreset, hasAlias bool, model string, err error) {
	model = strings.TrimSpace(spec)
	if model == "" {
		return nil, false, "", nil
	}
	for _, sep := range []string{":", "/"} {
		if a, m, ok := strings.Cut(model, sep); ok {
			p := matchPreset(a, "", "")
			if p != nil {
				m = strings.TrimSpace(m)
				if m == "" {
					return nil, false, "", fmt.Errorf("missing model name after %q in --model %q", a+sep, spec)
				}
				return p, true, m, nil
			}
			if sep == "/" {
				if allowLiteralSlash {
					return nil, false, model, nil
				}
				return nil, false, "", fmt.Errorf("unknown provider prefix %q in --model %q (supported: anthropic, openai, openai_chat, openai_responses, responses, deepseek, gemini, openrouter)", a, spec)
			}
		}
	}
	return matchPreset("", model, ""), false, model, nil
}

// RelayHome returns the user-level relay directory.
// If homeDir is explicit, it returns filepath.Join(homeDir, ".relay").
// Otherwise it honors $RELAY_HOME if set, falling back to ~/.relay.
func RelayHome(homeDir string) string {
	if homeDir != "" {
		return filepath.Join(homeDir, ".relay")
	}
	if v := strings.TrimSpace(os.Getenv("RELAY_HOME")); v != "" {
		return filepath.Clean(v)
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return filepath.Join(h, ".relay")
	}
	return ""
}

type userConfigFile struct {
	Provider  *ProviderConfig           `json:"provider"`
	Providers map[string]ProviderConfig `json:"providers"`
	Thinking  string                    `json:"thinking"`
}

func loadUserConfigFile(homeDir string) (userConfigFile, string, error) {
	var uc userConfigFile
	rh := RelayHome(homeDir)
	if rh == "" {
		return uc, "", nil
	}
	cfgPath := filepath.Join(rh, "config.json")
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		if os.IsNotExist(err) {
			return uc, "", nil
		}
		return uc, cfgPath, fmt.Errorf("read %s: %w", cfgPath, err)
	}
	if uerr := json.Unmarshal(raw, &uc); uerr != nil {
		return uc, cfgPath, fmt.Errorf("parse %s: %w", cfgPath, uerr)
	}
	return uc, cfgPath, nil
}

func DetectProvider(modelSpec, homeDir string) (ProviderConfig, error) {
	var cfg ProviderConfig
	uc, _, err := loadUserConfigFile(homeDir)
	if err != nil {
		return ProviderConfig{}, err
	}
	if uc.Provider != nil {
		cfg = *uc.Provider
	}

	spec := strings.TrimSpace(modelSpec)
	var preset *providerPreset
	var hasAlias bool
	var model string
	namedCfg, matchedNamed, nerr := matchNamedProvider(uc.Providers, spec)
	if nerr != nil {
		return ProviderConfig{}, nerr
	}
	if matchedNamed {
		cfg = namedCfg
	}

	if !matchedNamed {
		hasCustomGateway := strings.TrimSpace(cfg.BaseURL) != ""
		preset, hasAlias, model, err = splitModelSpec(spec, hasCustomGateway)
		if err != nil {
			return ProviderConfig{}, err
		}
		if preset != nil {
			if hasAlias {
				cfg = ProviderConfig{Protocol: preset.protocol}
			} else if !hasCustomGateway && preset.protocol != cfg.Protocol {
				cfg = ProviderConfig{Protocol: preset.protocol}
			}
		}
		if model != "" {
			cfg.Model = model
		}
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
		return ProviderConfig{}, fmt.Errorf("no provider configured: set ANTHROPIC_API_KEY, OPENAI_API_KEY, DEEPSEEK_API_KEY, GEMINI_API_KEY, or OPENROUTER_API_KEY, pass --profile/--model, or create ~/.relay/config.json")
	}
	if preset == nil {
		preset = matchPreset("", cfg.Model, cfg.Protocol)
	}
	if preset == nil {
		return ProviderConfig{}, fmt.Errorf("unsupported provider protocol %q", cfg.Protocol)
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

// DiscoverContextAndSkills walks upward from workDir to .git root and checks RelayHome (RELAY_HOME or ~/.relay).
func DiscoverContextAndSkills(workDir, homeDir string) (contextFiles []string, skillsDirs []string) {
	if workDir == "" {
		workDir = "."
	}
	absWork, err := filepath.Abs(workDir)
	if err != nil {
		absWork = workDir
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
	userHome := homeDir
	if userHome == "" {
		userHome, _ = os.UserHomeDir()
	}
	if userHome != "" {
		addIf(&skillsDirs, true, filepath.Join(userHome, ".agents", "skills"))
	}
	if rh := RelayHome(homeDir); rh != "" {
		addIf(&contextFiles, false, filepath.Join(rh, "AGENTS.md"))
		addIf(&skillsDirs, true, filepath.Join(rh, "skills"))
	}
	for _, d := range dirs {
		addIf(&contextFiles, false, filepath.Join(d, "AGENTS.md"))
		addIf(&contextFiles, false, filepath.Join(d, "CLAUDE.md"))
		addIf(&skillsDirs, true, filepath.Join(d, ".agents", "skills"))
		addIf(&skillsDirs, true, filepath.Join(d, ".relay", "skills"))
	}
	return contextFiles, skillsDirs
}

// BuildAuto compiles a zero-config frozen EffectiveProfile and caches it under CacheRoot.
func ValidateToolSets(toolSets []string) error {
	for _, raw := range toolSets {
		for _, part := range strings.Split(raw, ",") {
			name := strings.TrimSpace(part)
			if name == "" {
				continue
			}
			if _, err := toolschema.Set(name); err != nil {
				return err
			}
		}
	}
	return nil
}

func BuildAuto(cfg AutoConfig) (BuildResult, error) {
	if err := ValidateToolSets(cfg.ToolSets); err != nil {
		return BuildResult{}, err
	}
	thinkingLevel := strings.TrimSpace(cfg.Thinking)
	if thinkingLevel == "" {
		if uc, cfgPath, uerr := loadUserConfigFile(cfg.HomeDir); uerr != nil {
			return BuildResult{}, uerr
		} else if strings.TrimSpace(uc.Thinking) != "" {
			thinkingLevel = uc.Thinking
			if _, _, perr := ParseThinking(thinkingLevel); perr != nil {
				return BuildResult{}, fmt.Errorf("%s: %w", cfgPath, perr)
			}
		}
	}
	reasoning, minMaxTokens, err := ParseThinking(thinkingLevel)
	if err != nil {
		return BuildResult{}, err
	}
	workDir := cfg.WorkDir
	if workDir == "" {
		workDir = "."
	}
	prov, err := DetectProvider(cfg.ModelSpec, cfg.HomeDir)
	if err != nil {
		return BuildResult{}, err
	}
	ctxFiles, skillDirs := DiscoverContextAndSkills(workDir, cfg.HomeDir)
	maxTokens := 8192
	if minMaxTokens > maxTokens {
		maxTokens = minMaxTokens
	}
	m := CompiledManifest{
		Version:  3,
		Name:     "relay-auto",
		Provider: prov,
		Options:  Options{MaxTokens: maxTokens, Reasoning: reasoning},
	}
	sysText, _, err := ResolveSystemPrompt(workDir, cfg.HomeDir, cfg.SystemPrompt)
	if err != nil {
		return BuildResult{}, err
	}
	sys := map[string]string{
		"00-system.md": sysText,
	}
	cacheRoot := cfg.CacheRoot
	if cacheRoot == "" {
		cacheRoot = filepath.Join(workDir, ".relay", "profiles")
	}
	toolSets := cfg.ToolSets
	if len(toolSets) == 0 {
		toolSets = []string{"pi"}
	}
	return buildAndCacheProfile(m, sys, toolSets, BuildOptions{
		ContextFiles: ctxFiles,
		SkillsDirs:   skillDirs,
	}, "", cacheRoot)
}

// DeriveModelProfile creates a frozen EffectiveProfile derived from baseProfileDir
// with an updated model/provider configuration, preserving system.md, tools, and skills.
func DeriveModelProfile(baseProfileDir, modelSpec, cacheRoot, homeDir string) (BuildResult, error) {
	base, err := store.LoadProfile(baseProfileDir)
	if err != nil {
		return BuildResult{}, err
	}
	spec := strings.TrimSpace(modelSpec)
	if spec == "" {
		return BuildResult{}, fmt.Errorf("model name is required")
	}
	var m CompiledManifest
	_ = json.Unmarshal(base.RawManifest, &m)
	m.Version = base.Manifest.Version
	m.Name = base.Manifest.Name
	m.Tools = base.Manifest.Tools
	prov := m.Provider
	isKnownPresetURL := isPresetBaseURL(prov.BaseURL)
	uc, _, _ := loadUserConfigFile(homeDir)
	if _, matchedNamed, nerr := matchNamedProvider(uc.Providers, spec); nerr != nil {
		return BuildResult{}, nerr
	} else if matchedNamed {
		if prov, err = DetectProvider(spec, homeDir); err != nil {
			return BuildResult{}, err
		}
	} else {
		hasCustomGateway := !isKnownPresetURL && strings.TrimSpace(prov.BaseURL) != ""
		preset, hasAlias, model, serr := splitModelSpec(spec, hasCustomGateway)
		if serr != nil {
			return BuildResult{}, serr
		}
		if model == "" {
			return BuildResult{}, fmt.Errorf("model name is required")
		}
		if preset != nil && (hasAlias || (!hasCustomGateway && (preset.protocol != prov.Protocol || (isKnownPresetURL && preset.baseURL != prov.BaseURL)))) {
			if prov, err = DetectProvider(spec, homeDir); err != nil {
				return BuildResult{}, err
			}
		} else {
			prov.Model = model
		}
	}
	m.Provider = prov
	sys := map[string]string{}
	if base.System != "" {
		sys["00-system.md"] = base.System
	}
	absBase, _ := filepath.Abs(baseProfileDir)
	if cacheRoot == "" {
		cacheRoot = filepath.Dir(absBase)
	}
	return buildAndCacheProfile(m, sys, nil, BuildOptions{}, filepath.Join(absBase, "skills"), cacheRoot)
}

// DeriveThinkingProfile derives a profile identical to baseProfileDir except for
// the reasoning effort level (off|low|medium|high) and required max_tokens floor.
func DeriveThinkingProfile(baseProfileDir, level, cacheRoot string) (BuildResult, string, error) {
	base, err := store.LoadProfile(baseProfileDir)
	if err != nil {
		return BuildResult{}, "", err
	}
	norm := strings.ToLower(strings.TrimSpace(level))
	if norm == "" {
		norm = "off"
	}
	reasoning, minMaxTokens, err := ParseThinking(norm)
	if err != nil {
		return BuildResult{}, "", err
	}
	var m CompiledManifest
	if err := json.Unmarshal(base.RawManifest, &m); err != nil {
		return BuildResult{}, "", err
	}
	m.Version = base.Manifest.Version
	m.Name = base.Manifest.Name
	m.Tools = base.Manifest.Tools
	m.Options.Reasoning = reasoning
	if minMaxTokens > m.Options.MaxTokens {
		m.Options.MaxTokens = minMaxTokens
	}
	sys := map[string]string{}
	if base.System != "" {
		sys["00-system.md"] = base.System
	}
	absBase, _ := filepath.Abs(baseProfileDir)
	if cacheRoot == "" {
		cacheRoot = filepath.Dir(absBase)
	}
	res, err := buildAndCacheProfile(m, sys, nil, BuildOptions{}, filepath.Join(absBase, "skills"), cacheRoot)
	return res, norm, err
}

func ShortFingerprint(fp string) string {
	s := strings.TrimPrefix(fp, "sha256:")
	if len(s) > 16 {
		s = s[:16]
	}
	return s
}

func buildAndCacheProfile(m CompiledManifest, sys map[string]string, toolSets []string, opts BuildOptions, extraSkillsDir, cacheRoot string) (BuildResult, error) {
	if err := os.MkdirAll(cacheRoot, 0755); err != nil {
		return BuildResult{}, err
	}
	tmpOut, err := os.MkdirTemp(cacheRoot, ".tmp-*")
	if err != nil {
		return BuildResult{}, err
	}
	defer os.RemoveAll(tmpOut)

	res, err := finalizeProfile(m, sys, make(map[string]skillMeta), toolSets, opts, tmpOut)
	if err != nil {
		return BuildResult{}, err
	}
	if info, err := os.Stat(extraSkillsDir); extraSkillsDir != "" && err == nil && info.IsDir() {
		if err := os.CopyFS(filepath.Join(tmpOut, "skills"), os.DirFS(extraSkillsDir)); err != nil {
			return BuildResult{}, err
		}
	}
	target := filepath.Join(cacheRoot, ShortFingerprint(res.Fingerprint))
	if existing, err := store.LoadProfile(target); err == nil && existing.Fingerprint == res.Fingerprint {
		absTarget, _ := filepath.Abs(target)
		return BuildResult{OutDir: absTarget, Fingerprint: existing.Fingerprint}, nil
	}
	if err := os.Rename(tmpOut, target); err != nil {
		if existing, lerr := store.LoadProfile(target); lerr == nil && existing.Fingerprint == res.Fingerprint {
			absTarget, _ := filepath.Abs(target)
			return BuildResult{OutDir: absTarget, Fingerprint: existing.Fingerprint}, nil
		}
		return BuildResult{}, err
	}
	loaded, err := store.LoadProfile(target)
	if err != nil {
		return BuildResult{}, err
	}
	absTarget, _ := filepath.Abs(target)
	return BuildResult{OutDir: absTarget, Fingerprint: loaded.Fingerprint}, nil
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
		st, err := os.Stat(filepath.Join(dir, "manifest.json"))
		if err != nil {
			st, err = os.Stat(filepath.Join(dir, "records"))
		}
		if err != nil {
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

// ModelOption describes an available model/provider choice for ACP configOptions.
type ModelOption struct {
	Value       string
	Name        string
	Description string
}

// ListModelChoices returns deduplicated model candidates configured in ~/.relay/config.json
// and built-in provider presets whose API key environment variable is currently set.
func ListModelChoices(homeDir string) []ModelOption {
	var out []ModelOption
	seen := make(map[string]bool)
	add := func(value, name, desc string) {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			return
		}
		seen[value] = true
		if name == "" {
			name = value
		}
		out = append(out, ModelOption{Value: value, Name: name, Description: desc})
	}

	if uc, _, err := loadUserConfigFile(homeDir); err == nil {
		if uc.Provider != nil && strings.TrimSpace(uc.Provider.Model) != "" {
			val := strings.TrimSpace(uc.Provider.Model)
			if p := strings.TrimSpace(uc.Provider.Protocol); p != "" && !strings.Contains(val, "/") {
				val = p + "/" + val
			}
			add(val, uc.Provider.Model, "Default configured provider")
		}
		if len(uc.Providers) > 0 {
			names := make([]string, 0, len(uc.Providers))
			for k := range uc.Providers {
				names = append(names, k)
			}
			sort.Strings(names)
			for _, k := range names {
				pc := uc.Providers[k]
				desc := pc.Protocol
				if pc.Model != "" {
					desc = pc.Model
					if pc.Protocol != "" {
						desc = pc.Protocol + " · " + pc.Model
					}
				}
				add(k, k, desc)
			}
		}
	}

	for i := range providerPresets {
		p := providerPresets[i]
		if p.apiKeyEnv != "" && strings.TrimSpace(os.Getenv(p.apiKeyEnv)) != "" {
			alias := p.protocol
			if len(p.aliases) > 0 {
				alias = p.aliases[0]
			}
			val := alias + "/" + p.model
			add(val, p.model, alias+" preset")
		}
	}
	return out
}
