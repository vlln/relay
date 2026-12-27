package chat

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"

	"relay/ext/compiler"
	"relay/ext/runtime"
	"relay/internal/trace"
)

func (s *chatSession) runREPL(isTTY bool, lineEd *lineEditor) error {
	scanner := bufio.NewScanner(s.cfg.In)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)

	var activeWG sync.WaitGroup
	var activeMu sync.Mutex
	active := false
	var activeErr error

	s.isTTY = isTTY
	s.lineEd = lineEd
	if useANSIColor(isTTY) {
		colsFn := func() int {
			if lineEd != nil && lineEd.widthFn != nil {
				return lineEd.widthFn()
			}
			return 80
		}
		s.ui = NewTTYRenderer(s.cfg.Out, s.cfg.ErrOut, colsFn)
	}
	if isTTY {
		s.printSessionBanner()
	}
	if lineEd != nil {
		if s.ui != nil {
			lineEd.setInputStyle(ansiUserBg)
			lineEd.setSteerHooks(
				ansiSteerAccent+" ↪ "+ansiReset,
				ansiUserBg,
				func() { s.ui.PauseForInput() },
				func() {
					s.ui.ResumeFromInput()
					activeMu.Lock()
					stillActive := active
					activeMu.Unlock()
					if !stillActive {
						lineEd.setPromptAndFooter(s.promptLabel(useANSIColor(isTTY)), s.footerLabel())
					}
				},
			)
		}
		lineEd.setPromptAndFooter(s.promptLabel(useANSIColor(isTTY)), s.footerLabel())
	}

	var replIn chan string
	var readCtrl chan struct{}
	var scanErrCh chan error
	var pendingApproval *approvalSlot
	if isTTY {
		replIn = make(chan string)
		readCtrl = make(chan struct{})
		scanErrCh = make(chan error, 1)
		pendingApproval = &approvalSlot{}
		// dispatch returns (cont, deliveredToRepl). When deliveredToRepl is true, the
		// reader goroutine waits on readCtrl before starting the next readLine so modal
		// TTY commands (like `/resume` picker) can read stdin exclusively without racing.
		dispatch := func(line string) (bool, bool) {
			pendingApproval.mu.Lock()
			replyCh := pendingApproval.reply
			pendingApproval.reply = nil
			pendingApproval.mu.Unlock()
			if replyCh != nil {
				replyCh <- line
				return true, false
			}
			select {
			case replIn <- line:
				return true, true
			case <-s.runCtx.Done():
				return false, false
			}
		}
		waitForNextRead := func() bool {
			select {
			case <-readCtrl:
				return true
			case <-s.runCtx.Done():
				return false
			}
		}
		go func() {
			defer close(replIn)
			defer close(scanErrCh)
			if !waitForNextRead() {
				return
			}
			if lineEd != nil {
				for {
					line, err := lineEd.readLine()
					if err != nil {
						if err != io.EOF {
							scanErrCh <- err
						}
						return
					}
					cont, toRepl := dispatch(line)
					if !cont {
						return
					}
					if toRepl && !waitForNextRead() {
						return
					}
				}
			}
			for scanner.Scan() {
				cont, toRepl := dispatch(scanner.Text())
				if !cont {
					return
				}
				if toRepl && !waitForNextRead() {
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

	nextLine := func() (string, bool) {
		if isTTY {
			if lineEd == nil {
				activeMu.Lock()
				busy := active
				activeMu.Unlock()
				if !busy {
					fmt.Fprint(s.cfg.Out, s.promptLabel(useANSIColor(isTTY)))
				}
			}
			select {
			case readCtrl <- struct{}{}:
			case <-s.runCtx.Done():
				return "", false
			}
			v, ok := <-replIn
			return v, ok
		}
		if scanner.Scan() {
			return scanner.Text(), true
		}
		return "", false
	}
	refreshPrompt := func() {
		if lineEd != nil {
			lineEd.setPromptAndFooter(s.promptLabel(useANSIColor(isTTY)), s.footerLabel())
		}
	}

	for {
		rawLine, ok := nextLine()
		if !ok || s.runCtx.Err() != nil {
			break
		}
		activeMu.Lock()
		isActive, errSoFar := active, activeErr
		activeMu.Unlock()
		if errSoFar != nil {
			if s.ui != nil {
				s.ui.ResumeFromInput()
			}
			return errSoFar
		}
		line := strings.TrimSpace(rawLine)
		if line == "" {
			if s.ui != nil {
				s.ui.ResumeFromInput()
			}
			if !isActive {
				refreshPrompt()
			}
			continue
		}
		if line == "/quit" || line == "/exit" {
			if s.ui != nil {
				s.ui.ResumeFromInput()
			}
			if isActive {
				s.abortTurn()
				activeWG.Wait()
			}
			break
		}
		if isActive {
			if handled, err := s.handleReadOnlySlash(line); handled {
				if s.ui != nil {
					s.ui.ResumeFromInput()
				}
				if err != nil {
					return err
				}
				continue
			}
			if isKnownMutatingSlash(line) {
				if s.ui != nil {
					printNotice(s.cfg.ErrOut, "·", ansiYellow, "busy", fmt.Sprintf("wait for turn to finish or Ctrl-C before %s", line))
					s.ui.ResumeFromInput()
				} else {
					fmt.Fprintf(s.cfg.ErrOut, "[chat] wait for turn to finish or press Ctrl+C before %q\n", line)
				}
				continue
			}
			if strings.HasPrefix(line, "//") {
				line = line[1:]
			}
			p := s.getProc()
			if err := s.appendUserPrompt(p, line); err != nil {
				if s.ui != nil {
					s.ui.ResumeFromInput()
				}
				return err
			}
			_ = p.Run()
			if s.ui != nil {
				s.ui.ResumeFromInput()
			} else {
				fmt.Fprintln(s.cfg.ErrOut, "[steered]")
			}
			continue
		}
		if s.ui != nil {
			s.ui.ResumeFromInput()
		}
		if lineEd != nil && lineEd.consumeSteerAfterDone() {
			s.printSubmittedUserLine(line)
		}
		if strings.HasPrefix(line, "/skill:") {
			expanded, err := compiler.ExpandSkillCommand(s.cfg.WorkDir, "", line)
			if err != nil {
				if s.ui != nil {
					printNotice(s.cfg.ErrOut, "✗", ansiRed, "skill", err.Error())
				} else {
					fmt.Fprintf(s.cfg.ErrOut, "[skill] %v\n", err)
				}
				refreshPrompt()
				continue
			}
			line = expanded
		} else if handled, err := s.handleSlash(line); err != nil {
			return err
		} else if handled {
			refreshPrompt()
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
					if s.ui != nil {
						printNotice(s.cfg.ErrOut, "✗", ansiRed, "turn failed", err.Error())
					} else {
						fmt.Fprintf(s.cfg.ErrOut, "[chat] turn failed: %v\n", err)
					}
				}
				s.advanceTurnNum()
				if s.runCtx.Err() == nil {
					if lineEd != nil {
						lineEd.notifyTurnFinished()
						lineEd.setPromptAndFooter(s.promptLabel(useANSIColor(isTTY)), s.footerLabel())
					} else {
						fmt.Fprint(s.cfg.Out, s.promptLabel(useANSIColor(isTTY)))
					}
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
		apPrompt := fmt.Sprintf("[approve] allow %s? [y/n/always]: ", call.Name)
		if summary := formatApprovalSummary(call.Input); summary != "" {
			blockMsg = fmt.Sprintf("allow %s (%s)", call.Name, summary)
			apPrompt = fmt.Sprintf("[approve] allow %s (%s)? [y/n/always]: ", call.Name, summary)
		}
		if s.ui != nil {
			s.ui.PauseForApproval()
			defer s.ui.ResumeAfterApproval()
		}
		if isTTY && s.lineEd != nil {
			fmt.Fprintln(s.cfg.ErrOut)
			s.lineEd.setPrompt(apPrompt)
			defer s.lineEd.setPrompt("")
		} else {
			fmt.Fprint(s.cfg.ErrOut, apPrompt)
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
