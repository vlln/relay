//go:build darwin || linux

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"relay/tests/testutil"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"
)

// vtScreen is a minimal VT100/xterm screen emulator used to verify what the user
// actually sees on screen after raw-mode editing, not just what gets submitted.
type vtScreen struct {
	rows, cols int
	grid       [][]rune // -1 marks continuation cell of a wide character
	r, c       int
	pending    []byte
	raw        bytes.Buffer
}

func newVTScreen(rows, cols int) *vtScreen {
	s := &vtScreen{rows: rows, cols: cols}
	s.grid = make([][]rune, rows)
	for i := range s.grid {
		s.grid[i] = make([]rune, cols)
	}
	return s
}

func testCellWidth(r rune) int {
	if r < 0x20 || unicode.Is(unicode.Mn, r) {
		return 0
	}
	if r >= 0x2e80 {
		return 2
	}
	return 1
}

func (s *vtScreen) scrollUp() {
	s.grid = append(s.grid[1:], make([]rune, s.cols))
	s.r = s.rows - 1
}

func (s *vtScreen) feed(p []byte) {
	s.raw.Write(p)
	data := append(append([]byte(nil), s.pending...), p...)
	s.pending = nil
	for len(data) > 0 {
		b := data[0]
		if b == 0x1b {
			if len(data) == 1 {
				s.pending = data
				return
			}
			switch data[1] {
			case '[':
				j := 2
				for j < len(data) && !(data[j] >= 0x40 && data[j] <= 0x7e) {
					j++
				}
				if j >= len(data) {
					s.pending = data
					return
				}
				s.csi(string(data[2:j]), data[j])
				data = data[j+1:]
				continue
			case ']':
				j := 2
				for j < len(data) && data[j] != 0x07 {
					if data[j] == 0x1b && j+1 < len(data) && data[j+1] == '\\' {
						j++
						break
					}
					j++
				}
				if j >= len(data) {
					s.pending = data
					return
				}
				data = data[j+1:]
				continue
			default:
				data = data[2:]
				continue
			}
		}
		switch b {
		case '\r':
			s.c = 0
		case '\n':
			s.r++
			if s.r >= s.rows {
				s.scrollUp()
			}
		case '\b':
			if s.c > 0 {
				s.c--
			}
		default:
			if b >= 0x20 {
				if !utf8.FullRune(data) {
					s.pending = data
					return
				}
				r, size := utf8.DecodeRune(data)
				w := testCellWidth(r)
				if s.c >= s.cols {
					s.c = 0
					s.r++
					if s.r >= s.rows {
						s.scrollUp()
					}
				}
				if w > 0 && s.r < s.rows && s.c < s.cols {
					s.grid[s.r][s.c] = r
					if w == 2 && s.c+1 < s.cols {
						s.grid[s.r][s.c+1] = -1
					}
				}
				s.c += w
				data = data[size:]
				continue
			}
		}
		data = data[1:]
	}
}

func (s *vtScreen) csi(params string, final byte) {
	n := 1
	if params != "" && params[0] != '?' {
		v := 0
		for i := 0; i < len(params); i++ {
			if params[i] >= '0' && params[i] <= '9' {
				v = v*10 + int(params[i]-'0')
			} else {
				break
			}
		}
		if v > 0 {
			n = v
		}
	}
	switch final {
	case 'A':
		s.r -= n
		if s.r < 0 {
			s.r = 0
		}
	case 'B':
		s.r += n
		if s.r >= s.rows {
			s.r = s.rows - 1
		}
	case 'C':
		s.c += n
		if s.c >= s.cols {
			s.c = s.cols - 1
		}
	case 'D':
		s.c -= n
		if s.c < 0 {
			s.c = 0
		}
	case 'K':
		if params != "2" {
			for c := s.c; c < s.cols; c++ {
				s.grid[s.r][c] = 0
			}
		} else {
			s.grid[s.r] = make([]rune, s.cols)
		}
	case 'J':
		if params == "2" || params == "" {
			for i := range s.grid {
				s.grid[i] = make([]rune, s.cols)
			}
		}
	case 'H':
		s.r, s.c = 0, 0
	}
}

func (s *vtScreen) line(row int) string {
	if row < 0 || row >= s.rows {
		return ""
	}
	var sb strings.Builder
	for _, r := range s.grid[row] {
		if r <= 0 {
			continue
		}
		sb.WriteRune(r)
	}
	return strings.TrimRight(sb.String(), " ")
}

func (s *vtScreen) promptInput() string {
	for r := s.rows - 1; r >= 0; r-- {
		line := s.line(r)
		if idx := strings.LastIndex(line, "] >"); idx >= 0 {
			return strings.TrimPrefix(line[idx+len("] >"):], " ")
		}
	}
	return ""
}

