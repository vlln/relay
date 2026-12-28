package chat

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"relay/ext/store"
	"relay/internal/trace"
)

const (
	ansiUserBg       = "\x1b[48;5;236m"
	ansiPromptAccent = "\x1b[48;5;236;38;5;111m"
	ansiSteerAccent  = "\x1b[48;5;236;38;5;214m"
	ansiForkAccent   = "\x1b[48;5;236;38;5;214m"
	ansiHeadGreen    = "\x1b[1;32m"
)

// StatusInfo holds structured session metadata for the borderless /status view.
type StatusInfo struct {
	SessionID   string
	Branch      string
	Leaf        string
	WillFork    bool
	Model       string
	Thinking    string
	ProfileFP   string
	CompactAt   int
	KeepSteps   int
	InTokens    int
	OutTokens   int
	CacheRead   int
	CacheWrite  int
}

func shortID6(id string) string {
	if id == "" {
		return "root"
	}
	if len(id) > 6 {
		return id[:6]
	}
	return id
}

func shortID12(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// printNotice renders a single-line minimalist status/feedback line in color TTY,
// replacing raw `[tag] key=val` debug brackets.
func printNotice(out io.Writer, icon, color, label, detail string) {
	if detail != "" {
		fmt.Fprintf(out, "%s%s%s %s%s%s  %s\n", color, icon, ansiReset, ansiDim, label, ansiReset, detail)
		return
	}
	fmt.Fprintf(out, "%s%s%s %s\n", color, icon, ansiReset, label)
}

func printHelpTTY(out io.Writer, cols int) {
	if cols < 24 {
		cols = 80
	}
	rows := [][2]string{
		{"/help", "show commands"},
		{"/status", "session, head, model, usage"},
		{"/model [proto/]model", "show or switch model (forks session)"},
		{"/thinking [level]", "set thinking (off · low · medium · high)"},
		{"/compact [focus]", "compact context with optional focus"},
		{"/new", "start a fresh session"},
		{"/resume [#|name]", "list or switch saved sessions"},
		{"/tree", "show full branch tree and HEAD"},
		{"/checkout <id|root>", "move HEAD without copying history"},
		{"/verbose", "toggle full raw tool output"},
		{"/skill:<name> [msg]", "invoke a skill explicitly"},
		{"/quit, /exit", "exit relay chat"},
	}
	const keyW = 22
	descMax := cols - keyW - 3
	if descMax < 16 {
		descMax = 16
	}
	for _, r := range rows {
		cmd := fmt.Sprintf("%-*s", keyW, r[0])
		desc := clipCols(r[1], descMax)
		fmt.Fprintf(out, "  %s%s%s %s%s%s\n", ansiCyan, cmd, ansiReset, ansiDim, desc, ansiReset)
	}
}

func printStatusTTY(out io.Writer, info StatusInfo, cols int) {
	if cols < 24 {
		cols = 80
	}
	headVal := fmt.Sprintf("%s %s@%s %s", info.Branch, ansiDim, ansiReset, shortID6(info.Leaf))
	if info.WillFork {
		headVal += fmt.Sprintf("  %s(next msg forks)%s", ansiYellow, ansiReset)
	}
	modelVal := info.Model
	if info.Thinking != "" && info.Thinking != "off" {
		modelVal += fmt.Sprintf("  %s[%s]%s", ansiDim, info.Thinking, ansiReset)
	}
	compactVal := fmt.Sprintf("off %s(keep %d steps)%s", ansiDim, info.KeepSteps, ansiReset)
	if info.CompactAt > 0 {
		compactVal = fmt.Sprintf("at %s %s(keep %d steps)%s", formatCompactTokens(info.CompactAt), ansiDim, info.KeepSteps, ansiReset)
	}

	type kv struct {
		k, v string
	}
	rows := []kv{
		{"session", info.SessionID},
		{"head", headVal},
	}
	if modelVal != "" {
		rows = append(rows, kv{"model", modelVal})
	}
	if info.ProfileFP != "" {
		rows = append(rows, kv{"profile", shortID12(info.ProfileFP)})
	}
	rows = append(rows, kv{"compact", compactVal})
	if info.InTokens > 0 || info.OutTokens > 0 || info.CacheRead > 0 || info.CacheWrite > 0 {
		usage := fmt.Sprintf("↑%s ↓%s", formatCompactTokens(info.InTokens), formatCompactTokens(info.OutTokens))
		if info.CacheRead > 0 {
			denom := info.InTokens + info.CacheRead
			if denom > 0 {
				usage += fmt.Sprintf("  %scache %d%%%s", ansiDim, (info.CacheRead*100)/denom, ansiReset)
			}
		} else if info.CacheWrite > 0 {
			usage += fmt.Sprintf("  %scache +%s%s", ansiDim, formatCompactTokens(info.CacheWrite), ansiReset)
		}
		rows = append(rows, kv{"usage", usage})
	}
	for _, r := range rows {
		fmt.Fprintf(out, "  %s%-8s%s  %s\n", ansiDim, r.k, ansiReset, r.v)
	}
}

func printSessionsTTY(out io.Writer, currentSessionDir string, cols int) {
	if cols < 24 {
		cols = 80
	}
	root := filepath.Dir(currentSessionDir)
	items := loadSessionItems(root, currentSessionDir, 20)
	if len(items) == 0 {
		printNotice(out, "·", ansiDim, "sessions", "none")
		return
	}
	now := time.Now()
	maxCols := cols - 1
	for i, it := range items {
		meta := formatSessionMeta(it, now)
		preview := ""
		used := 8 + 22 + 2 + visibleStringWidth(meta)
		if it.Preview != "" && maxCols-used-2 >= 8 {
			preview = "  " + clipCols(it.Preview, maxCols-used-2)
		}
		name := clipCols(it.Name, 22)
		pad := strings.Repeat(" ", max(0, 22-visibleStringWidth(name)))
		if it.Current {
			fmt.Fprintf(out, "  %s●%s %s%2d%s  %s%s%s%s  %s%s%s%s\n",
				ansiGreen, ansiReset, ansiDim, i+1, ansiReset,
				ansiBold, name, ansiReset, pad, ansiDim, meta, ansiReset, preview)
		} else {
			fmt.Fprintf(out, "    %s%2d%s  %s%s  %s%s%s%s\n",
				ansiDim, i+1, ansiReset, name, pad, ansiDim, meta, ansiReset, preview)
		}
	}
	fmt.Fprintf(out, "  %s/resume <#|name> to switch%s\n", ansiDim, ansiReset)
}

// FormatFullTreeTTY renders the complete session tree across all branches for color TTY.
// Unlike session.FormatTree (which only walks PathToRoot(HEAD) and hides future nodes
// after a backward /checkout), this preserves every branch and shows entries ahead of
// HEAD in dim `┆`, ancestors in `│`, and HEAD with bright green `●`.
func FormatFullTreeTTY(sessionDir string, cols int) string {
	if cols < 28 {
		cols = 80
	}
	l, err := store.Open(sessionDir)
	if err != nil {
		return fmt.Sprintf("%s✗%s %stree%s  %v\n", ansiRed, ansiReset, ansiDim, ansiReset, err)
	}
	defer l.Close()

	hdr := l.Header()
	activeBranch := l.ActiveBranch()
	activeLeaf := l.ActiveLeafID()
	branchEntries := l.BranchEntries()
	activePath := l.PathToRoot(activeLeaf)
	ancestorSet := make(map[string]bool, len(activePath))
	for _, e := range activePath {
		ancestorSet[e.ID] = true
	}

	var b strings.Builder
	// Quiet header strip
	headTag := fmt.Sprintf("%s@%s", activeBranch, shortID6(activeLeaf))
	if hdr.HEAD.RecordID != nil {
		fmt.Fprintf(&b, "%s●%s %s%s%s %s·%s %s%s%s %s(next msg forks)%s\n",
			ansiGreen, ansiReset, ansiDim, hdr.ID, ansiReset, ansiDim, ansiReset,
			ansiYellow, headTag, ansiReset, ansiDim, ansiReset)
	} else {
		fmt.Fprintf(&b, "%s●%s %s%s%s %s·%s %s%s%s\n",
			ansiGreen, ansiReset, ansiDim, hdr.ID, ansiReset, ansiDim, ansiReset,
			ansiCyan, headTag, ansiReset)
	}

	// Build parent -> child branches map keyed by (parentBranch, parentRecordID).
	type forkKey struct {
		branch string
		recID  string
	}
	childrenByFork := make(map[forkKey][]string)
	var rootBranches []string
	for name, meta := range hdr.Branches {
		if meta.ParentBranch == nil {
			rootBranches = append(rootBranches, name)
		} else {
			rec := ""
			if meta.ParentRecordID != nil {
				rec = *meta.ParentRecordID
			}
			k := forkKey{branch: *meta.ParentBranch, recID: rec}
			childrenByFork[k] = append(childrenByFork[k], name)
		}
	}
	sortBranchNames := func(xs []string) {
		sort.Slice(xs, func(i, j int) bool {
			if xs[i] == "main" {
				return true
			}
			if xs[j] == "main" {
				return false
			}
			return xs[i] < xs[j]
		})
	}
	sortBranchNames(rootBranches)
	for k := range childrenByFork {
		sortBranchNames(childrenByFork[k])
	}

	if activeLeaf == "" {
		fmt.Fprintf(&b, "  %s●%s %sroot%s  %sHEAD%s\n", ansiHeadGreen, ansiReset, ansiDim, ansiReset, ansiHeadGreen, ansiReset)
	}

	formatForkBranch := func(name string) string {
		if name == activeBranch {
			return ansiGreen + "● " + ansiCyan + name + ansiReset
		}
		return ansiDim + name + ansiReset
	}
	var renderBranch func(branch, prefix string, showHeader bool)
	renderBranch = func(branch, prefix string, showHeader bool) {
		ents := branchEntries[branch]
		// Render branch header only for root branches when multiple branches exist.
		// Forked child branches already display their name on the parent's ├─ / └─ line.
		if showHeader && len(hdr.Branches) > 1 {
			mark := " "
			nameStyle := ansiDim
			if branch == activeBranch {
				mark = ansiGreen + "●" + ansiReset
				nameStyle = ansiCyan
			}
			fmt.Fprintf(&b, "%s%s %s%s%s\n", prefix, mark, nameStyle, branch, ansiReset)
		}
		// Render any branches forked at root of this branch (recID == "").
		for _, child := range childrenByFork[forkKey{branch: branch, recID: ""}] {
			fmt.Fprintf(&b, "%s  %s├─%s %s\n", prefix, ansiDim, ansiReset, formatForkBranch(child))
			renderBranch(child, prefix+"  │ ", false)
		}

		// For very long linear histories, fold distant middle ancestors while always
		// keeping HEAD, entries after HEAD, fork points, and the first/last entries.
		visible := selectTreeIndices(ents, activeLeaf, func(id string) bool {
			return len(childrenByFork[forkKey{branch: branch, recID: id}]) > 0
		})

		prevIdx := -1
		for _, idx := range visible {
			if prevIdx >= 0 && idx > prevIdx+1 {
				skipped := idx - prevIdx - 1
				fmt.Fprintf(&b, "%s  %s⋮  … %d earlier entries%s\n", prefix, ansiDim, skipped, ansiReset)
			}
			prevIdx = idx
			e := ents[idx]
			isHead := e.ID == activeLeaf
			isAnc := ancestorSet[e.ID]
			sid := shortID6(e.ID)
			glyph, preview := treeEntrySummary(e)

			// Compute remaining column width so no line ever wraps in the terminal.
			// Format: "<prefix>  <rail> <sid6> [HEAD ]<glyph> <preview>"
			prefixW := visibleStringWidth(prefix)
			headBadge := ""
			headBadgeW := 0
			if isHead {
				headBadge = ansiHeadGreen + "HEAD" + ansiReset + "  "
				headBadgeW = 6
			}
			// 2 (indent) + 1 (rail) + 1 (sp) + 6 (id) + 2 (sp) + headBadgeW + 1 (glyph) + 1 (sp)
			usedW := prefixW + 14 + headBadgeW
			avail := cols - 1 - usedW
			if avail < 10 {
				avail = 10
			}
			preview = clipCols(preview, avail)

			switch {
			case isHead:
				fmt.Fprintf(&b, "%s  %s●%s %s%s%s  %s%s%s%s %s\n",
					prefix, ansiHeadGreen, ansiReset,
					ansiBold, sid, ansiReset,
					headBadge,
					ansiCyan, glyph, ansiReset,
					preview)
			case isAnc:
				glyphColor := ansiDim
				if e.Source == trace.SourceUser {
					glyphColor = ansiCyan
				}
				fmt.Fprintf(&b, "%s  %s│%s %s%s%s  %s%s%s %s\n",
					prefix, ansiDim, ansiReset,
					ansiDim, sid, ansiReset,
					glyphColor, glyph, ansiReset,
					preview)
			default: // future entry after HEAD or on non-active branch
				fmt.Fprintf(&b, "%s  %s┆ %s  %s %s%s\n",
					prefix, ansiDim, sid, glyph, preview, ansiReset)
			}

			kids := childrenByFork[forkKey{branch: branch, recID: e.ID}]
			for ki, child := range kids {
				connector := "├─"
				childPref := prefix + "  │ "
				if ki == len(kids)-1 && idx == len(ents)-1 {
					connector = "└─"
					childPref = prefix + "    "
				}
				fmt.Fprintf(&b, "%s  %s%s%s %s\n", prefix, ansiDim, connector, ansiReset, formatForkBranch(child))
				renderBranch(child, childPref, false)
			}
		}
	}

	for _, br := range rootBranches {
		renderBranch(br, "", true)
	}
	return b.String()
}

func selectTreeIndices(ents []store.Entry, activeLeaf string, isForkPoint func(string) bool) []int {
	const maxFull = 28
	n := len(ents)
	if n <= maxFull {
		out := make([]int, n)
		for i := range ents {
			out[i] = i
		}
		return out
	}
	keep := make([]bool, n)
	// Always keep first 2 and last 14 entries.
	for i := 0; i < 2 && i < n; i++ {
		keep[i] = true
	}
	for i := n - 14; i < n; i++ {
		if i >= 0 {
			keep[i] = true
		}
	}
	// Always keep HEAD, 4 entries before HEAD, all entries after HEAD (up to 16), and fork points.
	headIdx := -1
	for i, e := range ents {
		if e.ID == activeLeaf {
			headIdx = i
		}
		if isForkPoint != nil && isForkPoint(e.ID) {
			keep[i] = true
		}
	}
	if headIdx >= 0 {
		for i := headIdx - 4; i <= headIdx+16 && i < n; i++ {
			if i >= 0 {
				keep[i] = true
			}
		}
	}
	var out []int
	for i, ok := range keep {
		if ok {
			out = append(out, i)
		}
	}
	return out
}

func treeEntrySummary(e store.Entry) (glyph, preview string) {
	if e.Type == trace.TypeCompaction {
		return "≈", strings.ReplaceAll(strings.TrimSpace(e.Summary), "\n", " ")
	}
	for _, blk := range e.Content {
		if blk.Type == trace.BlockText && strings.TrimSpace(blk.Text) != "" {
			preview = strings.ReplaceAll(strings.TrimSpace(blk.Text), "\n", " ")
			break
		}
		if blk.Type == trace.BlockToolUse {
			return "▸", blk.Name
		}
	}
	switch e.Source {
	case trace.SourceUser:
		return "›", preview
	case trace.SourceTool:
		if preview == "" {
			preview = "(result)"
		}
		return "↳", preview
	default:
		return "·", preview
	}
}

// pauseGate buffers TTYRenderer output while the user is composing a mid-turn steer
// message, preventing terminal cursor collision without interrupting the backend stream.
type pauseGate struct {
	mu          sync.Mutex
	paused      bool
	out         io.Writer
	errOut      io.Writer
	buf         []gatedChunk
	lastMidLine bool // true if last out write did not end with '\n'
}

type gatedChunk struct {
	isErr bool
	data  []byte
}

type gatedWriter struct {
	gate  *pauseGate
	isErr bool
}

func newPauseGate(out, errOut io.Writer) *pauseGate {
	return &pauseGate{out: out, errOut: errOut}
}

func (g *pauseGate) outWriter() io.Writer { return &gatedWriter{gate: g, isErr: false} }
func (g *pauseGate) errWriter() io.Writer { return &gatedWriter{gate: g, isErr: true} }

func (w *gatedWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.gate.mu.Lock()
	defer w.gate.mu.Unlock()
	if w.gate.paused {
		cp := make([]byte, len(p))
		copy(cp, p)
		w.gate.buf = append(w.gate.buf, gatedChunk{isErr: w.isErr, data: cp})
		return len(p), nil
	}
	if !w.isErr {
		w.gate.lastMidLine = p[len(p)-1] != '\n'
		return w.gate.out.Write(p)
	}
	return w.gate.errOut.Write(p)
}

func (g *pauseGate) Pause() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.paused {
		return false
	}
	g.paused = true
	wasMid := g.lastMidLine
	g.lastMidLine = false
	return wasMid
}

