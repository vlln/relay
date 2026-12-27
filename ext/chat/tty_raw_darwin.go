//go:build darwin

package chat

import (
	"os"
	"sync"
	"syscall"
	"time"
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

// waitTTYReadable polls f with select(2) up to timeout because Go's os.File
// SetReadDeadline does not support non-pollable TTY fds on Darwin.
func waitTTYReadable(f *os.File, timeout time.Duration) bool {
	if f == nil {
		return false
	}
	fd := int(f.Fd())
	if fd < 0 || fd >= 1024 {
		return true
	}
	deadline := time.Now().Add(timeout)
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			return false
		}
		var rfds syscall.FdSet
		bits := 8 * int(unsafe.Sizeof(rfds.Bits[0]))
		rfds.Bits[fd/bits] |= 1 << (uint(fd) % uint(bits))
		tv := syscall.NsecToTimeval(rem.Nanoseconds())
		err := syscall.Select(fd+1, &rfds, nil, nil, &tv)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return false
		}
		return (rfds.Bits[fd/bits] & (1 << (uint(fd) % uint(bits)))) != 0
	}
}
