package session

import (
	"encoding/json"
	"fmt"
	"strings"

	"relay-go/internal/contracts"
	"relay-go/internal/storage"
)

const (
	defaultCompactionMaxMessages        = 80
	defaultCompactionMaxApproxTokens    = 60000
	defaultCompactionKeepRecentMessages = 20
	defaultCompactionMaxTokens          = 2048
	defaultCompactionPrompt             = "Summarize the conversation so future turns can continue faithfully. Preserve user goals, decisions, constraints, tool results, open tasks, and any facts that future turns need. Be concise but specific."
)

type CompactionManager struct {
	eventLog *storage.KernelEventLog
	provider contracts.ProviderProtocol
	config   contracts.ModelConfig
	trace    func(string)
}

func NewCompactionManager(eventLog *storage.KernelEventLog, provider contracts.ProviderProtocol, cfg contracts.ModelConfig, trace func(string)) *CompactionManager {
	return &CompactionManager{eventLog: eventLog, provider: provider, config: cfg, trace: trace}
}

func (m *CompactionManager) CompactIfNeeded() (bool, error) {
	cfg := normalizeCompactionConfig(m.config)
	if !cfg.Enabled {
		return false, nil
	}
	entries := m.eventLog.Entries()
	latestCompaction := m.eventLog.LatestCompaction()
	if latestCompaction != nil && !hasMessagesAfterLatestCompaction(entries) {
		return false, nil
	}
	messageEntries := activeMessageEntries(entries, latestCompaction)
	if len(messageEntries) == 0 {
		return false, nil
	}
	tokens := approxTokens(messageEntries)
	if len(messageEntries) < cfg.Trigger.MaxMessages && tokens < cfg.Trigger.MaxApproxTokens {
		return false, nil
	}
	if len(messageEntries) <= cfg.Trigger.KeepRecentMessages {
		return false, nil
	}
	firstKept := messageEntries[len(messageEntries)-cfg.Trigger.KeepRecentMessages]
	firstKeptID, _ := firstKept["id"].(string)
	if firstKeptID == "" {
		return false, nil
	}
	toSummarize := messageEntries[:len(messageEntries)-cfg.Trigger.KeepRecentMessages]
	priorSummary, _ := latestCompaction["summary"].(string)
	prompt := buildCompactionPrompt(cfg.Prompt, priorSummary, toSummarize)
	model := cfg.Model
	if model == "" {
		model = m.config.Model
	}
	req := &contracts.ProviderRequest{
		Model:  model,
		System: "You are the relay kernel compaction summarizer. Produce only the summary text.",
		Messages: []contracts.ContextMessage{
			{Role: "user", Content: prompt},
		},
		MaxTokens: cfg.MaxTokens,
		Options:   contracts.ModelOptions{MaxTokens: cfg.MaxTokens},
	}
	response, err := m.provider.Generate(req)
	if err != nil {
		return false, err
	}
	summary := strings.TrimSpace(textFromResponse(response))
	if summary == "" {
		return false, fmt.Errorf("summary provider returned empty summary")
	}
	if err := m.eventLog.AppendCompaction(summary, firstKeptID, response.Model, tokens, len(messageEntries)); err != nil {
		return false, err
	}
	if m.trace != nil {
		m.trace(fmt.Sprintf("compaction appended: firstKeptEntryId=%s messages=%d approxTokens=%d", firstKeptID, len(messageEntries), tokens))
	}
	return true, nil
}

func normalizeCompactionConfig(model contracts.ModelConfig) contracts.CompactionConfig {
	cfg := model.Compaction
	if cfg.Trigger.MaxMessages == 0 {
		cfg.Trigger.MaxMessages = defaultCompactionMaxMessages
	}
	if cfg.Trigger.MaxApproxTokens == 0 {
		cfg.Trigger.MaxApproxTokens = defaultCompactionMaxApproxTokens
	}
	if cfg.Trigger.KeepRecentMessages == 0 {
		cfg.Trigger.KeepRecentMessages = defaultCompactionKeepRecentMessages
	}
	if cfg.MaxTokens == 0 {
		cfg.MaxTokens = defaultCompactionMaxTokens
	}
	if strings.TrimSpace(cfg.Prompt) == "" {
		cfg.Prompt = defaultCompactionPrompt
	}
	return cfg
}

func messageEntries(entries []map[string]any) []map[string]any {
	result := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		if t, _ := entry["type"].(string); t == contracts.KernelEventTypeMessage {
			result = append(result, entry)
		}
	}
	return result
}

func activeMessageEntries(entries []map[string]any, latestCompaction map[string]any) []map[string]any {
	all := messageEntries(entries)
	if latestCompaction == nil {
		return all
	}
	firstKeptID, _ := latestCompaction["firstKeptEntryId"].(string)
	if firstKeptID == "" {
		return all
	}
	for i, entry := range all {
		if id, _ := entry["id"].(string); id == firstKeptID {
			return all[i:]
		}
	}
	return all
}

func hasMessagesAfterLatestCompaction(entries []map[string]any) bool {
	for i := len(entries) - 1; i >= 0; i-- {
		t, _ := entries[i]["type"].(string)
		if t == contracts.KernelEventTypeCompaction {
			for _, entry := range entries[i+1:] {
				if et, _ := entry["type"].(string); et == contracts.KernelEventTypeMessage {
					return true
				}
			}
			return false
		}
	}
	return true
}

func approxTokens(entries []map[string]any) int {
	var chars int
	for _, entry := range entries {
		data, _ := json.Marshal(entry["message"])
		chars += len(data)
	}
	if chars == 0 {
		return 0
	}
	return (chars + 3) / 4
}

func buildCompactionPrompt(instruction string, priorSummary string, entries []map[string]any) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(instruction))
	if strings.TrimSpace(priorSummary) != "" {
		b.WriteString("\n\nPrevious summary to preserve and update:\n")
		b.WriteString(strings.TrimSpace(priorSummary))
	}
	b.WriteString("\n\nConversation entries to summarize:\n")
	for _, entry := range entries {
		msg, _ := entry["message"].(map[string]any)
		if msg == nil {
			continue
		}
		role, _ := msg["role"].(string)
		b.WriteString("\n")
		b.WriteString(strings.ToUpper(role))
		b.WriteString(": ")
		data, _ := json.Marshal(msg["content"])
		b.Write(data)
	}
	return b.String()
}

func textFromResponse(resp *contracts.ProviderResponse) string {
	if resp == nil {
		return ""
	}
	var parts []string
	for _, block := range resp.Content {
		if block.Type == "text" && block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "")
}
