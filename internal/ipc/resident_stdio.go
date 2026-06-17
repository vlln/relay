package ipc

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

type stdioReadWriter struct {
	io.Reader
	io.Writer
}

// ResidentStdioProcessSupervisor manages a long-lived child process over
// stdin/stdout JSONL framing.
type ResidentStdioProcessSupervisor struct {
	cmd         []string
	env         []string
	cwd         string
	artifactDir string
	process     *exec.Cmd
	stdin       io.WriteCloser
	stdout      io.ReadCloser
	stderrMu    sync.Mutex
	stderrBuf   bytes.Buffer
}

func NewResidentStdioProcessSupervisor(cmd []string, env []string, cwd string, artifactDir string) *ResidentStdioProcessSupervisor {
	return &ResidentStdioProcessSupervisor{
		cmd:         cmd,
		env:         env,
		cwd:         cwd,
		artifactDir: artifactDir,
	}
}

func (s *ResidentStdioProcessSupervisor) Start() (*JsonlChannel, error) {
	s.process = exec.Command(s.cmd[0], s.cmd[1:]...)
	if s.cwd != "" {
		s.process.Dir = s.cwd
	}
	env := s.env
	if env == nil {
		env = os.Environ()
	}
	if s.artifactDir != "" {
		os.MkdirAll(s.artifactDir, 0755)
		env = append(env, "RELAY_ARTIFACT_DIR="+s.artifactDir)
	}
	s.process.Env = env
	s.process.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGTERM,
	}

	stdin, err := s.process.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := s.process.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	stderrPipe, err := s.process.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("stderr pipe: %w", err)
	}

	if err := s.process.Start(); err != nil {
		return nil, fmt.Errorf("start resident stdio process: %w", err)
	}
	s.stdin = stdin
	s.stdout = stdout

	go func() {
		buf := make([]byte, 4096)
		for {
			n, readErr := stderrPipe.Read(buf)
			if n > 0 {
				s.stderrMu.Lock()
				s.stderrBuf.Write(buf[:n])
				s.stderrMu.Unlock()
			}
			if readErr != nil {
				return
			}
		}
	}()

	return NewJsonlChannel(stdioReadWriter{Reader: stdout, Writer: stdin}), nil
}

func (s *ResidentStdioProcessSupervisor) PID() int {
	if s.process == nil || s.process.Process == nil {
		return 0
	}
	return s.process.Process.Pid
}

func (s *ResidentStdioProcessSupervisor) Stop() error {
	if s.stdin != nil {
		s.stdin.Close()
		s.stdin = nil
	}
	if s.stdout != nil {
		s.stdout.Close()
		s.stdout = nil
	}
	if s.process == nil || s.process.Process == nil {
		return nil
	}
	s.process.Process.Signal(syscall.SIGTERM)
	done := make(chan error, 1)
	go func() {
		done <- s.process.Wait()
	}()
	select {
	case <-done:
		return nil
	case <-time.After(2 * time.Second):
		s.process.Process.Kill()
		<-done
		return nil
	}
}

func (s *ResidentStdioProcessSupervisor) IsAlive() bool {
	if s.process == nil || s.process.Process == nil {
		return false
	}
	var wstatus syscall.WaitStatus
	pid, err := syscall.Wait4(s.process.Process.Pid, &wstatus, syscall.WNOHANG, nil)
	if err != nil {
		return false
	}
	return pid == 0
}

func (s *ResidentStdioProcessSupervisor) StderrString() string {
	s.stderrMu.Lock()
	defer s.stderrMu.Unlock()
	return s.stderrBuf.String()
}
