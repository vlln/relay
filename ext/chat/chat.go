// Package cli implements a ready-to-run interactive CLI Agent composing Layer 0 (`relay rpc`)
// with Layer 1 (`internal/runtime`) over the public RPC JSONL contract (never importing internal/kernel).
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
	"relay/ext/procutil"
	"relay/ext/rpcclient"
	"relay/ext/runtime"
	"relay/internal/profile"
	"relay/internal/trace"
)

type ChatConfig struct {
	BinaryPath      string
	ProfileDir      string
	SessionDir      string
	ToolsConfigPath string
	WorkDir         string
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

// RunChat runs an interactive REPL (or single-shot `-p` prompt) driving `relay rpc` (Layer 0)
// + `internal/runtime` (Layer 1). Supports `/checkout <id>` and `/fork <new-profile-dir> <new-session-dir>`.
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

	reg := runtime.NewRegistry()
	toolTimeout := cfg.ToolTimeout
	if toolTimeout <= 0 {
		toolTimeout = 60 * time.Second
	}
	reg.RegisterDefaults(toolTimeout, cfg.ProfileDir, cfg.WorkDir, cfg.BinaryPath)
	if cfg.ToolsConfigPath != "" {
		if err := reg.LoadExternalFile(cfg.ToolsConfigPath); err != nil {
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
	proc, err := startRPC(cfg.BinaryPath, cfg.ProfileDir, cfg.SessionDir, cfg.Out, cfg.ErrOut, compOp)
	if err != nil {
		return err
	}
	var procMu sync.Mutex
	getProc := func() *rpcclient.Client {
		procMu.Lock()
		defer procMu.Unlock()
		return proc
	}
	setProc := func(p *rpcclient.Client) {
		procMu.Lock()
		proc = p
		procMu.Unlock()
	}
	defer func() {
		if p := getProc(); p != nil {
			p.Stop()
		}
		releaseHerdrAgent()
	}()
	reportStatus(cfg.Out, "idle")

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()

	var turnMu sync.Mutex
	var turnCancel context.CancelFunc
	var lastAbortAt time.Time
	var toolWG sync.WaitGroup

	abortActiveTurn := func() {
		turnMu.Lock()
		tc := turnCancel
		turnMu.Unlock()
		if tc != nil {
			tc()
		}
		if p := getProc(); p != nil {
			_ = p.Send(map[string]any{"type": "abort"})
		}
	}

	if isStdin || cfg.Prompt != "" {
		sigCh := make(chan os.Signal, 2)
		sigs := append([]os.Signal{os.Interrupt}, shutdownSignals...)
		signal.Notify(sigCh, sigs...)
		defer signal.Stop(sigCh)
		go func() {
			for sig := range sigCh {
				if sig == os.Interrupt && cfg.Prompt == "" {
					turnMu.Lock()
					tc := turnCancel
					if tc != nil {
						lastAbortAt = time.Now()
					}
					recentAbort := time.Since(lastAbortAt) < time.Second
					turnMu.Unlock()
					if tc != nil {
						// Cancel active turn/tool (LSP soft cancel or bash process group kill) without exiting REPL.
						tc()
						if p := getProc(); p != nil {
							_ = p.Send(map[string]any{"type": "abort"})
						}
						continue
					}
					if recentAbort {
						// Absorb panic double-tap Ctrl-C immediately after cancelling a turn.
						continue
					}
				}
				// Fatal shutdown signal (SIGHUP from PTY close / SIGTERM / idle or -p SIGINT):
				// cancel all active tool executions, wait for process-group cleanup, then exit cleanly.
				cancelRun()
				toolWG.Wait()
				reg.Close()
				if p := getProc(); p != nil {
					p.Stop()
				}
				releaseHerdrAgent()
				os.Exit(0)
			}
		}()
	}

	var approveFn runtime.ApprovalFunc
	appendUserPrompt := func(p *rpcclient.Client, line string) error {
		blocks := expandPromptRefs(line, cfg.WorkDir)
		if len(blocks) > 1 {
			return p.AppendBlocks(blocks)
		}
		return p.AppendUser(line)
	}

	runPrompt := func(line string) error {
		p := getProc()
		if err := appendUserPrompt(p, line); err != nil {
			return err
		}
		reportStatus(cfg.Out, "working")
		tctx, tcancel := context.WithCancel(runCtx)
		turnMu.Lock()
		turnCancel = tcancel
		turnMu.Unlock()

		maxRetries := cfg.MaxRetries
		if maxRetries == 0 {
			maxRetries = 3
		} else if maxRetries < 0 {
			maxRetries = 0
		}
		retryBase := cfg.RetryBaseDelay
		if retryBase <= 0 {
			retryBase = 500 * time.Millisecond
		}

		var turnErr error
		retries := 0
		for {
			p.ClearLastError()
			if err := p.Send(map[string]any{"type": "run"}); err != nil {
				turnErr = err
				break
			}
			end := p.WaitTurnEnd()
			if end.Status == "closed" {
				turnErr = fmt.Errorf("relay rpc exited unexpectedly")
				break
			}
			if end.Status == "error" {
				code, retryable := p.LastError()
				if retryable && retries < maxRetries {
					delay := retryBase << retries
					if delay > 30*time.Second {
						delay = 30 * time.Second
					}
					delay += time.Duration(time.Now().UnixNano() % int64(delay/4+1))
					retries++
					fmt.Fprintf(cfg.ErrOut, "[retry] code=%s attempt=%d/%d wait=%s\n", code, retries, maxRetries, delay.Round(time.Millisecond))
					timer := time.NewTimer(delay)
					select {
					case <-timer.C:
						continue
					case <-tctx.Done():
						timer.Stop()
						break
					}
				}
				if end.Error != nil && *end.Error != "" {
					turnErr = fmt.Errorf("%s", *end.Error)
				}
				break
			}
			retries = 0
			if end.Status != "awaiting_tool" {
				fmt.Fprintln(cfg.Out)
				if end.Status == "aborted" {
					fmt.Fprintln(cfg.ErrOut, "[aborted]")
				}
			}
			if end.Status != "awaiting_tool" || len(end.PendingToolUses) == 0 {
				if end.Status == "completed" && compOp != nil {
					for _, frame := range compOp.drainFrames(25 * time.Millisecond) {
						if err := p.Send(frame); err == nil {
							fmt.Fprintf(cfg.ErrOut, "[compact] first_kept_id=%v\n", frame["first_kept_id"])
						}
					}
				}
				break
			}
			var progMu sync.Mutex
			lastCallID := ""
			endsWithNL := true
			if len(end.PendingToolUses) > 0 {
				first := end.PendingToolUses[0]
				fmt.Fprintf(cfg.ErrOut, "[tool:%s]\n", first.Name)
				lastCallID = first.ID
			}
			onProgress := func(callID, name, chunk string) {
				if chunk == "" {
					return
				}
				progMu.Lock()
				defer progMu.Unlock()
				if callID != lastCallID {
					if !endsWithNL {
						fmt.Fprintln(cfg.ErrOut)
					}
					fmt.Fprintf(cfg.ErrOut, "[tool:%s]\n", name)
					lastCallID = callID
				}
				fmt.Fprint(cfg.ErrOut, chunk)
				endsWithNL = strings.HasSuffix(chunk, "\n")
			}
			toolWG.Add(1)
			results, aborted := reg.Execute(tctx, end.PendingToolUses, approveFn, onProgress)
			toolWG.Done()
			progMu.Lock()
			if !endsWithNL {
				fmt.Fprintln(cfg.ErrOut)
			}
			progMu.Unlock()
			if runCtx.Err() != nil {
				break
			}
			if err := p.Send(map[string]any{"type": "append", "source": "tool", "content": results}); err != nil {
				break
			}
			if aborted {
				fmt.Fprintln(cfg.ErrOut, "[aborted]")
				break
			}
		}

		turnMu.Lock()
		turnCancel = nil
		turnMu.Unlock()
		tcancel()
		if inTok, outTok := p.TakeUsage(); inTok > 0 || outTok > 0 {
			fmt.Fprintf(cfg.ErrOut, "[usage] in=%d out=%d\n", inTok, outTok)
		}
		reportStatus(cfg.Out, "idle")
		return turnErr
	}

	if cfg.Prompt != "" {
		return runPrompt(cfg.Prompt)
	}

	isTTY := false
	if isStdin {
		if st, err := os.Stdin.Stat(); err == nil && (st.Mode()&os.ModeCharDevice) != 0 {
			isTTY = true
		}
	}

	scanner := bufio.NewScanner(cfg.In)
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
					case <-runCtx.Done():
						return
					}
				}
			}
			if err := scanner.Err(); err != nil {
				scanErrCh <- err
			}
		}()
	}

	var allowAlwaysMu sync.Mutex
	allowAlways := make(map[string]bool)
	if strings.EqualFold(strings.TrimSpace(cfg.ApproveMode), "ask") {
		approveFn = func(ctx context.Context, call trace.Block) (bool, string) {
			switch call.Name {
			case "read_file", "glob", "grep", "read_skill", "web_fetch", "pty_read":
				return true, ""
			}
			allowAlwaysMu.Lock()
			already := allowAlways[call.Name]
			allowAlwaysMu.Unlock()
			if already {
				return true, ""
			}
			fmt.Fprintf(cfg.ErrOut, "[approve] allow %s? [y/n/always]: ", call.Name)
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
				allowAlwaysMu.Lock()
				allowAlways[call.Name] = true
				allowAlwaysMu.Unlock()
				return true, ""
			default:
				return false, "denied by user"
			}
		}
	}

	var activeWG sync.WaitGroup
	var activeMu sync.Mutex
	active := false
	var activeErr error

	nextLine := func() (string, bool) {
		if isTTY {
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
		if !ok {
			break
		}
		if runCtx.Err() != nil {
			break
		}
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		activeMu.Lock()
		isActive := active
		errSoFar := activeErr
		activeMu.Unlock()
		if errSoFar != nil {
			return errSoFar
		}
		if line == "/quit" || line == "/exit" {
			if isActive {
				abortActiveTurn()
				activeWG.Wait()
			}
			break
		}
		if line == "/abort" {
			if isActive {
				abortActiveTurn()
			} else {
				fmt.Fprintln(cfg.Out, "[chat] no active turn")
			}
			continue
		}
		if isActive {
			// Mid-turn steering: queue directly into Layer 0's Mailbox.
			p := getProc()
			if err := appendUserPrompt(p, line); err != nil {
				return err
			}
			_ = p.Send(map[string]any{"type": "run"})
			fmt.Fprintln(cfg.ErrOut, "[steered]")
			continue
		}
		if line == "/help" {
			fmt.Fprintln(cfg.Out, "[chat] commands: /help, /status, /sessions, /model [protocol/]model, /tree, /compact [summary], /checkout <id|root>, /fork <profile-dir> <session-dir>, /abort, /quit")
			continue
		}
		if line == "/sessions" {
			printSessions(cfg.Out, cfg.SessionDir)
			continue
		}
		if line == "/model" || strings.HasPrefix(line, "/model ") {
			spec := strings.TrimSpace(strings.TrimPrefix(line, "/model"))
			if spec == "" {
				if curProf, err := profile.Load(cfg.ProfileDir); err == nil {
					fmt.Fprintf(cfg.Out, "[model] current=%s/%s\n", curProf.Manifest.Provider.Protocol, curProf.Manifest.Provider.Model)
				} else {
					fmt.Fprintf(cfg.Out, "[model] error: %v\n", err)
				}
				continue
			}
			baseDir := cfg.WorkDir
			if baseDir == "" {
				baseDir = "."
			}
			cacheRoot := filepath.Join(baseDir, ".relay", "profiles")
			res, err := compiler.DeriveModelProfile(cfg.ProfileDir, spec, cacheRoot, "")
			if err != nil {
				fmt.Fprintf(cfg.Out, "[model] error: %v\n", err)
				continue
			}
			newSession := filepath.Join(filepath.Dir(cfg.SessionDir), time.Now().Format("20060102-150405.000")+"-model")
			getProc().Stop()
			forkRes, err := trace.Fork(cfg.SessionDir, newSession, "", res.OutDir, true)
			if err != nil {
				return fmt.Errorf("model switch fork failed: %w", err)
			}
			cfg.ProfileDir = res.OutDir
			cfg.SessionDir = newSession
			nextProc, err := startRPC(cfg.BinaryPath, cfg.ProfileDir, cfg.SessionDir, cfg.Out, cfg.ErrOut, compOp)
			if err != nil {
				return err
			}
			setProc(nextProc)
			fmt.Fprintf(cfg.Out, "[model] switched=%s session=%s fingerprint=%s\n", spec, forkRes.SessionID, forkRes.ProfileFingerprint)
			reportStatus(cfg.Out, "idle")
			continue
		}
		if line == "/status" {
			sid, leaf := getProc().Status()
			fmt.Fprintf(cfg.Out, "[status] session=%s leaf=%s profile=%s compact_at=%d keep_steps=%d\n",
				sid, leaf, cfg.ProfileDir, cfg.CompactAtInputTokens, keepLast)
			continue
		}
		if line == "/tree" {
			printSessionTree(cfg.Out, cfg.SessionDir)
			continue
		}
		if line == "/compact" || strings.HasPrefix(line, "/compact ") {
			sum := strings.TrimSpace(strings.TrimPrefix(line, "/compact"))
			if sum == "" {
				sum = "Manual compaction requested by user."
			}
			_, leaf := getProc().Status()
			frame := map[string]any{
				"type":    "append",
				"kind":    "compaction",
				"summary": fmt.Sprintf("<runtime kind=\"compaction\">\n%s\n</runtime>", sum),
			}
			if leaf != "" && leaf != "root" {
				frame["first_kept_id"] = leaf
			}
			if err := getProc().Send(frame); err != nil {
				return err
			}
			fmt.Fprintf(cfg.ErrOut, "[compact] first_kept_id=%s\n", leaf)
			continue
		}
		if strings.HasPrefix(line, "/checkout ") {
			target := strings.TrimSpace(strings.TrimPrefix(line, "/checkout "))
			var targetPtr *string
			if target != "" && target != "root" {
				targetPtr = &target
			}
			if err := getProc().Send(map[string]any{"type": "checkout", "target_id": targetPtr}); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, "/fork ") {
			fields := strings.Fields(strings.TrimPrefix(line, "/fork "))
			if len(fields) < 2 {
				fmt.Fprintln(cfg.Out, "[chat] usage: /fork <new-profile-dir> <new-session-dir>")
				continue
			}
			newProfile, newSession := fields[0], fields[1]
			getProc().Stop()
			res, err := trace.Fork(cfg.SessionDir, newSession, "", newProfile, true)
			if err != nil {
				return fmt.Errorf("fork failed: %w", err)
			}
			fmt.Fprintf(cfg.Out, "[forked] session=%s fingerprint=%s boundary=%s\n",
				res.SessionID, res.ProfileFingerprint, res.ForkBoundary)
			cfg.ProfileDir = newProfile
			cfg.SessionDir = newSession
			nextProc, err := startRPC(cfg.BinaryPath, cfg.ProfileDir, cfg.SessionDir, cfg.Out, cfg.ErrOut, compOp)
			if err != nil {
				return err
			}
			setProc(nextProc)
			reportStatus(cfg.Out, "idle")
			continue
		}

		if isTTY {
			activeMu.Lock()
			active = true
			activeMu.Unlock()
			activeWG.Add(1)
			go func(promptLine string) {
				defer activeWG.Done()
				err := runPrompt(promptLine)
				activeMu.Lock()
				active = false
				if err != nil && runCtx.Err() == nil {
					activeErr = err
				}
				activeMu.Unlock()
			}(line)
			continue
		}

		if err := runPrompt(line); err != nil {
			if runCtx.Err() != nil {
				break
			}
			return err
		}
		if runCtx.Err() != nil {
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
		return <-scanErrCh
	}
	return scanner.Err()
}

func startRPC(binPath, profileDir, sessionDir string, out, errOut io.Writer, compOp *compactOperator) (*rpcclient.Client, error) {
	return rpcclient.Start(rpcclient.Config{
		BinaryPath: binPath,
		ProfileDir: profileDir,
		SessionDir: sessionDir,
		Stderr:     errOut,
		OnReady: func(pts []any) {
			fmt.Fprintf(errOut, "[chat] session has %d unresolved tool_use block(s) from prior run\n", len(pts))
		},
		OnTrace: func(raw []byte) {
			if compOp != nil {
				compOp.feedLine(raw)
			}
		},
		OnDelta: func(blockType, txt string) {
			if blockType == "text" {
				fmt.Fprint(out, txt)
			}
		},
		OnCheckout: func(branch, leaf string) {
			fmt.Fprintf(out, "[checkout] branch=%s leaf=%s\n", branch, leaf)
		},
		OnError: func(code, msg string, _ bool) {
			fmt.Fprintf(errOut, "[error:%s] %s\n", code, msg)
		},
	})
}

type compactOperator struct {
	cmd    *exec.Cmd
	mu     sync.Mutex
	stdin  io.WriteCloser
	frames chan map[string]any
	done   chan struct{}
}

func startCompactOperator(threshold, keepSteps int) *compactOperator {
	if threshold <= 0 {
		return nil
	}
	bin := os.Getenv("RELAY_COMPACT")
	if bin == "" {
		if exe, err := os.Executable(); err == nil {
			cand := filepath.Join(filepath.Dir(exe), "relay-compact")
			if _, err := os.Stat(cand); err == nil {
				bin = cand
			}
		}
	}
	if bin == "" {
		if _, err := os.Stat(filepath.Join("bin", "relay-compact")); err == nil {
			bin = filepath.Join("bin", "relay-compact")
		} else if p, err := exec.LookPath("relay-compact"); err == nil {
			bin = p
		}
	}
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
		done:   make(chan struct{}),
	}
	go func() {
		defer close(op.done)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for sc.Scan() {
			var frame map[string]any
			if json.Unmarshal(sc.Bytes(), &frame) == nil {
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
	var out []map[string]any
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case f := <-o.frames:
			out = append(out, f)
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
	sendHerdrRPC("pane.report_agent", map[string]any{
		"source": "relay",
		"agent":  "relay",
		"state":  state,
	})
}

func releaseHerdrAgent() {
	sendHerdrRPC("pane.release_agent", map[string]any{
		"source": "relay",
		"agent":  "relay",
	})
}

func sendHerdrRPC(method string, params map[string]any) {
	sock := os.Getenv("HERDR_SOCKET_PATH")
	paneID := os.Getenv("HERDR_PANE_ID")
	if sock == "" || paneID == "" {
		return
	}
	params["pane_id"] = paneID
	payload, err := json.Marshal(map[string]any{
		"id":     "relay",
		"method": method,
		"params": params,
	})
	if err != nil {
		return
	}
	payload = append(payload, '\n')
	conn, err := net.DialTimeout("unix", sock, 500*time.Millisecond)
	if err != nil {
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
	_, _ = conn.Write(payload)
	var buf [256]byte
	_, _ = conn.Read(buf[:])
}

func printSessionTree(out io.Writer, sessionDir string) {
	l, err := trace.Open(sessionDir)
	if err != nil {
		fmt.Fprintf(out, "[tree] error: %v\n", err)
		return
	}
	hdr := l.Header()
	activeBranch := l.ActiveBranch()
	activeLeaf := l.ActiveLeafID()
	leafLabel := activeLeaf
	if leafLabel == "" {
		leafLabel = "root"
	}
	fmt.Fprintf(out, "[tree] session=%s active_branch=%s active_leaf=%s\n", hdr.ID, activeBranch, leafLabel)

	branches := make([]string, 0, len(hdr.Branches))
	for b := range hdr.Branches {
		branches = append(branches, b)
	}
	sort.Strings(branches)
	for _, b := range branches {
		meta := hdr.Branches[b]
		mark := " "
		if b == activeBranch {
			mark = "*"
		}
		parent := "root"
		if meta.ParentBranch != nil {
			parent = *meta.ParentBranch
			if meta.ParentRecordID != nil {
				parent += "@" + *meta.ParentRecordID
			}
		}
		fmt.Fprintf(out, "  %s branch %s (from %s)\n", mark, b, parent)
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
			head = " <- HEAD"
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
		if len(preview) > 60 {
			preview = preview[:60] + "..."
		}
		srcTag := e.Type
		if e.Source != "" {
			srcTag += ":" + e.Source
		}
		fmt.Fprintf(out, "  [%s] (%s) %s%s\n", e.ID, srcTag, preview, head)
	}
}

func expandPromptRefs(line, workDir string) []trace.Block {
	blocks := []trace.Block{{Type: trace.BlockText, Text: line}}
	if workDir == "" {
		workDir = "."
	}
	seen := make(map[string]bool)
	for _, tok := range strings.Fields(line) {
		if !strings.HasPrefix(tok, "@") || len(tok) < 2 {
			continue
		}
		cand := strings.Trim(tok[1:], `"'`)
		if cand == "" || seen[cand] {
			continue
		}
		resolved := cand
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(workDir, cand)
		}
		info, err := os.Stat(resolved)
		if err != nil || info.IsDir() {
			continue
		}
		seen[cand] = true
		ext := strings.ToLower(filepath.Ext(resolved))
		var mime string
		switch ext {
		case ".png":
			mime = "image/png"
		case ".jpg", ".jpeg":
			mime = "image/jpeg"
		case ".webp":
			mime = "image/webp"
		case ".gif":
			mime = "image/gif"
		}
		const maxImageBytes = 10 * 1024 * 1024
		const maxInlineTextBytes = 64 * 1024
		if mime != "" {
			if info.Size() > maxImageBytes {
				blocks = append(blocks, trace.Block{
					Type: trace.BlockText,
					Text: fmt.Sprintf("<file path=%q size=%d omitted=\"image exceeds 10MiB\" />", cand, info.Size()),
				})
				continue
			}
			data, err := os.ReadFile(resolved)
			if err != nil {
				continue
			}
			blocks = append(blocks, trace.Block{
				Type:      trace.BlockMedia,
				MediaType: mime,
				Data:      base64.StdEncoding.EncodeToString(data),
				Label:     cand,
			})
			continue
		}
		if info.Size() > maxInlineTextBytes {
			blocks = append(blocks, trace.Block{
				Type: trace.BlockText,
				Text: fmt.Sprintf("<file path=%q size=%d omitted=\"exceeds 64KiB; use read_file\" />", cand, info.Size()),
			})
			continue
		}
		data, err := os.ReadFile(resolved)
		if err != nil {
			continue
		}
		if !utf8.Valid(data) {
			blocks = append(blocks, trace.Block{
				Type: trace.BlockText,
				Text: fmt.Sprintf("<file path=%q size=%d omitted=\"binary file\" />", cand, len(data)),
			})
			continue
		}
		blocks = append(blocks, trace.Block{
			Type: trace.BlockText,
			Text: fmt.Sprintf("<file path=%q>\n%s\n</file>", cand, string(data)),
		})
	}
	return blocks
}

func printSessions(out io.Writer, currentSessionDir string) {
	root := filepath.Dir(currentSessionDir)
	curAbs, _ := filepath.Abs(currentSessionDir)
	entries, err := os.ReadDir(root)
	if err != nil {
		fmt.Fprintf(out, "[sessions] none (%v)\n", err)
		return
	}
	type sessItem struct {
		name    string
		modTime time.Time
		active  bool
	}
	var items []sessItem
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		dir := filepath.Join(root, ent.Name())
		var st os.FileInfo
		if s, err := os.Stat(filepath.Join(dir, "manifest.json")); err == nil {
			st = s
		} else if s, err := os.Stat(filepath.Join(dir, "records")); err == nil {
			st = s
		} else {
			continue
		}
		absDir, _ := filepath.Abs(dir)
		items = append(items, sessItem{
			name:    ent.Name(),
			modTime: st.ModTime(),
			active:  absDir == curAbs,
		})
	}
	if len(items) == 0 {
		fmt.Fprintf(out, "[sessions] none in %s\n", root)
		return
	}
	sort.Slice(items, func(i, j int) bool { return items[i].modTime.After(items[j].modTime) })
	fmt.Fprintf(out, "[sessions] root=%s\n", root)
	for _, it := range items {
		mark := " "
		if it.active {
			mark = "*"
		}
		fmt.Fprintf(out, "  %s %s (%s)\n", mark, it.name, it.modTime.Format("2006-01-02 15:04:05"))
	}
}
