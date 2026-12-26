package chat

import (
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"relay/ext/compiler"
	"relay/ext/provider"
	"relay/ext/session"
	"relay/ext/store"
	"relay/internal/trace"
)

func printHelp(out io.Writer, color bool) {
	rows := [][2]string{
		{"/help", "show this command list"},
		{"/status", "show session, leaf, profile, compaction settings"},
		{"/model [proto/]model", "show or switch model on a forked session"},
		{"/thinking [level]", "show or set thinking level (off|low|medium|high)"},
		{"/compact [summary]", "append a manual summary snapshot"},
		{"/new", "start a new session with current profile (resets context)"},
		{"/clear", "clear screen and start a fresh session (resets context)"},
		{"/sessions, /resume", "list sessions (/resume <#|name> switches session)"},
		{"/tree", "show branches and recent entries with HEAD"},
		{"/checkout <id|root>", "move HEAD without copying history"},
		{"/fork [prof sess]", "fork current position (optional profile+session dirs)"},
		{"/skill:<name> [msg]", "explicitly invoke a skill (.agents/skills or .relay/skills)"},
		{"/abort", "abort the currently running turn"},
		{"/quit, /exit", "exit relay chat"},
	}
	fmt.Fprintln(out, styleANSI(color, "1", "[chat] commands:"))
	for _, r := range rows {
		cmd := fmt.Sprintf("%-22s", r[0])
		fmt.Fprintf(out, "  %s %s\n", styleANSI(color, "1", cmd), styleANSI(color, "2", r[1]))
	}
}

func (s *chatSession) handleReadOnlySlash(line string) (bool, error) {
	switch line {
	case "/help":
		printHelp(s.cfg.Out, useANSIColor(s.isTTY))
	case "/sessions", "/resume":
		printSessions(s.cfg.Out, s.cfg.SessionDir)
	case "/status":
		sid, leaf := s.getProc().Status()
		s.turnMu.Lock()
		tIn, tOut, tCR, tCW := s.totalIn, s.totalOut, s.totalCacheRead, s.totalCacheWrite
		s.turnMu.Unlock()
		if tIn > 0 || tOut > 0 || tCR > 0 || tCW > 0 {
			fmt.Fprintf(s.cfg.Out, "[status] session=%s leaf=%s profile=%s compact_at=%d keep_steps=%d usage=(%s)\n",
				sid, leaf, s.cfg.ProfileDir, s.cfg.CompactAtInputTokens, s.keepLast,
				session.FormatUsageLine(tIn, tOut, tCR, tCW))
		} else {
			fmt.Fprintf(s.cfg.Out, "[status] session=%s leaf=%s profile=%s compact_at=%d keep_steps=%d\n",
				sid, leaf, s.cfg.ProfileDir, s.cfg.CompactAtInputTokens, s.keepLast)
		}
	case "/tree":
		printSessionTreeStyled(s.cfg.Out, s.cfg.SessionDir, useANSIColor(s.isTTY))
	default:
		return false, nil
	}
	return true, nil
}

