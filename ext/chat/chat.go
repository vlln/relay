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
	Prompt               string
	In                   io.Reader
	Out                  io.Writer
	ErrOut               io.Writer
}

type chatSession struct {
	isTTY        bool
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
// + `ext/runtime` (Layer 1). Supports `/checkout <id>` and `/fork <new-profile-dir> <new-session-dir>`.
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
	}
	defer s.restoreTerminal()
	proc, err := s.startSessionRPC()
	if err != nil {
		return err
	}
	s.setProc(proc)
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
	if isTTY {
		s.restoreTTYFn = enableUTF8InputTermios(os.Stdin)
	}
	return s.runREPL(isTTY)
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

func (s *chatSession) forkAndRestart(newProfile, newSession, newModelSpec string) (store.ForkResult, error) {
	if _, err := store.LoadProfile(newProfile); err != nil {
		return store.ForkResult{}, fmt.Errorf("invalid target profile %s: %w", newProfile, err)
	}
	forkRes, err := store.Fork(s.cfg.SessionDir, newSession, "", newProfile, true)
	if err != nil {
		return store.ForkResult{}, fmt.Errorf("fork failed: %w", err)
	}
	oldModel := s.cfg.ModelSpec
	if strings.TrimSpace(newModelSpec) != "" {
		s.cfg.ModelSpec = strings.TrimSpace(newModelSpec)
	}
	if err := s.restartSession(newProfile, newSession); err != nil {
		s.cfg.ModelSpec = oldModel
		return store.ForkResult{}, err
	}
	return forkRes, nil
}

// restartSession switches the live RPC backend to (newProfile, newSession) without copying
// history. If the target session fails to open (e.g. locked by another process), it rolls back
// to the previous session so the REPL stays usable.
func (s *chatSession) restartSession(newProfile, newSession string) error {
	oldProfile, oldSession := s.cfg.ProfileDir, s.cfg.SessionDir
	if p := s.getProc(); p != nil {
		p.Stop()
	}
	s.cfg.ProfileDir, s.cfg.SessionDir = newProfile, newSession
	resetComp := func() {
		if s.compOp != nil {
			s.compOp.stop()
		}
		s.compOp = startCompactOperator(s.cfg.CompactAtInputTokens, s.keepLast)
	}
	resetComp()
	nextProc, err := s.startSessionRPC()
	if err != nil {
		s.cfg.ProfileDir, s.cfg.SessionDir = oldProfile, oldSession
		resetComp()
		if oldProc, rerr := s.startSessionRPC(); rerr == nil {
			s.setProc(oldProc)
			s.reportStatus("idle", "", "")
		}
		return fmt.Errorf("open session %s: %w", newSession, err)
	}
	s.setProc(nextProc)
	s.reportStatus("idle", "", "")
	return nil
}

