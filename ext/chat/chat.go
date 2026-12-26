// Package chat implements a ready-to-run interactive CLI Agent composing Layer 0 (`relay rpc`)
// with Layer 1 (`ext/runtime`) over the public RPC JSONL contract (never importing internal/kernel).
package chat

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"relay/ext/compiler"
	"relay/ext/driver"
	"relay/ext/hooks"
	"relay/ext/procutil"
	"relay/ext/provider"
	"relay/ext/rpcclient"
	"relay/ext/runtime"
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
	seenAgentsMu sync.Mutex
	seenAgentsMD map[string]bool
	runCtx       context.Context
	cancelRun    context.CancelFunc

	procMu sync.Mutex
	proc   *rpcclient.Client

	turnMu         sync.Mutex
	turnCancel     context.CancelFunc
	lastAbortAt    time.Time
	toolWG         sync.WaitGroup
	streamMu       sync.Mutex
	printedText    bool
	textEndsWithNL bool
	inThinking     bool
	seenToolCalls  map[string]bool

	herdrMu      sync.Mutex
	herdrWake    chan struct{}
	herdrDone    chan struct{}
	herdrQueue   []herdrEvent
	herdrRelease bool
	herdrClosed  bool
}

type herdrEvent struct {
	method, state, msg, sessionID string
	resumeArgv                    []string
	params                        map[string]any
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
	seenAgents := make(map[string]bool)
	initCtxFiles, _ := compiler.DiscoverContextAndSkills(cfg.WorkDir, "")
	for _, cf := range initCtxFiles {
		if abs, aerr := filepath.Abs(cf); aerr == nil {
			seenAgents[abs] = true
		}
	}
	s := &chatSession{
		cfg: cfg, keepLast: keepLast, reg: reg, compOp: compOp,
		hookRunner: hookRunner, seenAgentsMD: seenAgents,
		runCtx: runCtx, cancelRun: cancelRun,
	}
	s.startHerdrWorker()
	proc, err := s.startSessionRPC()
	if err != nil {
		return err
	}
	s.setProc(proc)
	defer func() {
		if p := s.getProc(); p != nil {
			p.Stop()
		}
		s.releaseHerdr()
	}()
	s.reportStatus("idle", "idle", "", "")

	if isStdin || cfg.Prompt != "" {
		stopSig := s.watchSignals()
		defer stopSig()
	}

	if cfg.Prompt != "" {
		promptText := cfg.Prompt
		if strings.HasPrefix(strings.TrimSpace(promptText), "/skill:") {
			expanded, err := s.expandSkillCommand(strings.TrimSpace(promptText))
			if err != nil {
				return err
			}
			promptText = expanded
		}
		return s.runPrompt(promptText, nil)
	}

	isTTY := isStdin && isTTYWriter(os.Stdin)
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
			s.releaseHerdr()
			os.Exit(0)
		}
	}()
	return func() { signal.Stop(sigCh) }
}

