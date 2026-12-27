package chat

import (
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// streamMarkdown renders streaming assistant prose with zero external
// dependencies: fenced code blocks, # headings, **bold**, `inline code`, and
// ANSI/CJK-aware word wrapping so words never split mid-token at the right edge.
type streamMarkdown struct {
	out         io.Writer
	colsFn      func() int
	inFence     bool
	atLineStart bool
	col         int
	lineBuf     strings.Builder
}

func newStreamMarkdown(out io.Writer, colsFn func() int) *streamMarkdown {
	return &streamMarkdown{
		out:         out,
		colsFn:      colsFn,
		atLineStart: true,
	}
}

func (m *streamMarkdown) cols() int {
	if m.colsFn != nil {
		if c := m.colsFn(); c >= 20 {
			return c
		}
	}
	return 80
}

func (m *streamMarkdown) reset() {
	m.inFence = false
	m.atLineStart = true
	m.col = 0
	m.lineBuf.Reset()
}

// Write ingests a streaming text delta. Completed lines render immediately;
// partial prose lines flush word-by-word unless an inline ** or ` span or a
// line-start ```/# marker is still open.
func (m *streamMarkdown) Write(chunk string) {
	if chunk == "" {
		return
	}
	for i := 0; i < len(chunk); {
		nl := strings.IndexByte(chunk[i:], '\n')
		if nl >= 0 {
			m.lineBuf.WriteString(chunk[i : i+nl])
			m.emitCompleteLine(m.lineBuf.String(), true)
			m.lineBuf.Reset()
			i += nl + 1
			continue
		}
		m.lineBuf.WriteString(chunk[i:])
		m.tryFlushSafePrefix()
		i = len(chunk)
	}
}

// Flush emits any remaining buffered partial line and resets markdown state.
func (m *streamMarkdown) Flush() {
	if m.lineBuf.Len() > 0 {
		m.emitCompleteLine(m.lineBuf.String(), false)
		m.lineBuf.Reset()
	}
	m.inFence = false
	m.atLineStart = true
	m.col = 0
}

// tryFlushSafePrefix flushes completed words on the current prose line when we
// are certain the line is not a fence/heading and no inline span is open.
func (m *streamMarkdown) tryFlushSafePrefix() {
	if m.inFence {
		return
	}
	buf := m.lineBuf.String()
	if m.atLineStart {
		trimmed := strings.TrimLeft(buf, " \t")
		if trimmed == "" || strings.HasPrefix("```", trimmed) || strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "#") {
			return
		}
	}
	// Hold while an inline code or bold span is still open on this line.
	if hasUnclosedInlineSpan(buf) {
		return
	}
	lastSpace := strings.LastIndexAny(buf, " \t")
	if lastSpace < 0 {
		return
	}
	prefix := buf[:lastSpace+1]
	rest := buf[lastSpace+1:]
	if hasUnclosedInlineSpan(prefix) {
		return
	}
	m.writeWrappedProse(prefix)
	m.atLineStart = false
	m.lineBuf.Reset()
	m.lineBuf.WriteString(rest)
}

func (m *streamMarkdown) emitCompleteLine(seg string, hasNL bool) {
	trimmed := strings.TrimSpace(seg)
	if m.atLineStart && strings.HasPrefix(trimmed, "```") {
		m.inFence = !m.inFence
		fmt.Fprintf(m.out, "%s%s%s", ansiDim, seg, ansiReset)
		if hasNL {
			fmt.Fprint(m.out, "\n")
		}
		m.atLineStart = hasNL
		m.col = 0
		return
	}
	if m.inFence {
		if m.atLineStart {
			fmt.Fprintf(m.out, "%s  │ %s", ansiDim, ansiReset)
		}
		fmt.Fprintf(m.out, "%s%s%s", ansiCyan, seg, ansiReset)
		if hasNL {
			fmt.Fprint(m.out, "\n")
		}
		m.atLineStart = hasNL
		m.col = 0
		return
	}
	if m.atLineStart {
		if heading, ok := stripMarkdownHeading(seg); ok {
			m.writeWrappedStyledTokens(tokenizeStyled(heading, ansiBold+ansiBrightWhite))
			if hasNL {
				fmt.Fprint(m.out, "\n")
			}
			m.atLineStart = hasNL
			m.col = 0
			return
		}
	}
	m.writeWrappedProse(seg)
	if hasNL {
		fmt.Fprint(m.out, "\n")
		m.atLineStart = true
		m.col = 0
	} else {
		m.atLineStart = false
	}
}

type styledSpan struct {
	text  string
	style string
}

func (m *streamMarkdown) writeWrappedProse(s string) {
	spans := parseInlineMarkdown(s)
	var toks []styledSpan
	for _, sp := range spans {
		toks = append(toks, tokenizeStyled(sp.text, sp.style)...)
	}
	m.writeWrappedStyledTokens(toks)
}

