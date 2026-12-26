//go:build !darwin && !linux

package chat

import "os"

func enableUTF8InputTermios(f *os.File) func() { return nil }
