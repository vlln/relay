package compaction

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"relay-go/internal/contracts"
)

const (
	DefaultSummarySystemPrompt = "You are a context summarization assistant. Read the serialized conversation and produce only the structured summary. Do not continue the conversation."
	DefaultSummaryPrompt       = `Create or update a compact handoff summary for a coding agent session.

Use this structure:

## Goal
[What the user is trying to accomplish]

## Constraints & Preferences
- [Requirements and preferences mentioned by the user]

## Progress
### Done
- [x] [Completed work]

### In Progress
- [ ] [Current work]

### Blocked
- [Issues, if any]

## Key Decisions
- **[Decision]**: [Rationale]

## Next Steps
1. [What should happen next]

## Critical Context
- [Facts, files, commands, errors, and tool results needed to continue]

Keep it concise. Preserve exact file paths, function names, commands, errors, model/config names, and user decisions.`
	DefaultHandoffTemplate = `The conversation history before this point was compacted into the following summary:

<summary>
{{summary}}
</summary>`
	DefaultToolResultMaxChars = 2000
)

type Prompts struct {
	Summary string
	Handoff string
}

func ResolvePrompts(profileRoot string, cfg contracts.CompactionConfig) (Prompts, error) {
	summary := DefaultSummaryPrompt
	handoff := DefaultHandoffTemplate
	var err error
	if strings.TrimSpace(cfg.PromptFiles.Summary) != "" {
		summary, err = readPromptFile(profileRoot, cfg.PromptFiles.Summary)
		if err != nil {
			return Prompts{}, fmt.Errorf("summary prompt: %w", err)
		}
	}
	if strings.TrimSpace(cfg.PromptFiles.Handoff) != "" {
		handoff, err = readPromptFile(profileRoot, cfg.PromptFiles.Handoff)
		if err != nil {
			return Prompts{}, fmt.Errorf("handoff prompt: %w", err)
		}
	}
	return Prompts{Summary: strings.TrimSpace(summary), Handoff: strings.TrimSpace(handoff)}, nil
}

func readPromptFile(profileRoot, name string) (string, error) {
	name = strings.TrimSpace(name)
	if filepath.IsAbs(name) {
		return "", fmt.Errorf("path must be relative to profile root: %s", name)
	}
	path := filepath.Clean(filepath.Join(profileRoot, name))
	root := filepath.Clean(profileRoot)
	if path != root && !strings.HasPrefix(path, root+string(os.PathSeparator)) {
		return "", fmt.Errorf("path escapes profile root: %s", name)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(string(data)) == "" {
		return "", fmt.Errorf("file is empty: %s", name)
	}
	return string(data), nil
}

func RenderHandoff(template, summary string) string {
	template = strings.TrimSpace(template)
	if template == "" {
		template = DefaultHandoffTemplate
	}
	if strings.Contains(template, "{{summary}}") {
		return strings.ReplaceAll(template, "{{summary}}", strings.TrimSpace(summary))
	}
	return strings.TrimRight(template, "\n") + "\n\n" + strings.TrimSpace(summary)
}

func ApproxTokensText(text string) int {
	if text == "" {
		return 0
	}
	return (len(text) + 3) / 4
}

func ApproxTokensValue(value any) int {
	data, _ := json.Marshal(value)
	return ApproxTokensText(string(data))
}
