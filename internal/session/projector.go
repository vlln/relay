package session

import (
	"fmt"
	"os"
	"strings"

	relaycompaction "relay/internal/compaction"
	"relay/internal/contracts"
	"relay/internal/storage"
)

const defaultModelMaxTokens = 4096

// ContextProjector builds the neutral model request from kernel-owned session state.
type ContextProjector struct {
	EventLog    *storage.KernelEventLog
	SystemFile  string
	ProfileRoot string
	ModelConfig contracts.ModelConfig
	Tools       []contracts.ToolDefinition
	RunContext  []contracts.ContextMessage
}

func (p *ContextProjector) BuildModelRequest() (*contracts.ModelRequest, error) {
	systemPrompt, err := readSessionSystemFile(p.SystemFile)
	if err != nil {
		return nil, fmt.Errorf("read system file: %w", err)
	}
	handoffTemplate, err := readSessionCompactionHandoffTemplate(p.ProfileRoot, p.ModelConfig.Compaction)
	if err != nil {
		return nil, fmt.Errorf("read compaction handoff template: %w", err)
	}
	messages, err := p.EventLog.MessagesForContextWithHandoff(handoffTemplate)
	if err != nil {
		return nil, fmt.Errorf("read messages: %w", err)
	}
	if len(p.RunContext) > 0 {
		messages = append(append([]contracts.ContextMessage(nil), p.RunContext...), messages...)
	}
	runtimeConfig := p.EventLog.RuntimeState(p.ModelConfig)
	options := runtimeConfig.Options
	maxTokens := options.MaxTokens
	if maxTokens == 0 {
		maxTokens = defaultModelMaxTokens
	}
	return &contracts.ModelRequest{
		System:    systemPrompt,
		Messages:  messages,
		Tools:     normalizeModelTools(p.Tools),
		Model:     runtimeConfig.Model,
		MaxTokens: maxTokens,
		Options:   options,
	}, nil
}

func readSessionCompactionHandoffTemplate(profileRoot string, cfg contracts.CompactionConfig) (string, error) {
	prompts, err := relaycompaction.ResolvePrompts(profileRoot, cfg)
	if err != nil {
		return "", err
	}
	return prompts.Handoff, nil
}

func readSessionSystemFile(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimRight(string(data), "\n"), nil
}

func normalizeModelTools(tools []contracts.ToolDefinition) []contracts.ToolDefinition {
	if len(tools) == 0 {
		return nil
	}
	normalized := make([]contracts.ToolDefinition, 0, len(tools))
	for _, tool := range tools {
		normalized = append(normalized, contracts.ToolDefinition{
			Name:        tool.Name,
			Description: tool.Description,
			Parameters:  tool.Parameters,
		})
	}
	return normalized
}
