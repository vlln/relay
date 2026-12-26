//go:build darwin

package chat

import (
	"os"
	"sync"
	"syscall"
	"unsafe"
)

// enableUTF8InputTermios enables IUTF8 on a canonical-mode TTY so line editing
// (Backspace / Ctrl+W) erases whole UTF-8 characters instead of single bytes.
// macOS PTYs default to -iutf8, which leaves partial multi-byte sequences when
// deleting CJK characters. The returned closure restores the original flags.
func enableUTF8InputTermios(f *os.File) func() {
	if f == nil {
		return nil
	}
	var orig syscall.Termios
	if !getTermiosDarwin(f.Fd(), &orig) {
		return nil
	}
	if orig.Iflag&syscall.IUTF8 != 0 {
		return nil
	}
	cur := orig
	cur.Iflag |= syscall.IUTF8
	if !setTermiosDarwin(f.Fd(), &cur) {
		return nil
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = setTermiosDarwin(f.Fd(), &orig)
		})
	}
}

func getTermiosDarwin(fd uintptr, t *syscall.Termios) bool {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, uintptr(syscall.TIOCGETA), uintptr(unsafe.Pointer(t)))
	return errno == 0
}

func setTermiosDarwin(fd uintptr, t *syscall.Termios) bool {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, uintptr(syscall.TIOCSETA), uintptr(unsafe.Pointer(t)))
	return errno == 0
}
