//go:build !darwin && !linux

package chat

import "os"

func enableRawInputTermios(f *os.File) func() { return nil }

func terminalColumns(fd uintptr) int { return 0 }
