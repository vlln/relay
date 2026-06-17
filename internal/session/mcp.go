package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"relay-go/internal/contracts"
	"relay-go/internal/ipc"
	"relay-go/internal/runtime"
	"relay-go/internal/storage"
)

const (
	mcpProtocolVersion = "2025-11-25"
	defaultMCPTimeout  = 60 * time.Second
)

// MCPServerDefinition describes one MCP server declaration from mcps.json.
type MCPServerDefinition struct {
	Name      string
	Component string
	BaseDir   string
	Process   contracts.ProcessSpec
	Type      string
	URL       string
	Headers   map[string]string
}

type mcpToolServer interface {
	Stop() error
	DiscoverTools(context.Context) ([]contracts.ToolDefinition, error)
	Call(context.Context, string, map[string]any) SessionToolResult
}

func newMCPToolServer(definition *MCPServerDefinition, workspace *Workspace) (mcpToolServer, error) {
	switch definition.Type {
	case "", "stdio":
		return NewMCPStdioServer(definition, workspace)
	case "http", "sse":
		return NewMCPHTTPServer(definition, workspace)
	default:
		return nil, fmt.Errorf("MCP server %s type %q is not supported", definition.Name, definition.Type)
	}
}

func (d *MCPServerDefinition) ComponentName() string {
	if d == nil || d.Component == "" {
		if d == nil {
			return ""
		}
		return d.Name
	}
	return d.Component
}

func readProfileMCPServerDefinitions(profileDir string) ([]*MCPServerDefinition, error) {
	path := filepath.Join(profileDir, "mcps.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("profile mcps.json must be a JSON object")
	}
	serversRaw, ok := payload["mcpServers"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("profile mcps.json must provide mcpServers object")
	}
	names := make([]string, 0, len(serversRaw))
	for name := range serversRaw {
		names = append(names, name)
	}
	sort.Strings(names)

	defs := make([]*MCPServerDefinition, 0, len(names))
	for _, name := range names {
		raw, ok := serversRaw[name].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("MCP server %s must be an object", name)
		}
		def, err := readMCPServerDefinition(path, name, raw)
		if err != nil {
			return nil, err
		}
		defs = append(defs, def)
	}
	return defs, nil
}

func readMCPServerDefinition(configPath, name string, raw map[string]any) (*MCPServerDefinition, error) {
	component := ""
	if v, ok := raw["component"]; ok {
		component, _ = v.(string)
	}
	transport := "stdio"
	if v, ok := raw["type"]; ok {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("MCP server %s type must be a string", name)
		}
		transport = strings.TrimSpace(s)
		if transport == "" {
			transport = "stdio"
		}
	}

	def := &MCPServerDefinition{
		Name:      name,
		Component: component,
		BaseDir:   filepath.Dir(configPath),
		Type:      transport,
	}
	switch transport {
	case "stdio":
		processObj := make(map[string]any)
		for key, value := range raw {
			switch key {
			case "type", "command", "args", "cwd", "env":
				processObj[key] = value
			case "component":
			default:
				return nil, fmt.Errorf("MCP server %s contains unsupported field %q", name, key)
			}
		}
		spec, err := contracts.ParseProcessSpecObject(processObj, "MCP server "+name)
		if err != nil {
			return nil, err
		}
		def.Process = spec
		return def, nil
	case "http", "sse":
		for key := range raw {
			switch key {
			case "type", "url", "headers", "component":
			default:
				return nil, fmt.Errorf("MCP server %s contains unsupported field %q", name, key)
			}
		}
		url, ok := raw["url"].(string)
		if !ok || strings.TrimSpace(url) == "" {
			return nil, fmt.Errorf("MCP server %s url must be non-empty", name)
		}
		def.URL = strings.TrimSpace(url)
		if v, ok := raw["headers"]; ok {
			rawHeaders, ok := v.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("MCP server %s headers must be an object of string values", name)
			}
			def.Headers = make(map[string]string, len(rawHeaders))
			for key, value := range rawHeaders {
				s, ok := value.(string)
				if !ok {
					return nil, fmt.Errorf("MCP server %s headers.%s must be a string", name, key)
				}
				def.Headers[key] = s
			}
		}
		return def, nil
	default:
		return nil, fmt.Errorf("MCP server %s type %q is not supported; expected stdio, http, or sse", name, transport)
	}
}

