package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"relay/ext/compiler"
	"relay/ext/provider"
	"relay/ext/store"
	"relay/internal/profile"
	"relay/internal/trace"
)

const (
	// ModeAsk prompts the host/user before executing side-effecting tools.
	ModeAsk = "ask"
	// ModeAuto auto-approves tool calls without prompting.
	ModeAuto = "auto"

	// DefaultContextWindow is the fallback context window reported when a profile
	// does not declare an explicit model window size.
	DefaultContextWindow int64 = 200000

	sessionMetaFile = ".meta.json"
)

// ThinkingLevels lists the canonical reasoning effort levels from lowest to highest.
var ThinkingLevels = []string{"off", "low", "medium", "high"}

// NormalizeMode validates and normalizes an approval mode string ("ask" or "auto").
func NormalizeMode(raw string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	switch mode {
	case ModeAsk, ModeAuto:
		return mode, nil
	default:
		return "", fmt.Errorf("unsupported mode %q (supported: %s, %s)", raw, ModeAsk, ModeAuto)
	}
}

// TotalTokens returns the total token footprint for a turn (input + output + cache).
func (r TurnResult) TotalTokens() int64 {
	return int64(r.InTokens + r.OutTokens + r.CacheReadTokens + r.CacheWriteTokens)
}

// ProfileMeta summarizes the active model, thinking level, and context window of a profile.
type ProfileMeta struct {
	Protocol      string
	Model         string
	ModelID       string
	Thinking      string
	ContextWindow int64
}

// InspectProfileStrict loads a profile directory and returns its resolved metadata.
func InspectProfileStrict(profileDir string) (ProfileMeta, error) {
	prof, err := store.LoadProfile(profileDir)
	if err != nil {
		return ProfileMeta{}, err
	}
	return profileMetaFromLoaded(prof), nil
}

// InspectProfile returns resolved profile metadata, falling back to fallbackModel and
// fallbackThinking when the profile directory cannot be loaded or omits a field.
func InspectProfile(profileDir, fallbackModel, fallbackThinking string) ProfileMeta {
	meta := ProfileMeta{
		ModelID:       strings.TrimSpace(fallbackModel),
		Thinking:      strings.ToLower(strings.TrimSpace(fallbackThinking)),
		ContextWindow: DefaultContextWindow,
	}
	if prof, err := store.LoadProfile(profileDir); err == nil {
		loaded := profileMetaFromLoaded(prof)
		meta.Protocol = loaded.Protocol
		meta.Model = loaded.Model
		if meta.ModelID == "" && loaded.ModelID != "" {
			meta.ModelID = loaded.ModelID
		}
		if loaded.Thinking != "" {
			meta.Thinking = loaded.Thinking
		}
		meta.ContextWindow = loaded.ContextWindow
	}
	if meta.Thinking == "" {
		meta.Thinking = "off"
	}
	return meta
}

func profileMetaFromLoaded(prof *profile.EffectiveProfile) ProfileMeta {
	meta := ProfileMeta{
		Model:         strings.TrimSpace(prof.Manifest.Provider.Model),
		Thinking:      "off",
		ContextWindow: DefaultContextWindow,
	}
	var cm compiler.CompiledManifest
	hasCM := json.Unmarshal(prof.RawManifest, &cm) == nil
	if proto := strings.TrimSpace(provider.ParseTransport(prof.RawManifest).Protocol); proto != "" {
		meta.Protocol = proto
	} else if hasCM {
		meta.Protocol = strings.TrimSpace(cm.Provider.Protocol)
	}
	if hasCM && cm.Provider.ContextWindow > 0 {
		meta.ContextWindow = cm.Provider.ContextWindow
	}
	if meta.Model != "" {
		if meta.Protocol != "" && !strings.Contains(meta.Model, "/") {
			meta.ModelID = meta.Protocol + "/" + meta.Model
		} else {
			meta.ModelID = meta.Model
		}
	}
	if r := prof.Manifest.Options.Reasoning; r != nil && r.Enabled {
		if eff := strings.ToLower(strings.TrimSpace(r.Effort)); eff != "" {
			meta.Thinking = eff
		} else {
			meta.Thinking = "on"
		}
	}
	return meta
}

// DeriveModel derives a new profile directory with an updated model specification.
func DeriveModel(baseProfileDir, modelSpec, cacheRoot, homeDir string) (compiler.BuildResult, error) {
	return compiler.DeriveModelProfile(baseProfileDir, modelSpec, cacheRoot, homeDir)
}

// DeriveThinking derives a new profile directory with an updated reasoning/thinking level.
func DeriveThinking(baseProfileDir, level, cacheRoot string) (compiler.BuildResult, string, error) {
	return compiler.DeriveThinkingProfile(baseProfileDir, level, cacheRoot)
}