func (m *streamMarkdown) writeWrappedStyledTokens(toks []styledSpan) {
	maxCols := m.cols() - 1
	if maxCols < 20 {
		maxCols = 20
	}
	for _, tok := range toks {
		if tok.text == "" {
			continue
		}
		w := visibleStringWidth(tok.text)
		isSpace := strings.Trim(tok.text, " \t") == ""
		if isSpace {
			if m.col == 0 {
				// Preserve leading indentation at real line start only; drop wrapped space.
				if m.atLineStart {
					fmt.Fprint(m.out, tok.text)
					m.col += w
				}
				continue
			}
			if m.col+w > maxCols {
				fmt.Fprint(m.out, "\n")
				m.col = 0
				continue
			}
			fmt.Fprint(m.out, tok.text)
			m.col += w
			continue
		}
		if m.col > 0 && m.col+w > maxCols {
			fmt.Fprint(m.out, "\n")
			m.col = 0
		}
		if w > maxCols {
			// Single token wider than terminal: break cleanly by display width.
			rem := tok.text
			for rem != "" {
				avail := maxCols - m.col
				if avail <= 2 {
					fmt.Fprint(m.out, "\n")
					m.col = 0
					avail = maxCols
				}
				head, tail := takeCols(rem, avail)
				emitStyled(m.out, head, tok.style)
				m.col += visibleStringWidth(head)
				rem = tail
			}
			continue
		}
		emitStyled(m.out, tok.text, tok.style)
		m.col += w
		m.atLineStart = false
	}
}

func emitStyled(w io.Writer, text, style string) {
	if style == "" {
		fmt.Fprint(w, text)
		return
	}
	fmt.Fprintf(w, "%s%s%s", style, text, ansiReset)
}

func tokenizeStyled(s, style string) []styledSpan {
	var out []styledSpan
	i := 0
	for i < len(s) {
		if s[i] == ' ' || s[i] == '\t' {
			j := i + 1
			for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
				j++
			}
			out = append(out, styledSpan{text: s[i:j], style: ""})
			i = j
			continue
		}
		// Split CJK runes individually so Chinese/Japanese text wraps naturally,
		// while keeping ASCII/Latin words and hyphenated identifiers together.
		rn, size := utf8.DecodeRuneInString(s[i:])
		if runeDisplayWidth(rn) == 2 {
			out = append(out, styledSpan{text: s[i : i+size], style: style})
			i += size
			continue
		}
		j := i + size
		for j < len(s) {
			if s[j] == ' ' || s[j] == '\t' {
				break
			}
			nr, nsz := utf8.DecodeRuneInString(s[j:])
			if runeDisplayWidth(nr) == 2 {
				break
			}
			j += nsz
		}
		out = append(out, styledSpan{text: s[i:j], style: style})
		i = j
	}
	return out
}

func parseInlineMarkdown(s string) []styledSpan {
	var out []styledSpan
	var plain strings.Builder
	flushPlain := func() {
		if plain.Len() > 0 {
			out = append(out, styledSpan{text: plain.String()})
			plain.Reset()
		}
	}
	for i := 0; i < len(s); {
		if s[i] == '`' {
			end := strings.IndexByte(s[i+1:], '`')
			if end > 0 {
				flushPlain()
				out = append(out, styledSpan{text: s[i+1 : i+1+end], style: ansiCyan})
				i += end + 2
				continue
			}
		}
		if i+1 < len(s) && s[i] == '*' && s[i+1] == '*' {
			end := strings.Index(s[i+2:], "**")
			if end > 0 {
				flushPlain()
				out = append(out, styledSpan{text: s[i+2 : i+2+end], style: ansiBold + ansiBrightWhite})
				i += end + 4
				continue
			}
		}
		plain.WriteByte(s[i])
		i++
	}
	flushPlain()
	return out
}

func hasUnclosedInlineSpan(s string) bool {
	inCode := false
	inBold := false
	for i := 0; i < len(s); {
		if s[i] == '`' {
			inCode = !inCode
			i++
			continue
		}
		if !inCode && i+1 < len(s) && s[i] == '*' && s[i+1] == '*' {
			inBold = !inBold
			i += 2
			continue
		}
		i++
	}
	return inCode || inBold
}

func stripMarkdownHeading(s string) (string, bool) {
	trimmed := strings.TrimLeft(s, " ")
	hashes := 0
	for hashes < len(trimmed) && hashes < 4 && trimmed[hashes] == '#' {
		hashes++
	}
	if hashes >= 1 && hashes <= 3 && hashes < len(trimmed) && trimmed[hashes] == ' ' {
		return strings.TrimSpace(trimmed[hashes+1:]), true
	}
	return "", false
}

func takeCols(s string, maxCols int) (string, string) {
	w := 0
	for i := 0; i < len(s); {
		rn, size := utf8.DecodeRuneInString(s[i:])
		rw := runeDisplayWidth(rn)
		if w+rw > maxCols {
			if i == 0 {
				return s[:size], s[size:]
			}
			return s[:i], s[i:]
		}
		w += rw
		i += size
	}
	return s, ""
}
