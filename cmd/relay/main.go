package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"relay/ext/daemon"
	"relay/ext/provider"
	"relay/ext/rpc"
	"relay/ext/store"
	"relay/ext/toolhost"
	"relay/internal/kernel"
	"relay/internal/trace"
)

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
	if dispatchMulticall() {
		return
	}
	var err error
	if len(os.Args) < 2 {
		err = cmdChat(nil)
	} else {
		switch os.Args[1] {
		case "rpc":
			err = cmdRPC(os.Args[2:])
		case "serve":
			err = cmdServe(os.Args[2:])
		case "build":
			err = cmdBuild(os.Args[2:])
		case "fork":
			err = cmdFork(os.Args[2:])
		case "project":
			err = cmdProject(os.Args[2:])
		case "verify":
			err = cmdVerify(os.Args[2:])
		case "chat":
			err = cmdChat(os.Args[2:])
		case "resume":
			err = cmdResume(os.Args[2:])
		case "help":
			err = cmdHelp(os.Args[2:])
		case "acp":
			err = runACPSubcommand(os.Args[2:])
		case "version", "--version", "-v":
			fmt.Printf("relay %s\n", toolhost.Version)
			return
		case "--help", "-h":
			usage()
			return
		default:
			// Like claude/codex/pi, bare `relay ...` forwards non-subcommand args to chat,
			// so `relay "fix bug"` and `relay -p "fix bug"` work out of the box.
			err = cmdChat(os.Args[1:])
		}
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
	fmt.Fprintln(os.Stderr, `usage: relay [flags] [prompt...]
       relay <command> [flags]

Running 'relay' with no command starts interactive chat ('relay "prompt"' or 'relay -p "prompt"'
runs one prompt and exits; 'echo "prompt" | relay -p' reads piped stdin). Non-subcommand flags
and words are forwarded to 'relay chat'.
Run 'relay help <command>' for detailed command options.

Interactive & one-shot:
  chat     Run coding agent CLI (default when no subcommand is given)
  resume   Resume a session by number/name/prefix (most recent with no target)

Sessions, servers & editor integration:
  acp      Run ACP v1 JSON-RPC server over stdio
  serve    Run optional multi-session Unix-socket daemon
  rpc      Run pure Layer 0 Core JSONL RPC microkernel (--profile, --session)

Trace & profile (Relay-specific):
  build    Compile frozen OS-agnostic v3 EffectiveProfile
  fork     Fork a session trace to a new profile (--from, --to, --profile, --at)
  project  Project a trace to ModelRequest or dataset JSONL
  verify   Verify offline integrity of a session trace and CAS blobs

Other:
  help     Show help for relay or a specific command (e.g. 'relay help chat')
  version  Print relay version`)
}

func cmdRPC(args []string) error {
	fs := flag.NewFlagSet("rpc", flag.ContinueOnError)
	profileDir := fs.String("profile", "", "frozen EffectiveProfile directory")
	sessionDir := fs.String("session", "", "session directory")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return flag.ErrHelp
		}
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if *profileDir == "" || *sessionDir == "" {
		return fmt.Errorf("%w: rpc requires --profile and --session", errUsage)
	}

	prof, err := store.LoadProfile(*profileDir)
	if err != nil {
		return err
	}
	sessionID := filepath.Base(*sessionDir)
	log, err := store.OpenOrCreate(*sessionDir, sessionID, prof.Fingerprint)
	if err != nil {
		return err
	}
	prov := provider.NewClient(prof, provider.WithPromptCacheKey(sessionID))
	sink := rpc.NewJSONLSink(os.Stdout)
	k := kernel.New(prof, log, prov, sink)
	defer k.Close()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		if sig, ok := <-sigCh; ok {
			k.Abort()
			k.WaitIdle()
			k.Close()
			code := 130
			if sig == syscall.SIGTERM {
				code = 143
			}
			os.Exit(code)
		}
	}()
	defer signal.Stop(sigCh)

	rpc.Serve(k, os.Stdin)
	return nil
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	sockPath := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path to listen on")
	idleTTL := fs.Duration("idle-ttl", daemon.DefaultIdleTTL, "idle session hibernation timeout")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return flag.ErrHelp
		}
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	srv := daemon.NewServer(daemon.Config{
		SocketPath: *sockPath,
		IdleTTL:    *idleTTL,
	})
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fmt.Fprintf(os.Stderr, "[relay serve] listening on %s (idle-ttl=%s)\n", srv.SocketPath(), *idleTTL)
	return srv.ListenAndServe(ctx)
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
	fs.Var(&toolSets, "tool-sets", "repeatable or comma-separated built-in tool sets (fs,shell,pty,subagent,web,pi)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return flag.ErrHelp
		}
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
		if errors.Is(err, flag.ErrHelp) {
			return flag.ErrHelp
		}
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if *src == "" || *dst == "" || *newProfile == "" {
		return fmt.Errorf("%w: fork requires --from, --to, and --profile", errUsage)
	}
	res, err := store.Fork(*src, *dst, *entryID, *newProfile, *stripThinking)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(res)
}

