package contracts_test

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"relay-go/internal/contracts"
)

func TestToolDefinitionJSON(t *testing.T) {
	td := contracts.ToolDefinition{
		Name:        "my_tool",
		Description: "does things",
		Parameters:  map[string]any{"type": "object"},
		Approval:    "always",
	}

	data, err := json.Marshal(td)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var decoded contracts.ToolDefinition
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded.Name != "my_tool" {
		t.Errorf("expected name='my_tool', got %q", decoded.Name)
	}
	if decoded.InputSchema != nil {
		t.Error("expected InputSchema to be nil")
	}
	if decoded.Approval != "always" {
		t.Errorf("expected approval='always', got %q", decoded.Approval)
	}
}

func TestProcessSpecMatchesClaudeCodeShape(t *testing.T) {
	data := []byte(`{
  "mcpServers": {
    "figma": {
      "type": "stdio",
      "command": "npx",
      "args": ["-y", "figma-developer-mcp", "--stdio"],
      "cwd": "work",
      "env": {"FIGMA_API_KEY": "key"}
    }
  }
}`)
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	servers := payload["mcpServers"].(map[string]any)
	spec, err := contracts.ParseProcessSpec(servers["figma"], "figma")
	if err != nil {
		t.Fatalf("ParseProcessSpec: %v", err)
	}
	if got := spec.Argv("/profile/components/figma")[0]; got != "npx" {
		t.Fatalf("argv[0] = %q, want npx", got)
	}
	if got := spec.WorkingDir("/profile/components/figma"); got != filepath.Join("/profile/components/figma", "work") {
		t.Fatalf("cwd = %q", got)
	}
	if spec.Env["FIGMA_API_KEY"] != "key" {
		t.Fatalf("env = %v", spec.Env)
	}
}

func TestProcessSpecResolvesExplicitRelativeCommand(t *testing.T) {
	spec, err := contracts.ParseProcessSpec(map[string]any{
		"type":    "stdio",
		"command": "./run",
	}, "provider")
	if err != nil {
		t.Fatalf("ParseProcessSpec: %v", err)
	}
	if got := spec.Argv("/profile")[0]; got != filepath.Join("/profile", "run") {
		t.Fatalf("argv[0] = %q", got)
	}
}

func TestContextMessageJSON(t *testing.T) {
	msg := contracts.ContextMessage{
		Role:    "user",
		Content: []map[string]any{{"type": "tool_result", "tool_use_id": "call_123", "content": "result content"}},
	}

	data, _ := json.Marshal(msg)
	var decoded contracts.ContextMessage
	json.Unmarshal(data, &decoded)

	if decoded.Role != "user" {
		t.Errorf("expected role='user', got %q", decoded.Role)
	}
	contentArr, ok := decoded.Content.([]any)
	if !ok || len(contentArr) != 1 {
		t.Fatalf("expected content array of length 1")
	}
}

func TestProviderRequestJSON(t *testing.T) {
	req := contracts.ProviderRequest{
		System: "You are helpful.",
		Messages: []contracts.ContextMessage{
			{Role: "user", Content: "hello"},
		},
		Tools: []contracts.ToolDefinition{
			{Name: "t1", Parameters: map[string]any{"type": "object"}},
		},
		Model:     "claude-sonnet-4-6",
		MaxTokens: 4096,
	}

	data, _ := json.Marshal(req)
	var decoded contracts.ProviderRequest
	json.Unmarshal(data, &decoded)

	if decoded.Model != "claude-sonnet-4-6" {
		t.Errorf("expected model='claude-sonnet-4-6', got %q", decoded.Model)
	}
	if decoded.System != "You are helpful." {
		t.Errorf("expected system='You are helpful.', got %q", decoded.System)
	}
	if decoded.MaxTokens != 4096 {
		t.Errorf("expected max_tokens=4096, got %d", decoded.MaxTokens)
	}
}

