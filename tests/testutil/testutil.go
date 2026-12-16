package testutil

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"relay/internal/kernel"
	"relay/internal/profile"
)

var (
	binMu  sync.Mutex
	binDir string
	bins   = make(map[string]string)
)

// BuildBinary compiles relPkg (e.g. "cmd/relay", "ext/relay-tool-fs") once per test process.
func BuildBinary(t *testing.T, relPkg string) string {
	t.Helper()
	binMu.Lock()
	defer binMu.Unlock()
	if p, ok := bins[relPkg]; ok {
		return p
	}
	if binDir == "" {
		dir, err := os.MkdirTemp("", "relay-test-bins-*")
		if err != nil {
			t.Fatalf("mkdtemp test bins: %v", err)
		}
		binDir = dir
	}
	outPath := filepath.Join(binDir, filepath.Base(relPkg))
	cmd := exec.Command("go", "build", "-o", outPath, "./"+relPkg)
	cmd.Dir = RepoRoot()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build %s failed: %v\n%s", relPkg, err, string(out))
	}
	bins[relPkg] = outPath
	return outPath
}

func BuildRelay(t *testing.T) string   { return BuildBinary(t, "cmd/relay") }
func BuildShell(t *testing.T) string   { return BuildBinary(t, "ext/relay-tool-shell") }
func BuildCompact(t *testing.T) string { return BuildBinary(t, "ext/relay-compact") }

func WriteCLITestProfile(t *testing.T, baseURL string) string {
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

func WriteSSEText(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"usage\":{\"input_tokens\":1}}}\n\n")
	fmt.Fprintf(w, "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
	fmt.Fprintf(w, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", text)
	fmt.Fprintf(w, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n")
	fmt.Fprintf(w, "data: {\"type\":\"message_stop\"}\n\n")
}

type FuncSink func(kernel.Event)

func (f FuncSink) Emit(ev kernel.Event) { f(ev) }

func MakeProfile(t *testing.T, baseURL string, tools []profile.ToolDeclaration) *profile.EffectiveProfile {
	t.Helper()
	dir := t.TempDir()
	m := profile.Manifest{
		Version: 3,
		Name:    "boundary-test",
		Provider: profile.ProviderConfig{
			Protocol: profile.ProtocolAnthropic,
			BaseURL:  baseURL,
			Model:    "claude-test",
		},
		Options: profile.Options{MaxTokens: 512},
		Tools:   tools,
	}
	b, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), b, 0644); err != nil {
		t.Fatal(err)
	}
	prof, err := profile.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return prof
}

type MemSink struct {
	Mu     sync.Mutex
	Events []kernel.Event
	ch     chan kernel.Event
}

func NewMemSink() *MemSink {
	return &MemSink{ch: make(chan kernel.Event, 512)}
}

func (s *MemSink) Emit(ev kernel.Event) {
	s.Mu.Lock()
	s.Events = append(s.Events, ev)
	s.Mu.Unlock()
	select {
	case s.ch <- ev:
	default:
	}
}

func (s *MemSink) WaitTurnEnd(t *testing.T, timeout time.Duration) kernel.Event {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-s.ch:
			if ev.Type == "turn_end" {
				return ev
			}
		case <-deadline:
			t.Fatalf("timed out waiting for turn_end")
		}
	}
}

// RepoRoot returns the repository root directory regardless of the caller package's working directory.
func RepoRoot() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}