func (s *chatSession) handleSlash(line string) (bool, error) {
	if handled, err := s.handleReadOnlySlash(line); handled {
		return true, err
	}
	if !strings.HasPrefix(line, "/") || strings.HasPrefix(line, "//") {
		return false, nil
	}
	cmd, arg, _ := strings.Cut(line, " ")
	arg = strings.TrimSpace(arg)
	switch cmd {
	case "/clear":
		if err := s.startFreshSession("clear", true); err != nil {
			fmt.Fprintf(s.cfg.ErrOut, "[clear] error: %v\n", err)
		}
	case "/model":
		if arg == "" {
			if curProf, err := store.LoadProfile(s.cfg.ProfileDir); err == nil {
				fmt.Fprintf(s.cfg.Out, "[model] current=%s/%s\n", provider.ParseTransport(curProf.RawManifest).Protocol, curProf.Manifest.Provider.Model)
			} else {
				fmt.Fprintf(s.cfg.Out, "[model] error: %v\n", err)
			}
			return true, nil
		}
		baseDir := s.cfg.WorkDir
		if baseDir == "" {
			baseDir = "."
		}
		res, err := compiler.DeriveModelProfile(s.cfg.ProfileDir, arg, filepath.Join(baseDir, ".relay", "profiles"), "")
		if err != nil {
			fmt.Fprintf(s.cfg.Out, "[model] error: %v\n", err)
			return true, nil
		}
		newSession := filepath.Join(filepath.Dir(s.cfg.SessionDir), time.Now().Format("20060102-150405.000")+"-model")
		forkRes, err := s.forkAndRestart(res.OutDir, newSession, arg)
		if err != nil {
			fmt.Fprintf(s.cfg.ErrOut, "[model] error: %v\n", err)
			return true, nil
		}
		fmt.Fprintf(s.cfg.Out, "[model] switched=%s session=%s fingerprint=%s\n", arg, forkRes.SessionID, forkRes.ProfileFingerprint)
	case "/compact":
		kept, err := session.CompactManual(s.getProc(), s.cfg.SessionDir, s.keepLast, arg)
		if err != nil {
			fmt.Fprintf(s.cfg.ErrOut, "[compact] error: %v\n", err)
			return true, nil
		}
		fmt.Fprintf(s.cfg.ErrOut, "[compact] first_kept_id=%s\n", kept)
	case "/checkout":
		if arg == "" {
			fmt.Fprintln(s.cfg.Out, "[chat] usage: /checkout <id|root>")
			return true, nil
		}
		var targetPtr *string
		if arg != "root" {
			target := arg
			if l, err := store.Open(s.cfg.SessionDir); err == nil {
				resolved, rerr := l.ResolveEntryID(arg)
				_ = l.Close()
				if rerr == nil {
					target = resolved
				} else if strings.Contains(rerr.Error(), "ambiguous") {
					fmt.Fprintf(s.cfg.ErrOut, "[checkout] error: %v\n", rerr)
					return true, nil
				}
			}
			targetPtr = &target
		}
		if err := s.getProc().Checkout(targetPtr); err != nil {
			fmt.Fprintf(s.cfg.ErrOut, "[checkout] error: %v\n", err)
		}
	case "/fork":
		fields := strings.Fields(arg)
		var profTarget, sessTarget string
		switch len(fields) {
		case 0:
			profTarget = s.cfg.ProfileDir
			sessTarget = newSessionDir(s.cfg.SessionDir, "fork")
		case 2:
			profTarget, sessTarget = fields[0], fields[1]
		default:
			fmt.Fprintln(s.cfg.Out, "[chat] usage: /fork [<profile-dir> <session-dir>]")
			return true, nil
		}
		forkRes, err := s.forkAndRestart(profTarget, sessTarget, "")
		if err != nil {
			fmt.Fprintf(s.cfg.ErrOut, "[fork] error: %v\n", err)
			return true, nil
		}
		fmt.Fprintf(s.cfg.Out, "[forked] session=%s fingerprint=%s boundary=%s\n",
			forkRes.SessionID, forkRes.ProfileFingerprint, forkRes.ForkBoundary)
	case "/new":
		if err := s.startFreshSession("new", false); err != nil {
			fmt.Fprintf(s.cfg.ErrOut, "[new] error: %v\n", err)
		}
	case "/resume":
		if arg == "" {
			printSessions(s.cfg.Out, s.cfg.SessionDir)
			return true, nil
		}
		s.resumeSession(arg)
	case "/thinking":
		if arg == "" {
			fmt.Fprintf(s.cfg.Out, "[thinking] current=%s (options: off, low, medium, high)\n", s.currentThinkingLabel())
			return true, nil
		}
		baseDir := s.cfg.WorkDir
		if baseDir == "" {
			baseDir = "."
		}
		res, norm, err := compiler.DeriveThinkingProfile(s.cfg.ProfileDir, arg, filepath.Join(baseDir, ".relay", "profiles"))
		if err != nil {
			fmt.Fprintf(s.cfg.ErrOut, "[thinking] error: %v\n", err)
			return true, nil
		}
		if norm == s.currentThinkingLabel() {
			fmt.Fprintf(s.cfg.Out, "[thinking] already %s\n", norm)
			return true, nil
		}
		newSession := newSessionDir(s.cfg.SessionDir, "thinking")
		oldThinking := s.cfg.Thinking
		s.cfg.Thinking = norm
		forkRes, err := s.forkAndRestart(res.OutDir, newSession, "")
		if err != nil {
			s.cfg.Thinking = oldThinking
			fmt.Fprintf(s.cfg.ErrOut, "[thinking] error: %v\n", err)
			return true, nil
		}
		fmt.Fprintf(s.cfg.Out, "[thinking] level=%s session=%s fingerprint=%s\n", norm, forkRes.SessionID, forkRes.ProfileFingerprint)
	default:
		fmt.Fprintf(s.cfg.ErrOut, "[chat] unknown command %q (type /help)\n", line)
	}
	return true, nil
}

func printSessionTree(out io.Writer, sessionDir string) {
	printSessionTreeStyled(out, sessionDir, false)
}

func printSessionTreeStyled(out io.Writer, sessionDir string, color bool) {
	fmt.Fprint(out, session.FormatTree(sessionDir, session.TreeOptions{Color: color}))
}

var imageMIMEByExt = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".webp": "image/webp",
	".gif":  "image/gif",
}

func omittedRefBlock(path string, size int64, reason string) trace.Block {
	return trace.Block{
		Type: trace.BlockText,
		Text: fmt.Sprintf("<file path=%q size=%d omitted=%q />", path, size, reason),
	}
}

