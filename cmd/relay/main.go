// Command relay is the single-agent runtime process.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"relay/internal/contracts"
	"relay/internal/profile"
	"relay/internal/runtime"
	"relay/internal/session"
)

// version 是二进制版本（release 构建经 -ldflags "-X main.version=..." 注入）。
var version = "dev"

func main() {
	os.Exit(run())
}

func run() int {
	flags := flag.NewFlagSet(os.Args[0], flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	agentName := flags.String("agent", "", "Agent profile name under ~/.relay/agents/")
	sessionAlias := flags.String("session", "", "Session ID to resume or create")
	mode := flags.String("mode", "interactive", "Mode (interactive, print, stream-json, rpc)")
	resumeMode := flags.Bool("resume", false, "Resume the most recent session")
	resumeShort := flags.Bool("r", false, "Resume the most recent session")
	continueMode := flags.Bool("continue", false, "Continue the most recent session")
	continueShort := flags.Bool("c", false, "Continue the most recent session")
	forkSession := flags.String("fork", "", "Fork the specified session and continue the new session")
	noSession := flags.Bool("no-session", false, "Use a temporary session directory and delete it on exit")
	sessionName := flags.String("name", "", "Human-readable session name")
	includePartial := flags.Bool("include-partial-messages", false, "Include partial model messages in stream-json output")
	printMode := flags.Bool("p", false, "Single-turn print mode")

	flags.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: relay [options] [prompt]\n\nrelay runs one file-defined agent and can expose its kernel ingress/egress protocol over stdio.\n\nOptions:\n")
		flags.PrintDefaults()
	}

	if err := flags.Parse(os.Args[1:]); err != nil {
		reportError(err)
		return 1
	}
	if *printMode {
		*mode = "print"
	}
	switch *mode {
	case "interactive", "print", "stream-json", "rpc", "acp":
	default:
		reportError(fmt.Errorf("unsupported mode %q", *mode))
		return 1
	}
	positionalPrompt := strings.TrimSpace(strings.Join(flags.Args(), " "))
	if *mode == "rpc" && positionalPrompt != "" {
		reportError(fmt.Errorf("rpc mode does not accept positional prompts"))
		return 1
	}
	if *mode == "acp" && positionalPrompt != "" {
		reportError(fmt.Errorf("acp mode does not accept positional prompts"))
		return 1
	}
	if *mode == "print" || *mode == "stream-json" {
		var err error
		positionalPrompt, err = singleTurnPrompt(*mode, positionalPrompt)
		if err != nil {
			reportError(err)
			return 1
		}
	}
	relayHome := os.Getenv("RELAY_HOME")
	if relayHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			reportError(fmt.Errorf("cannot determine home directory: %w", err))
			return 1
		}
		relayHome = home + "/.relay"
	}

	cwd, err := os.Getwd()
	if err != nil {
		reportError(fmt.Errorf("cannot determine working directory: %w", err))
		return 1
	}
	scopeSearchPath := profile.DefaultScopeSearchPath(cwd, relayHome)
	effectiveRoot := relayHome + "/.cache/effective-profiles"
	_ = os.Setenv("RELAY_EFFECTIVE_PROFILE_ROOT", effectiveRoot)
	sessionsRoot := relayHome + "/sessions"

	// ACP 模式：会话绑定与创建由 ACP 方法驱动（interface-0001 §1），
	// 不走下方 CLI 会话解析与引擎创建路径。
	if *mode == "acp" {
		boundPath, forkSource, err := resolveACPBoundPath(
			sessionsRoot, *sessionAlias, strings.TrimSpace(*forkSession),
			*continueMode || *continueShort || *resumeMode || *resumeShort,
		)
		if err != nil {
			reportError(err)
			return 1
		}
		return runACP(*agentName, boundPath, forkSource, scopeSearchPath, effectiveRoot, sessionsRoot)
	}

	var profilePath string
	var sessionPath string

	// Resolve session: RELAY_SESSION_ID env > --session flag > new UUID
	resumeSessionID := os.Getenv("RELAY_SESSION_ID")
	if resumeSessionID == "" {
		resumeSessionID = *sessionAlias
	}
	if resumeSessionID == "" && (*continueMode || *continueShort || *resumeMode || *resumeShort) {
		latest, err := latestSessionID(sessionsRoot)
		if err != nil {
			reportError(err)
			return 1
		}
		resumeSessionID = latest
	}
	if strings.TrimSpace(*forkSession) != "" {
		resumeSessionID = strings.TrimSpace(*forkSession)
	}
	if strings.TrimSpace(resumeSessionID) != "" {
		resolved, err := resolveSessionID(sessionsRoot, resumeSessionID)
		if err != nil {
			reportError(err)
			return 1
		}
		resumeSessionID = resolved
	}
	if *noSession && resumeSessionID != "" {
		reportError(fmt.Errorf("--no-session cannot be combined with session resume, continue, or fork"))
		return 1
	}

	if resumeSessionID != "" {
		// Try to resume existing session
		candidateSessionPath := sessionsRoot + "/" + resumeSessionID
		if !sessionExists(candidateSessionPath) {
			if *agentName == "" {
				reportError(fmt.Errorf("session %s does not exist; use --agent to create", resumeSessionID))
				return 1
			}
		} else {
			sessionPath = candidateSessionPath
		}
	}

	if sessionPath == "" {
		if *agentName == "" {
			reportError(fmt.Errorf("--agent is required to create a new session"))
			return 1
		}

		var err error
		profilePath, err = profile.MaterializeEffectiveProfileFromScope(*agentName, scopeSearchPath, effectiveRoot)
		if err != nil {
			reportError(fmt.Errorf("failed to load agent profile: %w", err))
			return 1
		}

		if *noSession {
			tmpSessionDir, err := os.MkdirTemp("", "relay-session-*")
			if err != nil {
				reportError(fmt.Errorf("failed to create temporary session: %w", err))
				return 1
			}
			defer os.RemoveAll(tmpSessionDir)
			sessionPath = tmpSessionDir
		} else if resumeSessionID == "" {
			resumeSessionID = runtime.NewUUID()
			sessionPath = sessionsRoot + "/" + resumeSessionID
		} else {
			sessionPath = sessionsRoot + "/" + resumeSessionID
		}
	}

	engine, err := session.NewKernelEngine(profilePath, sessionPath)
	if err != nil {
		reportError(fmt.Errorf("failed to create kernel engine: %w", err))
		return 1
	}
	defer func() {
		engine.Close()
	}()

	if strings.TrimSpace(*forkSession) != "" {
		result, err := engine.ForkSession("")
		if err != nil {
			reportError(fmt.Errorf("failed to fork session: %w", err))
			return 1
		}
		engine.Close()
		engine, err = session.NewKernelEngine("", result.NewSessionDir)
		if err != nil {
			reportError(fmt.Errorf("failed to open forked session: %w", err))
			return 1
		}
	}

	if err := engine.Init(); err != nil {
		reportError(fmt.Errorf("failed to initialize kernel engine: %w", err))
		return 1
	}
	if strings.TrimSpace(*sessionName) != "" {
		if _, err := engine.EventLog.SetName(*sessionName); err != nil {
			reportError(fmt.Errorf("failed to set session name: %w", err))
			return 1
		}
	}

	egress := egressForMode(*mode, *includePartial)
	input, err := ingressInputForMode(*mode, positionalPrompt)
	if err != nil {
		reportError(err)
		return 1
	}
	if input == nil {
		engine.RunStdinWorkerLoopJSON(egress)
	} else {
		engine.RunIngressEventLoop(egress, input)
	}
	return 0
}

