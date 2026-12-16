// Command relay-tool-subagent provides isolated subagent delegation (`subagent` tool)
// over Relay v3's Layer 1 `resident-jsonl` protocol.
// It spawns an isolated `relay chat -p` child session with bounded recursion depth
// and zero internal relay imports.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"relay/ext/procutil"
	"relay/ext/toolhost"
	"relay/ext/toolschema"
)

func main() {
	relayBin := flag.String("relay", "", "path to relay binary")
	defaultProfile := flag.String("profile", "", "default frozen EffectiveProfile directory")
	defaultWorkDir := flag.String("work-dir", ".", "default working directory")
	timeoutMs := flag.Int("timeout-ms", 120000, "default subagent timeout in milliseconds")
	maxDepth := flag.Int("max-depth", 2, "maximum subagent nesting depth")
	listTools := flag.Bool("list-tools", false, "print ToolDeclaration JSON array and exit")
	flag.Parse()

	if *listTools {
		toolhost.PrintTools(toolschema.Subagent())
		return
	}

	timeout := time.Duration(*timeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 120 * time.Second
	}

	toolhost.Serve(true, func(ctx context.Context, name string, input map[string]any, _ func(string)) (string, bool) {
		if name != "subagent" {
			return fmt.Sprintf("unknown tool %q", name), true
		}
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return runSubagent(cctx, *relayBin, *defaultProfile, *defaultWorkDir, *maxDepth, input)
	})
}

func runSubagent(ctx context.Context, relayBin, defaultProfile, defaultWorkDir string, maxDepth int, input map[string]any) (string, bool) {
	depth := 0
	if raw := strings.TrimSpace(os.Getenv("RELAY_SUBAGENT_DEPTH")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			depth = n
		}
	}
	if depth >= maxDepth {
		return fmt.Sprintf("subagent recursion limit reached (depth=%d, max=%d)", depth, maxDepth), true
	}
	prompt, _ := input["prompt"].(string)
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return "prompt is required", true
	}
	prof := defaultProfile
	if p, _ := input["profile"].(string); strings.TrimSpace(p) != "" {
		prof = strings.TrimSpace(p)
	}
	if prof == "" {
		return "profile is required for subagent", true
	}
	wd := defaultWorkDir
	if w, _ := input["work_dir"].(string); strings.TrimSpace(w) != "" {
		wd = strings.TrimSpace(w)
	}
	bin := strings.TrimSpace(relayBin)
	if bin == "" {
		if p, err := exec.LookPath("relay"); err == nil {
			bin = p
		} else {
			return "relay binary not found for subagent", true
		}
	}

	sessDir, err := os.MkdirTemp("", "relay-subagent-*")
	if err != nil {
		return err.Error(), true
	}
	defer os.RemoveAll(sessDir)

	cmd := exec.Command(bin, "chat", "--profile", prof, "--session", sessDir, "--cwd", wd, "-p", prompt)
	procutil.SetGroup(cmd)
	cmd.Env = append(os.Environ(), fmt.Sprintf("RELAY_SUBAGENT_DEPTH=%d", depth+1))

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return fmt.Sprintf("start subagent: %v", err), true
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	var waitErr error
	select {
	case waitErr = <-waitCh:
	case <-ctx.Done():
		_ = procutil.KillGroup(cmd)
		<-waitCh
		return fmt.Sprintf("subagent cancelled/timed out: %v", ctx.Err()), true
	}

	outStr := strings.TrimSpace(stdout.String())
	if waitErr != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = waitErr.Error()
		}
		return fmt.Sprintf("subagent failed (%v): %s", waitErr, errMsg), true
	}
	if outStr == "" {
		return "(subagent produced empty output)", false
	}
	return outStr, false
}
