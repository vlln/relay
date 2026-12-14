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
	"strings"
	"sync"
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
	cmd.Stderr = io.Discard
	setProcGroup(cmd)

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
		killProcGroup(p.cmd)
	}
	if p.waitDone != nil {
		<-p.waitDone
	}
	p.cmd, p.stdin, p.stdout, p.waitDone = nil, nil, nil, nil
}

func (p *residentProcess) call(ctx context.Context, callID, name string, input map[string]any, onProgress func(string)) (string, bool, error) {
	if p.cfg.TimeoutMs > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(p.cfg.TimeoutMs)*time.Millisecond)
		defer cancel()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.ensureStartedLocked(); err != nil {
		return fmt.Sprintf("tool startup failed: %v", err), true, nil
	}
	if input == nil {
		input = map[string]any{}
	}
	reqBytes, err := json.Marshal(extRequest{CallID: callID, Name: name, Input: input})
	if err != nil {
		return fmt.Sprintf("marshal tool request: %v", err), true, nil
	}
	if _, err := p.stdin.Write(append(reqBytes, '\n')); err != nil {
		p.cleanupLocked()
		return fmt.Sprintf("tool write failed: %v", err), true, nil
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
			if resp.Type == "progress" {
				if onProgress != nil && resp.Chunk != "" {
					select {
					case progressCh <- resp.Chunk:
					case <-ctx.Done():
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

	for {
		select {
		case <-ctx.Done():
			// LSP-style soft cancel first: stateful tools (PTY/browser/LSP) can cancel just this call_id
			// without losing their long-lived process state. Fallback to killProcGroup after grace period.
			if cancelBytes, merr := json.Marshal(extRequest{Type: "cancel", CallID: callID}); merr == nil && p.stdin != nil {
				_, _ = p.stdin.Write(append(cancelBytes, '\n'))
			}
			select {
			case <-finalCh:
				// Stateful tool cleanly acknowledged cancel; keep process alive!
			case <-time.After(grace):
				p.cleanupLocked()
				<-finalCh
			}
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Sprintf("tool timed out after %dms", p.cfg.TimeoutMs), true, nil
			}
			return "aborted", true, ctx.Err()

		case chunk, ok := <-progressCh:
			if ok && onProgress != nil {
				onProgress(chunk)
			}

		case rr := <-finalCh:
			for chunk := range progressCh {
				if onProgress != nil {
					onProgress(chunk)
				}
			}
			if rr.err != nil {
				if strings.HasPrefix(rr.err.Error(), "invalid tool response JSON:") {
					return rr.err.Error(), true, nil
				}
				p.cleanupLocked()
				return fmt.Sprintf("tool read failed: %v", rr.err), true, nil
			}
			return rr.resp.Content, rr.resp.IsError, nil
		}
	}
}