func egressForMode(mode string, includePartial bool) interface {
	OnEvent(map[string]any)
	Flush()
} {
	switch mode {
	case "interactive", "print":
		return &runtime.TextEgressSink{}
	default:
		return runtime.NewStreamJsonEgressSink(includePartial)
	}
}

func ingressInputForMode(mode string, positionalPrompt string) (<-chan session.IngressResult, error) {
	if mode == "rpc" {
		return nil, nil
	}
	if mode == "print" || mode == "stream-json" {
		input := make(chan session.IngressResult, 1)
		input <- session.IngressResult{Event: &contracts.IngressEvent{
			Type:    contracts.IngressTypePrompt,
			Content: positionalPrompt,
		}}
		close(input)
		return input, nil
	}

	originalStdin := os.Stdin
	input := make(chan session.IngressResult, 16)

	go func() {
		defer close(input)

		switch mode {
		case "interactive":
			if strings.TrimSpace(positionalPrompt) != "" {
				input <- session.IngressResult{Event: &contracts.IngressEvent{
					Type:    contracts.IngressTypePrompt,
					Content: positionalPrompt,
				}}
			}
			scanner := bufio.NewScanner(originalStdin)
			for scanner.Scan() {
				line := strings.TrimSpace(scanner.Text())
				if line == "" || line == "/steer" {
					continue
				}
				frameType := "prompt"
				if strings.HasPrefix(line, "/steer ") {
					line = strings.TrimSpace(strings.TrimPrefix(line, "/steer "))
					if line == "" {
						continue
					}
					frameType = "steer"
				}
				input <- session.IngressResult{Event: &contracts.IngressEvent{
					Type:    frameType,
					Content: line,
				}}
			}
			if err := scanner.Err(); err != nil {
				input <- session.IngressResult{Err: err}
			}
		}
	}()

	return input, nil
}

