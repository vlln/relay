// Package rpcclient implements the shared asynchronous Layer 1 client for
// `relay rpc` (Layer 0 microkernel), managing process lifecycle, non-blocking
// Mailbox writes (append/run/abort/checkout), usage/error tracking, and egress
// event dispatch.
package rpcclient

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"relay/ext/procutil"
	"relay/internal/trace"
)

type TurnEnd struct {
	Status          string        `json:"status"`
	ActiveLeafID    string        `json:"active_leaf_id,omitempty"`
	PendingToolUses []trace.Block `json:"pending_tool_uses"`
	Error           *string       `json:"error,omitempty"`
}

type Config struct {
	BinaryPath   string
	DaemonSocket string
	Mode         string // optional daemon attach mode: "rw" (default) or "ro"
	ProfileDir   string
	SessionDir   string
	Stderr       io.Writer
	OnReady      func(pendingToolUses []any)
	OnDelta      func(blockType, text string)
	OnToolCall   func(toolUseID, toolName string)
	OnTrace      func(raw []byte)
	OnCheckout   func(branch, leaf string)
	OnError      func(code, msg string, retryable bool)
}

type Client struct {
	cmd                 *exec.Cmd
	conn                net.Conn
	mode                string
	stdin               io.WriteCloser
	mu                  sync.Mutex
	turnDone            chan TurnEnd
	checkoutAck         chan struct{}
	readDone            chan struct{}
	closed              bool
	stateMu             sync.Mutex
	inTokens            int
	outTokens           int
	cacheReadTokens     int
	cacheWriteTokens    int
	lastErrCode         string
	lastErrMsg          string
	lastErrRetryable    bool
	lastErrRetryAfterMs int
	stepSawOutput       bool
	sessionID           string
	activeLeafID        string
}

