// Package tool manages long-lived external tool processes speaking the resident-jsonl contract.
package tool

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

	"relay/internal/profile"
)

type callRequest struct {
	CallID string         `json:"call_id"`
	Name   string         `json:"name"`
	Input  map[string]any `json:"input"`
}

type callResponse struct {
	Type    string `json:"type,omitempty"`
	CallID  string `json:"call_id"`
	Chunk   string `json:"chunk,omitempty"`
	Content string `json:"content"`
	IsError bool   `json:"is_error"`
}

type residentProcess struct {
	cfg        profile.ToolRuntimeConfig
	profileDir string
	mu         sync.Mutex
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stdout     *bufio.Reader
	waitDone   chan struct{}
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
	if !filepath.IsAbs(command) && filepath.Dir(command) != "." {
		command = filepath.Join(p.profileDir, command)
	}
	cmd := exec.Command(command, p.cfg.Args...)
	if p.cfg.CWD != "" {
		if filepath.IsAbs(p.cfg.CWD) {
			cmd.Dir = p.cfg.CWD
		} else {
			cmd.Dir = filepath.Join(p.profileDir, p.cfg.CWD)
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
	reqBytes, err := json.Marshal(callRequest{CallID: callID, Name: name, Input: input})
	if err != nil {
		return fmt.Sprintf("marshal tool request: %v", err), true, nil
	}
	if _, err := p.stdin.Write(append(reqBytes, '\n')); err != nil {
		p.cleanupLocked()
		return fmt.Sprintf("tool write failed: %v", err), true, nil
	}
	type readResult struct {
		resp callResponse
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
			var resp callResponse
			if uerr := json.Unmarshal(line, &resp); uerr != nil {
				finalCh <- readResult{err: fmt.Errorf("invalid tool response JSON: %w", uerr)}
				return
			}
			if resp.Type == "progress" {
				if onProgress != nil && resp.Chunk != "" {
					select {
					case progressCh <- resp.Chunk:
					case <-ctx.Done():
						finalCh <- readResult{err: ctx.Err()}
						return
					}
				}
				continue
			}
			finalCh <- readResult{resp: resp}
			return
		}
	}()
	for {
		select {
		case <-ctx.Done():
			p.cleanupLocked()
			<-finalCh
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
				if !errors.Is(rr.err, io.EOF) && !strings.HasPrefix(rr.err.Error(), "invalid tool response JSON:") {
					p.cleanupLocked()
				} else if errors.Is(rr.err, io.EOF) {
					p.cleanupLocked()
				}
				if strings.HasPrefix(rr.err.Error(), "invalid tool response JSON:") {
					return rr.err.Error(), true, nil
				}
				return fmt.Sprintf("tool read failed: %v", rr.err), true, nil
			}
			return rr.resp.Content, rr.resp.IsError, nil
		}
	}
}

type Manager struct {
	byTool map[string]*residentProcess
	procs  []*residentProcess
}

func NewManager(prof *profile.EffectiveProfile) *Manager {
	m := &Manager{byTool: make(map[string]*residentProcess)}
	for _, rt := range prof.Manifest.Tools {
		proc := &residentProcess{cfg: rt, profileDir: prof.Dir}
		m.procs = append(m.procs, proc)
		for _, decl := range rt.Declarations {
			m.byTool[decl.Name] = proc
		}
	}
	return m
}

func (m *Manager) Call(ctx context.Context, callID, name string, input map[string]any) (string, bool, error) {
	return m.CallStream(ctx, callID, name, input, nil)
}

func (m *Manager) CallStream(ctx context.Context, callID, name string, input map[string]any, onProgress func(string)) (string, bool, error) {
	proc, ok := m.byTool[name]
	if !ok {
		return fmt.Sprintf("unknown tool %q", name), true, nil
	}
	return proc.call(ctx, callID, name, input, onProgress)
}

func (m *Manager) Close() {
	for _, p := range m.procs {
		p.mu.Lock()
		p.cleanupLocked()
		p.mu.Unlock()
	}
}
