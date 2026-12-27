package chat

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"relay/ext/compiler"
	"relay/ext/session"
	"relay/ext/store"
)

// completionResult describes candidate replacements for the token range [Start, End)
// (rune indices into lineEditor.buf).
type completionResult struct {
	Start        int
	End          int
	Candidates   []string
	Labels       []string
	Descriptions []string
}

type lineCompleter func(buf []rune, pos int) completionResult

var slashCompletionCommands = []struct {
	cmd      string
	addSpace bool
	desc     string
}{
	{"/help", false, "show commands"},
	{"/status", false, "session, head, model, usage"},
	{"/model", true, "show or switch model"},
	{"/thinking", true, "set thinking level"},
	{"/compact", true, "compact context"},
	{"/new", false, "start a fresh session"},
	{"/resume", true, "list or switch sessions"},
	{"/tree", false, "show full branch tree"},
	{"/checkout", true, "move HEAD to node or root"},
	{"/verbose", false, "toggle raw tool output"},
	{"/skill:", false, "invoke a skill"},
	{"/quit", false, "exit relay chat"},
	{"/exit", false, "exit relay chat"},
}

var thinkingLevelDescs = map[string]string{
	"off":    "disable reasoning",
	"low":    "brief reasoning",
	"medium": "balanced reasoning",
	"high":   "deep reasoning",
}

// CompleteLine returns completion candidates for the token at the end of line.
func CompleteLine(workDir, line string) []string {
	rs := []rune(line)
	return newChatCompleter(workDir, nil)(rs, len(rs)).Candidates
}

// CompleteLineWithSession returns completion candidates including session-aware
// completions such as `/checkout` and `/resume`.
func CompleteLineWithSession(workDir, sessionDir, line string) []string {
	rs := []rune(line)
	return newChatCompleter(workDir, func() string { return sessionDir })(rs, len(rs)).Candidates
}

// newChatCompleter returns a zero-dependency completer for:
//   - `/` built-in commands (with descriptions)
//   - `/skill:<name>` discovered skills
//   - `/thinking <level>` thinking levels
//   - `/checkout <id|root>` session entry short IDs + previews
//   - `@<path>` workspace file/directory references
func newChatCompleter(workDir string, sessionDirFn func() string) lineCompleter {
	return func(buf []rune, pos int) completionResult {
		if pos < 0 {
			pos = 0
		}
		if pos > len(buf) {
			pos = len(buf)
		}
		// Find the whitespace-delimited token ending at pos.
		start := pos
		for start > 0 && !isWordSpace(buf[start-1]) {
			start--
		}
		token := string(buf[start:pos])
		before := strings.TrimSpace(string(buf[:start]))

		// 1. `/thinking <level>` argument completion.
		if before == "/thinking" {
			return completeThinking(start, pos, token)
		}

		// 2. `/checkout <id|root>` argument completion.
		if before == "/checkout" && sessionDirFn != nil {
			if sd := sessionDirFn(); sd != "" {
				return completeCheckout(start, pos, token, sd)
			}
		}

		// 2b. `/resume <#|name>` argument completion.
		if before == "/resume" && sessionDirFn != nil {
			if sd := sessionDirFn(); sd != "" {
				return completeResume(start, pos, token, sd)
			}
		}

		// 3. First-token `/` and `/skill:` completion.
		if before == "" && strings.HasPrefix(token, "/") && !strings.HasPrefix(token, "//") {
			if strings.HasPrefix(token, "/skill:") {
				return completeSkills(start, pos, token, workDir)
			}
			return completeSlashCommands(start, pos, token)
		}

		// 4. Anywhere `@<path>` workspace file completion.
		if strings.HasPrefix(token, "@") {
			return completeAtPath(start, pos, token, workDir)
		}

		return completionResult{}
	}
}

func completeSlashCommands(start, end int, token string) completionResult {
	var cands, labels, descs []string
	for _, entry := range slashCompletionCommands {
		if strings.HasPrefix(entry.cmd, token) {
			rep := entry.cmd
			if entry.addSpace {
				rep += " "
			}
			cands = append(cands, rep)
			labels = append(labels, entry.cmd)
			descs = append(descs, entry.desc)
		}
	}
	return completionResult{Start: start, End: end, Candidates: cands, Labels: labels, Descriptions: descs}
}