// MCPStdioServer adapts one stdio MCP server to relay's tool call contract.
type MCPStdioServer struct {
	Definition   *MCPServerDefinition
	streamStore  *storage.AppendOnlyRecordStore
	historyStore *storage.AppendOnlyRecordStore
	supervisor   *ipc.ResidentStdioProcessSupervisor
	channel      *ipc.JsonlChannel
	nextID       int
	mu           sync.Mutex
}

func NewMCPStdioServer(definition *MCPServerDefinition, workspace *Workspace) (*MCPStdioServer, error) {
	if definition.Type != "" && definition.Type != "stdio" {
		return nil, fmt.Errorf("MCP server %s type %q is declared but runtime transport support is not implemented yet", definition.Name, definition.Type)
	}
	streamStore, err := storage.NewAppendOnlyRecordStore(workspace.MCPKernelStreamFileFor(definition))
	if err != nil {
		return nil, err
	}
	historyStore, err := storage.NewAppendOnlyRecordStore(workspace.MCPKernelHistoryFileFor(definition))
	if err != nil {
		return nil, err
	}

	relayEnv := []string{
		"RELAY_PROFILE_DIR=" + workspace.ProfileDir,
		"RELAY_SESSION_DIR=" + workspace.SessionDir,
		"RELAY_MCP_SERVER_NAME=" + definition.Name,
		"RELAY_MCP_COMPONENT_NAME=" + definition.ComponentName(),
		"RELAY_MCP_RUNTIME_DIR=" + workspace.MCPRuntimeDirFor(definition),
	}
	supervisor := ipc.NewResidentStdioProcessSupervisor(
		definition.Process.Argv(definition.BaseDir),
		definition.Process.Environ(relayEnv),
		definition.Process.WorkingDir(definition.BaseDir),
		workspace.MCPRuntimeArtifactDirFor(definition),
	)
	channel, err := supervisor.Start()
	if err != nil {
		return nil, fmt.Errorf("start MCP server %s: %w", definition.Name, err)
	}

	server := &MCPStdioServer{
		Definition:   definition,
		streamStore:  streamStore,
		historyStore: historyStore,
		supervisor:   supervisor,
		channel:      channel,
	}
	if err := server.initialize(context.Background()); err != nil {
		_ = server.Stop()
		return nil, err
	}
	return server, nil
}

func (s *MCPStdioServer) Stop() error {
	if s.supervisor == nil {
		return nil
	}
	return s.supervisor.Stop()
}

func (s *MCPStdioServer) initialize(ctx context.Context) error {
	_, err := s.request(ctx, "initialize", map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    "relay-go",
			"version": "dev",
		},
	}, defaultMCPTimeout)
	if err != nil {
		return fmt.Errorf("MCP server %s initialize failed: %w", s.Definition.Name, err)
	}
	if err := s.channel.Send(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	}); err != nil {
		return fmt.Errorf("MCP server %s initialized notification failed: %w", s.Definition.Name, err)
	}
	return nil
}

func (s *MCPStdioServer) DiscoverTools(ctx context.Context) ([]contracts.ToolDefinition, error) {
	result, err := s.request(ctx, "tools/list", map[string]any{}, defaultMCPTimeout)
	if err != nil {
		return nil, fmt.Errorf("MCP server %s tools/list failed: %w", s.Definition.Name, err)
	}
	return mcpToolDefinitions(s.Definition.Name, result)
}

