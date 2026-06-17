// Package cli implements the thin command-line caller for relay-kernel.
package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

type Options struct {
	Agent          string
	Session        string
	Resume         bool
	Continue       bool
	Fork           string
	Name           string
	Mode           string
	NoSession      bool
	IncludePartial bool
	KernelPath     string
	Prompt         string
}

type Runner struct {
	Args   []string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

func (r Runner) Run() int {
	stdout := r.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := r.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	stdin := r.Stdin
	if stdin == nil {
		stdin = os.Stdin
	}

	opts, err := ParseOptions(r.Args, stderr)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintf(stderr, "error: %v\n", err)
		}
		return 1
	}
	if err := RunWithOptions(opts, stdin, stdout, stderr); err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	return 0
}

func ParseOptions(args []string, stderr io.Writer) (Options, error) {
	var opts Options
	flags := flag.NewFlagSet("relay", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&opts.Agent, "agent", "", "Agent profile name")
	flags.StringVar(&opts.Session, "session", "", "Session ID to resume or create")
	flags.BoolVar(&opts.Resume, "resume", false, "Resume the most recent session")
	flags.BoolVar(&opts.Resume, "r", false, "Resume the most recent session")
	flags.BoolVar(&opts.Continue, "continue", false, "Continue the most recent session")
	flags.BoolVar(&opts.Continue, "c", false, "Continue the most recent session")
	flags.StringVar(&opts.Fork, "fork", "", "Fork the specified session")
	flags.StringVar(&opts.Name, "name", "", "Human-readable session name")
	flags.StringVar(&opts.Mode, "mode", "interactive", "Mode (interactive, print, stream-json, rpc)")
	printMode := flags.Bool("p", false, "Single-turn print mode")
	flags.BoolVar(&opts.NoSession, "no-session", false, "Use a temporary session directory")
	flags.BoolVar(&opts.IncludePartial, "include-partial-messages", false, "Include partial messages in stream-json output")
	flags.StringVar(&opts.KernelPath, "kernel", "", "Path to relay-kernel")
	flags.Usage = func() {
		fmt.Fprintf(stderr, "Usage: relay [options] [prompt]\n\nOptions:\n")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return Options{}, err
	}
	if *printMode {
		opts.Mode = "print"
	}
	opts.Prompt = strings.Join(flags.Args(), " ")
	if opts.Mode == "" {
		opts.Mode = "interactive"
	}
	switch opts.Mode {
	case "interactive", "print", "stream-json", "rpc":
	default:
		return Options{}, fmt.Errorf("unsupported mode %q", opts.Mode)
	}
	return opts, nil
}

func RunWithOptions(opts Options, stdin io.Reader, stdout io.Writer, stderr io.Writer) error {
	kernelPath := strings.TrimSpace(opts.KernelPath)
	if kernelPath == "" {
		kernelPath = os.Getenv("RELAY_KERNEL")
	}
	if kernelPath == "" {
		kernelPath = "relay-kernel"
	}

	args := KernelArgs(opts)
	cmd := exec.Command(kernelPath, args...)
	cmd.Stderr = stderr

	kernelStdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	kernelStdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}

	writeErr := make(chan error, 1)
	go func() {
		writeErr <- driveKernel(opts, stdin, kernelStdin)
	}()

	readErr := renderKernelOutput(opts.Mode, kernelStdout, stdout)
	if err := <-writeErr; err != nil && readErr == nil {
		readErr = err
	}
	waitErr := cmd.Wait()
	if readErr != nil {
		return readErr
	}
	return waitErr
}

func KernelArgs(opts Options) []string {
	args := make([]string, 0, 16)
	args = append(args, "--mode", "rpc")
	if opts.Agent != "" {
		args = append(args, "--agent", opts.Agent)
	}
	if opts.Session != "" {
		args = append(args, "--session", opts.Session)
	}
	if opts.Resume {
		args = append(args, "--resume")
	}
	if opts.Continue {
		args = append(args, "--continue")
	}
	if opts.Fork != "" {
		args = append(args, "--fork", opts.Fork)
	}
	if opts.Name != "" {
		args = append(args, "--name", opts.Name)
	}
	if opts.NoSession {
		args = append(args, "--no-session")
	}
	if opts.IncludePartial {
		args = append(args, "--include-partial-messages")
	}
	return args
}