// startFreshSession starts a brand-new empty session with the current profile (no history fork).
func (s *chatSession) startFreshSession(label string, clearScreen bool) error {
	sessionsRoot := filepath.Dir(s.cfg.SessionDir)
	newSession := filepath.Join(sessionsRoot, fmt.Sprintf("%s-%s", time.Now().Format("20060102-150405"), store.NewID()[:4]))
	if err := s.restartSession(s.cfg.ProfileDir, newSession); err != nil {
		return err
	}
	s.turnMu.Lock()
	s.totalIn, s.totalOut, s.totalCacheRead, s.totalCacheWrite = 0, 0, 0, 0
	s.turnMu.Unlock()
	s.nestedAgents = compiler.NewNestedAgentsTracker(s.cfg.WorkDir)
	if ctxFiles, _ := compiler.DiscoverContextAndSkills(s.cfg.WorkDir, ""); len(ctxFiles) > 0 {
		s.nestedAgents.MarkSeen(ctxFiles...)
	}
	if clearScreen && s.isTTY {
		fmt.Fprint(s.cfg.Out, "\x1b[2J\x1b[H")
	}
	fmt.Fprintf(s.cfg.Out, "[%s] new session=%s (fresh context)\n", label, filepath.Base(newSession))
	return nil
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
	s.resetStreamState()
	p := s.getProc()
	if err := s.appendUserPrompt(p, line); err != nil {
		return err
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
			fmt.Fprintf(s.cfg.ErrOut, "[retry] code=%s attempt=%d/%d wait=%s\n", code, attempt, maxRetries, wait.Round(time.Millisecond))
			s.resetStreamState()
		},
		OnToolsStart: func(calls []trace.Block) {
			progMu.Lock()
			lastCallID, endsWithNL = calls[0].ID, true
			progMu.Unlock()
			if len(calls) == 1 {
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
			s.applyCompactions(p, 200*time.Millisecond)
			s.resetStreamState()
		},
		OnBeforeEnd: func(end rpcclient.TurnEnd) {
			s.streamMu.Lock()
			hadText := s.printedText
			s.streamMu.Unlock()
			if hadText {
				fmt.Fprintln(s.cfg.Out)
			}
			if end.Status == "aborted" {
				fmt.Fprintln(s.cfg.ErrOut, "[aborted]")
			} else if end.Status == "completed" {
				s.applyCompactions(p, 200*time.Millisecond)
			}
		},
		OnHookWarning: func(w string) {
			fmt.Fprintf(s.cfg.ErrOut, "[hook] %s\n", w)
		},
		OnContextOverflow: func(_ context.Context) (string, string, bool) {
			return session.BuildCompactionSummary(s.cfg.SessionDir, s.keepLast)
		},
		OnCompacted: func(firstKeptID string) {
			fmt.Fprintf(s.cfg.ErrOut, "[compact] auto-compacted on context_overflow (first_kept_id=%s)\n", firstKeptID)
		},
	})

	s.turnMu.Lock()
	s.turnCancel = nil
	s.turnMu.Unlock()
	tcancel()

	if res.InTokens > 0 || res.OutTokens > 0 || res.CacheReadTokens > 0 || res.CacheWriteTokens > 0 {
		s.turnMu.Lock()
		s.totalIn += res.InTokens
		s.totalOut += res.OutTokens
		s.totalCacheRead += res.CacheReadTokens
		s.totalCacheWrite += res.CacheWriteTokens
		s.turnMu.Unlock()
		fmt.Fprintf(s.cfg.ErrOut, "[usage] %s\n", res.FormatUsage())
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
			fmt.Fprintf(s.cfg.ErrOut, "[compact] first_kept_id=%v\n", frame["first_kept_id"])
		}
	}
}
func (s *chatSession) runREPL(isTTY bool) error {
	scanner := bufio.NewScanner(s.cfg.In)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)

	var replIn chan string
	var scanErrCh chan error
	var pendingApproval *approvalSlot
	if isTTY {
		replIn = make(chan string)
		scanErrCh = make(chan error, 1)
		pendingApproval = &approvalSlot{}
		go func() {
			defer close(replIn)
			defer close(scanErrCh)
			for scanner.Scan() {
				line := scanner.Text()
				pendingApproval.mu.Lock()
				replyCh := pendingApproval.reply
				pendingApproval.reply = nil
				pendingApproval.mu.Unlock()
				if replyCh != nil {
					replyCh <- line
					continue
				}
				select {
				case replIn <- line:
				case <-s.runCtx.Done():
					return
				}
			}
			if err := scanner.Err(); err != nil {
				scanErrCh <- err
			}
		}()
	}

	if strings.EqualFold(strings.TrimSpace(s.cfg.ApproveMode), "ask") {
		s.approveFn = s.makeApprover(isTTY, scanner, pendingApproval)
	}

	var activeWG sync.WaitGroup
	var activeMu sync.Mutex
	active := false
	var activeErr error

	s.isTTY = isTTY
	if isTTY {
		s.printSessionBanner()
	}
	nextLine := func() (string, bool) {
		if isTTY {
			activeMu.Lock()
			busy := active
			activeMu.Unlock()
			if !busy {
				fmt.Fprint(s.cfg.Out, s.promptLabel(useANSIColor(isTTY)))
			}
			v, ok := <-replIn
			return v, ok
		}
		if scanner.Scan() {
			return scanner.Text(), true
		}
		return "", false
	}

	for {
		rawLine, ok := nextLine()
		if !ok || s.runCtx.Err() != nil {
			break
		}
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		activeMu.Lock()
		isActive, errSoFar := active, activeErr
		activeMu.Unlock()
		if errSoFar != nil {
			return errSoFar
		}
		if line == "/quit" || line == "/exit" {
			if isActive {
				s.abortTurn()
				activeWG.Wait()
			}
			break
		}
		if line == "/abort" {
			if isActive {
				s.abortTurn()
			} else {
				fmt.Fprintln(s.cfg.Out, "[chat] no active turn")
			}
			continue
		}
		if isActive {
			if handled, err := s.handleReadOnlySlash(line); handled {
				if err != nil {
					return err
				}
				continue
			}
			if strings.HasPrefix(line, "/") && !strings.HasPrefix(line, "//") {
				fmt.Fprintf(s.cfg.ErrOut, "[chat] wait for turn to finish or /abort before %q\n", line)
				continue
			}
			if strings.HasPrefix(line, "//") {
				line = line[1:]
			}
			p := s.getProc()
			if err := s.appendUserPrompt(p, line); err != nil {
				return err
			}
			_ = p.Run()
			fmt.Fprintln(s.cfg.ErrOut, "[steered]")
			continue
		}
		if strings.HasPrefix(line, "/skill:") {
			expanded, err := compiler.ExpandSkillCommand(s.cfg.WorkDir, "", line)
			if err != nil {
				fmt.Fprintf(s.cfg.ErrOut, "[skill] %v\n", err)
				continue
			}
			line = expanded
		} else if handled, err := s.handleSlash(line); err != nil {
			return err
		} else if handled {
			continue
		}
		if strings.HasPrefix(line, "//") {
			line = line[1:]
		}

		if isTTY {
			activeMu.Lock()
			active = true
			activeMu.Unlock()
			activeWG.Add(1)
			go func(promptLine string) {
				defer activeWG.Done()
				settled := false
				settle := func() {
					if settled {
						return
					}
					settled = true
					activeMu.Lock()
					active = false
					activeMu.Unlock()
				}
				err := s.runPrompt(promptLine, settle)
				settle()
				if err != nil && s.runCtx.Err() == nil {
					fmt.Fprintf(s.cfg.ErrOut, "[chat] turn failed: %v\n", err)
				}
				if s.runCtx.Err() == nil {
					fmt.Fprint(s.cfg.Out, s.promptLabel(useANSIColor(isTTY)))
				}
			}(line)
			continue
		}
		if err := s.runPrompt(line, nil); err != nil {
			if s.runCtx.Err() != nil {
				break
			}
			return err
		}
		if s.runCtx.Err() != nil {
			break
		}
	}

	activeWG.Wait()
	activeMu.Lock()
	turnResultErr := activeErr
	activeMu.Unlock()
	if turnResultErr != nil {
		return turnResultErr
	}
	if isTTY {
		select {
		case err := <-scanErrCh:
			return err
		default:
			return nil
		}
	}
	return scanner.Err()
}

