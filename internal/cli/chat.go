// Package cli implements a thin interactive terminal shell that communicates
// with relay exclusively over its public RPC JSONL contract (never importing internal/kernel).
package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"relay/internal/trace"
)

type ChatConfig struct {
	BinaryPath string
	ProfileDir string
	SessionDir string
	In         io.Reader
	Out        io.Writer
}

// RunChat runs an interactive REPL driving `relay rpc` over stdin/stdout JSONL.
// Supports `/checkout <id>` and `/fork <new-profile-dir> <new-session-dir>`.
func RunChat(cfg ChatConfig) error {
	if cfg.In == nil {
		cfg.In = os.Stdin
	}
	if cfg.Out == nil {
		cfg.Out = os.Stdout
	}

	proc, err := startRPC(cfg.BinaryPath, cfg.ProfileDir, cfg.SessionDir, cfg.Out)
	if err != nil {
		return err
	}
	defer func() {
		proc.stop()
		releaseHerdrAgent()
	}()
	reportStatus(cfg.Out, "idle")

	scanner := bufio.NewScanner(cfg.In)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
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
			if err := proc.send(map[string]any{"type": "checkout", "target_id": targetPtr}); err != nil {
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
			proc.stop()
			res, err := trace.Fork(srcEvents, newSession, "", newProfile, true)
			if err != nil {
				return fmt.Errorf("fork failed: %w", err)
			}
			fmt.Fprintf(cfg.Out, "[forked] session=%s fingerprint=%s boundary=%s\n",
				res.SessionID, res.ProfileFingerprint, res.ForkBoundary)
			cfg.ProfileDir = newProfile
			cfg.SessionDir = newSession
			proc, err = startRPC(cfg.BinaryPath, cfg.ProfileDir, cfg.SessionDir, cfg.Out)
			if err != nil {
				return err
			}
			reportStatus(cfg.Out, "idle")
			continue
		}

		if err := proc.send(map[string]any{"type": "append", "source": "user", "content": line}); err != nil {
			return err
		}
		reportStatus(cfg.Out, "working")
		if err := proc.send(map[string]any{"type": "run"}); err != nil {
			reportStatus(cfg.Out, "idle")
			return err
		}
		proc.waitTurnEnd()
		reportStatus(cfg.Out, "idle")
	}
	return scanner.Err()
}

type rpcClient struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	mu       sync.Mutex
	turnDone chan struct{}
	readDone chan struct{}
	closed   bool
}

func startRPC(binPath, profileDir, sessionDir string, out io.Writer) (*rpcClient, error) {
	cmd := exec.Command(binPath, "rpc", "--profile", profileDir, "--session", sessionDir)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	c := &rpcClient{
		cmd:      cmd,
		stdin:    stdin,
		turnDone: make(chan struct{}, 16),
		readDone: make(chan struct{}),
	}
	readyCh := make(chan struct{}, 1)
	go func() {
		defer close(c.readDone)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var ev map[string]any
			if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
				continue
			}
			switch ev["type"] {
			case "ready":
				select {
				case readyCh <- struct{}{}:
				default:
				}
			case "delta":
				if ev["block_type"] == "text" {
					if txt, _ := ev["text"].(string); txt != "" {
						fmt.Fprint(out, txt)
					}
				}
			case "turn_end":
				fmt.Fprintln(out)
				select {
				case c.turnDone <- struct{}{}:
				default:
				}
			case "error":
				fmt.Fprintf(out, "[error:%v] %v\n", ev["code"], ev["message"])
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

func (c *rpcClient) waitTurnEnd() {
	select {
	case <-c.turnDone:
	case <-c.readDone:
	}
}

func (c *rpcClient) stop() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	_ = c.stdin.Close()
	c.mu.Unlock()
	<-c.readDone
	_ = c.cmd.Wait()
}

func reportStatus(out io.Writer, state string) {
	if os.Getenv("RELAY_OSC_STATUS") == "1" {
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
