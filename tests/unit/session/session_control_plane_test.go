package session_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"relay/ext/compiler"
	"relay/ext/session"
	"relay/ext/store"
)

func TestSessionControlPlaneModesAndProfileInspection(t *testing.T) {
	if got, err := session.NormalizeMode(" ASK "); err != nil || got != session.ModeAsk {
		t.Fatalf("NormalizeMode(ASK) = (%q, %v)", got, err)
	}
	if got, err := session.NormalizeMode("auto"); err != nil || got != session.ModeAuto {
		t.Fatalf("NormalizeMode(auto) = (%q, %v)", got, err)
	}
	if _, err := session.NormalizeMode("yolo"); err == nil {
		t.Fatalf("expected error for unsupported mode")
	}

	res := session.TurnResult{InTokens: 100, OutTokens: 40, CacheReadTokens: 20, CacheWriteTokens: 10}
	if got := res.TotalTokens(); got != 170 {
		t.Fatalf("TotalTokens() = %d, want 170", got)
	}

	workDir := t.TempDir()
	relayHome := t.TempDir()
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("RELAY_HOME", relayHome)

	built, err := compiler.BuildAuto(compiler.AutoConfig{
		WorkDir:   workDir,
		ModelSpec: "openai/gpt-4o",
		Thinking:  "low",
		ToolSets:  []string{"fs"},
	})
	if err != nil {
		t.Fatalf("BuildAuto: %v", err)
	}

	meta, err := session.InspectProfileStrict(built.OutDir)
	if err != nil {
		t.Fatalf("InspectProfileStrict: %v", err)
	}
	if meta.Protocol != "openai_chat" || meta.Model != "gpt-4o" || meta.ModelID != "openai_chat/gpt-4o" || meta.Thinking != "low" {
		t.Fatalf("unexpected ProfileMeta: %+v", meta)
	}

	cacheRoot := filepath.Join(workDir, ".relay", "profiles")
	thinkBuilt, norm, err := session.DeriveThinking(built.OutDir, "high", cacheRoot)
	if err != nil || norm != "high" {
		t.Fatalf("DeriveThinking: norm=%q err=%v", norm, err)
	}
	meta2 := session.InspectProfile(thinkBuilt.OutDir, "", "")
	if meta2.Thinking != "high" || meta2.ModelID != "openai_chat/gpt-4o" {
		t.Fatalf("unexpected derived thinking meta: %+v", meta2)
	}

	modBuilt, err := session.DeriveModel(thinkBuilt.OutDir, "openai/gpt-4o-mini", cacheRoot, relayHome)
	if err != nil {
		t.Fatalf("DeriveModel: %v", err)
	}
	meta3 := session.InspectProfile(modBuilt.OutDir, "", "")
	if meta3.ModelID != "openai_chat/gpt-4o-mini" || meta3.Thinking != "high" {
		t.Fatalf("unexpected derived model meta: %+v", meta3)
	}
}

