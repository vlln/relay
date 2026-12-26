package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

// normalizeChatArgs separates flags from positional prompt words so both
// `relay chat --model x "fix bug"` and `relay chat "fix bug" --model x` work
// (Go's stdlib flag package otherwise stops parsing at the first non-flag word).
func normalizeChatArgs(args []string) (flagArgs, posArgs []string) {
	boolFlags := map[string]bool{"c": true, "continue": true, "h": true, "help": true}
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

// cmdResume implements `relay resume [target] [flags] [prompt...]`.
// With no target it continues the most recent session (like -c / --continue).
func cmdResume(args []string) error {
	var rest []string
	lastFlag := false
	passthrough := false
	for _, a := range args {
		if a == "--" {
			passthrough = true
		}
		if passthrough {
			rest = append(rest, a)
			continue
		}
		switch a {
		case "-h", "--help":
			printResumeUsage(os.Stderr)
			return flag.ErrHelp
		case "--last":
			lastFlag = true
		default:
			rest = append(rest, a)
		}
	}
	flagArgs, posArgs := normalizeChatArgs(rest)
	target := ""
	remainingPos := posArgs
	if len(posArgs) > 0 {
		if lastFlag {
			return fmt.Errorf("%w: cannot combine --last with a session target", errUsage)
		}
		target = posArgs[0]
		remainingPos = posArgs[1:]
	}
	if target != "" && flagPresent(flagArgs, "--resume") {
		return fmt.Errorf("%w: cannot combine a positional session target with --resume", errUsage)
	}

	fwd := append([]string(nil), flagArgs...)
	if target != "" {
		fwd = append(fwd, "--resume", target)
	} else if !flagPresent(flagArgs, "-c", "--continue", "--resume") {
		fwd = append(fwd, "--continue")
	}
	if len(remainingPos) > 0 {
		fwd = append(fwd, strings.Join(remainingPos, " "))
	}
	return cmdChat(fwd)
}

// cmdExec implements `relay exec [flags] [prompt...]` as a non-interactive one-shot run.
func cmdExec(args []string) error {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "-h" || a == "--help" {
			printExecUsage(os.Stderr)
			return flag.ErrHelp
		}
	}
	flagArgs, posArgs := normalizeChatArgs(args)
	if flagPresent(flagArgs, "-p", "--prompt") {
		return cmdChat(flagArgs)
	}
	prompt := strings.TrimSpace(strings.Join(posArgs, " "))
	if prompt == "" || prompt == "-" {
		fi, statErr := os.Stdin.Stat()
		if statErr == nil && fi.Mode()&os.ModeCharDevice == 0 {
			data, err := io.ReadAll(io.LimitReader(os.Stdin, 16<<20))
			if err != nil {
				return err
			}
			if s := strings.TrimSpace(string(data)); s != "" {
				prompt = s
			}
		}
	}
	if prompt == "" {
		return fmt.Errorf("%w: exec requires a prompt argument, -p/--prompt, or piped stdin", errUsage)
	}
	return cmdChat(append(flagArgs, "-p", prompt))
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
	case "exec":
		printExecUsage(os.Stderr)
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
			{"-c, --continue", []string{"c", "continue"}},
			{"--resume <target>", []string{"resume"}},
			{"--session <dir|name>", []string{"session"}},
			{"-p, --prompt <text>", []string{"p", "prompt"}},
			{"-C, --cd, --cwd <dir>", []string{"C", "cd", "cwd"}},
			{"--thinking <level>", []string{"thinking"}},
			{"--approve <policy>", []string{"approve"}},
		},
	},
	{
		title: "Profile & tools:",
		rows: []chatHelpRow{
			{"--profile <dir>", []string{"profile"}},
			{"--tool-sets <sets>", []string{"tool-sets"}},
			{"--tools <path>", []string{"tools"}},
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

Starts interactive chat by default. With a positional prompt or -p/--prompt, runs one
prompt non-interactively and exits. Flags may appear before or after prompt words.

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
[target] may be a 1-based number from 'relay chat' /resume or /sessions lists, an exact
session name, a unique name prefix, or a session directory path. With no target (or with
--last), continues the most recent session in .relay/sessions, like -c/--continue.
Remaining flags and optional trailing prompt are forwarded to 'relay chat'.
`)
}

func printExecUsage(w io.Writer) {
	fmt.Fprint(w, `usage: relay exec [flags] <prompt...>
       relay exec [flags] -p <prompt>
       echo <prompt> | relay exec [flags]

Run a single non-interactive prompt and exit (alias of chat one-shot mode, similar to
'codex exec'). Reads the prompt from positional arguments, -p/--prompt, or piped stdin
when the prompt is omitted or '-'.
`)
}
