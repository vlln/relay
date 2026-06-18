package session

import (
	"os"
	"path/filepath"
	"testing"

	"relay-go/internal/contracts"
	"relay-go/internal/storage"
)

func TestContextProjectorAppliesRuntimeState(t *testing.T) {
	dir := t.TempDir()
	modelConfig := contracts.ModelConfig{Model: "base-model", Options: contracts.ModelOptions{MaxTokens: 100}}
	systemFile := filepath.Join(dir, "system.md")
	if err := os.WriteFile(systemFile, []byte("System.\n"), 0644); err != nil {
		t.Fatalf("write system: %v", err)
	}
	eventLog, err := storage.NewKernelEventLog(filepath.Join(dir, "events.jsonl"), "session", dir)
	if err != nil {
		t.Fatalf("NewKernelEventLog: %v", err)
	}
	if err := eventLog.AppendMessage(map[string]any{"role": "user", "content": "hello"}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	if err := eventLog.AppendModelChange("runtime-model", 0); err != nil {
		t.Fatalf("AppendModelChange: %v", err)
	}
	enabled := true
	if err := eventLog.AppendModelOptionsChange(contracts.ModelOptions{
		MaxTokens: 321,
		Reasoning: contracts.Reasoning{
			Enabled:      &enabled,
			Effort:       "high",
			BudgetTokens: 123,
		},
	}); err != nil {
		t.Fatalf("AppendModelOptionsChange: %v", err)
	}

	req, err := (&ContextProjector{
		EventLog:    eventLog,
		SystemFile:  systemFile,
		ProfileRoot: dir,
		ModelConfig: modelConfig,
	}).BuildProviderRequest()
	if err != nil {
		t.Fatalf("BuildProviderRequest: %v", err)
	}
	if req.Model != "runtime-model" || req.MaxTokens != 321 {
		t.Fatalf("request = %#v", req)
	}
	if req.System != "System." {
		t.Fatalf("system = %q", req.System)
	}
	if req.Options.Reasoning.Enabled == nil || !*req.Options.Reasoning.Enabled || req.Options.Reasoning.Effort != "high" || req.Options.Reasoning.BudgetTokens != 123 {
		t.Fatalf("reasoning = %#v", req.Options.Reasoning)
	}
}

func TestContextProjectorNormalizesToolsToNeutralParameters(t *testing.T) {
	dir := t.TempDir()
	eventLog, err := storage.NewKernelEventLog(filepath.Join(dir, "events.jsonl"), "session", dir)
	if err != nil {
		t.Fatalf("NewKernelEventLog: %v", err)
	}
	req, err := (&ContextProjector{
		EventLog:    eventLog,
		ProfileRoot: dir,
		ModelConfig: contracts.ModelConfig{Model: "base-model"},
		Tools: []contracts.ToolDefinition{
			{
				Name:        "canonical",
				Description: "canonical schema shape",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{"cmd": map[string]any{"type": "string"}}},
			},
		},
	}).BuildProviderRequest()
	if err != nil {
		t.Fatalf("BuildProviderRequest: %v", err)
	}
	if len(req.Tools) != 1 {
		t.Fatalf("tools = %#v", req.Tools)
	}
	if req.Tools[0].Parameters == nil || req.Tools[0].Parameters["type"] != "object" {
		t.Fatalf("parameters = %#v", req.Tools[0].Parameters)
	}
}

func TestContextProjectorPrependsRunContextMessages(t *testing.T) {
	dir := t.TempDir()
	eventLog, err := storage.NewKernelEventLog(filepath.Join(dir, "events.jsonl"), "session", dir)
	if err != nil {
		t.Fatalf("NewKernelEventLog: %v", err)
	}
	if err := eventLog.AppendMessage(map[string]any{"role": "user", "content": "hello"}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	req, err := (&ContextProjector{
		EventLog:    eventLog,
		ProfileRoot: dir,
		ModelConfig: contracts.ModelConfig{Model: "base-model"},
		RunContext: []contracts.ContextMessage{{
			Role: "user",
			Content: []map[string]any{{
				"type":    "run_context",
				"source":  "SessionStart",
				"content": "run context",
			}},
		}},
	}).BuildProviderRequest()
	if err != nil {
		t.Fatalf("BuildProviderRequest: %v", err)
	}
	if len(req.Messages) != 2 {
		t.Fatalf("messages = %#v", req.Messages)
	}
	blocks, ok := req.Messages[0].Content.([]map[string]any)
	if !ok || len(blocks) != 1 || blocks[0]["type"] != "run_context" || blocks[0]["content"] != "run context" {
		t.Fatalf("run context = %#v", req.Messages[0])
	}
	if req.Messages[1].Content != "hello" {
		t.Fatalf("projected message = %#v", req.Messages[1])
	}
}