func TestErrorHierarchy(t *testing.T) {
	base := contracts.NewRelayKernelError("base error")
	if base.Error() != "base error" {
		t.Errorf("unexpected error message: %s", base.Error())
	}

	ipc := contracts.NewIPCError("ipc error")
	if ipc.Error() != "ipc error" {
		t.Errorf("unexpected error message: %s", ipc.Error())
	}

	timeout := contracts.NewIPCTimeoutError("timeout")
	if timeout.Error() != "timeout" {
		t.Errorf("unexpected error message: %s", timeout.Error())
	}
}

func TestContentBlockTextJSON(t *testing.T) {
	cb := contracts.ContentBlock{
		Type: "text",
		Text: "hello world",
	}
	data, err := json.Marshal(cb)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded contracts.ContentBlock
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded.Type != "text" {
		t.Errorf("expected type='text', got %q", decoded.Type)
	}
	if decoded.Text != "hello world" {
		t.Errorf("expected text='hello world', got %q", decoded.Text)
	}
	if decoded.ID != "" {
		t.Error("expected empty ID for text block")
	}
}

func TestContentBlockToolUseJSON(t *testing.T) {
	cb := contracts.ContentBlock{
		Type:  "tool_use",
		ID:    "tc_123",
		Name:  "read_file",
		Input: map[string]any{"path": "main.go"},
	}
	data, err := json.Marshal(cb)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded contracts.ContentBlock
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded.Type != "tool_use" {
		t.Errorf("expected type='tool_use', got %q", decoded.Type)
	}
	if decoded.ID != "tc_123" {
		t.Errorf("expected id='tc_123', got %q", decoded.ID)
	}
	if decoded.Name != "read_file" {
		t.Errorf("expected name='read_file', got %q", decoded.Name)
	}
	if decoded.Input["path"] != "main.go" {
		t.Errorf("expected input.path='main.go', got %v", decoded.Input["path"])
	}
}

func TestProviderResponseJSON(t *testing.T) {
	resp := contracts.ProviderResponse{
		Content: []contracts.ContentBlock{
			{Type: "text", Text: "Let me read that file."},
			{Type: "tool_use", ID: "tc_1", Name: "read_file", Input: map[string]any{"path": "main.go"}},
		},
		Model:       "claude-sonnet-4-6",
		StopReason:  "tool_use",
		Usage:       &contracts.Usage{Input: 50, Output: 30, CacheRead: 12, TotalTokens: 92},
		ResponseID:  "resp_123",
		CacheUsage:  map[string]any{"cached_tokens": float64(12)},
		Diagnostics: map[string]any{"system_fingerprint": "fp_abc"},
	}
	data, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded contracts.ProviderResponse
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(decoded.Content) != 2 {
		t.Fatalf("expected 2 content blocks, got %d", len(decoded.Content))
	}
	if decoded.StopReason != "tool_use" {
		t.Errorf("expected stop_reason='tool_use', got %q", decoded.StopReason)
	}
	if decoded.Model != "claude-sonnet-4-6" {
		t.Errorf("expected model='claude-sonnet-4-6', got %q", decoded.Model)
	}
	if decoded.ResponseID != "resp_123" {
		t.Errorf("expected responseId='resp_123', got %q", decoded.ResponseID)
	}
	if decoded.Usage == nil || decoded.Usage.Input != 50 || decoded.Usage.Output != 30 || decoded.Usage.CacheRead != 12 || decoded.Usage.TotalTokens != 92 {
		t.Errorf("usage = %#v", decoded.Usage)
	}
	if decoded.CacheUsage["cached_tokens"].(float64) != 12 {
		t.Errorf("cacheUsage = %#v", decoded.CacheUsage)
	}
	if decoded.Diagnostics["system_fingerprint"] != "fp_abc" {
		t.Errorf("diagnostics = %#v", decoded.Diagnostics)
	}
}

func TestEventConstants(t *testing.T) {
	if contracts.EventMessageStart != "message_start" {
		t.Errorf("EventMessageStart = %q", contracts.EventMessageStart)
	}
	if contracts.EventContentBlockStart != "content_block_start" {
		t.Errorf("EventContentBlockStart = %q", contracts.EventContentBlockStart)
	}
	if contracts.EventMessageStop != "message_stop" {
		t.Errorf("EventMessageStop = %q", contracts.EventMessageStop)
	}
}