func (s *vtScreen) snapshot() string {
	var lines []string
	for r := 0; r < s.rows; r++ {
		if l := s.line(r); l != "" {
			lines = append(lines, l)
		}
	}
	return strings.Join(lines, "\n")
}

type ptyChatHarness struct {
	t          *testing.T
	master     *os.File
	slave      *os.File
	cmd        *exec.Cmd
	bodies     chan []byte
	origTermio syscall.Termios

	mu       sync.Mutex
	screen   *vtScreen
	done     chan error
	waitOnce sync.Once
	waitErr  error
}

func startPTYChat(t *testing.T, extraArgs ...string) *ptyChatHarness {
	return startPTYChatWithHandler(t, nil, extraArgs...)
}

func startPTYChatWithHandler(t *testing.T, handler http.HandlerFunc, extraArgs ...string) *ptyChatHarness {
	return startPTYChatWithEnv(t, handler, nil, extraArgs...)
}

func startPTYChatWithEnv(t *testing.T, handler http.HandlerFunc, extraEnv []string, extraArgs ...string) *ptyChatHarness {
	t.Helper()
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bodies := make(chan []byte, 32)
	if handler == nil {
		handler = func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			bodies <- b
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "c1",
				"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 1, "total_tokens": 11},
				"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok"}}},
			})
		}
	}
	stub := httptest.NewServer(handler)
	t.Cleanup(stub.Close)

	profDir := testutil.WriteCLITestProfile(t, stub.URL)
	sessDir := filepath.Join(tmp, "session")
	master, slave := openUTF8TestPTY(t)
	setPTYWinsize(t, slave, 24, 80)
	origTermios := getPTYTermios(t, slave)

	args := append([]string{"chat", "--profile", profDir, "--session", sessDir, "--cwd", workDir}, extraArgs...)
	cmd := exec.Command(relayBin, args...)
	cmd.Env = append(os.Environ(),
		"HOME="+filepath.Join(tmp, "home"),
		"RELAY_HOME="+filepath.Join(tmp, "home", ".relay"),
		"TEST_KEY=dummy",
		"TERM=xterm-256color",
		"NO_COLOR=1",
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	h := &ptyChatHarness{
		t: t, master: master, slave: slave, cmd: cmd,
		bodies: bodies, screen: newVTScreen(24, 80), origTermio: origTermios,
		done: make(chan error, 1),
	}
	go func() { h.done <- cmd.Wait() }()
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				h.mu.Lock()
				h.screen.feed(buf[:n])
				h.mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()

	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		h.waitProcess()
		_ = slave.Close()
		_ = master.Close()
	})

	h.waitFor(func(s *vtScreen) bool {
		return s.promptInput() == "" && strings.Contains(s.snapshot(), "type /help for commands")
	}, 15*time.Second)
	if tio := getPTYTermios(t, slave); tio.Lflag&(syscall.ICANON|syscall.ECHO) != 0 {
		t.Fatalf("expected raw line editor active (ICANON/ECHO off), got Lflag=%#x", tio.Lflag)
	}
	return h
}

func (h *ptyChatHarness) waitFor(cond func(*vtScreen) bool, timeout time.Duration) {
	h.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		ok := cond(h.screen)
		h.mu.Unlock()
		if ok {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	rawStr := h.screen.raw.String()
	if len(rawStr) > 1200 {
		rawStr = rawStr[len(rawStr)-1200:]
	}
	h.t.Fatalf("timed out waiting on screen; current screen:\n%s\nlast prompt input: %q\nraw tail: %q", h.screen.snapshot(), h.screen.promptInput(), rawStr)
}

func (h *ptyChatHarness) send(s string) {
	h.t.Helper()
	if _, err := io.WriteString(h.master, s); err != nil {
		h.t.Fatalf("write to PTY master: %v", err)
	}
}

func (h *ptyChatHarness) expectPromptInput(want string) {
	h.t.Helper()
	h.waitFor(func(s *vtScreen) bool { return s.promptInput() == want }, 5*time.Second)
	time.Sleep(60 * time.Millisecond)
	got := h.promptInputNow()
	if got != want {
		h.mu.Lock()
		defer h.mu.Unlock()
		rawStr := h.screen.raw.String()
		if len(rawStr) > 800 {
			rawStr = rawStr[len(rawStr)-800:]
		}
		h.t.Fatalf("prompt input changed after settling: got %q, want %q; screen:\n%s\nraw tail: %q", got, want, h.screen.snapshot(), rawStr)
	}
}

func (h *ptyChatHarness) promptInputNow() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.screen.promptInput()
}

