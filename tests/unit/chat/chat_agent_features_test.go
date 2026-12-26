package chat_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestChatSkillInvokeHooksAndNestedAgentsMD(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell hook test uses POSIX sh")
	}
	bin := filepath.Join(t.TempDir(), "relay")
	if out, err := exec.Command("go", "build", "-o", bin, "relay/cmd/relay").CombinedOutput(); err != nil {
		t.Fatalf("go build relay: %v\n%s", err, out)
	}

	workDir := t.TempDir()
	relayHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Create .agents/skills/demo-skill/SKILL.md
	skillDir := filepath.Join(workDir, ".agents", "skills", "demo-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: demo-skill\ndescription: demo\n---\nSKILL_MARKER_999\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Create nested subdirectory with AGENTS.md + target file
	subDir := filepath.Join(workDir, "subpkg")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "AGENTS.md"), []byte("SUBPKG_RULE_777"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "hello.txt"), []byte("HELLO_FILE"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Configure pre_tool_use hook blocking bash + turn_end hook writing marker file
	turnMarker := filepath.Join(workDir, "turn_end_ran.txt")
	if err := os.MkdirAll(filepath.Join(workDir, ".relay"), 0o755); err != nil {
		t.Fatal(err)
	}
	hooksCfg := map[string]any{
		"hooks": map[string]any{
			"pre_tool_use": []map[string]any{
				{"matcher": "bash", "command": `echo "no bash allowed" >&2; exit 2`},
			},
			"turn_end": []map[string]any{
				{"command": "cat > " + turnMarker},
			},
		},
	}
	hb, _ := json.Marshal(hooksCfg)
	if err := os.WriteFile(filepath.Join(workDir, ".relay", "config.json"), hb, 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var reqBodies []string
	turn := 0
	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw bytes.Buffer
		_, _ = raw.ReadFrom(r.Body)
		mu.Lock()
		turn++
		cur := turn
		reqBodies = append(reqBodies, raw.String())
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch cur {
		case 1:
			// Ask to read subpkg/hello.txt AND try blocked bash
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","tool_calls":[` +
				`{"id":"c1","type":"function","function":{"name":"read","arguments":"{\"path\":\"subpkg/hello.txt\"}"}},` +
				`{"id":"c2","type":"function","function":{"name":"bash","arguments":"{\"command\":\"echo hi\"}"}}` +
				`]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ALL_DONE"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
		}
	}))
	defer mockSrv.Close()

	cmd := exec.Command(bin, "chat", "--cwd", workDir, "--tool-sets", "pi", "--thinking", "low", "-p", "/skill:demo-skill check subpkg")
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + relayHome,
		"RELAY_HOME=" + relayHome,
		"OPENAI_API_KEY=sk-test",
		"OPENAI_BASE_URL=" + mockSrv.URL,
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("relay chat failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "ALL_DONE") {
		t.Fatalf("expected ALL_DONE, got stdout=%q", stdout.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reqBodies) < 2 {
		t.Fatalf("expected at least 2 model requests, got %d", len(reqBodies))
	}
	// 1. /skill:demo-skill expanded into turn 1 prompt + reasoning_effort=low sent.
	if !strings.Contains(reqBodies[0], "SKILL_MARKER_999") || !strings.Contains(reqBodies[0], `"reasoning_effort":"low"`) {
		t.Fatalf("turn 1 missing expanded skill or reasoning_effort: %s", reqBodies[0])
	}
	// 2. Turn 2 tool results contain nested subpkg/AGENTS.md AND pre_tool_use hook block reason.
	if !strings.Contains(reqBodies[1], "SUBPKG_RULE_777") {
		t.Fatalf("turn 2 missing nested subpkg/AGENTS.md: %s", reqBodies[1])
	}
	if !strings.Contains(reqBodies[1], "no bash allowed") {
		t.Fatalf("turn 2 missing pre_tool_use hook block reason: %s", reqBodies[1])
	}
	// 3. turn_end hook ran and wrote marker file.
	markerBytes, err := os.ReadFile(turnMarker)
	if err != nil || !strings.Contains(string(markerBytes), `"status":"completed"`) {
		t.Fatalf("turn_end hook marker missing or invalid: %q err=%v", string(markerBytes), err)
	}
	_ = fmt.Sprint(stderr.String())
}

func TestChatProjectSkillPrecedenceHooksWithoutCWDAndSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh + symlink test")
	}
	bin := filepath.Join(t.TempDir(), "relay")
	if out, err := exec.Command("go", "build", "-o", bin, "relay/cmd/relay").CombinedOutput(); err != nil {
		t.Fatalf("go build relay: %v\n%s", err, out)
	}

	homeDir := t.TempDir()
	workDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Duplicate skill in global (~/.agents/skills/dup) and project (<workDir>/.agents/skills/dup).
	gDup := filepath.Join(homeDir, ".agents", "skills", "dup")
	pDup := filepath.Join(workDir, ".agents", "skills", "dup")
	if err := os.MkdirAll(gDup, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(pDup, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gDup, "SKILL.md"), []byte("---\nname: dup\ndescription: GLOBAL\n---\nGLOBAL_BODY_111\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pDup, "SKILL.md"), []byte("---\nname: dup\ndescription: PROJECT\n---\nPROJECT_BODY_222\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Extra regular skill + symlinked skill to verify symlink discovery & sorted available list.
	aSkill := filepath.Join(workDir, ".agents", "skills", "askill")
	if err := os.MkdirAll(aSkill, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(aSkill, "SKILL.md"), []byte("---\nname: askill\ndescription: A\n---\nA_BODY\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	extSym := filepath.Join(t.TempDir(), "zsym-target")
	if err := os.MkdirAll(extSym, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extSym, "SKILL.md"), []byte("---\nname: zsym\ndescription: Z\n---\nSYMLINK_BODY_333\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extSym, filepath.Join(workDir, ".agents", "skills", "zsym")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	// Project-level pre_tool_use hook blocking bash (must trigger even WITHOUT --cwd).
	escapedMarker := filepath.Join(workDir, "bash_escaped.txt")
	if err := os.MkdirAll(filepath.Join(workDir, ".relay"), 0o755); err != nil {
		t.Fatal(err)
	}
	hooksCfg := `{"hooks":{"pre_tool_use":[{"matcher":"bash","command":"echo PROJ_BLOCK_NO_CWD >&2; exit 2"}]}}`
	if err := os.WriteFile(filepath.Join(workDir, ".relay", "config.json"), []byte(hooksCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var reqBodies []string
	turn := 0
	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw bytes.Buffer
		_, _ = raw.ReadFrom(r.Body)
		mu.Lock()
		turn++
		cur := turn
		reqBodies = append(reqBodies, raw.String())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if cur == 1 {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"touch ` + escapedMarker + `\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
	}))
	defer mockSrv.Close()

	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + homeDir,
		"RELAY_HOME=" + filepath.Join(homeDir, ".relay"),
		"OPENAI_API_KEY=sk-test",
		"OPENAI_BASE_URL=" + mockSrv.URL,
	}

	// Run from workDir WITHOUT --cwd: verifies both P0-1 (/skill:dup -> PROJECT_BODY_222) and P0-2 (project hook blocks bash).
	cmd := exec.Command(bin, "chat", "--tool-sets", "pi", "-p", "/skill:dup")
	cmd.Dir = workDir
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("relay chat /skill:dup failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(escapedMarker); !os.IsNotExist(err) {
		t.Fatalf("project pre_tool_use hook failed to block bash without --cwd (marker created)")
	}
	mu.Lock()
	if len(reqBodies) < 2 {
		mu.Unlock()
		t.Fatalf("expected 2 requests, got %d", len(reqBodies))
	}
	if !strings.Contains(reqBodies[0], "PROJECT_BODY_222") || strings.Contains(reqBodies[0], "GLOBAL_BODY_111") {
		mu.Unlock()
		t.Fatalf("expected project skill to override global in /skill:dup, got:\n%s", reqBodies[0])
	}
	if !strings.Contains(reqBodies[1], "PROJ_BLOCK_NO_CWD") {
		mu.Unlock()
		t.Fatalf("expected project hook block reason in turn 2, got:\n%s", reqBodies[1])
	}
	reqBodies = nil
	turn = 0
	mu.Unlock()

	// Verify /skill:nope prints deterministically sorted available skills including symlinked zsym.
	nopeCmd := exec.Command(bin, "chat", "--tool-sets", "pi", "-p", "/skill:nope")
	nopeCmd.Dir = workDir
	nopeCmd.Env = env
	out, err := nopeCmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected /skill:nope to fail, got output:\n%s", out)
	}
	if !strings.Contains(string(out), "available: askill, dup, zsym") {
		t.Fatalf("expected sorted available skills including symlinked zsym, got:\n%s", out)
	}
}