func completeThinking(start, end int, token string) completionResult {
	var cands, labels, descs []string
	for _, item := range session.ThinkingLevels {
		if strings.HasPrefix(item, token) {
			cands = append(cands, item+" ")
			labels = append(labels, item)
			descs = append(descs, thinkingLevelDescs[item])
		}
	}
	return completionResult{Start: start, End: end, Candidates: cands, Labels: labels, Descriptions: descs}
}

func completeCheckout(start, end int, token, sessionDir string) completionResult {
	l, err := store.Open(sessionDir)
	if err != nil {
		return completionResult{}
	}
	defer l.Close()

	var cands, labels, descs []string
	if strings.HasPrefix("root", token) {
		cands = append(cands, "root ")
		labels = append(labels, "root")
		descs = append(descs, "reset HEAD to session root")
	}
	// Collect entries across all branches (newest first on active branch first).
	activeBranch := l.ActiveBranch()
	byBranch := l.BranchEntries()
	branchOrder := []string{activeBranch}
	for br := range byBranch {
		if br != activeBranch {
			branchOrder = append(branchOrder, br)
		}
	}
	seen := make(map[string]bool)
	for _, br := range branchOrder {
		ents := byBranch[br]
		for i := len(ents) - 1; i >= 0; i-- {
			e := ents[i]
			sid := shortID6(e.ID)
			if seen[sid] || !strings.HasPrefix(sid, token) {
				continue
			}
			seen[sid] = true
			glyph, prev := treeEntrySummary(e)
			cands = append(cands, sid+" ")
			labels = append(labels, sid)
			descs = append(descs, glyph+" "+prev)
			if len(cands) >= 20 {
				return completionResult{Start: start, End: end, Candidates: cands, Labels: labels, Descriptions: descs}
			}
		}
	}
	return completionResult{Start: start, End: end, Candidates: cands, Labels: labels, Descriptions: descs}
}

func completeResume(start, end int, token, sessionDir string) completionResult {
	root := filepath.Dir(sessionDir)
	items := filterSessionItems(loadSessionItems(root, sessionDir, 20), token)
	if len(items) == 0 {
		return completionResult{}
	}
	now := time.Now()
	var cands, labels, descs []string
	for _, it := range items {
		desc := formatSessionMeta(it, now)
		if it.Current {
			desc += " · current"
		}
		if it.Preview != "" {
			desc += "  " + it.Preview
		}
		cands = append(cands, it.Name)
		labels = append(labels, it.Name)
		descs = append(descs, desc)
	}
	return completionResult{Start: start, End: end, Candidates: cands, Labels: labels, Descriptions: descs}
}

func completeSkills(start, end int, token, workDir string) completionResult {
	prefix := strings.TrimPrefix(token, "/skill:")
	skills := compiler.ListAvailableSkills(workDir, "")
	var cands, labels, descs []string
	for _, sk := range skills {
		if strings.HasPrefix(sk.Name, prefix) {
			cands = append(cands, "/skill:"+sk.Name+" ")
			labels = append(labels, sk.Name)
			descs = append(descs, strings.TrimSpace(sk.Description))
		}
	}
	return completionResult{Start: start, End: end, Candidates: cands, Labels: labels, Descriptions: descs}
}

