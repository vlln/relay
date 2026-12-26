package chat

import (
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"relay/ext/session"
)

// emitOSCStatus writes a stateless OSC 7501 terminal status sequence.
// Terminals that do not implement OSC 7501 ignore it. Set RELAY_OSC_STATUS=0 to disable.
// msg is base64-encoded so ':' and control characters cannot corrupt the field list.
func emitOSCStatus(out io.Writer, state, kind, msg string) {
	if os.Getenv("RELAY_OSC_STATUS") == "0" || os.Getenv("TERM") == "dumb" || !isTTYWriter(out) {
		return
	}
	var b strings.Builder
	b.WriteString("\x1b]7501;state=")
	b.WriteString(state)
	b.WriteString(":app=relay")
	if kind != "" {
		b.WriteString(":kind=")
		b.WriteString(kind)
	}
	if msg = strings.TrimSpace(strings.ReplaceAll(msg, "\n", " ")); msg != "" {
		b.WriteString(":msg=")
		b.WriteString(base64.StdEncoding.EncodeToString([]byte(clipText(msg, 120))))
	}
	b.WriteString("\x1b\\")
	_, _ = io.WriteString(out, b.String())
}

func (s *chatSession) reportStatus(state, kind, msg string) {
	emitOSCStatus(s.cfg.Out, state, kind, msg)
	if s.titleActive {
		emitWindowTitle(s.cfg.Out, state, s.projectDirName())
	}
}

// setupWindowTitle pushes the terminal's title stack before emitting branded
// tab/window titles so exit restores the exact prior title via XTWINOPS pop.
func (s *chatSession) setupWindowTitle() {
	if os.Getenv("RELAY_TITLE") == "0" || os.Getenv("TERM") == "dumb" || !isTTYWriter(s.cfg.Out) {
		return
	}
	_, _ = io.WriteString(s.cfg.Out, "\x1b[22;2t")
	s.titleActive = true
	baseRestore := s.restoreTTYFn
	s.restoreTTYFn = func() {
		if baseRestore != nil {
			baseRestore()
		}
		if s.titleActive {
			_, _ = io.WriteString(s.cfg.Out, "\x1b[23;2t")
			s.titleActive = false
		}
	}
	emitWindowTitle(s.cfg.Out, "idle", s.projectDirName())
}

func (s *chatSession) projectDirName() string {
	wd := strings.TrimSpace(s.cfg.WorkDir)
	if wd == "" {
		return ""
	}
	abs, err := filepath.Abs(wd)
	if err != nil {
		return ""
	}
	base := filepath.Base(abs)
	if base == "." || base == string(filepath.Separator) {
		return ""
	}
	return sanitizeWindowTitleText(base)
}

func emitWindowTitle(out io.Writer, state, dirName string) {
	icon := "⚡"
	switch state {
	case "working":
		icon = "⠋"
	case "blocked":
		icon = "⏸"
	case "error":
		icon = "✗"
	}
	title := icon + " Relay"
	if dirName = sanitizeWindowTitleText(dirName); dirName != "" {
		title += " — " + dirName
	}
	_, _ = io.WriteString(out, "\x1b]2;"+title+"\x1b\\")
}

func sanitizeWindowTitleText(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r == '\n' || r == '\r' {
			b.WriteByte(' ')
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(clipText(b.String(), 160))
}

func (s *chatSession) clearStatus() {
	emitOSCStatus(s.cfg.Out, "clear", "", "")
}

func (s *chatSession) reportTurnDone() {
	s.turnMu.Lock()
	in, out, cr, cw := s.totalIn, s.totalOut, s.totalCacheRead, s.totalCacheWrite
	s.turnMu.Unlock()
	msg := ""
	if in > 0 || out > 0 || cr > 0 || cw > 0 {
		msg = session.FormatUsageLine(in, out, cr, cw)
	}
	s.reportStatus("done", "", msg)
}
