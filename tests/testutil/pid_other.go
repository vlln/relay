//go:build windows

package testutil

func isPIDAlive(int) bool { return false }
