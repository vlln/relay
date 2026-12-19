package store

import (
	"fmt"
	"os"
	"path/filepath"

	"relay/internal/profile"
)

// LoadProfile reads a compiled EffectiveProfile directory (manifest.json + optional system.md)
// from disk and parses it via Layer 0's pure profile.Parse.
func LoadProfile(dir string) (*profile.EffectiveProfile, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve profile dir: %w", err)
	}
	manifestBytes, err := os.ReadFile(filepath.Join(absDir, "manifest.json"))
	if err != nil {
		return nil, fmt.Errorf("read manifest.json: %w", err)
	}
	var systemBytes []byte
	sysPath := filepath.Join(absDir, "system.md")
	if data, err := os.ReadFile(sysPath); err == nil {
		systemBytes = data
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("read system.md: %w", err)
	}
	prof, err := profile.Parse(manifestBytes, systemBytes)
	if err != nil {
		return nil, err
	}
	prof.Dir = absDir
	return prof, nil
}
