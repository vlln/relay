//go:build darwin || linux

package integration_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestChatLineEditorEmptyEnterOverlapPasteExactWidthWrapAndCtrlL(t *testing.T) {
	h := startPTYChat(t)

	readLastUserPrompt := func() string {
		t.Helper()
		select {
		case body := <-h.bodies:
			var req struct {
				Messages []struct {
					Role    string `json:"role"`
					Content any    `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				t.Fatalf("unmarshal request: %v", err)
			}
			for i := len(req.Messages) - 1; i >= 0; i-- {
				if req.Messages[i].Role == "user" {
					if s, ok := req.Messages[i].Content.(string); ok {
						return s
					}
				}
			}
			t.Fatalf("no user message in request: %s", string(body))
			return ""
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for model request; screen:\n%s", h.screen.snapshot())
			return ""
		}
	}

	// 1. Pressing Enter on an empty line must immediately redraw the prompt on the next row.
	promptCount := func(s *vtScreen) int {
		return strings.Count(s.snapshot(), "] >")
	}
	beforeCount := 0
	h.mu.Lock()
	beforeCount = promptCount(h.screen)
	h.mu.Unlock()

	h.send("\r")
	h.waitFor(func(s *vtScreen) bool {
		return promptCount(s) > beforeCount
	}, 5*time.Second)

	// 2. Bracketed paste with an extra ESC immediately before \x1b[201~ must exit paste mode cleanly.
	h.send("\x1b[200~hello\x1b\x1b[201~world\r")
	if got := readLastUserPrompt(); got != "helloworld" {
		t.Fatalf("overlap-ESC bracketed paste submitted %q, want %q", got, "helloworld")
	}
	h.waitFor(func(s *vtScreen) bool {
		return strings.Contains(s.snapshot(), "[usage]") && strings.HasSuffix(strings.TrimSpace(s.line(s.r)), "] >")
	}, 5*time.Second)

	// 3. Exact terminal width (80 cols) + Left Arrow + insert must not corrupt the row above the prompt.
	h.mu.Lock()
	promptRow := h.screen.r
	promptPrefix := h.screen.line(promptRow)
	aboveLineBefore := ""
	if promptRow > 0 {
		aboveLineBefore = h.screen.line(promptRow - 1)
	}
	h.mu.Unlock()

	// Fill prompt row to exact 80 columns (len(promptPrefix) includes trailing space after ">").
	promptLen := len([]rune(promptPrefix)) + 1 // trailing space after "] >" is trimmed by s.line()
	exactFill := strings.Repeat("a", 80-promptLen)
	h.send(exactFill)
	time.Sleep(120 * time.Millisecond)
	// Move left once from column 80 and insert 'X' -> forces redraw from exact-wrap state.
	h.send("\x1b[DX")
	time.Sleep(120 * time.Millisecond)

	h.mu.Lock()
	if promptRow > 0 {
		if gotAbove := h.screen.line(promptRow - 1); gotAbove != aboveLineBefore {
			h.mu.Unlock()
			t.Fatalf("exact-width wrap redraw corrupted row above prompt:\n  before: %q\n  after:  %q", aboveLineBefore, gotAbove)
		}
	}
	h.mu.Unlock()

	h.send("\r")
	wantExact := exactFill[:len(exactFill)-1] + "Xa"
	if got := readLastUserPrompt(); got != wantExact {
		t.Fatalf("exact-width wrap edit submitted %q, want %q", got, wantExact)
	}
	h.waitFor(func(s *vtScreen) bool {
		return strings.HasSuffix(strings.TrimSpace(s.line(s.r)), "] >")
	}, 5*time.Second)

	// 4. Ctrl+L on a wrapped multi-line input must clear cleanly and redraw from row 0.
	longLine := strings.Repeat("b", 95)
	h.send(longLine)
	time.Sleep(120 * time.Millisecond)
	h.send("\x0cZ")
	h.waitFor(func(s *vtScreen) bool {
		return strings.Contains(s.line(0), "] >") && strings.Contains(s.snapshot(), "Z")
	}, 5*time.Second)
	h.send("\r")
	if got := readLastUserPrompt(); got != longLine+"Z" {
		t.Fatalf("Ctrl+L wrapped edit submitted %q, want %q", got, longLine+"Z")
	}

	h.send("/quit\r")
}
