package chat

import (
	"encoding/base64"
	"io"
	"os"
	"strings"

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