func singleTurnPrompt(mode string, positionalPrompt string) (string, error) {
	prompt := positionalPrompt
	if strings.TrimSpace(prompt) == "" {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return "", err
		}
		prompt = strings.TrimSpace(string(data))
	}
	if strings.TrimSpace(prompt) == "" {
		return "", fmt.Errorf("%s mode requires a non-empty prompt", mode)
	}
	return prompt, nil
}

func sessionExists(sessionPath string) bool {
	if _, err := os.Stat(sessionPath + "/session.json"); err == nil {
		return true
	}
	return false
}

func latestSessionID(sessionsRoot string) (string, error) {
	entries, err := os.ReadDir(sessionsRoot)
	if err != nil {
		return "", fmt.Errorf("cannot list sessions: %w", err)
	}
	type candidate struct {
		id      string
		modTime int64
	}
	var candidates []candidate
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		id := entry.Name()
		sessionDir := filepath.Join(sessionsRoot, id)
		if !sessionExists(sessionDir) {
			continue
		}
		modTime := sessionModTime(sessionDir)
		candidates = append(candidates, candidate{id: id, modTime: modTime})
	}
	if len(candidates) == 0 {
		return "", fmt.Errorf("no sessions found")
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].modTime == candidates[j].modTime {
			return candidates[i].id > candidates[j].id
		}
		return candidates[i].modTime > candidates[j].modTime
	})
	return candidates[0].id, nil
}

func resolveSessionID(sessionsRoot string, selector string) (string, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return "", nil
	}
	if sessionExists(filepath.Join(sessionsRoot, selector)) {
		return selector, nil
	}
	entries, err := os.ReadDir(sessionsRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return selector, nil
		}
		return "", fmt.Errorf("cannot list sessions: %w", err)
	}
	var matches []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		id := entry.Name()
		if !strings.HasPrefix(id, selector) {
			continue
		}
		if !sessionExists(filepath.Join(sessionsRoot, id)) {
			continue
		}
		matches = append(matches, id)
	}
	switch len(matches) {
	case 0:
		return selector, nil
	case 1:
		return matches[0], nil
	default:
		sort.Strings(matches)
		return "", fmt.Errorf("session prefix %q is ambiguous: %s", selector, strings.Join(matches, ", "))
	}
}

func sessionModTime(sessionDir string) int64 {
	for _, name := range []string{"session.json", "manifest.json"} {
		info, err := os.Stat(filepath.Join(sessionDir, name))
		if err == nil {
			return info.ModTime().UnixNano()
		}
	}
	return 0
}

func reportError(err error) {
	fmt.Fprintf(os.Stderr, `{"type":"error","message":%q}`+"\n", err.Error())
}