func (s *MCPStdioServer) Call(ctx context.Context, fullName string, arguments map[string]any) SessionToolResult {
	toolName, ok := mcpToolNameForServer(fullName, s.Definition.Name)
	if !ok {
		return SessionToolResult{Raw: fmt.Sprintf("unsupported MCP tool: %s", fullName), IsError: true}
	}
	s.historyStore.Append(map[string]any{
		"type":  "call",
		"name":  fullName,
		"input": arguments,
	})

	result, err := s.request(ctx, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": arguments,
	}, defaultMCPTimeout)
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			_ = s.Stop()
			s.channel = nil
		}
		return s.failCall(fullName, fmt.Sprintf("MCP server %s call failed: %v", s.Definition.Name, err))
	}

	raw := mcpResultText(result)
	isError, _ := result["isError"].(bool)
	entryType := "result"
	if isError {
		entryType = "error"
	}
	s.historyStore.Append(map[string]any{
		"type":    entryType,
		"name":    fullName,
		"content": raw,
	})
	return SessionToolResult{Raw: raw, IsError: isError}
}

func (s *MCPStdioServer) failCall(name, message string) SessionToolResult {
	if s.historyStore != nil {
		s.historyStore.Append(map[string]any{
			"type":    "error",
			"name":    name,
			"content": message,
		})
	}
	return SessionToolResult{Raw: message, IsError: true}
}

func (s *MCPStdioServer) request(ctx context.Context, method string, params map[string]any, timeout time.Duration) (map[string]any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.channel == nil {
		return nil, fmt.Errorf("MCP server %s is not running", s.Definition.Name)
	}
	if !s.supervisor.IsAlive() {
		stderr := s.supervisor.StderrString()
		if stderr != "" {
			return nil, fmt.Errorf("MCP server %s crashed: %s", s.Definition.Name, stderr)
		}
		return nil, fmt.Errorf("MCP server %s crashed (no stderr output)", s.Definition.Name)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.nextID++
	id := s.nextID
	frame := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}
	if err := s.channel.Send(frame); err != nil {
		return nil, err
	}

	foregroundPID := s.supervisor.PID()
	for {
		if foregroundPID > 0 {
			runtime.ForegroundTracker.Set(foregroundPID)
		}
		response, err := receiveWithContext(ctx, s.channel, timeout)
		if foregroundPID > 0 {
			runtime.ForegroundTracker.Clear()
		}
		if err != nil {
			return nil, err
		}
		s.streamStore.Append(response)

		if response["method"] != nil && response["id"] == nil {
			continue
		}
		if !sameJSONRPCID(response["id"], id) {
			return nil, fmt.Errorf("unexpected MCP response id %v, want %d", response["id"], id)
		}
		if errObj, ok := response["error"].(map[string]any); ok {
			if msg, ok := errObj["message"].(string); ok {
				return nil, fmt.Errorf("%s", msg)
			}
			return nil, fmt.Errorf("MCP JSON-RPC error: %#v", errObj)
		}
		result, ok := response["result"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("MCP response missing result object")
		}
		return result, nil
	}
}

// MCPHTTPServer adapts Streamable HTTP MCP servers to relay's tool contract.
type MCPHTTPServer struct {
	Definition   *MCPServerDefinition
	streamStore  *storage.AppendOnlyRecordStore
	historyStore *storage.AppendOnlyRecordStore
	client       *http.Client
	sessionID    string
	nextID       int
	mu           sync.Mutex
}

func NewMCPHTTPServer(definition *MCPServerDefinition, workspace *Workspace) (*MCPHTTPServer, error) {
	streamStore, err := storage.NewAppendOnlyRecordStore(workspace.MCPKernelStreamFileFor(definition))
	if err != nil {
		return nil, err
	}
	historyStore, err := storage.NewAppendOnlyRecordStore(workspace.MCPKernelHistoryFileFor(definition))
	if err != nil {
		return nil, err
	}
	server := &MCPHTTPServer{
		Definition:   definition,
		streamStore:  streamStore,
		historyStore: historyStore,
		client:       &http.Client{},
	}
	if err := server.initialize(context.Background()); err != nil {
		return nil, err
	}
	return server, nil
}

