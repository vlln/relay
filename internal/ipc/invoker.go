package ipc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"

	"relay-go/internal/contracts"
	"relay-go/internal/runtime"
)

// SubprocessInvoker is a stateless invoker for short-lived subprocesses.
// Used for Provider and capability single-request execution.
type SubprocessInvoker struct{}

// Invoke runs a command, sends a JSON payload via stdin, and returns the parsed JSON response.
func (s *SubprocessInvoker) Invoke(
	ctx context.Context,
	cmd []string,
	payload map[string]any,
	opts InvokeOptions,
) (map[string]any, error) {
	events, err := s.invokeAndDecode(ctx, cmd, payload, opts, func(output []byte) ([]map[string]any, error) {
		trimmed := bytes.TrimSpace(output)
		if len(trimmed) == 0 {
			return nil, contracts.NewIPCError("empty response received from subprocess")
		}
		var result map[string]any
		if err := json.Unmarshal(trimmed, &result); err != nil {
			return nil, contracts.NewIPCError("invalid JSON response: %s", string(trimmed))
		}
		return []map[string]any{result}, nil
	})
	if err != nil {
		return nil, err
	}
	if len(events) == 0 {
		return nil, contracts.NewIPCError("empty response received from subprocess")
	}
	return events[0], nil
}

// InvokeNDJSON runs a command, sends a JSON payload, and returns all parsed NDJSON events.
func (s *SubprocessInvoker) InvokeNDJSON(
	ctx context.Context,
	cmd []string,
	payload map[string]any,
	opts InvokeOptions,
) ([]map[string]any, error) {
	return s.invokeAndDecode(ctx, cmd, payload, opts, func(output []byte) ([]map[string]any, error) {
		lines := bytes.Split(bytes.TrimSpace(output), []byte("\n"))
		var events []map[string]any
		for _, line := range lines {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) == 0 {
				continue
			}
			var evt map[string]any
			if err := json.Unmarshal(trimmed, &evt); err != nil {
				return nil, contracts.NewIPCError("invalid NDJSON response: %s", string(trimmed))
			}
			events = append(events, evt)
		}
		if len(events) == 0 {
			return nil, contracts.NewIPCError("empty response received from subprocess")
		}
		return events, nil
	})
}

// OnEventFunc is called for each NDJSON event as it arrives in streaming mode.
type OnEventFunc func(event map[string]any)

// InvokeNDJSONStream runs a command with streaming NDJSON output, calling onEvent for each frame.
func (s *SubprocessInvoker) InvokeNDJSONStream(
	ctx context.Context,
	cmd []string,
	payload map[string]any,
	opts InvokeOptions,
	onEvent OnEventFunc,
) ([]map[string]any, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal payload: %w", err)
	}
	data = append(data, '\n')

	c := exec.CommandContext(ctx, cmd[0], cmd[1:]...)
	if opts.CWD != "" {
		c.Dir = opts.CWD
	}
	c.Env = buildEnv(opts.ArtifactDir, opts.Env)
	c.SysProcAttr = sysProcAttr()
	if opts.ArtifactDir != "" {
		os.MkdirAll(opts.ArtifactDir, 0755)
	}

	stdin, err := c.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := c.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	stderr, err := c.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("stderr pipe: %w", err)
	}

	if err := c.Start(); err != nil {
		return nil, fmt.Errorf("start: %w", err)
	}

	runtime.ForegroundTracker.Set(c.Process.Pid)
	defer runtime.ForegroundTracker.Clear()

	// Write stdin and close
	if _, err := stdin.Write(data); err != nil {
		c.Process.Kill()
		c.Wait()
		return nil, contracts.NewIPCError("failed to write stdin: %v", err)
	}
	stdin.Close()

	// Read stderr in background
	stderrDone := make(chan []byte, 1)
	go func() {
		var buf bytes.Buffer
		io.Copy(&buf, stderr)
		stderrDone <- buf.Bytes()
	}()

	// Read stdout line by line, emitting events
	var events []map[string]any
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var evt map[string]any
		if err := json.Unmarshal(line, &evt); err != nil {
			c.Process.Kill()
			c.Wait()
			return nil, contracts.NewIPCError("invalid NDJSON response: %s", string(line))
		}
		if _, ok := evt["type"]; !ok {
			return nil, contracts.NewIPCError("invalid NDJSON response: missing 'type' field")
		}
		events = append(events, evt)
		if onEvent != nil {
			onEvent(evt)
		}
	}

	stderrData := <-stderrDone
	if opts.TraceLog != "" {
		writeTrace(opts.TraceLog, stderrData)
	}

	if err := c.Wait(); err != nil {
		if ctx.Err() != nil {
			return nil, contracts.NewIPCTimeoutError("invocation timed out")
		}
		errMsg := string(bytes.TrimSpace(stderrData))
		return nil, contracts.NewIPCError("process exited with error: %v. stderr: %s", err, errMsg)
	}
	if len(events) == 0 {
		return nil, contracts.NewIPCError("empty response received from subprocess")
	}
	return events, nil
}

// InvokeOptions configures subprocess invocation.
type InvokeOptions struct {
	CWD         string
	Env         []string
	ArtifactDir string
	TraceLog    string
}

// invokeAndDecode is the shared internal path for non-streaming invocations.
func (s *SubprocessInvoker) invokeAndDecode(
	ctx context.Context,
	cmd []string,
	payload map[string]any,
	opts InvokeOptions,
	parse func([]byte) ([]map[string]any, error),
) ([]map[string]any, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal payload: %w", err)
	}
	data = append(data, '\n')

	c := exec.CommandContext(ctx, cmd[0], cmd[1:]...)
	if opts.CWD != "" {
		c.Dir = opts.CWD
	}
	c.Env = buildEnv(opts.ArtifactDir, opts.Env)
	c.SysProcAttr = sysProcAttr()
	if opts.ArtifactDir != "" {
		os.MkdirAll(opts.ArtifactDir, 0755)
	}

	c.Stdin = bytes.NewReader(data)

	var stdoutBuf, stderrBuf bytes.Buffer
	c.Stdout = &stdoutBuf
	c.Stderr = &stderrBuf

	if err := c.Start(); err != nil {
		return nil, fmt.Errorf("start: %w", err)
	}

	runtime.ForegroundTracker.Set(c.Process.Pid)
	defer runtime.ForegroundTracker.Clear()

	err = c.Wait()
	stderrData := stderrBuf.Bytes()
	if opts.TraceLog != "" {
		writeTrace(opts.TraceLog, stderrData)
	}

	if err != nil {
		if ctx.Err() != nil {
			return nil, contracts.NewIPCTimeoutError("invocation timed out")
		}
		errMsg := string(bytes.TrimSpace(stderrData))
		return nil, contracts.NewIPCError("process exited with error: %v. stderr: %s", err, errMsg)
	}

	return parse(stdoutBuf.Bytes())
}

// buildEnv builds the environment for a subprocess invocation.
func buildEnv(artifactDir string, extra []string) []string {
	env := os.Environ()
	env = append(env, extra...)
	if artifactDir != "" {
		env = append(env, "RELAY_ARTIFACT_DIR="+artifactDir)
	}
	return env
}

func writeTrace(traceLog string, data []byte) {
	if len(data) == 0 {
		return
	}
	f, err := os.OpenFile(traceLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	f.Write(data)
}

// sysProcAttr returns process attributes with PDEATHSIG and new session.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGTERM,
	}
}
