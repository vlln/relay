package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"relay/internal/cli"
	"relay/internal/compiler"
	"relay/internal/kernel"
	"relay/internal/profile"
	"relay/internal/provider"
	"relay/internal/tool"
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
	fmt.Fprintln(os.Stderr, "usage: relay <rpc|build|fork|chat> [flags]")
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
	tools := tool.NewManager(prof)
	prov := provider.NewClient(prof)
	sink := kernel.NewJSONLSink(os.Stdout)
	k := kernel.New(prof, log, tools, prov, sink)
	defer k.Close()

	k.ServeRPC(os.Stdin)
	return nil
}

func cmdBuild(args []string) error {
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	src := fs.String("src", "", "source profile directory")
	out := fs.String("out", "", "output frozen EffectiveProfile directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *src == "" || *out == "" {
		return fmt.Errorf("build requires --src and --out")
	}
	res, err := compiler.Build(*src, *out)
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
		BinaryPath: exe,
		ProfileDir: *profileDir,
		SessionDir: *sessionDir,
		In:         os.Stdin,
		Out:        os.Stdout,
	})
}
