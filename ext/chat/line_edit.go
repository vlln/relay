package chat

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// lineEditor is a self-contained raw-mode line editor. It owns display width and
// redraws the whole input block on every edit, avoiding the OS canonical tty
// driver's byte/column blind spots with wide (CJK) characters.
type lineEditor struct {
	in      *bufio.Reader
	out     io.Writer
	rawFile *os.File
	widthFn func() int

	mu                sync.Mutex
	active            bool
	prompt            string
	promptW           int
	footer            string
	defaultInputStyle string
	curInputStyle     string
	steerPrompt       string
	steerStyle        string
	steering          bool
	onSteerStart      func()
	onSteerCancel     func()
	buf               []rune
	pos               int
	lastCursorRow     int
	lastBlockRows     int

	completer  lineCompleter
	compActive bool
	compStart  int
	compEnd    int
	compCands  []string
	compLabels []string
	compIdx    int
	compHint   string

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

func (e *lineEditor) clearCompletionLocked() {
	e.compActive = false
	e.compCands = nil
	e.compLabels = nil
	e.compIdx = -1
	e.compHint = ""
}

func (e *lineEditor) replaceRangeLocked(start, end int, rep string) {
	rs := []rune(rep)
	tail := append([]rune(nil), e.buf[end:]...)
	e.buf = append(e.buf[:start], rs...)
	e.buf = append(e.buf, tail...)
	e.pos = start + len(rs)
}

func (e *lineEditor) handleTabLocked() bool {
	if e.completer == nil {
		return false
	}
	w := e.widthFn()
	if w < 20 {
		w = 80
	}
	if e.compActive && len(e.compCands) > 1 && e.compStart >= 0 && e.compEnd <= len(e.buf) && e.pos == e.compEnd {
		e.compIdx = (e.compIdx + 1) % len(e.compCands)
		cand := e.compCands[e.compIdx]
		e.replaceRangeLocked(e.compStart, e.compEnd, cand)
		e.compEnd = e.pos
		e.compHint = formatCompletionBar(e.compLabels, e.compIdx, w-1)
		return true
	}
	res := e.completer(e.buf, e.pos)
	if len(res.Candidates) == 0 {
		if e.compActive || e.compHint != "" {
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
	if len(lcp) > len(orig) {
		e.replaceRangeLocked(res.Start, res.End, lcp)
		e.compEnd = e.pos
		e.compIdx = -1
		e.compHint = formatCompletionBar(labels, -1, w-1)
		return true
	}
	e.compIdx = 0
	e.replaceRangeLocked(res.Start, res.End, res.Candidates[0])
	e.compEnd = e.pos
	e.compHint = formatCompletionBar(labels, 0, w-1)
	return true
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
		e.prompt = e.steerPrompt
		e.promptW = visibleStringWidth(e.steerPrompt)
		e.curInputStyle = e.steerStyle
		e.lastCursorRow = 0
		e.lastBlockRows = 1
	}
	e.mu.Unlock()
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

func (e *lineEditor) readLine() (string, error) {
	e.mu.Lock()
	e.buf = nil
	e.pos = 0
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
			// Collapse CRLF into a single line submission without blocking.
			if b == '\r' && e.in.Buffered() > 0 {
				if next, perr := e.in.Peek(1); perr == nil && len(next) == 1 && next[0] == '\n' {
					_, _ = e.in.ReadByte()
				}
			}
			e.mu.Lock()
			line := string(e.buf)
			e.addHistory(line)
			// Suppress drawing a next prompt until REPL sets it via setPrompt;
			// slash output and model streaming must own the rows that follow.
			hadPromptOrBuf := e.prompt != "" || len(e.buf) > 0
			hadFooter := (e.footer != "" || e.compHint != "") && e.lastBlockRows > 1
			footerRow := e.lastBlockRows - 1
			curRow := e.lastCursorRow
			e.clearCompletionLocked()
			e.buf = nil
			e.pos = 0
			e.prompt = ""
			e.promptW = 0
			e.footer = ""
			e.curInputStyle = ""
			e.steering = false
			e.lastCursorRow = 0
			e.lastBlockRows = 1
			if hadFooter {
				// Erase the blank gap + transient footer row below the submitted input so scrollback stays clean.
				var clr strings.Builder
				if footerRow > curRow {
					fmt.Fprintf(&clr, "\x1b[%dB", footerRow-curRow)
				}
				clr.WriteString("\r\x1b[2K")
				if footerRow > curRow+1 {
					clr.WriteString("\x1b[1A\r\x1b[2K")
				}
				_, _ = io.WriteString(e.out, clr.String())
			} else if hadPromptOrBuf {
				_, _ = io.WriteString(e.out, "\r\n")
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
			_, _ = io.WriteString(e.out, e.renderRedrawLocked())
			e.mu.Unlock()

		case 0x7f, 0x08: // Backspace
			e.mu.Lock()
			e.clearCompletionLocked()
			if e.pos > 0 {
				e.buf = append(e.buf[:e.pos-1], e.buf[e.pos:]...)
				e.pos--
			}
			_, _ = io.WriteString(e.out, e.renderRedrawLocked())
			e.mu.Unlock()

		case 0x15: // Ctrl+U: kill to start of line
			e.mu.Lock()
			e.buf = append([]rune(nil), e.buf[e.pos:]...)
			e.pos = 0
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
				hadFooter := e.footer != "" && e.lastBlockRows > 1
				footerRow := e.lastBlockRows - 1
				curRow := e.lastCursorRow
				e.footer = ""
				e.lastCursorRow = 0
				e.lastBlockRows = 1
				e.mu.Unlock()
				if hadFooter {
					var clr strings.Builder
					if footerRow > curRow {
						fmt.Fprintf(&clr, "\x1b[%dB", footerRow-curRow)
					}
					clr.WriteString("\r\x1b[2K")
					if footerRow > curRow+1 {
						clr.WriteString("\x1b[1A\r\x1b[2K")
					}
					_, _ = io.WriteString(e.out, clr.String())
				} else {
					_, _ = io.WriteString(e.out, "\r\n")
				}
				return "", io.EOF
			}
			if e.pos < len(e.buf) {
				e.buf = append(e.buf[:e.pos], e.buf[e.pos+1:]...)
			}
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
			e.clearCompletionLocked()
			e.insertRunesLocked([]rune{r})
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
		// Bare ESC: cancel active mid-turn steer (resuming buffered stream) or dismiss completion bar.
		e.mu.Lock()
		if e.steering {
			clr := e.renderClearBlockLocked()
			e.clearCompletionLocked()
			e.buf = nil
			e.pos = 0
			e.prompt = ""
			e.promptW = 0
			e.curInputStyle = ""
			e.steering = false
			e.lastCursorRow = 0
			e.lastBlockRows = 1
			onCancel := e.onSteerCancel
			_, _ = io.WriteString(e.out, clr)
			e.mu.Unlock()
			if onCancel != nil {
				onCancel()
			}
			return
		}
		if e.compActive || e.compHint != "" {
			e.clearCompletionLocked()
			_, _ = io.WriteString(e.out, e.renderRedrawLocked())
		}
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
	if p == "200" && fin == '~' { // bracketed paste
		pasted := e.readBracketedPaste()
		if len(pasted) > 0 {
			e.maybeEnterSteer()
		}
		e.mu.Lock()
		e.insertRunesLocked(pasted)
		_, _ = io.WriteString(e.out, e.renderRedrawLocked())
		e.mu.Unlock()
		return
	}
	e.applyCSIFinal(fin, p)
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
	// Convert pasted line breaks to single spaces (CRLF must not become two spaces).
	var out []rune
	prevCR := false
	for len(raw) > 0 {
		r, size := utf8.DecodeRune(raw)
		raw = raw[size:]
		if r == '\r' {
			out = append(out, ' ')
			prevCR = true
			continue
		}
		if r == '\n' {
			if !prevCR {
				out = append(out, ' ')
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

func (e *lineEditor) renderRedrawLocked() string {
	w := e.widthFn()
	if w < 20 {
		w = 80
	}
	curRow, curCol := layoutCellPos(e.promptW, e.buf[:e.pos], w)
	lastRow, lastCol := layoutCellPos(e.promptW, e.buf, w)
	// When cursor lands on an exact width boundary (curCol == w), logical cursor is on next row col 0.
	if curCol >= w {
		curRow++
		curCol = 0
	}
	// VT100/xterm deferred wrap (xenl): after writing exactly w columns, the terminal stays on
	// lastRow until another character is emitted. Emit " \r\x1b[K" to force a clean wrap to
	// (lastRow+1, 0) without leaving a trailing space.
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
	// 2. Erase all previously occupied rows using non-scrolling CUD/CUP.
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
	// 3. Draw fresh prompt and buffer.
	b.WriteString(e.prompt)
	if e.curInputStyle != "" {
		b.WriteString(e.curInputStyle)
	}
	b.WriteString(string(e.buf))
	if e.curInputStyle != "" {
		if !exactWrap {
			b.WriteString("\x1b[K")
		}
		b.WriteString(ansiReset)
	}
	if exactWrap {
		b.WriteString(" \r\x1b[K")
	}
	drawnLastRow := lastRow
	if e.compHint != "" {
		hVis := visibleStringWidth(e.compHint)
		if hVis < w {
			b.WriteString("\r\n\r\n")
			b.WriteString(e.compHint)
			drawnLastRow = lastRow + 2
			newRows = lastRow + 3
		}
	} else if e.footer != "" {
		fVis := visibleStringWidth(e.footer)
		if fVis < w {
			// Leave 1 blank breathing row between the input line and the bottom HUD.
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

// layoutCellPos simulates terminal cell wrapping for promptW + rs on a terminal of width w.
// A wide rune (width 2) starting at col == w-1 wraps to the next row before drawing.
// Returning col == w represents VT100 deferred-wrap state at the right margin of row.
func layoutCellPos(promptW int, rs []rune, w int) (row, col int) {
	row = promptW / w
	col = promptW % w
	for _, r := range rs {
		rw := runeDisplayWidth(r)
		if rw == 0 {
			continue
		}
		if col >= w || col+rw > w {
			row++
			col = 0
		}
		col += rw
	}
	return row, col
}

func isWordSpace(r rune) bool { return unicode.IsSpace(r) }

func runesDisplayWidth(rs []rune) int {
	w := 0
	for _, r := range rs {
		w += runeDisplayWidth(r)
	}
	return w
}

func visibleStringWidth(s string) int {
	rs := []rune(s)
	w := 0
	for i := 0; i < len(rs); i++ {
		if rs[i] == 0x1b && i+1 < len(rs) {
			if rs[i+1] == '[' { // CSI ... final byte
				j := i + 2
				for j < len(rs) && !(rs[j] >= 0x40 && rs[j] <= 0x7e) {
					j++
				}
				if j < len(rs) {
					i = j
					continue
				}
			} else if rs[i+1] == ']' { // OSC ... BEL or ST
				j := i + 2
				for j < len(rs) {
					if rs[j] == 0x07 {
						break
					}
					if rs[j] == 0x1b && j+1 < len(rs) && rs[j+1] == '\\' {
						j++
						break
					}
					j++
				}
				i = j
				continue
			}
		}
		w += runeDisplayWidth(rs[i])
	}
	return w
}

// runeDisplayWidth approximates terminal cell width (wcwidth): combining marks 0,
// East Asian wide/fullwidth and common emoji 2, everything else 1.
func runeDisplayWidth(r rune) int {
	if r == 0 || r < 0x20 || (r >= 0x7f && r < 0xa0) {
		return 0
	}
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
		return 0
	}
	if r >= 0x1100 && (r <= 0x115f ||
		r == 0x2329 || r == 0x232a ||
		(r >= 0x2e80 && r <= 0xa4cf && r != 0x303f) ||
		(r >= 0xac00 && r <= 0xd7a3) ||
		(r >= 0xf900 && r <= 0xfaff) ||
		(r >= 0xfe10 && r <= 0xfe19) ||
		(r >= 0xfe30 && r <= 0xfe6f) ||
		(r >= 0xff00 && r <= 0xff60) ||
		(r >= 0xffe0 && r <= 0xffe6) ||
		(r >= 0x1f300 && r <= 0x1faff) ||
		(r >= 0x20000 && r <= 0x3fffd)) {
		return 2
	}
	return 1
}
