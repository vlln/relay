//go:build windows

package trace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

var ErrSessionLocked = errors.New("session is already locked by another relay process")

var (
	modKernel32    = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx = modKernel32.NewProc("LockFileEx")
)

const (
	lockfileFailImmediately = 0x00000001
	lockfileExclusiveLock   = 0x00000002
)

func acquireSessionLock(sessionDir string) (*os.File, error) {
	if err := os.MkdirAll(sessionDir, 0755); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(sessionDir, ".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, err
	}
	var ol syscall.Overlapped
	r1, _, callErr := procLockFileEx.Call(
		uintptr(f.Fd()),
		uintptr(lockfileExclusiveLock|lockfileFailImmediately),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&ol)),
	)
	if r1 == 0 {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %s (%v)", ErrSessionLocked, sessionDir, callErr)
	}
	return f, nil
}

func releaseSessionLock(f *os.File) error {
	if f == nil {
		return nil
	}
	return f.Close()
}
