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
		{"/compact [focus]", "compact context with optional focus instructions"},
		{"/new", "start a new session with current profile (resets context)"},
		{"/resume [#|name]", "list sessions or switch to a saved session"},
		{"/tree", "show branches and recent entries with HEAD"},
		{"/checkout <id|root>", "move HEAD without copying history"},
		{"/verbose", "toggle full raw tool output vs. folded summary"},
		{"/skill:<name> [msg]", "explicitly invoke a skill (.agents/skills or .relay/skills)"},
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
		if s.ui != nil {
			printHelpTTY(s.cfg.Out, s.ui.cols())
		} else {
			printHelp(s.cfg.Out, useANSIColor(s.isTTY))
		}
	case "/resume":
		if s.ui != nil {
			printSessionsTTY(s.cfg.Out, s.cfg.SessionDir, s.ui.cols())
		} else {
			printSessions(s.cfg.Out, s.cfg.SessionDir)
		}
	case "/status":
		sid, leaf := s.getProc().Status()
		s.turnMu.Lock()
		tIn, tOut, tCR, tCW := s.totalIn, s.totalOut, s.totalCacheRead, s.totalCacheWrite
		s.turnMu.Unlock()
		if s.ui != nil {
			branch, willFork := "main", false
			if l, err := store.Open(s.cfg.SessionDir); err == nil {
				if b := l.ActiveBranch(); b != "" {
					branch = b
				}
				willFork = l.Header().HEAD.RecordID != nil
				_ = l.Close()
			}
			meta := session.InspectProfile(s.cfg.ProfileDir, s.cfg.ModelSpec, s.cfg.Thinking)
			printStatusTTY(s.cfg.Out, StatusInfo{
				SessionID:  sid,
				Branch:     branch,
				Leaf:       leaf,
				WillFork:   willFork,
				Model:      meta.ModelID,
				Thinking:   s.currentThinkingLabel(),
				ProfileFP:  filepath.Base(s.cfg.ProfileDir),
				CompactAt:  s.cfg.CompactAtInputTokens,
				KeepSteps:  s.keepLast,
				InTokens:   tIn,
				OutTokens:  tOut,
				CacheRead:  tCR,
				CacheWrite: tCW,
			}, s.ui.cols())
		} else if tIn > 0 || tOut > 0 || tCR > 0 || tCW > 0 {
			fmt.Fprintf(s.cfg.Out, "[status] session=%s leaf=%s profile=%s compact_at=%d keep_steps=%d usage=(%s)\n",
				sid, leaf, s.cfg.ProfileDir, s.cfg.CompactAtInputTokens, s.keepLast,
				session.FormatUsageLine(tIn, tOut, tCR, tCW))
		} else {
			fmt.Fprintf(s.cfg.Out, "[status] session=%s leaf=%s profile=%s compact_at=%d keep_steps=%d\n",
				sid, leaf, s.cfg.ProfileDir, s.cfg.CompactAtInputTokens, s.keepLast)
		}
	case "/tree":
		if s.ui != nil {
			fmt.Fprint(s.cfg.Out, FormatFullTreeTTY(s.cfg.SessionDir, s.ui.cols()))
		} else {
			printSessionTreeStyled(s.cfg.Out, s.cfg.SessionDir, useANSIColor(s.isTTY))
		}
	case "/verbose":
		if s.ui == nil {
			fmt.Fprintln(s.cfg.Out, "[chat] verbose tool output: always on (non-TTY)")
		} else {
			next := !s.ui.Verbose()
			s.ui.SetVerbose(next)
			if next {
				printNotice(s.cfg.Out, "·", ansiCyan, "verbose", "on")
			} else {
				printNotice(s.cfg.Out, "·", ansiDim, "verbose", "off (folded)")
			}
		}
	default:
		return false, nil
	}
	return true, nil
}

