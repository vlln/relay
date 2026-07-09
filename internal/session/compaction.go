package session

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	relaycompaction "relay/internal/compaction"
	"relay/internal/contracts"
	"relay/internal/storage"
)

const (
	defaultCompactionReserveTokens       = 16384
	defaultCompactionKeepRecentTokens    = 20000
	defaultCompactionMaxTokens           = 2048
	defaultCompactionContextWindow       = 128000
	defaultCompactionSummaryInputReserve = 1024
)

type CompactionManager struct {
	eventLog    *storage.KernelEventLog
	model       contracts.ModelRuntime
	config      contracts.ModelConfig
	profileRoot string
	hooks       []HookEntry
	trace       func(string)
}

func NewCompactionManager(eventLog *storage.KernelEventLog, model contracts.ModelRuntime, cfg contracts.ModelConfig, profileRoot string, trace func(string)) *CompactionManager {
	return &CompactionManager{eventLog: eventLog, model: model, config: cfg, profileRoot: profileRoot, trace: trace}
}

func (m *CompactionManager) WithHooks(hooks []HookEntry) *CompactionManager {
	m.hooks = hooks
	return m
}

type preCompactHookResult struct {
	ReserveTokens    int
	KeepRecentTokens int
	SummaryPrompt    string
	HandoffTemplate  string
	Summary          string
}

func (m *CompactionManager) invokePreCompactHook(messages []map[string]any, firstKeptID string, tokensBefore int, previousSummary string, defaultSummaryPrompt string) preCompactHookResult {
	if len(m.hooks) == 0 {
		return preCompactHookResult{}
	}
	payload := map[string]any{
		"hook_event_name":       HookPreCompact,
		"session_id":            m.eventLog.SessionID(),
		"cwd":                   m.eventLog.CWD(),
		"trigger":               "auto",
		"messages_to_summarize": messages,
		"first_kept_id":         firstKeptID,
		"tokens_before":         tokensBefore,
		"previous_summary":      previousSummary,
		"summaryPrompt":         defaultSummaryPrompt,
	}
	result, blocked, err := InvokeHooks(m.hooks, payload)
	if blocked {
		m.tracef("precompact hook ignored: %v", err)
		return preCompactHookResult{}
	}
	if err != nil {
		m.tracef("precompact hook advisory failure: %v", err)
	}
	var out preCompactHookResult
	if v, ok := result["reserveTokens"]; ok {
		if n, ok := toInt(v); ok && n > 0 {
			out.ReserveTokens = n
		}
	}
	if v, ok := result["keepRecentTokens"]; ok {
		if n, ok := toInt(v); ok && n > 0 {
			out.KeepRecentTokens = n
		}
	}
	if v, _ := result["summaryPrompt"].(string); strings.TrimSpace(v) != "" {
		out.SummaryPrompt = v
	}
	if v, _ := result["handoffTemplate"].(string); strings.TrimSpace(v) != "" {
		out.HandoffTemplate = v
	}
	if v, _ := result["summary"].(string); strings.TrimSpace(v) != "" {
		out.Summary = v
	}
	return out
}

func (m *CompactionManager) CompactIfNeeded() (bool, error) {
	return m.compact(false)
}

// CompactNow forces compaction regardless of the threshold check.
// Used for overflow recovery — when the model has already rejected the
// context as too large, there's no point in checking the threshold.
func (m *CompactionManager) CompactNow() (bool, error) {
	return m.compact(true)
}

