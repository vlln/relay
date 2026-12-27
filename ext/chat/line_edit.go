package chat

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const maxInlinePasteLines = 8

type pastedChunk struct {
	token string
	text  string
}

// lineEditor is a self-contained raw-mode line editor. It owns display width and
// redraws the whole input block on every edit, supporting wide (CJK) characters,
// multiline input (\ + Enter, Shift/Option+Enter, multiline bracketed paste),
// mid-turn steer buffering, and a borderless completion dropdown.
type lineEditor struct {
	in      *bufio.Reader
	out     io.Writer
	rawFile *os.File
	widthFn func() int

	mu                    sync.Mutex
	active                bool
	prompt                string
	promptW               int
	footer                string
	defaultInputStyle     string
	curInputStyle         string
	steerPrompt           string
	steerStyle            string
	steering              bool
	steerTurnDone         bool
	lastWasSteerAfterDone bool
	onSteerStart          func()
	onSteerCancel         func()
	buf                   []rune
	pos                   int
	pasted                []pastedChunk
	lastCursorRow         int
	lastBlockRows         int

	completer  lineCompleter
	compActive bool
	compStart  int
	compEnd    int
	compCands  []string
	compLabels []string
	compDescs  []string
	compIdx    int
	compLines  []string

	history   []string
	histIdx   int
	histSaved []rune
}

func newLineEditor(in io.Reader, out io.Writer, widthFn func() int) *lineEditor {
	e := &lineEditor{
		in:            bufio.NewReaderSize(in, 4096),
		out:           out,
		widthFn:       widthFn,
		lastBlockRows: 1,
		compIdx:       -1,
	}
	if f, ok := in.(*os.File); ok {
		e.rawFile = f
	}
	if e.widthFn == nil {
		e.widthFn = func() int { return 80 }
	}
	return e
}

func (e *lineEditor) addHistory(line string) {
	t := strings.TrimSpace(line)
	if t == "" {
		return
	}
	if len(e.history) > 0 && e.history[len(e.history)-1] == line {
		return
	}
	e.history = append(e.history, line)
	if len(e.history) > 500 {
		e.history = e.history[len(e.history)-500:]
	}
}

func (e *lineEditor) setCompleter(c lineCompleter) {
	e.mu.Lock()
	e.completer = c
	e.mu.Unlock()
}

func (e *lineEditor) setInputStyle(style string) {
	e.mu.Lock()
	e.defaultInputStyle = style
	e.mu.Unlock()
}

func (e *lineEditor) setSteerHooks(prompt, style string, onStart, onCancel func()) {
	e.mu.Lock()
	e.steerPrompt = prompt
	e.steerStyle = style
	e.onSteerStart = onStart
	e.onSteerCancel = onCancel
	e.mu.Unlock()
}

// notifyTurnFinished updates the steer footer when the active turn completes
// while the user is still composing a mid-turn steer message.
func (e *lineEditor) notifyTurnFinished() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.steering {
		return
	}
	e.steerTurnDone = true
	e.footer = ansiDim + "turn finished · Enter send next · Esc view reply" + ansiReset
	if e.active {
		_, _ = io.WriteString(e.out, e.renderRedrawLocked())
	}
}

// consumeSteerAfterDone reports whether the last submitted line was composed in
// steer mode after the background turn had already finished.
func (e *lineEditor) consumeSteerAfterDone() bool {
	e.mu.Lock()
	v := e.lastWasSteerAfterDone
	e.lastWasSteerAfterDone = false
	e.mu.Unlock()
	return v
}

func (e *lineEditor) maybeEnterSteer() {
	e.mu.Lock()
	if e.prompt != "" || e.steering || e.steerPrompt == "" {
		e.mu.Unlock()
		return
	}
	onStart := e.onSteerStart
	e.mu.Unlock()
	if onStart != nil {
		onStart()
	}
	e.mu.Lock()
	if e.prompt == "" && !e.steering && e.steerPrompt != "" {
		e.steering = true
		e.steerTurnDone = false
		e.prompt = e.steerPrompt
		e.promptW = visibleStringWidth(e.steerPrompt)
		e.curInputStyle = e.steerStyle
		e.footer = ansiDim + "steer · Enter send · Esc cancel" + ansiReset
		e.lastCursorRow = 0
		e.lastBlockRows = 1
	}
	e.mu.Unlock()
}

