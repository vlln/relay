//go:build !no_ext

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	acpapp "relay/ext/relay-acp/app"
	compactapp "relay/ext/relay-compact/app"
	mcpapp "relay/ext/relay-mcp/app"
	fsapp "relay/ext/relay-tool-fs/app"
	piapp "relay/ext/relay-tool-pi/app"
	ptyapp "relay/ext/relay-tool-pty/app"
	shellapp "relay/ext/relay-tool-shell/app"
	subagentapp "relay/ext/relay-tool-subagent/app"
	webapp "relay/ext/relay-tool-web/app"
)

var multicallApplets = map[string]func(){
	"relay-tool-shell":    shellapp.Main,
	"relay-tool-fs":       fsapp.Main,
	"relay-tool-pi":       piapp.Main,
	"relay-tool-pty":      ptyapp.Main,
	"relay-tool-subagent": subagentapp.Main,
	"relay-tool-web":      webapp.Main,
	"relay-compact":       compactapp.Main,
	"relay-mcp":           mcpapp.Main,
	"relay-acp":           acpapp.Main,
}

// dispatchMulticall implements BusyBox-style multicall dispatch:
//  1. argv[0] basename match (e.g. symlink `relay-tool-fs -> relay`), or
//  2. explicit `relay _ext <applet> [args...]` invocation (zero-symlink single-binary mode).
func dispatchMulticall() bool {
	if len(os.Args) > 0 {
		base := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
		if fn, ok := multicallApplets[base]; ok {
			fn()
			return true
		}
	}
	if len(os.Args) >= 3 && os.Args[1] == "_ext" {
		applet := os.Args[2]
		fn, ok := multicallApplets[applet]
		if !ok {
			fmt.Fprintf(os.Stderr, "relay _ext: unknown applet %q\n", applet)
			os.Exit(2)
		}
		os.Args = append([]string{applet}, os.Args[3:]...)
		fn()
		return true
	}
	return false
}

func runACPSubcommand(args []string) error {
	return acpapp.Run(args)
}
