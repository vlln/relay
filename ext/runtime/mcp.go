package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"relay/ext/store"
	"relay/internal/profile"
)

// MCPServerConfig describes a declarative MCP server entry loaded from JSON
// (~/.relay/config.json, <workDir>/.mcp.json, <workDir>/.relay/config.json)
// or supplied dynamically by an ACP editor client.
type MCPServerConfig struct {
	Name     string            `json:"name,omitempty"`
	Command  string            `json:"command,omitempty"`
	Args     []string          `json:"args,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	CWD      string            `json:"cwd,omitempty"`
	URL      string            `json:"url,omitempty"`
	Headers  map[string]string `json:"headers,omitempty"`
	Prefix   string            `json:"prefix,omitempty"`
	Disabled bool              `json:"disabled,omitempty"`
}

// MCPAttachOptions controls how MCP servers are bridged via relay-mcp.
type MCPAttachOptions struct {
	BridgeBin        string
	BridgePrefixArgs []string
	WorkDir          string
	ToolTimeout      time.Duration
	CancelGrace      time.Duration
	ListTimeout      time.Duration
}

// expandBraceEnv expands strictly ${VAR} placeholders using os.Getenv, leaving
// bare $ characters untouched.
func expandBraceEnv(s string) string {
	if !strings.Contains(s, "${") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '$' && i+1 < len(s) && s[i+1] == '{' {
			end := strings.IndexByte(s[i+2:], '}')
			if end > 0 {
				key := s[i+2 : i+2+end]
				b.WriteString(os.Getenv(key))
				i += 2 + end + 1
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func expandMCPServer(srv MCPServerConfig) MCPServerConfig {
	out := srv
	out.Name = strings.TrimSpace(srv.Name)
	out.Command = expandBraceEnv(strings.TrimSpace(srv.Command))
	out.CWD = expandBraceEnv(strings.TrimSpace(srv.CWD))
	out.URL = expandBraceEnv(strings.TrimSpace(srv.URL))
	out.Prefix = expandBraceEnv(strings.TrimSpace(srv.Prefix))
	if len(srv.Args) > 0 {
		out.Args = make([]string, len(srv.Args))
		for i, a := range srv.Args {
			out.Args[i] = expandBraceEnv(a)
		}
	}
	if len(srv.Env) > 0 {
		out.Env = make(map[string]string, len(srv.Env))
		for k, v := range srv.Env {
			out.Env[k] = expandBraceEnv(v)
		}
	}
	if len(srv.Headers) > 0 {
		out.Headers = make(map[string]string, len(srv.Headers))
		for k, v := range srv.Headers {
			out.Headers[k] = expandBraceEnv(v)
		}
	}
	return out
}

type mcpConfigFile struct {
	MCPServers map[string]MCPServerConfig `json:"mcpServers"`
}

func readMCPServersFile(path string) (map[string]MCPServerConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var doc mcpConfigFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse mcpServers in %s: %w", path, err)
	}
	return doc.MCPServers, nil
}

// LoadMCPServers loads declarative MCP server definitions in precedence order:
//  1. <relayHome>/config.json ("mcpServers")
//  2. <workDir>/.mcp.json ("mcpServers")
//  3. <workDir>/.relay/config.json ("mcpServers")
//
// Later files override earlier entries with the same server name; an entry
// with "disabled": true removes a previously configured server of that name.
func LoadMCPServers(relayHome, workDir string) ([]MCPServerConfig, error) {
	var paths []string
	if strings.TrimSpace(relayHome) != "" {
		paths = append(paths, filepath.Join(relayHome, "config.json"))
	}
	if strings.TrimSpace(workDir) != "" {
		paths = append(paths,
			filepath.Join(workDir, ".mcp.json"),
			filepath.Join(workDir, ".relay", "config.json"),
		)
	}
	merged := make(map[string]MCPServerConfig)
	for _, p := range paths {
		entries, err := readMCPServersFile(p)
		if err != nil {
			return nil, err
		}
		for name, srv := range entries {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			srv.Name = name
			if srv.Disabled {
				delete(merged, name)
				continue
			}
			merged[name] = expandMCPServer(srv)
		}
	}
	return sortedValidMCPServers(merged), nil
}

// MergeMCPServers merges override MCP servers on top of base servers by Name.
func MergeMCPServers(base, override []MCPServerConfig) []MCPServerConfig {
	merged := make(map[string]MCPServerConfig, len(base)+len(override))
	for _, s := range base {
		name := strings.TrimSpace(s.Name)
		if name == "" {
			continue
		}
		s.Name = name
		if !s.Disabled {
			merged[name] = s
		}
	}
	for _, s := range override {
		name := strings.TrimSpace(s.Name)
		if name == "" {
			continue
		}
		s.Name = name
		if s.Disabled {
			delete(merged, name)
			continue
		}
		merged[name] = s
	}
	return sortedValidMCPServers(merged)
}

func sortedValidMCPServers(m map[string]MCPServerConfig) []MCPServerConfig {
	names := make([]string, 0, len(m))
	for name, srv := range m {
		if srv.Disabled {
			continue
		}
		if strings.TrimSpace(srv.URL) == "" && strings.TrimSpace(srv.Command) == "" {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]MCPServerConfig, 0, len(names))
	for _, name := range names {
		out = append(out, m[name])
	}
	return out
}

// ResolveMCPBridge locates the relay-mcp bridge binary and any multicall prefix args.
func ResolveMCPBridge(flagVal string) (string, []string) {
	if v := strings.TrimSpace(flagVal); v != "" {
		return v, nil
	}
	if envMCP := strings.TrimSpace(os.Getenv("RELAY_MCP")); envMCP != "" {
		return envMCP, nil
	}
	if selfBin, prefix, ok := SelfExtCommand("relay-mcp"); ok {
		return selfBin, prefix
	}
	return FindExtBinary("", "relay-mcp"), nil
}

// AttachMCPServers discovers tools from each MCP server using relay-mcp --list-tools
// and registers each healthy server as a resident-jsonl external tool process.
func (r *Registry) AttachMCPServers(opts MCPAttachOptions, servers []MCPServerConfig) ([]profile.ToolDeclaration, []string) {
	if len(servers) == 0 {
		return nil, nil
	}
	bridgeBin := strings.TrimSpace(opts.BridgeBin)
	bridgePrefix := opts.BridgePrefixArgs
	if bridgeBin == "" {
		bridgeBin, bridgePrefix = ResolveMCPBridge("")
	}
	if bridgeBin == "" {
		return nil, []string{"relay-mcp bridge binary not found; skipping configured MCP servers"}
	}
	listTimeout := opts.ListTimeout
	if listTimeout <= 0 {
		listTimeout = 15 * time.Second
	}
	toolTimeout := opts.ToolTimeout
	if toolTimeout <= 0 {
		toolTimeout = 60 * time.Second
	}
	cancelGrace := opts.CancelGrace
	if cancelGrace <= 0 {
		cancelGrace = 300 * time.Millisecond
	}

	used := make(map[string]bool)
	r.mu.RLock()
	for name := range r.handlers {
		used[name] = true
	}
	r.mu.RUnlock()

	var discovered []profile.ToolDeclaration
	var warnings []string

	for _, ms := range servers {
		var bridgeArgs []string
		if ms.Prefix != "" {
			bridgeArgs = append(bridgeArgs, "--prefix", ms.Prefix)
		}
		if ms.URL != "" {
			bridgeArgs = append(bridgeArgs, "--url", ms.URL)
			hdrKeys := make([]string, 0, len(ms.Headers))
			for k := range ms.Headers {
				hdrKeys = append(hdrKeys, k)
			}
			sort.Strings(hdrKeys)
			for _, k := range hdrKeys {
				bridgeArgs = append(bridgeArgs, "--header", k+": "+ms.Headers[k])
			}
		} else if ms.Command != "" {
			cwd := ms.CWD
			if cwd == "" {
				cwd = opts.WorkDir
			}
			if cwd != "" {
				bridgeArgs = append(bridgeArgs, "--cwd", cwd)
			}
			bridgeArgs = append(append(bridgeArgs, "--", ms.Command), ms.Args...)
		} else {
			continue
		}

		listArgs := make([]string, 0, len(bridgePrefix)+1+len(bridgeArgs))
		listArgs = append(listArgs, bridgePrefix...)
		listArgs = append(listArgs, "--list-tools")
		listArgs = append(listArgs, bridgeArgs...)

		ctx, cancel := context.WithTimeout(context.Background(), listTimeout)
		listCmd := exec.CommandContext(ctx, bridgeBin, listArgs...)
		envMap := make(map[string]string, len(ms.Env))
		if len(ms.Env) > 0 {
			listCmd.Env = os.Environ()
			for k, v := range ms.Env {
				listCmd.Env = append(listCmd.Env, k+"="+v)
				envMap[k] = v
			}
		}
		out, err := listCmd.Output()
		cancel()
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("mcp server %q tool discovery failed: %v", ms.Name, err))
			continue
		}
		var decls []profile.ToolDeclaration
		if uerr := json.Unmarshal(out, &decls); uerr != nil || len(decls) == 0 {
			if uerr != nil {
				warnings = append(warnings, fmt.Sprintf("mcp server %q returned invalid tool schema: %v", ms.Name, uerr))
			}
			continue
		}
		colliding := firstCollidingTool(decls, used)
		if colliding != "" {
			if ms.Prefix == "" {
				autoPrefix := pickNonCollidingMCPPrefix(ms.Name, decls, used)
				bridgeArgs = append([]string{"--prefix", autoPrefix}, bridgeArgs...)
				for i := range decls {
					decls[i].Name = autoPrefix + decls[i].Name
				}
				warnings = append(warnings, fmt.Sprintf("mcp server %q tool %q collided with an existing tool; auto-prefixed server tools with %q", ms.Name, colliding, autoPrefix))
			} else {
				filtered := decls[:0]
				for _, d := range decls {
					if used[d.Name] {
						warnings = append(warnings, fmt.Sprintf("mcp server %q tool %q skipped because it collides with an existing tool", ms.Name, d.Name))
						continue
					}
					filtered = append(filtered, d)
				}
				decls = filtered
				if len(decls) == 0 {
					continue
				}
			}
		}
		toolNames := make([]string, 0, len(decls))
		for _, d := range decls {
			used[d.Name] = true
			toolNames = append(toolNames, d.Name)
			discovered = append(discovered, d)
		}
		toolArgs := make([]string, 0, len(bridgePrefix)+len(bridgeArgs))
		toolArgs = append(toolArgs, bridgePrefix...)
		toolArgs = append(toolArgs, bridgeArgs...)
		r.RegisterExternal("", ExternalToolConfig{
			Name:          ms.Name,
			Command:       bridgeBin,
			Args:          toolArgs,
			Env:           envMap,
			TimeoutMs:     int(toolTimeout.Milliseconds()),
			CancelGraceMs: int(cancelGrace.Milliseconds()),
			Tools:         toolNames,
		})
	}
	return discovered, warnings
}

// PrepareSessionProfile merges dynamically discovered extraTools (e.g. MCP tools)
// into a session-local <sessDir>/.profile copy when needed, preserving an existing
// session's profile fingerprint when already bound.
func PrepareSessionProfile(baseProfileDir, sessDir string, extraTools []profile.ToolDeclaration) (string, error) {
	sessProfileDir := filepath.Join(sessDir, ".profile")
	_, hasSessProfile := os.Stat(filepath.Join(sessProfileDir, "manifest.json"))
	if hasSessProfile == nil {
		if log, err := store.Open(sessDir); err == nil {
			fp := log.Header().ProfileFingerprint
			_ = log.Close()
			if sp, err := store.LoadProfile(sessProfileDir); err == nil && sp.Fingerprint == fp {
				return sessProfileDir, nil
			}
		}
	}
	fallback := baseProfileDir
	if hasSessProfile == nil {
		fallback = sessProfileDir
	}
	if len(extraTools) == 0 {
		return fallback, nil
	}

	baseProf, err := store.LoadProfile(baseProfileDir)
	if err != nil {
		return "", err
	}
	seen := make(map[string]bool, len(baseProf.Manifest.Tools))
	for _, t := range baseProf.Manifest.Tools {
		seen[t.Name] = true
	}
	tools := append([]profile.ToolDeclaration(nil), baseProf.Manifest.Tools...)
	added := 0
	for _, t := range extraTools {
		if strings.TrimSpace(t.Name) != "" && !seen[t.Name] {
			seen[t.Name] = true
			tools = append(tools, t)
			added++
		}
	}
	if added == 0 {
		return fallback, nil
	}
	if err := os.MkdirAll(sessProfileDir, 0o755); err != nil {
		return "", err
	}
	mergedMap := map[string]any{}
	_ = json.Unmarshal(baseProf.RawManifest, &mergedMap)
	mergedMap["tools"] = tools
	manifestBytes, err := json.MarshalIndent(mergedMap, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(sessProfileDir, "manifest.json"), append(manifestBytes, '\n'), 0o644); err != nil {
		return "", err
	}
	if sysBytes, err := os.ReadFile(filepath.Join(baseProfileDir, "system.md")); err == nil {
		if err := os.WriteFile(filepath.Join(sessProfileDir, "system.md"), sysBytes, 0o644); err != nil {
			return "", err
		}
	}
	return sessProfileDir, nil
}

func firstCollidingTool(decls []profile.ToolDeclaration, used map[string]bool) string {
	for _, d := range decls {
		if used[d.Name] {
			return d.Name
		}
	}
	return ""
}

func sanitizeMCPPrefix(name string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(name) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "mcp"
	}
	return out
}

func pickNonCollidingMCPPrefix(serverName string, decls []profile.ToolDeclaration, used map[string]bool) string {
	base := sanitizeMCPPrefix(serverName)
	for n := 1; ; n++ {
		cand := base + "__"
		if n > 1 {
			cand = fmt.Sprintf("%s_%d__", base, n)
		}
		conflict := false
		for _, d := range decls {
			if used[cand+d.Name] {
				conflict = true
				break
			}
		}
		if !conflict {
			return cand
		}
	}
}
