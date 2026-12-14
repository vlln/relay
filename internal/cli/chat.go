// Package cli implements a ready-to-run interactive CLI Agent composing Layer 0 (`relay rpc`)
// with Layer 1 (`internal/runtime`) over the public RPC JSONL contract (never importing internal/kernel).
package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"relay/internal/runtime"
	"relay/internal/trace"
)

type ChatConfig struct {
	BinaryPath      string
	ProfileDir      string
	SessionDir      string
	ToolsConfigPath string
	WorkDir         string
	ToolTimeout     time.Duration
	Prompt          string
	In              io.Reader
	Out             io.Writer
	ErrOut          io.Writer
}

// RunChat runs an interactive REPL (or single-shot `-p` prompt) driving `relay rpc` (Layer 0)
// + `internal/runtime` (Layer 1). Supports `/checkout <id>` and `/fork <new-profile-dir> <new-session-dir>`.
func RunChat(cfg ChatConfig) error {
	isStdin := cfg.Prompt == "" && (cfg.In == nil || cfg.In == os.Stdin)
	if cfg.In == nil {
		cfg.In = os.Stdin
	}
	if cfg.Out == nil {
		cfg.Out = os.Stdout
	}
	if cfg.ErrOut == nil {
		cfg.ErrOut = os.Stderr
	}

	reg := runtime.NewRegistry()
	toolTimeout := cfg.ToolTimeout
	if toolTimeout <= 0 {
		toolTimeout = 60 * time.Second
	}
	reg.RegisterBuiltinsInDir(toolTimeout, cfg.WorkDir)
	reg.RegisterSkills(filepath.Join(cfg.ProfileDir, "skills"))
	if cfg.ToolsConfigPath != "" {
		if err := reg.LoadExternalFile(cfg.ToolsConfigPath); err != nil {
			return err
		}
	}
	defer reg.Close()

	proc, err := startRPC(cfg.BinaryPath, cfg.ProfileDir, cfg.SessionDir, cfg.Out, cfg.ErrOut)
	if err != nil {
		return err
	}
	var procMu sync.Mutex
	getProc := func() *rpcClient {
		procMu.Lock()
		defer procMu.Unlock()
		return proc
	}
	setProc := func(p *rpcClient) {
		procMu.Lock()
		proc = p
		procMu.Unlock()
	}
	defer func() {
		if p := getProc(); p != nil {
			p.stop()
		}
		releaseHerdrAgent()
	}()
	reportStatus(cfg.Out, "idle")

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()

	var turnMu sync.Mutex
	var turnCancel context.CancelFunc
	var lastAbortAt time.Time
	var toolWG sync.WaitGroup

	if isStdin || cfg.Prompt != "" {
		sigCh := make(chan os.Signal, 2)
		sigs := append([]os.Signal{os.Interrupt}, shutdownSignals...)
		signal.Notify(sigCh, sigs...)
		defer signal.Stop(sigCh)
		go func() {
			for sig := range sigCh {
				if sig == os.Interrupt && cfg.Prompt == "" {
					turnMu.Lock()
					tc := turnCancel
					if tc != nil {
						lastAbortAt = time.Now()
					}
					recentAbort := time.Since(lastAbortAt) < time.Second
					turnMu.Unlock()
					if tc != nil {
						// Cancel active turn/tool (LSP soft cancel or bash process group kill) without exiting REPL.
						tc()
						if p := getProc(); p != nil {
							_ = p.send(map[string]any{"type": "abort"})
						}
						continue
					}
					if recentAbort {
						// Absorb panic double-tap Ctrl-C immediately after cancelling a turn.
						continue
					}
				}
				// Fatal shutdown signal (SIGHUP from PTY close / SIGTERM / idle or -p SIGINT):
				// cancel all active tool executions, wait for process-group cleanup, then exit cleanly.
				cancelRun()
				toolWG.Wait()
				reg.Close()
				if p := getProc(); p != nil {
					p.stop()
				}
				releaseHerdrAgent()
				os.Exit(0)
			}
		}()
	}

	runPrompt := func(line string) error {
		p := getProc()
		if err := p.send(map[string]any{"type": "append", "source": "user", "content": line}); err != nil {
			return err
		}
		reportStatus(cfg.Out, "working")
		tctx, tcancel := context.WithCancel(runCtx)
		turnMu.Lock()
		turnCancel = tcancel
		turnMu.Unlock()

		var turnErr error
		for {
			if err := p.send(map[string]any{"type": "run"}); err != nil {
				turnErr = err
				break
			}
			end := p.waitTurnEnd()
			if end.Status == "closed" {
				turnErr = fmt.Errorf("relay rpc exited unexpectedly")
				break
			}
			if end.Status != "awaiting_tool" || len(end.PendingToolUses) == 0 {
				break
			}
			var progMu sync.Mutex
			lastCallID := ""
			endsWithNL := true
			if len(end.PendingToolUses) > 0 {
				first := end.PendingToolUses[0]
				fmt.Fprintf(cfg.ErrOut, "[tool:%s]\n", first.Name)
				lastCallID = first.ID
			}
			onProgress := func(callID, name, chunk string) {
				if chunk == "" {
					return
				}
				progMu.Lock()
				defer progMu.Unlock()
				if callID != lastCallID {
					if !endsWithNL {
						fmt.Fprintln(cfg.ErrOut)
					}
					fmt.Fprintf(cfg.ErrOut, "[tool:%s]\n", name)
					lastCallID = callID
				}
				fmt.Fprint(cfg.ErrOut, chunk)
				endsWithNL = strings.HasSuffix(chunk, "\n")
			}
			toolWG.Add(1)
			results, aborted := reg.Execute(tctx, end.PendingToolUses, nil, onProgress)
			toolWG.Done()
			progMu.Lock()
			if !endsWithNL {
				fmt.Fprintln(cfg.ErrOut)
			}
			progMu.Unlock()
			if runCtx.Err() != nil {
				break
			}
			if err := p.send(map[string]any{"type": "append", "source": "tool", "content": results}); err != nil {
				break
			}
			if aborted {
				fmt.Fprintln(cfg.ErrOut, "[aborted]")
				break
			}
		}

		turnMu.Lock()
		turnCancel = nil
		turnMu.Unlock()
		tcancel()
		if inTok, outTok := p.takeUsage(); inTok > 0 || outTok > 0 {
			fmt.Fprintf(cfg.ErrOut, "[usage] in=%d out=%d\n", inTok, outTok)
		}
		reportStatus(cfg.Out, "idle")
		return turnErr
	}

	if cfg.Prompt != "" {
		return runPrompt(cfg.Prompt)
	}

	scanner := bufio.NewScanner(cfg.In)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		if runCtx.Err() != nil {
			break
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if line == "/quit" || line == "/exit" {
			break
		}
		if strings.HasPrefix(line, "/checkout ") {
			target := strings.TrimSpace(strings.TrimPrefix(line, "/checkout "))
			var targetPtr *string
			if target != "" && target != "root" {
				targetPtr = &target
			}
			if err := getProc().send(map[string]any{"type": "checkout", "target_id": targetPtr}); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, "/fork ") {
			fields := strings.Fields(strings.TrimPrefix(line, "/fork "))
			if len(fields) < 2 {
				fmt.Fprintln(cfg.Out, "[chat] usage: /fork <new-profile-dir> <new-session-dir>")
				continue
			}
			newProfile, newSession := fields[0], fields[1]
			srcEvents := filepath.Join(cfg.SessionDir, "events.jsonl")
			getProc().stop()
			res, err := trace.Fork(srcEvents, newSession, "", newProfile, true)
			if err != nil {
				return fmt.Errorf("fork failed: %w", err)
			}
			fmt.Fprintf(cfg.Out, "[forked] session=%s fingerprint=%s boundary=%s\n",
				res.SessionID, res.ProfileFingerprint, res.ForkBoundary)
			cfg.ProfileDir = newProfile
			cfg.SessionDir = newSession
			nextProc, err := startRPC(cfg.BinaryPath, cfg.ProfileDir, cfg.SessionDir, cfg.Out, cfg.ErrOut)
			if err != nil {
				return err
			}
			setProc(nextProc)
			reportStatus(cfg.Out, "idle")
			continue
		}

		if err := runPrompt(line); err != nil {
			if runCtx.Err() != nil {
				break
			}
			return err
		}
		if runCtx.Err() != nil {
			break
		}
	}
	return scanner.Err()
}