// ForkInPlace atomically forks sessDir onto a newly prepared profile while preserving the
// same session directory path and session history. On any failure, it rolls back the
// directory swap and restarts the previous RPC backend via rollbackRPC.
func ForkInPlace(
	sessDir string,
	prepareProfile func(stagingDir string) (string, error),
	stopRPC func(),
	startRPC func(activeProfileDir string) error,
	rollbackRPC func(),
) (string, error) {
	stagingDir := sessDir + ".switch." + store.NewID()
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		return "", fmt.Errorf("create staging dir: %w", err)
	}
	cleanupStaging := true
	defer func() {
		if cleanupStaging {
			_ = os.RemoveAll(stagingDir)
		}
	}()

	finalProfDir, err := prepareProfile(stagingDir)
	if err != nil {
		return "", fmt.Errorf("prepare derived profile: %w", err)
	}

	if stopRPC != nil {
		stopRPC()
	}

	if _, err := store.Fork(sessDir, stagingDir, "", finalProfDir, true); err != nil {
		if rollbackRPC != nil {
			rollbackRPC()
		}
		return "", fmt.Errorf("fork session to updated profile: %w", err)
	}

	backupDir := sessDir + ".backup." + store.NewID()
	if err := os.Rename(sessDir, backupDir); err != nil {
		if rollbackRPC != nil {
			rollbackRPC()
		}
		return "", fmt.Errorf("backup session dir: %w", err)
	}
	if err := os.Rename(stagingDir, sessDir); err != nil {
		_ = os.Rename(backupDir, sessDir)
		if rollbackRPC != nil {
			rollbackRPC()
		}
		return "", fmt.Errorf("swap session dir: %w", err)
	}
	cleanupStaging = false

	activeProfDir := finalProfDir
	if strings.HasPrefix(finalProfDir, stagingDir) {
		activeProfDir = filepath.Join(sessDir, strings.TrimPrefix(finalProfDir, stagingDir))
	}

	if err := startRPC(activeProfDir); err != nil {
		_ = os.RemoveAll(sessDir)
		_ = os.Rename(backupDir, sessDir)
		if rollbackRPC != nil {
			rollbackRPC()
		}
		return "", fmt.Errorf("restart session rpc: %w", err)
	}
	_ = os.RemoveAll(backupDir)
	return activeProfDir, nil
}

// SessionMeta holds optional Layer 2 metadata persisted alongside a session directory.
type SessionMeta struct {
	CWD   string `json:"cwd,omitempty"`
	Title string `json:"title,omitempty"`
}

// SaveSessionMeta updates optional metadata stored in <sessDir>/.meta.json.
// Non-empty cwd or title fields overwrite existing values; empty fields preserve them.
func SaveSessionMeta(sessDir, cwd, title string) error {
	meta := LoadSessionMeta(sessDir)
	changed := false
	if c := strings.TrimSpace(cwd); c != "" {
		if abs, err := filepath.Abs(c); err == nil {
			c = abs
		}
		if meta.CWD != c {
			meta.CWD = c
			changed = true
		}
	}
	if t := strings.TrimSpace(title); t != "" && meta.Title != t {
		meta.Title = ClipRunes(strings.Join(strings.Fields(t), " "), 80)
		changed = true
	}
	if !changed {
		return nil
	}
	b, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(sessDir, sessionMetaFile), append(b, '\n'), 0o644)
}

// LoadSessionMeta reads optional metadata from <sessDir>/.meta.json if present.
func LoadSessionMeta(sessDir string) SessionMeta {
	var meta SessionMeta
	if b, err := os.ReadFile(filepath.Join(sessDir, sessionMetaFile)); err == nil {
		_ = json.Unmarshal(b, &meta)
	}
	return meta
}

// SessionSummary describes a persisted session returned by ListSessions.
type SessionSummary struct {
	ID        string
	Path      string
	CWD       string
	Title     string
	UpdatedAt time.Time
}

// ListSessions returns persisted sessions under sessionsRoot ordered newest-first.
// When filterCWD is non-empty, only sessions whose recorded CWD matches filterCWD are returned.
func ListSessions(sessionsRoot, filterCWD string) ([]SessionSummary, error) {
	items, err := compiler.ListSessions(sessionsRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	wantCWD := strings.TrimSpace(filterCWD)
	if wantCWD != "" {
		if abs, err := filepath.Abs(wantCWD); err == nil {
			wantCWD = filepath.Clean(abs)
		} else {
			wantCWD = filepath.Clean(wantCWD)
		}
	}
	out := make([]SessionSummary, 0, len(items))
	for _, it := range items {
		meta := LoadSessionMeta(it.Path)
		cwd := meta.CWD
		if cwd != "" {
			cwd = filepath.Clean(cwd)
		}
		if wantCWD != "" && cwd != wantCWD {
			continue
		}
		title := meta.Title
		if title == "" {
			title = extractFirstUserTitle(it.Path)
		}
		out = append(out, SessionSummary{
			ID:        it.Name,
			Path:      it.Path,
			CWD:       cwd,
			Title:     title,
			UpdatedAt: it.ModTime,
		})
	}
	return out, nil
}

func extractFirstUserTitle(sessDir string) string {
	log, err := store.Open(sessDir)
	if err != nil {
		return ""
	}
	defer func() { _ = log.Close() }()
	req := log.Project(&profile.EffectiveProfile{})
	for _, m := range req.Messages {
		if m.Role != "user" {
			continue
		}
		for _, b := range m.Content {
			if b.Type == trace.BlockText && strings.TrimSpace(b.Text) != "" {
				return ClipRunes(strings.Join(strings.Fields(b.Text), " "), 80)
			}
		}
	}
	return ""
}

// ValidateSessionID rejects empty or path-traversing session identifiers.
func ValidateSessionID(sessionID string) error {
	if sessionID == "" || sessionID == "." || sessionID == ".." || strings.ContainsAny(sessionID, `/\`) {
		return fmt.Errorf("invalid sessionId %q", sessionID)
	}
	return nil
}

// DeleteSession removes a persisted session directory under sessionsRoot.
// Returns os.ErrNotExist if the session does not exist.
func DeleteSession(sessionsRoot, sessionID string) error {
	if err := ValidateSessionID(sessionID); err != nil {
		return err
	}
	sessDir := filepath.Join(sessionsRoot, sessionID)
	info, err := os.Stat(sessDir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return os.ErrNotExist
	}
	return os.RemoveAll(sessDir)
}