func (s *MCPHTTPServer) Stop() error {
	s.mu.Lock()
	sessionID := s.sessionID
	s.sessionID = ""
	s.mu.Unlock()
	if sessionID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultMCPTimeout)
	defer cancel()
	return s.deleteSession(ctx, sessionID)
}

func (s *MCPHTTPServer) initialize(ctx context.Context) error {
	_, err := s.request(ctx, "initialize", map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    "relay-go",
			"version": "dev",
		},
	}, defaultMCPTimeout)
	if err != nil {
		return fmt.Errorf("MCP server %s initialize failed: %w", s.Definition.Name, err)
	}
	if err := s.notification(ctx, "notifications/initialized", map[string]any{}, defaultMCPTimeout); err != nil {
		return fmt.Errorf("MCP server %s initialized notification failed: %w", s.Definition.Name, err)
	}
	return nil
}

func (s *MCPHTTPServer) DiscoverTools(ctx context.Context) ([]contracts.ToolDefinition, error) {
	result, err := s.request(ctx, "tools/list", map[string]any{}, defaultMCPTimeout)
	if err != nil {
		return nil, fmt.Errorf("MCP server %s tools/list failed: %w", s.Definition.Name, err)
	}
	return mcpToolDefinitions(s.Definition.Name, result)
}

func (s *MCPHTTPServer) Call(ctx context.Context, fullName string, arguments map[string]any) SessionToolResult {
	toolName, ok := mcpToolNameForServer(fullName, s.Definition.Name)
	if !ok {
		return SessionToolResult{Raw: fmt.Sprintf("unsupported MCP tool: %s", fullName), IsError: true}
	}
	s.historyStore.Append(map[string]any{
		"type":  "call",
		"name":  fullName,
		"input": arguments,
	})

	result, err := s.request(ctx, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": arguments,
	}, defaultMCPTimeout)
	if err != nil {
		return s.failCall(fullName, fmt.Sprintf("MCP server %s call failed: %v", s.Definition.Name, err))
	}

	raw := mcpResultText(result)
	isError, _ := result["isError"].(bool)
	entryType := "result"
	if isError {
		entryType = "error"
	}
	s.historyStore.Append(map[string]any{
		"type":    entryType,
		"name":    fullName,
		"content": raw,
	})
	return SessionToolResult{Raw: raw, IsError: isError}
}

func (s *MCPHTTPServer) failCall(name, message string) SessionToolResult {
	if s.historyStore != nil {
		s.historyStore.Append(map[string]any{
			"type":    "error",
			"name":    name,
			"content": message,
		})
	}
	return SessionToolResult{Raw: message, IsError: true}
}

func (s *MCPHTTPServer) notification(ctx context.Context, method string, params map[string]any, timeout time.Duration) error {
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	frame := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	}
	resp, err := s.post(requestCtx, frame)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func (s *MCPHTTPServer) request(ctx context.Context, method string, params map[string]any, timeout time.Duration) (map[string]any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.nextID++
	id := s.nextID
	frame := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := s.post(requestCtx, frame)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if sessionID := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); sessionID != "" {
		s.sessionID = sessionID
	}

	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	var response map[string]any
	if strings.Contains(contentType, "text/event-stream") {
		response, err = readMCPSSEJSONRPCResponse(resp.Body, id)
	} else {
		response, err = readMCPJSONRPCResponse(resp.Body)
	}
	if err != nil {
		return nil, err
	}
	s.streamStore.Append(response)
	return mcpJSONRPCResult(response, id)
}

func (s *MCPHTTPServer) post(ctx context.Context, frame map[string]any) (*http.Response, error) {
	data, err := json.Marshal(frame)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Definition.URL, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for key, value := range s.Definition.Headers {
		req.Header.Set(key, value)
	}
	if s.sessionID != "" {
		req.Header.Set("Mcp-Session-Id", s.sessionID)
	}
	return s.client.Do(req)
}