type turnEndEvent struct {
	Status          string        `json:"status"`
	PendingToolUses []trace.Block `json:"pending_tool_uses"`
}

type rpcClient struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	mu        sync.Mutex
	turnDone  chan turnEndEvent
	readDone  chan struct{}
	closed    bool
	usageMu   sync.Mutex
	inTokens  int
	outTokens int
}

func startRPC(binPath, profileDir, sessionDir string, out, errOut io.Writer) (*rpcClient, error) {
	cmd := exec.Command(binPath, "rpc", "--profile", profileDir, "--session", sessionDir)
	isolateChildProcess(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = errOut
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	c := &rpcClient{
		cmd:      cmd,
		stdin:    stdin,
		turnDone: make(chan turnEndEvent, 16),
		readDone: make(chan struct{}),
	}
	readyCh := make(chan struct{}, 1)
	go func() {
		defer close(c.readDone)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		outEndsWithNL := true
		for sc.Scan() {
			raw := sc.Bytes()
			var ev map[string]any
			if err := json.Unmarshal(raw, &ev); err != nil {
				continue
			}
			switch ev["type"] {
			case "ready":
				if pts, ok := ev["pending_tool_uses"].([]any); ok && len(pts) > 0 {
					fmt.Fprintf(errOut, "[chat] session has %d unresolved tool_use block(s) from prior run\n", len(pts))
				}
				select {
				case readyCh <- struct{}{}:
				default:
				}
			case "trace":
				if entry, ok := ev["entry"].(map[string]any); ok && entry["type"] == "action" {
					if u, ok := entry["usage"].(map[string]any); ok {
						inTok, _ := u["input_tokens"].(float64)
						outTok, _ := u["output_tokens"].(float64)
						c.usageMu.Lock()
						c.inTokens += int(inTok)
						c.outTokens += int(outTok)
						c.usageMu.Unlock()
					}
				}
			case "delta":
				if ev["block_type"] == "text" {
					if txt, _ := ev["text"].(string); txt != "" {
						fmt.Fprint(out, txt)
						outEndsWithNL = strings.HasSuffix(txt, "\n")
					}
				}
			case "turn_end":
				var te turnEndEvent
				_ = json.Unmarshal(raw, &te)
				if te.Status != "awaiting_tool" || !outEndsWithNL {
					fmt.Fprintln(out)
					outEndsWithNL = true
				}
				if te.Status == "aborted" {
					fmt.Fprintln(errOut, "[aborted]")
				}
				select {
				case c.turnDone <- te:
				default:
				}
			case "error":
				fmt.Fprintf(errOut, "[error:%v] %v\n", ev["code"], ev["message"])
			}
		}
	}()
	select {
	case <-readyCh:
		return c, nil
	case <-c.readDone:
		err := cmd.Wait()
		if err == nil {
			err = fmt.Errorf("relay rpc exited before ready")
		}
		return nil, err
	}
}

func (c *rpcClient) takeUsage() (int, int) {
	c.usageMu.Lock()
	defer c.usageMu.Unlock()
	in, out := c.inTokens, c.outTokens
	c.inTokens, c.outTokens = 0, 0
	return in, out
}

func (c *rpcClient) send(frame map[string]any) error {
	b, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err = c.stdin.Write(b)
	return err
}

func (c *rpcClient) waitTurnEnd() turnEndEvent {
	select {
	case te := <-c.turnDone:
		return te
	case <-c.readDone:
		return turnEndEvent{Status: "closed"}
	}
}

func (c *rpcClient) stop() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	_, _ = c.stdin.Write([]byte(`{"type":"abort"}` + "\n"))
	_ = c.stdin.Close()
	c.mu.Unlock()
	<-c.readDone
	_ = c.cmd.Wait()
}

func isTTYWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && (fi.Mode()&os.ModeCharDevice) != 0
}

func reportStatus(out io.Writer, state string) {
	if os.Getenv("RELAY_OSC_STATUS") == "1" && isTTYWriter(out) {
		fmt.Fprintf(out, "\x1b]7501;state=%s:app=relay\x1b\\", state)
	}
	sendHerdrRPC("pane.report_agent", map[string]any{
		"source": "relay",
		"agent":  "relay",
		"state":  state,
	})
}

func releaseHerdrAgent() {
	sendHerdrRPC("pane.release_agent", map[string]any{
		"source": "relay",
		"agent":  "relay",
	})
}

func sendHerdrRPC(method string, params map[string]any) {
	sock := os.Getenv("HERDR_SOCKET_PATH")
	paneID := os.Getenv("HERDR_PANE_ID")
	if sock == "" || paneID == "" {
		return
	}
	params["pane_id"] = paneID
	payload, err := json.Marshal(map[string]any{
		"id":     "relay",
		"method": method,
		"params": params,
	})
	if err != nil {
		return
	}
	payload = append(payload, '\n')
	conn, err := net.DialTimeout("unix", sock, 500*time.Millisecond)
	if err != nil {
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
	_, _ = conn.Write(payload)
	var buf [256]byte
	_, _ = conn.Read(buf[:])
}
