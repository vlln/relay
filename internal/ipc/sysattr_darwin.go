//go:build darwin

package ipc

import "syscall"

// sysProcAttr returns process attributes with new session.
// PDEATHSIG is not available on Darwin.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Setpgid: true,
	}
}
