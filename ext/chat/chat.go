// Package chat implements a ready-to-run interactive CLI Agent composing Layer 0 (`relay rpc`)
// with Layer 1 (`ext/runtime`) over the public RPC JSONL contract (never importing internal/kernel).
package chat

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"relay/ext/compiler"
	"relay/ext/driver"
	"relay/ext/hooks"
	"relay/ext/procutil"
	"relay/ext/provider"
	"relay/ext/rpcclient"
	"relay/ext/runtime"
	"relay/ext/session"
	"relay/ext/store"
	"relay/internal/trace"
)

type ChatConfig struct {
	BinaryPath           string
	DaemonSocket         string
	ProfileDir           string
	SessionDir           string
	ToolsConfigPath      string
	MCPBin               string
	NoMCP                bool
	WorkDir              string
	ToolTimeout          time.Duration
	MaxRetries           int           // default 3; <0 disables retry
	RetryBaseDelay       time.Duration // default 500ms
	CompactAtInputTokens int           // 0 disables auto-compaction
	KeepLastSteps        int           // default 4 steps kept after compaction
	ApproveMode          string        // "auto" (default) or "ask" for mutating/exec tools
	ModelSpec            string
	Thinking             string
	ToolSets             []string
	SystemPrompt         string
	Prompt               string
	In                   io.Reader
	Out                  io.Writer
	ErrOut               io.Writer
}

type chatSession struct {
	isTTY        bool
	lineEd       *lineEditor
	ui           *TTYRenderer
	cfg          ChatConfig
	keepLast     int
	reg          *runtime.Registry
	compOp       *compactOperator
	approveFn    runtime.ApprovalFunc
	hookRunner   *hooks.Runner
	nestedAgents *compiler.NestedAgentsTracker
	runCtx       context.Context
	cancelRun    context.CancelFunc

	procMu sync.Mutex
	proc   *rpcclient.Client

	turnMu          sync.Mutex
	turnCancel      context.CancelFunc
	turnNum         int
	lastInTok       int
	mcpServers      []string
	contextFiles    []string
	gitBranch       string
	totalIn         int
	totalOut        int
	totalCacheRead  int
	totalCacheWrite int
	lastAbortAt     time.Time
	toolWG          sync.WaitGroup
	streamMu        sync.Mutex
	printedText     bool
	textEndsWithNL  bool
	inThinking      bool
	seenToolCalls   map[string]bool

	restoreTTYOnce sync.Once
	restoreTTYFn   func()
}

func (s *chatSession) restoreTerminal() {
	s.restoreTTYOnce.Do(func() {
		if s.restoreTTYFn != nil {
			s.restoreTTYFn()
		}
	})
}

type approvalSlot struct {
	mu    sync.Mutex
	reply chan string
}

func (s *chatSession) getProc() *rpcclient.Client {
	s.procMu.Lock()
	defer s.procMu.Unlock()
	return s.proc
}

func (s *chatSession) setProc(p *rpcclient.Client) {
	s.procMu.Lock()
	s.proc = p
	s.procMu.Unlock()
}

func (s *chatSession) abortTurn() {
	s.turnMu.Lock()
	tc := s.turnCancel
	s.turnMu.Unlock()
	if tc != nil {
		tc()
	}
	if p := s.getProc(); p != nil {
		_ = p.Abort()
	}
}

