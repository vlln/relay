package chat_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"relay/ext/chat"
)

func TestChatCompleteSlashSkillThinkingAndAtPath(t *testing.T) {
	tmp := t.TempDir()
	// Create a project skill and workspace files.
	skillDir := filepath.Join(tmp, ".relay", "skills", "pareto-opt")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\ndescription: test\n---\nbody"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tmp, "ext", "chat"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "ext", "chat", "render.go"), []byte("package chat\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "README.md"), []byte("# hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Slash command completion.
	if got := chat.CompleteLine(tmp, "/mo"); !slices.Equal(got, []string{"/model "}) {
		t.Fatalf("expected [/model ], got %v", got)
	}
	if got := chat.CompleteLine(tmp, "/"); len(got) < 10 {
		t.Fatalf("expected full slash command list on /, got %v", got)
	}

	// 2. /thinking argument completion.
	if got := chat.CompleteLine(tmp, "/thinking m"); !slices.Equal(got, []string{"medium "}) {
		t.Fatalf("expected [medium ], got %v", got)
	}

	// 3. /skill:<name> completion.
	if got := chat.CompleteLine(tmp, "/skill:par"); !slices.Contains(got, "/skill:pareto-opt ") {
		t.Fatalf("expected /skill:pareto-opt completion, got %v", got)
	}

	// 4. @path workspace directory & file completion.
	if got := chat.CompleteLine(tmp, "inspect @ex"); !slices.Equal(got, []string{"@ext/"}) {
		t.Fatalf("expected [@ext/], got %v", got)
	}
	if got := chat.CompleteLine(tmp, "inspect @ext/chat/ren"); !slices.Equal(got, []string{"@ext/chat/render.go "}) {
		t.Fatalf("expected [@ext/chat/render.go ], got %v", got)
	}
}

func TestFormatCompletionMenuPreservesExactWidthLabel(t *testing.T) {
	lines := chat.FormatCompletionMenu(
		[]string{"figure-to-code"},
		[]string{"Convert academic figures into clean vector code"},
		-1,
		80,
	)
	if len(lines) != 1 {
		t.Fatalf("expected 1 completion line, got %d: %v", len(lines), lines)
	}
	plain := stripANSI(lines[0])
	if !strings.Contains(plain, "figure-to-code") || strings.Contains(plain, "figure-to-cod…") {
		t.Fatalf("exact-width label must not clip with ellipsis, got %q", plain)
	}
	if !strings.Contains(plain, "Convert academic figures into clean vector code") {
		t.Fatalf("expected full description in completion menu, got %q", plain)
	}
}

