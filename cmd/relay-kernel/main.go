// Command relay-kernel is the single-agent kernel binary for AgentOS.
// It supports single-turn (-p/--print) and long-lived stdin worker modes with
// text, JSON, and stream-json output formats.
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"relay-go/internal/contracts"
	"relay-go/internal/profile"
	"relay-go/internal/runtime"
	"relay-go/internal/session"
)

func main() {
	os.Exit(run())
}

func run() int {
	// Peek at --output-format early for machine-readable errors.
	outputFormat := peekOutputFormat(os.Args)

	agentName := flag.String("agent", "", "Agent profile name under ~/.relay/agents/")
	sessionID := flag.String("session-id", "", "Session ID to resume or create")
	printMode := flag.Bool("p", false, "Single-turn print mode")
	outputFormatFlag := flag.String("output-format", "text", "Output format (text, json, stream-json)")
	includePartial := flag.Bool("include-partial-messages", false, "Include partial provider messages in stream-json output")
	ingressFormat := flag.String("ingress-format", "text", "Ingress format (text, json)")

	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: relay-kernel [options] [first-ingress]\n\nOptions:\n")
		flag.PrintDefaults()
	}

	flag.Parse()

	outFmt := *outputFormatFlag

	relayHome := os.Getenv("RELAY_HOME")
	if relayHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			reportError(outputFormat, fmt.Errorf("cannot determine home directory: %w", err))
			return 1
		}
		relayHome = home + "/.relay"
	}

	agentsRoot := relayHome + "/agents"
	effectiveRoot := relayHome + "/.cache/effective-profiles"
	sessionsRoot := relayHome + "/sessions"

	var profilePath string
	var sessionPath string

	// Resolve session: RELAY_SESSION_ID env > --session-id flag > new UUID
	resumeSessionID := os.Getenv("RELAY_SESSION_ID")
	if resumeSessionID == "" {
		resumeSessionID = *sessionID
	}

	if resumeSessionID != "" {
		// Try to resume existing session
		candidateSessionPath := sessionsRoot + "/" + resumeSessionID
		if _, err := os.Stat(candidateSessionPath + "/kernel/session-layout.json"); os.IsNotExist(err) {
			// Session doesn't exist — need --agent to create
			if *agentName == "" {
				reportError(outputFormat, fmt.Errorf("session %s does not exist; use --agent to create", resumeSessionID))
				return 1
			}
			// Will create below
		} else if err == nil {
			// Session exists, resume it
			// profile is a symlink in the session
			sessionPath = candidateSessionPath
		} else {
			reportError(outputFormat, fmt.Errorf("cannot inspect session %s: %w", resumeSessionID, err))
			return 1
		}
	}

	if sessionPath == "" {
		// Need to create a new session
		if *agentName == "" {
			reportError(outputFormat, fmt.Errorf("--agent is required to create a new session"))
			return 1
		}

		var err error
		profilePath, err = profile.MaterializeEffectiveProfile(*agentName, agentsRoot, effectiveRoot)
		if err != nil {
			reportError(outputFormat, fmt.Errorf("failed to load agent profile: %w", err))
			return 1
		}

		if resumeSessionID == "" {
			resumeSessionID = runtime.NewUUID()
		}
		sessionPath = sessionsRoot + "/" + resumeSessionID
	}

	// Build the kernel engine
	engine, err := session.NewKernelEngine(profilePath, sessionPath)
	if err != nil {
		reportError(outputFormat, fmt.Errorf("failed to create kernel engine: %w", err))
		return 1
	}
	defer engine.Close()

	if err := engine.Init(); err != nil {
		reportError(outputFormat, fmt.Errorf("failed to initialize kernel engine: %w", err))
		return 1
	}

	// Get first ingress from positional args
	firstIngress := strings.Join(flag.Args(), " ")

	// Build egress sink
	egress := buildEgressSink(outFmt, *includePartial)

	if *printMode {
		// Single-turn mode
		if *ingressFormat == "json" {
			reportError(outputFormat, fmt.Errorf("--ingress-format=json is not compatible with --print mode"))
			return 1
		}
		if firstIngress == "" {
			data, _ := os.ReadFile("/dev/stdin")
			firstIngress = strings.TrimSpace(string(data))
		}
		if strings.TrimSpace(firstIngress) == "" {
			reportError(outputFormat, fmt.Errorf("single-turn mode requires a non-empty ingress"))
			return 1
		}
		engine.RunSingleIngress(firstIngress, egress)
	} else {
		// Long-lived worker loop
		if *ingressFormat == "json" {
			engine.RunStdinWorkerLoopJSON(egress, firstIngress)
		} else {
			engine.RunStdinWorkerLoop(egress, firstIngress)
		}
	}

	return 0
}

func buildEgressSink(format string, includePartial bool) contracts.EgressSink {
	switch format {
	case "json":
		return runtime.NewJsonBufferEgressSink()
	case "stream-json":
		return runtime.NewStreamJsonEgressSink(includePartial)
	default:
		return &runtime.TextEgressSink{}
	}
}

func peekOutputFormat(args []string) string {
	for i, a := range args {
		if a == "--output-format" || a == "-output-format" {
			if i+1 < len(args) {
				return args[i+1]
			}
		}
		if strings.HasPrefix(a, "--output-format=") {
			return strings.TrimPrefix(a, "--output-format=")
		}
	}
	return "text"
}

func reportError(outputFormat string, err error) {
	if outputFormat == "stream-json" || outputFormat == "json" {
		fmt.Fprintf(os.Stderr, `{"type":"error","message":%q}`+"\n", err.Error())
	} else {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
	}
}
