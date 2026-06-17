package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"relay-go/internal/contracts"
	"relay-go/internal/ipc"
	"relay-go/internal/storage"
)

type blockingReadWriter struct{}

func (blockingReadWriter) Read(_ []byte) (int, error) {
	select {}
}

func (blockingReadWriter) Write(p []byte) (int, error) {
	return len(p), nil
}

func TestReceiveWithContextCancelsBeforeTimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	started := time.Now()

	_, err := receiveWithContext(ctx, ipc.NewJsonlChannel(blockingReadWriter{}), time.Hour)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context canceled", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("cancel took %v", elapsed)
	}
}

type immediateEOFReadWriter struct{}

func (immediateEOFReadWriter) Read(_ []byte) (int, error) {
	return 0, io.EOF
}

func (immediateEOFReadWriter) Write(p []byte) (int, error) {
	return len(p), nil
}

func TestReceiveWithContextReturnsChannelErrors(t *testing.T) {
	_, err := receiveWithContext(context.Background(), ipc.NewJsonlChannel(immediateEOFReadWriter{}), time.Hour)
	if err == nil || !strings.Contains(err.Error(), "disconnected") {
		t.Fatalf("err = %v, want disconnected error", err)
	}
}

func TestResidentToolRuntimeProtocolErrorStopsRuntimeAndRecordsFailure(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "bad-runtime.sh")
	if err := os.WriteFile(script, []byte(`#!/usr/bin/env python3
import os
import time

fd = int(os.environ["RELAY_TOOL_RUNTIME_FD"])
stream = os.fdopen(fd, "r+b", buffering=0)
stream.readline()
stream.write(b'{"type":"delta","content":"late"}\n')
time.sleep(10)
`), 0755); err != nil {
		t.Fatalf("write runtime: %v", err)
	}

	workspace := &Workspace{
		SessionDir: dir,
		ProfileDir: dir,
		PrivateDir: filepath.Join(dir, "private"),
	}
	def := &ToolPackageDefinition{
		Name:      "bad",
		Component: "tools",
		BaseDir:   dir,
		Process: contracts.ProcessSpec{
			Type:    "resident-jsonl",
			Command: "python3",
			Args:    []string{script},
		},
		Tools: []contracts.ToolDefinition{{Name: "bad_tool", Parameters: map[string]any{"type": "object"}}},
	}
	runtime, err := NewResidentToolRuntime(def, workspace)
	if err != nil {
		t.Fatalf("NewResidentToolRuntime: %v", err)
	}
	defer runtime.Stop()

	result := runtime.Call(context.Background(), "bad_tool", map[string]any{"x": "y"})
	if !result.IsError || !strings.Contains(result.Raw, "delta before start") {
		t.Fatalf("result = %#v", result)
	}
	if runtime.channel != nil {
		t.Fatalf("runtime channel still active after protocol error")
	}

	history, err := storage.ReadJSONLTearSafe(workspace.ToolKernelHistoryFileFor(def))
	if err != nil {
		t.Fatalf("read history: %v", err)
	}
	var sawError bool
	for _, entry := range history {
		if entry["type"] == "error" && strings.Contains(entry["content"].(string), "delta before start") {
			sawError = true
		}
	}
	if !sawError {
		t.Fatalf("history missing error entry: %#v", history)
	}
}

func TestResidentToolRuntimeTimeoutStopsRuntimeAndRecordsFailure(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "slow-runtime.py")
	if err := os.WriteFile(script, []byte(`#!/usr/bin/env python3
import os
import time

fd = int(os.environ["RELAY_TOOL_RUNTIME_FD"])
stream = os.fdopen(fd, "r+b", buffering=0)
stream.readline()
time.sleep(10)
`), 0755); err != nil {
		t.Fatalf("write runtime: %v", err)
	}

	workspace := &Workspace{
		SessionDir: dir,
		ProfileDir: dir,
		PrivateDir: filepath.Join(dir, "private"),
	}
	def := &ToolPackageDefinition{
		Name:      "slow",
		Component: "tools",
		BaseDir:   dir,
		Process: contracts.ProcessSpec{
			Type:    "resident-jsonl",
			Command: "python3",
			Args:    []string{script},
		},
		Tools: []contracts.ToolDefinition{{Name: "slow_tool", Parameters: map[string]any{"type": "object"}}},
	}
	runtime, err := NewResidentToolRuntime(def, workspace)
	if err != nil {
		t.Fatalf("NewResidentToolRuntime: %v", err)
	}
	defer runtime.Stop()
	runtime.callTimeout = 20 * time.Millisecond

	result := runtime.Call(context.Background(), "slow_tool", map[string]any{"x": "y"})
	if !result.IsError || !strings.Contains(result.Raw, "timed out") {
		t.Fatalf("result = %#v", result)
	}
	if runtime.channel != nil {
		t.Fatalf("runtime channel still active after timeout")
	}

	history, err := storage.ReadJSONLTearSafe(workspace.ToolKernelHistoryFileFor(def))
	if err != nil {
		t.Fatalf("read history: %v", err)
	}
	if !historyContainsError(history, "timed out") {
		t.Fatalf("history missing timeout error: %#v", history)
	}
}

