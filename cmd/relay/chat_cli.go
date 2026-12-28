package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"relay/ext/compiler"
)

// normalizeChatArgs separates flags from positional prompt words so both
// `relay chat --model x "fix bug"` and `relay chat "fix bug" --model x` work
// (Go's stdlib flag package otherwise stops parsing at the first non-flag word).
// -p is a boolean mode switch: it never swallows the next word.
func normalizeChatArgs(args []string) (flagArgs, posArgs []string) {
	boolFlags := map[string]bool{"p": true, "h": true, "help": true, "no-mcp": true}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			flagArgs = append(flagArgs, a)
			body := strings.TrimLeft(a, "-")
			if strings.Contains(body, "=") || boolFlags[body] {
				continue
			}
			if i+1 < len(args) {
				flagArgs = append(flagArgs, args[i+1])
				i++
			}
			continue
		}
		posArgs = append(posArgs, a)
	}
	return flagArgs, posArgs
}

func flagPresent(args []string, names ...string) bool {
	for _, a := range args {
		for _, n := range names {
			if a == n || strings.HasPrefix(a, n+"=") {
				return true
			}
		}
	}
	return false
}

// chatWorkDirFromArgs extracts the effective --cwd/-C value from normalized flagArgs.
func chatWorkDirFromArgs(flagArgs []string) string {
	workDir := "."
	for i := 0; i < len(flagArgs); i++ {
		a := flagArgs[i]
		for _, name := range []string{"--cwd", "-cwd", "-C"} {
			if a == name && i+1 < len(flagArgs) {
				workDir = flagArgs[i+1]
				i++
				break
			}
			if strings.HasPrefix(a, name+"=") {
				workDir = strings.TrimPrefix(a, name+"=")
				break
			}
		}
	}
	if strings.TrimSpace(workDir) == "" {
		return "."
	}
	return workDir
}

// cmdResume implements `relay resume [target] [flags] [prompt...]`.
// With no target it resumes the most recent session in .relay/sessions.
func cmdResume(args []string) error {
	var rest []string
	passthrough := false
	for _, a := range args {
		if a == "--" {
			passthrough = true
		}
		if passthrough {
			rest = append(rest, a)
			continue
		}
		if a == "-h" || a == "--help" {
			printResumeUsage(os.Stderr)
			return flag.ErrHelp
		}
		rest = append(rest, a)
	}
	flagArgs, posArgs := normalizeChatArgs(rest)
	printRequested := flagPresent(flagArgs, "-p")
	hasExplicitResume := flagPresent(flagArgs, "--resume")
	target := ""
	remainingPos := posArgs
	if !hasExplicitResume && len(posArgs) > 0 {
		if printRequested {
			// In print mode (-p), positional words are usually the prompt. Only peel off the
			// first word as [target] if it actually matches an existing session (or session dir).
			sessionsRoot := filepath.Join(chatWorkDirFromArgs(flagArgs), ".relay", "sessions")
			if _, err := compiler.ResolveResumeSession(sessionsRoot, posArgs[0]); err == nil {
				target = posArgs[0]
				remainingPos = posArgs[1:]
			}
		} else {
			target = posArgs[0]
			remainingPos = posArgs[1:]
		}
	}
	if target != "" && hasExplicitResume {
		return fmt.Errorf("%w: cannot combine a positional session target with --resume", errUsage)
	}

	fwd := append([]string(nil), flagArgs...)
	resumeLatest := false
	if target != "" {
		fwd = append(fwd, "--resume", target)
	} else if !hasExplicitResume {
		resumeLatest = true
	}
	if len(remainingPos) > 0 {
		fwd = append(fwd, strings.Join(remainingPos, " "))
	}
	return cmdChatWithOptions(fwd, resumeLatest)
}

// resolveChatPrompt resolves the prompt text passed to RunChat. Non-empty prompt
// implies one-shot mode in RunChat; empty prompt with no error means interactive REPL.
// With printMode (-p), a missing (or bare "-") prompt is read from piped stdin;
// if stdin is a terminal/char device or empty, it fails with errUsage instead of hanging.
func resolveChatPrompt(stdin io.Reader, stdinIsCharDevice bool, printMode bool, posArgs []string) (string, error) {
	prompt := strings.TrimSpace(strings.Join(posArgs, " "))
	if printMode && (prompt == "" || prompt == "-") {
		prompt = ""
		if !stdinIsCharDevice && stdin != nil {
			data, err := io.ReadAll(io.LimitReader(stdin, 16<<20))
			if err != nil {
				return "", err
			}
			prompt = strings.TrimSpace(string(data))
		}
		if prompt == "" {
			return "", fmt.Errorf("%w: -p requires a prompt argument or piped stdin", errUsage)
		}
	}
	return prompt, nil
}

