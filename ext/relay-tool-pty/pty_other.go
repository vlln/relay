//go:build !linux && !darwin

package main

import "fmt"

type osPTY struct{}

func startOSPTY(command string, args []string, cwd string, env []string, rows, cols int) (*osPTY, error) {
	return nil, fmt.Errorf("relay-tool-pty is not yet supported on this OS (Linux and macOS supported)")
}

func (p *osPTY) Read(b []byte) (int, error)  { return 0, fmt.Errorf("unsupported") }
func (p *osPTY) Write(b []byte) (int, error) { return 0, fmt.Errorf("unsupported") }
func (p *osPTY) EchoOff() bool               { return false }
func (p *osPTY) Wait() int                   { return -1 }
func (p *osPTY) Kill()                       {}
func (p *osPTY) ForceKill()                  {}
