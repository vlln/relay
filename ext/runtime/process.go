package runtime

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	"relay/ext/procutil"
	"time"
)

// ExternalToolConfig describes an external resident-jsonl tool process managed by Layer 1 runtime.
type ExternalToolConfig struct {
	Name          string            `json:"name"`
	Command       string            `json:"command"`
	Args          []string          `json:"args,omitempty"`
	CWD           string            `json:"cwd,omitempty"`
	Env           map[string]string `json:"env,omitempty"`
	TimeoutMs     int               `json:"timeout_ms,omitempty"`
	CancelGraceMs int               `json:"cancel_grace_ms,omitempty"`
	Stateless     bool              `json:"stateless,omitempty"`
	Tools         []string          `json:"tools"`
}

type extRequest struct {
	Type   string         `json:"type,omitempty"`
	CallID string         `json:"call_id"`
	Name   string         `json:"name,omitempty"`
	Input  map[string]any `json:"input,omitempty"`
}

type extResponse struct {
	Type    string `json:"type,omitempty"`
	CallID  string `json:"call_id"`
	Chunk   string `json:"chunk,omitempty"`
	Content string `json:"content"`
	IsError bool   `json:"is_error"`
}

type residentProcess struct {
	cfg      ExternalToolConfig
	baseDir  string
	mu       sync.Mutex
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	stdout   *bufio.Reader
	waitDone chan struct{}
}

func (p *residentProcess) ensureStartedLocked() error {
	if p.cmd != nil && p.waitDone != nil {
		select {
		case <-p.waitDone:
			p.cleanupLocked()
		default:
			return nil
		}
	}
	command := p.cfg.Command
	if p.baseDir != "" && !filepath.IsAbs(command) && filepath.Dir(command) != "." {
		command = filepath.Join(p.baseDir, command)
	}
	cmd := exec.Command(command, p.cfg.Args...)
	if p.cfg.CWD != "" {
		if filepath.IsAbs(p.cfg.CWD) || p.baseDir == "" {
			cmd.Dir = p.cfg.CWD
		} else {
			cmd.Dir = filepath.Join(p.baseDir, p.cfg.CWD)
		}
	}
	cmd.Env = os.Environ()
	for k, v := range p.cfg.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	// Leave cmd.Stderr = nil so Go binds /dev/null directly instead of creating a pipe
	// that could block cmd.Wait() if a detached grandchild inherits FD 2.
	cmd.Stderr = nil
	procutil.SetGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start tool %q: %w", p.cfg.Name, err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	p.cmd, p.stdin, p.stdout, p.waitDone = cmd, stdin, bufio.NewReaderSize(stdout, 64*1024), done
	return nil
}

func (p *residentProcess) cleanupLocked() {
	if p.stdin != nil {
		_ = p.stdin.Close()
	}
	if p.cmd != nil {
		_ = procutil.KillGroup(p.cmd)
	}
	if p.waitDone != nil {
		<-p.waitDone
	}
	p.cmd, p.stdin, p.stdout, p.waitDone = nil, nil, nil, nil
}

func (p *residentProcess) call(parentCtx context.Context, callID, name string, input map[string]any, onProgress func(string)) (string, bool, error) {
	callCtx := parentCtx
	var cancel context.CancelFunc
	if p.cfg.TimeoutMs > 0 {
		callCtx, cancel = context.WithTimeout(parentCtx, time.Duration(p.cfg.TimeoutMs)*time.Millisecond)
		defer cancel()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.ensureStartedLocked(); err != nil {
		return FormatControlEvent("runtime_error", name, fmt.Sprintf("tool startup failed: %v", err)), true, nil
	}
	if input == nil {
		input = map[string]any{}
	}
	reqBytes, err := json.Marshal(extRequest{CallID: callID, Name: name, Input: input})
	if err != nil {
		return FormatControlEvent("runtime_error", name, fmt.Sprintf("marshal tool request: %v", err)), true, nil
	}
	if _, err := p.stdin.Write(append(reqBytes, '\n')); err != nil {
		p.cleanupLocked()
		return FormatControlEvent("runtime_error", name, fmt.Sprintf("tool write failed: %v", err)), true, nil
	}

	type readResult struct {
		resp extResponse
		err  error
	}
	finalCh := make(chan readResult, 1)
	progressCh := make(chan string, 64)
	stdout := p.stdout
	go func() {
		defer close(progressCh)
		for {
			line, err := stdout.ReadBytes('\n')
			if err != nil {
				finalCh <- readResult{err: err}
				return
			}
			var resp extResponse
			if uerr := json.Unmarshal(line, &resp); uerr != nil {
				finalCh <- readResult{err: fmt.Errorf("invalid tool response JSON: %w", uerr)}
				return
			}
			// Drop stale frames from any previously cancelled call_id to prevent stream desync.
			if resp.CallID != "" && resp.CallID != callID {
				continue
			}
			if resp.Type == "progress" {
				if onProgress != nil && resp.Chunk != "" {
					select {
					case progressCh <- resp.Chunk:
					case <-callCtx.Done():
					}
				}
				continue
			}
			finalCh <- readResult{resp: resp}
			return
		}
	}()

	grace := 200 * time.Millisecond
	if p.cfg.CancelGraceMs > 0 {
		grace = time.Duration(p.cfg.CancelGraceMs) * time.Millisecond
	}

	handleFinal := func(rr readResult) (string, bool, error) {
		for chunk := range progressCh {
			if onProgress != nil {
				onProgress(chunk)
			}
		}
		if rr.err != nil {
			// Always kill and resync on read errors or malformed JSON so stray output cannot desync future calls.
			p.cleanupLocked()
			return FormatControlEvent("runtime_error", name, fmt.Sprintf("tool read failed: %v", rr.err)), true, nil
		}
		return rr.resp.Content, rr.resp.IsError, nil
	}

	for {
		select {
		case <-callCtx.Done():
			// Avoid writing a late cancel if the final response already arrived.
			select {
			case rr := <-finalCh:
				if rr.err != nil {
					p.cleanupLocked()
				}
			default:
				// LSP-style soft cancel first: stateful tools (PTY/browser/LSP) can cancel just this call_id
				// without losing their long-lived process state. Fallback to killProcGroup after grace period.
				if cancelBytes, merr := json.Marshal(extRequest{Type: "cancel", CallID: callID}); merr == nil && p.stdin != nil {
					_, _ = p.stdin.Write(append(cancelBytes, '\n'))
				}
				select {
				case rr := <-finalCh:
					if rr.err != nil {
						// Tool closed stdout or emitted invalid JSON during cancel; tear down cleanly.
						p.cleanupLocked()
					}
				case <-time.After(grace):
					p.cleanupLocked()
					<-finalCh
				}
			}
			if parentCtx.Err() == nil && errors.Is(callCtx.Err(), context.DeadlineExceeded) {
				return FormatControlEvent("timeout", name, fmt.Sprintf("Tool timed out after %dms.", p.cfg.TimeoutMs)), true, nil
			}
			return FormatControlEvent("aborted", name, "Execution was interrupted before completion."), true, parentCtx.Err()

		case chunk, ok := <-progressCh:
			if ok && onProgress != nil {
				onProgress(chunk)
			}

		case rr := <-finalCh:
			return handleFinal(rr)
		}
	}
}

func (p *residentProcess) isRunning() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd == nil || p.waitDone == nil {
		return false
	}
	select {
	case <-p.waitDone:
		return false
	default:
		return true
	}
}
