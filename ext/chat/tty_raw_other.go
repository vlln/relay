//go:build !darwin && !linux

package chat

import (
	"os"
	"time"
)

func enableRawInputTermios(f *os.File) func() { return nil }

func terminalColumns(fd uintptr) int { return 0 }

func waitTTYReadable(f *os.File, timeout time.Duration) bool { return true }
