// Command relay-mcp bridges any standard stdio MCP (Model Context Protocol) server
// to Relay v3's Layer 1 `resident-jsonl` tool protocol, and can export MCP tool
// schemas as Relay v3 `ToolDeclaration` JSON for `relay build`.
//
// Usage:
//
//	relay-mcp [--prefix <ns>] [--cwd <dir>] [--list-tools] [--] <mcp-cmd> [args...]
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
)

var errMCPClosed = errors.New("mcp server closed stdout")

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int64          `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  any             `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpClient struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	writeMu  sync.Mutex
	pendMu   sync.Mutex
	pending  map[int64]chan rpcMessage
	nextID   atomic.Int64
	readDone chan struct{}
	closeMu  sync.Mutex
	closed   bool
}

func startMCP(command string, args []string, cwd string) (*mcpClient, error) {
	cmd := exec.Command(command, args...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.Stderr = os.Stderr
	setProcGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &mcpClient{
		cmd:      cmd,
		stdin:    stdin,
		pending:  make(map[int64]chan rpcMessage),
		readDone: make(chan struct{}),
	}
	go func() {
		defer close(c.readDone)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
		for sc.Scan() {
			var msg rpcMessage
			if err := json.Unmarshal(sc.Bytes(), &msg); err != nil {
				continue
			}
			if msg.ID != nil {
				c.pendMu.Lock()
				ch, ok := c.pending[*msg.ID]
				if ok {
					delete(c.pending, *msg.ID)
				}
				c.pendMu.Unlock()
				if ok {
					ch <- msg
				}
			}
		}
		c.pendMu.Lock()
		for id := range c.pending {
			delete(c.pending, id)
		}
		c.pendMu.Unlock()
	}()
	return c, nil
}

func (c *mcpClient) writeJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.stdin.Write(b)
	return err
}

func (c *mcpClient) notify(method string, params any) error {
	return c.writeJSON(rpcMessage{JSONRPC: "2.0", Method: method, Params: params})
}

func (c *mcpClient) call(ctx context.Context, method string, params any) (int64, rpcMessage, error) {
	id := c.nextID.Add(1)
	ch := make(chan rpcMessage, 1)
	c.pendMu.Lock()
	c.pending[id] = ch
	c.pendMu.Unlock()

	if err := c.writeJSON(rpcMessage{JSONRPC: "2.0", ID: &id, Method: method, Params: params}); err != nil {
		c.pendMu.Lock()
		delete(c.pending, id)
		c.pendMu.Unlock()
		return id, rpcMessage{}, err
	}
	select {
	case resp := <-ch:
		return id, resp, nil
	case <-c.readDone:
		return id, rpcMessage{}, errMCPClosed
	case <-ctx.Done():
		c.pendMu.Lock()
		delete(c.pending, id)
		c.pendMu.Unlock()
		_ = c.notify("notifications/cancelled", map[string]any{
			"requestId": id,
			"reason":    "cancelled by relay",
		})
		return id, rpcMessage{}, ctx.Err()
	}
}

func (c *mcpClient) handshake(ctx context.Context) error {
	_, resp, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "relay-mcp", "version": "3.0.0"},
	})
	if err != nil {
		return fmt.Errorf("mcp initialize: %w", err)
	}
	if resp.Error != nil {
		return fmt.Errorf("mcp initialize error %d: %s", resp.Error.Code, resp.Error.Message)
	}
	return c.notify("notifications/initialized", map[string]any{})
}

func (c *mcpClient) close() {
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return
	}
	c.closed = true
	c.closeMu.Unlock()
	_ = c.stdin.Close()
	killProcGroup(c.cmd)
	<-c.readDone
	_ = c.cmd.Wait()
}

type relayReq struct {
	Type   string         `json:"type,omitempty"`
	CallID string         `json:"call_id"`
	Name   string         `json:"name,omitempty"`
	Input  map[string]any `json:"input,omitempty"`
}

type relayResp struct {
	CallID  string `json:"call_id"`
	Content string `json:"content"`
	IsError bool   `json:"is_error"`
}

