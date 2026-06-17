package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestKernelArgsUseRPCModeAndForwardSelectionFlags(t *testing.T) {
	args := KernelArgs(Options{
		Agent:          "coder",
		Session:        "abc",
		Continue:       true,
		Fork:           "source",
		Name:           "work",
		NoSession:      true,
		IncludePartial: true,
	})
	want := []string{
		"--mode", "rpc",
		"--agent", "coder",
		"--session", "abc",
		"--continue",
		"--fork", "source",
		"--name", "work",
		"--no-session",
		"--include-partial-messages",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("KernelArgs() = %#v, want %#v", args, want)
	}
}

func TestParseOptionsDefaultsToInteractive(t *testing.T) {
	opts, err := ParseOptions([]string{"--agent", "coder", "hello", "world"}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("ParseOptions: %v", err)
	}
	if opts.Mode != "interactive" {
		t.Fatalf("Mode = %q, want interactive", opts.Mode)
	}
	if opts.Prompt != "hello world" {
		t.Fatalf("Prompt = %q", opts.Prompt)
	}
}

func TestParseOptionsSupportsPrintShorthand(t *testing.T) {
	opts, err := ParseOptions([]string{"-p", "hello"}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("ParseOptions: %v", err)
	}
	if opts.Mode != "print" {
		t.Fatalf("Mode = %q, want print", opts.Mode)
	}
}

func TestParseOptionsSupportsResumeAndContinueShorthands(t *testing.T) {
	resume, err := ParseOptions([]string{"-r"}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("ParseOptions -r: %v", err)
	}
	if !resume.Resume {
		t.Fatalf("-r did not set Resume")
	}

	cont, err := ParseOptions([]string{"-c"}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("ParseOptions -c: %v", err)
	}
	if !cont.Continue {
		t.Fatalf("-c did not set Continue")
	}
}

func TestDriveKernelPrintWritesPromptIngress(t *testing.T) {
	var stdin bytes.Buffer
	var kernel bytes.Buffer
	closer := nopWriteCloser{Writer: &kernel}
	if err := driveKernel(Options{Mode: "print", Prompt: "hello"}, &stdin, closer); err != nil {
		t.Fatalf("driveKernel: %v", err)
	}
	got := strings.TrimSpace(kernel.String())
	want := `{"content":"hello","type":"prompt"}`
	if got != want {
		t.Fatalf("kernel stdin = %q, want %q", got, want)
	}
}

func TestDriveKernelInteractiveSupportsSteerCommand(t *testing.T) {
	stdin := strings.NewReader("hello\n/steer look here\n\n/steer   \nnext\n")
	var kernel bytes.Buffer
	closer := nopWriteCloser{Writer: &kernel}
	if err := driveKernel(Options{Mode: "interactive"}, stdin, closer); err != nil {
		t.Fatalf("driveKernel: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(kernel.String()), "\n")
	want := []string{
		`{"content":"hello","type":"prompt"}`,
		`{"content":"look here","type":"steer"}`,
		`{"content":"next","type":"prompt"}`,
	}
	if !reflect.DeepEqual(lines, want) {
		t.Fatalf("kernel stdin = %#v, want %#v", lines, want)
	}
}

func TestRenderPrintEventWritesResultOnly(t *testing.T) {
	var out bytes.Buffer
	stop, err := renderPrintEvent([]byte(`{"type":"message"}`), &out)
	if err != nil {
		t.Fatalf("renderPrintEvent message: %v", err)
	}
	if stop {
		t.Fatalf("message event should not stop")
	}
	stop, err = renderPrintEvent([]byte(`{"type":"result","result":"done"}`), &out)
	if err != nil {
		t.Fatalf("renderPrintEvent result: %v", err)
	}
	if !stop {
		t.Fatalf("result event should stop")
	}
	if out.String() != "done\n" {
		t.Fatalf("stdout = %q", out.String())
	}
}

func TestRenderInteractiveEventWritesAssistantText(t *testing.T) {
	var out bytes.Buffer
	line := []byte(`{"type":"message","message":{"role":"assistant","content":[{"type":"text","text":"hello"}]}}`)
	if err := renderInteractiveEvent(line, &out); err != nil {
		t.Fatalf("renderInteractiveEvent: %v", err)
	}
	if out.String() != "hello\n" {
		t.Fatalf("stdout = %q", out.String())
	}
}

func TestRunWithOptionsDrivesKernelSubprocess(t *testing.T) {
	kernelPath := writeFakeKernel(t)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	err := RunWithOptions(
		Options{Mode: "print", Prompt: "hello", KernelPath: kernelPath},
		strings.NewReader(""),
		&stdout,
		&stderr,
	)
	if err != nil {
		t.Fatalf("RunWithOptions: %v, stderr=%s", err, stderr.String())
	}
	if stdout.String() != "echo:hello\n" {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

func writeFakeKernel(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "relay-kernel")
	script := `#!/bin/sh
read line
case "$line" in
  *'"content":"hello"'*) printf '%s\n' '{"type":"result","result":"echo:hello"}' ;;
  *) printf '%s\n' '{"type":"result","result":"unexpected"}' ;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

type nopWriteCloser struct {
	Writer interface {
		Write([]byte) (int, error)
	}
}

func (n nopWriteCloser) Write(p []byte) (int, error) {
	return n.Writer.Write(p)
}

func (n nopWriteCloser) Close() error {
	return nil
}