func (s *chatSession) handleSlash(line string) (bool, error) {
	if line == "/resume" && s.ui != nil && s.lineEd != nil {
		s.resumeSessionInteractive()
		return true, nil
	}
	if handled, err := s.handleReadOnlySlash(line); handled {
		return true, err
	}
	if !strings.HasPrefix(line, "/") || strings.HasPrefix(line, "//") {
		return false, nil
	}
	cmd, arg, _ := strings.Cut(line, " ")
	arg = strings.TrimSpace(arg)
	switch cmd {
	case "/model":
		if arg == "" {
			if meta, err := session.InspectProfileStrict(s.cfg.ProfileDir); err == nil {
				if s.ui != nil {
					printNotice(s.cfg.Out, "●", ansiMagenta, "model", meta.ModelID)
				} else {
					fmt.Fprintf(s.cfg.Out, "[model] current=%s\n", meta.ModelID)
				}
			} else if s.ui != nil {
				printNotice(s.cfg.Out, "✗", ansiRed, "model", err.Error())
			} else {
				fmt.Fprintf(s.cfg.Out, "[model] error: %v\n", err)
			}
			return true, nil
		}
		baseDir := s.cfg.WorkDir
		if baseDir == "" {
			baseDir = "."
		}
		res, err := session.DeriveModel(s.cfg.ProfileDir, arg, filepath.Join(baseDir, ".relay", "profiles"), "")
		if err != nil {
			if s.ui != nil {
				printNotice(s.cfg.Out, "✗", ansiRed, "model", err.Error())
			} else {
				fmt.Fprintf(s.cfg.Out, "[model] error: %v\n", err)
			}
			return true, nil
		}
		newSession := filepath.Join(filepath.Dir(s.cfg.SessionDir), time.Now().Format("20060102-150405.000")+"-model")
		forkRes, err := s.forkAndRestart(res.OutDir, newSession, arg)
		if err != nil {
			if s.ui != nil {
				printNotice(s.cfg.ErrOut, "✗", ansiRed, "model", err.Error())
			} else {
				fmt.Fprintf(s.cfg.ErrOut, "[model] error: %v\n", err)
			}
			return true, nil
		}
		if s.ui != nil {
			printNotice(s.cfg.Out, "✓", ansiGreen, "model", fmt.Sprintf("%s  %s(session %s)%s", arg, ansiDim, shortID12(forkRes.SessionID), ansiReset))
		} else {
			fmt.Fprintf(s.cfg.Out, "[model] switched=%s session=%s fingerprint=%s\n", arg, forkRes.SessionID, forkRes.ProfileFingerprint)
		}
	case "/compact":
		kept, err := session.CompactManualWithProfile(s.runCtx, s.getProc(), s.cfg.SessionDir, s.cfg.ProfileDir, s.keepLast, arg)
		if err != nil {
			if s.ui != nil {
				printNotice(s.cfg.ErrOut, "✗", ansiRed, "compact", err.Error())
			} else {
				fmt.Fprintf(s.cfg.ErrOut, "[compact] error: %v\n", err)
			}
			return true, nil
		}
		s.syncUIStateFromSession()
		if s.ui != nil {
			printNotice(s.cfg.ErrOut, "✓", ansiGreen, "compacted", "first_kept "+shortID6(kept))
		} else {
			fmt.Fprintf(s.cfg.ErrOut, "[compact] first_kept_id=%s\n", kept)
		}
	case "/checkout":
		if arg == "" {
			if s.ui != nil {
				printNotice(s.cfg.Out, "·", ansiDim, "usage", "/checkout <id|root>")
			} else {
				fmt.Fprintln(s.cfg.Out, "[chat] usage: /checkout <id|root>")
			}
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
					if s.ui != nil {
						printNotice(s.cfg.ErrOut, "✗", ansiRed, "checkout", rerr.Error())
					} else {
						fmt.Fprintf(s.cfg.ErrOut, "[checkout] error: %v\n", rerr)
					}
					return true, nil
				}
			}
			targetPtr = &target
		}
		if err := s.getProc().Checkout(targetPtr); err != nil {
			if s.ui != nil {
				printNotice(s.cfg.ErrOut, "✗", ansiRed, "checkout", err.Error())
			} else {
				fmt.Fprintf(s.cfg.ErrOut, "[checkout] error: %v\n", err)
			}
		} else {
			s.syncUIStateFromSession()
		}
	case "/new":
		if err := s.startFreshSession("new"); err != nil {
			if s.ui != nil {
				printNotice(s.cfg.ErrOut, "✗", ansiRed, "new", err.Error())
			} else {
				fmt.Fprintf(s.cfg.ErrOut, "[new] error: %v\n", err)
			}
		}
	case "/resume":
		if arg == "" {
			if s.ui != nil {
				printSessionsTTY(s.cfg.Out, s.cfg.SessionDir, s.ui.cols())
			} else {
				printSessions(s.cfg.Out, s.cfg.SessionDir)
			}
			return true, nil
		}
		s.resumeSession(arg)
	case "/thinking":
		if arg == "" {
			if s.ui != nil {
				printNotice(s.cfg.Out, "●", ansiCyan, "thinking", fmt.Sprintf("%s  %s(%s)%s", s.currentThinkingLabel(), ansiDim, strings.Join(session.ThinkingLevels, " · "), ansiReset))
			} else {
				fmt.Fprintf(s.cfg.Out, "[thinking] current=%s (options: %s)\n", s.currentThinkingLabel(), strings.Join(session.ThinkingLevels, ", "))
			}
			return true, nil
		}
		baseDir := s.cfg.WorkDir
		if baseDir == "" {
			baseDir = "."
		}
		res, norm, err := session.DeriveThinking(s.cfg.ProfileDir, arg, filepath.Join(baseDir, ".relay", "profiles"))
		if err != nil {
			if s.ui != nil {
				printNotice(s.cfg.ErrOut, "✗", ansiRed, "thinking", err.Error())
			} else {
				fmt.Fprintf(s.cfg.ErrOut, "[thinking] error: %v\n", err)
			}
			return true, nil
		}
		if norm == s.currentThinkingLabel() {
			if s.ui != nil {
				printNotice(s.cfg.Out, "·", ansiDim, "thinking", "already "+norm)
			} else {
				fmt.Fprintf(s.cfg.Out, "[thinking] already %s\n", norm)
			}
			return true, nil
		}
		newSession := newSessionDir(s.cfg.SessionDir, "thinking")
		oldThinking := s.cfg.Thinking
		s.cfg.Thinking = norm
		forkRes, err := s.forkAndRestart(res.OutDir, newSession, "")
		if err != nil {
			s.cfg.Thinking = oldThinking
			if s.ui != nil {
				printNotice(s.cfg.ErrOut, "✗", ansiRed, "thinking", err.Error())
			} else {
				fmt.Fprintf(s.cfg.ErrOut, "[thinking] error: %v\n", err)
			}
			return true, nil
		}
		if s.ui != nil {
			printNotice(s.cfg.Out, "✓", ansiGreen, "thinking", fmt.Sprintf("%s  %s(session %s)%s", norm, ansiDim, shortID12(forkRes.SessionID), ansiReset))
		} else {
			fmt.Fprintf(s.cfg.Out, "[thinking] level=%s session=%s fingerprint=%s\n", norm, forkRes.SessionID, forkRes.ProfileFingerprint)
		}
	default:
		return false, nil
	}
	return true, nil
}

func isKnownMutatingSlash(line string) bool {
	if !strings.HasPrefix(line, "/") || strings.HasPrefix(line, "//") {
		return false
	}
	if strings.HasPrefix(line, "/skill:") {
		return true
	}
	cmd, _, _ := strings.Cut(line, " ")
	switch cmd {
	case "/model", "/compact", "/checkout", "/new", "/resume", "/thinking":
		return true
	}
	return false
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
	return session.InspectProfile(s.cfg.ProfileDir, s.cfg.ModelSpec, s.cfg.Thinking).Thinking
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