func (s *chatSession) forkAndRestart(newProfile, newSession, newModelSpec string) (store.ForkResult, error) {
	if _, err := store.LoadProfile(newProfile); err != nil {
		return store.ForkResult{}, fmt.Errorf("invalid target profile %s: %w", newProfile, err)
	}
	s.getProc().Stop()
	forkRes, err := store.Fork(s.cfg.SessionDir, newSession, "", newProfile, true)
	if err != nil {
		return store.ForkResult{}, fmt.Errorf("fork failed: %w", err)
	}
	s.cfg.ProfileDir, s.cfg.SessionDir = newProfile, newSession
	if strings.TrimSpace(newModelSpec) != "" {
		s.cfg.ModelSpec = strings.TrimSpace(newModelSpec)
	}
	if s.compOp != nil {
		s.compOp.stop()
		s.compOp = startCompactOperator(s.cfg.CompactAtInputTokens, s.keepLast)
	}
	nextProc, err := s.startSessionRPC()
	if err != nil {
		return store.ForkResult{}, err
	}
	s.setProc(nextProc)
	s.reportStatus("idle", "idle", "", "")
	s.reportHerdrMetadata("", 0, 0)
	return forkRes, nil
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
	s.reportStatus("working", "working", "", "")
	tctx, tcancel := context.WithCancel(s.runCtx)
	s.turnMu.Lock()
	s.turnCancel = tcancel
	s.turnMu.Unlock()

	maxRetries, retryBase, retryMax := (driver.RetryPolicy{
		MaxRetries: s.cfg.MaxRetries,
		BaseDelay:  s.cfg.RetryBaseDelay,
	}).Normalized()

	var turnErr error
	wasAborted := false
	retries := 0
	for {
		p.ClearLastError()
		if err := p.Run(); err != nil {
			turnErr = err
			break
		}
		end := p.WaitTurnEnd()
		if end.Status == "closed" {
			turnErr = fmt.Errorf("relay rpc exited unexpectedly")
			break
		}
		if end.Status == "error" {
			code, retryable, retryAfterMs := p.LastError()
			if retryable && retries < maxRetries {
				delay := driver.RetryDelay(retryBase, retryMax, retries, retryAfterMs)
				if retryAfterMs <= 0 {
					delay += time.Duration(time.Now().UnixNano() % int64(delay/4+1))
				}
				retries++
				fmt.Fprintf(s.cfg.ErrOut, "[retry] code=%s attempt=%d/%d wait=%s\n", code, retries, maxRetries, delay.Round(time.Millisecond))
				if driver.SleepContext(tctx, delay) {
					s.resetStreamState()
					continue
				}
			}
			if end.Error != nil && *end.Error != "" {
				turnErr = fmt.Errorf("%s", *end.Error)
			}
			break
		}
		retries = 0
		if end.Status != "awaiting_tool" {
			s.streamMu.Lock()
			hadText := s.printedText
			s.streamMu.Unlock()
			if hadText {
				fmt.Fprintln(s.cfg.Out)
			}
			if end.Status == "aborted" {
				wasAborted = true
				fmt.Fprintln(s.cfg.ErrOut, "[aborted]")
			}
		}
		if end.Status != "awaiting_tool" || len(end.PendingToolUses) == 0 {
			if end.Status == "completed" {
				s.applyCompactions(p, 200*time.Millisecond)
			}
			break
		}
		aborted, err := s.executeTools(tctx, p, end.PendingToolUses)
		if err != nil || s.runCtx.Err() != nil {
			break
		}
		if aborted {
			wasAborted = true
			fmt.Fprintln(s.cfg.ErrOut, "[aborted]")
			break
		}
		s.applyCompactions(p, 200*time.Millisecond)
		s.resetStreamState()
	}

	s.turnMu.Lock()
	s.turnCancel = nil
	s.turnMu.Unlock()
	tcancel()
	inTok, outTok := p.TakeUsage()
	if inTok > 0 || outTok > 0 {
		fmt.Fprintf(s.cfg.ErrOut, "[usage] in=%d out=%d\n", inTok, outTok)
	}
	if beforeDone != nil {
		beforeDone()
	}
	turnStatus := "completed"
	switch {
	case turnErr != nil:
		turnStatus = "error"
		firstLine, _, _ := strings.Cut(strings.TrimSpace(turnErr.Error()), "\n")
		s.reportStatus("error", "idle", "", firstLine)
		s.reportHerdrError(firstLine, inTok, outTok)
	case wasAborted:
		turnStatus = "aborted"
		s.reportStatus("idle", "idle", "", "")
		s.reportHerdrMetadata("", inTok, outTok)
	default:
		s.reportStatus("done", "idle", "", "")
		s.reportHerdrMetadata("", inTok, outTok)
	}
	_, leaf := p.Status()
	for _, w := range s.hookRunner.RunTurnEnd(s.runCtx, hooks.Event{
		SessionDir:   s.cfg.SessionDir,
		Cwd:          s.workDirAbs(),
		Status:       turnStatus,
		ActiveLeafID: leaf,
	}) {
		fmt.Fprintf(s.cfg.ErrOut, "[hook] %s\n", w)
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

func (s *chatSession) executeTools(tctx context.Context, p *rpcclient.Client, calls []trace.Block) (bool, error) {
	var progMu sync.Mutex
	lastCallID, endsWithNL := calls[0].ID, true
	if len(calls) == 1 {
		fmt.Fprintf(s.cfg.ErrOut, "[tool:%s]\n", formatToolCallSummary(calls[0]))
	} else {
		names := make([]string, len(calls))
		for i, c := range calls {
			names[i] = formatToolCallSummary(c)
		}
		fmt.Fprintf(s.cfg.ErrOut, "[tools: %s]\n", strings.Join(names, ", "))
	}
	onProgress := func(callID, name, chunk string) {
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
	}
	s.toolWG.Add(1)
	results, aborted := s.reg.Execute(tctx, calls, s.effectiveApprover(), onProgress)
	s.toolWG.Done()
	progMu.Lock()
	if !endsWithNL {
		fmt.Fprintln(s.cfg.ErrOut)
	}
	progMu.Unlock()
	if !aborted {
		byID := make(map[string]trace.Block, len(calls))
		for _, c := range calls {
			byID[c.ID] = c
		}
		cwdAbs := s.workDirAbs()
		for i := range results {
			r := &results[i]
			call := byID[r.ToolUseID]
			if r.IsError {
				fmt.Fprintf(s.cfg.ErrOut, "[tool:%s] error: %s\n", call.Name, summarizeToolError(r.Content))
			}
			if extra := s.discoverNestedAgentsMD(call); extra != "" {
				r.Content = strings.TrimRight(r.Content, "\n") + "\n\n" + extra
			}
			for _, w := range s.hookRunner.RunPostToolUse(tctx, hooks.Event{
				SessionDir: s.cfg.SessionDir,
				Cwd:        cwdAbs,
				ToolName:   call.Name,
				ToolInput:  call.Input,
				IsError:    r.IsError,
				Output:     clipText(r.Content, 4096),
			}) {
				fmt.Fprintf(s.cfg.ErrOut, "[hook] %s\n", w)
			}
		}
	}
	if s.runCtx.Err() != nil {
		return aborted, nil
	}
	return aborted, p.AppendTool(results)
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
			expanded, err := s.expandSkillCommand(line)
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
	return func(ctx context.Context, call trace.Block) (bool, string) {
		switch call.Name {
		case "read_file", "read", "glob", "grep", "web_fetch", "pty_read":
			return true, ""
		}
		mu.Lock()
		already := allowAlways[call.Name]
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
		s.reportStatus("blocked", "blocked", "permission", blockMsg)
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
		s.reportStatus("working", "working", "", "")
		switch strings.ToLower(strings.TrimSpace(ans)) {
		case "y", "yes":
			return true, ""
		case "a", "always":
			mu.Lock()
			allowAlways[call.Name] = true
			mu.Unlock()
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

func printHelp(out io.Writer, color bool) {
	rows := [][2]string{
		{"/help", "show this command list"},
		{"/status", "show session, leaf, profile, compaction settings"},
		{"/sessions", "list saved sessions in the workspace"},
		{"/tree", "show branches and recent entries with HEAD"},
		{"/verify", "check active session branch and entry counts"},
		{"/checkout <id|root>", "move HEAD without copying history"},
		{"/fork <prof> <sess>", "fork trace to a new profile and session"},
		{"/split [sess]", "fork session and open in a new split pane (Herdr terminal)"},
		{"/model [proto/]model", "show or switch model on a forked session"},
		{"/skill:<name> [msg]", "explicitly invoke a skill (.agents/skills or .relay/skills)"},
		{"/compact [summary]", "append a manual summary snapshot"},
		{"/clear", "clear screen and reprint session banner"},
		{"/abort", "abort the currently running turn"},
		{"/quit", "exit relay chat"},
	}
	fmt.Fprintln(out, styleANSI(color, "1", "[chat] commands:"))
	for _, r := range rows {
		cmd := fmt.Sprintf("%-22s", r[0])
		fmt.Fprintf(out, "  %s %s\n", styleANSI(color, "1", cmd), styleANSI(color, "2", r[1]))
	}
}

func printQuickVerify(out io.Writer, sessionDir string) {
	l, err := store.Open(sessionDir)
	if err != nil {
		fmt.Fprintf(out, "[verify] error: %v\n", err)
		return
	}
	defer l.Close()
	hdr := l.Header()
	branch, leaf := l.ActiveBranch(), l.ActiveLeafID()
	pathLen := len(l.PathToRoot(leaf))
	shortLeaf := fallbackStr(leaf, "root")
	if len(shortLeaf) > 6 {
		shortLeaf = shortLeaf[:6]
	}
	fmt.Fprintf(out, "[verify] ok  %s@%s  (%d branches, %d entries)\n",
		branch, shortLeaf, len(hdr.Branches), pathLen)
}

func (s *chatSession) handleReadOnlySlash(line string) (bool, error) {
	switch line {
	case "/help":
		printHelp(s.cfg.Out, useANSIColor(s.isTTY))
	case "/sessions":
		printSessions(s.cfg.Out, s.cfg.SessionDir)
	case "/status":
		sid, leaf := s.getProc().Status()
		fmt.Fprintf(s.cfg.Out, "[status] session=%s leaf=%s profile=%s compact_at=%d keep_steps=%d\n",
			sid, leaf, s.cfg.ProfileDir, s.cfg.CompactAtInputTokens, s.keepLast)
	case "/tree":
		printSessionTreeStyled(s.cfg.Out, s.cfg.SessionDir, useANSIColor(s.isTTY))
	case "/verify":
		printQuickVerify(s.cfg.Out, s.cfg.SessionDir)
	case "/clear":
		if s.isTTY {
			fmt.Fprint(s.cfg.Out, "\x1b[2J\x1b[H")
			s.printSessionBanner()
		}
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
		if arg == "" {
			arg = "Manual compaction requested by user."
		}
		_, leaf := s.getProc().Status()
		if err := s.getProc().AppendCompaction(fmt.Sprintf("<runtime kind=\"compaction\">\n%s\n</runtime>", arg), leaf); err != nil {
			fmt.Fprintf(s.cfg.ErrOut, "[compact] error: %v\n", err)
			return true, nil
		}
		fmt.Fprintf(s.cfg.ErrOut, "[compact] first_kept_id=%s\n", leaf)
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
		if len(fields) < 2 {
			fmt.Fprintln(s.cfg.Out, "[chat] usage: /fork <new-profile-dir> <new-session-dir>")
			return true, nil
		}
		forkRes, err := s.forkAndRestart(fields[0], fields[1], "")
		if err != nil {
			fmt.Fprintf(s.cfg.ErrOut, "[fork] error: %v\n", err)
			return true, nil
		}
		fmt.Fprintf(s.cfg.Out, "[forked] session=%s fingerprint=%s boundary=%s\n",
			forkRes.SessionID, forkRes.ProfileFingerprint, forkRes.ForkBoundary)
	case "/split":
		newSess, paneID, err := s.splitInHerdr(arg)
		if err != nil {
			fmt.Fprintf(s.cfg.ErrOut, "[split] error: %v\n", err)
			return true, nil
		}
		fmt.Fprintf(s.cfg.Out, "[split] pane=%s session=%s\n", paneID, newSess)
	default:
		fmt.Fprintf(s.cfg.ErrOut, "[chat] unknown command %q (type /help)\n", line)
	}
	return true, nil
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

var herdrSeq atomic.Int64

func nextHerdrSeq() int64 {
	for {
		prev := herdrSeq.Load()
		next := time.Now().UnixMicro()
		if next <= prev {
			next = prev + 1
		}
		if herdrSeq.CompareAndSwap(prev, next) {
			return next
		}
	}
}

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

func (s *chatSession) herdrSessionArgv(relayBin, sessionDir string) []string {
	if strings.TrimSpace(relayBin) == "" {
		relayBin = "relay"
	}
	sessAbs, err := filepath.Abs(sessionDir)
	if err != nil {
		sessAbs = sessionDir
	}
	argv := []string{relayBin, "chat", "--session", sessAbs}
	if s.cfg.WorkDir != "" {
		if cwdAbs, err := filepath.Abs(s.cfg.WorkDir); err == nil {
			argv = append(argv, "--cwd", cwdAbs)
		}
	}
	if strings.TrimSpace(s.cfg.ModelSpec) != "" {
		argv = append(argv, "--model", strings.TrimSpace(s.cfg.ModelSpec))
	} else if strings.TrimSpace(s.cfg.ProfileDir) != "" {
		if profAbs, err := filepath.Abs(s.cfg.ProfileDir); err == nil {
			argv = append(argv, "--profile", profAbs)
		}
	}
	if strings.TrimSpace(s.cfg.Thinking) != "" {
		argv = append(argv, "--thinking", strings.TrimSpace(s.cfg.Thinking))
	}
	if len(s.cfg.ToolSets) > 0 {
		argv = append(argv, "--tool-sets", strings.Join(s.cfg.ToolSets, ","))
	}
	if strings.TrimSpace(s.cfg.ToolsConfigPath) != "" {
		if toolsAbs, err := filepath.Abs(s.cfg.ToolsConfigPath); err == nil {
			argv = append(argv, "--tools", toolsAbs)
		}
	}
	if strings.EqualFold(strings.TrimSpace(s.cfg.ApproveMode), "ask") {
		argv = append(argv, "--approve", "ask")
	}
	if strings.TrimSpace(s.cfg.DaemonSocket) != "" {
		argv = append(argv, "--daemon", strings.TrimSpace(s.cfg.DaemonSocket))
	}
	if s.cfg.CompactAtInputTokens > 0 {
		argv = append(argv, "--compact-at", strconv.Itoa(s.cfg.CompactAtInputTokens))
	}
	if s.cfg.KeepLastSteps > 0 {
		argv = append(argv, "--keep-steps", strconv.Itoa(s.cfg.KeepLastSteps))
	}
	if s.cfg.ToolTimeout > 0 && s.cfg.ToolTimeout != 60*time.Second {
		argv = append(argv, "--tool-timeout", s.cfg.ToolTimeout.String())
	}
	if s.cfg.MaxRetries != 0 {
		argv = append(argv, "--max-retries", strconv.Itoa(s.cfg.MaxRetries))
	}
	return argv
}

func shellQuoteArg(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func parseHerdrPaneID(raw []byte) string {
	var resp struct {
		PaneID string `json:"pane_id"`
		Pane   struct {
			PaneID string `json:"pane_id"`
		} `json:"pane"`
		Result struct {
			PaneID string `json:"pane_id"`
			Pane   struct {
				PaneID string `json:"pane_id"`
			} `json:"pane"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &resp) != nil {
		return ""
	}
	for _, id := range []string{resp.Result.Pane.PaneID, resp.Result.PaneID, resp.Pane.PaneID, resp.PaneID} {
		if strings.TrimSpace(id) != "" {
			return strings.TrimSpace(id)
		}
	}
	return ""
}

func (s *chatSession) splitInHerdr(targetSession string) (string, string, error) {
	herdrBin := strings.TrimSpace(os.Getenv("HERDR_BIN_PATH"))
	if os.Getenv("HERDR_ENV") != "1" && herdrBin == "" {
		return "", "", fmt.Errorf("not running inside Herdr (HERDR_ENV=1 or HERDR_BIN_PATH required)")
	}
	if herdrBin == "" {
		herdrBin = "herdr"
	}
	newSession := strings.TrimSpace(targetSession)
	if newSession == "" {
		newSession = filepath.Join(filepath.Dir(s.cfg.SessionDir), time.Now().Format("20060102-150405")+"-"+store.NewID()[:4])
	}
	_, statErr := os.Stat(newSession)
	createdNew := os.IsNotExist(statErr)
	if _, err := store.Fork(s.cfg.SessionDir, newSession, "", s.cfg.ProfileDir, true); err != nil {
		return "", "", fmt.Errorf("fork session: %w", err)
	}
	cleanupOnErr := func() {
		if createdNew {
			_ = os.RemoveAll(newSession)
		}
	}
	workDir := s.cfg.WorkDir
	if workDir == "" {
		workDir = "."
	}
	workAbs, err := filepath.Abs(workDir)
	if err != nil {
		workAbs = workDir
	}
	splitOut, err := exec.Command(herdrBin, "pane", "split", "--current", "--direction", "right", "--cwd", workAbs, "--focus").Output()
	if err != nil {
		cleanupOnErr()
		return "", "", fmt.Errorf("herdr pane split: %w", err)
	}
	paneID := parseHerdrPaneID(splitOut)
	if paneID == "" {
		cleanupOnErr()
		return "", "", fmt.Errorf("herdr pane split returned no pane_id: %s", strings.TrimSpace(string(splitOut)))
	}
	relayBin := s.cfg.BinaryPath
	if relayBin == "" {
		if exe, err := os.Executable(); err == nil && exe != "" {
			relayBin = exe
		} else {
			relayBin = "relay"
		}
	}
	argv := s.herdrSessionArgv(relayBin, newSession)
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = shellQuoteArg(a)
	}
	runCmd := strings.Join(quoted, " ") + " && exit"
	if out, err := exec.Command(herdrBin, "pane", "run", paneID, runCmd).CombinedOutput(); err != nil {
		cleanupOnErr()
		return "", "", fmt.Errorf("herdr pane run: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return newSession, paneID, nil
}

func (s *chatSession) herdrResumeArgv() []string {
	if s == nil || s.cfg.SessionDir == "" {
		return nil
	}
	argv := s.herdrSessionArgv("relay", s.cfg.SessionDir)
	if len(argv) > 64 {
		return nil
	}
	totalBytes := 0
	for _, a := range argv {
		if strings.ContainsRune(a, '\'') || strings.ContainsAny(a, "\r\n\x00") {
			return nil
		}
		totalBytes += len(a)
	}
	if totalBytes > 8192 {
		return nil
	}
	return argv
}

func (s *chatSession) startHerdrWorker() {
	if os.Getenv("HERDR_ENV") == "0" || os.Getenv("HERDR_SOCKET_PATH") == "" || os.Getenv("HERDR_PANE_ID") == "" {
		return
	}
	wake := make(chan struct{}, 1)
	done := make(chan struct{})
	s.herdrMu.Lock()
	s.herdrWake = wake
	s.herdrDone = done
	s.herdrMu.Unlock()
	go func() {
		defer close(done)
		for range wake {
			for {
				s.herdrMu.Lock()
				var ev *herdrEvent
				if len(s.herdrQueue) > 0 {
					first := s.herdrQueue[0]
					s.herdrQueue = s.herdrQueue[1:]
					ev = &first
				}
				rel := len(s.herdrQueue) == 0 && ev == nil && s.herdrRelease
				s.herdrMu.Unlock()

				if ev != nil {
					sendHerdrRPC(ev.method, ev.state, ev.msg, ev.sessionID, ev.resumeArgv, ev.params)
					continue
				}
				if rel {
					sendHerdrRPC("pane.release_agent", "", "", "", nil, nil)
					return
				}
				break
			}
		}
	}()
	s.reportHerdrMetadata("", 0, 0)
}

func (s *chatSession) signalHerdrLocked() {
	if s.herdrWake != nil {
		select {
		case s.herdrWake <- struct{}{}:
		default:
		}
	}
}

const maxHerdrQueue = 32

func (s *chatSession) enqueueHerdr(ev herdrEvent) {
	if s == nil {
		return
	}
	s.herdrMu.Lock()
	if s.herdrWake != nil && !s.herdrClosed {
		// Bounded drop-oldest queue: under backpressure, older queued events are dropped so latest state always wins.
		if len(s.herdrQueue) >= maxHerdrQueue {
			s.herdrQueue = s.herdrQueue[1:]
		}
		s.herdrQueue = append(s.herdrQueue, ev)
		s.signalHerdrLocked()
	}
	s.herdrMu.Unlock()
}

func (s *chatSession) reportHerdrMetadata(errLabel string, inTok, outTok int) {
	if s == nil {
		return
	}
	tokens := map[string]string{}
	if s.cfg.SessionDir != "" {
		tokens["session"] = filepath.Base(s.cfg.SessionDir)
	}
	if m := strings.TrimSpace(s.cfg.ModelSpec); m != "" {
		tokens["model"] = m
	} else if s.cfg.ProfileDir != "" {
		if prof, err := store.LoadProfile(s.cfg.ProfileDir); err == nil && prof.Manifest.Provider.Model != "" {
			tokens["model"] = prof.Manifest.Provider.Model
		}
	}
	if inTok > 0 || outTok > 0 {
		tokens["tokens"] = fmt.Sprintf("%d/%d", inTok, outTok)
	}
	params := map[string]any{
		"display_agent": "relay",
		"tokens":        tokens,
	}
	if errLabel != "" {
		params["state_labels"] = map[string]string{"idle": errLabel}
	} else {
		params["state_labels"] = map[string]string{"idle": "idle"}
	}
	s.enqueueHerdr(herdrEvent{
		method: "pane.report_metadata",
		params: params,
	})
}

func (s *chatSession) reportHerdrError(firstLine string, inTok, outTok int) {
	clean := clipText(strings.TrimSpace(strings.ReplaceAll(firstLine, "\n", " ")), 120)
	s.reportHerdrMetadata("error: "+clipText(clean, 60), inTok, outTok)
	s.enqueueHerdr(herdrEvent{
		method: "notification.show",
		params: map[string]any{
			"title":   "relay error",
			"message": clean,
		},
	})
}

func (s *chatSession) reportStatus(oscState, herdrState, kind, msg string) {
	emitOSCStatus(s.cfg.Out, oscState, kind, msg)
	var sessID string
	if s != nil && s.cfg.SessionDir != "" {
		sessID = filepath.Base(s.cfg.SessionDir)
	}
	s.enqueueHerdr(herdrEvent{
		method:     "pane.report_agent",
		state:      herdrState,
		msg:        msg,
		sessionID:  sessID,
		resumeArgv: s.herdrResumeArgv(),
	})
}

func collapseHerdrQueueLatestByMethod(q []herdrEvent) []herdrEvent {
	if len(q) <= 1 {
		return q
	}
	lastIdx := make(map[string]int, 4)
	for i, ev := range q {
		lastIdx[ev.method] = i
	}
	out := make([]herdrEvent, 0, len(lastIdx))
	for i, ev := range q {
		if lastIdx[ev.method] == i {
			out = append(out, ev)
		}
	}
	return out
}

func (s *chatSession) releaseHerdr() {
	if s == nil {
		return
	}
	s.herdrMu.Lock()
	if s.herdrClosed {
		s.herdrMu.Unlock()
		return
	}
	s.herdrClosed = true
	s.herdrRelease = true
	s.herdrQueue = collapseHerdrQueueLatestByMethod(s.herdrQueue)
	s.signalHerdrLocked()
	done := s.herdrDone
	s.herdrMu.Unlock()
	emitOSCStatus(s.cfg.Out, "clear", "", "")
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}
}

func sendHerdrRPC(method, state, msg, sessionID string, resumeArgv []string, extra map[string]any) {
	sock, paneID := os.Getenv("HERDR_SOCKET_PATH"), os.Getenv("HERDR_PANE_ID")
	if sock == "" || paneID == "" {
		return
	}
	params := map[string]any{
		"pane_id": paneID,
		"source":  "relay",
		"agent":   "relay",
		"seq":     nextHerdrSeq(),
	}
	for k, v := range extra {
		params[k] = v
	}
	if state != "" {
		params["state"] = state
	}
	if msg != "" && state == "blocked" {
		params["message"] = clipText(strings.TrimSpace(strings.ReplaceAll(msg, "\n", " ")), 120)
	}
	if sessionID != "" && method == "pane.report_agent" {
		params["agent_session_id"] = sessionID
	}
	if len(resumeArgv) > 0 && method == "pane.report_agent" {
		params["resume_argv"] = resumeArgv
	}
	payload, err := json.Marshal(map[string]any{"id": "relay", "method": method, "params": params})
	if err != nil {
		return
	}
	conn, err := net.DialTimeout("unix", sock, 500*time.Millisecond)
	if err != nil {
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
	_, _ = conn.Write(append(payload, '\n'))
	var buf [256]byte
	_, _ = conn.Read(buf[:])
}

func printSessionTree(out io.Writer, sessionDir string) {
	printSessionTreeStyled(out, sessionDir, false)
}

func printSessionTreeStyled(out io.Writer, sessionDir string, color bool) {
	l, err := store.Open(sessionDir)
	if err != nil {
		fmt.Fprintf(out, "[tree] error: %v\n", err)
		return
	}
	defer l.Close()
	hdr := l.Header()
	activeBranch, activeLeaf := l.ActiveBranch(), l.ActiveLeafID()
	shortActive := fallbackStr(activeLeaf, "root")
	if len(shortActive) > 6 {
		shortActive = shortActive[:6]
	}
	fmt.Fprintf(out, "[tree] session=%s  %s@%s\n", hdr.ID, activeBranch, shortActive)

	branches := make([]string, 0, len(hdr.Branches))
	for b := range hdr.Branches {
		branches = append(branches, b)
	}
	sort.Strings(branches)
	for _, b := range branches {
		meta := hdr.Branches[b]
		mark := " "
		if b == activeBranch {
			mark = styleANSI(color, "31", "*")
		}
		parent := "root"
		if meta.ParentBranch != nil {
			parent = *meta.ParentBranch
			if meta.ParentRecordID != nil {
				parent += "@" + *meta.ParentRecordID
			}
		}
		fmt.Fprintf(out, "  %s %s  (from %s)\n", mark, b, parent)
	}

	path := l.PathToRoot(activeLeaf)
	start := 0
	if len(path) > 12 {
		start = len(path) - 12
		fmt.Fprintf(out, "  ... (%d earlier entries)\n", start)
	}
	for _, e := range path[start:] {
		head := ""
		if e.ID == activeLeaf {
			head = styleANSI(color, "31", " <- HEAD")
		}
		preview := ""
		if e.Type == trace.TypeCompaction {
			preview = strings.ReplaceAll(strings.TrimSpace(e.Summary), "\n", " ")
		} else {
			for _, blk := range e.Content {
				if blk.Type == trace.BlockText && strings.TrimSpace(blk.Text) != "" {
					preview = strings.ReplaceAll(strings.TrimSpace(blk.Text), "\n", " ")
					break
				}
				if blk.Type == trace.BlockToolUse {
					preview = fmt.Sprintf("tool_use(%s)", blk.Name)
					break
				}
			}
		}
		preview = clipText(preview, 60)
		shortID := e.ID
		if len(shortID) > 6 {
			shortID = shortID[:6]
		}
		role := "asst"
		switch {
		case e.Type == trace.TypeCompaction:
			role = "comp"
		case e.Source == "user":
			role = "user"
		case e.Source == "tool":
			role = "tool"
			if preview == "" {
				preview = "(result)"
			}
		case strings.HasPrefix(preview, "tool_use(") && strings.HasSuffix(preview, ")"):
			role = "call"
			preview = strings.TrimSuffix(strings.TrimPrefix(preview, "tool_use("), ")")
		}
		fmt.Fprintf(out, "  %s  %-4s  %s%s\n", styleANSI(color, "2", shortID), styleANSI(color, "2", role), preview, head)
	}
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
	fmt.Fprintf(out, "[sessions] root=%s\n", root)
	for _, it := range items {
		mark := " "
		if absDir, _ := filepath.Abs(it.Path); absDir == curAbs {
			mark = "*"
		}
		fmt.Fprintf(out, "  %s %s (%s)\n", mark, it.Name, it.ModTime.Format("2006-01-02 15:04:05"))
	}
}

func fallbackStr(v, def string) string {
	if v != "" {
		return v
	}
	return def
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

func (s *chatSession) effectiveApprover() runtime.ApprovalFunc {
	hasHook := s.hookRunner != nil && s.hookRunner.HasPreToolUse()
	if !hasHook {
		return s.approveFn
	}
	return func(ctx context.Context, call trace.Block) (bool, string) {
		ok, reason := s.hookRunner.RunPreToolUse(ctx, hooks.Event{
			SessionDir: s.cfg.SessionDir,
			Cwd:        s.workDirAbs(),
			ToolName:   call.Name,
			ToolInput:  call.Input,
		})
		if !ok {
			return false, reason
		}
		if s.approveFn != nil {
			return s.approveFn(ctx, call)
		}
		return true, ""
	}
}

func (s *chatSession) expandSkillCommand(line string) (string, error) {
	rest := strings.TrimPrefix(strings.TrimSpace(line), "/skill:")
	name, args, _ := strings.Cut(rest, " ")
	name = strings.TrimSpace(name)
	args = strings.TrimSpace(args)
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("invalid skill name %q (usage: /skill:<name> [message])", name)
	}
	_, dirs := compiler.DiscoverContextAndSkills(s.cfg.WorkDir, "")

	// dirs is ordered lowest-to-highest priority (global -> project); scan in reverse so project overrides global.
	for i := len(dirs) - 1; i >= 0; i-- {
		skillPath := filepath.Join(dirs[i], name, "SKILL.md")
		b, err := os.ReadFile(skillPath)
		if err != nil {
			continue
		}
		out := fmt.Sprintf("<skill name=%q>\n%s\n</skill>", name, strings.TrimSpace(string(b)))
		if args != "" {
			out += "\n\n" + args
		}
		return out, nil
	}
	avail := listAvailableSkills(dirs)
	if len(avail) > 0 {
		return "", fmt.Errorf("skill %q not found (available: %s)", name, strings.Join(avail, ", "))
	}
	return "", fmt.Errorf("skill %q not found (no skills found in .agents/skills or .relay/skills)", name)
}

func isSkillDirEntry(parent string, ent os.DirEntry) bool {
	if ent.IsDir() {
		return true
	}
	if ent.Type()&os.ModeSymlink != 0 {
		if info, err := os.Stat(filepath.Join(parent, ent.Name())); err == nil && info.IsDir() {
			return true
		}
	}
	return false
}

func listAvailableSkills(dirs []string) []string {
	seen := make(map[string]bool)
	var names []string
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if !isSkillDirEntry(dir, ent) || seen[ent.Name()] {
				continue
			}
			if _, err := os.Stat(filepath.Join(dir, ent.Name(), "SKILL.md")); err == nil {
				seen[ent.Name()] = true
				names = append(names, ent.Name())
			}
		}
	}
	sort.Strings(names)
	return names
}

func (s *chatSession) discoverNestedAgentsMD(call trace.Block) string {
	switch call.Name {
	case "read", "read_file", "edit", "edit_file", "write", "write_file":
	default:
		return ""
	}
	var rawPath string
	for _, k := range []string{"path", "file_path"} {
		if v, ok := call.Input[k].(string); ok && strings.TrimSpace(v) != "" {
			rawPath = strings.TrimSpace(v)
			break
		}
	}
	if rawPath == "" {
		return ""
	}
	rootAbs := s.workDirAbs()
	target := rawPath
	if !filepath.IsAbs(target) {
		target = filepath.Join(rootAbs, target)
	}
	target = filepath.Clean(target)
	dir := filepath.Dir(target)
	relDir, err := filepath.Rel(rootAbs, dir)
	if err != nil || relDir == "." || relDir == ".." || strings.HasPrefix(relDir, ".."+string(filepath.Separator)) {
		return ""
	}

	var chain []string
	for cur := dir; ; {
		if cur == rootAbs {
			break
		}
		chain = append(chain, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	var blocks []string
	for i := len(chain) - 1; i >= 0; i-- {
		cand := filepath.Join(chain[i], "AGENTS.md")
		s.seenAgentsMu.Lock()
		already := s.seenAgentsMD[cand]
		s.seenAgentsMu.Unlock()
		if already {
			continue
		}
		info, err := os.Stat(cand)
		if err != nil || info.IsDir() {
			continue
		}
		b, err := os.ReadFile(cand)
		if err != nil {
			continue
		}
		s.seenAgentsMu.Lock()
		s.seenAgentsMD[cand] = true
		s.seenAgentsMu.Unlock()
		text := strings.TrimSpace(string(b))
		if text == "" {
			continue
		}
		if len(text) > 32*1024 {
			text = text[:32*1024] + "\n... (truncated)"
		}
		relFile, err := filepath.Rel(rootAbs, cand)
		if err != nil {
			relFile = cand
		}
		blocks = append(blocks, fmt.Sprintf("<nested-context file=%q>\n%s\n</nested-context>", filepath.ToSlash(relFile), text))
	}
	return strings.Join(blocks, "\n\n")
}
