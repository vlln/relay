package chat

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"relay/internal/trace"
)

const (
	ansiReset       = "\x1b[0m"
	ansiBold        = "\x1b[1m"
	ansiDim         = "\x1b[2m"
	ansiItalic      = "\x1b[3m"
	ansiDimItalic   = "\x1b[2;3m"
	ansiRed         = "\x1b[31m"
	ansiGreen       = "\x1b[32m"
	ansiYellow      = "\x1b[33m"
	ansiMagenta     = "\x1b[35m"
	ansiCyan        = "\x1b[36m"
	ansiBrightWhite = "\x1b[97m"
	ansiTurnBadge   = "\x1b[48;5;236;38;5;111m"

	maxThinkingPreviewLines = 4
	maxToolPreviewLines     = 4
	maxErrorTailLines       = 8
)

// BannerInfo holds startup session metadata for the borderless jcode-style header.
type BannerInfo struct {
	Model        string
	Thinking     string
	WorkDir      string
	GitBranch    string
	ToolCount    int
	MCPCount     int
	SessionID    string
	ResumedCount int
}

// FooterInfo holds live session telemetry for the right-aligned bottom HUD line.
type FooterInfo struct {
	WorkDir   string
	GitBranch string
	InTokens  int
	CtxWindow int
	Model     string
	Thinking  string
}

var spinnerFrames = [...]string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// TTYRenderer provides a zero-dependency, native-scrollback ANSI UI layer for
// interactive `relay chat` sessions: in-place folded tool execution with a
// bounded 4-line live tail, collapsible thinking timer, lightweight fenced
// code-block styling, and a compact per-turn HUD line.
//
// When stdout/stderr is not a color-capable TTY, chatSession leaves ui == nil
// and falls back to plain-text output for full script/pipe compatibility.
type TTYRenderer struct {
	out     io.Writer
	errOut  io.Writer
	colsFn  func() int
	verbose bool

	mu             sync.Mutex
	liveRows       int       // number of live ANSI rows currently drawn on errOut (excluding current cursor line)
	liveActive     bool      // whether a live block is currently drawn on errOut
	mode           string    // "", "thinking", "prepare", "tools"
	spinIdx        int
	startedAt      time.Time
	prepareName    string
	activeCalls       []trace.Block
	previewLines      []string
	previewPartial    string
	totalLines        int
	thinkingLines     []string
	thinkingPartial   string
	thinkingTotal     int
	thinkingHasOutput bool
	lastDraw          time.Time
	stopTick          chan struct{}

	// Lightweight streaming Markdown state for assistant text on out.
	mdMu        sync.Mutex
	inFence     bool
	atLineStart bool
	lineBuf     strings.Builder
}

func NewTTYRenderer(out, errOut io.Writer, colsFn func() int) *TTYRenderer {
	return &TTYRenderer{
		out:         out,
		errOut:      errOut,
		colsFn:      colsFn,
		atLineStart: true,
	}
}

func (r *TTYRenderer) SetVerbose(v bool) {
	r.mu.Lock()
	r.verbose = v
	r.mu.Unlock()
}

func (r *TTYRenderer) Verbose() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.verbose
}

func (r *TTYRenderer) cols() int {
	if r.colsFn != nil {
		if c := r.colsFn(); c >= 20 {
			return c
		}
	}
	return 80
}

// clearLiveLocked erases the currently drawn live block on errOut so the cursor
// returns to column 0 of the block's first line.
func (r *TTYRenderer) clearLiveLocked() {
	if !r.liveActive {
		return
	}
	if r.liveRows > 0 {
		fmt.Fprintf(r.errOut, "\x1b[%dA\r\x1b[J", r.liveRows)
	} else {
		fmt.Fprint(r.errOut, "\r\x1b[J")
	}
	r.liveActive = false
	r.liveRows = 0
}

func (r *TTYRenderer) stopTickerLocked() {
	if r.stopTick != nil {
		close(r.stopTick)
		r.stopTick = nil
	}
}

func (r *TTYRenderer) startTickerLocked() {
	r.stopTickerLocked()
	ch := make(chan struct{})
	r.stopTick = ch
	go func() {
		tk := time.NewTicker(150 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-ch:
				return
			case <-tk.C:
				r.mu.Lock()
				if r.stopTick != ch || r.mode == "" {
					r.mu.Unlock()
					return
				}
				r.spinIdx = (r.spinIdx + 1) % len(spinnerFrames)
				r.redrawLocked()
				r.mu.Unlock()
			}
		}
	}()
}

