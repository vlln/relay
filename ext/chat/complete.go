package chat

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"relay/ext/compiler"
	"relay/ext/session"
)

// completionResult describes candidate replacements for the token range [Start, End)
// (rune indices into lineEditor.buf).
type completionResult struct {
	Start      int
	End        int
	Candidates []string
	// Display labels shown in the 1-line candidate strip (same length as Candidates, optional).
	Labels []string
}

type lineCompleter func(buf []rune, pos int) completionResult

var slashCompletionCommands = []struct {
	cmd        string
	addSpace   bool
}{
	{"/help", false},
	{"/status", false},
	{"/model", true},
	{"/thinking", true},
	{"/compact", true},
	{"/new", false},
	{"/resume", true},
	{"/tree", false},
	{"/checkout", true},
	{"/verbose", false},
	{"/skill:", false},
	{"/quit", false},
	{"/exit", false},
}

// CompleteLine returns completion candidates for the token at the end of line.
func CompleteLine(workDir, line string) []string {
	rs := []rune(line)
	return newChatCompleter(workDir)(rs, len(rs)).Candidates
}

// newChatCompleter returns a zero-dependency Tab completer for:
//   - `/` built-in commands
//   - `/skill:<name>` discovered skills (.agents/skills, .relay/skills)
//   - `/thinking <level>` thinking levels
//   - `@<path>` workspace file/directory references
func newChatCompleter(workDir string) lineCompleter {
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
			return completeFromList(start, pos, token, session.ThinkingLevels, true)
		}

		// 2. First-token `/` and `/skill:` completion.
		if before == "" && strings.HasPrefix(token, "/") && !strings.HasPrefix(token, "//") {
			if strings.HasPrefix(token, "/skill:") {
				return completeSkills(start, pos, token, workDir)
			}
			return completeSlashCommands(start, pos, token)
		}

		// 3. Anywhere `@<path>` workspace file completion.
		if strings.HasPrefix(token, "@") {
			return completeAtPath(start, pos, token, workDir)
		}

		return completionResult{}
	}
}

func completeSlashCommands(start, end int, token string) completionResult {
	var cands, labels []string
	for _, entry := range slashCompletionCommands {
		if strings.HasPrefix(entry.cmd, token) {
			rep := entry.cmd
			if entry.addSpace {
				rep += " "
			}
			cands = append(cands, rep)
			labels = append(labels, entry.cmd)
		}
	}
	return completionResult{Start: start, End: end, Candidates: cands, Labels: labels}
}

func completeSkills(start, end int, token, workDir string) completionResult {
	prefix := strings.TrimPrefix(token, "/skill:")
	skills := compiler.ListAvailableSkills(workDir, "")
	var cands, labels []string
	for _, sk := range skills {
		if strings.HasPrefix(sk.Name, prefix) {
			cands = append(cands, "/skill:"+sk.Name+" ")
			labels = append(labels, sk.Name)
		}
	}
	return completionResult{Start: start, End: end, Candidates: cands, Labels: labels}
}

func completeFromList(start, end int, token string, items []string, addSpace bool) completionResult {
	var cands, labels []string
	for _, item := range items {
		if strings.HasPrefix(item, token) {
			rep := item
			if addSpace {
				rep += " "
			}
			cands = append(cands, rep)
			labels = append(labels, item)
		}
	}
	return completionResult{Start: start, End: end, Candidates: cands, Labels: labels}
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
			matches = append(matches, item{cand: "@" + rel + "/", label: name + "/"})
		} else {
			matches = append(matches, item{cand: "@" + rel + " ", label: name})
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].label < matches[j].label })
	if len(matches) > 40 {
		matches = matches[:40]
	}
	cands := make([]string, len(matches))
	labels := make([]string, len(matches))
	for i, m := range matches {
		cands[i] = m.cand
		labels[i] = m.label
	}
	return completionResult{Start: start, End: end, Candidates: cands, Labels: labels}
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

// formatCompletionBar renders a single-line candidate strip that fits cleanly
// within maxCols (highlighting the active candidate when activeIdx >= 0).
func formatCompletionBar(labels []string, activeIdx, maxCols int) string {
	if len(labels) == 0 || maxCols < 16 {
		return ""
	}
	// Keep active candidate visible by sliding the window start if needed.
	start := 0
	if activeIdx > 3 {
		start = activeIdx - 2
	}
	var b strings.Builder
	used := 0
	shown := 0
	if start > 0 {
		b.WriteString(ansiDim)
		b.WriteString("‹ ")
		b.WriteString(ansiReset)
		used += 2
	}
	for i := start; i < len(labels); i++ {
		lbl := labels[i]
		sep := 0
		if shown > 0 {
			sep = 2
		}
		w := visibleStringWidth(lbl)
		// Reserve room for " +N" suffix if more items follow.
		reserve := 0
		if i < len(labels)-1 {
			reserve = 6
		}
		if used+sep+w+reserve > maxCols {
			break
		}
		if shown > 0 {
			b.WriteString("  ")
			used += 2
		}
		if i == activeIdx {
			b.WriteString(ansiCyan)
			b.WriteString(lbl)
			b.WriteString(ansiReset)
		} else {
			b.WriteString(ansiDim)
			b.WriteString(lbl)
			b.WriteString(ansiReset)
		}
		used += w
		shown++
	}
	if rem := len(labels) - (start + shown); rem > 0 {
		b.WriteString(ansiDim)
		b.WriteString(" +")
		b.WriteString(itoaSimple(rem))
		b.WriteString(ansiReset)
	}
	return b.String()
}

func itoaSimple(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}