func (h *ptyChatHarness) nextUserText(timeout time.Duration) string {
	h.t.Helper()
	select {
	case b := <-h.bodies:
		return lastUserText(h.t, b)
	case <-time.After(timeout):
		h.t.Fatal("timed out waiting for model request")
		return ""
	}
}

func (h *ptyChatHarness) waitProcess() error {
	h.waitOnce.Do(func() {
		ch := make(chan error, 1)
		go func() { ch <- <-h.done }()
		select {
		case h.waitErr = <-ch:
		case <-time.After(8 * time.Second):
			h.waitErr = context.DeadlineExceeded
		}
	})
	return h.waitErr
}

func (h *ptyChatHarness) quitCleanly() {
	h.t.Helper()
	h.send("/quit\r")
	ch := make(chan error, 1)
	go func() { ch <- h.waitProcess() }()
	select {
	case err := <-ch:
		if err != nil {
			h.t.Fatalf("chat exited with error: %v", err)
		}
	case <-time.After(10 * time.Second):
		h.t.Fatal("chat did not exit after /quit")
	}
	after := getPTYTermios(h.t, h.slave)
	if after.Iflag != h.origTermio.Iflag || after.Lflag != h.origTermio.Lflag {
		h.t.Fatalf("termios not restored after /quit: got Iflag=%#x Lflag=%#x, want Iflag=%#x Lflag=%#x",
			after.Iflag, after.Lflag, h.origTermio.Iflag, h.origTermio.Lflag)
	}
}

func TestChatLineEditorDeletesWideCharsCleanlyOnScreen(t *testing.T) {
	h := startPTYChat(t)

	// 1. Type 4 CJK chars (8 columns), Backspace twice: screen must show exactly "中文".
	h.send("中文测试")
	h.expectPromptInput("中文测试")
	h.send("\x7f\x7f")
	h.expectPromptInput("中文")
	h.send("\r")
	if got := h.nextUserText(10 * time.Second); got != "中文" {
		t.Fatalf("model received %q, want %q", got, "中文")
	}
	h.expectPromptInput("")

	// 2. Ctrl+W on CJK must erase all 8 columns from screen, leaving empty input.
	h.send("你好世界")
	h.expectPromptInput("你好世界")
	h.send("\x17")
	h.expectPromptInput("")

	// 3. Mid-line editing with arrow keys and CJK backspace + Ctrl+U.
	h.send("ab中cd")
	h.expectPromptInput("ab中cd")
	h.send("\x1b[D\x1b[D") // left twice, cursor between 中 and c
	h.send("\x7f")         // deletes 中
	h.expectPromptInput("abcd")
	h.send("\x05") // Ctrl+E to end of line
	h.send("\x15") // Ctrl+U kills everything left of cursor (whole line at end)
	h.expectPromptInput("")

	// 4. History recall with Up arrow on an idle prompt, then clear with Ctrl+U.
	h.send("历史条目甲\r")
	if got := h.nextUserText(10 * time.Second); got != "历史条目甲" {
		t.Fatalf("model received %q, want %q", got, "历史条目甲")
	}
	h.expectPromptInput("")
	h.send("\x1b[A")
	h.expectPromptInput("历史条目甲")
	h.send("\x15")
	h.expectPromptInput("")

	// 5. Bracketed paste converts multi-line paste into one buffer without submitting.
	h.send("\x1b[200~第一行\r\n第二行\x1b[201~")
	h.expectPromptInput("第一行 第二行")
	select {
	case b := <-h.bodies:
		t.Fatalf("pasted text must not auto-submit before Enter, got request %s", b)
	case <-time.After(250 * time.Millisecond):
	}
	h.send("\r")
	if got := h.nextUserText(10 * time.Second); got != "第一行 第二行" {
		t.Fatalf("model received pasted prompt %q, want %q", got, "第一行 第二行")
	}
	h.expectPromptInput("")

	h.quitCleanly()
}