func clipText(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		cut = i
	}
	return s[:cut] + "..."
}

func formatApprovalSummary(input map[string]any) string {
	if len(input) == 0 {
		return ""
	}
	for _, k := range []string{"command", "path", "file_path", "url", "pty_id", "job_id", "prompt"} {
		if v, ok := input[k].(string); ok && strings.TrimSpace(v) != "" {
			return fmt.Sprintf("%s=%q", k, clipText(strings.Join(strings.Fields(strings.TrimSpace(v)), " "), 80))
		}
	}
	if b, err := json.Marshal(input); err == nil {
		return clipText(string(b), 80)
	}
	return ""
}

func (s *chatSession) makeApprover(isTTY bool, scanner *bufio.Scanner, slot *approvalSlot) runtime.ApprovalFunc {
	var mu sync.Mutex
	allowAlways := make(map[string]bool)
	// Scope keys bind shell-like tools to the exact command string, so allowing one
	// command never silently auto-approves unrelated commands in the same shell tool.
	scopeKey := func(call trace.Block) string {
		if cmd, ok := call.Input["command"].(string); ok && strings.TrimSpace(cmd) != "" {
			return call.Name + "\x00cmd:" + strings.TrimSpace(cmd)
		}
		return call.Name + "\x00tool"
	}
	return func(ctx context.Context, call trace.Block) (bool, string) {
		switch call.Name {
		case "read_file", "read", "glob", "grep", "web_fetch", "pty_read":
			return true, ""
		}
		key := scopeKey(call)
		mu.Lock()
		already := allowAlways[key]
		mu.Unlock()
		if already {
			return true, ""
		}
		var replyCh chan string
		if isTTY && slot != nil {
			if ctx.Err() != nil {
				return false, "cancelled"
			}
			replyCh = make(chan string, 1)
			slot.mu.Lock()
			slot.reply = replyCh
			slot.mu.Unlock()
			defer func() {
				slot.mu.Lock()
				if slot.reply == replyCh {
					slot.reply = nil
				}
				slot.mu.Unlock()
			}()
		}
		blockMsg := "allow " + call.Name
		if summary := formatApprovalSummary(call.Input); summary != "" {
			blockMsg = fmt.Sprintf("allow %s (%s)", call.Name, summary)
			fmt.Fprintf(s.cfg.ErrOut, "[approve] allow %s (%s)? [y/n/always]: ", call.Name, summary)
		} else {
			fmt.Fprintf(s.cfg.ErrOut, "[approve] allow %s? [y/n/always]: ", call.Name)
		}
		s.reportStatus("blocked", "permission", blockMsg)
		var ans string
		if isTTY && replyCh != nil {
			select {
			case ans = <-replyCh:
			case <-ctx.Done():
				return false, "cancelled"
			}
		} else {
			if !scanner.Scan() {
				return false, "eof"
			}
			ans = scanner.Text()
		}
		s.reportStatus("working", "", "")
		switch strings.ToLower(strings.TrimSpace(ans)) {
		case "y", "yes":
			return true, ""
		case "a", "always":
			mu.Lock()
			allowAlways[key] = true
			mu.Unlock()
			label := call.Name
			if cmd, ok := call.Input["command"].(string); ok && strings.TrimSpace(cmd) != "" {
				label = call.Name + " " + clipText(strings.TrimSpace(cmd), 80)
			}
			fmt.Fprintf(s.cfg.ErrOut, "[approve] auto-allow for this session only: %s\n", label)
			return true, ""
		default:
			return false, "denied by user"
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

func (s *chatSession) promptLabel(color bool) string {
	branch, leaf := "main", "root"
	if l, err := store.Open(s.cfg.SessionDir); err == nil {
		if b := l.ActiveBranch(); b != "" {
			branch = b
		}
		if lf := l.ActiveLeafID(); lf != "" {
			leaf = lf
			if len(leaf) > 6 {
				leaf = leaf[:6]
			}
		}
		_ = l.Close()
	}
	tag := fmt.Sprintf("[%s@%s]", branch, leaf)
	return styleANSI(color, "2", tag) + " " + styleANSI(color, "31", ">") + " "
}

func (s *chatSession) printSessionBanner() {
	modelDesc := s.cfg.ProfileDir
	if prof, err := store.LoadProfile(s.cfg.ProfileDir); err == nil {
		modelDesc = provider.ParseTransport(prof.RawManifest).Protocol + "/" + prof.Manifest.Provider.Model
	}
	sid, leaf := s.getProc().Status()
	if l, err := store.Open(s.cfg.SessionDir); err == nil {
		path := l.PathToRoot(leaf)
		_ = l.Close()
		if len(path) > 0 {
			fmt.Fprintf(s.cfg.ErrOut, "[resumed] session=%s model=%s entries=%d (type /help for commands)\n", sid, modelDesc, len(path))
			return
		}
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
				fmt.Fprintf(s.cfg.ErrOut, "[call:%s]\n", name)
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
					fmt.Fprintln(s.cfg.ErrOut, "[thinking...]")
				}
			case "text":
				if txt != "" {
					s.streamMu.Lock()
					s.printedText = true
					s.textEndsWithNL = strings.HasSuffix(txt, "\n")
					s.streamMu.Unlock()
					fmt.Fprint(s.cfg.Out, txt)
				}
			}
		},
		OnCheckout: func(branch, leaf string) {
			fmt.Fprintf(s.cfg.Out, "[checkout] branch=%s leaf=%s\n", branch, leaf)
		},
		OnError: func(code, msg string, _ bool) {
			fmt.Fprintf(s.cfg.ErrOut, "[error:%s] %s\n", code, msg)
		},
	})
}

type compactOperator struct {
	cmd    *exec.Cmd
	mu     sync.Mutex
	stdin  io.WriteCloser
	frames chan map[string]any
	pong   chan struct{}
	done   chan struct{}
}

func startCompactOperator(threshold, keepSteps int) *compactOperator {
	if threshold <= 0 {
		return nil
	}
	bin := runtime.FindExtBinary("RELAY_COMPACT", "relay-compact")
	if bin == "" {
		return nil
	}
	cmd := exec.Command(bin, "--threshold", fmt.Sprintf("%d", threshold), "--keep-steps", fmt.Sprintf("%d", keepSteps))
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
		pong:   make(chan struct{}, 4),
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
					select {
					case op.pong <- struct{}{}:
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
	o.feedLine([]byte(`{"type":"ping"}`))
	var out []map[string]any
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case f := <-o.frames:
			out = append(out, f)
		case <-o.pong:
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
