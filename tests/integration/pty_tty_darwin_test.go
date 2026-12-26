//go:build darwin

package integration_test

import (
	"bytes"
	"os"
	"syscall"
	"testing"
	"unsafe"
)

func openUTF8TestPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("open /dev/ptmx: %v", err)
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, m.Fd(), syscall.TIOCPTYGRANT, 0); errno != 0 {
		m.Close()
		t.Fatalf("TIOCPTYGRANT: %v", errno)
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, m.Fd(), syscall.TIOCPTYUNLK, 0); errno != 0 {
		m.Close()
		t.Fatalf("TIOCPTYUNLK: %v", errno)
	}
	var nameBuf [128]byte
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, m.Fd(), syscall.TIOCPTYGNAME, uintptr(unsafe.Pointer(&nameBuf[0]))); errno != 0 {
		m.Close()
		t.Fatalf("TIOCPTYGNAME: %v", errno)
	}
	end := bytes.IndexByte(nameBuf[:], 0)
	if end < 0 {
		end = len(nameBuf)
	}
	s, err := os.OpenFile(string(nameBuf[:end]), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		m.Close()
		t.Fatalf("open slave pty: %v", err)
	}
	return m, s
}

func setPTYIUTF8(t *testing.T, f *os.File, on bool) {
	t.Helper()
	var tio syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCGETA, uintptr(unsafe.Pointer(&tio))); errno != 0 {
		t.Fatalf("TIOCGETA: %v", errno)
	}
	if on {
		tio.Iflag |= syscall.IUTF8
	} else {
		tio.Iflag &^= syscall.IUTF8
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCSETA, uintptr(unsafe.Pointer(&tio))); errno != 0 {
		t.Fatalf("TIOCSETA: %v", errno)
	}
}

func ptyHasIUTF8(t *testing.T, f *os.File) bool {
	t.Helper()
	var tio syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCGETA, uintptr(unsafe.Pointer(&tio))); errno != 0 {
		t.Fatalf("TIOCGETA: %v", errno)
	}
	return tio.Iflag&syscall.IUTF8 != 0
}

func getPTYTermios(t *testing.T, f *os.File) syscall.Termios {
	t.Helper()
	var tio syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCGETA, uintptr(unsafe.Pointer(&tio))); errno != 0 {
		t.Fatalf("TIOCGETA: %v", errno)
	}
	return tio
}

func setPTYWinsize(t *testing.T, f *os.File, rows, cols uint16) {
	t.Helper()
	ws := struct{ Row, Col, Xpixel, Ypixel uint16 }{Row: rows, Col: cols}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCSWINSZ, uintptr(unsafe.Pointer(&ws))); errno != 0 {
		t.Fatalf("TIOCSWINSZ: %v", errno)
	}
}
