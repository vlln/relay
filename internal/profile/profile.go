// Package profile loads frozen, compiled EffectiveProfiles and verifies their
// deterministic SHA-256 content fingerprints.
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

const (
	ProtocolAnthropic       = "anthropic"
	ProtocolOpenAIChat      = "openai_chat"
	ProtocolOpenAIResponses = "openai_responses"
)

type Manifest struct {
	Version  int                 `json:"version"`
	Name     string              `json:"name"`
	Provider ProviderConfig      `json:"provider"`
	Options  Options             `json:"options,omitempty"`
	Tools    []ToolRuntimeConfig `json:"tools,omitempty"`
}

type ProviderConfig struct {
	Protocol  string            `json:"protocol"`
	BaseURL   string            `json:"base_url"`
	APIKeyEnv string            `json:"api_key_env,omitempty"`
	Model     string            `json:"model"`
	Headers   map[string]string `json:"headers,omitempty"`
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

type ToolRuntimeConfig struct {
	Name         string            `json:"name"`
	Command      string            `json:"command"`
	Args         []string          `json:"args,omitempty"`
	CWD          string            `json:"cwd,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
	TimeoutMs    int               `json:"timeout_ms,omitempty"`
	Declarations []ToolDeclaration `json:"declarations"`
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

// Load reads a compiled EffectiveProfile directory (manifest.json + optional system.md)
// and computes its deterministic profile_fingerprint.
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
	if err := json.Unmarshal(manifestBytes, &m); err != nil {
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

// AllToolDeclarations returns the flattened tool declarations for model requests.
func (p *EffectiveProfile) AllToolDeclarations() []ToolDeclaration {
	var out []ToolDeclaration
	for _, rt := range p.Manifest.Tools {
		out = append(out, rt.Declarations...)
	}
	return out
}

// ComputeFingerprint computes sha256("relay-profile-v2\n" || canonical(manifest) || "\n---\n" || system).
func ComputeFingerprint(manifestBytes, systemBytes []byte) (string, error) {
	var generic any
	if err := json.Unmarshal(manifestBytes, &generic); err != nil {
		return "", fmt.Errorf("canonicalize manifest: %w", err)
	}
	canon, err := CanonicalJSON(generic)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write([]byte("relay-profile-v2\n"))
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
	if m.Version != 2 {
		return fmt.Errorf("unsupported manifest version %d (expected 2)", m.Version)
	}
	switch m.Provider.Protocol {
	case ProtocolAnthropic, ProtocolOpenAIChat, ProtocolOpenAIResponses:
	default:
		return fmt.Errorf("unsupported provider protocol %q", m.Provider.Protocol)
	}
	if strings.TrimSpace(m.Provider.BaseURL) == "" {
		return fmt.Errorf("provider.base_url is required")
	}
	if strings.TrimSpace(m.Provider.Model) == "" {
		return fmt.Errorf("provider.model is required")
	}
	seenTools := make(map[string]bool)
	for _, rt := range m.Tools {
		if strings.TrimSpace(rt.Name) == "" || strings.TrimSpace(rt.Command) == "" {
			return fmt.Errorf("tool runtime requires name and command")
		}
		for _, decl := range rt.Declarations {
			if strings.TrimSpace(decl.Name) == "" {
				return fmt.Errorf("tool runtime %q has declaration with empty name", rt.Name)
			}
			if seenTools[decl.Name] {
				return fmt.Errorf("duplicate tool declaration %q", decl.Name)
			}
			seenTools[decl.Name] = true
		}
	}
	return nil
}
