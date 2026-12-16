package boundary_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

var (
	testBinMu  sync.Mutex
	testBinDir string
	testBins   = make(map[string]string)
)

// buildTestBinary compiles relPkg (e.g. "cmd/relay", "ext/relay-tool-fs") once per test process.
func buildTestBinary(t *testing.T, relPkg string) string {
	t.Helper()
	testBinMu.Lock()
	defer testBinMu.Unlock()
	if p, ok := testBins[relPkg]; ok {
		return p
	}
	if testBinDir == "" {
		dir, err := os.MkdirTemp("", "relay-test-bins-*")
		if err != nil {
			t.Fatalf("mkdtemp test bins: %v", err)
		}
		testBinDir = dir
	}
	outPath := filepath.Join(testBinDir, filepath.Base(relPkg))
	cmd := exec.Command("go", "build", "-o", outPath, "../../"+relPkg)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build %s failed: %v\n%s", relPkg, err, string(out))
	}
	testBins[relPkg] = outPath
	return outPath
}

func buildTestRelayBinary(t *testing.T) string   { return buildTestBinary(t, "cmd/relay") }
func buildTestShellBinary(t *testing.T) string   { return buildTestBinary(t, "ext/relay-tool-shell") }
func buildTestCompactBinary(t *testing.T) string { return buildTestBinary(t, "ext/relay-compact") }

func writeCLITestProfile(t *testing.T, baseURL string) string {
	t.Helper()
	dir := t.TempDir()
	manifest := fmt.Sprintf(`{
  "version": 3,
  "name": "cli-test",
  "provider": {
    "protocol": "openai_chat",
    "base_url": %q,
    "api_key_env": "TEST_KEY",
    "model": "gpt-test"
  },
  "options": { "max_tokens": 256 },
  "tools": [
    {
      "name": "bash",
      "description": "Run a shell command",
      "parameters": {
        "type": "object",
        "properties": { "command": { "type": "string" } },
        "required": ["command"]
      }
    }
  ]
}
`, strings.TrimRight(baseURL, "/"))
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}
