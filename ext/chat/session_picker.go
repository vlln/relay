package chat

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"relay/ext/compiler"
	"relay/ext/store"
	"relay/internal/trace"
)

// SessionItem holds display metadata for a saved session in /resume views and pickers.
type SessionItem struct {
	Name    string
	Path    string
	ModTime time.Time
	Turns   int
	Preview string
	Current bool
}

// loadSessionItems lists up to limit saved sessions under sessionsRoot (newest-first)
// enriched with user-turn counts and a single-line preview of the first user prompt.
func loadSessionItems(sessionsRoot, currentSessionDir string, limit int) []SessionItem {
	raw, err := compiler.ListSessions(sessionsRoot)
	if err != nil || len(raw) == 0 {
		return nil
	}
	if limit <= 0 {
		limit = 50
	}
	if len(raw) > limit {
		raw = raw[:limit]
	}
	curAbs := ""
	if strings.TrimSpace(currentSessionDir) != "" {
		curAbs, _ = filepath.Abs(currentSessionDir)
	}
	items := make([]SessionItem, 0, len(raw))
	for _, it := range raw {
		absPath, _ := filepath.Abs(it.Path)
		turns, preview := summarizeSession(it.Path)
		items = append(items, SessionItem{
			Name:    it.Name,
			Path:    it.Path,
			ModTime: it.ModTime,
			Turns:   turns,
			Preview: preview,
			Current: curAbs != "" && absPath == curAbs,
		})
	}
	return items
}

func summarizeSession(sessionDir string) (turns int, preview string) {
	l, err := store.Open(sessionDir)
	if err != nil {
		return 0, ""
	}
	defer l.Close()
	path := l.PathToRoot(l.ActiveLeafID())
	for _, e := range path {
		if e.Type != trace.TypeObservation || e.Source != trace.SourceUser {
			continue
		}
		turns++
		if preview == "" {
			for _, blk := range e.Content {
				if blk.Type == trace.BlockText {
					txt := strings.Join(strings.Fields(strings.TrimSpace(blk.Text)), " ")
					if txt != "" {
						preview = txt
						break
					}
				}
			}
		}
	}
	return turns, preview
}

func formatRelativeTime(t, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := now.Sub(t)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 14*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	default:
		return t.Format("2006-01-02")
	}
}

func formatSessionMeta(it SessionItem, now time.Time) string {
	rel := formatRelativeTime(it.ModTime, now)
	var turnStr string
	switch it.Turns {
	case 0:
		turnStr = "empty"
	case 1:
		turnStr = "1 turn"
	default:
		turnStr = fmt.Sprintf("%d turns", it.Turns)
	}
	if rel == "" {
		return turnStr
	}
	return rel + " · " + turnStr
}

func filterSessionItems(items []SessionItem, query string) []SessionItem {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return items
	}
	out := make([]SessionItem, 0, len(items))
	for i, it := range items {
		idxStr := strconv.Itoa(i + 1)
		if idxStr == q ||
			strings.Contains(strings.ToLower(it.Name), q) ||
			strings.Contains(strings.ToLower(it.Preview), q) {
			out = append(out, it)
		}
	}
	return out
}