func (r *TTYRenderer) redrawLocked() {
	cols := r.cols()
	r.clearLiveLocked()
	spin := spinnerFrames[r.spinIdx%len(spinnerFrames)]
	elapsed := formatElapsed(time.Since(r.startedAt))

	switch r.mode {
	case "thinking":
		if r.verbose {
			return
		}
		rows := 0
		preview := r.thinkingPreviewLinesLocked(cols)
		if len(preview) > 0 {
			for i, pl := range preview {
				if i > 0 {
					fmt.Fprint(r.errOut, "\n")
					rows++
				}
				fmt.Fprintf(r.errOut, "%s%s%s", ansiDimItalic, clipCols(pl, cols-1), ansiReset)
			}
			status := clipCols(fmt.Sprintf("%s thinking · %s", spin, elapsed), cols-1)
			fmt.Fprintf(r.errOut, "\n%s%s%s", ansiDim, status, ansiReset)
			rows++
		} else {
			line := clipCols(fmt.Sprintf("%s thinking · %s  (Ctrl-C to abort)", spin, elapsed), cols-1)
			fmt.Fprintf(r.errOut, "%s%s%s", ansiDim, line, ansiReset)
		}
		r.liveActive = true
		r.liveRows = rows
	case "prepare":
		line := clipCols(fmt.Sprintf("  %s preparing %s…  %s", spin, r.prepareName, elapsed), cols-1)
		fmt.Fprintf(r.errOut, "%s%s%s", ansiDim, line, ansiReset)
		r.liveActive = true
		r.liveRows = 0
	case "tools":
		if r.verbose {
			return
		}
		header := formatCallsHeader(r.activeCalls)
		hdrLine := clipCols(fmt.Sprintf("  %s %s  (%s · Ctrl-C to abort)", spin, header, elapsed), cols-1)
		fmt.Fprintf(r.errOut, "%s%s%s", ansiCyan, hdrLine, ansiReset)
		rows := 0
		for _, pl := range r.previewLines {
			trimmed := clipCols(pl, cols-6)
			fmt.Fprintf(r.errOut, "\n%s    │ %s%s", ansiDim, trimmed, ansiReset)
			rows++
		}
		r.liveActive = true
		r.liveRows = rows
	}
	r.lastDraw = time.Now()
}

func (r *TTYRenderer) thinkingPreviewLinesLocked(cols int) []string {
	var all []string
	all = append(all, r.thinkingLines...)
	if t := strings.TrimSpace(r.thinkingPartial); t != "" {
		all = append(all, t)
	}
	if len(all) > maxThinkingPreviewLines {
		all = all[len(all)-maxThinkingPreviewLines:]
	}
	return all
}

// StartThinking begins the live dim-italic thinking stream.
func (r *TTYRenderer) StartThinking() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.mode == "thinking" {
		return
	}
	r.stopTickerLocked()
	r.clearLiveLocked()
	r.mode = "thinking"
	r.startedAt = time.Now()
	r.spinIdx = 0
	r.thinkingLines = nil
	r.thinkingPartial = ""
	r.thinkingTotal = 0
	r.thinkingHasOutput = false
	if r.verbose {
		return
	}
	r.redrawLocked()
	r.startTickerLocked()
}

