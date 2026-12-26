// Command relay-mcp bridges any standard stdio or Streamable HTTP MCP (Model Context Protocol)
// server to Relay v3's Layer 1 `resident-jsonl` tool protocol, and can export MCP tool
// schemas as Relay v3 `ToolDeclaration` JSON for `relay build`.
//
// Usage:
//
//	relay-mcp [--prefix <ns>] [--cwd <dir>] [--list-tools] [--] <mcp-cmd> [args...]
//	relay-mcp --url <https://...> [--header "Authorization: Bearer ..."] [--prefix <ns>] [--list-tools]
package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"

	"time"

	"relay/ext/procutil"
	"relay/ext/toolhost"
)

var errMCPClosed = errors.New("mcp server closed stdout")

type headerList []string

func (h *headerList) String() string { return strings.Join(*h, ", ") }
func (h *headerList) Set(v string) error {
	if strings.TrimSpace(v) != "" {
		*h = append(*h, v)
	}
	return nil
}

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

type mcpTransport interface {
	handshake(ctx context.Context) error
	call(ctx context.Context, method string, params any) (int64, rpcMessage, error)
	done() <-chan struct{}
	close()
}

// --- Stdio MCP Transport ---

type stdioMCP struct {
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

func startStdioMCP(command string, args []string, cwd string) (*stdioMCP, error) {
	cmd := exec.Command(command, args...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.Stderr = os.Stderr
	procutil.SetGroup(cmd)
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
	c := &stdioMCP{
		cmd:      cmd,
		stdin:    stdin,
		pending:  make(map[int64]chan rpcMessage),
		readDone: make(chan struct{}),
	}
	go func() {
		defer close(c.readDone)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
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

func (c *stdioMCP) writeJSON(v any) error {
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

func (c *stdioMCP) notify(method string, params any) error {
	return c.writeJSON(rpcMessage{JSONRPC: "2.0", Method: method, Params: params})
}

func (c *stdioMCP) call(ctx context.Context, method string, params any) (int64, rpcMessage, error) {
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

func (c *stdioMCP) handshake(ctx context.Context) error {
	_, resp, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "relay-mcp", "version": toolhost.Version},
	})
	if err != nil {
		return fmt.Errorf("mcp initialize: %w", err)
	}
	if resp.Error != nil {
		return fmt.Errorf("mcp initialize error %d: %s", resp.Error.Code, resp.Error.Message)
	}
	return c.notify("notifications/initialized", map[string]any{})
}

func (c *stdioMCP) done() <-chan struct{} { return c.readDone }

func (c *stdioMCP) close() {
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return
	}
	c.closed = true
	c.closeMu.Unlock()
	_ = c.stdin.Close()
	_ = procutil.KillGroup(c.cmd)
	<-c.readDone
	_ = c.cmd.Wait()
}

// --- Streamable HTTP MCP Transport ---

type httpMCP struct {
	url       string
	headers   map[string]string
	client    *http.Client
	nextID    atomic.Int64
	sessMu    sync.RWMutex
	sessionID string
	closedCh  chan struct{}
}

func newHTTPMCP(endpoint string, rawHeaders []string, timeout time.Duration) *httpMCP {
	hdrs := make(map[string]string)
	for _, h := range rawHeaders {
		if k, v, ok := strings.Cut(h, ":"); ok {
			hdrs[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = timeout
	return &httpMCP{
		url:      endpoint,
		headers:  hdrs,
		client:   &http.Client{Transport: tr},
		closedCh: make(chan struct{}),
	}
}

func (h *httpMCP) post(ctx context.Context, payload any) (*http.Response, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.url, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range h.headers {
		req.Header.Set(k, v)
	}
	h.sessMu.RLock()
	sid := h.sessionID
	h.sessMu.RUnlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, err
	}
	if newSID := resp.Header.Get("Mcp-Session-Id"); newSID != "" {
		h.sessMu.Lock()
		h.sessionID = newSID
		h.sessMu.Unlock()
	}
	return resp, nil
}

const maxMCPResponseBytes = 16 << 20 // 16 MiB cap for HTTP MCP JSON/SSE responses

func (h *httpMCP) call(ctx context.Context, method string, params any) (int64, rpcMessage, error) {
	return h.callWithRetry(ctx, method, params, true)
}

func (h *httpMCP) callWithRetry(ctx context.Context, method string, params any, allowReinit bool) (int64, rpcMessage, error) {
	h.sessMu.RLock()
	hadSession := h.sessionID != ""
	h.sessMu.RUnlock()

	id := h.nextID.Add(1)
	resp, err := h.post(ctx, rpcMessage{JSONRPC: "2.0", ID: &id, Method: method, Params: params})
	if err != nil {
		return id, rpcMessage{}, err
	}
	if resp.StatusCode == http.StatusNotFound && allowReinit && hadSession && method != "initialize" {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		h.sessMu.Lock()
		h.sessionID = ""
		h.sessMu.Unlock()
		if herr := h.handshake(ctx); herr != nil {
			return id, rpcMessage{}, fmt.Errorf("mcp session expired and re-initialize failed: %w", herr)
		}
		return h.callWithRetry(ctx, method, params, false)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return id, rpcMessage{}, fmt.Errorf("mcp http %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		sc := bufio.NewScanner(io.LimitReader(resp.Body, maxMCPResponseBytes))
		sc.Buffer(make([]byte, 0, 64*1024), maxMCPResponseBytes)
		for sc.Scan() {
			line := sc.Text()
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if data == "" {
				continue
			}
			var msg rpcMessage
			if json.Unmarshal([]byte(data), &msg) == nil && msg.ID != nil && *msg.ID == id {
				return id, msg, nil
			}
		}
		if err := sc.Err(); err != nil {
			return id, rpcMessage{}, err
		}
		return id, rpcMessage{}, fmt.Errorf("mcp sse stream ended without response for id %d", id)
	}
	limited := io.LimitReader(resp.Body, maxMCPResponseBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return id, rpcMessage{}, fmt.Errorf("read mcp http response: %w", err)
	}
	if len(raw) > maxMCPResponseBytes {
		return id, rpcMessage{}, fmt.Errorf("mcp http response exceeds %d byte limit", maxMCPResponseBytes)
	}
	var msg rpcMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		return id, rpcMessage{}, fmt.Errorf("decode mcp http response: %w", err)
	}
	return id, msg, nil
}

func (h *httpMCP) handshake(ctx context.Context) error {
	_, resp, err := h.call(ctx, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "relay-mcp", "version": toolhost.Version},
	})
	if err != nil {
		return fmt.Errorf("mcp initialize: %w", err)
	}
	if resp.Error != nil {
		return fmt.Errorf("mcp initialize error %d: %s", resp.Error.Code, resp.Error.Message)
	}
	r, err := h.post(ctx, rpcMessage{JSONRPC: "2.0", Method: "notifications/initialized", Params: map[string]any{}})
	if err == nil && r != nil {
		_ = r.Body.Close()
	}
	return nil
}

func (h *httpMCP) done() <-chan struct{} { return h.closedCh }
func (h *httpMCP) close()                {}

// --- Relay resident-jsonl Bridge ---

func Main() {
	urlFlag := flag.String("url", "", "Streamable HTTP MCP server URL (alternative to stdio command)")
	var headers headerList
	flag.Var(&headers, "header", `repeatable HTTP header for --url mode (e.g. --header "Authorization: Bearer ...")`)
	cwd := flag.String("cwd", "", "optional working directory for stdio MCP server")
	prefix := flag.String("prefix", "", "optional tool name prefix")
	listTools := flag.Bool("list-tools", false, "export MCP tools/list as Relay v3 ToolDeclaration JSON and exit")
	timeout := flag.Duration("timeout", 120*time.Second, "response header timeout for Streamable HTTP MCP requests")
	flag.Parse()

	args := flag.Args()
	var mcp mcpTransport
	if *urlFlag != "" {
		mcp = newHTTPMCP(*urlFlag, headers, *timeout)
	} else {
		if len(args) == 0 {
			fmt.Fprintln(os.Stderr, "usage: relay-mcp [--url <http-url> [--header 'K: V']] [--prefix <ns>] [--cwd <dir>] [--list-tools] [--] <mcp-cmd> [args...]")
			os.Exit(2)
		}
		sm, err := startStdioMCP(args[0], args[1:], *cwd)
		if err != nil {
			fmt.Fprintf(os.Stderr, "relay-mcp: start failed: %v\n", err)
			os.Exit(1)
		}
		mcp = sm
	}
	defer mcp.close()

	hsCtx, hsCancel := context.WithTimeout(context.Background(), *timeout)
	err := mcp.handshake(hsCtx)
	hsCancel()
	if err != nil {
		fmt.Fprintf(os.Stderr, "relay-mcp: %v\n", err)
		mcp.close()
		os.Exit(1)
	}

	if *listTools {
		ltCtx, ltCancel := context.WithTimeout(context.Background(), *timeout)
		_, resp, err := mcp.call(ltCtx, "tools/list", map[string]any{})
		ltCancel()
		if err != nil || resp.Error != nil {
			fmt.Fprintf(os.Stderr, "relay-mcp: tools/list failed: err=%v rpcErr=%v\n", err, resp.Error)
			mcp.close()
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
			mcp.close()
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

	// Fail fast if downstream stdio MCP server crashes so Layer 1 residentProcess detects EOF and lazily restarts.
	go func() {
		<-mcp.done()
		mcp.close()
		os.Exit(1)
	}()

	toolhost.Serve(true, func(ctx context.Context, name string, input map[string]any, _ func(string)) (string, bool) {
		if input == nil {
			input = map[string]any{}
		}
		_, resp, err := mcp.call(ctx, "tools/call", map[string]any{
			"name":      strings.TrimPrefix(name, *prefix),
			"arguments": input,
		})
		if err != nil {
			if errors.Is(err, errMCPClosed) {
				mcp.close()
				os.Exit(1)
			}
			if ctx.Err() != nil {
				return "aborted", true
			}
			return err.Error(), true
		}
		if resp.Error != nil {
			return fmt.Sprintf("mcp error %d: %s", resp.Error.Code, resp.Error.Message), true
		}
		var callRes struct {
			Content []json.RawMessage `json:"content"`
			IsError bool              `json:"isError"`
		}
		if err := json.Unmarshal(resp.Result, &callRes); err != nil {
			return string(resp.Result), false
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
		return strings.Join(parts, "\n"), callRes.IsError
	})
}