func main() {
	cwd := flag.String("cwd", "", "optional working directory for MCP server")
	prefix := flag.String("prefix", "", "optional tool name prefix")
	listTools := flag.Bool("list-tools", false, "export MCP tools/list as Relay v3 ToolDeclaration JSON and exit")
	flag.Parse()

	args := flag.Args()
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: relay-mcp [--prefix <ns>] [--cwd <dir>] [--list-tools] [--] <mcp-cmd> [args...]")
		os.Exit(2)
	}
	mcp, err := startMCP(args[0], args[1:], *cwd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "relay-mcp: start failed: %v\n", err)
		os.Exit(1)
	}
	defer mcp.close()

	if err := mcp.handshake(context.Background()); err != nil {
		fmt.Fprintf(os.Stderr, "relay-mcp: %v\n", err)
		os.Exit(1)
	}

	if *listTools {
		_, resp, err := mcp.call(context.Background(), "tools/list", map[string]any{})
		if err != nil || resp.Error != nil {
			fmt.Fprintf(os.Stderr, "relay-mcp: tools/list failed: err=%v rpcErr=%v\n", err, resp.Error)
			os.Exit(1)
		}
		var parsed struct {
			Tools []struct {
				Name        string         `json:"name"`
				Description string         `json:"description"`
				InputSchema map[string]any `json:"inputSchema"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(resp.Result, &parsed); err != nil {
			fmt.Fprintf(os.Stderr, "relay-mcp: parse tools/list: %v\n", err)
			os.Exit(1)
		}
		decls := make([]map[string]any, 0, len(parsed.Tools))
		for _, t := range parsed.Tools {
			params := t.InputSchema
			if params == nil {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			decls = append(decls, map[string]any{
				"name":        *prefix + t.Name,
				"description": t.Description,
				"parameters":  params,
			})
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(decls)
		return
	}

	// Fail fast if downstream MCP server crashes so Layer 1 residentProcess detects EOF and lazily restarts.
	go func() {
		<-mcp.readDone
		mcp.close()
		os.Exit(1)
	}()

	var outMu sync.Mutex
	emit := func(r relayResp) {
		b, _ := json.Marshal(r)
		outMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		outMu.Unlock()
	}

	var activeMu sync.Mutex
	activeCancels := make(map[string]context.CancelFunc)
	var wg sync.WaitGroup

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req relayReq
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		if req.Type == "cancel" {
			activeMu.Lock()
			if cancel, ok := activeCancels[req.CallID]; ok {
				cancel()
			}
			activeMu.Unlock()
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		activeMu.Lock()
		activeCancels[req.CallID] = cancel
		activeMu.Unlock()

		wg.Add(1)
		go func(r relayReq, cctx context.Context, ccancel context.CancelFunc) {
			defer wg.Done()
			defer func() {
				ccancel()
				activeMu.Lock()
				delete(activeCancels, r.CallID)
				activeMu.Unlock()
			}()
			toolName := strings.TrimPrefix(r.Name, *prefix)
			callArgs := r.Input
			if callArgs == nil {
				callArgs = map[string]any{}
			}
			_, resp, err := mcp.call(cctx, "tools/call", map[string]any{
				"name":      toolName,
				"arguments": callArgs,
			})
			if err != nil {
				if errors.Is(err, errMCPClosed) {
					return
				}
				emit(relayResp{CallID: r.CallID, Content: "aborted", IsError: true})
				return
			}
			if resp.Error != nil {
				emit(relayResp{CallID: r.CallID, Content: fmt.Sprintf("mcp error %d: %s", resp.Error.Code, resp.Error.Message), IsError: true})
				return
			}
			var callRes struct {
				Content []json.RawMessage `json:"content"`
				IsError bool              `json:"isError"`
			}
			if err := json.Unmarshal(resp.Result, &callRes); err != nil {
				emit(relayResp{CallID: r.CallID, Content: string(resp.Result), IsError: false})
				return
			}
			var parts []string
			for _, rawItem := range callRes.Content {
				var item struct {
					Type string `json:"type"`
					Text string `json:"text"`
				}
				if json.Unmarshal(rawItem, &item) == nil && item.Type == "text" && item.Text != "" {
					parts = append(parts, item.Text)
				} else if trimmed := strings.TrimSpace(string(rawItem)); trimmed != "" {
					parts = append(parts, trimmed)
				}
			}
			emit(relayResp{CallID: r.CallID, Content: strings.Join(parts, "\n"), IsError: callRes.IsError})
		}(req, ctx, cancel)
	}
	activeMu.Lock()
	for _, cancel := range activeCancels {
		cancel()
	}
	activeMu.Unlock()
	wg.Wait()
}
