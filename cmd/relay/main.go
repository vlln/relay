package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"relay/internal/cli"
	"relay/internal/compiler"
	"relay/internal/kernel"
	"relay/internal/profile"
	"relay/internal/provider"
	"relay/internal/trace"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "rpc":
		err = cmdRPC(os.Args[2:])
	case "build":
		err = cmdBuild(os.Args[2:])
	case "fork":
		err = cmdFork(os.Args[2:])
	case "project":
		err = cmdProject(os.Args[2:])
	case "chat":
		err = cmdChat(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "relay: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: relay <rpc|build|fork|project|chat> [flags]")
}

func cmdRPC(args []string) error {
	fs := flag.NewFlagSet("rpc", flag.ContinueOnError)
	profileDir := fs.String("profile", "", "frozen EffectiveProfile directory")
	sessionDir := fs.String("session", "", "session directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *profileDir == "" || *sessionDir == "" {
		return fmt.Errorf("rpc requires --profile and --session")
	}

	prof, err := profile.Load(*profileDir)
	if err != nil {
		return err
	}
	eventsPath := filepath.Join(*sessionDir, "events.jsonl")
	sessionID := filepath.Base(*sessionDir)
	log, err := trace.OpenOrCreate(eventsPath, sessionID, prof.Fingerprint)
	if err != nil {
		return err
	}
	prov := provider.NewClient(prof)
	sink := kernel.NewJSONLSink(os.Stdout)
	k := kernel.New(prof, log, prov, sink)
	defer k.Close()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		if _, ok := <-sigCh; ok {
			k.Close()
			os.Exit(0)
		}
	}()
	defer signal.Stop(sigCh)

	k.ServeRPC(os.Stdin)
	return nil
}

func cmdBuild(args []string) error {
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	src := fs.String("src", "", "source profile directory")
	out := fs.String("out", "", "output frozen EffectiveProfile directory")
	contextFiles := fs.String("context", "", "comma-separated project context files (e.g. AGENTS.md)")
	skillsDirs := fs.String("skills", "", "comma-separated skill directories containing <name>/SKILL.md")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *src == "" || *out == "" {
		return fmt.Errorf("build requires --src and --out")
	}
	var opts compiler.BuildOptions
	if *contextFiles != "" {
		opts.ContextFiles = strings.Split(*contextFiles, ",")
	}
	if *skillsDirs != "" {
		opts.SkillsDirs = strings.Split(*skillsDirs, ",")
	}
	res, err := compiler.BuildWithOptions(*src, *out, opts)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(res)
}

func cmdFork(args []string) error {
	fs := flag.NewFlagSet("fork", flag.ContinueOnError)
	src := fs.String("from", "", "source session directory")
	dst := fs.String("to", "", "destination session directory")
	entryID := fs.String("at", "", "optional source entry id (defaults to active leaf)")
	newProfile := fs.String("profile", "", "target frozen EffectiveProfile directory")
	stripThinking := fs.Bool("strip-thinking-signatures", true, "strip encrypted thinking signatures at fork boundary")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *src == "" || *dst == "" || *newProfile == "" {
		return fmt.Errorf("fork requires --from, --to, and --profile")
	}
	res, err := trace.Fork(filepath.Join(*src, "events.jsonl"), *dst, *entryID, *newProfile, *stripThinking)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(res)
}

func cmdChat(args []string) error {
	fs := flag.NewFlagSet("chat", flag.ContinueOnError)
	profileDir := fs.String("profile", "", "frozen EffectiveProfile directory")
	sessionDir := fs.String("session", "", "session directory")
	toolsCfg := fs.String("tools", "", "optional external tools JSON config")
	prompt := fs.String("p", "", "run a single non-interactive prompt and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *profileDir == "" || *sessionDir == "" {
		return fmt.Errorf("chat requires --profile and --session")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return cli.RunChat(cli.ChatConfig{
		BinaryPath:      exe,
		ProfileDir:      *profileDir,
		SessionDir:      *sessionDir,
		ToolsConfigPath: *toolsCfg,
		Prompt:          *prompt,
		In:              os.Stdin,
		Out:             os.Stdout,
		ErrOut:          os.Stderr,
	})
}

func cmdProject(args []string) error {
	fs := flag.NewFlagSet("project", flag.ContinueOnError)
	profileDir := fs.String("profile", "", "frozen EffectiveProfile directory")
	sessionDir := fs.String("session", "", "session directory")
	entryID := fs.String("at", "", "optional entry id (defaults to active leaf)")
	mode := fs.String("mode", "request", "output mode: request | dataset")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *profileDir == "" || *sessionDir == "" {
		return fmt.Errorf("project requires --profile and --session")
	}
	prof, err := profile.Load(*profileDir)
	if err != nil {
		return err
	}
	eventsPath := filepath.Join(*sessionDir, "events.jsonl")
	log, err := trace.Open(eventsPath)
	if err != nil {
		return err
	}
	if hdr := log.Header(); hdr.ProfileFingerprint != "" && prof.Fingerprint != hdr.ProfileFingerprint {
		return fmt.Errorf("profile fingerprint mismatch: profile=%s session=%s", prof.Fingerprint, hdr.ProfileFingerprint)
	}
	target := *entryID
	if target == "" {
		target = log.ActiveLeafID()
	}
	path := log.PathToRoot(target)
	if target != "" && len(path) == 0 {
		return fmt.Errorf("entry %q not found in session", target)
	}
	enc := json.NewEncoder(os.Stdout)
	switch *mode {
	case "request":
		return enc.Encode(trace.Project(prof, path))
	case "dataset":
		hdr := log.Header()
		inherited := make(map[string]bool)
		if hdr.ForkBoundary != nil && *hdr.ForkBoundary != "" {
			if rawLines, rerr := os.ReadFile(eventsPath); rerr == nil {
				for _, ln := range bytes.Split(rawLines, []byte("\n")) {
					var ent trace.Entry
					if json.Unmarshal(ln, &ent) == nil && ent.ID != "" {
						inherited[ent.ID] = true
						if ent.ID == *hdr.ForkBoundary {
							break
						}
					}
				}
			}
		}
		for i, e := range path {
			if e.Type == trace.TypeAction {
				mask := 1
				if inherited[e.ID] {
					mask = 0
				}
				row := map[string]any{
					"session_id":                 hdr.ID,
					"entry_id":                   e.ID,
					"profile_fingerprint":        hdr.ProfileFingerprint,
					"parent_profile_fingerprint": hdr.ParentProfileFingerprint,
					"loss_mask":                  mask,
					"request":                    trace.Project(prof, path[:i]),
					"action":                     e,
				}
				if err := enc.Encode(row); err != nil {
					return err
				}
			}
		}
		return nil
	default:
		return fmt.Errorf("unsupported mode %q (want request or dataset)", *mode)
	}
}