func TestSessionControlPlaneMetadataListAndDelete(t *testing.T) {
	sessionsRoot := t.TempDir()
	cwdA := t.TempDir()
	cwdB := t.TempDir()

	// Create two valid session directories.
	s1Dir := filepath.Join(sessionsRoot, "sess_old")
	s2Dir := filepath.Join(sessionsRoot, "sess_new")
	for _, dir := range []string{s1Dir, s2Dir} {
		l, err := store.OpenOrCreate(dir, filepath.Base(dir), "fp-test")
		if err != nil {
			t.Fatalf("store.Create(%s): %v", dir, err)
		}
		_ = l.Close()
	}

	if err := session.SaveSessionMeta(s1Dir, cwdA, "First prompt title"); err != nil {
		t.Fatalf("SaveSessionMeta s1: %v", err)
	}
	if err := session.SaveSessionMeta(s2Dir, cwdB, "Second prompt title"); err != nil {
		t.Fatalf("SaveSessionMeta s2: %v", err)
	}

	// Ensure deterministic newest-first ordering via mtime.
	tOld := time.Now().Add(-2 * time.Minute)
	tNew := time.Now().Add(-1 * time.Minute)
	_ = os.Chtimes(filepath.Join(s1Dir, "manifest.json"), tOld, tOld)
	_ = os.Chtimes(s1Dir, tOld, tOld)
	_ = os.Chtimes(filepath.Join(s2Dir, "manifest.json"), tNew, tNew)
	_ = os.Chtimes(s2Dir, tNew, tNew)

	all, err := session.ListSessions(sessionsRoot, "")
	if err != nil {
		t.Fatalf("ListSessions all: %v", err)
	}
	if len(all) != 2 || all[0].ID != "sess_new" || all[1].ID != "sess_old" {
		t.Fatalf("expected [sess_new, sess_old], got %+v", all)
	}
	if all[0].Title != "Second prompt title" || all[1].Title != "First prompt title" {
		t.Fatalf("unexpected titles: %+v", all)
	}

	onlyA, err := session.ListSessions(sessionsRoot, cwdA)
	if err != nil {
		t.Fatalf("ListSessions cwdA: %v", err)
	}
	if len(onlyA) != 1 || onlyA[0].ID != "sess_old" {
		t.Fatalf("expected only sess_old for cwdA, got %+v", onlyA)
	}

	if err := session.ValidateSessionID("../escape"); err == nil {
		t.Fatalf("expected ValidateSessionID to reject path traversal")
	}
	if err := session.DeleteSession(sessionsRoot, "sess_old"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if err := session.DeleteSession(sessionsRoot, "sess_old"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist deleting missing session, got %v", err)
	}
}

func TestSessionControlPlaneCustomContextWindow(t *testing.T) {
	home := t.TempDir()
	relayDir := filepath.Join(home, ".relay")
	if err := os.MkdirAll(relayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgJSON := `{
  "provider": {
    "protocol": "openai_chat",
    "api_key_env": "GW_KEY",
    "model": "gpt-6.1-sol",
    "context_window": 1000000,
    "modalities": ["text/*", "image/*"]
  },
  "providers": {
    "local": {
      "protocol": "openai_chat",
      "api_key_env": "LOCAL_KEY",
      "model": "qwen3-coder",
      "context_window": 65536
    }
  }
}`
	if err := os.WriteFile(filepath.Join(relayDir, "config.json"), []byte(cfgJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	workDir := t.TempDir()
	built, err := compiler.BuildAuto(compiler.AutoConfig{
		WorkDir:  workDir,
		HomeDir:  home,
		ToolSets: []string{"fs"},
	})
	if err != nil {
		t.Fatalf("BuildAuto default provider: %v", err)
	}
	meta := session.InspectProfile(built.OutDir, "", "")
	if meta.ContextWindow != 1000000 {
		t.Fatalf("expected custom context_window=1000000, got %d", meta.ContextWindow)
	}

	// Switching to a named provider picks up its own context_window.
	cacheRoot := filepath.Join(workDir, ".relay", "profiles")
	derived, err := session.DeriveModel(built.OutDir, "local:qwen3-coder", cacheRoot, home)
	if err != nil {
		t.Fatalf("DeriveModel named provider: %v", err)
	}
	metaLocal := session.InspectProfile(derived.OutDir, "", "")
	if metaLocal.ContextWindow != 65536 {
		t.Fatalf("expected named provider context_window=65536, got %d", metaLocal.ContextWindow)
	}

	// Switching to a built-in preset without context_window falls back cleanly to DefaultContextWindow.
	t.Setenv("OPENAI_API_KEY", "test-key")
	derivedPreset, err := session.DeriveModel(built.OutDir, "openai/gpt-4o", cacheRoot, home)
	if err != nil {
		t.Fatalf("DeriveModel preset: %v", err)
	}
	metaPreset := session.InspectProfile(derivedPreset.OutDir, "", "")
	if metaPreset.ContextWindow != session.DefaultContextWindow {
		t.Fatalf("expected fallback context_window=%d, got %d", session.DefaultContextWindow, metaPreset.ContextWindow)
	}
}