// FeedThinking streams reasoning tokens into the dim-italic thinking block.
func (r *TTYRenderer) FeedThinking(chunk string) {
	if chunk == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.mode != "thinking" {
		return
	}
	clean := stripANSIAndControls(chunk)
	if clean == "" {
		return
	}
	if r.verbose {
		fmt.Fprintf(r.errOut, "%s%s%s", ansiDimItalic, clean, ansiReset)
		r.thinkingHasOutput = true
		return
	}
	cols := r.cols()
	wrapAt := cols - 2
	if wrapAt < 20 {
		wrapAt = 20
	}
	combined := r.thinkingPartial + clean
	parts := strings.Split(combined, "\n")
	for _, rawLine := range parts[:len(parts)-1] {
		for _, wrapped := range wrapCols(strings.TrimSpace(rawLine), wrapAt) {
			r.thinkingTotal++
			r.thinkingLines = append(r.thinkingLines, wrapped)
			if len(r.thinkingLines) > maxThinkingPreviewLines {
				r.thinkingLines = r.thinkingLines[len(r.thinkingLines)-maxThinkingPreviewLines:]
			}
		}
	}
	// Soft-wrap long single-paragraph thinking streams so live preview stays readable.
	rem := parts[len(parts)-1]
	for visibleStringWidth(rem) > wrapAt {
		head, tail := splitWrapOnce(rem, wrapAt)
		if head == "" {
			break
		}
		r.thinkingTotal++
		r.thinkingLines = append(r.thinkingLines, head)
		if len(r.thinkingLines) > maxThinkingPreviewLines {
			r.thinkingLines = r.thinkingLines[len(r.thinkingLines)-maxThinkingPreviewLines:]
		}
		rem = tail
	}
	r.thinkingPartial = rem
	if time.Since(r.lastDraw) >= 60*time.Millisecond {
		r.redrawLocked()
	}
}

func (r *TTYRenderer) finishThinkingLocked() {
	elapsed := time.Since(r.startedAt)
	verbose := r.verbose
	hasVerboseOut := r.thinkingHasOutput
	cols := r.cols()
	lines := r.thinkingPreviewLinesLocked(cols)
	total := r.thinkingTotal
	if strings.TrimSpace(r.thinkingPartial) != "" {
		total++
	}
	r.stopTickerLocked()
	r.clearLiveLocked()
	r.mode = ""
	r.thinkingLines = nil
	r.thinkingPartial = ""
	r.thinkingTotal = 0
	r.thinkingHasOutput = false

	if verbose {
		if hasVerboseOut {
			fmt.Fprintln(r.errOut)
		}
		return
	}
	if len(lines) > 0 {
		// Short thoughts stay cleanly visible in dim italic (jcode style);
		// long thoughts keep the last 3 lines plus a single compact summary.
		display := lines
		if total > maxThinkingPreviewLines && len(display) > 3 {
			display = display[len(display)-3:]
		}
		for _, l := range display {
			fmt.Fprintf(r.errOut, "%s%s%s\n", ansiDimItalic, clipCols(l, cols-1), ansiReset)
		}
		if total > maxThinkingPreviewLines {
			fmt.Fprintf(r.errOut, "%s· thought %s (%d lines · /verbose for full)%s\n", ansiDim, formatElapsed(elapsed), total, ansiReset)
		}
		fmt.Fprintln(r.errOut)
		return
	}
	if elapsed >= 250*time.Millisecond {
		fmt.Fprintf(r.errOut, "%s· thought %s%s\n", ansiDim, formatElapsed(elapsed), ansiReset)
	}
}

// EndThinking settles the live thinking stream cleanly above the assistant reply.
func (r *TTYRenderer) EndThinking() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.mode != "thinking" {
		return
	}
	r.finishThinkingLocked()
}

// StartToolPrepare shows a transient single-line indicator while tool arguments stream.
func (r *TTYRenderer) StartToolPrepare(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.mode == "thinking" {
		r.finishThinkingLocked()
	}
	if r.mode == "tools" {
		return
	}
	r.stopTickerLocked()
	r.clearLiveLocked()
	r.mode = "prepare"
	r.prepareName = name
	r.startedAt = time.Now()
	r.spinIdx = 0
	r.redrawLocked()
	r.startTickerLocked()
}

// StartTools begins a folded live tool execution block (or raw header in verbose mode).
func (r *TTYRenderer) StartTools(calls []trace.Block) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopTickerLocked()
	r.clearLiveLocked()
	r.mode = "tools"
	r.activeCalls = append([]trace.Block(nil), calls...)
	r.previewLines = nil
	r.previewPartial = ""
	r.totalLines = 0
	r.startedAt = time.Now()
	r.spinIdx = 0
	if r.verbose {
		fmt.Fprintf(r.errOut, "%s  ▸ %s%s\n", ansiCyan, formatCallsHeader(calls), ansiReset)
		return
	}
	r.redrawLocked()
	r.startTickerLocked()
}

// PauseForApproval temporarily clears the live spinner block so interactive
// approval prompts render cleanly on a fresh line.
func (r *TTYRenderer) PauseForApproval() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopTickerLocked()
	r.clearLiveLocked()
}