func (m *CompactionManager) compact(force bool) (bool, error) {
	cfg := normalizeCompactionConfig(m.config)
	if !cfg.Enabled {
		return false, nil
	}
	entries := m.eventLog.ActivePath()
	latestCompaction := m.eventLog.LatestCompaction()
	if !force && latestCompaction != nil && !hasMessagesAfterLatestCompaction(entries) {
		return false, nil
	}
	messageEntries := activeMessageEntries(entries, latestCompaction)
	if len(messageEntries) == 0 {
		return false, nil
	}
	contextTokens := approxTokens(messageEntries)
	mainMetadata, err := m.modelMetadata(m.config.Model, cfg.ContextWindow)
	if err != nil {
		m.tracef("compaction metadata fallback for %s: %s", m.config.Model, err.Error())
	}
	cutIndex := firstKeptIndexByTokens(messageEntries, cfg.KeepRecentTokens)
	if cutIndex <= 0 || cutIndex >= len(messageEntries) {
		return false, nil
	}
	firstKeptID, _ := messageEntries[cutIndex]["id"].(string)
	if firstKeptID == "" {
		return false, nil
	}
	toSummarize := messageEntries[:cutIndex]
	prompts, err := relaycompaction.ResolvePrompts(m.profileRoot, cfg)
	if err != nil {
		return false, err
	}
	serialized, truncated := serializeConversationForCompaction(toSummarize, relaycompaction.DefaultToolResultMaxChars)
	if strings.TrimSpace(serialized) == "" {
		return false, nil
	}
	priorSummary, _ := latestCompaction["summary"].(string)
	hookResult := m.invokePreCompactHook(toSummarize, firstKeptID, contextTokens, priorSummary, prompts.Summary)
	if !force {
		if hookResult.ReserveTokens > 0 {
			cfg.ReserveTokens = hookResult.ReserveTokens
		}
		if contextTokens <= mainMetadata.ContextWindow-cfg.ReserveTokens {
			return false, nil
		}
		if hookResult.KeepRecentTokens > 0 && hookResult.KeepRecentTokens != cfg.KeepRecentTokens {
			cfg.KeepRecentTokens = hookResult.KeepRecentTokens
			cutIndex = firstKeptIndexByTokens(messageEntries, cfg.KeepRecentTokens)
			if cutIndex <= 0 || cutIndex >= len(messageEntries) {
				return false, nil
			}
			firstKeptID, _ = messageEntries[cutIndex]["id"].(string)
			if firstKeptID == "" {
				return false, nil
			}
			toSummarize = messageEntries[:cutIndex]
			serialized, truncated = serializeConversationForCompaction(toSummarize, relaycompaction.DefaultToolResultMaxChars)
			if strings.TrimSpace(serialized) == "" {
				return false, nil
			}
		}
	}
	if hookResult.SummaryPrompt != "" {
		prompts.Summary = hookResult.SummaryPrompt
	}
	if hookResult.HandoffTemplate != "" {
		prompts.Handoff = hookResult.HandoffTemplate
	}

	summaryModel := cfg.Model
	if summaryModel == "" {
		summaryModel = m.config.Model
	}
	summaryMetadata, err := m.modelMetadata(summaryModel, cfg.ContextWindow)
	if err != nil {
		m.tracef("compaction metadata fallback for %s: %s", summaryModel, err.Error())
	}
	prompt := buildCompactionPrompt(prompts.Summary, priorSummary, serialized)
	inputTokens := relaycompaction.ApproxTokensText(prompt)
	summaryInputBudget := summaryMetadata.ContextWindow - cfg.MaxTokens - defaultCompactionSummaryInputReserve
	if summaryInputBudget <= 0 {
		return false, fmt.Errorf("summary model %s has no compaction input budget", summaryModel)
	}
	if inputTokens > summaryInputBudget {
		return false, fmt.Errorf("summary input tokens %d exceed budget %d for model %s", inputTokens, summaryInputBudget, summaryModel)
	}

	responseModel := summaryModel
	summary := strings.TrimSpace(hookResult.Summary)
	if summary == "" {
		req := &contracts.ModelRequest{
			Model:  summaryModel,
			System: relaycompaction.DefaultSummarySystemPrompt,
			Messages: []contracts.ContextMessage{
				{Role: "user", Content: jsonString(prompt)},
			},
			MaxTokens: cfg.MaxTokens,
			Options:   compactionOptions(cfg),
		}
		response, err := m.model.Generate(context.Background(), req)
		if err != nil {
			return false, err
		}
		responseModel = response.Model
		summary = strings.TrimSpace(textFromResponse(response))
		if summary == "" {
			return false, fmt.Errorf("summary model returned empty summary")
		}
	}
	details := map[string]any{
		"inputTokens": inputTokens,
		"truncated":   truncated,
		"chunks":      1,
	}
	if strings.TrimSpace(prompts.Handoff) != "" && prompts.Handoff != relaycompaction.DefaultHandoffTemplate {
		details["handoffTemplate"] = prompts.Handoff
	}
	if err := m.eventLog.AppendCompaction(summary, firstKeptID, responseModel, contextTokens, len(messageEntries), details); err != nil {
		return false, err
	}
	label := "compaction appended"
	if force {
		label = "compaction appended (forced)"
	}
	m.tracef("%s: firstKeptEntryId=%s messages=%d approxTokens=%d inputTokens=%d", label, firstKeptID, len(messageEntries), contextTokens, inputTokens)
	return true, nil
}

