//go:build windows

package main

import "os/exec"

func configureProcGroup(_ *exec.Cmd) {}

func killGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}
