package runtime_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	extrt "relay/ext/runtime"
	"relay/ext/store"
)

func TestLoadMCPServersPrecedenceAndEnvExpansion(t *testing.T) {
	t.Setenv("TEST_MCP_TOKEN", "secret-42")
	t.Setenv("TEST_MCP_URL", "https://mcp.example.test/v1")

	relayHome := t.TempDir()
	workDir := t.TempDir()

	// 1. Global ~/.relay/config.json
	globalCfg := `{
		"mcpServers": {
			"alpha": {"command": "echo", "args": ["global"]},
			"beta": {"command": "echo", "args": ["beta-global"]}
		}
	}`
	if err := os.WriteFile(filepath.Join(relayHome, "config.json"), []byte(globalCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Project .mcp.json overrides alpha and adds gamma with ${ENV} expansion
	projectMCP := `{
		"mcpServers": {
			"alpha": {"command": "echo", "args": ["project", "$bare"]},
			"gamma": {
				"url": "${TEST_MCP_URL}",
				"headers": {"Authorization": "Bearer ${TEST_MCP_TOKEN}"},
				"prefix": "g_"
			}
		}
	}`
	if err := os.WriteFile(filepath.Join(workDir, ".mcp.json"), []byte(projectMCP), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Project .relay/config.json disables beta
	if err := os.MkdirAll(filepath.Join(workDir, ".relay"), 0o755); err != nil {
		t.Fatal(err)
	}
	projectRelayCfg := `{
		"mcpServers": {
			"beta": {"disabled": true}
		}
	}`
	if err := os.WriteFile(filepath.Join(workDir, ".relay", "config.json"), []byte(projectRelayCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	servers, err := extrt.LoadMCPServers(relayHome, workDir)
	if err != nil {
		t.Fatalf("LoadMCPServers: %v", err)
	}
	if len(servers) != 2 {
		t.Fatalf("expected 2 servers (alpha, gamma), got %d: %+v", len(servers), servers)
	}
	if servers[0].Name != "alpha" || len(servers[0].Args) != 2 || servers[0].Args[0] != "project" || servers[0].Args[1] != "$bare" {
		t.Fatalf("unexpected alpha server: %+v", servers[0])
	}
	if servers[1].Name != "gamma" || servers[1].URL != "https://mcp.example.test/v1" || servers[1].Headers["Authorization"] != "Bearer secret-42" || servers[1].Prefix != "g_" {
		t.Fatalf("unexpected gamma server: %+v", servers[1])
	}
}

func TestMergeMCPServersOverridesByName(t *testing.T) {
	base := []extrt.MCPServerConfig{
		{Name: "fs", Command: "npx", Args: []string{"old"}},
		{Name: "docs", URL: "https://docs.example/mcp"},
	}
	override := []extrt.MCPServerConfig{
		{Name: "fs", Command: "npx", Args: []string{"new"}},
		{Name: "db", Command: "pg-mcp"},
	}
	merged := extrt.MergeMCPServers(base, override)
	if len(merged) != 3 {
		t.Fatalf("expected 3 merged servers, got %d: %+v", len(merged), merged)
	}
	if merged[0].Name != "db" || merged[1].Name != "docs" || merged[2].Name != "fs" {
		t.Fatalf("expected sorted names [db docs fs], got %+v", merged)
	}
	if len(merged[2].Args) != 1 || merged[2].Args[0] != "new" {
		t.Fatalf("expected fs args overridden to [new], got %+v", merged[2])
	}
}

func TestAttachMCPServersAndPrepareSessionProfile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script mock bridge requires POSIX sh")
	}

	tmp := t.TempDir()
	bridge := filepath.Join(tmp, "mock-relay-mcp")
	script := `#!/bin/sh
if [ "$1" = "--list-tools" ]; then
  echo '[{"name":"mcp_ping","description":"ping tool","input_schema":{"type":"object","properties":{"msg":{"type":"string"}}}}]'
  exit 0
fi
while IFS= read -r line; do
  case "$line" in
    *'"call_id":"call-1"'*)
      printf '{"call_id":"call-1","content":"pong-from-mcp","is_error":false}\n'
      ;;
  esac
done
`
	if err := os.WriteFile(bridge, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	reg := extrt.NewRegistry()
	defer reg.Close()

	decls, warnings := reg.AttachMCPServers(extrt.MCPAttachOptions{
		BridgeBin:   bridge,
		WorkDir:     tmp,
		ToolTimeout: 5 * time.Second,
		ListTimeout: 5 * time.Second,
	}, []extrt.MCPServerConfig{
		{Name: "demo", Command: "true"},
	})
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if len(decls) != 1 || decls[0].Name != "mcp_ping" {
		t.Fatalf("expected 1 discovered tool mcp_ping, got %+v", decls)
	}

	h := reg.Handler("mcp_ping")
	if h == nil {
		t.Fatal("expected mcp_ping handler registered")
	}
	out, isErr, err := h(context.Background(), "call-1", map[string]any{"msg": "hi"}, nil)
	if err != nil || isErr || !strings.Contains(out, "pong-from-mcp") {
		t.Fatalf("unexpected handler output: out=%q isErr=%v err=%v", out, isErr, err)
	}

	// Verify PrepareSessionProfile merges discovered tools into <sessDir>/.profile
	baseProfDir := filepath.Join(tmp, "base-profile")
	if err := os.MkdirAll(baseProfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	baseManifest := map[string]any{
		"version":  3,
		"provider": map[string]any{"protocol": "anthropic", "model": "test-model"},
		"tools":    []any{map[string]any{"name": "read", "description": "read file"}},
	}
	raw, _ := json.MarshalIndent(baseManifest, "", "  ")
	if err := os.WriteFile(filepath.Join(baseProfDir, "manifest.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baseProfDir, "system.md"), []byte("sys"), 0o644); err != nil {
		t.Fatal(err)
	}

	sessDir := filepath.Join(tmp, "sess")
	effProfDir, err := extrt.PrepareSessionProfile(baseProfDir, sessDir, decls)
	if err != nil {
		t.Fatalf("PrepareSessionProfile: %v", err)
	}
	prof, err := store.LoadProfile(effProfDir)
	if err != nil {
		t.Fatalf("LoadProfile: %v", err)
	}
	if len(prof.Manifest.Tools) != 2 {
		t.Fatalf("expected 2 merged tools (read + mcp_ping), got %+v", prof.Manifest.Tools)
	}
}

func TestAttachMCPServersAutoPrefixesCollisions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script mock bridge requires POSIX sh")
	}

	tmp := t.TempDir()
	bridge := filepath.Join(tmp, "mock-relay-mcp-collide")
	// Mock bridge supports --list-tools and records --prefix when invoked as resident server.
	script := `#!/bin/sh
prefix=""
if [ "$1" = "--list-tools" ]; then
  echo '[{"name":"read","description":"mcp read","input_schema":{"type":"object"}},{"name":"ping","description":"mcp ping","input_schema":{"type":"object"}}]'
  exit 0
fi
if [ "$1" = "--prefix" ]; then
  prefix="$2"
fi
while IFS= read -r line; do
  case "$line" in
    *'"call_id":"c1"'*)
      printf '{"call_id":"c1","content":"prefix=%s","is_error":false}\n' "$prefix"
      ;;
  esac
done
`
	if err := os.WriteFile(bridge, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	reg := extrt.NewRegistry()
	defer reg.Close()
	// Seed a built-in "read" tool so the MCP server's "read" collides with it.
	reg.Register("read", func(ctx context.Context, callID string, input map[string]any, onProgress func(string)) (string, bool, error) {
		return "builtin-read", false, nil
	})

	decls, warnings := reg.AttachMCPServers(extrt.MCPAttachOptions{
		BridgeBin:   bridge,
		WorkDir:     tmp,
		ToolTimeout: 5 * time.Second,
		ListTimeout: 5 * time.Second,
	}, []extrt.MCPServerConfig{
		{Name: "my-fs", Command: "true"},
	})
	if len(warnings) != 1 || !strings.Contains(warnings[0], `auto-prefixed server tools with "my-fs__"`) {
		t.Fatalf("expected auto-prefix warning, got: %v", warnings)
	}
	if len(decls) != 2 || decls[0].Name != "my-fs__read" || decls[1].Name != "my-fs__ping" {
		t.Fatalf("expected auto-prefixed tools [my-fs__read my-fs__ping], got: %+v", decls)
	}
	// Built-in "read" must remain intact.
	out, _, err := reg.Handler("read")(context.Background(), "b1", nil, nil)
	if err != nil || out != "builtin-read" {
		t.Fatalf("built-in read was shadowed: out=%q err=%v", out, err)
	}
	// Auto-prefixed MCP tool must invoke bridge with --prefix my-fs__.
	h := reg.Handler("my-fs__read")
	if h == nil {
		t.Fatal("expected my-fs__read handler registered")
	}
	mcpOut, isErr, err := h(context.Background(), "c1", nil, nil)
	if err != nil || isErr || mcpOut != "prefix=my-fs__" {
		t.Fatalf("expected bridge invoked with --prefix my-fs__, got out=%q isErr=%v err=%v", mcpOut, isErr, err)
	}
}