func driveKernel(opts Options, stdin io.Reader, kernelStdin io.WriteCloser) error {
	defer kernelStdin.Close()
	switch opts.Mode {
	case "rpc":
		_, err := io.Copy(kernelStdin, stdin)
		return err
	case "print", "stream-json":
		prompt := strings.TrimSpace(opts.Prompt)
		if prompt == "" {
			data, err := io.ReadAll(stdin)
			if err != nil {
				return err
			}
			prompt = strings.TrimSpace(string(data))
		}
		if prompt == "" {
			return fmt.Errorf("%s mode requires a non-empty prompt", opts.Mode)
		}
		return writeIngress(kernelStdin, "prompt", prompt)
	default:
		if strings.TrimSpace(opts.Prompt) != "" {
			if err := writeIngress(kernelStdin, "prompt", opts.Prompt); err != nil {
				return err
			}
		}
		reader := bufio.NewScanner(stdin)
		for reader.Scan() {
			line := strings.TrimSpace(reader.Text())
			if line == "" {
				continue
			}
			frameType := "prompt"
			if line == "/steer" {
				continue
			}
			if strings.HasPrefix(line, "/steer ") {
				line = strings.TrimSpace(strings.TrimPrefix(line, "/steer "))
				if line == "" {
					continue
				}
				frameType = "steer"
			}
			if err := writeIngress(kernelStdin, frameType, line); err != nil {
				return err
			}
		}
		return reader.Err()
	}
}

func writeIngress(w io.Writer, frameType, content string) error {
	data, err := json.Marshal(map[string]any{
		"type":    frameType,
		"content": content,
	})
	if err != nil {
		return err
	}
	_, err = w.Write(append(data, '\n'))
	return err
}

func renderKernelOutput(mode string, kernelStdout io.Reader, stdout io.Writer) error {
	if mode == "rpc" || mode == "stream-json" {
		_, err := io.Copy(stdout, kernelStdout)
		return err
	}
	scanner := bufio.NewScanner(kernelStdout)
	for scanner.Scan() {
		line := scanner.Bytes()
		if mode == "print" {
			if stop, err := renderPrintEvent(line, stdout); err != nil || stop {
				return err
			}
			continue
		}
		if err := renderInteractiveEvent(line, stdout); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func renderPrintEvent(line []byte, stdout io.Writer) (bool, error) {
	var event map[string]any
	if err := json.Unmarshal(line, &event); err != nil {
		return false, err
	}
	if event["type"] != "result" {
		return false, nil
	}
	result, _ := event["result"].(string)
	if strings.TrimSpace(result) != "" {
		fmt.Fprintln(stdout, result)
	}
	return true, nil
}

func renderInteractiveEvent(line []byte, stdout io.Writer) error {
	var event map[string]any
	if err := json.Unmarshal(line, &event); err != nil {
		return err
	}
	if event["type"] == "message" {
		renderMessage(event, stdout)
		return nil
	}
	if event["type"] == "error" {
		msg, _ := event["message"].(string)
		if msg != "" {
			fmt.Fprintf(stdout, "[error] %s\n", msg)
		}
	}
	return nil
}

func renderMessage(event map[string]any, stdout io.Writer) {
	msg, _ := event["message"].(map[string]any)
	if msg == nil {
		return
	}
	if role, _ := msg["role"].(string); role != "assistant" {
		return
	}
	content, _ := msg["content"].([]any)
	for _, block := range content {
		bm, ok := block.(map[string]any)
		if !ok || bm["type"] != "text" {
			continue
		}
		if text, _ := bm["text"].(string); text != "" {
			fmt.Fprintln(stdout, text)
		}
	}
}