func cmdChat(args []string) error {
	return cmdChatWithOptions(args, false)
}

func cmdChatWithOptions(args []string, resumeLatest bool) error {
	flagArgs, posArgs := normalizeChatArgs(args)
	fs := flag.NewFlagSet("chat", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	profileDir := fs.String("profile", "", "optional frozen EffectiveProfile directory (auto-compiled if omitted)")
	var modelSpec string
	fs.StringVar(&modelSpec, "model", "", "model or <protocol>/<model> override for zero-config mode")
	fs.StringVar(&modelSpec, "m", "", "alias for --model")
	thinking := fs.String("thinking", "", "reasoning/thinking level for zero-config mode (off, low, medium, high)")
	var toolSets stringSliceFlag
	fs.Var(&toolSets, "tool-sets", "optional built-in tool sets for zero-config mode (default: pi; options: fs,shell,pty,subagent,web,pi)")
	systemPrompt := fs.String("system-prompt", "", "custom base system prompt file path or inline text (overrides .relay/SYSTEM.md and ~/.relay/SYSTEM.md)")
	sessionDir := fs.String("session", "", "session directory, or number/name/unique prefix of a saved session in .relay/sessions")
	resumeTarget := fs.String("resume", "", "resume an existing session by number, exact name, unique prefix, or session directory path")
	toolsCfg := fs.String("tools", "", "optional external tools JSON config")
	mcpBin := fs.String("mcp-bin", "", "optional path to external relay-mcp binary (defaults to bundled relay-mcp or $RELAY_MCP)")
	noMCP := fs.Bool("no-mcp", false, "disable automatic MCP server loading from config.json / .mcp.json")
	var workDir string
	fs.StringVar(&workDir, "cwd", "", "working directory for built-in local tools (default: current directory)")
	fs.StringVar(&workDir, "C", "", "alias for --cwd")
	toolTimeout := fs.Duration("tool-timeout", 60*time.Second, "default timeout for local tools")
	maxRetries := fs.Int("max-retries", 3, "max retries for retryable provider errors (<0 disables)")
	compactAt := fs.Int("compact-at", 0, "input token threshold for relay-compact (0 disables)")
	keepSteps := fs.Int("keep-steps", 4, "recent assistant steps kept after compaction")
	approveMode := fs.String("approve", "auto", "tool approval policy: auto | ask")
	daemonSock := fs.String("daemon", os.Getenv("RELAY_DAEMON"), "optional relay serve Unix socket path (defaults to $RELAY_DAEMON)")
	var printMode bool
	fs.BoolVar(&printMode, "p", false, "run a single prompt non-interactively and exit (prompt from positional args or piped stdin)")
	fs.Usage = func() { printChatUsage(fs.Output(), fs) }
	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return flag.ErrHelp
		}
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	stdinIsCharDevice := true
	if fi, statErr := os.Stdin.Stat(); statErr == nil {
		stdinIsCharDevice = fi.Mode()&os.ModeCharDevice != 0
	}
	prompt, err := resolveChatPrompt(os.Stdin, stdinIsCharDevice, printMode, posArgs)
	if err != nil {
		return err
	}
	appMode := strings.ToLower(strings.TrimSpace(*approveMode))
	if appMode != "auto" && appMode != "ask" {
		return fmt.Errorf("%w: invalid --approve %q (supported: auto, ask)", errUsage, *approveMode)
	}
	if err := compiler.ValidateToolSets(toolSets); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if _, _, err := compiler.ParseThinking(*thinking); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	baseDir := workDir
	if baseDir == "" {
		baseDir = "."
	}
	sessionsRoot := filepath.Join(baseDir, ".relay", "sessions")
	cont := resumeLatest
	if strings.TrimSpace(*resumeTarget) != "" {
		if strings.TrimSpace(*sessionDir) != "" {
			return fmt.Errorf("%w: cannot combine --resume with --session", errUsage)
		}
		resolved, err := compiler.ResolveResumeSession(sessionsRoot, *resumeTarget)
		if err != nil {
			return fmt.Errorf("%w: %v", errUsage, err)
		}
		*sessionDir = resolved
		cont = true
	} else if strings.TrimSpace(*sessionDir) == "" {
		if cont {
			stdoutIsTTY := false
			if fi, serr := os.Stdout.Stat(); serr == nil {
				stdoutIsTTY = fi.Mode()&os.ModeCharDevice != 0
			}
			if prompt == "" && !printMode && stdinIsCharDevice && stdoutIsTTY {
				picked, ok, err := cli.PickSessionInteractive(sessionsRoot, os.Stdin, os.Stdout)
				if err != nil {
					return err
				}
				if !ok {
					return nil
				}
				*sessionDir = picked
			} else {
				latest, err := compiler.LatestSession(sessionsRoot)
				if err != nil {
					return err
				}
				*sessionDir = latest
			}
		} else {
			*sessionDir = filepath.Join(sessionsRoot, fmt.Sprintf("%s-%s", time.Now().Format("20060102-150405"), store.NewID()[:4]))
		}
	} else {
		resolved, matchedExisting, err := compiler.ResolveSessionDirArg(sessionsRoot, *sessionDir)
		if err != nil {
			return fmt.Errorf("%w: %v", errUsage, err)
		}
		*sessionDir = resolved
		if matchedExisting {
			cont = true
		}
	}
	var sessFP string
	if cont {
		if log, err := store.Open(*sessionDir); err == nil {
			sessFP = log.Header().ProfileFingerprint
			_ = log.Close()
		}
	}
	if *profileDir == "" && sessFP != "" && modelSpec == "" && strings.TrimSpace(*systemPrompt) == "" {
		cand := filepath.Join(baseDir, ".relay", "profiles", compiler.ShortFingerprint(sessFP))
		if p, err := store.LoadProfile(cand); err == nil && p.Fingerprint == sessFP {
			absCand, _ := filepath.Abs(cand)
			*profileDir = absCand
		}
	}
	if *profileDir == "" {
		res, err := compiler.BuildAuto(compiler.AutoConfig{WorkDir: baseDir, ModelSpec: modelSpec, Thinking: *thinking, ToolSets: toolSets, SystemPrompt: *systemPrompt})
		if err != nil {
			return err
		}
		*profileDir = res.OutDir
	}
	if sessFP != "" {
		if targetProf, err := store.LoadProfile(*profileDir); err == nil && targetProf.Fingerprint != sessFP {
			forkedSess := filepath.Join(filepath.Dir(*sessionDir), time.Now().Format("20060102-150405.000")+"-model")
			if _, ferr := store.Fork(*sessionDir, forkedSess, "", *profileDir, true); ferr != nil {
				return fmt.Errorf("fork continued session for new profile: %w", ferr)
			}
			fmt.Fprintf(os.Stderr, "[chat] forked session=%s for updated profile\n", forkedSess)
			*sessionDir = forkedSess
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return cli.RunChat(cli.ChatConfig{
		BinaryPath:           exe,
		DaemonSocket:         *daemonSock,
		ProfileDir:           *profileDir,
		SessionDir:           *sessionDir,
		ToolsConfigPath:      *toolsCfg,
		MCPBin:               *mcpBin,
		NoMCP:                *noMCP,
		WorkDir:              baseDir,
		ToolTimeout:          *toolTimeout,
		MaxRetries:           *maxRetries,
		CompactAtInputTokens: *compactAt,
		KeepLastSteps:        *keepSteps,
		ApproveMode:          *approveMode,
		ModelSpec:            modelSpec,
		Thinking:             *thinking,
		ToolSets:             toolSets,
		SystemPrompt:         *systemPrompt,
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
		if errors.Is(err, flag.ErrHelp) {
			return flag.ErrHelp
		}
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if *profileDir == "" || *sessionDir == "" {
		return fmt.Errorf("%w: project requires --profile and --session", errUsage)
	}
	prof, err := store.LoadProfile(*profileDir)
	if err != nil {
		return err
	}
	log, err := store.Open(*sessionDir)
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
		return enc.Encode(trace.Project(prof, path, log.ReadBlobStringCached))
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
					"request":                    trace.Project(prof, path[:i], log.ReadBlobStringCached),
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

func cmdVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	sessionDir := fs.String("session", "", "session directory")
	profileDir := fs.String("profile", "", "optional EffectiveProfile directory to verify fingerprint")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return flag.ErrHelp
		}
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if *sessionDir == "" {
		return fmt.Errorf("%w: verify requires --session", errUsage)
	}

	l, err := store.Open(*sessionDir)
	if err != nil {
		return fmt.Errorf("open session: %w", err)
	}
	hdr := l.Header()
	_ = l.Close()
	if hdr.Type != trace.TypeSession || hdr.Version != 3 {
		return fmt.Errorf("invalid session header: type=%q version=%d", hdr.Type, hdr.Version)
	}
	if _, ok := hdr.Branches[hdr.HEAD.Branch]; !ok {
		return fmt.Errorf("HEAD branch %q missing from branches", hdr.HEAD.Branch)
	}

	profileVerified := false
	if *profileDir != "" {
		prof, err := store.LoadProfile(*profileDir)
		if err != nil {
			return fmt.Errorf("load profile: %w", err)
		}
		if prof.Fingerprint != hdr.ProfileFingerprint {
			return fmt.Errorf("%w: session=%s profile=%s", trace.ErrProfileMismatch, hdr.ProfileFingerprint, prof.Fingerprint)
		}
		profileVerified = true
	}

	seenIDs := make(map[string]string)
	referencedBlobs := make(map[string]int)
	totalEntries := 0
	for branch := range hdr.Branches {
		recPath := filepath.Join(*sessionDir, "records", branch+".jsonl")
		f, err := os.Open(recPath)
		if err != nil {
			return fmt.Errorf("open branch %q: %w", branch, err)
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
		lineNo := 0
		for sc.Scan() {
			lineNo++
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) == 0 {
				continue
			}
			var ent trace.Entry
			if err := json.Unmarshal(line, &ent); err != nil {
				f.Close()
				return fmt.Errorf("branch %s line %d: corrupt JSON: %w", branch, lineNo, err)
			}
			if ent.ID == "" || ent.Type == "" {
				f.Close()
				return fmt.Errorf("branch %s line %d: missing id or type", branch, lineNo)
			}
			if prev, dup := seenIDs[ent.ID]; dup {
				f.Close()
				return fmt.Errorf("duplicate entry id %q in branches %q and %q", ent.ID, prev, branch)
			}
			seenIDs[ent.ID] = branch
			totalEntries++
			for _, blk := range ent.Content {
				if blk.BlobRef != nil {
					referencedBlobs[blk.BlobRef.SHA256] = blk.BlobRef.ByteLength
				}
			}
		}
		if err := sc.Err(); err != nil {
			f.Close()
			return fmt.Errorf("scan branch %q: %w", branch, err)
		}
		f.Close()
	}

	// Verify all referenced blobs exist with matching size and SHA-256.
	blobsDir := filepath.Join(*sessionDir, "blobs")
	verifiedBlobs := make(map[string]bool)
	verifyBlob := func(expectedHex string, expectedLen int) error {
		if verifiedBlobs[expectedHex] {
			return nil
		}
		raw, err := os.ReadFile(filepath.Join(blobsDir, "sha256-"+expectedHex))
		if err != nil {
			return fmt.Errorf("missing blob sha256-%s: %w", expectedHex, err)
		}
		if expectedLen >= 0 && len(raw) != expectedLen {
			return fmt.Errorf("blob sha256-%s length mismatch: got %d want %d", expectedHex, len(raw), expectedLen)
		}
		sum := sha256.Sum256(raw)
		if got := hex.EncodeToString(sum[:]); got != expectedHex {
			return fmt.Errorf("blob sha256-%s corrupted: actual sha256=%s", expectedHex, got)
		}
		verifiedBlobs[expectedHex] = true
		return nil
	}
	for hexDigest, wantLen := range referencedBlobs {
		if err := verifyBlob(hexDigest, wantLen); err != nil {
			return err
		}
	}
	// Also verify any on-disk sha256-* blobs against their filenames to catch silent bit-rot.
	if entries, err := os.ReadDir(blobsDir); err == nil {
		for _, de := range entries {
			if de.IsDir() || !strings.HasPrefix(de.Name(), "sha256-") {
				continue
			}
			hexDigest := strings.TrimPrefix(de.Name(), "sha256-")
			if err := verifyBlob(hexDigest, -1); err != nil {
				return err
			}
		}
	}

	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"ok":               true,
		"session_id":       hdr.ID,
		"branches":         len(hdr.Branches),
		"entries":          totalEntries,
		"blobs":            len(verifiedBlobs),
		"profile_verified": profileVerified,
	})
}