func (e *lineEditor) cancelSteer() {
	e.mu.Lock()
	if !e.steering {
		e.mu.Unlock()
		return
	}
	clr := e.renderClearBlockLocked()
	e.clearCompletionLocked()
	e.buf = nil
	e.pos = 0
	e.pasted = nil
	e.prompt = ""
	e.promptW = 0
	e.footer = ""
	e.curInputStyle = ""
	e.steering = false
	e.steerTurnDone = false
	e.lastCursorRow = 0
	e.lastBlockRows = 1
	onCancel := e.onSteerCancel
	_, _ = io.WriteString(e.out, clr)
	e.mu.Unlock()
	if onCancel != nil {
		onCancel()
	}
}

func (e *lineEditor) clearCompletionLocked() {
	e.compActive = false
	e.compCands = nil
	e.compLabels = nil
	e.compDescs = nil
	e.compIdx = -1
	e.compLines = nil
}

func (e *lineEditor) replaceRangeLocked(start, end int, rep string) {
	rs := []rune(rep)
	tail := append([]rune(nil), e.buf[end:]...)
	e.buf = append(e.buf[:start], rs...)
	e.buf = append(e.buf, tail...)
	e.pos = start + len(rs)
}

func (e *lineEditor) termWidth() int {
	w := e.widthFn()
	if w < 20 {
		return 80
	}
	return w
}

// refreshAutoCompletionLocked opens or filters the vertical completion dropdown
// live when typing `/...`, `/skill:...`, `/thinking ...`, `/checkout ...`, or `@...`.
func (e *lineEditor) refreshAutoCompletionLocked() {
	if e.completer == nil || e.steering || e.prompt == "" || e.pos != len(e.buf) {
		e.clearCompletionLocked()
		return
	}
	// Only auto-open when the current token looks like a slash command, known arg, or @path.
	start := e.pos
	for start > 0 && !isWordSpace(e.buf[start-1]) {
		start--
	}
	tok := string(e.buf[start:e.pos])
	before := strings.TrimSpace(string(e.buf[:start]))
	shouldOpen := (before == "" && strings.HasPrefix(tok, "/") && !strings.HasPrefix(tok, "//")) ||
		strings.HasPrefix(tok, "@") ||
		before == "/thinking" ||
		before == "/checkout" ||
		before == "/resume"
	if !shouldOpen {
		e.clearCompletionLocked()
		return
	}
	res := e.completer(e.buf, e.pos)
	if len(res.Candidates) == 0 {
		e.clearCompletionLocked()
		return
	}
	// Hide dropdown once the user has typed the exact single command.
	if len(res.Candidates) == 1 && strings.TrimSpace(res.Candidates[0]) == tok {
		e.clearCompletionLocked()
		return
	}
	labels := res.Labels
	if len(labels) != len(res.Candidates) {
		labels = res.Candidates
	}
	e.compActive = true
	e.compStart = res.Start
	e.compEnd = res.End
	e.compCands = res.Candidates
	e.compLabels = labels
	e.compDescs = res.Descriptions
	e.compIdx = -1
	e.compLines = formatCompletionMenu(labels, res.Descriptions, -1, e.termWidth()-1)
}

func (e *lineEditor) stepCompletionLocked(delta int) bool {
	if !e.compActive || len(e.compCands) == 0 {
		return false
	}
	n := len(e.compCands)
	if e.compIdx < 0 {
		if delta > 0 {
			e.compIdx = 0
		} else {
			e.compIdx = n - 1
		}
	} else {
		e.compIdx = (e.compIdx + delta + n) % n
	}
	e.compLines = formatCompletionMenu(e.compLabels, e.compDescs, e.compIdx, e.termWidth()-1)
	return true
}

