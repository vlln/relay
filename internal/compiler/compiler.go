// Package compiler compiles raw agent source directories (manifest.json + SYSTEM.d/*.md
// + optional extends) into frozen EffectiveProfile directories with deterministic fingerprints.
package compiler

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"relay/internal/profile"
)

type SourceManifest struct {
	Extends  string                    `json:"extends,omitempty"`
	Version  int                       `json:"version,omitempty"`
	Name     string                    `json:"name,omitempty"`
	Provider *profile.ProviderConfig   `json:"provider,omitempty"`
	Options  *profile.Options          `json:"options,omitempty"`
	Tools    []profile.ToolDeclaration `json:"tools,omitempty"`
}

type BuildResult struct {
	OutDir      string `json:"out_dir"`
	Fingerprint string `json:"profile_fingerprint"`
}

// Build compiles srcDir into a frozen EffectiveProfile at outDir.
func Build(srcDir, outDir string) (BuildResult, error) {
	chain, err := resolveChain(srcDir, map[string]bool{})
	if err != nil {
		return BuildResult{}, err
	}

	var merged profile.Manifest
	merged.Version = 3
	systemParts := make(map[string]string)

	for _, dir := range chain {
		raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
		if err != nil && !os.IsNotExist(err) {
			return BuildResult{}, fmt.Errorf("read %s/manifest.json: %w", dir, err)
		}
		if len(raw) > 0 {
			var sm SourceManifest
			if err := json.Unmarshal(raw, &sm); err != nil {
				return BuildResult{}, fmt.Errorf("parse %s/manifest.json: %w", dir, err)
			}
			if sm.Version != 0 {
				merged.Version = sm.Version
			}
			if sm.Name != "" {
				merged.Name = sm.Name
			}
			if sm.Provider != nil {
				if sm.Provider.Protocol != "" {
					merged.Provider.Protocol = sm.Provider.Protocol
				}
				if sm.Provider.BaseURL != "" {
					merged.Provider.BaseURL = sm.Provider.BaseURL
				}
				if sm.Provider.APIKeyEnv != "" {
					merged.Provider.APIKeyEnv = sm.Provider.APIKeyEnv
				}
				if sm.Provider.Model != "" {
					merged.Provider.Model = sm.Provider.Model
				}
				if len(sm.Provider.Headers) > 0 {
					if merged.Provider.Headers == nil {
						merged.Provider.Headers = make(map[string]string)
					}
					for k, v := range sm.Provider.Headers {
						merged.Provider.Headers[k] = v
					}
				}
			}
			if sm.Options != nil {
				if sm.Options.MaxTokens != 0 {
					merged.Options.MaxTokens = sm.Options.MaxTokens
				}
				if sm.Options.Temperature != nil {
					merged.Options.Temperature = sm.Options.Temperature
				}
				if sm.Options.TopP != nil {
					merged.Options.TopP = sm.Options.TopP
				}
				if len(sm.Options.StopSequences) > 0 {
					merged.Options.StopSequences = sm.Options.StopSequences
				}
				if sm.Options.Reasoning != nil {
					merged.Options.Reasoning = sm.Options.Reasoning
				}
				if sm.Options.TimeoutMs != 0 {
					merged.Options.TimeoutMs = sm.Options.TimeoutMs
				}
			}
			if len(sm.Tools) > 0 {
				merged.Tools = sm.Tools
			}
		}

		sysDir := filepath.Join(dir, "SYSTEM.d")
		if entries, err := os.ReadDir(sysDir); err == nil {
			for _, ent := range entries {
				if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".md") {
					continue
				}
				b, err := os.ReadFile(filepath.Join(sysDir, ent.Name()))
				if err != nil {
					return BuildResult{}, err
				}
				systemParts[ent.Name()] = strings.TrimRight(string(b), "\n")
			}
		} else if b, err := os.ReadFile(filepath.Join(dir, "system.md")); err == nil {
			systemParts["00-system.md"] = strings.TrimRight(string(b), "\n")
		}
	}

	keys := make([]string, 0, len(systemParts))
	for k := range systemParts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var ordered []string
	for _, k := range keys {
		if strings.TrimSpace(systemParts[k]) != "" {
			ordered = append(ordered, systemParts[k])
		}
	}
	systemText := strings.Join(ordered, "\n\n")
	if systemText != "" {
		systemText += "\n"
	}

	manifestBytes, err := profile.CanonicalJSON(merged)
	if err != nil {
		return BuildResult{}, err
	}
	manifestBytes = append(manifestBytes, '\n')

	if err := os.MkdirAll(outDir, 0755); err != nil {
		return BuildResult{}, err
	}
	if err := os.WriteFile(filepath.Join(outDir, "manifest.json"), manifestBytes, 0644); err != nil {
		return BuildResult{}, err
	}
	if systemText != "" {
		if err := os.WriteFile(filepath.Join(outDir, "system.md"), []byte(systemText), 0644); err != nil {
			return BuildResult{}, err
		}
	}

	loaded, err := profile.Load(outDir)
	if err != nil {
		return BuildResult{}, fmt.Errorf("compiled profile invalid: %w", err)
	}
	return BuildResult{OutDir: loaded.Dir, Fingerprint: loaded.Fingerprint}, nil
}

func resolveChain(dir string, visiting map[string]bool) ([]string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if visiting[abs] {
		return nil, fmt.Errorf("cyclic extends detected at %s", abs)
	}
	visiting[abs] = true
	defer delete(visiting, abs)

	var parent string
	if raw, err := os.ReadFile(filepath.Join(abs, "manifest.json")); err == nil {
		var sm SourceManifest
		if err := json.Unmarshal(raw, &sm); err == nil && strings.TrimSpace(sm.Extends) != "" {
			if filepath.IsAbs(sm.Extends) {
				parent = sm.Extends
			} else {
				parent = filepath.Join(abs, sm.Extends)
			}
		}
	}
	if parent == "" {
		return []string{abs}, nil
	}
	base, err := resolveChain(parent, visiting)
	if err != nil {
		return nil, err
	}
	return append(base, abs), nil
}