// RunChat runs an interactive REPL (or single-shot `-p` prompt) driving `relay rpc` (Layer 0)
// + `ext/runtime` (Layer 1). Supports `/checkout <id>` and `/resume [#|name]`.
func RunChat(cfg ChatConfig) error {
	isStdin := cfg.Prompt == "" && (cfg.In == nil || cfg.In == os.Stdin)
	if cfg.In == nil {
		cfg.In = os.Stdin
	}
	if cfg.Out == nil {
		cfg.Out = os.Stdout
	}
	if cfg.ErrOut == nil {
		cfg.ErrOut = os.Stderr
	}
	cfg.Out = &syncWriter{w: cfg.Out}
	cfg.ErrOut = &syncWriter{w: cfg.ErrOut}
	if strings.TrimSpace(cfg.WorkDir) == "" {
		cfg.WorkDir = "."
	}

	toolTimeout := cfg.ToolTimeout
	if toolTimeout <= 0 {
		toolTimeout = 60 * time.Second
	}
	reg := runtime.NewRegistry()
	reg.SetDaemonSocket(cfg.DaemonSocket)
	reg.RegisterDefaults(toolTimeout, cfg.ProfileDir, cfg.WorkDir, cfg.BinaryPath)
	if cfg.ToolsConfigPath != "" {
		if err := reg.LoadExternalFile(cfg.ToolsConfigPath); err != nil {
			reg.Close()
			return err
		}
	}
	defer reg.Close()

	var mcpNames []string
	if !cfg.NoMCP {
		mcpServers, merr := runtime.LoadMCPServers(compiler.RelayHome(""), cfg.WorkDir)
		if merr != nil {
			return merr
		}
		for _, ms := range mcpServers {
			mcpNames = append(mcpNames, ms.Name)
		}
		if len(mcpServers) > 0 {
			bridgeBin, bridgePrefix := runtime.ResolveMCPBridge(cfg.MCPBin)
			if cfg.MCPBin == "" && strings.TrimSpace(cfg.BinaryPath) != "" && bridgeBin == "" {
				bridgeBin, bridgePrefix = cfg.BinaryPath, []string{"__ext", "relay-mcp"}
			}
			discovered, warnings := reg.AttachMCPServers(runtime.MCPAttachOptions{
				BridgeBin:        bridgeBin,
				BridgePrefixArgs: bridgePrefix,
				WorkDir:          cfg.WorkDir,
				ToolTimeout:      toolTimeout,
			}, mcpServers)
			for _, w := range warnings {
				fmt.Fprintf(cfg.ErrOut, "[chat] warning: %s\n", w)
			}
			if len(discovered) > 0 {
				effProf, perr := runtime.PrepareSessionProfile(cfg.ProfileDir, cfg.SessionDir, discovered)
				if perr != nil {
					return perr
				}
				if effProf != cfg.ProfileDir {
					if log, lerr := store.Open(cfg.SessionDir); lerr == nil {
						sessFP := log.Header().ProfileFingerprint
						_ = log.Close()
						if tp, terr := store.LoadProfile(effProf); terr == nil && sessFP != "" && tp.Fingerprint != sessFP {
							forked := filepath.Join(filepath.Dir(cfg.SessionDir), time.Now().Format("20060102-150405.000")+"-mcp")
							if _, ferr := store.Fork(cfg.SessionDir, forked, "", effProf, true); ferr != nil {
								return fmt.Errorf("fork session for updated MCP tools: %w", ferr)
							}
							fmt.Fprintf(cfg.ErrOut, "[chat] forked session=%s for updated MCP tools\n", forked)
							cfg.SessionDir = forked
						}
					}
					cfg.ProfileDir = effProf
				}
			}
		}
	}

	keepLast := cfg.KeepLastSteps
	if keepLast <= 0 {
		keepLast = 4
	}
	compOp := startCompactOperator(cfg.CompactAtInputTokens, keepLast)
	if compOp != nil {
		defer compOp.stop()
	}

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()

	hookRunner, err := hooks.Load(compiler.RelayHome(""), cfg.WorkDir)
	if err != nil {
		return err
	}
	nestedAgents := compiler.NewNestedAgentsTracker(cfg.WorkDir)
	initCtxFiles, _ := compiler.DiscoverContextAndSkills(cfg.WorkDir, "")
	nestedAgents.MarkSeen(initCtxFiles...)
	s := &chatSession{
		cfg: cfg, keepLast: keepLast, reg: reg, compOp: compOp,
		hookRunner: hookRunner, nestedAgents: nestedAgents,
		runCtx: runCtx, cancelRun: cancelRun,
		turnNum: 1, mcpServers: mcpNames, contextFiles: initCtxFiles, gitBranch: detectGitBranch(cfg.WorkDir),
	}
	defer s.restoreTerminal()
	proc, err := s.startSessionRPC()
	if err != nil {
		return err
	}
	s.setProc(proc)
	s.syncUIStateFromSession()
	defer func() {
		if p := s.getProc(); p != nil {
			p.Stop()
		}
		s.clearStatus()
	}()
	s.reportStatus("idle", "", "")

	if isStdin || cfg.Prompt != "" {
		stopSig := s.watchSignals()
		defer stopSig()
	}

	if cfg.Prompt != "" {
		promptText := cfg.Prompt
		if strings.HasPrefix(strings.TrimSpace(promptText), "/skill:") {
			expanded, err := compiler.ExpandSkillCommand(s.cfg.WorkDir, "", strings.TrimSpace(promptText))
			if err != nil {
				return err
			}
			promptText = expanded
		}
		return s.runPrompt(promptText, nil)
	}

	isTTY := isStdin && isTTYWriter(os.Stdin)
	var lineEd *lineEditor
	if isTTY {
		if restoreRaw := enableRawInputTermios(os.Stdin); restoreRaw != nil {
			// Bracketed paste inserts multi-line pastes into the line buffer
			// instead of executing each pasted newline immediately.
			_, _ = io.WriteString(cfg.Out, "\x1b[?2004h")
			s.restoreTTYFn = func() {
				_, _ = io.WriteString(cfg.Out, "\x1b[?2004l")
				restoreRaw()
			}
			lineEd = newLineEditor(cfg.In, cfg.Out, func() int {
				return terminalColumns(os.Stdin.Fd())
			})
			lineEd.setCompleter(newChatCompleter(cfg.WorkDir, func() string { return s.cfg.SessionDir }))
		} else {
			s.restoreTTYFn = enableUTF8InputTermios(os.Stdin)
		}
		s.setupWindowTitle()
	}
	return s.runREPL(isTTY, lineEd)
}