func (e *lineEditor) handleTabLocked() bool {
	if e.completer == nil {
		return false
	}
	w := e.termWidth()
	if e.compActive && len(e.compCands) > 1 && e.compStart >= 0 && e.compEnd <= len(e.buf) && e.pos == e.compEnd {
		e.stepCompletionLocked(1)
		e.replaceRangeLocked(e.compStart, e.compEnd, e.compCands[e.compIdx])
		e.compEnd = e.pos
		return true
	}
	res := e.completer(e.buf, e.pos)
	if len(res.Candidates) == 0 {
		if e.compActive || len(e.compLines) > 0 {
			e.clearCompletionLocked()
			return true
		}
		return false
	}
	labels := res.Labels
	if len(labels) != len(res.Candidates) {
		labels = res.Candidates
	}
	if len(res.Candidates) == 1 {
		e.replaceRangeLocked(res.Start, res.End, res.Candidates[0])
		e.clearCompletionLocked()
		return true
	}
	orig := string(e.buf[res.Start:res.End])
	lcp := commonPrefix(res.Candidates)
	e.compActive = true
	e.compStart = res.Start
	e.compCands = res.Candidates
	e.compLabels = labels
	e.compDescs = res.Descriptions
	if len(lcp) > len(orig) {
		e.replaceRangeLocked(res.Start, res.End, lcp)
		e.compEnd = e.pos
		e.compIdx = -1
		e.compLines = formatCompletionMenu(labels, res.Descriptions, -1, w-1)
		return true
	}
	e.compIdx = 0
	e.replaceRangeLocked(res.Start, res.End, res.Candidates[0])
	e.compEnd = e.pos
	e.compLines = formatCompletionMenu(labels, res.Descriptions, 0, w-1)
	return true
}

func (e *lineEditor) setPrompt(p string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.steering {
		return
	}
	wasActive := e.active && (e.prompt != "" || e.footer != "")
	e.prompt = p
	e.promptW = visibleStringWidth(p)
	e.footer = ""
	e.curInputStyle = ""
	if !wasActive {
		e.lastCursorRow = 0
		e.lastBlockRows = 1
	}
	if e.active && e.prompt != "" {
		_, _ = io.WriteString(e.out, e.renderRedrawLocked())
	}
}

func (e *lineEditor) setPromptAndFooter(p, f string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.steering {
		return
	}
	if e.prompt == p && e.footer == f && e.curInputStyle == e.defaultInputStyle {
		return
	}
	wasActive := e.active && (e.prompt != "" || e.footer != "")
	e.prompt = p
	e.promptW = visibleStringWidth(p)
	e.footer = f
	if p != "" {
		e.curInputStyle = e.defaultInputStyle
	} else {
		e.curInputStyle = ""
	}
	if !wasActive {
		e.lastCursorRow = 0
		e.lastBlockRows = 1
	}
	if e.active && (e.prompt != "" || e.footer != "") {
		_, _ = io.WriteString(e.out, e.renderRedrawLocked())
	}
}

func (e *lineEditor) expandPastedLocked(line string) string {
	for _, pc := range e.pasted {
		line = strings.Replace(line, pc.token, pc.text, 1)
	}
	return line
}