// ResumeAfterApproval restores the live tool spinner after an approval prompt.
func (r *TTYRenderer) ResumeAfterApproval() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.mode == "tools" && !r.verbose {
		r.redrawLocked()
		r.startTickerLocked()
	}
}

// FeedToolProgress ingests a live stdout/stderr chunk from an executing tool.
func (r *TTYRenderer) FeedToolProgress(chunk string) {
	if chunk == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.verbose {
		fmt.Fprint(r.errOut, chunk)
		return
	}
	if r.mode != "tools" {
		return
	}
	clean := stripANSIAndControls(chunk)
	combined := r.previewPartial + clean
	parts := strings.Split(combined, "\n")
	r.previewPartial = parts[len(parts)-1]
	for _, line := range parts[:len(parts)-1] {
		r.totalLines++
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		r.previewLines = append(r.previewLines, trimmed)
		if len(r.previewLines) > maxToolPreviewLines {
			r.previewLines = r.previewLines[len(r.previewLines)-maxToolPreviewLines:]
		}
	}
	if time.Since(r.lastDraw) >= 60*time.Millisecond {
		r.redrawLocked()
	}
}

// FinishTools collapses the live tool preview into 1 concise summary line per
// tool call (expanding up to 8 error tail lines on failure).
func (r *TTYRenderer) FinishTools(calls []trace.Block, results []trace.Block, aborted bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	elapsed := formatElapsed(time.Since(r.startedAt))
	totalLines := r.totalLines
	if strings.TrimSpace(r.previewPartial) != "" {
		totalLines++
	}
	verbose := r.verbose
	r.stopTickerLocked()
	r.clearLiveLocked()
	r.mode = ""
	r.activeCalls = nil
	r.previewLines = nil
	r.previewPartial = ""

	if verbose && totalLines > 0 {
		fmt.Fprintln(r.errOut)
	}

	cols := r.cols()
	byID := make(map[string]trace.Block, len(results))
	for _, res := range results {
		byID[res.ToolUseID] = res
	}
	for _, c := range calls {
		summary := formatToolCallSummary(c)
		res, hasRes := byID[c.ID]
		if aborted {
			line := clipCols(fmt.Sprintf("%s  (aborted · %s)", summary, elapsed), cols-5)
			fmt.Fprintf(r.errOut, "  %s✗%s %s%s%s\n", ansiYellow, ansiReset, ansiDim, line, ansiReset)
			continue
		}
		if hasRes && res.IsError {
			line := clipCols(fmt.Sprintf("%s  (error · %s)", summary, elapsed), cols-5)
			fmt.Fprintf(r.errOut, "  %s✗%s %s%s%s\n", ansiRed, ansiReset, ansiRed, line, ansiReset)
			for _, el := range tailNonEmptyLines(stripANSIAndControls(res.Content), maxErrorTailLines) {
				fmt.Fprintf(r.errOut, "%s    │ %s%s\n", ansiDim, clipCols(el, cols-6), ansiReset)
			}
			continue
		}
		lineCount := totalLines
		if len(calls) > 1 && hasRes {
			lineCount = countNonEmptyLines(res.Content)
		} else if lineCount == 0 && hasRes {
			lineCount = countNonEmptyLines(res.Content)
		}
		meta := elapsed
		if lineCount > 0 {
			meta = fmt.Sprintf("%d lines · %s", lineCount, elapsed)
		}
		head := clipCols(summary, cols-len(meta)-10)
		fmt.Fprintf(r.errOut, "  %s✓%s %s %s(%s)%s\n", ansiGreen, ansiReset, head, ansiDim, meta, ansiReset)
	}
}

// ClearLive stops any active live spinner/timer cleanly (used on retry, error, or turn end).
func (r *TTYRenderer) ClearLive() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopTickerLocked()
	r.clearLiveLocked()
	r.mode = ""
}

