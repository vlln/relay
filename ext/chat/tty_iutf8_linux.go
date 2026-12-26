//go:build linux

package chat

import (
	"os"
	"sync"
	"syscall"
	"unsafe"
)

// enableUTF8InputTermios ensures IUTF8 is set so canonical-mode Backspace
// erases whole UTF-8 characters, restoring the prior termios on return.
func enableUTF8InputTermios(f *os.File) func() {
	if f == nil {
		return nil
	}
	var orig syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), uintptr(syscall.TCGETS), uintptr(unsafe.Pointer(&orig))); errno != 0 {
		return nil
	}
	if orig.Iflag&syscall.IUTF8 != 0 {
		return nil
	}
	cur := orig
	cur.Iflag |= syscall.IUTF8
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), uintptr(syscall.TCSETS), uintptr(unsafe.Pointer(&cur))); errno != 0 {
		return nil
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), uintptr(syscall.TCSETS), uintptr(unsafe.Pointer(&orig)))
		})
	}
}
