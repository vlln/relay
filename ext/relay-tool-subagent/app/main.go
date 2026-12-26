// Command relay-tool-subagent provides isolated subagent delegation (`subagent` tool)
// over Relay v3's Layer 1 `resident-jsonl` protocol.
// It spawns an isolated `relay chat -p` child session with bounded recursion depth,
// real-time progress streaming, optional daemon pool reuse, optional model/thinking
// overrides, and zero internal relay imports.
package app

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"relay/ext/procutil"
	"relay/ext/toolhost"
	"relay/ext/toolschema"
)

type progressWriter struct {
	buf        bytes.Buffer
	onProgress func(string)
}

func (w *progressWriter) Write(p []byte) (int, error) {
	n, err := w.buf.Write(p)
	if n > 0 && w.onProgress != nil {
		w.onProgress(string(p[:n]))
	}
	return n, err
}

func Main() {
	relayBin := flag.String("relay", "", "path to relay binary")
	defaultProfile := flag.String("profile", "", "default frozen EffectiveProfile directory")
	defaultWorkDir := flag.String("work-dir", ".", "default working directory")
	daemonSock := flag.String("daemon", os.Getenv("RELAY_DAEMON"), "optional relay serve Unix socket path")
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

	toolhost.Serve(true, func(ctx context.Context, name string, input map[string]any, onProgress func(string)) (string, bool) {
		if name != "subagent" {
			return fmt.Sprintf("unknown tool %q", name), true
		}
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return runSubagent(cctx, *relayBin, *defaultProfile, *defaultWorkDir, strings.TrimSpace(*daemonSock), *maxDepth, input, onProgress)
	})
}

func isValidThinkingLevel(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "off", "low", "medium", "high":
		return true
	default:
		return false
	}
}

// selfRelayBinary resolves the relay multicall executable for this process without
// consulting PATH (which could point to an unrelated relay installation). When the
// process is a standalone relay-tool-* wrapper or a Go test binary, returns "".
func selfRelayBinary() string {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
		exe = resolved
	}
	base := strings.TrimSuffix(filepath.Base(exe), ".exe")
	if base == "relay-acp" || base == "relay-compact" || base == "relay-mcp" ||
		strings.HasPrefix(base, "relay-tool-") || strings.HasSuffix(base, ".test") {
		return ""
	}
	return exe
}

func runSubagent(ctx context.Context, relayBin, defaultProfile, defaultWorkDir, daemonSock string, maxDepth int, input map[string]any, onProgress func(string)) (string, bool) {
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

	explicitProfile, _ := input["profile"].(string)
	explicitProfile = strings.TrimSpace(explicitProfile)
	modelOverride, _ := input["model"].(string)
	modelOverride = strings.TrimSpace(modelOverride)
	thinkingOverride, _ := input["thinking"].(string)
	thinkingOverride = strings.TrimSpace(thinkingOverride)

	if thinkingOverride != "" && !isValidThinkingLevel(thinkingOverride) {
		return fmt.Sprintf("invalid thinking level %q (must be off, low, medium, or high)", thinkingOverride), true
	}

	useZeroConfig := explicitProfile == "" && (modelOverride != "" || thinkingOverride != "")
	prof := defaultProfile
	if explicitProfile != "" {
		prof = explicitProfile
	}
	if !useZeroConfig && prof == "" {
		return "profile is required for subagent", true
	}

	wd := defaultWorkDir
	if w, _ := input["work_dir"].(string); strings.TrimSpace(w) != "" {
		wd = strings.TrimSpace(w)
	}
	bin := strings.TrimSpace(relayBin)
	if bin == "" {
		bin = selfRelayBinary()
		if bin == "" {
			return "relay binary not found for subagent (pass --relay explicitly)", true
		}
	}

	sessDir, err := os.MkdirTemp("", "relay-subagent-*")
	if err != nil {
		return err.Error(), true
	}
	defer os.RemoveAll(sessDir)

	args := []string{"chat", "--session", sessDir, "--cwd", wd}
	if daemonSock != "" {
		args = append(args, "--daemon", daemonSock)
	}
	if useZeroConfig {
		if modelOverride != "" {
			args = append(args, "--model", modelOverride)
		}
		if thinkingOverride != "" {
			args = append(args, "--thinking", strings.ToLower(thinkingOverride))
		}
	} else {
		args = append(args, "--profile", prof)
	}
	args = append(args, "-p", prompt)

	cmd := exec.Command(bin, args...)
	procutil.SetGroup(cmd)
	cmd.Env = append(os.Environ(), fmt.Sprintf("RELAY_SUBAGENT_DEPTH=%d", depth+1))

	stdout := &progressWriter{onProgress: onProgress}
	var stderr bytes.Buffer
	cmd.Stdout = stdout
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

	outStr := strings.TrimSpace(stdout.buf.String())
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