func completeAtPath(start, end int, token, workDir string) completionResult {
	raw := strings.TrimPrefix(token, "@")
	wd := strings.TrimSpace(workDir)
	if wd == "" {
		wd = "."
	}
	slashIdx := strings.LastIndex(raw, "/")
	dirPrefix := ""
	namePrefix := raw
	if slashIdx >= 0 {
		dirPrefix = raw[:slashIdx+1]
		namePrefix = raw[slashIdx+1:]
	}
	searchDir := wd
	if dirPrefix != "" {
		if filepath.IsAbs(dirPrefix) {
			searchDir = dirPrefix
		} else {
			searchDir = filepath.Join(wd, filepath.FromSlash(dirPrefix))
		}
	}
	entries, err := os.ReadDir(searchDir)
	if err != nil {
		return completionResult{}
	}
	showHidden := strings.HasPrefix(namePrefix, ".")
	type item struct {
		cand  string
		label string
		desc  string
	}
	var matches []item
	for _, ent := range entries {
		name := ent.Name()
		if !showHidden && strings.HasPrefix(name, ".") {
			continue
		}
		if name == "node_modules" || name == ".git" {
			continue
		}
		if !strings.HasPrefix(name, namePrefix) {
			continue
		}
		isDir := ent.IsDir()
		if ent.Type()&os.ModeSymlink != 0 {
			if fi, serr := os.Stat(filepath.Join(searchDir, name)); serr == nil && fi.IsDir() {
				isDir = true
			}
		}
		rel := dirPrefix + name
		if isDir {
			matches = append(matches, item{cand: "@" + rel + "/", label: name + "/", desc: "dir"})
		} else {
			matches = append(matches, item{cand: "@" + rel + " ", label: name, desc: "file"})
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].label < matches[j].label })
	if len(matches) > 40 {
		matches = matches[:40]
	}
	cands := make([]string, len(matches))
	labels := make([]string, len(matches))
	descs := make([]string, len(matches))
	for i, m := range matches {
		cands[i] = m.cand
		labels[i] = m.label
		descs[i] = m.desc
	}
	return completionResult{Start: start, End: end, Candidates: cands, Labels: labels, Descriptions: descs}
}

func commonPrefix(ss []string) string {
	if len(ss) == 0 {
		return ""
	}
	p := ss[0]
	for _, s := range ss[1:] {
		i := 0
		for i < len(p) && i < len(s) && p[i] == s[i] {
			i++
		}
		p = p[:i]
		if p == "" {
			return ""
		}
	}
	return p
}

// formatCompletionMenu renders a borderless vertical completion dropdown (at most
// 5 visible rows + 1 overflow hint line) with cyan ▸ highlight and dim descriptions.
func formatCompletionMenu(labels, descs []string, activeIdx, maxCols int) []string {
	if len(labels) == 0 || maxCols < 20 {
		return nil
	}
	const maxRows = 5
	start := 0
	if activeIdx >= maxRows {
		start = activeIdx - maxRows + 1
	}
	end := start + maxRows
	if end > len(labels) {
		end = len(labels)
	}
	// Compute aligned label column width within the visible window.
	labelW := 10
	for i := start; i < end; i++ {
		if w := visibleStringWidth(labels[i]); w > labelW {
			labelW = w
		}
	}
	if labelW > maxCols/2 {
		labelW = maxCols / 2
	}

	lines := make([]string, 0, (end-start)+1)
	for i := start; i < end; i++ {
		lbl := clipCols(labels[i], labelW)
		pad := labelW - visibleStringWidth(lbl)
		if pad < 0 {
			pad = 0
		}
		desc := ""
		if i < len(descs) && descs[i] != "" {
			avail := maxCols - 4 - labelW - 2
			if avail >= 8 {
				desc = "  " + clipCols(descs[i], avail)
			}
		}
		if i == activeIdx {
			lines = append(lines, fmt.Sprintf(" %s▸ %s%s%s%s%s%s",
				ansiCyan, lbl, strings.Repeat(" ", pad), ansiReset, ansiDim, desc, ansiReset))
		} else {
			lines = append(lines, fmt.Sprintf("   %s%s%s%s%s",
				ansiDim, lbl, strings.Repeat(" ", pad), desc, ansiReset))
		}
	}
	if len(labels) > maxRows {
		var parts []string
		if start > 0 {
			parts = append(parts, fmt.Sprintf("↑%d", start))
		}
		if rem := len(labels) - end; rem > 0 {
			parts = append(parts, fmt.Sprintf("↓%d", rem))
		}
		hint := fmt.Sprintf("   %s… %s  (Tab/↑/↓ · Enter · Esc)%s", ansiDim, strings.Join(parts, " "), ansiReset)
		if visibleStringWidth(hint) <= maxCols {
			lines = append(lines, hint)
		}
	}
	return lines
}
