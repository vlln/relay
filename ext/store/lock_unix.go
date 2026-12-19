//go:build !windows

package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

var ErrSessionLocked = errors.New("session is already locked by another relay process")

func acquireSessionLock(sessionDir string) (*os.File, error) {
	if err := os.MkdirAll(sessionDir, 0755); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(sessionDir, ".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(200 * time.Millisecond)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			if time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			_ = f.Close()
			return nil, fmt.Errorf("%w: %s", ErrSessionLocked, sessionDir)
		}
		_ = f.Close()
		return nil, fmt.Errorf("lock session %s: %w", sessionDir, err)
	}
	return f, nil
}

func releaseSessionLock(f *os.File) error {
	if f == nil {
		return nil
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return f.Close()
}
