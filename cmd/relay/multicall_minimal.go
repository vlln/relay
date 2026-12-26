//go:build no_ext

package main

import "fmt"

// dispatchMulticall is compiled out when building with `-tags no_ext`, producing
// a core-only `relay` binary without bundled BusyBox tool/adapter applets.
func dispatchMulticall() bool {
	return false
}

func runACPSubcommand(_ []string) error {
	return fmt.Errorf("acp subcommand is unavailable in -tags no_ext build")
}