func (g *pauseGate) IsPaused() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.paused
}

func (g *pauseGate) ResumeAndFlush() {
	g.mu.Lock()
	if !g.paused {
		g.mu.Unlock()
		return
	}
	g.paused = false
	pending := g.buf
	g.buf = nil
	out, errOut := g.out, g.errOut
	for _, c := range pending {
		if c.isErr {
			_, _ = errOut.Write(c.data)
		} else {
			if len(c.data) > 0 {
				g.lastMidLine = c.data[len(c.data)-1] != '\n'
			}
			_, _ = out.Write(c.data)
		}
	}
	g.mu.Unlock()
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

func printBannerTTY(out io.Writer, info BannerInfo, cols int) {
	if cols < 24 {
		cols = 80
	}
	var badges []string
	if info.ResumedCount > 0 && info.SessionID != "" {
		badges = append(badges, fmt.Sprintf("resumed %s (%d entries)", shortID12(info.SessionID), info.ResumedCount))
	}
	if info.Daemon {
		badges = append(badges, "daemon")
	}
	if info.ApproveMode != "" && info.ApproveMode != "auto" {
		badges = append(badges, "approve: "+info.ApproveMode)
	}
	badgeText := strings.Join(badges, " · ")

	if cols >= 32 {
		fmt.Fprintf(out, "%s▄ ▄%s  %s%s█▀█ ██▀ █   ▄▀▄ █▄█%s\n", ansiRed, ansiReset, ansiBold, ansiBrightWhite, ansiReset)
		if badgeText != "" {
			avail := cols - 1 - 27
			if avail >= 12 {
				fmt.Fprintf(out, "%s▀▀▀%s  %s%s█▀▄ █▄▄ █▄▄ █▀█  █ %s  %s%s%s\n", ansiDim, ansiReset, ansiBold, ansiBrightWhite, ansiReset, ansiDim, clipCols(badgeText, avail), ansiReset)
			} else {
				fmt.Fprintf(out, "%s▀▀▀%s  %s%s█▀▄ █▄▄ █▄▄ █▀█  █ %s\n", ansiDim, ansiReset, ansiBold, ansiBrightWhite, ansiReset)
				fmt.Fprintf(out, "  %s%s%s\n", ansiDim, clipCols(badgeText, cols-3), ansiReset)
			}
		} else {
			fmt.Fprintf(out, "%s▀▀▀%s  %s%s█▀▄ █▄▄ █▄▄ █▀█  █ %s\n", ansiDim, ansiReset, ansiBold, ansiBrightWhite, ansiReset)
		}
	} else {
		var head strings.Builder
		fmt.Fprintf(&head, "%s%srelay%s", ansiBold, ansiBrightWhite, ansiReset)
		if badgeText != "" {
			fmt.Fprintf(&head, " %s· %s%s", ansiDim, badgeText, ansiReset)
		}
		fmt.Fprintln(out, head.String())
	}

	type row struct {
		key   string
		items []string
	}
	rows := []row{
		{"context", info.ContextFiles},
		{"skills", info.Skills},
		{"tools", info.Tools},
		{"mcp", info.MCPServers},
	}
	valMax := cols - 1 - 12
	if valMax < 16 {
		valMax = 16
	}
	for _, r := range rows {
		if len(r.items) == 0 {
			continue
		}
		fmt.Fprintf(out, "  %s%-8s%s  %s\n", ansiDim, r.key, ansiReset, formatBannerList(r.items, valMax))
	}
	fmt.Fprintln(out)
}

func formatBannerList(items []string, maxCols int) string {
	full := strings.Join(items, ", ")
	if visibleStringWidth(full) <= maxCols {
		return full
	}
	var kept []string
	for i, item := range items {
		rem := len(items) - i - 1
		cand := append(kept, item)
		s := strings.Join(cand, ", ")
		if rem > 0 {
			s += fmt.Sprintf(", +%d more", rem)
		}
		if visibleStringWidth(s) <= maxCols {
			kept = cand
			continue
		}
		break
	}
	if len(kept) == 0 {
		if len(items) == 1 {
			return clipCols(items[0], maxCols)
		}
		suffix := fmt.Sprintf(", +%d more", len(items)-1)
		avail := maxCols - visibleStringWidth(suffix)
		if avail <= 4 {
			return clipCols(full, maxCols)
		}
		return clipCols(items[0], avail) + suffix
	}
	if rem := len(items) - len(kept); rem > 0 {
		return strings.Join(kept, ", ") + fmt.Sprintf(", +%d more", rem)
	}
	return strings.Join(kept, ", ")
}

func formatDisplayPath(path, workDirAbs string) string {
	clean := filepath.Clean(path)
	if workDirAbs != "" {
		if rel, err := filepath.Rel(workDirAbs, clean); err == nil && rel != "" && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return rel
		}
	}
	return shortenHomePath(clean)
}
