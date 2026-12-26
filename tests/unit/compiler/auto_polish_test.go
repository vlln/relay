package compiler_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"relay/ext/compiler"
)

func TestDetectProviderRejectsUnknownPrefix(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-test")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("DEEPSEEK_API_KEY", "")
	_, err := compiler.DetectProvider("nonexistent/foo", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "unknown provider prefix") {
		t.Fatalf("expected unknown provider prefix error, got %v", err)
	}
	_, err = compiler.DetectProvider("openai/", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "missing model name") {
		t.Fatalf("expected missing model name error, got %v", err)
	}
	// Nested slash after valid provider prefix (e.g. OpenRouter model ID) stays allowed.
	cfg, err := compiler.DetectProvider("openai/anthropic/claude-3.5-sonnet", t.TempDir())
	if err != nil {
		t.Fatalf("unexpected error for nested model id: %v", err)
	}
	if cfg.Protocol != "openai_chat" || cfg.Model != "anthropic/claude-3.5-sonnet" {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}
}

func TestDetectProviderDeepSeekBaseURL(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("DEEPSEEK_API_KEY", "ds-test")
	t.Setenv("DEEPSEEK_BASE_URL", "http://127.0.0.1:19999/v1")

	cfg, err := compiler.DetectProvider("", t.TempDir())
	if err != nil {
		t.Fatalf("DetectProvider deepseek: %v", err)
	}
	if cfg.BaseURL != "http://127.0.0.1:19999/v1" {
		t.Fatalf("got BaseURL=%q want http://127.0.0.1:19999/v1", cfg.BaseURL)
	}
}

func TestDetectProviderMalformedConfigJSON(t *testing.T) {
	home := t.TempDir()
	relayDir := filepath.Join(home, ".relay")
	if err := os.MkdirAll(relayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(relayDir, "config.json"), []byte("{not valid json"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := compiler.DetectProvider("", home)
	if err == nil || !strings.Contains(err.Error(), "config.json") {
		t.Fatalf("expected config.json parse error, got %v", err)
	}
}

func TestBuildAutoValidatesToolSetsBeforeProvider(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("DEEPSEEK_API_KEY", "")
	_, err := compiler.BuildAuto(compiler.AutoConfig{
		WorkDir:  t.TempDir(),
		HomeDir:  t.TempDir(),
		ToolSets: []string{"bogus"},
	})
	if err == nil || !strings.Contains(err.Error(), "unknown tool_set") {
		t.Fatalf("expected unknown tool_set error before provider check, got %v", err)
	}
}

func TestChatCLIValidatesApproveBeforeProvider(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "relay")
	build := exec.Command("go", "build", "-o", bin, "relay/cmd/relay")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	cmd := exec.Command(bin, "chat", "--approve", "maybe", "-p", "hi")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected non-zero exit for --approve maybe, got output: %s", out)
	}
	if !strings.Contains(string(out), "invalid --approve") {
		t.Fatalf("expected invalid --approve message, got: %s", out)
	}
}