// PickSessionInteractive opens an inline borderless session picker on an interactive
// TTY for `relay resume` (with no target). Returns (selectedPath, true, nil) on confirm,
// ("", false, nil) on cancel (Esc/Ctrl+C), or falls back to the latest session if raw
// mode is unavailable.
func PickSessionInteractive(sessionsRoot string, in *os.File, out io.Writer) (string, bool, error) {
	items := loadSessionItems(sessionsRoot, "", 50)
	if len(items) == 0 {
		return "", false, fmt.Errorf("no previous session found in %s", sessionsRoot)
	}
	if in == nil || !isTTYWriter(in) || !useANSIColor(true) {
		return items[0].Path, true, nil
	}
	restoreRaw := enableRawInputTermios(in)
	if restoreRaw == nil {
		return items[0].Path, true, nil
	}
	defer restoreRaw()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	doneCh := make(chan struct{})
	defer func() {
		signal.Stop(sigCh)
		close(doneCh)
	}()
	go func() {
		select {
		case <-sigCh:
			restoreRaw()
			_, _ = io.WriteString(out, "\r\x1b[J")
			os.Exit(0)
		case <-doneCh:
		}
	}()

	reader := bufio.NewReaderSize(in, 4096)
	widthFn := func() int {
		if c := terminalColumns(in.Fd()); c >= 20 {
			return c
		}
		return 80
	}
	path, ok := runSessionPicker(reader, in, out, widthFn, items, time.Now())
	return path, ok, nil
}

// PickSessionFromReader runs the inline session picker against an arbitrary
// io.Reader/io.Writer (useful for deterministic TTY interaction tests).
func PickSessionFromReader(sessionsRoot, currentSessionDir string, in io.Reader, out io.Writer, cols int) (string, bool) {
	items := loadSessionItems(sessionsRoot, currentSessionDir, 50)
	if len(items) == 0 {
		return "", false
	}
	return runSessionPicker(bufio.NewReader(in), nil, out, func() int { return cols }, items, time.Now())
}

// resumeSessionInteractive runs the inline session picker inside the REPL using the
// live lineEditor's input reader and raw mode, then switches to the chosen session.
func (s *chatSession) resumeSessionInteractive() {
	root := filepath.Dir(s.cfg.SessionDir)
	items := loadSessionItems(root, s.cfg.SessionDir, 50)
	if len(items) == 0 {
		printNotice(s.cfg.Out, "·", ansiDim, "resume", "no saved sessions")
		return
	}
	widthFn := func() int {
		if s.ui != nil {
			return s.ui.cols()
		}
		return 80
	}
	chosen, ok := runSessionPicker(s.lineEd.in, s.lineEd.rawFile, s.cfg.Out, widthFn, items, time.Now())
	if !ok || chosen == "" {
		return
	}
	s.resumeSession(filepath.Base(chosen))
}

