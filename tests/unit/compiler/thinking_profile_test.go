package compiler_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"relay/ext/compiler"
	"relay/ext/store"
)

func TestDeriveThinkingProfile(t *testing.T) {
	src := t.TempDir()
	out := filepath.Join(t.TempDir(), "compiled")
	manifest := fmt.Sprintf(`{
  "version": 3,
  "name": "think-test",
  "provider": {"protocol": "openai_chat", "base_url": "http://127.0.0.1:1/v1", "api_key_env": "TEST_KEY", "model": "gpt-test"},
  "options": {"max_tokens": 512}
}`)
	if err := os.WriteFile(filepath.Join(src, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := compiler.Build(src, out); err != nil {
		t.Fatalf("compiler.Build: %v", err)
	}

	res, norm, err := compiler.DeriveThinkingProfile(out, "high", t.TempDir())
	if err != nil || norm != "high" {
		t.Fatalf("DeriveThinkingProfile high failed: res=%v norm=%q err=%v", res.OutDir, norm, err)
	}
	prof, err := store.LoadProfile(res.OutDir)
	if err != nil {
		t.Fatalf("LoadProfile: %v", err)
	}
	if prof.Manifest.Options.Reasoning == nil || prof.Manifest.Options.Reasoning.Effort != "high" {
		t.Fatalf("expected reasoning effort=high in derived profile, got %+v", prof.Manifest.Options.Reasoning)
	}
	if prof.Manifest.Options.MaxTokens < 16384 {
		t.Fatalf("expected max_tokens raised to >=16384 floor for high thinking, got %d", prof.Manifest.Options.MaxTokens)
	}
	resOff, normOff, err := compiler.DeriveThinkingProfile(res.OutDir, "off", filepath.Dir(res.OutDir))
	if err != nil || normOff != "off" {
		t.Fatalf("DeriveThinkingProfile off failed: norm=%q err=%v", normOff, err)
	}
	profOff, err := store.LoadProfile(resOff.OutDir)
	if err != nil {
		t.Fatalf("LoadProfile off: %v", err)
	}
	if profOff.Manifest.Options.Reasoning != nil && profOff.Manifest.Options.Reasoning.Enabled {
		t.Fatalf("expected reasoning disabled for off, got %+v", profOff.Manifest.Options.Reasoning)
	}
	if _, _, err := compiler.DeriveThinkingProfile(out, "ultra", t.TempDir()); err == nil {
		t.Fatal("expected error for invalid thinking level 'ultra'")
	}
}