func (s *chatSession) watchSignals() func() {
	sigCh := make(chan os.Signal, 2)
	sigs := append([]os.Signal{os.Interrupt}, shutdownSignals...)
	signal.Notify(sigCh, sigs...)
	go func() {
		for sig := range sigCh {
			if sig == os.Interrupt && s.cfg.Prompt == "" {
				s.turnMu.Lock()
				tc := s.turnCancel
				if tc != nil {
					s.lastAbortAt = time.Now()
				}
				recentAbort := time.Since(s.lastAbortAt) < time.Second
				s.turnMu.Unlock()
				if tc != nil {
					tc()
					if p := s.getProc(); p != nil {
						_ = p.Abort()
					}
					continue
				}
				if recentAbort {
					continue
				}
			}
			if sig == os.Interrupt {
				fmt.Fprintln(s.cfg.Out)
			}
			s.cancelRun()
			s.toolWG.Wait()
			s.reg.Close()
			if p := s.getProc(); p != nil {
				p.Stop()
			}
			s.clearStatus()
			s.restoreTerminal()
			os.Exit(0)
		}
	}()
	return func() { signal.Stop(sigCh) }
}

func (s *chatSession) appendUserPrompt(p *rpcclient.Client, line string) error {
	if blocks := expandPromptRefs(line, s.cfg.WorkDir); len(blocks) > 1 {
		return p.AppendBlocks(blocks)
	}
	return p.AppendUser(line)
}

func (s *chatSession) resetStreamState() {
	s.streamMu.Lock()
	s.printedText = false
	s.textEndsWithNL = true
	s.inThinking = false
	s.seenToolCalls = nil
	s.streamMu.Unlock()
}

