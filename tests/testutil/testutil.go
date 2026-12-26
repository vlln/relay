package testutil

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"relay/ext/provider"
	"relay/ext/store"
	"relay/internal/kernel"
	"relay/internal/profile"
)

// SkipOnWindows skips tests whose semantics depend on POSIX signals, process
// groups, or /proc, which have no Windows equivalent.
func SkipOnWindows(t *testing.T, reason string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip(reason)
	}
}

// SkipIfWindowsNoShell skips tests that drive /bin/sh scripts or POSIX
// process/signal APIs, which Windows does not provide.
func SkipIfWindowsNoShell(t *testing.T, reason string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip(reason)
	}
}

// SkipOnChmodUnsupported skips tests that rely on chmod-style read-only
// directories to provoke write failures; Windows does not enforce them.
func SkipOnChmodUnsupported(t *testing.T, reason string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip(reason)
	}
}

// ExeName returns name with the platform executable suffix appended on Windows.
func ExeName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

var (
	binMu  sync.Mutex
	binDir string
	bins   = make(map[string]string)
)

const testBinsPrefix = "relay-test-bins-"

// pruneStaleTestBinDirs removes relay-test-bins-* temp directories left behind by exited
// test processes so repeated `go test` runs do not accumulate gigabytes in os.TempDir().
func pruneStaleTestBinDirs() {
	tmp := os.TempDir()
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return
	}
	selfPID := os.Getpid()
	for _, ent := range entries {
		if !ent.IsDir() || !strings.HasPrefix(ent.Name(), testBinsPrefix) {
			continue
		}
		rest := strings.TrimPrefix(ent.Name(), testBinsPrefix)
		full := filepath.Join(tmp, ent.Name())
		// New format: relay-test-bins-<pid>-<rand>
		if dash := strings.IndexByte(rest, '-'); dash > 0 {
			if pid, err := strconv.Atoi(rest[:dash]); err == nil && pid > 0 {
				if pid == selfPID {
					continue
				}
				if runtime.GOOS != "windows" {
					if !isPIDAlive(pid) {
						_ = os.RemoveAll(full)
					}
					continue
				}
			}
		}
		// Legacy format (or Windows): prune directories older than 10 minutes.
		if info, err := ent.Info(); err == nil && time.Since(info.ModTime()) > 10*time.Minute {
			_ = os.RemoveAll(full)
		}
	}
}

// BuildBinary compiles relPkg (e.g. "cmd/relay", "ext/relay-tool-fs") once per test process.
func BuildBinary(t *testing.T, relPkg string) string {
	t.Helper()
	binMu.Lock()
	defer binMu.Unlock()
	if p, ok := bins[relPkg]; ok {
		return p
	}
	if binDir == "" {
		pruneStaleTestBinDirs()
		dir, err := os.MkdirTemp("", fmt.Sprintf("%s%d-*", testBinsPrefix, os.Getpid()))
		if err != nil {
			t.Fatalf("mkdtemp test bins: %v", err)
		}
		binDir = dir
	}
	outPath := filepath.Join(binDir, ExeName(filepath.Base(relPkg)))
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

func MakeProfile(t testing.TB, baseURL string, tools []profile.ToolDeclaration) *profile.EffectiveProfile {
	return MakeProfileForProtocol(t, string(provider.ProtocolAnthropic), baseURL, tools)
}

func MakeProfileForProtocol(t testing.TB, proto, baseURL string, tools []profile.ToolDeclaration) *profile.EffectiveProfile {
	t.Helper()
	dir := t.TempDir()
	m := map[string]any{
		"version": 3,
		"name":    "boundary-test",
		"provider": map[string]any{
			"protocol": proto,
			"base_url": baseURL,
			"model":    "claude-test",
		},
		"options": map[string]any{"max_tokens": 512},
		"tools":   tools,
	}
	b, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	prof, err := store.LoadProfile(dir)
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

type SSEToolCall struct {
	ID    string
	Name  string
	Input any
}

func WriteAnthropicToolUseSSE(w http.ResponseWriter, msgID string, inTok, outTok int, calls ...SSEToolCall) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":%q,\"usage\":{\"input_tokens\":%d}}}\n\n", msgID, inTok)
	for i, c := range calls {
		argsJSON, _ := json.Marshal(c.Input)
		fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":%d,\"content_block\":{\"type\":\"tool_use\",\"id\":%q,\"name\":%q,\"input\":{}}}\n\n", i, c.ID, c.Name)
		mid := len(argsJSON) / 2
		for _, part := range []string{string(argsJSON[:mid]), string(argsJSON[mid:])} {
			if part == "" {
				continue
			}
			pj, _ := json.Marshal(part)
			fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":%d,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":%s}}\n\n", i, pj)
		}
		fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":%d}\n\n", i)
	}
	fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":%d}}\n\n", outTok)
	fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
}

func WriteAnthropicTextSSE(w http.ResponseWriter, msgID string, inTok, outTok int, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":%q,\"usage\":{\"input_tokens\":%d}}}\n\n", msgID, inTok)
	fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
	tj, _ := json.Marshal(text)
	fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%s}}\n\n", tj)
	fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
	fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":%d}}\n\n", outTok)
	fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
}