func (e *lineEditor) readLine() (string, error) {
	e.mu.Lock()
	e.buf = nil
	e.pos = 0
	e.pasted = nil
	e.lastCursorRow = 0
	e.lastBlockRows = 1
	e.histIdx = len(e.history)
	e.histSaved = nil
	e.active = true
	if e.prompt != "" {
		_, _ = io.WriteString(e.out, e.renderRedrawLocked())
	}
	e.mu.Unlock()

	defer func() {
		e.mu.Lock()
		e.active = false
		e.mu.Unlock()
	}()

	for {
		b, err := e.in.ReadByte()
		if err != nil {
			return "", err
		}

		switch b {
		case '\r', '\n':
			// Collapse CRLF into a single key event without blocking.
			if b == '\r' && e.in.Buffered() > 0 {
				if next, perr := e.in.Peek(1); perr == nil && len(next) == 1 && next[0] == '\n' {
					_, _ = e.in.ReadByte()
				}
			}
			e.mu.Lock()
			// 1. If a completion item is highlighted, apply it first.
			if e.compActive && e.compIdx >= 0 && e.compIdx < len(e.compCands) && e.compStart >= 0 && e.compEnd <= len(e.buf) {
				cand := e.compCands[e.compIdx]
				e.replaceRangeLocked(e.compStart, e.compEnd, cand)
				e.clearCompletionLocked()
				if strings.HasSuffix(cand, " ") || strings.HasSuffix(cand, "/") {
					e.refreshAutoCompletionLocked()
					_, _ = io.WriteString(e.out, e.renderRedrawLocked())
					e.mu.Unlock()
					continue
				}
				// No-arg command selected: redraw applied command before submitting.
				_, _ = io.WriteString(e.out, e.renderRedrawLocked())
			}
			// 2. Trailing backslash + Enter inserts a newline for multiline input.
			if e.pos > 0 && e.buf[e.pos-1] == '\\' {
				e.clearCompletionLocked()
				e.buf[e.pos-1] = '\n'
				_, _ = io.WriteString(e.out, e.renderRedrawLocked())
				e.mu.Unlock()
				continue
			}
			// 3. Submit line.
			line := e.expandPastedLocked(string(e.buf))
			e.addHistory(line)
			steerAfterDone := e.steering && e.steerTurnDone
			e.lastWasSteerAfterDone = steerAfterDone
			hadPromptOrBuf := e.prompt != "" || len(e.buf) > 0
			lastRow, lastCol := layoutCellPos(e.promptW, e.buf, e.termWidth())
			if lastCol >= e.termWidth() {
				lastRow++
			}
			belowRows := e.lastBlockRows - 1 - lastRow
			curRow := e.lastCursorRow
			clrAll := ""
			if steerAfterDone {
				clrAll = e.renderClearBlockLocked()
			}
			e.clearCompletionLocked()
			e.buf = nil
			e.pos = 0
			e.pasted = nil
			e.prompt = ""
			e.promptW = 0
			e.footer = ""
			e.curInputStyle = ""
			e.steering = false
			e.steerTurnDone = false
			e.lastCursorRow = 0
			e.lastBlockRows = 1
			if steerAfterDone {
				// Clear steer input so REPL can flush the finished reply first, then print as normal turn.
				_, _ = io.WriteString(e.out, clrAll)
			} else if belowRows > 0 {
				// Erase all transient rows below the submitted input (blank gap + footer or dropdown).
				var clr strings.Builder
				if lastRow > curRow {
					fmt.Fprintf(&clr, "\x1b[%dB", lastRow-curRow)
				}
				for i := 0; i < belowRows; i++ {
					clr.WriteString("\r\n\x1b[2K")
				}
				if belowRows > 1 {
					fmt.Fprintf(&clr, "\x1b[%dA", belowRows-1)
				}
				clr.WriteByte('\r')
				_, _ = io.WriteString(e.out, clr.String())
			} else if hadPromptOrBuf {
				var tail strings.Builder
				if lastRow > curRow {
					fmt.Fprintf(&tail, "\x1b[%dB", lastRow-curRow)
				}
				tail.WriteString("\r\n")
				_, _ = io.WriteString(e.out, tail.String())
			}
			e.mu.Unlock()
			return line, nil

		case 0x09: // Tab completion
			e.mu.Lock()
			if e.handleTabLocked() {
				_, _ = io.WriteString(e.out, e.renderRedrawLocked())
			}
			e.mu.Unlock()

		case 0x03: // Ctrl+C (normally intercepted by ISIG -> SIGINT)
			e.mu.Lock()
			e.clearCompletionLocked()
			e.buf = nil
			e.pos = 0
			e.pasted = nil
			_, _ = io.WriteString(e.out, e.renderRedrawLocked())
			e.mu.Unlock()

		case 0x7f, 0x08: // Backspace
			e.mu.Lock()
			if e.steering && len(e.buf) == 0 {
				e.mu.Unlock()
				e.cancelSteer()
				continue
			}
			if e.pos > 0 {
				e.buf = append(e.buf[:e.pos-1], e.buf[e.pos:]...)
				e.pos--
			}
			e.refreshAutoCompletionLocked()
			_, _ = io.WriteString(e.out, e.renderRedrawLocked())
			e.mu.Unlock()

		case 0x15: // Ctrl+U: kill to start of line (or exit empty steer)
			e.mu.Lock()
			if e.steering && len(e.buf) == 0 {
				e.mu.Unlock()
				e.cancelSteer()
				continue
			}
			e.buf = append([]rune(nil), e.buf[e.pos:]...)
			e.pos = 0
			e.refreshAutoCompletionLocked()
			_, _ = io.WriteString(e.out, e.renderRedrawLocked())
			e.mu.Unlock()

		case 0x17: // Ctrl+W: delete previous word
			e.mu.Lock()
			start := e.pos
			for start > 0 && isWordSpace(e.buf[start-1]) {
				start--
			}
			for start > 0 && !isWordSpace(e.buf[start-1]) {
				start--
			}
			e.buf = append(e.buf[:start], e.buf[e.pos:]...)
			e.pos = start
			e.refreshAutoCompletionLocked()
			_, _ = io.WriteString(e.out, e.renderRedrawLocked())
			e.mu.Unlock()

		case 0x01: // Ctrl+A
			e.mu.Lock()
			e.pos = 0
			_, _ = io.WriteString(e.out, e.renderRedrawLocked())
			e.mu.Unlock()

		case 0x05: // Ctrl+E
			e.mu.Lock()
			e.pos = len(e.buf)
			_, _ = io.WriteString(e.out, e.renderRedrawLocked())
			e.mu.Unlock()

		case 0x02: // Ctrl+B (left)
			e.mu.Lock()
			if e.pos > 0 {
				e.pos--
			}
			_, _ = io.WriteString(e.out, e.renderRedrawLocked())
			e.mu.Unlock()

		case 0x06: // Ctrl+F (right)
			e.mu.Lock()
			if e.pos < len(e.buf) {
				e.pos++
			}
			_, _ = io.WriteString(e.out, e.renderRedrawLocked())
			e.mu.Unlock()

		case 0x04: // Ctrl+D: EOF on empty line, delete-under-cursor otherwise
			e.mu.Lock()
			if len(e.buf) == 0 {
				clr := e.renderClearBlockLocked()
				e.footer = ""
				e.clearCompletionLocked()
				e.lastCursorRow = 0
				e.lastBlockRows = 1
				e.mu.Unlock()
				_, _ = io.WriteString(e.out, clr)
				return "", io.EOF
			}
			if e.pos < len(e.buf) {
				e.buf = append(e.buf[:e.pos], e.buf[e.pos+1:]...)
			}
			e.refreshAutoCompletionLocked()
			_, _ = io.WriteString(e.out, e.renderRedrawLocked())
			e.mu.Unlock()

		case 0x0c: // Ctrl+L: clear screen and redraw prompt
			e.mu.Lock()
			e.lastCursorRow = 0
			e.lastBlockRows = 1
			_, _ = io.WriteString(e.out, "\x1b[H\x1b[2J")
			_, _ = io.WriteString(e.out, e.renderRedrawLocked())
			e.mu.Unlock()

		case 0x1b:
			e.handleEscape()

		default:
			var r rune
			if b < 0x80 {
				r = rune(b)
			} else {
				_ = e.in.UnreadByte()
				r, _, err = e.in.ReadRune()
				if err != nil {
					return "", err
				}
			}
			if r < 0x20 || r == 0x7f {
				continue
			}
			e.maybeEnterSteer()
			e.mu.Lock()
			e.insertRunesLocked([]rune{r})
			e.refreshAutoCompletionLocked()
			_, _ = io.WriteString(e.out, e.renderRedrawLocked())
			e.mu.Unlock()
		}
	}
}

