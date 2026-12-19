// Package profile loads frozen, OS-agnostic EffectiveProfiles and verifies their
// deterministic SHA-256 semantic content fingerprints.
package profile

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type Manifest struct {
	Version  int               `json:"version"`
	Name     string            `json:"name"`
	Provider ProviderConfig    `json:"provider"`
	Options  Options           `json:"options,omitempty"`
	Tools    []ToolDeclaration `json:"tools,omitempty"`
}

type ProviderConfig struct {
	Protocol      string            `json:"protocol,omitempty"`
	BaseURL       string            `json:"base_url,omitempty"`
	APIKeyEnv     string            `json:"api_key_env,omitempty"`
	Model         string            `json:"model"`
	Headers       map[string]string `json:"headers,omitempty"`
	Modalities    []string          `json:"modalities,omitempty"`
	MaxMediaBytes int               `json:"max_media_bytes,omitempty"`
}

// SupportsMedia reports whether the configured provider accepts the given MIME type.
// When Modalities is empty, only text/* is supported natively; binary media degrades to metadata.
func (p ProviderConfig) SupportsMedia(mime string) bool {
	m := strings.ToLower(strings.TrimSpace(mime))
	if m == "" {
		return false
	}
	if len(p.Modalities) == 0 {
		return strings.HasPrefix(m, "text/")
	}
	for _, pat := range p.Modalities {
		pat = strings.ToLower(strings.TrimSpace(pat))
		if pat == "*/*" || pat == m {
			return true
		}
		if strings.HasSuffix(pat, "/*") && strings.HasPrefix(m, strings.TrimSuffix(pat, "*")) {
			return true
		}
	}
	return false
}

type Options struct {
	MaxTokens     int               `json:"max_tokens,omitempty"`
	Temperature   *float64          `json:"temperature,omitempty"`
	TopP          *float64          `json:"top_p,omitempty"`
	StopSequences []string          `json:"stop_sequences,omitempty"`
	Reasoning     *ReasoningOptions `json:"reasoning,omitempty"`
	TimeoutMs     int               `json:"timeout_ms,omitempty"`
}

type ReasoningOptions struct {
	Enabled      bool   `json:"enabled,omitempty"`
	Effort       string `json:"effort,omitempty"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

type ToolDeclaration struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type EffectiveProfile struct {
	Dir         string
	Manifest    Manifest
	System      string
	Fingerprint string
}

// New constructs a validated, fingerprinted EffectiveProfile directly in memory
// without touching the filesystem (ideal for zero-disk / custom StreamProvider hosts).
func New(m Manifest, system string) (*EffectiveProfile, error) {
	if err := validateManifest(&m); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("marshal manifest: %w", err)
	}
	fp, err := ComputeFingerprint(raw, []byte(system))
	if err != nil {
		return nil, err
	}
	return &EffectiveProfile{
		Manifest:    m,
		System:      strings.TrimRight(system, "\n"),
		Fingerprint: fp,
	}, nil
}

// Load reads a compiled EffectiveProfile directory (manifest.json + optional system.md)
// and computes its deterministic semantic profile_fingerprint.
func Load(dir string) (*EffectiveProfile, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve profile dir: %w", err)
	}
	manifestBytes, err := os.ReadFile(filepath.Join(absDir, "manifest.json"))
	if err != nil {
		return nil, fmt.Errorf("read manifest.json: %w", err)
	}
	var m Manifest
	dec := json.NewDecoder(bytes.NewReader(manifestBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("parse manifest.json: %w", err)
	}
	if err := validateManifest(&m); err != nil {
		return nil, err
	}

	var systemBytes []byte
	sysPath := filepath.Join(absDir, "system.md")
	if data, err := os.ReadFile(sysPath); err == nil {
		systemBytes = data
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("read system.md: %w", err)
	}

	fp, err := ComputeFingerprint(manifestBytes, systemBytes)
	if err != nil {
		return nil, err
	}
	return &EffectiveProfile{
		Dir:         absDir,
		Manifest:    m,
		System:      strings.TrimRight(string(systemBytes), "\n"),
		Fingerprint: fp,
	}, nil
}

// ComputeFingerprint computes sha256("relay-profile-v3\n" || canonical(semantic_manifest) || "\n---\n" || system).
// Pure transport/deployment fields (protocol, base_url, api_key_env, headers, timeout_ms) are
// excluded so swapping proxy URLs, timeouts, or StreamProvider transports preserves session identity.
func ComputeFingerprint(manifestBytes, systemBytes []byte) (string, error) {
	var generic any
	if err := json.Unmarshal(manifestBytes, &generic); err != nil {
		return "", fmt.Errorf("canonicalize manifest: %w", err)
	}
	if root, ok := generic.(map[string]any); ok {
		if prov, ok := root["provider"].(map[string]any); ok {
			delete(prov, "protocol")
			delete(prov, "base_url")
			delete(prov, "api_key_env")
			delete(prov, "headers")
		}
		if opts, ok := root["options"].(map[string]any); ok {
			delete(opts, "timeout_ms")
			if len(opts) == 0 {
				delete(root, "options")
			}
		}
	}
	canon, err := CanonicalJSON(generic)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write([]byte("relay-profile-v3\n"))
	h.Write(canon)
	h.Write([]byte("\n---\n"))
	h.Write(systemBytes)
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// CanonicalJSON encodes v with lexicographically sorted object keys and no HTML escaping.
func CanonicalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func validateManifest(m *Manifest) error {
	if m.Version != 3 {
		return fmt.Errorf("unsupported manifest version %d (expected 3)", m.Version)
	}
	if strings.TrimSpace(m.Provider.Model) == "" {
		return fmt.Errorf("provider.model is required")
	}
	seenTools := make(map[string]bool)
	for _, decl := range m.Tools {
		if strings.TrimSpace(decl.Name) == "" {
			return fmt.Errorf("tool declaration has empty name")
		}
		if seenTools[decl.Name] {
			return fmt.Errorf("duplicate tool declaration %q", decl.Name)
		}
		seenTools[decl.Name] = true
	}
	return nil
}
