// Package session provides the kernel session lifecycle: workspace layout,
// event log state management, tool registry, hook discovery, turn execution,
// and the main kernel engine.
package session

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"relay-go/internal/contracts"
)

const sessionLayoutVersion = 2

// Workspace is the physical sandbox for a session, managing the directory layout
// defined by the session layout specification.
type Workspace struct {
	SourceProfileDir string
	SessionDir       string

	ProfileDir               string
	KernelDir                string
	KernelLogFile            string
	KernelEventsFile         string
	LegacyKernelEventsFile   string
	KernelProviderStreamFile string
	KernelProviderLogFile    string
	SessionMetadataFile      string
	SessionLayoutFile        string
	SessionToolsDir          string
	PrivateDir               string
	SharedDir                string
	SystemFile               string
	ModelConfigFile          string
	ProfileComponentsDir     string
}

// NewWorkspace creates and initializes a session workspace on disk.
func NewWorkspace(profileDir, sessionDir string) (*Workspace, error) {
	var resolvedProfile string
	if profileDir != "" {
		var err error
		resolvedProfile, err = filepath.EvalSymlinks(profileDir)
		if err != nil {
			return nil, fmt.Errorf("resolve profile dir: %w", err)
		}
	}

	w := &Workspace{
		SourceProfileDir:         resolvedProfile,
		SessionDir:               sessionDir,
		ProfileDir:               filepath.Join(sessionDir, "profile"),
		KernelDir:                filepath.Join(sessionDir, "kernel"),
		KernelLogFile:            filepath.Join(sessionDir, "kernel.log"),
		KernelEventsFile:         filepath.Join(sessionDir, "events.jsonl"),
		LegacyKernelEventsFile:   filepath.Join(sessionDir, "kernel", "events.jsonl"),
		KernelProviderStreamFile: filepath.Join(sessionDir, "kernel", "provider-stream.jsonl"),
		KernelProviderLogFile:    filepath.Join(sessionDir, "kernel", "provider.err.log"),
		SessionMetadataFile:      filepath.Join(sessionDir, "session.json"),
		SessionLayoutFile:        filepath.Join(sessionDir, "kernel", "session-layout.json"),
		SessionToolsDir:          filepath.Join(sessionDir, "tools"),
		PrivateDir:               filepath.Join(sessionDir, "private"),
		SharedDir:                filepath.Join(sessionDir, "shared"),
		SystemFile:               filepath.Join(sessionDir, "profile", "system.md"),
		ModelConfigFile:          filepath.Join(sessionDir, "profile", "model.json"),
		ProfileComponentsDir:     filepath.Join(sessionDir, "profile", "components"),
	}

	if err := os.MkdirAll(w.SessionDir, 0755); err != nil {
		return nil, err
	}
	if profileDir == "" {
		if bound, err := w.bindProfileFromExistingMetadata(); err != nil {
			return nil, err
		} else if bound {
			w.bindProfilePaths(w.SourceProfileDir)
		}
	} else {
		w.bindProfilePaths(w.SourceProfileDir)
	}
	if err := w.ensureSessionProfile(); err != nil {
		return nil, err
	}
	if err := w.ensureLayout(); err != nil {
		return nil, err
	}
	if err := w.ensureSessionMetadata(); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *Workspace) bindProfilePaths(profileDir string) {
	w.ProfileDir = profileDir
	w.SystemFile = filepath.Join(profileDir, "system.md")
	w.ModelConfigFile = filepath.Join(profileDir, "model.json")
	w.ProfileComponentsDir = filepath.Join(profileDir, "components")
}