func (e *lineEditor) insertRunesLocked(rs []rune) {
	if len(rs) == 0 {
		return
	}
	tail := append([]rune(nil), e.buf[e.pos:]...)
	e.buf = append(e.buf[:e.pos], rs...)
	e.buf = append(e.buf, tail...)
	e.pos += len(rs)
}

func (e *lineEditor) readSeqByte(timeout time.Duration) (byte, error) {
	if e.in.Buffered() == 0 && e.rawFile != nil && timeout > 0 {
		_ = e.rawFile.SetReadDeadline(time.Now().Add(timeout))
		b, err := e.in.ReadByte()
		_ = e.rawFile.SetReadDeadline(time.Time{})
		return b, err
	}
	return e.in.ReadByte()
}

func (e *lineEditor) handleEscape() {
	next, err := e.readSeqByte(35 * time.Millisecond)
	if err != nil {
		// Bare ESC: cancel active mid-turn steer or dismiss completion dropdown.
		e.mu.Lock()
		isSteering := e.steering
		hasComp := e.compActive || len(e.compLines) > 0
		if !isSteering && hasComp {
			e.clearCompletionLocked()
			_, _ = io.WriteString(e.out, e.renderRedrawLocked())
		}
		e.mu.Unlock()
		if isSteering {
			e.cancelSteer()
		}
		return
	}
	if next == '\r' || next == '\n' { // Option+Enter / Alt+Enter: insert newline
		e.maybeEnterSteer()
		e.mu.Lock()
		e.clearCompletionLocked()
		e.insertRunesLocked([]rune{'\n'})
		_, _ = io.WriteString(e.out, e.renderRedrawLocked())
		e.mu.Unlock()
		return
	}
	if next == 'O' { // SS3 (application cursor keys)
		fin, err := e.readSeqByte(35 * time.Millisecond)
		if err == nil {
			e.applyCSIFinal(fin, "")
		}
		return
	}
	if next != '[' {
		return // Alt+key etc.: ignore
	}

	var params strings.Builder
	var fin byte
	for i := 0; i < 16; i++ {
		c, err := e.readSeqByte(35 * time.Millisecond)
		if err != nil {
			return
		}
		if c >= 0x40 && c <= 0x7e {
			fin = c
			break
		}
		params.WriteByte(c)
	}
	p := params.String()
	// Shift+Enter (CSI u: \x1b[13;2u, xterm modifyOtherKeys: \x1b[27;2;13~)
	if (fin == 'u' && p == "13;2") || (fin == '~' && p == "27;2;13") {
		e.maybeEnterSteer()
		e.mu.Lock()
		e.clearCompletionLocked()
		e.insertRunesLocked([]rune{'\n'})
		_, _ = io.WriteString(e.out, e.renderRedrawLocked())
		e.mu.Unlock()
		return
	}
	if p == "200" && fin == '~' { // bracketed paste
		pasted := e.readBracketedPaste()
		if len(pasted) > 0 {
			e.maybeEnterSteer()
		}
		e.mu.Lock()
		e.clearCompletionLocked()
		text := string(pasted)
		lineCount := strings.Count(text, "\n") + 1
		if lineCount > maxInlinePasteLines {
			tok := fmt.Sprintf("[pasted %d lines]", lineCount)
			e.pasted = append(e.pasted, pastedChunk{token: tok, text: text})
			e.insertRunesLocked([]rune(tok))
		} else {
			e.insertRunesLocked(pasted)
		}
		_, _ = io.WriteString(e.out, e.renderRedrawLocked())
		e.mu.Unlock()
		return
	}
	e.applyCSIFinal(fin, p)
}