func Start(cfg Config) (*Client, error) {
	var (
		cmd    *exec.Cmd
		conn   net.Conn
		stdin  io.WriteCloser
		stdout io.Reader
	)
	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if mode == "" {
		mode = "rw"
	}
	if sock := strings.TrimSpace(cfg.DaemonSocket); sock != "" {
		dialed, err := net.DialTimeout("unix", sock, 5*time.Second)
		if err != nil {
			return nil, fmt.Errorf("dial relay daemon %s: %w", sock, err)
		}
		hs, err := json.Marshal(map[string]any{
			"type":        "attach",
			"session_dir": cfg.SessionDir,
			"profile_dir": cfg.ProfileDir,
			"mode":        mode,
		})
		if err != nil {
			_ = dialed.Close()
			return nil, err
		}
		if _, err := dialed.Write(append(hs, '\n')); err != nil {
			_ = dialed.Close()
			return nil, fmt.Errorf("send daemon attach: %w", err)
		}
		conn = dialed
		stdin = dialed
		stdout = dialed
	} else {
		cmd = exec.Command(cfg.BinaryPath, "rpc", "--profile", cfg.ProfileDir, "--session", cfg.SessionDir)
		procutil.SetGroup(cmd)
		var err error
		stdin, err = cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		stdout, err = cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if cfg.Stderr != nil {
			cmd.Stderr = cfg.Stderr
		} else {
			cmd.Stderr = os.Stderr
		}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
	}

	c := &Client{
		cmd:         cmd,
		conn:        conn,
		mode:        mode,
		stdin:       stdin,
		turnDone:    make(chan TurnEnd, 16),
		checkoutAck: make(chan struct{}, 1),
		readDone:    make(chan struct{}),
	}
	readyCh := make(chan struct{}, 1)
	go func() {
		defer close(c.readDone)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for sc.Scan() {
			raw := sc.Bytes()
			var ev map[string]any
			if err := json.Unmarshal(raw, &ev); err != nil {
				continue
			}
			switch ev["type"] {
			case "ready":
				c.stateMu.Lock()
				c.sessionID, _ = ev["session_id"].(string)
				c.activeLeafID, _ = ev["active_leaf_id"].(string)
				c.stateMu.Unlock()
				if cfg.OnReady != nil {
					if pts, ok := ev["pending_tool_uses"].([]any); ok && len(pts) > 0 {
						cfg.OnReady(pts)
					}
				}
				select {
				case readyCh <- struct{}{}:
				default:
				}
			case "trace":
				if cfg.OnTrace != nil {
					cfg.OnTrace(raw)
				}
				if entry, ok := ev["entry"].(map[string]any); ok {
					if eid, _ := entry["id"].(string); eid != "" {
						c.stateMu.Lock()
						c.activeLeafID = eid
						c.stateMu.Unlock()
					}
					if entry["type"] == "action" {
						var inTok, outTok, crTok, cwTok float64
						if u, ok := entry["usage"].(map[string]any); ok {
							inTok, _ = u["input"].(float64)
							outTok, _ = u["output"].(float64)
							crTok, _ = u["cache_read"].(float64)
							cwTok, _ = u["cache_write"].(float64)
						}
						c.stateMu.Lock()
						c.inTokens += int(inTok)
						c.outTokens += int(outTok)
						c.cacheReadTokens += int(crTok)
						c.cacheWriteTokens += int(cwTok)
						c.stateMu.Unlock()
					}
				}
			case "delta":
				bt, _ := ev["block_type"].(string)
				txt, _ := ev["text"].(string)
				name, _ := ev["tool_name"].(string)
				if txt != "" || (bt == "tool_use" && name != "") {
					c.stateMu.Lock()
					c.stepSawOutput = true
					c.stateMu.Unlock()
				}
				if bt == "tool_use" && cfg.OnToolCall != nil && name != "" {
					id, _ := ev["tool_use_id"].(string)
					cfg.OnToolCall(id, name)
				}
				if cfg.OnDelta != nil && txt != "" {
					cfg.OnDelta(bt, txt)
				}
			case "turn_end":
				var te TurnEnd
				_ = json.Unmarshal(raw, &te)
				if te.ActiveLeafID != "" {
					c.stateMu.Lock()
					c.activeLeafID = te.ActiveLeafID
					c.stateMu.Unlock()
				}
				select {
				case c.turnDone <- te:
				default:
				}
			case "ack":
				if ev["verb"] == "checkout" {
					leaf, _ := ev["active_leaf_id"].(string)
					branch, _ := ev["active_branch"].(string)
					c.stateMu.Lock()
					c.activeLeafID = leaf
					c.stateMu.Unlock()
					if cfg.OnCheckout != nil {
						if leaf == "" {
							leaf = "root"
						}
						cfg.OnCheckout(branch, leaf)
					}
					select {
					case c.checkoutAck <- struct{}{}:
					default:
					}
				}
			case "error":
				code, _ := ev["code"].(string)
				msg := fmt.Sprint(ev["message"])
				retryable, _ := ev["retryable"].(bool)
				retryAfterF, _ := ev["retry_after_ms"].(float64)
				c.stateMu.Lock()
				c.lastErrCode = code
				c.lastErrMsg = msg
				c.lastErrRetryable = retryable
				c.lastErrRetryAfterMs = int(retryAfterF)
				c.stateMu.Unlock()
				if cfg.OnError != nil {
					cfg.OnError(code, msg, retryable)
				}
				select {
				case c.checkoutAck <- struct{}{}:
				default:
				}
			}
		}
	}()

	select {
	case <-readyCh:
		return c, nil
	case <-c.readDone:
		if conn != nil {
			_ = conn.Close()
			c.stateMu.Lock()
			code, msg := c.lastErrCode, c.lastErrMsg
			c.stateMu.Unlock()
			if code != "" {
				return nil, fmt.Errorf("relay daemon attach failed (%s): %s", code, msg)
			}
			return nil, fmt.Errorf("relay daemon closed before ready")
		}
		err := cmd.Wait()
		if err == nil {
			err = fmt.Errorf("relay rpc exited before ready")
		}
		return nil, err
	}
}