func (s *chatSession) runPrompt(line string, beforeDone func()) error {
	turnStart := time.Now()
	s.resetStreamState()
	p := s.getProc()
	if err := s.appendUserPrompt(p, line); err != nil {
		return err
	}
	if s.ui != nil {
		s.ui.StartWaiting()
	}
	s.reportStatus("working", "", "")
	tctx, tcancel := context.WithCancel(s.runCtx)
	s.turnMu.Lock()
	s.turnCancel = tcancel
	s.turnMu.Unlock()

	retry := driver.RetryPolicy{
		MaxRetries: s.cfg.MaxRetries,
		BaseDelay:  s.cfg.RetryBaseDelay,
	}
	var progMu sync.Mutex
	lastCallID, endsWithNL := "", true

	host := &session.Host{
		SessionDir:   s.cfg.SessionDir,
		WorkDir:      s.cfg.WorkDir,
		RPC:          p,
		Registry:     s.reg,
		Hooks:        s.hookRunner,
		NestedAgents: s.nestedAgents,
	}
	res := host.RunTurn(tctx, nil, &retry, session.TurnCallbacks{
		OnRetry: func(attempt, maxRetries int, code string, wait time.Duration) {
			if s.ui != nil {
				s.ui.ClearLive()
			}
			fmt.Fprintf(s.cfg.ErrOut, "[retry] code=%s attempt=%d/%d wait=%s\n", code, attempt, maxRetries, wait.Round(time.Millisecond))
			s.resetStreamState()
		},
		OnToolsStart: func(calls []trace.Block) {
			progMu.Lock()
			lastCallID, endsWithNL = calls[0].ID, true
			progMu.Unlock()
			if s.ui != nil {
				s.ui.StartTools(calls)
			} else if len(calls) == 1 {
				fmt.Fprintf(s.cfg.ErrOut, "[tool:%s]\n", formatToolCallSummary(calls[0]))
			} else {
				names := make([]string, len(calls))
				for i, c := range calls {
					names[i] = formatToolCallSummary(c)
				}
				fmt.Fprintf(s.cfg.ErrOut, "[tools: %s]\n", strings.Join(names, ", "))
			}
			s.toolWG.Add(1)
		},
		RequestApproval: s.approveFn,
		OnToolProgress: func(callID, name, chunk string) {
			if chunk == "" {
				return
			}
			if s.ui != nil {
				s.ui.FeedToolProgress(chunk)
				return
			}
			progMu.Lock()
			defer progMu.Unlock()
			if callID != lastCallID {
				if !endsWithNL {
					fmt.Fprintln(s.cfg.ErrOut)
				}
				fmt.Fprintf(s.cfg.ErrOut, "[tool:%s]\n", name)
				lastCallID = callID
			}
			fmt.Fprint(s.cfg.ErrOut, chunk)
			endsWithNL = strings.HasSuffix(chunk, "\n")
		},
		OnToolsDone: func(calls []trace.Block, results []trace.Block, aborted bool) {
			s.toolWG.Done()
			if s.ui != nil {
				s.ui.FinishTools(calls, results, aborted)
				return
			}
			progMu.Lock()
			if !endsWithNL {
				fmt.Fprintln(s.cfg.ErrOut)
				endsWithNL = true
			}
			progMu.Unlock()
			if aborted {
				fmt.Fprintln(s.cfg.ErrOut, "[aborted]")
				return
			}
			byID := make(map[string]trace.Block, len(calls))
			for _, c := range calls {
				byID[c.ID] = c
			}
			for _, r := range results {
				if r.IsError {
					fmt.Fprintf(s.cfg.ErrOut, "[tool:%s] error: %s\n", byID[r.ToolUseID].Name, summarizeToolError(r.Content))
				}
			}
		},
		OnAfterTools: func() {
			s.applyCompactions(p, 2*time.Second)
			s.resetStreamState()
			if s.ui != nil {
				s.ui.StartWaiting()
			}
		},
		OnBeforeEnd: func(end rpcclient.TurnEnd) {
			if s.ui != nil {
				s.ui.ClearLive()
				s.ui.FlushText()
			}
			s.streamMu.Lock()
			hadText := s.printedText
			s.streamMu.Unlock()
			if hadText {
				fmt.Fprintln(s.cfg.Out)
			}
			if end.Status == "aborted" {
				fmt.Fprintln(s.cfg.ErrOut, "[aborted]")
			} else if end.Status == "completed" {
				s.applyCompactions(p, 2*time.Second)
			}
		},
		OnHookWarning: func(w string) {
			fmt.Fprintf(s.cfg.ErrOut, "[hook] %s\n", w)
		},
		OnContextOverflow: func(_ context.Context) (string, string, bool) {
			return session.BuildCompactionSummaryWithProfile(s.runCtx, s.cfg.SessionDir, s.cfg.ProfileDir, s.keepLast, "")
		},
		OnCompacted: func(firstKeptID string) {
			s.syncUIStateFromSession()
			if s.ui != nil {
				printNotice(s.cfg.ErrOut, "✓", ansiGreen, "compacted", "auto · first_kept "+shortID6(firstKeptID))
			} else {
				fmt.Fprintf(s.cfg.ErrOut, "[compact] auto-compacted on context_overflow (first_kept_id=%s)\n", firstKeptID)
			}
		},
	})

	s.turnMu.Lock()
	s.turnCancel = nil
	s.turnMu.Unlock()
	tcancel()

	if res.InTokens > 0 || res.OutTokens > 0 || res.CacheReadTokens > 0 || res.CacheWriteTokens > 0 {
		s.turnMu.Lock()
		if res.InTokens > 0 {
			s.lastInTok = res.InTokens
		}
		s.totalIn += res.InTokens
		s.totalOut += res.OutTokens
		s.totalCacheRead += res.CacheReadTokens
		s.totalCacheWrite += res.CacheWriteTokens
		s.turnMu.Unlock()
		if s.ui != nil {
			s.ui.PrintTurnMetrics(time.Since(turnStart), res.InTokens, res.OutTokens, res.CacheReadTokens, res.CacheWriteTokens)
		} else {
			fmt.Fprintf(s.cfg.ErrOut, "[usage] %s\n", res.FormatUsage())
		}
	} else if s.ui != nil {
		fmt.Fprintln(s.cfg.ErrOut)
	}
	if beforeDone != nil {
		beforeDone()
	}
	var turnErr error
	switch res.Status {
	case "error":
		if res.Err != nil {
			turnErr = fmt.Errorf("%s", res.Err.Message)
		} else {
			turnErr = fmt.Errorf("provider error")
		}
		firstLine, _, _ := strings.Cut(strings.TrimSpace(turnErr.Error()), "\n")
		s.reportStatus("error", "", firstLine)
	case "aborted":
		s.reportStatus("idle", "", "")
	default:
		s.reportTurnDone()
	}
	return turnErr
}