func (e *lineEditor) readBracketedPaste() []rune {
	marker := []byte("\x1b[201~")
	var raw []byte
	matched := 0
	for len(raw) < 4*1024*1024 {
		b, err := e.in.ReadByte()
		if err != nil {
			break
		}
		raw = append(raw, b)
		if b == marker[matched] {
			matched++
			if matched == len(marker) {
				raw = raw[:len(raw)-len(marker)]
				break
			}
		} else if b == marker[0] {
			matched = 1
		} else {
			matched = 0
		}
	}
	// Preserve real line breaks (normalizing CRLF and CR to LF).
	var out []rune
	prevCR := false
	for len(raw) > 0 {
		r, size := utf8.DecodeRune(raw)
		raw = raw[size:]
		if r == '\r' {
			out = append(out, '\n')
			prevCR = true
			continue
		}
		if r == '\n' {
			if !prevCR {
				out = append(out, '\n')
			}
			prevCR = false
			continue
		}
		prevCR = false
		if r >= 0x20 && r != 0x7f {
			out = append(out, r)
		}
	}
	return out
}

func (e *lineEditor) applyCSIFinal(fin byte, params string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	// When completion dropdown is active, Up/Down navigate the menu.
	if e.compActive && len(e.compCands) > 0 {
		if fin == 'A' {
			e.stepCompletionLocked(-1)
			_, _ = io.WriteString(e.out, e.renderRedrawLocked())
			return
		}
		if fin == 'B' {
			e.stepCompletionLocked(1)
			_, _ = io.WriteString(e.out, e.renderRedrawLocked())
			return
		}
	}
	e.clearCompletionLocked()
	switch {
	case fin == 'A': // Up: previous history
		if len(e.history) > 0 && e.histIdx > 0 {
			if e.histIdx == len(e.history) {
				e.histSaved = append([]rune(nil), e.buf...)
			}
			e.histIdx--
			e.buf = []rune(e.history[e.histIdx])
			e.pos = len(e.buf)
		}
	case fin == 'B': // Down: next history
		if e.histIdx < len(e.history) {
			e.histIdx++
			if e.histIdx == len(e.history) {
				e.buf = append([]rune(nil), e.histSaved...)
			} else {
				e.buf = []rune(e.history[e.histIdx])
			}
			e.pos = len(e.buf)
		}
	case fin == 'D': // Left
		if e.pos > 0 {
			e.pos--
		}
	case fin == 'C': // Right
		if e.pos < len(e.buf) {
			e.pos++
		}
	case fin == 'H' || (fin == '~' && params == "1"): // Home
		e.pos = 0
	case fin == 'F' || (fin == '~' && params == "4"): // End
		e.pos = len(e.buf)
	case fin == '~' && params == "3": // Delete
		if e.pos < len(e.buf) {
			e.buf = append(e.buf[:e.pos], e.buf[e.pos+1:]...)
		}
	default:
		return
	}
	_, _ = io.WriteString(e.out, e.renderRedrawLocked())
}

