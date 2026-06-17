package ipc

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// ResidentProcessSupervisor manages a long-lived child process communicating over
// a socketpair-based JSONL channel. It follows the RAII pattern: the channel is
// available between Start and Stop, which cleanly terminates the child.
type ResidentProcessSupervisor struct {
	cmd         []string
	env         []string
	cwd         string
	fdEnvName   string
	artifactDir string
	process     *exec.Cmd
	parentConn  net.Conn
	childFile   *os.File
	stderrMu    sync.Mutex
	stderrBuf   bytes.Buffer
}

// NewResidentProcessSupervisor creates a supervisor for the given command.
func NewResidentProcessSupervisor(cmd []string, env []string, cwd string, artifactDir string, fdEnvName string) *ResidentProcessSupervisor {
	if fdEnvName == "" {
		fdEnvName = "RELAY_TOOL_RUNTIME_FD"
	}
	return &ResidentProcessSupervisor{
		cmd:         cmd,
		env:         env,
		cwd:         cwd,
		fdEnvName:   fdEnvName,
		artifactDir: artifactDir,
	}
}

// Start launches the child process and returns a JSONL channel for communication.
func (s *ResidentProcessSupervisor) Start() (*JsonlChannel, error) {
	// Create socketpair using syscall
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, fmt.Errorf("socketpair: %w", err)
	}

	parentFD := fds[0]
	childFD := fds[1]

	// Wrap parent side as a net.Conn
	parentConn, err := NewConnFromFD(parentFD)
	if err != nil {
		syscall.Close(parentFD)
		syscall.Close(childFD)
		return nil, err
	}
	s.parentConn = parentConn
	s.childFile = os.NewFile(uintptr(childFD), "child-sock")

	// Prepare environment with the child FD
	env := s.env
	if env == nil {
		env = os.Environ()
	}
	const childExtraFileFD = 3
	env = append(env, fmt.Sprintf("%s=%d", s.fdEnvName, childExtraFileFD))
	if s.artifactDir != "" {
		os.MkdirAll(s.artifactDir, 0755)
		env = append(env, "RELAY_ARTIFACT_DIR="+s.artifactDir)
	}

	s.process = exec.Command(s.cmd[0], s.cmd[1:]...)
	s.process.Env = env
	if s.cwd != "" {
		s.process.Dir = s.cwd
	}
	s.process.ExtraFiles = []*os.File{s.childFile}
	s.process.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGTERM,
	}

	// Set up stderr pipe for crash diagnostics
	stderrPipe, err := s.process.StderrPipe()
	if err != nil {
		s.parentConn.Close()
		s.childFile.Close()
		return nil, fmt.Errorf("stderr pipe: %w", err)
	}

	if err := s.process.Start(); err != nil {
		s.parentConn.Close()
		s.childFile.Close()
		return nil, fmt.Errorf("start resident process: %w", err)
	}

	// Capture stderr in background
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

	// Close child FD in parent
	s.childFile.Close()
	s.childFile = nil

	return NewJsonlChannel(s.parentConn), nil
}

// PID returns the child process ID, or 0 if not started.
func (s *ResidentProcessSupervisor) PID() int {
	if s.process == nil || s.process.Process == nil {
		return 0
	}
	return s.process.Process.Pid
}

// Stop terminates the child process and closes the channel.
func (s *ResidentProcessSupervisor) Stop() error {
	// Close parent-side socket
	if s.parentConn != nil {
		s.parentConn.Close()
		s.parentConn = nil
	}

	if s.process == nil || s.process.Process == nil {
		return nil
	}

	// Send SIGTERM
	s.process.Process.Signal(syscall.SIGTERM)

	// Wait with timeout, then SIGKILL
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

// IsAlive reports whether the child process is still running.
func (s *ResidentProcessSupervisor) IsAlive() bool {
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

// StderrString returns captured stderr output (for crash diagnostics).
func (s *ResidentProcessSupervisor) StderrString() string {
	s.stderrMu.Lock()
	defer s.stderrMu.Unlock()
	return s.stderrBuf.String()
}

// NewConnFromFD wraps a raw file descriptor as a net.Conn.
func NewConnFromFD(fd int) (net.Conn, error) {
	file := os.NewFile(uintptr(fd), "socket")
	conn, err := net.FileConn(file)
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("file conn from fd %d: %w", fd, err)
	}
	file.Close() // net.FileConn dupes the FD
	return conn, nil
}
