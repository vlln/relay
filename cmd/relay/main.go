package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	cli "relay/ext/chat"
	"relay/ext/compiler"
	"relay/internal/kernel"
	"relay/internal/profile"
	"relay/internal/provider"
	"relay/internal/trace"
)

const relayVersion = "3.0.0"

var errUsage = errors.New("usage error")

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(v string) error {
	if strings.TrimSpace(v) != "" {
		*s = append(*s, v)
	}
	return nil
}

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
	case "version", "--version", "-v":
		fmt.Printf("relay %s\n", relayVersion)
		return
	case "help", "--help", "-h":
		usage()
		return
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintf(os.Stderr, "relay: %v\n", err)
		if errors.Is(err, errUsage) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage: relay <command> [flags]

Commands:
  rpc      Run pure Layer 0 Core JSONL RPC microkernel (--profile, --session)
  chat     Run coding agent CLI ([--profile], [--model], [--session|-c], [--cwd], [-p/--prompt])
  build    Compile frozen OS-agnostic v3 EffectiveProfile (--src, --out, --context, --skills, --tool-sets)
  fork     Fork a session trace to a new profile (--from, --to, --profile, --at)
  project  Project a trace to ModelRequest or dataset JSONL (--profile, --session, --mode)
  version  Print relay version`)
}

func cmdRPC(args []string) error {
	fs := flag.NewFlagSet("rpc", flag.ContinueOnError)
	profileDir := fs.String("profile", "", "frozen EffectiveProfile directory")
	sessionDir := fs.String("session", "", "session directory")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if *profileDir == "" || *sessionDir == "" {
		return fmt.Errorf("%w: rpc requires --profile and --session", errUsage)
	}

	prof, err := profile.Load(*profileDir)
	if err != nil {
		return err
	}
	sessionID := filepath.Base(*sessionDir)
	log, err := trace.OpenOrCreate(*sessionDir, sessionID, prof.Fingerprint)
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
	var contextFiles stringSliceFlag
	var skillsDirs stringSliceFlag
	var toolSets stringSliceFlag
	fs.Var(&contextFiles, "context", "repeatable project context file (e.g. --context AGENTS.md)")
	fs.Var(&skillsDirs, "skills", "repeatable skills directory containing <name>/SKILL.md")
	fs.Var(&toolSets, "tool-sets", "repeatable or comma-separated built-in tool sets (fs,shell,pty)")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if *src == "" || *out == "" {
		return fmt.Errorf("%w: build requires --src and --out", errUsage)
	}
	res, err := compiler.BuildWithOptions(*src, *out, compiler.BuildOptions{
		ContextFiles: contextFiles,
		SkillsDirs:   skillsDirs,
		ToolSets:     toolSets,
	})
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
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if *src == "" || *dst == "" || *newProfile == "" {
		return fmt.Errorf("%w: fork requires --from, --to, and --profile", errUsage)
	}
	res, err := trace.Fork(*src, *dst, *entryID, *newProfile, *stripThinking)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(res)
}

func cmdChat(args []string) error {
	fs := flag.NewFlagSet("chat", flag.ContinueOnError)
	profileDir := fs.String("profile", "", "optional frozen EffectiveProfile directory (auto-compiled if omitted)")
	modelSpec := fs.String("model", "", "optional model or <protocol>/<model> override for zero-config mode")
	sessionDir := fs.String("session", "", "session directory")
	var cont bool
	fs.BoolVar(&cont, "c", false, "continue most recent session in .relay/sessions")
	fs.BoolVar(&cont, "continue", false, "continue most recent session in .relay/sessions")
	toolsCfg := fs.String("tools", "", "optional external tools JSON config")
	workDir := fs.String("cwd", "", "optional working directory for built-in local tools")
	toolTimeout := fs.Duration("tool-timeout", 60*time.Second, "default timeout for local tools")
	maxRetries := fs.Int("max-retries", 3, "max retries for retryable provider errors (<0 disables)")
	compactAt := fs.Int("compact-at", 0, "input token threshold for relay-compact (0 disables)")
	keepSteps := fs.Int("keep-steps", 4, "recent assistant steps kept after compaction")
	approveMode := fs.String("approve", "auto", "tool approval policy: auto | ask")
	var prompt string
	fs.StringVar(&prompt, "p", "", "run a single non-interactive prompt and exit")
	fs.StringVar(&prompt, "prompt", "", "run a single non-interactive prompt and exit")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	baseDir := *workDir
	if baseDir == "" {
		baseDir = "."
	}
	if *sessionDir == "" {
		sessionsRoot := filepath.Join(baseDir, ".relay", "sessions")
		if cont {
			latest, err := compiler.LatestSession(sessionsRoot)
			if err != nil {
				return err
			}
			*sessionDir = latest
		} else {
			*sessionDir = filepath.Join(sessionsRoot, time.Now().Format("20060102-150405"))
		}
	}
	if *profileDir == "" && cont && *modelSpec == "" {
		if log, err := trace.Open(*sessionDir); err == nil {
			fp := log.Header().ProfileFingerprint
			_ = log.Close()
			if fp != "" {
				cand := filepath.Join(baseDir, ".relay", "profiles", compiler.ShortFingerprint(fp))
				if p, err := profile.Load(cand); err == nil && p.Fingerprint == fp {
					*profileDir = p.Dir
				}
			}
		}
	}
	if *profileDir == "" {
		res, err := compiler.BuildAuto(compiler.AutoConfig{
			WorkDir:   baseDir,
			ModelSpec: *modelSpec,
		})
		if err != nil {
			return err
		}
		*profileDir = res.OutDir
	}
	if cont {
		if targetProf, err := profile.Load(*profileDir); err == nil {
			if log, err := trace.Open(*sessionDir); err == nil {
				sessFP := log.Header().ProfileFingerprint
				_ = log.Close()
				if sessFP != "" && sessFP != targetProf.Fingerprint {
					forkedSess := filepath.Join(filepath.Dir(*sessionDir), time.Now().Format("20060102-150405.000")+"-model")
					if _, ferr := trace.Fork(*sessionDir, forkedSess, "", *profileDir, true); ferr != nil {
						return fmt.Errorf("fork continued session for new profile: %w", ferr)
					}
					fmt.Fprintf(os.Stderr, "[chat] forked session=%s for updated profile\n", forkedSess)
					*sessionDir = forkedSess
				}
			}
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return cli.RunChat(cli.ChatConfig{
		BinaryPath:           exe,
		ProfileDir:           *profileDir,
		SessionDir:           *sessionDir,
		ToolsConfigPath:      *toolsCfg,
		WorkDir:              *workDir,
		ToolTimeout:          *toolTimeout,
		MaxRetries:           *maxRetries,
		CompactAtInputTokens: *compactAt,
		KeepLastSteps:        *keepSteps,
		ApproveMode:          *approveMode,
		Prompt:               prompt,
		In:                   os.Stdin,
		Out:                  os.Stdout,
		ErrOut:               os.Stderr,
	})
}

func cmdProject(args []string) error {
	fs := flag.NewFlagSet("project", flag.ContinueOnError)
	profileDir := fs.String("profile", "", "frozen EffectiveProfile directory")
	sessionDir := fs.String("session", "", "session directory")
	entryID := fs.String("at", "", "optional entry id (defaults to active leaf)")
	mode := fs.String("mode", "request", "output mode: request | dataset")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if *profileDir == "" || *sessionDir == "" {
		return fmt.Errorf("%w: project requires --profile and --session", errUsage)
	}
	prof, err := profile.Load(*profileDir)
	if err != nil {
		return err
	}
	log, err := trace.Open(*sessionDir)
	if err != nil {
		return err
	}
	defer log.Close()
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
		return enc.Encode(trace.ProjectWithBlobStrings(prof, path, log.ReadBlobStringCached))
	case "dataset":
		hdr := log.Header()
		inherited := make(map[string]bool)
		if hdr.ForkBoundary != nil && *hdr.ForkBoundary != "" {
			for _, ent := range path {
				inherited[ent.ID] = true
				if ent.ID == *hdr.ForkBoundary {
					break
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
					"request":                    trace.ProjectWithBlobStrings(prof, path[:i], log.ReadBlobStringCached),
					"action":                     e,
				}
				if err := enc.Encode(row); err != nil {
					return err
				}
			}
		}
		return nil
	default:
		return fmt.Errorf("%w: unsupported mode %q (want request or dataset)", errUsage, *mode)
	}
}