func (s *chatSession) applyCompactions(p *rpcclient.Client, wait time.Duration) {
	if s.compOp == nil {
		return
	}
	for _, frame := range s.compOp.drainFrames(wait) {
		if err := p.Send(frame); err == nil {
			s.syncUIStateFromSession()
			if s.ui != nil {
				printNotice(s.cfg.ErrOut, "✓", ansiGreen, "compacted", "first_kept "+shortID6(fmt.Sprint(frame["first_kept_id"])))
			} else {
				fmt.Fprintf(s.cfg.ErrOut, "[compact] first_kept_id=%v\n", frame["first_kept_id"])
			}
		}
	}
}
func useANSIColor(isTTY bool) bool {
	return isTTY && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
}

func styleANSI(color bool, code, text string) string {
	if !color || text == "" {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

func (s *chatSession) currentTurnNum() int {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	if s.turnNum <= 0 {
		return 1
	}
	return s.turnNum
}

func (s *chatSession) advanceTurnNum() {
	s.turnMu.Lock()
	s.turnNum++
	s.turnMu.Unlock()
}

func (s *chatSession) promptLabel(color bool) string {
	branch, leaf := "main", "root"
	willFork := false
	if l, err := store.Open(s.cfg.SessionDir); err == nil {
		if b := l.ActiveBranch(); b != "" {
			branch = b
		}
		if lf := l.ActiveLeafID(); lf != "" {
			leaf = shortID6(lf)
		}
		willFork = l.Header().HEAD.RecordID != nil
		_ = l.Close()
	}
	if s.ui != nil && color {
		switch {
		case willFork:
			return fmt.Sprintf("%s @%s › %s", ansiForkAccent, leaf, ansiReset)
		case branch != "main":
			return fmt.Sprintf("%s %s › %s", ansiPromptAccent, branch, ansiReset)
		default:
			return ansiPromptAccent + " › " + ansiReset
		}
	}
	tag := fmt.Sprintf("[%s@%s]", branch, leaf)
	return styleANSI(color, "2", tag) + " " + styleANSI(color, "31", ">") + " "
}

func (s *chatSession) printSubmittedUserLine(line string) {
	prompt := s.promptLabel(useANSIColor(s.isTTY))
	contPad := strings.Repeat(" ", multilineContIndent)
	for i, ln := range strings.Split(line, "\n") {
		if i == 0 {
			fmt.Fprintf(s.cfg.Out, "%s%s%s\x1b[K%s\n", prompt, ansiUserBg, ln, ansiReset)
		} else {
			fmt.Fprintf(s.cfg.Out, "%s%s%s\x1b[K%s\n", ansiUserBg, contPad, ln, ansiReset)
		}
	}
}

func (s *chatSession) footerLabel() string {
	if s.ui == nil {
		return ""
	}
	meta := session.InspectProfile(s.cfg.ProfileDir, "", s.cfg.Thinking)
	s.turnMu.Lock()
	inTok := s.lastInTok
	s.turnMu.Unlock()
	return FormatFooter(FooterInfo{
		WorkDir:   shortenHomePath(s.workDirAbs()),
		GitBranch: detectGitBranch(s.cfg.WorkDir),
		InTokens:  inTok,
		CtxWindow: int(meta.ContextWindow),
		Model:     meta.ModelID,
		Thinking:  s.currentThinkingLabel(),
	}, s.ui.cols())
}

func (s *chatSession) printSessionBanner() {
	modelDesc := s.cfg.ProfileDir
	profSystem := ""
	var toolNames []string
	if prof, err := store.LoadProfile(s.cfg.ProfileDir); err == nil {
		modelDesc = provider.ParseTransport(prof.RawManifest).Protocol + "/" + prof.Manifest.Provider.Model
		profSystem = prof.System
		for _, t := range prof.Manifest.Tools {
			toolNames = append(toolNames, t.Name)
		}
	}
	sid, leaf := s.getProc().Status()
	resumedEntries := 0
	if l, err := store.Open(s.cfg.SessionDir); err == nil {
		resumedEntries = len(l.PathToRoot(leaf))
		_ = l.Close()
	}
	if s.ui != nil {
		sysSource := ""
		if sysText, src, err := compiler.ResolveSystemPrompt(s.cfg.WorkDir, "", s.cfg.SystemPrompt); err == nil && src != "" && strings.HasPrefix(profSystem, sysText) {
			if strings.HasPrefix(src, "(") {
				sysSource = src
			} else {
				sysSource = shortenHomePath(filepath.Clean(src))
			}
		}
		ctxPaths := make([]string, 0, len(s.contextFiles))
		for _, p := range s.contextFiles {
			ctxPaths = append(ctxPaths, shortenHomePath(filepath.Clean(p)))
		}
		skillInfos := compiler.ListAvailableSkills(s.cfg.WorkDir, "")
		skillNames := make([]string, 0, len(skillInfos))
		for _, sk := range skillInfos {
			skillNames = append(skillNames, sk.Name)
		}
		s.ui.PrintBanner(BannerInfo{
			SystemPrompt: sysSource,
			ContextFiles: ctxPaths,
			Skills:       skillNames,
			Tools:        toolNames,
			MCPServers:   s.mcpServers,
			ApproveMode:  s.cfg.ApproveMode,
			Daemon:       strings.TrimSpace(s.cfg.DaemonSocket) != "",
			SessionID:    sid,
			ResumedCount: resumedEntries,
		})
		return
	}
	if resumedEntries > 0 {
		fmt.Fprintf(s.cfg.ErrOut, "[resumed] session=%s model=%s entries=%d (type /help for commands)\n", sid, modelDesc, resumedEntries)
		return
	}
	fmt.Fprintf(s.cfg.ErrOut, "[session] %s model=%s (type /help for commands)\n", sid, modelDesc)
}

func (s *chatSession) startSessionRPC() (*rpcclient.Client, error) {
	return rpcclient.Start(rpcclient.Config{
		BinaryPath:   s.cfg.BinaryPath,
		DaemonSocket: s.cfg.DaemonSocket,
		ProfileDir:   s.cfg.ProfileDir,
		SessionDir:   s.cfg.SessionDir,
		Stderr:       s.cfg.ErrOut,
		OnReady: func(pts []any) {
			fmt.Fprintf(s.cfg.ErrOut, "[chat] session has %d unresolved tool_use block(s) from prior run\n", len(pts))
		},
		OnTrace: func(raw []byte) {
			if s.compOp != nil {
				s.compOp.feedLine(raw)
			}
		},
		OnToolCall: func(id, name string) {
			s.streamMu.Lock()
			if s.seenToolCalls == nil {
				s.seenToolCalls = make(map[string]bool)
			}
			key := id + ":" + name
			first := !s.seenToolCalls[key]
			s.seenToolCalls[key] = true
			needNL := first && s.printedText && !s.textEndsWithNL
			if needNL {
				s.textEndsWithNL = true
			}
			s.streamMu.Unlock()
			if needNL {
				fmt.Fprintln(s.cfg.Out)
			}
			if first {
				if s.ui != nil {
					s.ui.StartToolPrepare(name)
				} else {
					fmt.Fprintf(s.cfg.ErrOut, "[call:%s]\n", name)
				}
			}
		},
		OnDelta: func(blockType, txt string) {
			switch blockType {
			case "thinking":
				s.streamMu.Lock()
				first := !s.inThinking
				s.inThinking = true
				s.streamMu.Unlock()
				if first {
					if s.ui != nil {
						s.ui.StartThinking()
					} else {
						fmt.Fprintln(s.cfg.ErrOut, "[thinking...]")
					}
				}
				if s.ui != nil && txt != "" {
					s.ui.FeedThinking(txt)
				}
			case "text":
				if txt != "" {
					s.streamMu.Lock()
					wasThinking := s.inThinking
					s.inThinking = false
					s.printedText = true
					s.textEndsWithNL = strings.HasSuffix(txt, "\n")
					s.streamMu.Unlock()
					if s.ui != nil {
						if wasThinking {
							s.ui.EndThinking()
						}
						s.ui.WriteText(txt)
					} else {
						fmt.Fprint(s.cfg.Out, txt)
					}
				}
			}
		},
		OnCheckout: func(branch, leaf string) {
			if s.ui != nil {
				printNotice(s.cfg.Out, "✓", ansiGreen, "checkout", fmt.Sprintf("%s @ %s", branch, shortID6(leaf)))
				return
			}
			fmt.Fprintf(s.cfg.Out, "[checkout] branch=%s leaf=%s\n", branch, leaf)
		},
		OnError: func(code, msg string, _ bool) {
			if s.ui != nil {
				s.ui.ClearLive()
				printNotice(s.cfg.ErrOut, "✗", ansiRed, code, msg)
				return
			}
			fmt.Fprintf(s.cfg.ErrOut, "[error:%s] %s\n", code, msg)
		},
	})
}

type compactOperator struct {
	cmd     *exec.Cmd
	mu      sync.Mutex
	stdin   io.WriteCloser
	pingSeq int64
	frames  chan map[string]any
	pong    chan int64
	done    chan struct{}
}

func startCompactOperator(threshold, keepSteps int) *compactOperator {
	if threshold <= 0 {
		return nil
	}
	compactArgs := []string{"--threshold", fmt.Sprintf("%d", threshold), "--keep-steps", fmt.Sprintf("%d", keepSteps)}
	var cmd *exec.Cmd
	if override := strings.TrimSpace(os.Getenv("RELAY_COMPACT")); override != "" {
		cmd = exec.Command(override, compactArgs...)
	} else if selfBin, prefix, ok := runtime.SelfExtCommand("relay-compact"); ok {
		cmd = exec.Command(selfBin, append(append([]string{}, prefix...), compactArgs...)...)
	} else if bin := runtime.FindExtBinary("", "relay-compact"); bin != "" {
		cmd = exec.Command(bin, compactArgs...)
	} else {
		return nil
	}
	procutil.SetGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil
	}
	if err := cmd.Start(); err != nil {
		return nil
	}
	op := &compactOperator{
		cmd:    cmd,
		stdin:  stdin,
		frames: make(chan map[string]any, 16),
		pong:   make(chan int64, 16),
		done:   make(chan struct{}),
	}
	go func() {
		defer close(op.done)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for sc.Scan() {
			var frame map[string]any
			if json.Unmarshal(sc.Bytes(), &frame) == nil {
				if frame["type"] == "pong" {
					var seq int64
					if v, ok := frame["seq"].(float64); ok {
						seq = int64(v)
					}
					select {
					case op.pong <- seq:
					default:
					}
					continue
				}
				op.frames <- frame
			}
		}
	}()
	return op
}

func (o *compactOperator) feedLine(raw []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.stdin == nil {
		return
	}
	line := make([]byte, len(raw)+1)
	copy(line, raw)
	line[len(raw)] = '\n'
	_, _ = o.stdin.Write(line)
}

func (o *compactOperator) drainFrames(wait time.Duration) []map[string]any {
	o.mu.Lock()
	o.pingSeq++
	seq := o.pingSeq
	o.mu.Unlock()
	o.feedLine([]byte(fmt.Sprintf(`{"type":"ping","seq":%d}`, seq)))
	var out []map[string]any
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case f := <-o.frames:
			out = append(out, f)
		case gotSeq := <-o.pong:
			if gotSeq > 0 && gotSeq < seq {
				continue
			}
			for len(o.frames) > 0 {
				out = append(out, <-o.frames)
			}
			return out
		case <-timer.C:
			return out
		}
	}
}