func TestResidentToolRuntimeCrashDetectionStopsRuntime(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "crash-runtime.py")
	if err := os.WriteFile(script, []byte(`#!/usr/bin/env python3
import sys
import time

sys.stderr.write("boom\n")
sys.stderr.flush()
time.sleep(0.2)
sys.exit(2)
`), 0755); err != nil {
		t.Fatalf("write runtime: %v", err)
	}

	workspace := &Workspace{
		SessionDir: dir,
		ProfileDir: dir,
		PrivateDir: filepath.Join(dir, "private"),
	}
	def := &ToolPackageDefinition{
		Name:      "crash",
		Component: "tools",
		BaseDir:   dir,
		Process: contracts.ProcessSpec{
			Type:    "resident-jsonl",
			Command: "python3",
			Args:    []string{script},
		},
		Tools: []contracts.ToolDefinition{{Name: "crash_tool", Parameters: map[string]any{"type": "object"}}},
	}
	runtime, err := newResidentToolRuntime(def, workspace, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("NewResidentToolRuntime: %v", err)
	}
	defer runtime.Stop()
	time.Sleep(300 * time.Millisecond)

	result := runtime.Call(context.Background(), "crash_tool", map[string]any{"x": "y"})
	if !result.IsError || !strings.Contains(result.Raw, "crashed") || !strings.Contains(result.Raw, "boom") {
		t.Fatalf("result = %#v", result)
	}
	if runtime.channel != nil {
		t.Fatalf("runtime channel still active after crash detection")
	}
}

func TestSessionToolRegistryDiscoversAndCallsStdioMCPTools(t *testing.T) {
	dir := t.TempDir()
	server := filepath.Join(dir, "mcp-server.py")
	if err := os.WriteFile(server, []byte(`#!/usr/bin/env python3
import json
import sys

for line in sys.stdin:
    msg = json.loads(line)
    method = msg.get("method")
    if method == "initialize":
        print(json.dumps({
            "jsonrpc": "2.0",
            "id": msg["id"],
            "result": {
                "protocolVersion": msg["params"]["protocolVersion"],
                "capabilities": {"tools": {}},
                "serverInfo": {"name": "fake", "version": "1.0"}
            }
        }), flush=True)
    elif method == "notifications/initialized":
        pass
    elif method == "tools/list":
        print(json.dumps({
            "jsonrpc": "2.0",
            "id": msg["id"],
            "result": {
                "tools": [{
                    "name": "echo",
                    "description": "Echo input.",
                    "inputSchema": {
                        "type": "object",
                        "properties": {"text": {"type": "string"}}
                    }
                }]
            }
        }), flush=True)
    elif method == "tools/call":
        text = msg["params"]["arguments"]["text"]
        print(json.dumps({
            "jsonrpc": "2.0",
            "id": msg["id"],
            "result": {
                "content": [{"type": "text", "text": "echo:" + text}],
                "isError": False
            }
        }), flush=True)
`), 0755); err != nil {
		t.Fatalf("write server: %v", err)
	}

	writeFile(t, filepath.Join(dir, "mcps.json"), `{
  "mcpServers": {
    "fake": {
      "type": "stdio",
      "command": "python3",
      "args": ["`+filepath.ToSlash(server)+`"],
      "component": "mcp"
    }
  }
}`)
	workspace := &Workspace{
		SessionDir: dir,
		ProfileDir: dir,
		PrivateDir: filepath.Join(dir, "private"),
	}

	registry, err := NewSessionToolRegistry(workspace)
	if err != nil {
		t.Fatalf("NewSessionToolRegistry: %v", err)
	}
	defer registry.Close()

	if len(registry.Definitions) != 1 {
		t.Fatalf("definitions = %#v", registry.Definitions)
	}
	def := registry.Definitions[0]
	if def.Name != "mcp__fake__echo" {
		t.Fatalf("definition name = %q", def.Name)
	}
	if def.Parameters["type"] != "object" {
		t.Fatalf("parameters = %#v", def.Parameters)
	}

	result := registry.Execute(context.Background(), "mcp__fake__echo", map[string]any{"text": "hello"})
	if result.IsError || result.Raw != "echo:hello" {
		t.Fatalf("result = %#v", result)
	}

	history, err := storage.ReadJSONLTearSafe(filepath.Join(dir, "private", "mcp", "mcps", "fake", "kernel", "history.jsonl"))
	if err != nil {
		t.Fatalf("read history: %v", err)
	}
	data, _ := json.Marshal(history)
	if !strings.Contains(string(data), "echo:hello") {
		t.Fatalf("history missing result: %s", data)
	}
}

func TestReadProfileMCPServerDefinitionsAcceptsHTTPShape(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "mcps.json"), `{
  "mcpServers": {
    "remote": {
      "type": "http",
      "url": "https://mcp.example.com/mcp",
      "headers": {"Authorization": "Bearer token"},
      "component": "remote"
    }
  }
}`)

	defs, err := readProfileMCPServerDefinitions(dir)
	if err != nil {
		t.Fatalf("readProfileMCPServerDefinitions: %v", err)
	}
	if len(defs) != 1 {
		t.Fatalf("defs = %#v", defs)
	}
	def := defs[0]
	if def.Type != "http" || def.URL != "https://mcp.example.com/mcp" || def.Headers["Authorization"] != "Bearer token" {
		t.Fatalf("def = %#v", def)
	}
}