func (m *CompactionManager) SummarizeBranch(fromLeafID, targetLeafID string) (string, map[string]any, error) {
	cfg := normalizeCompactionConfig(m.config)
	fromPath := m.eventLog.PathToRoot(fromLeafID)
	if len(fromPath) == 0 {
		return "", nil, nil
	}
	targetPath := m.eventLog.PathToRoot(targetLeafID)
	if strings.TrimSpace(targetLeafID) != "" && len(targetPath) == 0 {
		return "", nil, fmt.Errorf("entry %s not found", targetLeafID)
	}
	commonAncestorID, fromStart := commonAncestor(fromPath, targetPath)
	var toSummarize []map[string]any
	for _, entry := range fromPath[fromStart:] {
		if t, _ := entry["type"].(string); t == contracts.KernelEventTypeMessage || t == contracts.KernelEventTypeCompaction || t == contracts.KernelEventTypeBranchSummary {
			toSummarize = append(toSummarize, entry)
		}
	}
	if len(toSummarize) == 0 {
		return "", nil, nil
	}
	prompts, err := relaycompaction.ResolvePrompts(m.profileRoot, cfg)
	if err != nil {
		return "", nil, err
	}
	summaryModel := cfg.Model
	if summaryModel == "" {
		summaryModel = m.config.Model
	}
	summaryMetadata, err := m.modelMetadata(summaryModel, cfg.ContextWindow)
	if err != nil {
		m.tracef("branch summary metadata fallback for %s: %s", summaryModel, err.Error())
	}
	summaryInputBudget := summaryMetadata.ContextWindow - cfg.MaxTokens - defaultCompactionSummaryInputReserve
	if summaryInputBudget <= 0 {
		return "", nil, fmt.Errorf("summary model %s has no branch summary input budget", summaryModel)
	}
	summary, responseModel, inputTokens, truncated, chunks, err := m.summarizeEntriesWithBudget(toSummarize, prompts.Summary, summaryModel, cfg, summaryInputBudget)
	if err != nil {
		return "", nil, err
	}
	return summary, map[string]any{
		"inputTokens":      inputTokens,
		"truncated":        truncated,
		"chunks":           chunks,
		"model":            responseModel,
		"commonAncestorId": commonAncestorID,
		"fromId":           fromLeafID,
		"targetId":         targetLeafID,
	}, nil
}

