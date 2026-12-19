// Package profile parses and validates pure semantic EffectiveProfiles and computes
// their deterministic SHA-256 content fingerprints with zero OS, disk, or HTTP concepts.
package profile

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

type Manifest struct {
	Version  int               `json:"version"`
	Name     string            `json:"name"`
	Provider ProviderConfig    `json:"provider"`
	Options  Options           `json:"options,omitempty"`
	Tools    []ToolDeclaration `json:"tools,omitempty"`
}

// ProviderConfig holds only semantic model capabilities (zero HTTP/transport fields).
type ProviderConfig struct {
	Model         string   `json:"model"`
	Modalities    []string `json:"modalities,omitempty"`
	MaxMediaBytes int      `json:"max_media_bytes,omitempty"`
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

// Options holds only semantic inference parameters (zero transport timeouts).
type Options struct {
	MaxTokens     int               `json:"max_tokens,omitempty"`
	Temperature   *float64          `json:"temperature,omitempty"`
	TopP          *float64          `json:"top_p,omitempty"`
	StopSequences []string          `json:"stop_sequences,omitempty"`
	Reasoning     *ReasoningOptions `json:"reasoning,omitempty"`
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

// EffectiveProfile is the immutable semantic identity of an agent session.
// RawManifest preserves the original manifest JSON bytes so Layer 1 transport adapters
// (e.g., ext/provider) can decode transport settings from the same single file.
type EffectiveProfile struct {
	Manifest    Manifest
	RawManifest json.RawMessage
	System      string
	Fingerprint string
}

// New constructs a validated, semantically fingerprinted EffectiveProfile directly in memory.
func New(m Manifest, system string) (*EffectiveProfile, error) {
	if err := validateManifest(&m); err != nil {
		return nil, err
	}
	canon, fp, err := computeFingerprint(m, []byte(system))
	if err != nil {
		return nil, err
	}
	return &EffectiveProfile{
		Manifest:    m,
		RawManifest: canon,
		System:      strings.TrimRight(system, "\n"),
		Fingerprint: fp,
	}, nil
}

// Parse decodes raw manifest.json bytes (rejecting unknown top-level keys) and optional
// system.md bytes into a validated, semantically fingerprinted EffectiveProfile.
func Parse(manifestBytes, systemBytes []byte) (*EffectiveProfile, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(manifestBytes, &top); err != nil {
		return nil, fmt.Errorf("parse manifest.json: %w", err)
	}
	for k := range top {
		switch k {
		case "version", "name", "provider", "options", "tools", "transport":
		default:
			return nil, fmt.Errorf("parse manifest.json: unknown field %q", k)
		}
	}
	var m Manifest
	if err := json.Unmarshal(manifestBytes, &m); err != nil {
		return nil, fmt.Errorf("parse manifest.json: %w", err)
	}
	if err := validateManifest(&m); err != nil {
		return nil, err
	}
	_, fp, err := computeFingerprint(m, systemBytes)
	if err != nil {
		return nil, err
	}
	rawCopy := make(json.RawMessage, len(manifestBytes))
	copy(rawCopy, manifestBytes)
	return &EffectiveProfile{
		Manifest:    m,
		RawManifest: rawCopy,
		System:      strings.TrimRight(string(systemBytes), "\n"),
		Fingerprint: fp,
	}, nil
}

// computeFingerprint computes sha256("relay-profile-v3\n" || canonical(semantic_manifest) || "\n---\n" || system).
// Because Manifest contains only semantic fields, transport/deployment extensions are excluded by construction.
func computeFingerprint(m Manifest, systemBytes []byte) ([]byte, string, error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, "", fmt.Errorf("marshal semantic manifest: %w", err)
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return nil, "", fmt.Errorf("canonicalize manifest: %w", err)
	}
	canon, err := CanonicalJSON(generic)
	if err != nil {
		return nil, "", err
	}
	h := sha256.New()
	h.Write([]byte("relay-profile-v3\n"))
	h.Write(canon)
	h.Write([]byte("\n---\n"))
	h.Write(systemBytes)
	return canon, "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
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
