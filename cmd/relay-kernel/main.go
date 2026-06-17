// Command relay-kernel is the single-agent kernel process.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"relay-go/internal/profile"
	"relay-go/internal/runtime"
	"relay-go/internal/session"
)

func main() {
	os.Exit(run())
}

func run() int {
	flags := flag.NewFlagSet(os.Args[0], flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	agentName := flags.String("agent", "", "Agent profile name under ~/.relay/agents/")
	sessionAlias := flags.String("session", "", "Session ID to resume or create")
	mode := flags.String("mode", "rpc", "Kernel transport mode (rpc)")
	resumeMode := flags.Bool("resume", false, "Resume the most recent session")
	resumeShort := flags.Bool("r", false, "Resume the most recent session")
	continueMode := flags.Bool("continue", false, "Continue the most recent session")
	continueShort := flags.Bool("c", false, "Continue the most recent session")
	forkSession := flags.String("fork", "", "Fork the specified session and continue the new session")
	noSession := flags.Bool("no-session", false, "Use a temporary session directory and delete it on exit")
	sessionName := flags.String("name", "", "Human-readable session name")
	includePartial := flags.Bool("include-partial-messages", false, "Include partial provider messages in stream-json output")

	flags.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: relay-kernel [options]\n\nrelay-kernel is driven by JSONL ingress on stdin and emits JSONL egress on stdout.\n\nOptions:\n")
		flags.PrintDefaults()
	}

	if err := flags.Parse(os.Args[1:]); err != nil {
		reportError(err)
		return 1
	}
	if *mode != "rpc" {
		reportError(fmt.Errorf("unsupported kernel mode %q; use relay for CLI modes", *mode))
		return 1
	}
	if len(flags.Args()) > 0 {
		reportError(fmt.Errorf("relay-kernel does not accept positional prompts; use relay for CLI modes"))
		return 1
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
		if err := engine.EventLog.AppendSessionInfo(*sessionName); err != nil {
			reportError(fmt.Errorf("failed to set session name: %w", err))
			return 1
		}
	}

	egress := runtime.NewStreamJsonEgressSink(*includePartial)
	engine.RunStdinWorkerLoopJSON(egress, "")
	return 0
}

func sessionExists(sessionPath string) bool {
	if _, err := os.Stat(sessionPath + "/session.json"); err == nil {
		return true
	}
	if _, err := os.Stat(sessionPath + "/kernel/session-layout.json"); err == nil {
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
	for _, name := range []string{"session.json", "events.jsonl", filepath.Join("kernel", "events.jsonl"), filepath.Join("kernel", "session-layout.json")} {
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