func runSessionPicker(in *bufio.Reader, rawFile *os.File, out io.Writer, widthFn func() int, items []SessionItem, now time.Time) (string, bool) {
	if len(items) == 0 {
		return "", false
	}
	var query []rune
	sel := 0
	lastRows := 0
	lastCursorRow := 0

	getCols := func() int {
		if widthFn != nil {
			if c := widthFn(); c >= 20 {
				return c
			}
		}
		return 80
	}

	clearBlock := func() {
		if lastRows <= 0 {
			return
		}
		var b strings.Builder
		b.WriteByte('\r')
		if lastCursorRow > 0 {
			fmt.Fprintf(&b, "\x1b[%dA", lastCursorRow)
		}
		for i := 0; i < lastRows; i++ {
			b.WriteString("\x1b[2K")
			if i < lastRows-1 {
				b.WriteString("\x1b[B")
			}
		}
		if lastRows > 1 {
			fmt.Fprintf(&b, "\x1b[%dA", lastRows-1)
		}
		b.WriteByte('\r')
		_, _ = io.WriteString(out, b.String())
		lastRows = 0
		lastCursorRow = 0
	}

	redraw := func() {
		filtered := filterSessionItems(items, string(query))
		if len(filtered) == 0 {
			sel = 0
		} else if sel >= len(filtered) {
			sel = len(filtered) - 1
		} else if sel < 0 {
			sel = 0
		}
		cols := getCols()
		lines, curCol := formatSessionPickerLines(filtered, string(query), sel, cols, now)

		var b strings.Builder
		if lastRows > 0 {
			b.WriteByte('\r')
			if lastCursorRow > 0 {
				fmt.Fprintf(&b, "\x1b[%dA", lastCursorRow)
			}
			for i := 0; i < lastRows; i++ {
				b.WriteString("\x1b[2K")
				if i < lastRows-1 {
					b.WriteString("\x1b[B")
				}
			}
			if lastRows > 1 {
				fmt.Fprintf(&b, "\x1b[%dA", lastRows-1)
			}
			b.WriteByte('\r')
		}
		for i, ln := range lines {
			if i > 0 {
				b.WriteString("\r\n")
			}
			b.WriteString(ln)
		}
		// Move cursor back to row 0 (the filter header line) at curCol.
		drawnLastRow := len(lines) - 1
		b.WriteByte('\r')
		if drawnLastRow > 0 {
			fmt.Fprintf(&b, "\x1b[%dA", drawnLastRow)
		}
		if curCol > 0 {
			fmt.Fprintf(&b, "\x1b[%dC", curCol)
		}
		_, _ = io.WriteString(out, b.String())
		lastRows = len(lines)
		lastCursorRow = 0
	}

	readSeqByte := func(timeout time.Duration) (byte, error) {
		if in.Buffered() == 0 && rawFile != nil && timeout > 0 {
			_ = rawFile.SetReadDeadline(time.Now().Add(timeout))
			b, err := in.ReadByte()
			_ = rawFile.SetReadDeadline(time.Time{})
			return b, err
		}
		return in.ReadByte()
	}

	redraw()
	for {
		b, err := in.ReadByte()
		if err != nil {
			clearBlock()
			return "", false
		}
		filtered := filterSessionItems(items, string(query))
		switch b {
		case '\r', '\n':
			if b == '\r' && in.Buffered() > 0 {
				if next, perr := in.Peek(1); perr == nil && len(next) == 1 && next[0] == '\n' {
					_, _ = in.ReadByte()
				}
			}
			if len(filtered) == 0 {
				continue
			}
			chosen := filtered[sel].Path
			clearBlock()
			return chosen, true

		case 0x03, 0x04: // Ctrl+C, Ctrl+D
			clearBlock()
			return "", false

		case 0x10: // Ctrl+P (up)
			if len(filtered) > 0 {
				sel = (sel - 1 + len(filtered)) % len(filtered)
				redraw()
			}

		case 0x0e: // Ctrl+N (down)
			if len(filtered) > 0 {
				sel = (sel + 1) % len(filtered)
				redraw()
			}

		case 0x7f, 0x08: // Backspace
			if len(query) > 0 {
				query = query[:len(query)-1]
				sel = 0
				redraw()
			}

		case 0x15: // Ctrl+U
			if len(query) > 0 {
				query = nil
				sel = 0
				redraw()
			}

		case 0x1b: // Escape or CSI/SS3 arrow keys
			next, err := readSeqByte(35 * time.Millisecond)
			if err != nil {
				clearBlock()
				return "", false
			}
			if next == 'O' {
				if fin, serr := readSeqByte(35 * time.Millisecond); serr == nil {
					if fin == 'A' && len(filtered) > 0 {
						sel = (sel - 1 + len(filtered)) % len(filtered)
						redraw()
					} else if fin == 'B' && len(filtered) > 0 {
						sel = (sel + 1) % len(filtered)
						redraw()
					}
				}
				continue
			}
			if next != '[' {
				continue
			}
			var fin byte
			for i := 0; i < 16; i++ {
				c, serr := readSeqByte(35 * time.Millisecond)
				if serr != nil {
					break
				}
				if c >= 0x40 && c <= 0x7e {
					fin = c
					break
				}
			}
			if fin == 'A' && len(filtered) > 0 {
				sel = (sel - 1 + len(filtered)) % len(filtered)
				redraw()
			} else if fin == 'B' && len(filtered) > 0 {
				sel = (sel + 1) % len(filtered)
				redraw()
			}

		default:
			var r rune
			if b < 0x80 {
				r = rune(b)
			} else {
				_ = in.UnreadByte()
				r, _, err = in.ReadRune()
				if err != nil {
					clearBlock()
					return "", false
				}
			}
			if r < 0x20 || r == 0x7f {
				continue
			}
			query = append(query, r)
			sel = 0
			redraw()
		}
	}
}

