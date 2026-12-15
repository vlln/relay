//go:build windows

package chat

import (
	"os"
	"os/exec"
	"syscall"
)

var shutdownSignals = []os.Signal{syscall.SIGTERM}

func isolateChildProcess(_ *exec.Cmd) {}
