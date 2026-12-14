//go:build darwin

package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"unsafe"
)

const (
	ioctlTIOCPTYGRANT = 0x20007454
	ioctlTIOCPTYUNLK  = 0x20007452
	ioctlTIOCPTYGNAME = 0x40807453
	ioctlTIOCSWINSZ   = 0x80087467
	ioctlTIOCGETA     = 0x40487413
)

type winsize struct {
	Rows uint16
	Cols uint16
	X    uint16
	Y    uint16
}

type osPTY struct {
	master *os.File
	cmd    *exec.Cmd
}

func startOSPTY(command string, args []string, cwd string, env []string, rows, cols int) (*osPTY, error) {
	masterFD, err := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open /dev/ptmx: %w", err)
	}
	master := os.NewFile(uintptr(masterFD), "/dev/ptmx")

	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), ioctlTIOCPTYGRANT, 0); errno != 0 {
		_ = master.Close()
		return nil, fmt.Errorf("TIOCPTYGRANT: %w", errno)
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), ioctlTIOCPTYUNLK, 0); errno != 0 {
		_ = master.Close()
		return nil, fmt.Errorf("TIOCPTYUNLK: %w", errno)
	}
	var nameBuf [128]byte
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), ioctlTIOCPTYGNAME, uintptr(unsafe.Pointer(&nameBuf[0]))); errno != 0 {
		_ = master.Close()
		return nil, fmt.Errorf("TIOCPTYGNAME: %w", errno)
	}
	if idx := bytes.IndexByte(nameBuf[:], 0); idx >= 0 {
		slavePath := string(nameBuf[:idx])
		slaveFD, err := syscall.Open(slavePath, syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
		if err != nil {
			_ = master.Close()
			return nil, fmt.Errorf("open %s: %w", slavePath, err)
		}
		slave := os.NewFile(uintptr(slaveFD), slavePath)

		ws := winsize{Rows: uint16(rows), Cols: uint16(cols)}
		_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), ioctlTIOCSWINSZ, uintptr(unsafe.Pointer(&ws)))

		cmd := exec.Command(command, args...)
		if cwd != "" {
			cmd.Dir = cwd
		}
		cmd.Env = env
		cmd.Stdin = slave
		cmd.Stdout = slave
		cmd.Stderr = slave
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Setsid:  true,
			Setctty: true,
			Ctty:    0,
		}
		if err := cmd.Start(); err != nil {
			_ = slave.Close()
			_ = master.Close()
			return nil, err
		}
		_ = slave.Close()
		return &osPTY{master: master, cmd: cmd}, nil
	}
	_ = master.Close()
	return nil, fmt.Errorf("TIOCPTYGNAME returned non-terminated path")
}

func (p *osPTY) Read(b []byte) (int, error) {
	return p.master.Read(b)
}

func (p *osPTY) Write(b []byte) (int, error) {
	return p.master.Write(b)
}

func (p *osPTY) EchoOff() bool {
	var t syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, p.master.Fd(), ioctlTIOCGETA, uintptr(unsafe.Pointer(&t))); errno != 0 {
		return false
	}
	return (t.Lflag & syscall.ECHO) == 0
}

func (p *osPTY) Wait() int {
	err := p.cmd.Wait()
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	return -1
}

func (p *osPTY) Kill() {
	if p.cmd != nil && p.cmd.Process != nil {
		pgid := -p.cmd.Process.Pid
		_ = syscall.Kill(pgid, syscall.SIGHUP)
		_ = syscall.Kill(pgid, syscall.SIGTERM)
	}
	if p.master != nil {
		_ = p.master.Close()
	}
}

func (p *osPTY) ForceKill() {
	if p.cmd != nil && p.cmd.Process != nil {
		_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
	}
}