func TestSessionToolRegistryDiscoversAndCallsHTTPMCPTools(t *testing.T) {
	dir := t.TempDir()
	var sawAuth bool
	var sawDelete bool
	mcpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			sawDelete = true
			if r.Header.Get("Authorization") != "Bearer token" {
				t.Fatalf("DELETE missing configured header")
			}
			if r.Header.Get("Mcp-Session-Id") != "session-1" {
				t.Fatalf("DELETE missing MCP session id header")
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Header.Get("Authorization") == "Bearer token" {
			sawAuth = true
		}
		if r.Method != http.MethodPost {
			t.Fatalf("unexpected method %s", r.Method)
		}
		var msg map[string]any
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		id := msg["id"]
		method, _ := msg["method"].(string)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", "session-1")
		switch method {
		case "initialize":
			json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"protocolVersion": mcpProtocolVersion,
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "remote", "version": "1.0"},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if r.Header.Get("Mcp-Session-Id") != "session-1" {
				t.Fatalf("missing MCP session id header")
			}
			json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"tools": []any{map[string]any{
						"name":        "echo",
						"description": "Echo input.",
						"inputSchema": map[string]any{"type": "object"},
					}},
				},
			})
		case "tools/call":
			params := msg["params"].(map[string]any)
			args := params["arguments"].(map[string]any)
			json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "remote:" + args["text"].(string)}},
					"isError": false,
				},
			})
		default:
			t.Fatalf("unexpected method %q", method)
		}
	}))
	defer mcpServer.Close()

	writeFile(t, filepath.Join(dir, "mcps.json"), `{
  "mcpServers": {
    "remote": {
      "type": "http",
      "url": "`+mcpServer.URL+`",
      "headers": {"Authorization": "Bearer token"},
      "component": "remote"
    }
  }
}`)
	workspace := &Workspace{
		SessionDir: dir,
		ProfileDir: dir,
		PrivateDir: filepath.Join(dir, "private"),
	}

	registry, err := NewSessionToolRegistry(workspace)
	if err != nil {
		t.Fatalf("NewSessionToolRegistry: %v", err)
	}
	if !sawAuth {
		t.Fatalf("server did not observe configured header")
	}
	if len(registry.Definitions) != 1 || registry.Definitions[0].Name != "mcp__remote__echo" {
		t.Fatalf("definitions = %#v", registry.Definitions)
	}
	result := registry.Execute(context.Background(), "mcp__remote__echo", map[string]any{"text": "hello"})
	if result.IsError || result.Raw != "remote:hello" {
		t.Fatalf("result = %#v", result)
	}
	if err := registry.Close(); err != nil {
		t.Fatalf("registry.Close: %v", err)
	}
	if !sawDelete {
		t.Fatalf("server did not observe MCP session DELETE")
	}
}

func TestMCPHTTPServerAcceptsRequestScopedSSEResponse(t *testing.T) {
	dir := t.TempDir()
	mcpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg map[string]any
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		id := msg["id"]
		method, _ := msg["method"].(string)
		if method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		var result map[string]any
		switch method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": mcpProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "remote", "version": "1.0"},
			}
		case "tools/list":
			result = map[string]any{
				"tools": []any{map[string]any{
					"name":        "echo",
					"description": "Echo input.",
					"inputSchema": map[string]any{"type": "object"},
				}},
			}
		case "tools/call":
			result = map[string]any{
				"content": []any{map[string]any{"type": "text", "text": "sse:ok"}},
				"isError": false,
			}
		default:
			t.Fatalf("unexpected method %q", method)
		}
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
		fmt.Fprintf(w, "event: message\n")
		fmt.Fprintf(w, "data: %s\n\n", payload)
	}))
	defer mcpServer.Close()

	writeFile(t, filepath.Join(dir, "mcps.json"), `{
  "mcpServers": {
    "remote": {"type": "sse", "url": "`+mcpServer.URL+`", "component": "remote"}
  }
}`)
	workspace := &Workspace{
		SessionDir: dir,
		ProfileDir: dir,
		PrivateDir: filepath.Join(dir, "private"),
	}

	registry, err := NewSessionToolRegistry(workspace)
	if err != nil {
		t.Fatalf("NewSessionToolRegistry: %v", err)
	}
	defer registry.Close()
	result := registry.Execute(context.Background(), "mcp__remote__echo", map[string]any{"text": "hello"})
	if result.IsError || result.Raw != "sse:ok" {
		t.Fatalf("result = %#v", result)
	}
}

func historyContainsError(history []map[string]any, want string) bool {
	for _, entry := range history {
		if entry["type"] != "error" {
			continue
		}
		content, _ := entry["content"].(string)
		if strings.Contains(content, want) {
			return true
		}
	}
	return false
}