func (c *Client) Send(frame map[string]any) error {
	b, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return fmt.Errorf("rpc client closed")
	}
	_, err = c.stdin.Write(b)
	return err
}

func (c *Client) AppendUser(content string) error {
	return c.Send(map[string]any{"type": "append", "source": "user", "content": content})
}

func (c *Client) AppendBlocks(blocks []trace.Block) error {
	return c.Send(map[string]any{"type": "append", "source": "user", "content": blocks})
}

func (c *Client) AppendTool(results []trace.Block) error {
	return c.Send(map[string]any{"type": "append", "source": "tool", "content": results})
}

func (c *Client) AppendCompaction(summary, firstKeptID string) error {
	frame := map[string]any{"type": "append", "kind": "compaction", "summary": summary}
	if firstKeptID != "" && firstKeptID != "root" {
		frame["first_kept_id"] = firstKeptID
	}
	return c.Send(frame)
}

func (c *Client) Run() error {
	c.stateMu.Lock()
	c.stepSawOutput = false
	c.stateMu.Unlock()
	return c.Send(map[string]any{"type": "run"})
}

func (c *Client) Abort() error {
	return c.Send(map[string]any{"type": "abort"})
}

func (c *Client) Checkout(targetID *string) error {
	select {
	case <-c.checkoutAck:
	default:
	}
	if err := c.Send(map[string]any{"type": "checkout", "target_id": targetID}); err != nil {
		return err
	}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-c.checkoutAck:
	case <-c.readDone:
	case <-timer.C:
	}
	return nil
}

func (c *Client) WaitTurnEnd() TurnEnd {
	select {
	case te := <-c.turnDone:
		return te
	case <-c.readDone:
		return TurnEnd{Status: "closed"}
	}
}

func (c *Client) Status() (string, string) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	leaf := c.activeLeafID
	if leaf == "" {
		leaf = "root"
	}
	return c.sessionID, leaf
}

func (c *Client) TakeUsage() (int, int) {
	u := c.TakeUsageDetail()
	return u.Input, u.Output
}

// TakeUsageDetail atomically returns and resets the accumulated token usage
// (including prompt-cache read/write counts) since the previous call.
func (c *Client) TakeUsageDetail() trace.Usage {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	u := trace.Usage{
		Input:      c.inTokens,
		Output:     c.outTokens,
		CacheRead:  c.cacheReadTokens,
		CacheWrite: c.cacheWriteTokens,
	}
	c.inTokens, c.outTokens, c.cacheReadTokens, c.cacheWriteTokens = 0, 0, 0, 0
	return u
}

func (c *Client) ClearLastError() {
	c.stateMu.Lock()
	c.lastErrCode = ""
	c.lastErrRetryable = false
	c.lastErrRetryAfterMs = 0
	c.stepSawOutput = false
	c.stateMu.Unlock()
}

func (c *Client) LastError() (string, bool, int) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.lastErrCode, c.lastErrRetryable, c.lastErrRetryAfterMs
}

// StepSawOutput reports whether any delta (text, thinking, or tool call) was
// emitted during the current/most-recent Run step.
func (c *Client) StepSawOutput() bool {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.stepSawOutput
}

func (c *Client) Stop() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	if c.conn != nil {
		if c.mode != "ro" {
			_, _ = c.conn.Write([]byte(`{"type":"abort"}` + "\n"))
		}
		if uc, ok := c.conn.(*net.UnixConn); ok {
			_ = uc.CloseWrite()
		} else {
			_ = c.conn.Close()
		}
		c.mu.Unlock()
		<-c.readDone
		_ = c.conn.Close()
		return
	}
	_, _ = c.stdin.Write([]byte(`{"type":"abort"}` + "\n"))
	_ = c.stdin.Close()
	c.mu.Unlock()
	<-c.readDone
	_ = c.cmd.Wait()
}
