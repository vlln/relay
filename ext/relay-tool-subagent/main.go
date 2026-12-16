// Command relay-tool-subagent provides isolated subagent delegation (`subagent` tool)
// over Relay v3's Layer 1 `resident-jsonl` protocol.
// It spawns an isolated `relay chat -p` child session with bounded recursion depth
// and zero internal relay imports.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"relay/ext/procutil"
)

type rpcReq struct {
	Type   string         `json:"type,omitempty"`
	CallID string         `json:"call_id"`
	Name   string         `json:"name"`
	Input  map[string]any `json:"input,omitempty"`
}

var subagentTools = []map[string]any{
	{
		"name":        "subagent",
		"description": "Delegate a focused sub-task to an isolated child agent session with its own fresh context window and return its final response.",
		"parameters": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"prompt":   map[string]any{"type": "string", "description": "Self-contained task prompt for the subagent"},
				"profile":  map[string]any{"type": "string", "description": "Optional frozen EffectiveProfile directory (defaults to parent profile)"},
				"work_dir": map[string]any{"type": "string", "description": "Optional working directory (defaults to parent work_dir)"},
			},
			"required": []string{"prompt"},
		},
	},
}

func main() {
	relayBin := flag.String("relay", "", "path to relay binary")
	defaultProfile := flag.String("profile", "", "default frozen EffectiveProfile directory")
	defaultWorkDir := flag.String("work-dir", ".", "default working directory")
	timeoutMs := flag.Int("timeout-ms", 120000, "default subagent timeout in milliseconds")
	maxDepth := flag.Int("max-depth", 2, "maximum subagent nesting depth")
	listTools := flag.Bool("list-tools", false, "print ToolDeclaration JSON array and exit")
	flag.Parse()

	if *listTools {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(subagentTools)
		return
	}

	var outMu sync.Mutex
	emit := func(v any) {
		outMu.Lock()
		defer outMu.Unlock()
		_ = json.NewEncoder(os.Stdout).Encode(v)
	}

	var cancelMu sync.Mutex
	cancels := make(map[string]context.CancelFunc)

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req rpcReq
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		switch req.Type {
		case "cancel":
			cancelMu.Lock()
			if fn, ok := cancels[req.CallID]; ok {
				fn()
			}
			cancelMu.Unlock()
		case "", "call":
			if req.Name != "subagent" {
				emit(map[string]any{"call_id": req.CallID, "content": fmt.Sprintf("unknown tool %q", req.Name), "is_error": true})
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(*timeoutMs)*time.Millisecond)
			cancelMu.Lock()
			cancels[req.CallID] = cancel
			cancelMu.Unlock()

			go func(r rpcReq, c context.Context, cfn context.CancelFunc) {
				defer func() {
					cfn()
					cancelMu.Lock()
					delete(cancels, r.CallID)
					cancelMu.Unlock()
				}()
				content, isErr := runSubagent(c, *relayBin, *defaultProfile, *defaultWorkDir, *maxDepth, r.Input)
				emit(map[string]any{
					"call_id":  r.CallID,
					"content":  content,
					"is_error": isErr,
				})
			}(req, ctx, cancel)
		default:
			emit(map[string]any{"call_id": req.CallID, "content": fmt.Sprintf("unknown request type %q", req.Type), "is_error": true})
		}
	}
}

func runSubagent(ctx context.Context, relayBin, defaultProfile, defaultWorkDir string, maxDepth int, input map[string]any) (string, bool) {
	depth := 0
	if raw := strings.TrimSpace(os.Getenv("RELAY_SUBAGENT_DEPTH")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			depth = n
		}
	}
	if depth >= maxDepth {
		return fmt.Sprintf("subagent recursion limit reached (depth=%d, max=%d)", depth, maxDepth), true
	}
	prompt, _ := input["prompt"].(string)
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return "prompt is required", true
	}
	prof := defaultProfile
	if p, _ := input["profile"].(string); strings.TrimSpace(p) != "" {
		prof = strings.TrimSpace(p)
	}
	if prof == "" {
		return "profile is required for subagent", true
	}
	wd := defaultWorkDir
	if w, _ := input["work_dir"].(string); strings.TrimSpace(w) != "" {
		wd = strings.TrimSpace(w)
	}
	bin := strings.TrimSpace(relayBin)
	if bin == "" {
		if p, err := exec.LookPath("relay"); err == nil {
			bin = p
		} else {
			return "relay binary not found for subagent", true
		}
	}

	sessDir, err := os.MkdirTemp("", "relay-subagent-*")
	if err != nil {
		return err.Error(), true
	}
	defer os.RemoveAll(sessDir)

	args := []string{"chat", "--profile", prof, "--session", sessDir, "--cwd", wd, "-p", prompt}
	cmd := exec.Command(bin, args...)
	procutil.SetGroup(cmd)
	cmd.Env = append(os.Environ(), fmt.Sprintf("RELAY_SUBAGENT_DEPTH=%d", depth+1))

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return fmt.Sprintf("start subagent: %v", err), true
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	var waitErr error
	select {
	case waitErr = <-waitCh:
	case <-ctx.Done():
		_ = procutil.KillGroup(cmd)
		<-waitCh
		return fmt.Sprintf("subagent cancelled/timed out: %v", ctx.Err()), true
	}

	outStr := strings.TrimSpace(stdout.String())
	if waitErr != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = waitErr.Error()
		}
		return fmt.Sprintf("subagent failed (%v): %s", waitErr, errMsg), true
	}
	if outStr == "" {
		return "(subagent produced empty output)", false
	}
	return outStr, false
}
