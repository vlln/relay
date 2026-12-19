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
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"relay/ext/compiler"
	"relay/ext/driver"
	"relay/ext/procutil"
	"relay/ext/rpcclient"
	"relay/ext/runtime"
	"relay/ext/provider"
	"relay/ext/store"
	"relay/internal/trace"
)

type ChatConfig struct {
	BinaryPath           string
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
	Prompt               string
	In                   io.Reader
	Out                  io.Writer
	ErrOut               io.Writer
}

type chatSession struct {
	isTTY bool
	cfg       ChatConfig
	keepLast  int
	reg       *runtime.Registry
	compOp    *compactOperator
	approveFn runtime.ApprovalFunc
	runCtx    context.Context
	cancelRun context.CancelFunc

	procMu sync.Mutex
	proc   *rpcclient.Client

	turnMu        sync.Mutex
	turnCancel    context.CancelFunc
	lastAbortAt   time.Time
	toolWG        sync.WaitGroup
	streamMu      sync.Mutex
	printedText   bool
	inThinking    bool
	seenToolCalls map[string]bool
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

	s := &chatSession{
		cfg: cfg, keepLast: keepLast, reg: reg, compOp: compOp,
		runCtx: runCtx, cancelRun: cancelRun,
	}
	proc, err := s.startSessionRPC()
	if err != nil {
		return err
	}
	s.setProc(proc)
	defer func() {
		if p := s.getProc(); p != nil {
			p.Stop()
		}
		releaseHerdrAgent()
	}()
	reportStatus(cfg.Out, "idle")

	if isStdin || cfg.Prompt != "" {
		stopSig := s.watchSignals()
		defer stopSig()
	}

	if cfg.Prompt != "" {
		return s.runPrompt(cfg.Prompt)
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
			releaseHerdrAgent()
			os.Exit(0)
		}
	}()
	return func() { signal.Stop(sigCh) }
}

func (s *chatSession) forkAndRestart(newProfile, newSession string) (store.ForkResult, error) {
	if _, err := store.LoadProfile(newProfile); err != nil {
		return store.ForkResult{}, fmt.Errorf("invalid target profile %s: %w", newProfile, err)
	}
	s.getProc().Stop()
	forkRes, err := store.Fork(s.cfg.SessionDir, newSession, "", newProfile, true)
	if err != nil {
		return store.ForkResult{}, fmt.Errorf("fork failed: %w", err)
	}
	s.cfg.ProfileDir, s.cfg.SessionDir = newProfile, newSession
	if s.compOp != nil {
		s.compOp.stop()
		s.compOp = startCompactOperator(s.cfg.CompactAtInputTokens, s.keepLast)
	}
	nextProc, err := s.startSessionRPC()
	if err != nil {
		return store.ForkResult{}, err
	}
	s.setProc(nextProc)
	reportStatus(s.cfg.Out, "idle")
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
	s.inThinking = false
	s.seenToolCalls = nil
	s.streamMu.Unlock()
}

