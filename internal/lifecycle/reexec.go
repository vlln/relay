// Package lifecycle handles kernel re-execution for the refresh flow.
package lifecycle

import (
	"os"
	"strings"
	"syscall"
)

// SanitizeEnvironment removes all RELAY_* variables from the environment to prevent
// entropy growth across repeated re-exec cycles.
func SanitizeEnvironment(baseEnv []string) []string {
	var clean []string
	for _, kv := range baseEnv {
		if !strings.HasPrefix(kv, "RELAY_") {
			clean = append(clean, kv)
		}
	}
	return clean
}

// ReexecSelf replaces the current process with a fresh copy of itself.
// extraEnv contains additional environment variables to set for the new process.
func ReexecSelf(extraEnv map[string]string) error {
	os.Stdout.Sync()
	os.Stderr.Sync()

	env := SanitizeEnvironment(os.Environ())
	for k, v := range extraEnv {
		env = append(env, k+"="+v)
	}
	env = append(env, "REFRESH_RESUMING_ENV=1")

	executable, err := os.Executable()
	if err != nil {
		return err
	}

	return syscall.Exec(executable, os.Args, env)
}