func (w *Workspace) bindProfileFromExistingMetadata() (bool, error) {
	data, err := os.ReadFile(w.SessionMetadataFile)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("session metadata is invalid: %w", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		return false, fmt.Errorf("session metadata is invalid")
	}
	ver, _ := payload["version"].(float64)
	if int(ver) != sessionLayoutVersion {
		return false, fmt.Errorf("unsupported session layout version; expected %d", sessionLayoutVersion)
	}
	effectiveProfile, _ := payload["effectiveProfile"].(string)
	effectiveProfileHash, _ := payload["effectiveProfileHash"].(string)
	if strings.TrimSpace(effectiveProfile) == "" && strings.TrimSpace(effectiveProfileHash) == "" {
		return false, fmt.Errorf("session metadata missing effective profile reference")
	}
	resolved, err := resolveEffectiveProfileReference(effectiveProfile, effectiveProfileHash)
	if err != nil {
		return false, fmt.Errorf("resolve effective profile from session metadata: %w", err)
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return false, fmt.Errorf("effective profile directory %s not found", resolved)
	}
	w.SourceProfileDir = resolved
	return true, nil
}

func resolveEffectiveProfileReference(effectiveProfile, effectiveProfileHash string) (string, error) {
	effectiveProfile = strings.TrimSpace(effectiveProfile)
	effectiveProfileHash = strings.TrimSpace(effectiveProfileHash)
	if effectiveProfile != "" && effectiveProfileHash != "" && filepath.Base(effectiveProfile) != effectiveProfileHash {
		return "", fmt.Errorf("effective profile path %s does not match hash %s", effectiveProfile, effectiveProfileHash)
	}
	if effectiveProfileHash != "" {
		if root := strings.TrimSpace(os.Getenv("RELAY_EFFECTIVE_PROFILE_ROOT")); root != "" {
			candidate := filepath.Join(root, effectiveProfileHash)
			if info, err := os.Stat(candidate); err == nil && info.IsDir() {
				return filepath.EvalSymlinks(candidate)
			}
		}
	}
	if effectiveProfile == "" {
		return "", fmt.Errorf("effective profile hash %s not found in cache", effectiveProfileHash)
	}
	return filepath.EvalSymlinks(effectiveProfile)
}

func (w *Workspace) ensureLayout() error {
	for _, path := range []string{
		w.KernelDir,
		w.SessionToolsDir,
		w.PrivateDir,
		w.SharedDir,
	} {
		if err := os.MkdirAll(path, 0755); err != nil {
			return err
		}
	}
	// Ensure discardable kernel diagnostics exist.
	for _, path := range []string{
		w.KernelLogFile,
		w.KernelProviderStreamFile,
	} {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0644)
		if err != nil {
			return err
		}
		f.Close()
	}
	return nil
}