func formatSessionPickerLines(items []SessionItem, query string, sel, cols int, now time.Time) ([]string, int) {
	if cols < 24 {
		cols = 80
	}
	maxCols := cols - 1
	const maxRows = 8

	// Header / filter line.
	const headerPrefix = "  ● resume  "
	curCol := visibleStringWidth(headerPrefix)
	var header string
	if query != "" {
		qClip := clipCols(query, maxCols-curCol)
		curCol += visibleStringWidth(qClip)
		header = fmt.Sprintf("  %s●%s %sresume%s  %s", ansiCyan, ansiReset, ansiDim, ansiReset, qClip)
	} else {
		hint := clipCols("type to filter · ↑/↓ · Enter · Esc", maxCols-curCol)
		header = fmt.Sprintf("  %s●%s %sresume%s  %s%s%s", ansiCyan, ansiReset, ansiDim, ansiReset, ansiDim, hint, ansiReset)
	}

	if len(items) == 0 {
		return []string{
			header,
			fmt.Sprintf("   %sno matching sessions%s", ansiDim, ansiReset),
		}, curCol
	}

	start := 0
	if sel >= maxRows {
		start = sel - maxRows + 1
	}
	end := start + maxRows
	if end > len(items) {
		end = len(items)
	}

	nameW := 18
	for i := start; i < end; i++ {
		if w := visibleStringWidth(items[i].Name); w > nameW {
			nameW = w
		}
	}
	if nameW > 26 {
		nameW = 26
	}

	lines := make([]string, 0, (end-start)+2)
	lines = append(lines, header)
	for i := start; i < end; i++ {
		it := items[i]
		name := clipCols(it.Name, nameW)
		pad := nameW - visibleStringWidth(name)
		if pad < 0 {
			pad = 0
		}
		meta := formatSessionMeta(it, now)
		if it.Current {
			meta += " · current"
		}
		// Prefix " ▸ " or "   " (3 cols) + nameW + "  " (2 cols) + meta + "  " (2 cols) + preview
		used := 3 + nameW + 2 + visibleStringWidth(meta)
		preview := ""
		if it.Preview != "" && maxCols-used-2 >= 8 {
			preview = "  " + clipCols(it.Preview, maxCols-used-2)
		}
		metaClip := meta
		if 3+nameW+2+visibleStringWidth(metaClip) > maxCols {
			metaClip = clipCols(metaClip, maxCols-(3+nameW+2))
			preview = ""
		}

		if i == sel {
			lines = append(lines, fmt.Sprintf(" %s▸%s %s%s%s%s  %s%s%s%s",
				ansiCyan, ansiReset,
				ansiBold, name, ansiReset, strings.Repeat(" ", pad),
				ansiDim, metaClip, ansiReset,
				preview))
		} else {
			dot := " "
			if it.Current {
				dot = ansiGreen + "●" + ansiReset
			}
			lines = append(lines, fmt.Sprintf(" %s %s%s%s  %s%s%s",
				dot, ansiDim, name, strings.Repeat(" ", pad), metaClip, preview, ansiReset))
		}
	}

	if len(items) > maxRows {
		var parts []string
		if start > 0 {
			parts = append(parts, fmt.Sprintf("↑%d", start))
		}
		if rem := len(items) - end; rem > 0 {
			parts = append(parts, fmt.Sprintf("↓%d", rem))
		}
		hint := fmt.Sprintf("   … %s  (%d/%d)", strings.Join(parts, " "), sel+1, len(items))
		lines = append(lines, ansiDim+clipCols(hint, maxCols)+ansiReset)
	}

	return lines, curCol
}
