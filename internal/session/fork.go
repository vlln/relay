package session

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"relay/internal/contracts"
	"relay/internal/runtime"
	"relay/internal/storage"
)

type ForkResult struct {
	NewSessionID  string
	NewSessionDir string
	SourceEntryID string
	ActiveLeafID  string
	IDMap         map[string]string
}

func (e *KernelEngine) ForkSession(targetID string) (ForkResult, error) {
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		targetID = e.EventLog.ActiveLeafID()
	}
	if targetID == "" {
		return ForkResult{}, fmt.Errorf("cannot fork empty session")
	}
	if e.EventLog.EntryByID(targetID) == nil {
		return ForkResult{}, fmt.Errorf("entry %s not found", targetID)
	}

	profileSource, err := forkProfileSource(e.Workspace)
	if err != nil {
		return ForkResult{}, err
	}

	sessionsRoot := filepath.Dir(e.Workspace.SessionDir)
	newSessionID := runtime.NewUUID()
	newSessionDir := filepath.Join(sessionsRoot, newSessionID)
	if _, err := os.Stat(newSessionDir); err == nil {
		return ForkResult{}, fmt.Errorf("session %s already exists", newSessionID)
	} else if err != nil && !os.IsNotExist(err) {
		return ForkResult{}, fmt.Errorf("inspect fork session dir: %w", err)
	}

	if _, err := NewWorkspace(profileSource, newSessionDir); err != nil {
		return ForkResult{}, fmt.Errorf("create fork workspace: %w", err)
	}
	cwd, _ := os.Getwd()
	targetLog, err := storage.NewSessionStore(newSessionDir, newSessionID, cwd)
	if err != nil {
		return ForkResult{}, fmt.Errorf("create fork session store: %w", err)
	}
	if err := targetLog.SetLineage(&contracts.Lineage{
		ParentSession: e.Workspace.SessionDir,
		AtRecordID:    targetID,
	}); err != nil {
		return ForkResult{}, fmt.Errorf("write fork lineage: %w", err)
	}
	idMap, activeLeafID, err := e.EventLog.CopyPathTo(targetLog, targetID)
	if err != nil {
		return ForkResult{}, fmt.Errorf("copy fork path: %w", err)
	}
	return ForkResult{
		NewSessionID:  newSessionID,
		NewSessionDir: newSessionDir,
		SourceEntryID: targetID,
		ActiveLeafID:  activeLeafID,
		IDMap:         idMap,
	}, nil
}

func forkProfileSource(workspace *Workspace) (string, error) {
	if strings.TrimSpace(workspace.SourceProfileDir) != "" {
		return workspace.SourceProfileDir, nil
	}
	resolved, err := filepath.EvalSymlinks(workspace.ProfileDir)
	if err != nil {
		return "", fmt.Errorf("resolve session profile: %w", err)
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("profile directory %s not found", resolved)
	}
	return resolved, nil
}