func (m *CompactionManager) summarizeEntriesWithBudget(entries []map[string]any, instruction, summaryModel string, cfg contracts.CompactionConfig, inputBudget int) (string, string, int, bool, int, error) {
	chunks, truncated := chunkEntriesForSummary(entries, instruction, inputBudget)
	if len(chunks) == 0 {
		return "", "", 0, truncated, 0, nil
	}
	var chunkSummaries []string
	var totalInputTokens int
	var responseModel string
	for _, chunk := range chunks {
		serialized, chunkTruncated := serializeConversationForCompaction(chunk, relaycompaction.DefaultToolResultMaxChars)
		truncated = truncated || chunkTruncated
		if strings.TrimSpace(serialized) == "" {
			continue
		}
		prompt := buildCompactionPrompt(instruction, "", serialized)
		inputTokens := relaycompaction.ApproxTokensText(prompt)
		totalInputTokens += inputTokens
		summary, model, err := m.generateSummary(prompt, summaryModel, cfg)
		if err != nil {
			return "", "", totalInputTokens, truncated, len(chunks), err
		}
		responseModel = model
		chunkSummaries = append(chunkSummaries, summary)
	}
	if len(chunkSummaries) == 0 {
		return "", "", totalInputTokens, truncated, len(chunks), fmt.Errorf("summary model returned empty branch summary")
	}
	if len(chunkSummaries) == 1 {
		return chunkSummaries[0], responseModel, totalInputTokens, truncated, len(chunks), nil
	}
	finalSerialized := strings.Join(chunkSummaries, "\n\n")
	finalPrompt := buildCompactionPrompt(instruction, "", finalSerialized)
	finalInputTokens := relaycompaction.ApproxTokensText(finalPrompt)
	if finalInputTokens > inputBudget {
		finalSerialized, truncated = truncateString(finalSerialized, max(1, inputBudget*4))
		finalPrompt = buildCompactionPrompt(instruction, "", finalSerialized)
		finalInputTokens = relaycompaction.ApproxTokensText(finalPrompt)
	}
	totalInputTokens += finalInputTokens
	summary, model, err := m.generateSummary(finalPrompt, summaryModel, cfg)
	if err != nil {
		return "", "", totalInputTokens, truncated, len(chunks), err
	}
	return summary, model, totalInputTokens, truncated, len(chunks), nil
}

func (m *CompactionManager) generateSummary(prompt, summaryModel string, cfg contracts.CompactionConfig) (string, string, error) {
	req := &contracts.ModelRequest{
		Model:  summaryModel,
		System: relaycompaction.DefaultSummarySystemPrompt,
		Messages: []contracts.ContextMessage{
			{Role: "user", Content: jsonString(prompt)},
		},
		MaxTokens: cfg.MaxTokens,
		Options:   compactionOptions(cfg),
	}
	response, err := m.model.Generate(context.Background(), req)
	if err != nil {
		return "", "", err
	}
	summary := strings.TrimSpace(textFromResponse(response))
	if summary == "" {
		return "", response.Model, fmt.Errorf("summary model returned empty branch summary")
	}
	return summary, response.Model, nil
}

func chunkEntriesForSummary(entries []map[string]any, instruction string, inputBudget int) ([][]map[string]any, bool) {
	var chunks [][]map[string]any
	var current []map[string]any
	var truncated bool
	for _, entry := range entries {
		candidate := append(append([]map[string]any(nil), current...), entry)
		serialized, wasTruncated := serializeConversationForCompaction(candidate, relaycompaction.DefaultToolResultMaxChars)
		prompt := buildCompactionPrompt(instruction, "", serialized)
		truncated = truncated || wasTruncated
		if relaycompaction.ApproxTokensText(prompt) <= inputBudget || len(current) == 0 {
			current = candidate
			if len(current) == 1 && relaycompaction.ApproxTokensText(prompt) > inputBudget {
				truncated = true
			}
			continue
		}
		chunks = append(chunks, current)
		current = []map[string]any{entry}
		serialized, wasTruncated = serializeConversationForCompaction(current, relaycompaction.DefaultToolResultMaxChars)
		truncated = truncated || wasTruncated
		prompt = buildCompactionPrompt(instruction, "", serialized)
		if relaycompaction.ApproxTokensText(prompt) > inputBudget {
			truncated = true
		}
	}
	if len(current) > 0 {
		chunks = append(chunks, current)
	}
	return chunks, truncated
}

func commonAncestor(fromPath, targetPath []map[string]any) (string, int) {
	var ancestorID string
	i := 0
	for i < len(fromPath) && i < len(targetPath) {
		fromID, _ := fromPath[i]["id"].(string)
		targetID, _ := targetPath[i]["id"].(string)
		if fromID == "" || fromID != targetID {
			break
		}
		ancestorID = fromID
		i++
	}
	return ancestorID, i
}

func (m *CompactionManager) modelMetadata(model string, fallbackContextWindow int) (contracts.ModelMetadata, error) {
	metadata, err := m.model.ModelMetadata(model)
	if err != nil {
		return contracts.ModelMetadata{Model: model, ContextWindow: fallbackContextWindow}, err
	}
	if metadata.ContextWindow <= 0 {
		metadata.ContextWindow = fallbackContextWindow
	}
	if metadata.Model == "" {
		metadata.Model = model
	}
	return metadata, nil
}