func cmdHelp(args []string) error {
	if len(args) == 0 || strings.TrimSpace(args[0]) == "" {
		usage()
		return nil
	}
	switch args[0] {
	case "chat":
		return cmdChat([]string{"-h"})
	case "resume":
		printResumeUsage(os.Stderr)
		return flag.ErrHelp
	case "rpc":
		return cmdRPC([]string{"-h"})
	case "serve":
		return cmdServe([]string{"-h"})
	case "build":
		return cmdBuild([]string{"-h"})
	case "fork":
		return cmdFork([]string{"-h"})
	case "project":
		return cmdProject([]string{"-h"})
	case "verify":
		return cmdVerify([]string{"-h"})
	case "help":
		usage()
		return nil
	case "version":
		fmt.Fprintln(os.Stderr, "usage: relay version\n\nPrint relay version.")
		return flag.ErrHelp
	case "acp":
		if err := runACPSubcommand([]string{"-h"}); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return flag.ErrHelp
			}
			return err
		}
		return nil
	default:
		return fmt.Errorf("%w: unknown help topic %q (run 'relay help')", errUsage, args[0])
	}
}

type chatHelpRow struct {
	label string
	names []string // registered flag names sharing this row (last is description source)
}

type chatHelpSection struct {
	title string
	rows  []chatHelpRow
}

var chatHelpSections = []chatHelpSection{
	{
		title: "Common options:",
		rows: []chatHelpRow{
			{"-m, --model <model>", []string{"m", "model"}},
			{"--resume <target>", []string{"resume"}},
			{"--session <dir|name>", []string{"session"}},
			{"-p", []string{"p"}},
			{"-C, --cwd <dir>", []string{"C", "cwd"}},
			{"--thinking <level>", []string{"thinking"}},
			{"--approve <policy>", []string{"approve"}},
		},
	},
	{
		title: "Profile & tools:",
		rows: []chatHelpRow{
			{"--profile <dir>", []string{"profile"}},
			{"--system-prompt <val>", []string{"system-prompt"}},
			{"--tool-sets <sets>", []string{"tool-sets"}},
			{"--tools <path>", []string{"tools"}},
			{"--mcp-bin <path>", []string{"mcp-bin"}},
			{"--no-mcp", []string{"no-mcp"}},
		},
	},
	{
		title: "Runtime & compaction:",
		rows: []chatHelpRow{
			{"--tool-timeout <dur>", []string{"tool-timeout"}},
			{"--max-retries <n>", []string{"max-retries"}},
			{"--compact-at <n>", []string{"compact-at"}},
			{"--keep-steps <n>", []string{"keep-steps"}},
			{"--daemon <socket>", []string{"daemon"}},
		},
	},
}

func writeChatHelpRow(w io.Writer, fs *flag.FlagSet, covered map[*flag.Flag]bool, row chatHelpRow) {
	f := fs.Lookup(row.names[len(row.names)-1])
	if f == nil {
		return
	}
	for _, n := range row.names {
		if af := fs.Lookup(n); af != nil {
			covered[af] = true
		}
	}
	desc := f.Usage
	if f.DefValue != "" && f.DefValue != "0" && f.DefValue != "false" && f.DefValue != "0s" && !strings.Contains(desc, f.DefValue) {
		desc = fmt.Sprintf("%s (default %s)", desc, f.DefValue)
	}
	fmt.Fprintf(w, "  %-27s %s\n", row.label, desc)
}

func printChatUsage(w io.Writer, fs *flag.FlagSet) {
	covered := make(map[*flag.Flag]bool)
	fmt.Fprint(w, `usage: relay chat [flags] [prompt...]
       relay [flags] [prompt...]

Starts interactive chat by default. With a positional prompt or -p, runs one
prompt non-interactively and exits. Bare -p (or -p -) reads piped stdin.
Flags may appear before or after prompt words.

`)
	for i, sec := range chatHelpSections {
		if i > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintln(w, sec.title)
		for _, row := range sec.rows {
			writeChatHelpRow(w, fs, covered, row)
		}
	}

	// Safety net so a newly added flag is never silently omitted from help.
	var extra []*flag.Flag
	fs.VisitAll(func(f *flag.Flag) {
		if !covered[f] {
			extra = append(extra, f)
		}
	})
	if len(extra) > 0 {
		fmt.Fprintln(w, "\nAdditional options:")
		for _, f := range extra {
			fmt.Fprintf(w, "  -%s\n      %s (default %s)\n", f.Name, f.Usage, f.DefValue)
		}
	}
	fmt.Fprintln(w, "\nHelp:")
	fmt.Fprintf(w, "  %-27s %s\n", "-h, --help", "show this help (or 'relay help chat')")
}

func printResumeUsage(w io.Writer) {
	fmt.Fprint(w, `usage: relay resume [target] [flags] [prompt...]

Resume an existing session and enter interactive chat (or run a prompt once if given).
[target] may be a 1-based number from 'relay chat' /resume list, an exact session name,
a unique name prefix, or a session directory path. With no target on an interactive TTY,
opens a session picker (with the most recent session highlighted); in -p or non-TTY mode,
resumes the most recent session in .relay/sessions automatically. Remaining flags and
optional trailing prompt are forwarded to 'relay chat'. When -p is given, a leading word
is treated as [target] only if it names an existing session; otherwise all positional
words form the prompt on the most recent session.
`)
}