// WriteText streams assistant text with lightweight fenced code-block styling
// and zero buffering delay for normal prose tokens.
func (r *TTYRenderer) WriteText(chunk string) {
	if chunk == "" {
		return
	}
	r.mdMu.Lock()
	defer r.mdMu.Unlock()

	for i := 0; i < len(chunk); {
		nl := strings.IndexByte(chunk[i:], '\n')
		var seg string
		hasNL := false
		if nl >= 0 {
			seg = chunk[i : i+nl]
			hasNL = true
			i += nl + 1
		} else {
			seg = chunk[i:]
			i = len(chunk)
		}

		// Buffer only while we might still be matching a ``` fence prefix at line start.
		if r.atLineStart && r.lineBuf.Len() == 0 && !hasNL {
			trimmed := strings.TrimLeft(seg, " \t")
			if trimmed == "" || strings.HasPrefix("```", trimmed) || strings.HasPrefix(trimmed, "```") {
				r.lineBuf.WriteString(seg)
				continue
			}
		}
		if r.lineBuf.Len() > 0 {
			r.lineBuf.WriteString(seg)
			if !hasNL {
				continue
			}
			seg = r.lineBuf.String()
			r.lineBuf.Reset()
		}

		if r.atLineStart && strings.HasPrefix(strings.TrimSpace(seg), "```") {
			r.inFence = !r.inFence
			fmt.Fprintf(r.out, "%s%s%s", ansiDim, seg, ansiReset)
		} else if r.inFence {
			if r.atLineStart {
				fmt.Fprintf(r.out, "%s  │ %s", ansiDim, ansiReset)
			}
			fmt.Fprintf(r.out, "%s%s%s", ansiCyan, seg, ansiReset)
		} else {
			fmt.Fprint(r.out, seg)
		}
		if hasNL {
			fmt.Fprint(r.out, "\n")
			r.atLineStart = true
		} else {
			r.atLineStart = false
		}
	}
}

// FlushText flushes any buffered partial line at the end of a turn and resets fence state.
func (r *TTYRenderer) FlushText() {
	r.mdMu.Lock()
	defer r.mdMu.Unlock()
	if r.lineBuf.Len() > 0 {
		seg := r.lineBuf.String()
		r.lineBuf.Reset()
		if r.inFence {
			fmt.Fprintf(r.out, "%s  │ %s%s%s%s", ansiDim, ansiReset, ansiCyan, seg, ansiReset)
		} else {
			fmt.Fprint(r.out, seg)
		}
	}
	r.inFence = false
	r.atLineStart = true
}

// PrintUsageHUD renders a compact dim per-turn status strip.
func (r *TTYRenderer) PrintUsageHUD(model, thinking string, inTok, outTok, cacheRead, cacheWrite, ctxWindow int) {
	var parts []string
	if model != "" {
		if thinking != "" && thinking != "off" {
			parts = append(parts, fmt.Sprintf("%s [%s]", model, thinking))
		} else {
			parts = append(parts, model)
		}
	}
	if ctxWindow > 0 && inTok > 0 {
		pct := (inTok * 100) / ctxWindow
		parts = append(parts, fmt.Sprintf("%s/%s (%d%%)", formatCompactTokens(inTok), formatCompactTokens(ctxWindow), pct))
	}
	parts = append(parts, fmt.Sprintf("in %s · out %s", formatCompactTokens(inTok), formatCompactTokens(outTok)))
	if cacheRead > 0 {
		denom := inTok + cacheRead
		if denom > 0 {
			parts = append(parts, fmt.Sprintf("cache %d%%", (cacheRead*100)/denom))
		}
	} else if cacheWrite > 0 {
		parts = append(parts, fmt.Sprintf("cache +%s", formatCompactTokens(cacheWrite)))
	}
	fmt.Fprintf(r.errOut, "%s  %s%s\n", ansiDim, strings.Join(parts, " · "), ansiReset)
}

func formatCallsHeader(calls []trace.Block) string {
	if len(calls) == 1 {
		return formatToolCallSummary(calls[0])
	}
	names := make([]string, len(calls))
	for i, c := range calls {
		names[i] = formatToolCallSummary(c)
	}
	return strings.Join(names, ", ")
}

func formatElapsed(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	m := int(d / time.Minute)
	s := int((d % time.Minute) / time.Second)
	return fmt.Sprintf("%dm%02ds", m, s)
}

func formatCompactTokens(n int) string {
	if n >= 1000000 {
		return fmt.Sprintf("%.1fM", float64(n)/1000000.0)
	}
	if n >= 1000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000.0)
	}
	return fmt.Sprintf("%d", n)
}