func (o *compactOperator) stop() {
	o.mu.Lock()
	if o.stdin != nil {
		_ = o.stdin.Close()
		o.stdin = nil
	}
	o.mu.Unlock()
	<-o.done
	_ = o.cmd.Wait()
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func isTTYWriter(w io.Writer) bool {
	if sw, ok := w.(*syncWriter); ok {
		w = sw.w
	}
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && (fi.Mode()&os.ModeCharDevice) != 0
}

func (s *chatSession) workDirAbs() string {
	wd := strings.TrimSpace(s.cfg.WorkDir)
	if wd == "" {
		wd = "."
	}
	if abs, err := filepath.Abs(wd); err == nil {
		return abs
	}
	return wd
}

func shortenHomePath(p string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if p == home {
			return "~"
		}
		if strings.HasPrefix(p, home+string(os.PathSeparator)) {
			return "~" + p[len(home):]
		}
	}
	return p
}

// detectGitBranch reads .git/HEAD without spawning a git subprocess.
func detectGitBranch(workDir string) string {
	dir := strings.TrimSpace(workDir)
	if dir == "" {
		dir = "."
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	for {
		gitPath := filepath.Join(abs, ".git")
		if fi, err := os.Stat(gitPath); err == nil {
			headPath := filepath.Join(gitPath, "HEAD")
			if !fi.IsDir() {
				if raw, rerr := os.ReadFile(gitPath); rerr == nil {
					line := strings.TrimSpace(string(raw))
					if strings.HasPrefix(line, "gitdir:") {
						gd := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
						if !filepath.IsAbs(gd) {
							gd = filepath.Join(abs, gd)
						}
						headPath = filepath.Join(gd, "HEAD")
					}
				}
			}
			if raw, rerr := os.ReadFile(headPath); rerr == nil {
				head := strings.TrimSpace(string(raw))
				if strings.HasPrefix(head, "ref: refs/heads/") {
					return strings.TrimPrefix(head, "ref: refs/heads/")
				}
				if strings.HasPrefix(head, "ref: ") {
					return filepath.Base(strings.TrimPrefix(head, "ref: "))
				}
				if len(head) >= 7 {
					return head[:7]
				}
			}
			return ""
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			return ""
		}
		abs = parent
	}
}
