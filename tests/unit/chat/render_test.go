package chat_test

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"relay/ext/chat"
	"relay/internal/trace"
)

func TestTTYRendererFoldsLargeToolOutputAndExpandsErrors(t *testing.T) {
	var out, errOut bytes.Buffer
	ui := chat.NewTTYRenderer(&out, &errOut, func() int { return 80 })

	call := trace.Block{
		Type:  trace.BlockToolUse,
		ID:    "c1",
		Name:  "bash",
		Input: map[string]any{"command": "sed -n 1,100p big_test.js"},
	}
	ui.StartTools([]trace.Block{call})
	var raw strings.Builder
	for i := 1; i <= 100; i++ {
		line := fmt.Sprintf("stdout-line-%03d\n", i)
		raw.WriteString(line)
		ui.FeedToolProgress(line)
	}
	ui.FinishTools([]trace.Block{call}, []trace.Block{{
		Type:      trace.BlockToolResult,
		ToolUseID: "c1",
		Content:   raw.String(),
	}}, false)

	got := errOut.String()
	// Collapsed summary line must report line count and check mark, without dumping early lines after collapse.
	if !strings.Contains(got, "✓") || !strings.Contains(got, "100 lines") {
		t.Fatalf("expected collapsed summary with ✓ and 100 lines, got:\n%q", got)
	}
	// After the final clear escape, the collapsed output must NOT dump all 100 lines.
	lastClear := strings.LastIndex(got, "\x1b[J")
	if lastClear < 0 {
		t.Fatalf("expected ANSI clear sequence before collapsed summary, got:\n%q", got)
	}
	tail := got[lastClear:]
	if strings.Contains(tail, "stdout-line-001") || strings.Contains(tail, "stdout-line-050") {
		t.Fatalf("expected folded summary after clear, but raw lines leaked:\n%s", tail)
	}

	// Error tool call must show ✗ and at most the last 8 lines.
	errOut.Reset()
	errCall := trace.Block{Type: trace.BlockToolUse, ID: "c2", Name: "bash", Input: map[string]any{"command": "go test ./..."}}
	ui.StartTools([]trace.Block{errCall})
	var errBody strings.Builder
	for i := 1; i <= 15; i++ {
		fmt.Fprintf(&errBody, "err-detail-%02d\n", i)
	}
	ui.FinishTools([]trace.Block{errCall}, []trace.Block{{
		Type:      trace.BlockToolResult,
		ToolUseID: "c2",
		IsError:   true,
		Content:   errBody.String(),
	}}, false)
	egot := errOut.String()
	if !strings.Contains(egot, "✗") || !strings.Contains(egot, "err-detail-15") {
		t.Fatalf("expected error summary with ✗ and tail error line, got:\n%q", egot)
	}
	if strings.Contains(egot, "err-detail-01") {
		t.Fatalf("expected error tail capped at 8 lines, got:\n%s", egot)
	}
}

func TestTTYRendererVerboseModeAndFencedMarkdownAndHUD(t *testing.T) {
	var out, errOut bytes.Buffer
	ui := chat.NewTTYRenderer(&out, &errOut, func() int { return 80 })

	// 1. Verbose mode streams raw chunks verbatim.
	ui.SetVerbose(true)
	call := trace.Block{Type: trace.BlockToolUse, ID: "c1", Name: "bash", Input: map[string]any{"command": "echo hi"}}
	ui.StartTools([]trace.Block{call})
	ui.FeedToolProgress("raw-verbose-line\n")
	ui.FinishTools([]trace.Block{call}, []trace.Block{{Type: trace.BlockToolResult, ToolUseID: "c1", Content: "raw-verbose-line\n"}}, false)
	if !strings.Contains(errOut.String(), "raw-verbose-line") {
		t.Fatalf("expected verbose mode to print raw chunk, got:\n%q", errOut.String())
	}

	// 2. Streaming fenced code block styling.
	ui.WriteText("Hello ")
	ui.WriteText("world\n``")
	ui.WriteText("`go\nfmt.Println(1)\n```\nDone.")
	ui.FlushText()
	textOut := out.String()
	if !strings.Contains(textOut, "Hello world\n") || !strings.Contains(textOut, "│ ") || !strings.Contains(textOut, "fmt.Println(1)") || !strings.Contains(textOut, "Done.") {
		t.Fatalf("unexpected fenced markdown output:\n%q", textOut)
	}

	// 3. Compact usage HUD.
	errOut.Reset()
	ui.PrintUsageHUD("claude-sonnet-4-5", "medium", 18000, 420, 14000, 0, 200000)
	hud := errOut.String()
	if !strings.Contains(hud, "claude-sonnet-4-5 [medium]") || !strings.Contains(hud, "18.0k/200.0k (9%)") || !strings.Contains(hud, "cache 43%") {
		t.Fatalf("unexpected HUD output:\n%q", hud)
	}
}

