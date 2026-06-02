// Package session provides the kernel session lifecycle: workspace layout,
// event log state management, tool registry, hook discovery, turn orchestration,
// and the main kernel engine.
package session

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"relay-go/internal/contracts"
)

const sessionLayoutVersion = 2

// Workspace is the physical sandbox for a session, managing the directory layout
// defined by the session layout specification.
type Workspace struct {
	SourceProfileDir string
	SessionDir       string

	ProfileDir           string
	KernelDir            string
	KernelLogFile        string
	KernelEventsFile     string
	SessionLayoutFile    string
	SessionToolsDir      string
	ProviderDir          string
	ProviderStreamFile   string
	SystemFile           string
	ProviderConfigFile   string
	ProfileComponentsDir string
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
		SourceProfileDir:     resolvedProfile,
		SessionDir:           sessionDir,
		ProfileDir:           filepath.Join(sessionDir, "profile"),
		KernelDir:            filepath.Join(sessionDir, "kernel"),
		KernelLogFile:        filepath.Join(sessionDir, "kernel", "kernel.log"),
		KernelEventsFile:     filepath.Join(sessionDir, "kernel", "events.jsonl"),
		SessionLayoutFile:    filepath.Join(sessionDir, "kernel", "session-layout.json"),
		SessionToolsDir:      filepath.Join(sessionDir, "tools"),
		ProviderDir:          filepath.Join(sessionDir, "provider"),
		ProviderStreamFile:   filepath.Join(sessionDir, "provider", "stream.jsonl"),
		SystemFile:           filepath.Join(sessionDir, "profile", "system.md"),
		ProviderConfigFile:   filepath.Join(sessionDir, "profile", "provider.json"),
		ProfileComponentsDir: filepath.Join(sessionDir, "profile", "components"),
	}

	if err := os.MkdirAll(w.SessionDir, 0755); err != nil {
		return nil, err
	}
	if err := w.ensureSessionProfile(); err != nil {
		return nil, err
	}
	if err := w.ensureLayout(); err != nil {
		return nil, err
	}
	if err := w.ensureLayoutMarker(); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *Workspace) ensureLayout() error {
	for _, path := range []string{
		w.KernelDir,
		w.SessionToolsDir,
		w.ProviderDir,
	} {
		if err := os.MkdirAll(path, 0755); err != nil {
			return err
		}
	}
	// Ensure stream.jsonl exists (transmission medium, retained)
	for _, path := range []string{
		w.ProviderStreamFile,
	} {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0644)
		if err != nil {
			return err
		}
		f.Close()
	}
	return nil
}

func (w *Workspace) ensureLayoutMarker() error {
	if _, err := os.Stat(w.SessionLayoutFile); os.IsNotExist(err) {
		if w.SourceProfileDir == "" {
			return fmt.Errorf("session layout marker missing; pre-v2 session layout is unsupported")
		}
		data, _ := json.MarshalIndent(map[string]any{"version": sessionLayoutVersion}, "", "  ")
		return os.WriteFile(w.SessionLayoutFile, append(data, '\n'), 0644)
	}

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
	return nil
}

func (w *Workspace) ensureSessionProfile() error {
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

	componentDirs, err := w.ComponentDirs()
	if err != nil {
		return nil, nil
	}

	for _, componentDir := range componentDirs {
		hooksFile := filepath.Join(componentDir, "hooks.json")
		data, err := os.ReadFile(hooksFile)
		if err != nil {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(data, &payload); err != nil {
			return nil, fmt.Errorf("component %s hooks.json must be a JSON object", filepath.Base(componentDir))
		}
		hooksRaw, ok := payload["hooks"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("component %s hooks.json must provide hooks object", filepath.Base(componentDir))
		}
		slotRaw, ok := hooksRaw[slot]
		if !ok {
			continue
		}
		slotHooks, ok := slotRaw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("component %s hooks.%s must be an object", filepath.Base(componentDir), slot)
		}
		names := make([]string, 0, len(slotHooks))
		for name := range slotHooks {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			entry, err := parseHookEntry(filepath.Join(componentDir, "hooks.json"), slot, name, slotHooks[name])
			if err != nil {
				return nil, err
			}
			entries = append(entries, entry)
		}
	}
	return entries, nil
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
		case "timeoutSec", "onFail":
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
	return HookEntry{
		Name:    name,
		BaseDir: filepath.Dir(configPath),
		Process: spec,
		OnFail:  onFail,
		Timeout: timeout,
	}, nil
}

// ToolKernelDir returns the kernel-owned directory for a tool runtime.
func (w *Workspace) ToolKernelDir(name string) string {
	path := filepath.Join(w.SessionToolsDir, name, "kernel")
	os.MkdirAll(path, 0755)
	return path
}

// ToolRuntimeDir returns the runtime-owned directory for a tool runtime.
func (w *Workspace) ToolRuntimeDir(name string) string {
	path := filepath.Join(w.SessionToolsDir, name, "runtime")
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

// ToolKernelHistoryFile returns the path to the kernel-owned history file for a tool.
func (w *Workspace) ToolKernelHistoryFile(name string) string {
	path := filepath.Join(w.ToolKernelDir(name), "history.jsonl")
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