func (s *chatSession) runPrompt(line string) error {
	s.resetStreamState()
	p := s.getProc()
	if err := s.appendUserPrompt(p, line); err != nil {
		return err
	}
	reportStatus(s.cfg.Out, "working")
	tctx, tcancel := context.WithCancel(s.runCtx)
	s.turnMu.Lock()
	s.turnCancel = tcancel
	s.turnMu.Unlock()

	maxRetries, retryBase, retryMax := (driver.RetryPolicy{
		MaxRetries: s.cfg.MaxRetries,
		BaseDelay:  s.cfg.RetryBaseDelay,
	}).Normalized()

	var turnErr error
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
	if inTok, outTok := p.TakeUsage(); inTok > 0 || outTok > 0 {
		fmt.Fprintf(s.cfg.ErrOut, "[usage] in=%d out=%d\n", inTok, outTok)
	}
	reportStatus(s.cfg.Out, "idle")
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
		fmt.Fprintf(s.cfg.ErrOut, "[tool:%s]\n", calls[0].Name)
	} else {
		names := make([]string, len(calls))
		for i, c := range calls {
			names[i] = c.Name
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
	results, aborted := s.reg.Execute(tctx, calls, s.approveFn, onProgress)
	s.toolWG.Done()
	progMu.Lock()
	if !endsWithNL {
		fmt.Fprintln(s.cfg.ErrOut)
	}
	progMu.Unlock()
	if !aborted {
		byID := make(map[string]string, len(calls))
		for _, c := range calls {
			byID[c.ID] = c.Name
		}
		for _, r := range results {
			if r.IsError {
				firstLine, _, _ := strings.Cut(strings.TrimSpace(r.Content), "\n")
				firstLine = clipText(firstLine, 120)
				fmt.Fprintf(s.cfg.ErrOut, "[tool:%s] error: %s\n", byID[r.ToolUseID], firstLine)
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
	var approvalReqCh chan chan string
	if isTTY {
		replIn = make(chan string)
		scanErrCh = make(chan error, 1)
		approvalReqCh = make(chan chan string, 4)
		go func() {
			defer close(replIn)
			defer close(scanErrCh)
			for scanner.Scan() {
				line := scanner.Text()
				select {
				case replyCh := <-approvalReqCh:
					replyCh <- line
				default:
					select {
					case replIn <- line:
					case <-s.runCtx.Done():
						return
					}
				}
			}
			if err := scanner.Err(); err != nil {
				scanErrCh <- err
			}
		}()
	}

	if strings.EqualFold(strings.TrimSpace(s.cfg.ApproveMode), "ask") {
		s.approveFn = s.makeApprover(isTTY, scanner, approvalReqCh)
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
		if handled, err := s.handleSlash(line); err != nil {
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
				err := s.runPrompt(promptLine)
				activeMu.Lock()
				active = false
				if err != nil && s.runCtx.Err() == nil {
					activeErr = err
				}
				activeMu.Unlock()
				if err == nil && s.runCtx.Err() == nil {
					fmt.Fprint(s.cfg.Out, s.promptLabel(useANSIColor(isTTY)))
				}
			}(line)
			continue
		}
		if err := s.runPrompt(line); err != nil {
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

func clipText(s string, max int) string {
	if len(s) > max {
		return s[:max] + "..."
	}
	return s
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

func (s *chatSession) makeApprover(isTTY bool, scanner *bufio.Scanner, approvalReqCh chan chan string) runtime.ApprovalFunc {
	var mu sync.Mutex
	allowAlways := make(map[string]bool)
	return func(ctx context.Context, call trace.Block) (bool, string) {
		switch call.Name {
		case "read_file", "glob", "grep", "read_skill", "web_fetch", "pty_read":
			return true, ""
		}
		mu.Lock()
		already := allowAlways[call.Name]
		mu.Unlock()
		if already {
			return true, ""
		}
		if summary := formatApprovalSummary(call.Input); summary != "" {
			fmt.Fprintf(s.cfg.ErrOut, "[approve] allow %s (%s)? [y/n/always]: ", call.Name, summary)
		} else {
			fmt.Fprintf(s.cfg.ErrOut, "[approve] allow %s? [y/n/always]: ", call.Name)
		}
		var ans string
		if isTTY {
			replyCh := make(chan string, 1)
			select {
			case approvalReqCh <- replyCh:
			case <-ctx.Done():
				return false, "cancelled"
			}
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
		{"/status", "show session, leaf, profile, compaction settings"},
		{"/sessions", "list saved sessions in the workspace"},
		{"/tree", "show branches and recent entries with HEAD"},
		{"/verify", "check active session branch and entry counts"},
		{"/checkout <id|root>", "move HEAD without copying history"},
		{"/fork <prof> <sess>", "fork trace to a new profile and session"},
		{"/model [proto/]model", "show or switch model on a forked session"},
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
		forkRes, err := s.forkAndRestart(res.OutDir, newSession)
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
			targetPtr = &arg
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
		forkRes, err := s.forkAndRestart(fields[0], fields[1])
		if err != nil {
			fmt.Fprintf(s.cfg.ErrOut, "[fork] error: %v\n", err)
			return true, nil
		}
		fmt.Fprintf(s.cfg.Out, "[forked] session=%s fingerprint=%s boundary=%s\n",
			forkRes.SessionID, forkRes.ProfileFingerprint, forkRes.ForkBoundary)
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
		BinaryPath: s.cfg.BinaryPath,
		ProfileDir: s.cfg.ProfileDir,
		SessionDir: s.cfg.SessionDir,
		Stderr:     s.cfg.ErrOut,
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
			s.streamMu.Unlock()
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
				s.streamMu.Lock()
				s.printedText = true
				s.streamMu.Unlock()
				fmt.Fprint(s.cfg.Out, txt)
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

func reportStatus(out io.Writer, state string) {
	if os.Getenv("RELAY_OSC_STATUS") == "1" && isTTYWriter(out) {
		fmt.Fprintf(out, "\x1b]7501;state=%s:app=relay\x1b\\", state)
	}
	sendHerdrRPC("pane.report_agent", state)
}

func releaseHerdrAgent() { sendHerdrRPC("pane.release_agent", "") }

func sendHerdrRPC(method, state string) {
	sock, paneID := os.Getenv("HERDR_SOCKET_PATH"), os.Getenv("HERDR_PANE_ID")
	if sock == "" || paneID == "" {
		return
	}
	params := map[string]any{"pane_id": paneID, "source": "relay", "agent": "relay"}
	if state != "" {
		params["state"] = state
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