func (w *Workspace) ensureSessionMetadata() error {
	if _, err := os.Stat(w.SessionMetadataFile); os.IsNotExist(err) {
		if _, legacyErr := os.Stat(w.SessionLayoutFile); legacyErr == nil {
			return w.validateLegacyLayoutMarker()
		}
		if w.SourceProfileDir == "" {
			return fmt.Errorf("session metadata missing; pre-v2 session layout is unsupported")
		}
		metadata := map[string]any{
			"version":   sessionLayoutVersion,
			"createdAt": time.Now().UTC().Format(time.RFC3339Nano),
		}
		if hash := filepath.Base(w.SourceProfileDir); hash != "" {
			metadata["effectiveProfileHash"] = hash
		}
		data, _ := json.MarshalIndent(metadata, "", "  ")
		return os.WriteFile(w.SessionMetadataFile, append(data, '\n'), 0644)
	}

	data, err := os.ReadFile(w.SessionMetadataFile)
	if err != nil {
		return fmt.Errorf("session metadata is invalid: %w", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		return fmt.Errorf("session metadata is invalid")
	}
	ver, _ := payload["version"].(float64)
	if int(ver) != sessionLayoutVersion {
		return fmt.Errorf("unsupported session layout version; expected %d", sessionLayoutVersion)
	}
	return nil
}

func (w *Workspace) validateLegacyLayoutMarker() error {
	data, err := os.ReadFile(w.SessionLayoutFile)
	if err != nil {
		return fmt.Errorf("session layout marker is invalid: %w", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		return fmt.Errorf("session layout marker is invalid")
	}
	ver, _ := payload["version"].(float64)
	if int(ver) != sessionLayoutVersion {
		return fmt.Errorf("unsupported session layout version; expected %d", sessionLayoutVersion)
	}
	w.KernelEventsFile = w.LegacyKernelEventsFile
	return nil
}

func (w *Workspace) ensureSessionProfile() error {
	if w.SourceProfileDir != "" && w.ProfileDir == w.SourceProfileDir {
		info, err := os.Stat(w.SourceProfileDir)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("profile directory %s not found", w.SourceProfileDir)
		}
		return nil
	}

	if _, err := os.Stat(w.SessionMetadataFile); err == nil {
		return nil
	}

	if target, err := os.Readlink(w.ProfileDir); err == nil {
		resolved, err := filepath.EvalSymlinks(w.ProfileDir)
		if err != nil {
			return err
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("session profile target %s is not a directory", resolved)
		}
		if w.SourceProfileDir != "" && resolved != w.SourceProfileDir {
			return fmt.Errorf("session profile already bound to %s (link target: %s), not %s", resolved, target, w.SourceProfileDir)
		}
		if w.SourceProfileDir == "" {
			w.SourceProfileDir = resolved
		}
		return nil
	}

	if _, err := os.Stat(w.ProfileDir); err == nil {
		return fmt.Errorf("session profile path %s must be a symlink", w.ProfileDir)
	}

	if w.SourceProfileDir == "" {
		return fmt.Errorf("session profile link %s not found", w.ProfileDir)
	}
	if info, err := os.Stat(w.SourceProfileDir); err != nil || !info.IsDir() {
		return fmt.Errorf("profile directory %s not found", w.SourceProfileDir)
	}

	return os.Symlink(w.SourceProfileDir, w.ProfileDir)
}

// KernelEventsArchiveFile returns a timestamped archive path for the events log.
func (w *Workspace) KernelEventsArchiveFile() string {
	return filepath.Join(w.KernelDir, fmt.Sprintf("events-%d.jsonl", time.Now().UnixMilli()))
}

// ComponentDirs returns sorted component directories under the profile.
func (w *Workspace) ComponentDirs() ([]string, error) {
	entries, err := os.ReadDir(w.ProfileComponentsDir)
	if err != nil {
		return nil, nil
	}
	var dirs []string
	for _, entry := range entries {
		if entry.IsDir() {
			dirs = append(dirs, filepath.Join(w.ProfileComponentsDir, entry.Name()))
		}
	}
	sort.Strings(dirs)
	return dirs, nil
}

// HookScripts discovers all hook processes registered for a given slot.
func (w *Workspace) HookScripts(slot string) ([]HookEntry, error) {
	var entries []HookEntry

	if _, err := os.Stat(filepath.Join(w.ProfileDir, "hooks.json")); err == nil {
		rootEntries, err := readHookScriptsFromFile(filepath.Join(w.ProfileDir, "hooks.json"), "profile", slot)
		if err != nil {
			return nil, err
		}
		entries = append(entries, rootEntries...)
	}

	componentDirs, err := w.ComponentDirs()
	if err != nil {
		return nil, nil
	}

	for _, componentDir := range componentDirs {
		componentEntries, err := readHookScriptsFromFile(filepath.Join(componentDir, "hooks.json"), "component "+filepath.Base(componentDir), slot)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		entries = append(entries, componentEntries...)
	}
	return entries, nil
}

func readHookScriptsFromFile(hooksFile, label, slot string) ([]HookEntry, error) {
	data, err := os.ReadFile(hooksFile)
	if err != nil {
		return nil, err
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("%s hooks.json must be a JSON object", label)
	}
	hooksRaw, ok := payload["hooks"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s hooks.json must provide hooks object", label)
	}
	var slotRaw any
	for _, candidate := range hookSlotAliases(slot) {
		if raw, ok := hooksRaw[candidate]; ok {
			slotRaw = raw
			break
		}
	}
	if slotRaw == nil {
		return nil, nil
	}
	slotHooks, ok := slotRaw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s hooks.%s must be an object", label, slot)
	}
	names := make([]string, 0, len(slotHooks))
	for name := range slotHooks {
		names = append(names, name)
	}
	sort.Strings(names)
	var entries []HookEntry
	for _, name := range names {
		entry, err := parseHookEntry(hooksFile, slot, name, slotHooks[name])
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].Order == entries[j].Order {
			return entries[i].Name < entries[j].Name
		}
		return entries[i].Order < entries[j].Order
	})
	return entries, nil
}

