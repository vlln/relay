//go:build linux

package trace

import (
	"os"
	"syscall"
)

func syncData(f *os.File) error {
	return syscall.Fdatasync(int(f.Fd()))
}