func (s *MCPHTTPServer) deleteSession(ctx context.Context, sessionID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, s.Definition.URL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	for key, value := range s.Definition.Headers {
		req.Header.Set(key, value)
	}
	req.Header.Set("Mcp-Session-Id", sessionID)
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func readMCPJSONRPCResponse(body io.Reader) (map[string]any, error) {
	var response map[string]any
	decoder := json.NewDecoder(body)
	if err := decoder.Decode(&response); err != nil {
		return nil, err
	}
	return response, nil
}

func readMCPSSEJSONRPCResponse(body io.Reader, id int) (map[string]any, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), ipc.MaxJSONLFrameBytes)
	var dataLines []string
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if len(dataLines) == 0 {
				continue
			}
			payload := strings.Join(dataLines, "\n")
			dataLines = nil
			var response map[string]any
			if err := json.Unmarshal([]byte(payload), &response); err != nil {
				return nil, err
			}
			if sameJSONRPCID(response["id"], id) || response["id"] == nil {
				return response, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(dataLines) > 0 {
		payload := strings.Join(dataLines, "\n")
		var response map[string]any
		if err := json.Unmarshal([]byte(payload), &response); err != nil {
			return nil, err
		}
		return response, nil
	}
	return nil, fmt.Errorf("MCP SSE response ended without JSON-RPC response")
}

func mcpJSONRPCResult(response map[string]any, id int) (map[string]any, error) {
	if !sameJSONRPCID(response["id"], id) {
		return nil, fmt.Errorf("unexpected MCP response id %v, want %d", response["id"], id)
	}
	if errObj, ok := response["error"].(map[string]any); ok {
		if msg, ok := errObj["message"].(string); ok {
			return nil, fmt.Errorf("%s", msg)
		}
		return nil, fmt.Errorf("MCP JSON-RPC error: %#v", errObj)
	}
	result, ok := response["result"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("MCP response missing result object")
	}
	return result, nil
}

func mcpToolDefinitions(serverName string, result map[string]any) ([]contracts.ToolDefinition, error) {
	toolsRaw, ok := result["tools"].([]any)
	if !ok {
		return nil, fmt.Errorf("MCP server %s tools/list result missing tools array", serverName)
	}
	defs := make([]contracts.ToolDefinition, 0, len(toolsRaw))
	for _, item := range toolsRaw {
		toolObj, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("MCP server %s returned non-object tool", serverName)
		}
		name, ok := toolObj["name"].(string)
		if !ok || strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("MCP server %s returned tool without name", serverName)
		}
		parameters, ok := toolObj["inputSchema"].(map[string]any)
		if !ok {
			parameters = map[string]any{"type": "object"}
		}
		def := contracts.ToolDefinition{
			Name:       "mcp__" + serverName + "__" + strings.TrimSpace(name),
			Parameters: parameters,
		}
		if desc, ok := toolObj["description"].(string); ok {
			def.Description = desc
		}
		defs = append(defs, def)
	}
	sort.SliceStable(defs, func(i, j int) bool { return defs[i].Name < defs[j].Name })
	return defs, nil
}

func sameJSONRPCID(raw any, want int) bool {
	switch v := raw.(type) {
	case float64:
		return int(v) == want
	case int:
		return v == want
	case string:
		return v == fmt.Sprintf("%d", want)
	default:
		return false
	}
}

func mcpToolNameForServer(fullName, server string) (string, bool) {
	prefix := "mcp__" + server + "__"
	if !strings.HasPrefix(fullName, prefix) {
		return "", false
	}
	name := strings.TrimPrefix(fullName, prefix)
	return name, name != ""
}

func mcpResultText(result map[string]any) string {
	content, ok := result["content"].([]any)
	if !ok {
		data, _ := json.Marshal(result)
		return string(data)
	}
	parts := make([]string, 0, len(content))
	for _, item := range content {
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if text, ok := obj["text"].(string); ok {
			parts = append(parts, text)
			continue
		}
		data, _ := json.Marshal(obj)
		parts = append(parts, string(data))
	}
	return strings.Join(parts, "\n")
}