func hookSlotAliases(slot string) []string {
	switch slot {
	case HookUserPromptSubmit:
		return []string{HookUserPromptSubmit, "user_prompt_submit"}
	case HookPreTool:
		return []string{HookPreTool, "pre_tool"}
	case HookPostTool:
		return []string{HookPostTool, "post_tool"}
	case HookShouldStop:
		return []string{HookShouldStop, "should_stop"}
	case HookPreCompact:
		return []string{HookPreCompact, "pre_compact"}
	case HookSessionStart:
		return []string{HookSessionStart, "session_start"}
	case HookSessionEnd:
		return []string{HookSessionEnd, "session_end"}
	default:
		return []string{slot}
	}
}

func parseHookEntry(configPath, slot, name string, raw any) (HookEntry, error) {
	obj, ok := raw.(map[string]any)
	if !ok {
		return HookEntry{}, fmt.Errorf("hook %s.%s must be an object", slot, name)
	}
	processObj := make(map[string]any)
	for key, value := range obj {
		switch key {
		case "type", "command", "args", "cwd", "env":
			processObj[key] = value
		case "timeoutSec", "onFail", "component", "order", "matcher":
		default:
			return HookEntry{}, fmt.Errorf("hook %s.%s contains unsupported field %q", slot, name, key)
		}
	}
	spec, err := contracts.ParseProcessSpecObject(processObj, "hook "+slot+"."+name)
	if err != nil {
		return HookEntry{}, err
	}
	timeout := DefaultHookTimeoutSec
	if v, ok := obj["timeoutSec"]; ok {
		t, ok := toFloat64(v)
		if !ok || t <= 0 {
			return HookEntry{}, fmt.Errorf("hook %s.%s timeoutSec must be a positive number", slot, name)
		}
		timeout = t
	}
	onFail := DefaultHookOnFail
	if v, ok := obj["onFail"]; ok {
		s, ok := v.(string)
		if !ok || (s != "ignore" && s != "block") {
			return HookEntry{}, fmt.Errorf("hook %s.%s onFail must be ignore or block", slot, name)
		}
		onFail = s
	}
	order := 0
	if v, ok := obj["order"]; ok {
		n, ok := toInt(v)
		if !ok || n < 0 {
			return HookEntry{}, fmt.Errorf("hook %s.%s order must be a non-negative integer", slot, name)
		}
		order = n
	}
	matcher := ""
	if v, ok := obj["matcher"]; ok {
		s, ok := v.(string)
		if !ok {
			return HookEntry{}, fmt.Errorf("hook %s.%s matcher must be a string", slot, name)
		}
		if slot != HookPreTool && slot != HookPostTool {
			return HookEntry{}, fmt.Errorf("hook %s.%s matcher is only supported for PreToolUse/PostToolUse", slot, name)
		}
		matcher = strings.TrimSpace(s)
	}
	return HookEntry{
		Name:    name,
		BaseDir: filepath.Dir(configPath),
		Process: spec,
		OnFail:  onFail,
		Timeout: timeout,
		Order:   order,
		Matcher: matcher,
	}, nil
}

// ToolKernelDir returns the kernel-owned directory for a tool runtime.
func (w *Workspace) ToolKernelDir(name string) string {
	path := filepath.Join(w.SessionToolsDir, name, "kernel")
	os.MkdirAll(path, 0755)
	return path
}

func (w *Workspace) ToolKernelDirFor(def *ToolPackageDefinition) string {
	path := filepath.Join(w.ComponentPrivateDir(def.ComponentName()), "tools", def.Name, "kernel")
	os.MkdirAll(path, 0755)
	return path
}