func (e *lineEditor) renderClearBlockLocked() string {
	oldRows := e.lastBlockRows
	if oldRows < 1 {
		oldRows = 1
	}
	var b strings.Builder
	b.WriteByte('\r')
	if e.lastCursorRow > 0 {
		fmt.Fprintf(&b, "\x1b[%dA", e.lastCursorRow)
	}
	for i := 0; i < oldRows; i++ {
		b.WriteString("\x1b[2K")
		if i < oldRows-1 {
			b.WriteString("\x1b[B")
		}
	}
	if oldRows > 1 {
		fmt.Fprintf(&b, "\x1b[%dA", oldRows-1)
	}
	b.WriteByte('\r')
	return b.String()
}

func (e *lineEditor) renderRedrawLocked() string {
	w := e.termWidth()
	curRow, curCol := layoutCellPos(e.promptW, e.buf[:e.pos], w)
	lastRow, lastCol := layoutCellPos(e.promptW, e.buf, w)
	if curCol >= w {
		curRow++
		curCol = 0
	}
	exactWrap := lastCol >= w
	if exactWrap {
		lastRow++
	}
	newRows := lastRow + 1
	oldRows := e.lastBlockRows
	if oldRows < 1 {
		oldRows = 1
	}

	var b strings.Builder
	b.Grow(64 + oldRows*12 + len(e.prompt) + len(string(e.buf)))
	// 1. Return to top-left of previously drawn block (non-scrolling CUU).
	b.WriteByte('\r')
	if e.lastCursorRow > 0 {
		fmt.Fprintf(&b, "\x1b[%dA", e.lastCursorRow)
	}
	// 2. Erase all previously occupied rows.
	for i := 0; i < oldRows; i++ {
		b.WriteString("\x1b[2K")
		if i < oldRows-1 {
			b.WriteString("\x1b[B")
		}
	}
	if oldRows > 1 {
		fmt.Fprintf(&b, "\x1b[%dA", oldRows-1)
	}
	b.WriteByte('\r')
	// 3. Draw fresh prompt and multiline buffer with full-row slate highlight when styled.
	contPad := strings.Repeat(" ", multilineContIndent)
	lines := strings.Split(string(e.buf), "\n")
	for i, ln := range lines {
		if i == 0 {
			b.WriteString(e.prompt)
			if e.curInputStyle != "" {
				b.WriteString(e.curInputStyle)
			}
		} else {
			b.WriteString("\r\n")
			if e.curInputStyle != "" {
				b.WriteString(e.curInputStyle)
			}
			b.WriteString(contPad)
		}
		b.WriteString(ln)
		if e.curInputStyle != "" {
			if !(i == len(lines)-1 && exactWrap) {
				b.WriteString("\x1b[K")
			}
			b.WriteString(ansiReset)
		}
	}
	if exactWrap {
		b.WriteString(" \r\x1b[K")
	}

	drawnLastRow := lastRow
	if len(e.compLines) > 0 {
		for _, cl := range e.compLines {
			b.WriteString("\r\n")
			b.WriteString(cl)
			drawnLastRow++
		}
		newRows = drawnLastRow + 1
	} else if e.footer != "" {
		fVis := visibleStringWidth(e.footer)
		if fVis < w {
			b.WriteString("\r\n\r\n")
			if pad := w - 1 - fVis; pad > 0 {
				b.WriteString(strings.Repeat(" ", pad))
			}
			b.WriteString(e.footer)
			drawnLastRow = lastRow + 2
			newRows = lastRow + 3
		}
	}
	// 4. Position cursor at logical cursor cell.
	b.WriteByte('\r')
	if drawnLastRow > curRow {
		fmt.Fprintf(&b, "\x1b[%dA", drawnLastRow-curRow)
	} else if curRow > drawnLastRow {
		fmt.Fprintf(&b, "\x1b[%dB", curRow-drawnLastRow)
	}
	if curCol > 0 {
		fmt.Fprintf(&b, "\x1b[%dC", curCol)
	}

	e.lastCursorRow = curRow
	e.lastBlockRows = newRows
	return b.String()
}
