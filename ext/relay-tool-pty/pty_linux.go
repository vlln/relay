//go:build linux

package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"unsafe"
)

const (
	ioctlTIOCGPTN   = 0x80045430
	ioctlTIOCSPTLCK = 0x40045431
	ioctlTIOCSWINSZ = 0x5414
	ioctlTCGETS     = 0x5401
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

	var ptyno uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), ioctlTIOCGPTN, uintptr(unsafe.Pointer(&ptyno))); errno != 0 {
		_ = master.Close()
		return nil, fmt.Errorf("TIOCGPTN: %w", errno)
	}
	var unlock int32 = 0
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), ioctlTIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		_ = master.Close()
		return nil, fmt.Errorf("TIOCSPTLCK: %w", errno)
	}

	slavePath := fmt.Sprintf("/dev/pts/%d", ptyno)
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
	// Close slave in parent immediately so master receives EIO/EOF when child exits.
	_ = slave.Close()
	return &osPTY{master: master, cmd: cmd}, nil
}

func (p *osPTY) Read(b []byte) (int, error) {
	return p.master.Read(b)
}

func (p *osPTY) Write(b []byte) (int, error) {
	return p.master.Write(b)
}

func (p *osPTY) EchoOff() bool {
	var t syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, p.master.Fd(), ioctlTCGETS, uintptr(unsafe.Pointer(&t))); errno != 0 {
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