// ToolRuntimeDir returns the runtime-owned directory for a tool runtime.
func (w *Workspace) ToolRuntimeDir(name string) string {
	path := filepath.Join(w.SessionToolsDir, name, "runtime")
	os.MkdirAll(path, 0755)
	return path
}

func (w *Workspace) ToolRuntimeDirFor(def *ToolPackageDefinition) string {
	path := filepath.Join(w.ComponentPrivateDir(def.ComponentName()), "tools", def.Name, "runtime")
	os.MkdirAll(path, 0755)
	return path
}

func (w *Workspace) ComponentPrivateDir(component string) string {
	if component == "" {
		component = "_unknown"
	}
	path := filepath.Join(w.PrivateDir, component)
	os.MkdirAll(path, 0755)
	return path
}

// ToolKernelStreamFile returns the path to the kernel-owned stream file for a tool.
func (w *Workspace) ToolKernelStreamFile(name string) string {
	path := filepath.Join(w.ToolKernelDir(name), "stream.jsonl")
	f, _ := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0644)
	if f != nil {
		f.Close()
	}
	return path
}

func (w *Workspace) ToolKernelStreamFileFor(def *ToolPackageDefinition) string {
	path := filepath.Join(w.ToolKernelDirFor(def), "stream.jsonl")
	f, _ := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0644)
	if f != nil {
		f.Close()
	}
	return path
}

// ToolKernelHistoryFile returns the path to the kernel-owned history file for a tool.
func (w *Workspace) ToolKernelHistoryFile(name string) string {
	path := filepath.Join(w.ToolKernelDir(name), "history.jsonl")
	f, _ := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0644)
	if f != nil {
		f.Close()
	}
	return path
}

func (w *Workspace) ToolKernelHistoryFileFor(def *ToolPackageDefinition) string {
	path := filepath.Join(w.ToolKernelDirFor(def), "history.jsonl")
	f, _ := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0644)
	if f != nil {
		f.Close()
	}
	return path
}

// ToolRuntimeArtifactDir returns the artifact directory for a tool runtime.
func (w *Workspace) ToolRuntimeArtifactDir(name string) string {
	path := filepath.Join(w.ToolRuntimeDir(name), "artifacts")
	os.MkdirAll(path, 0755)
	return path
}

func (w *Workspace) ToolRuntimeArtifactDirFor(def *ToolPackageDefinition) string {
	path := filepath.Join(w.ToolRuntimeDirFor(def), "artifacts")
	os.MkdirAll(path, 0755)
	return path
}

func (w *Workspace) MCPKernelDirFor(def *MCPServerDefinition) string {
	path := filepath.Join(w.ComponentPrivateDir(def.ComponentName()), "mcps", def.Name, "kernel")
	os.MkdirAll(path, 0755)
	return path
}

func (w *Workspace) MCPRuntimeDirFor(def *MCPServerDefinition) string {
	path := filepath.Join(w.ComponentPrivateDir(def.ComponentName()), "mcps", def.Name, "runtime")
	os.MkdirAll(path, 0755)
	return path
}

func (w *Workspace) MCPKernelStreamFileFor(def *MCPServerDefinition) string {
	path := filepath.Join(w.MCPKernelDirFor(def), "stream.jsonl")
	f, _ := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0644)
	if f != nil {
		f.Close()
	}
	return path
}

func (w *Workspace) MCPKernelHistoryFileFor(def *MCPServerDefinition) string {
	path := filepath.Join(w.MCPKernelDirFor(def), "history.jsonl")
	f, _ := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0644)
	if f != nil {
		f.Close()
	}
	return path
}

func (w *Workspace) MCPRuntimeArtifactDirFor(def *MCPServerDefinition) string {
	path := filepath.Join(w.MCPRuntimeDirFor(def), "artifacts")
	os.MkdirAll(path, 0755)
	return path
}