func expandPromptRefs(line, workDir string) []trace.Block {
	blocks := []trace.Block{{Type: trace.BlockText, Text: line}}
	if workDir == "" {
		workDir = "."
	}
	seen := make(map[string]bool)
	for _, tok := range strings.Fields(line) {
		tok = strings.TrimLeft(tok, `(["'`)
		if !strings.HasPrefix(tok, "@") || len(tok) < 2 {
			continue
		}
		cand, resolved, info, ok := resolvePromptFile(workDir, strings.Trim(tok[1:], `"'`))
		if !ok {
			continue
		}
		absRes, err := filepath.Abs(resolved)
		if err != nil {
			absRes = filepath.Clean(resolved)
		}
		if seen[absRes] {
			continue
		}
		seen[absRes] = true
		mime := imageMIMEByExt[strings.ToLower(filepath.Ext(resolved))]
		maxBytes, reason := int64(64*1024), "exceeds 64KiB; use read_file"
		if mime != "" {
			maxBytes, reason = 10*1024*1024, "image exceeds 10MiB"
		}
		if info.Size() > maxBytes {
			blocks = append(blocks, omittedRefBlock(cand, info.Size(), reason))
			continue
		}
		data, err := os.ReadFile(resolved)
		if err != nil {
			continue
		}
		switch {
		case mime != "":
			blocks = append(blocks, trace.Block{Type: trace.BlockMedia, MediaType: mime, Data: base64.StdEncoding.EncodeToString(data), Label: cand})
		case !utf8.Valid(data):
			blocks = append(blocks, omittedRefBlock(cand, int64(len(data)), "binary file"))
		default:
			blocks = append(blocks, trace.Block{Type: trace.BlockText, Text: fmt.Sprintf("<file path=%q>\n%s\n</file>", cand, string(data))})
		}
	}
	return blocks
}

func resolvePromptFile(workDir, cand string) (string, string, os.FileInfo, bool) {
	for _, c := range []string{cand, strings.TrimRight(strings.TrimLeft(cand, "(["), ".,;:!?)]")} {
		if c == "" {
			continue
		}
		r := c
		if !filepath.IsAbs(r) {
			r = filepath.Join(workDir, c)
		}
		if inf, err := os.Stat(r); err == nil && !inf.IsDir() {
			return c, r, inf, true
		}
	}
	return "", "", nil, false
}

func printSessions(out io.Writer, currentSessionDir string) {
	root := filepath.Dir(currentSessionDir)
	curAbs, _ := filepath.Abs(currentSessionDir)
	items, err := compiler.ListSessions(root)
	if err != nil {
		fmt.Fprintf(out, "[sessions] none (%v)\n", err)
		return
	}
	if len(items) == 0 {
		fmt.Fprintf(out, "[sessions] none in %s\n", root)
		return
	}
	fmt.Fprintf(out, "[sessions] root=%s (switch with /resume <#|name>)\n", root)
	for i, it := range items {
		mark := " "
		if absDir, _ := filepath.Abs(it.Path); absDir == curAbs {
			mark = "*"
		}
		fmt.Fprintf(out, "  %s %s  [%d] (%s)\n", mark, it.Name, i+1, it.ModTime.Format("2006-01-02 15:04:05"))
	}
}

func (s *chatSession) currentThinkingLabel() string {
	if prof, err := store.LoadProfile(s.cfg.ProfileDir); err == nil {
		if r := prof.Manifest.Options.Reasoning; r != nil && r.Enabled {
			if r.Effort != "" {
				return r.Effort
			}
			return "on"
		}
		return "off"
	}
	if strings.TrimSpace(s.cfg.Thinking) != "" {
		return strings.ToLower(strings.TrimSpace(s.cfg.Thinking))
	}
	return "off"
}

func formatToolCallSummary(c trace.Block) string {
	if len(c.Input) == 0 {
		return c.Name
	}
	for _, key := range []string{"path", "file_path", "command", "cmd", "pattern", "query", "url", "task", "prompt"} {
		if raw, ok := c.Input[key]; ok {
			if v, ok := raw.(string); ok {
				v = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(v, "\r", " "), "\n", " "))
				if v != "" {
					return c.Name + " " + clipText(v, 60)
				}
			}
		}
	}
	return c.Name
}

func summarizeToolError(content string) string {
	rawLines := strings.Split(strings.TrimSpace(content), "\n")
	var lines []string
	for _, ln := range rawLines {
		if t := strings.TrimSpace(ln); t != "" {
			lines = append(lines, t)
		}
	}
	if len(lines) == 0 {
		return "failed"
	}
	for i := len(lines) - 1; i >= 0; i-- {
		low := strings.ToLower(lines[i])
		if strings.Contains(lines[i], "FAIL") || strings.Contains(low, "error:") || strings.Contains(low, "panic:") || strings.Contains(low, "exit status") {
			return clipText(lines[i], 140)
		}
	}
	return clipText(lines[len(lines)-1], 140)
}