func TestChatLineEditorApprovalAndWrappedCJKLine(t *testing.T) {
	var mu sync.Mutex
	var bodies [][]byte
	stubHandler := func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, b)
		n := len(bodies)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "a1",
				"choices": []any{map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []any{map[string]any{
							"id":       "tc1",
							"type":     "function",
							"function": map[string]any{"name": "bash", "arguments": `{"command":"echo hi"}`},
						}},
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "a2",
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "approved-ok"}}},
		})
	}
	h := startPTYChatWithHandler(t, stubHandler, "--approve", "ask")

	// Wrapped long CJK line (>80 columns): Ctrl+U must clear all wrapped rows.
	h.send(strings.Repeat("宽", 45))
	h.waitFor(func(s *vtScreen) bool { return strings.Count(s.snapshot(), "宽") == 45 }, 5*time.Second)
	h.send("\x15")
	h.waitFor(func(s *vtScreen) bool {
		return s.promptInput() == "" && !strings.Contains(s.snapshot(), "宽")
	}, 5*time.Second)

	// Trigger tool call which asks for approval over the same raw editor.
	h.send("触发工具\r")
	h.waitFor(func(s *vtScreen) bool { return strings.Contains(s.snapshot(), "[approve] allow bash") }, 15*time.Second)

	// Type junk CJK, erase cleanly with Backspace: approval question must remain intact.
	apSuffix := `command="echo hi")? [y/n/always]:` // s.line trims trailing spaces
	h.send("垃圾输入")
	h.waitFor(func(s *vtScreen) bool {
		for r := 0; r < s.rows; r++ {
			if strings.HasPrefix(s.line(r), "[approve] allow bash") && strings.HasSuffix(s.line(r), apSuffix+" 垃圾输入") {
				return true
			}
		}
		return false
	}, 5*time.Second)
	h.send("\x7f\x7f\x7f\x7f")
	h.waitFor(func(s *vtScreen) bool {
		for r := 0; r < s.rows; r++ {
			l := s.line(r)
			if strings.HasPrefix(l, "[approve] allow bash") && strings.HasSuffix(l, apSuffix) {
				return true
			}
		}
		return false
	}, 5*time.Second)
	h.send("y\r")

	// Second HTTP request should carry the tool result after approval.
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(bodies)
		mu.Unlock()
		if n >= 2 {
			mu.Lock()
			req2 := string(bodies[1])
			mu.Unlock()
			if !strings.Contains(req2, "tool_call_id") && !strings.Contains(req2, `"role":"tool"`) {
				t.Fatalf("expected tool result in second request, got %s", req2)
			}
			h.waitFor(func(s *vtScreen) bool { return strings.Contains(s.snapshot(), "approved-ok") }, 10*time.Second)
			h.quitCleanly()
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for post-approval model request")
}

func TestChatWindowTitleIconSetAndRestored(t *testing.T) {
	h := startPTYChat(t)
	h.waitFor(func(s *vtScreen) bool {
		return strings.Contains(s.raw.String(), "\x1b[22;2t") &&
			strings.Contains(s.raw.String(), "\x1b]2;⚡ Relay — repo\x1b\\")
	}, 5*time.Second)

	h.send("hi\r")
	if got := h.nextUserText(10 * time.Second); got != "hi" {
		t.Fatalf("model received %q, want hi", got)
	}
	h.waitFor(func(s *vtScreen) bool {
		return strings.Contains(s.raw.String(), "\x1b]2;⠋ Relay — repo\x1b\\")
	}, 5*time.Second)

	h.quitCleanly()
	h.mu.Lock()
	raw := h.screen.raw.String()
	h.mu.Unlock()
	popIdx := strings.LastIndex(raw, "\x1b[23;2t")
	lastTitleIdx := strings.LastIndex(raw, "\x1b]2;")
	if popIdx < 0 || popIdx < lastTitleIdx {
		t.Fatalf("expected XTWINOPS title pop after last title set on exit (pop=%d, lastTitle=%d)", popIdx, lastTitleIdx)
	}
}

func TestChatWindowTitleDisabledByEnv(t *testing.T) {
	h := startPTYChatWithEnv(t, nil, []string{"RELAY_TITLE=0"})
	h.quitCleanly()
	h.mu.Lock()
	raw := h.screen.raw.String()
	h.mu.Unlock()
	if strings.Contains(raw, "\x1b]2;") || strings.Contains(raw, "\x1b[22;2t") {
		t.Fatalf("RELAY_TITLE=0 must suppress window title sequences, got raw containing title escapes")
	}
}

func TestChatWindowTitleAbsentOnNonTTYStdout(t *testing.T) {
	relayBin := testutil.BuildRelay(t)
	tmp := t.TempDir()
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "c1", "usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok"}}},
		})
	}))
	defer stub.Close()
	profDir := testutil.WriteCLITestProfile(t, stub.URL)
	cmd := exec.Command(relayBin, "chat", "--profile", profDir, "--session", filepath.Join(tmp, "s"), "--cwd", tmp)
	cmd.Env = append(os.Environ(), "HOME="+tmp, "RELAY_HOME="+filepath.Join(tmp, ".relay"), "TEST_KEY=dummy", "TERM=xterm-256color")
	cmd.Stdin = strings.NewReader("hi\n/quit\n")
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("non-TTY chat failed: %v (stderr=%s)", err, errBuf.String())
	}
	if strings.Contains(outBuf.String(), "\x1b]2;") || strings.Contains(outBuf.String(), "\x1b[22;2t") || strings.Contains(outBuf.String(), "\x1b]7501;") {
		t.Fatalf("non-TTY stdout must not receive title or OSC 7501 escapes, got: %q", outBuf.String())
	}
}
