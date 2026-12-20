//go:build !windows

package testutil

import "syscall"

// KillPID terminates pid with SIGKILL.
func KillPID(pid int) error {
	return syscall.Kill(pid, syscall.SIGKILL)
}

// ProcessAlive implements the POSIX signal-0 liveness probe.
func ProcessAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}