func TestTTYRendererMinimalistBannerThinkingMetricsAndFooter(t *testing.T) {
	var out, errOut bytes.Buffer
	ui := chat.NewTTYRenderer(&out, &errOut, func() int { return 90 })

	// 1. Borderless startup banner.
	ui.PrintBanner(chat.BannerInfo{
		Model:     "anthropic/claude-sonnet-4-5",
		Thinking:  "medium",
		WorkDir:   "~/relay",
		GitBranch: "main",
		ToolCount: 12,
		MCPCount:  2,
		SessionID: "sess-1234567890abcdef",
	})
	banner := errOut.String()
	for _, want := range []string{"relay", "anthropic/claude-sonnet-4-5", "[medium]", "~/relay (main)", "12 tools", "2 mcp", "session sess-1234567"} {
		if !strings.Contains(banner, want) {
			t.Fatalf("banner missing %q, got:\n%s", want, banner)
		}
	}

	// 2. Short thinking stays visible in dim italic without fold notice.
	errOut.Reset()
	ui.StartThinking()
	ui.FeedThinking("Check the renderer layout.\nKeep scrollback native.")
	ui.EndThinking()
	shortThink := errOut.String()
	if !strings.Contains(shortThink, "\x1b[2;3m") || !strings.Contains(shortThink, "Check the renderer layout.") || !strings.Contains(shortThink, "Keep scrollback native.") {
		t.Fatalf("expected dim-italic short thinking, got:\n%q", shortThink)
	}
	if strings.Contains(shortThink, "/verbose for full") {
		t.Fatalf("short thinking should not show fold notice, got:\n%q", shortThink)
	}

	// 3. Long thinking folds to tail 3 lines + compact summary.
	errOut.Reset()
	ui.StartThinking()
	for i := 1; i <= 10; i++ {
		ui.FeedThinking(fmt.Sprintf("reasoning-step-%02d\n", i))
	}
	ui.EndThinking()
	longThink := errOut.String()
	lastClear := strings.LastIndex(longThink, "\x1b[J")
	if lastClear < 0 {
		t.Fatalf("expected clear before folded thinking, got:\n%q", longThink)
	}
	tail := longThink[lastClear:]
	if !strings.Contains(tail, "reasoning-step-10") || strings.Contains(tail, "reasoning-step-01") || !strings.Contains(tail, "10 lines · /verbose for full") {
		t.Fatalf("unexpected folded thinking tail:\n%q", tail)
	}

	// 4. Compact jcode-style turn metrics.
	errOut.Reset()
	ui.PrintTurnMetrics(2500*time.Millisecond, 12000, 350, 9000, 0)
	metrics := errOut.String()
	for _, want := range []string{"2.5s", "140.0 tps", "↑12.0k ↓350", "cache 42%"} {
		if !strings.Contains(metrics, want) {
			t.Fatalf("turn metrics missing %q, got:\n%q", want, metrics)
		}
	}

	// 5. Right-aligned footer HUD & narrow-terminal graceful degradation.
	info := chat.FooterInfo{
		WorkDir:   "~/Projects/relay",
		GitBranch: "main",
		InTokens:  28000,
		CtxWindow: 200000,
		Model:     "claude-sonnet-4-5",
		Thinking:  "medium",
	}
	full := chat.FormatFooter(info, 100)
	for _, want := range []string{"~/Projects/relay", "main", "28.0k/200.0k", "14%", "claude-sonnet-4-5", "medium"} {
		if !strings.Contains(full, want) {
			t.Fatalf("full footer missing %q, got:\n%q", want, full)
		}
	}
	narrow := chat.FormatFooter(info, 48)
	if narrow == "" || !strings.Contains(narrow, "claude-sonnet-4-5") {
		t.Fatalf("narrow footer unexpectedly dropped model, got:\n%q", narrow)
	}
	if strings.Contains(narrow, "~/Projects/relay") {
		t.Fatalf("narrow footer should drop cwd to avoid wrapping, got:\n%q", narrow)
	}
}