func clipCols(s string, maxCols int) string {
	if maxCols <= 3 {
		return ""
	}
	w := 0
	var b strings.Builder
	for i := 0; i < len(s); {
		rn, size := utf8.DecodeRuneInString(s[i:])
		rw := runeDisplayWidth(rn)
		if w+rw > maxCols-1 {
			b.WriteRune('…')
			return b.String()
		}
		b.WriteRune(rn)
		w += rw
		i += size
	}
	return b.String()
}

func stripANSIAndControls(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '\x1b' && i+1 < len(s) {
			if s[i+1] == '[' {
				i += 2
				for i < len(s) && !(s[i] >= 0x40 && s[i] <= 0x7e) {
					i++
				}
				if i < len(s) {
					i++
				}
				continue
			}
			if s[i+1] == ']' {
				i += 2
				for i < len(s) && s[i] != '\x07' {
					if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '\\' {
						i += 2
						break
					}
					i++
				}
				if i < len(s) && s[i] == '\x07' {
					i++
				}
				continue
			}
		}
		c := s[i]
		if c == '\r' || c == '\t' {
			if c == '\t' {
				b.WriteString("  ")
			}
			i++
			continue
		}
		if c < 0x20 && c != '\n' {
			i++
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

func countNonEmptyLines(s string) int {
	n := 0
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

func tailNonEmptyLines(s string, max int) []string {
	var all []string
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			all = append(all, t)
		}
	}
	if len(all) <= max {
		return all
	}
	return all[len(all)-max:]
}

// PrintBanner renders a borderless 3-line jcode-style startup snapshot.
func (r *TTYRenderer) PrintBanner(info BannerInfo) {
	var head strings.Builder
	fmt.Fprintf(&head, "%s%srelay%s", ansiBold, ansiBrightWhite, ansiReset)
	if info.Model != "" {
		fmt.Fprintf(&head, " %s·%s %s%s%s", ansiDim, ansiReset, ansiBold+ansiMagenta, info.Model, ansiReset)
	}
	if info.Thinking != "" && info.Thinking != "off" {
		fmt.Fprintf(&head, " %s[%s]%s", ansiDim, info.Thinking, ansiReset)
	}
	fmt.Fprintln(r.errOut, head.String())

	var meta []string
	if info.WorkDir != "" {
		loc := info.WorkDir
		if info.GitBranch != "" {
			loc += " (" + info.GitBranch + ")"
		}
		meta = append(meta, loc)
	}
	if info.ToolCount > 0 {
		meta = append(meta, fmt.Sprintf("%d tools", info.ToolCount))
	}
	if info.MCPCount > 0 {
		meta = append(meta, fmt.Sprintf("%d mcp", info.MCPCount))
	}
	if info.SessionID != "" {
		sid := info.SessionID
		if len(sid) > 12 {
			sid = sid[:12]
		}
		if info.ResumedCount > 0 {
			meta = append(meta, fmt.Sprintf("resumed %s (%d entries)", sid, info.ResumedCount))
		} else {
			meta = append(meta, "session "+sid)
		}
	}
	if len(meta) > 0 {
		fmt.Fprintf(r.errOut, "%s●%s %s%s%s\n", ansiGreen, ansiReset, ansiDim, strings.Join(meta, " · "), ansiReset)
	}
	fmt.Fprintf(r.errOut, "%s/help · /model · /thinking · /verbose%s\n\n", ansiDim, ansiReset)
}

// PrintTurnMetrics renders a quiet jcode-style per-turn metrics strip
// (`5.8s · 138.7 tps · ↑346 ↓455 · cache 99%`).
func (r *TTYRenderer) PrintTurnMetrics(elapsed time.Duration, inTok, outTok, cacheRead, cacheWrite int) {
	var parts []string
	if elapsed > 0 {
		parts = append(parts, formatElapsed(elapsed))
	}
	if outTok > 0 && elapsed >= 50*time.Millisecond {
		tps := float64(outTok) / elapsed.Seconds()
		parts = append(parts, fmt.Sprintf("%.1f tps", tps))
	}
	if inTok > 0 || outTok > 0 {
		parts = append(parts, fmt.Sprintf("↑%s ↓%s", formatCompactTokens(inTok), formatCompactTokens(outTok)))
	}
	if cacheRead > 0 {
		denom := inTok + cacheRead
		if denom > 0 {
			parts = append(parts, fmt.Sprintf("cache %d%%", (cacheRead*100)/denom))
		}
	} else if cacheWrite > 0 {
		parts = append(parts, fmt.Sprintf("cache +%s", formatCompactTokens(cacheWrite)))
	}
	if len(parts) == 0 {
		return
	}
	fmt.Fprintf(r.errOut, "%s%s%s\n", ansiDim, strings.Join(parts, " · "), ansiReset)
}

// FormatFooter builds a single-line right-aligned status strip for the input footer:
// `~/relay  main  28k/200k ━━────── 14%  claude-sonnet · medium`
func FormatFooter(info FooterInfo, cols int) string {
	if cols < 24 {
		return ""
	}
	maxW := cols - 1

	var ctxPart string
	if info.CtxWindow > 0 && info.InTokens > 0 {
		pct := (info.InTokens * 100) / info.CtxWindow
		if pct > 100 {
			pct = 100
		}
		bar := formatContextBar(pct, 8)
		pctColor := ansiGreen
		if pct >= 90 {
			pctColor = ansiRed
		} else if pct >= 70 {
			pctColor = ansiYellow
		}
		ctxPart = fmt.Sprintf("%s%s/%s%s %s %s%d%%%s",
			ansiDim, formatCompactTokens(info.InTokens), formatCompactTokens(info.CtxWindow), ansiReset,
			bar, pctColor, pct, ansiReset)
	}

	var modelPart string
	if info.Model != "" {
		modelPart = ansiMagenta + info.Model + ansiReset
		if info.Thinking != "" && info.Thinking != "off" {
			modelPart += " " + ansiDim + info.Thinking + ansiReset
		}
	}

	dirPart := ""
	if info.WorkDir != "" {
		dirPart = ansiDim + info.WorkDir + ansiReset
	}
	branchPart := ""
	if info.GitBranch != "" {
		branchPart = ansiDim + info.GitBranch + ansiReset
	}

	joinNonEmpty := func(xs ...string) string {
		var out []string
		for _, x := range xs {
			if x != "" {
				out = append(out, x)
			}
		}
		return strings.Join(out, "  ")
	}

	// Progressive graceful degradation for narrow terminals so the footer never wraps.
	candidates := []string{
		joinNonEmpty(dirPart, branchPart, ctxPart, modelPart),
		joinNonEmpty(branchPart, ctxPart, modelPart),
		joinNonEmpty(ctxPart, modelPart),
		modelPart,
	}
	for _, cand := range candidates {
		if cand != "" && visibleStringWidth(cand) <= maxW {
			return cand
		}
	}
	return ""
}

func formatContextBar(pct, width int) string {
	filled := (pct * width) / 100
	if pct > 0 && filled == 0 {
		filled = 1
	}
	if filled > width {
		filled = width
	}
	fillColor := ansiGreen
	if pct >= 90 {
		fillColor = ansiRed
	} else if pct >= 70 {
		fillColor = ansiYellow
	}
	var b strings.Builder
	if filled > 0 {
		b.WriteString(fillColor)
		b.WriteString(strings.Repeat("━", filled))
		b.WriteString(ansiReset)
	}
	if width-filled > 0 {
		b.WriteString(ansiDim)
		b.WriteString(strings.Repeat("─", width-filled))
		b.WriteString(ansiReset)
	}
	return b.String()
}

func wrapCols(s string, maxCols int) []string {
	if s == "" {
		return nil
	}
	var out []string
	for s != "" {
		if visibleStringWidth(s) <= maxCols {
			out = append(out, s)
			break
		}
		head, tail := splitWrapOnce(s, maxCols)
		if head == "" {
			break
		}
		out = append(out, head)
		s = tail
	}
	return out
}

func splitWrapOnce(s string, maxCols int) (string, string) {
	if maxCols <= 2 {
		return s, ""
	}
	w := 0
	lastSpace := -1
	for i := 0; i < len(s); {
		rn, size := utf8.DecodeRuneInString(s[i:])
		rw := runeDisplayWidth(rn)
		if rn == ' ' {
			lastSpace = i
		}
		if w+rw > maxCols {
			if lastSpace > 0 {
				return strings.TrimRight(s[:lastSpace], " "), strings.TrimLeft(s[lastSpace+1:], " ")
			}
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
