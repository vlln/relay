//go:build linux

package ipc

import "syscall"

// sysProcAttr returns process attributes with PDEATHSIG and new session.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGTERM,
	}
}