func (m *CompactionManager) tracef(format string, args ...any) {
	if m.trace != nil {
		m.trace(fmt.Sprintf(format, args...))
	}
}

func normalizeCompactionConfig(model contracts.ModelConfig) contracts.CompactionConfig {
	cfg := model.Compaction
	if cfg.ReserveTokens == 0 {
		cfg.ReserveTokens = defaultCompactionReserveTokens
	}
	if cfg.KeepRecentTokens == 0 {
		cfg.KeepRecentTokens = defaultCompactionKeepRecentTokens
	}
	if cfg.MaxTokens == 0 {
		cfg.MaxTokens = defaultCompactionMaxTokens
	}
	if cfg.ContextWindow == 0 {
		cfg.ContextWindow = defaultCompactionContextWindow
	}
	return cfg
}

func compactionOptions(cfg contracts.CompactionConfig) contracts.ModelOptions {
	return contracts.ModelOptions{
		MaxTokens: cfg.MaxTokens,
		Sampling:  cfg.Options.Sampling,
		Reasoning: cfg.Options.Reasoning,
	}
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
	var tokens int
	for _, entry := range entries {
		tokens += relaycompaction.ApproxTokensValue(entry["message"])
	}
	return tokens
}

func firstKeptIndexByTokens(entries []map[string]any, keepRecentTokens int) int {
	if keepRecentTokens <= 0 {
		return len(entries) - 1
	}
	var kept int
	for i := len(entries) - 1; i >= 0; i-- {
		kept += relaycompaction.ApproxTokensValue(entries[i]["message"])
		if kept >= keepRecentTokens {
			return i
		}
	}
	return 0
}

func buildCompactionPrompt(instruction string, priorSummary string, serializedConversation string) string {
	var b strings.Builder
	b.WriteString("<conversation>\n")
	b.WriteString(strings.TrimSpace(serializedConversation))
	b.WriteString("\n</conversation>\n\n")
	if strings.TrimSpace(priorSummary) != "" {
		b.WriteString("<previous_summary>\n")
		b.WriteString(strings.TrimSpace(priorSummary))
		b.WriteString("\n</previous_summary>\n\n")
	}
	b.WriteString("<instructions>\n")
	b.WriteString(strings.TrimSpace(instruction))
	b.WriteString("\n</instructions>")
	return b.String()
}

func serializeConversationForCompaction(entries []map[string]any, toolResultMaxChars int) (string, bool) {
	var b strings.Builder
	var truncated bool
	for _, entry := range entries {
		entryType, _ := entry["type"].(string)
		if entryType == contracts.KernelEventTypeCompaction || entryType == contracts.KernelEventTypeBranchSummary {
			if summary, _ := entry["summary"].(string); strings.TrimSpace(summary) != "" {
				label := "Compaction summary"
				if entryType == contracts.KernelEventTypeBranchSummary {
					label = "Branch summary"
				}
				b.WriteString("[")
				b.WriteString(label)
				b.WriteString("]: ")
				b.WriteString(strings.TrimSpace(summary))
				b.WriteString("\n\n")
			}
			continue
		}
		msg, _ := entry["message"].(map[string]any)
		if msg == nil {
			continue
		}
		role, _ := msg["role"].(string)
		content := msg["content"]
		var line string
		switch role {
		case "user":
			text, wasTruncated := contentToText(content, toolResultMaxChars)
			line, truncated = appendTruncation(truncated, text, wasTruncated)
			if line != "" {
				b.WriteString("[User]: ")
				b.WriteString(line)
				b.WriteString("\n\n")
			}
		case "assistant":
			text, tools, wasTruncated := assistantContentParts(content, toolResultMaxChars)
			truncated = truncated || wasTruncated
			if text != "" {
				b.WriteString("[Assistant]: ")
				b.WriteString(text)
				b.WriteString("\n\n")
			}
			if tools != "" {
				b.WriteString("[Assistant tool calls]: ")
				b.WriteString(tools)
				b.WriteString("\n\n")
			}
		case "tool", "toolResult":
			line, wasTruncated := truncateString(contentToTextNoLimit(content), toolResultMaxChars)
			truncated = truncated || wasTruncated
			if line != "" {
				b.WriteString("[Tool result]: ")
				b.WriteString(line)
				b.WriteString("\n\n")
			}
		default:
			text, wasTruncated := contentToText(content, toolResultMaxChars)
			line, truncated = appendTruncation(truncated, text, wasTruncated)
			if line != "" {
				b.WriteString("[")
				b.WriteString(roleLabel(role))
				b.WriteString("]: ")
				b.WriteString(line)
				b.WriteString("\n\n")
			}
		}
	}
	return strings.TrimSpace(b.String()), truncated
}

