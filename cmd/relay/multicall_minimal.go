//go:build no_ext

package main

// dispatchMulticall is compiled out when building with `-tags no_ext`, producing
// a core-only `relay` binary without bundled BusyBox tool/adapter applets.
func dispatchMulticall() bool {
	return false
}
