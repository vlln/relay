//go:build darwin

package chat

import (
	"os"
	"sync"
	"syscall"
	"unsafe"
)

// enableRawInputTermios puts a TTY into non-canonical no-echo mode for lineEditor
// (keeping ISIG so Ctrl+C still raises SIGINT) and returns a restore closure.
func enableRawInputTermios(f *os.File) func() {
	if f == nil {
		return nil
	}
	var orig syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), uintptr(syscall.TIOCGETA), uintptr(unsafe.Pointer(&orig))); errno != 0 {
		return nil
	}
	cur := orig
	cur.Iflag &^= syscall.IXON | syscall.ICRNL | syscall.INLCR | syscall.IGNCR | syscall.IUTF8
	cur.Lflag &^= syscall.ECHO | syscall.ICANON | syscall.IEXTEN
	cur.Cflag &^= syscall.CSIZE | syscall.PARENB
	cur.Cflag |= syscall.CS8
	cur.Cc[syscall.VMIN] = 1
	cur.Cc[syscall.VTIME] = 0
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), uintptr(syscall.TIOCSETA), uintptr(unsafe.Pointer(&cur))); errno != 0 {
		return nil
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), uintptr(syscall.TIOCSETA), uintptr(unsafe.Pointer(&orig)))
		})
	}
}

func terminalColumns(fd uintptr) int {
	var ws struct{ Row, Col, Xpixel, Ypixel uint16 }
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, uintptr(syscall.TIOCGWINSZ), uintptr(unsafe.Pointer(&ws))); errno != 0 {
		return 0
	}
	return int(ws.Col)
}