func appendTruncation(existing bool, text string, wasTruncated bool) (string, bool) {
	return text, existing || wasTruncated
}

func roleLabel(role string) string {
	if role == "" {
		return "Message"
	}
	return strings.ToUpper(role[:1]) + role[1:]
}

func contentToText(content any, maxChars int) (string, bool) {
	return truncateString(contentToTextNoLimit(content), maxChars)
}

func contentToTextNoLimit(content any) string {
	switch c := content.(type) {
	case nil:
		return ""
	case string:
		return c
	case []any:
		var parts []string
		for _, item := range c {
			block, _ := item.(map[string]any)
			if block == nil {
				data, _ := json.Marshal(item)
				parts = append(parts, string(data))
				continue
			}
			blockType, _ := block["type"].(string)
			switch blockType {
			case "text":
				if text, _ := block["text"].(string); text != "" {
					parts = append(parts, text)
				}
			case "image", "image_url":
				parts = append(parts, "[image content omitted]")
			case "tool_result":
				if text, _ := block["content"].(string); text != "" {
					parts = append(parts, text)
				} else {
					data, _ := json.Marshal(block["content"])
					parts = append(parts, string(data))
				}
			default:
				data, _ := json.Marshal(block)
				parts = append(parts, string(data))
			}
		}
		return strings.Join(parts, "\n")
	default:
		data, _ := json.Marshal(c)
		return string(data)
	}
}

func assistantContentParts(content any, maxChars int) (string, string, bool) {
	switch c := content.(type) {
	case string:
		text, truncated := truncateString(c, maxChars)
		return text, "", truncated
	case []any:
		var texts []string
		var toolCalls []string
		var truncated bool
		for _, item := range c {
			block, _ := item.(map[string]any)
			if block == nil {
				continue
			}
			blockType, _ := block["type"].(string)
			switch blockType {
			case "text":
				if text, wasTruncated := truncateString(stringField(block, "text"), maxChars); text != "" {
					texts = append(texts, text)
					truncated = truncated || wasTruncated
				}
			case "thinking", "reasoning_summary":
				if text, wasTruncated := truncateString(stringField(block, "text"), maxChars); text != "" {
					texts = append(texts, "[thinking] "+text)
					truncated = truncated || wasTruncated
				}
			case "tool_use", "tool_call":
				name := stringField(block, "name")
				if name == "" {
					name = stringField(block, "function")
				}
				args := block["input"]
				if args == nil {
					args = block["arguments"]
				}
				argText := contentToTextNoLimit(args)
				toolCalls = append(toolCalls, fmt.Sprintf("%s(%s)", name, argText))
			default:
				data, _ := json.Marshal(block)
				texts = append(texts, string(data))
			}
		}
		return strings.Join(texts, "\n"), strings.Join(toolCalls, "; "), truncated
	default:
		text, truncated := truncateString(contentToTextNoLimit(c), maxChars)
		return text, "", truncated
	}
}

func stringField(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

func truncateString(text string, maxChars int) (string, bool) {
	if maxChars <= 0 || len(text) <= maxChars {
		return text, false
	}
	omitted := len(text) - maxChars
	return fmt.Sprintf("%s\n\n[... %d more characters truncated]", text[:maxChars], omitted), true
}

func textFromResponse(resp *contracts.ModelResponse) string {
	if resp == nil {
		return ""
	}
	var parts []string
	for _, block := range resp.Content {
		if block.IsText() && block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "")
}
