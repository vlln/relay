// Package compact implements Relay's standalone, pluggable context compaction engine.
// It provides pi-style structured LLM handoff summarization (with iterative update
// support, user focus instructions, and deterministic read/modified file tracking)
// plus a zero-dependency heuristic fallback when no LLM provider is available or
// when the summarization call fails.
package compact

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"relay/ext/provider"
	"relay/ext/store"
	"relay/internal/profile"
	"relay/internal/trace"
)

const (
	// SystemPrompt instructs the summarization model to produce a handoff summary
	// rather than continuing the conversation.
	SystemPrompt = `You are a context summarization assistant. Your task is to read a conversation between a user and an AI coding assistant, then produce a structured summary following the exact format specified.

Do NOT continue the conversation. Do NOT respond to any questions in the conversation. ONLY output the structured summary.`

	// InitialPrompt is used when compacting a conversation segment with no prior summary.
	InitialPrompt = `The messages above are a conversation to summarize. Create a structured context checkpoint summary that another LLM will use to continue the work.

Use this EXACT format:

## Goal
[What is the user trying to accomplish? Can be multiple items if the session covers several tasks.]

## Constraints & Preferences
- [Any constraints, preferences, or requirements mentioned by user]
- [Or "(none)" if none were mentioned]

## Progress
### Done
- [x] [Completed tasks/changes]

### In Progress
- [ ] [Current work]

### Blocked
- [Issues preventing progress, if any]

## Key Decisions
- **[Decision]**: [Brief rationale]

## Next Steps
1. [Ordered list of what should happen next]

## Critical Context
- [Any data, examples, or references needed to continue]
- [Or "(none)" if not applicable]

Keep each section concise. Preserve exact file paths, function names, and error messages.`

	// UpdatePrompt is used when updating an existing compaction summary iteratively.
	UpdatePrompt = `The messages above are NEW conversation messages to incorporate into the existing summary provided in <previous-summary> tags.

Update the existing structured summary with new information. RULES:
- PRESERVE all existing information from the previous summary
- ADD new progress, decisions, and context from the new messages
- UPDATE the Progress section: move items from "In Progress" to "Done" when completed
- UPDATE "Next Steps" based on what was accomplished
- PRESERVE exact file paths, function names, and error messages
- If something is no longer relevant, you may remove it

Use this EXACT format:

## Goal
[Preserve existing goals, add new ones if the task expanded]

## Constraints & Preferences
- [Preserve existing, add new ones discovered]

## Progress
### Done
- [x] [Include previously done items AND newly completed items]

### In Progress
- [ ] [Current work - update based on progress]

### Blocked
- [Current blockers - remove if resolved]

## Key Decisions
- **[Decision]**: [Brief rationale - preserve important previous decisions, add new ones]

## Next Steps
1. [Update based on current state]

## Critical Context
- [Preserve important context, add new if needed]

Keep each section concise. Preserve exact file paths, function names, and error messages.`

	defaultTimeout      = 30 * time.Second
	maxTranscriptRunes  = 64000
	maxToolResultRunes  = 1200
	maxSummaryMaxTokens = 4096
)

// SummarizerFunc executes a single text-only summarization completion.
type SummarizerFunc func(ctx context.Context, systemPrompt, userPrompt string) (string, error)

// Request configures a single compaction operation over a persisted Relay session.
type Request struct {
	SessionDir string
	ProfileDir string
	KeepSteps  int
	Focus      string
	Heuristic  bool // force deterministic heuristic without LLM
	Timeout    time.Duration
	Summarizer SummarizerFunc // optional override (used in tests or custom hosts)
}

// Result is the structured output of a compaction operation.
type Result struct {
	Summary          string   `json:"summary"`
	KeepFromID      string   `json:"first_kept_id"`
	CompactedEntries int      `json:"compacted_entries"`
	ReadFiles        []string `json:"read_files,omitempty"`
	ModifiedFiles    []string `json:"modified_files,omitempty"`
	UsedLLM          bool     `json:"used_llm"`
	Warning          string   `json:"warning,omitempty"`
}

// Summarize inspects req.SessionDir read-only, selects a safe user-turn cut point,
// and produces a structured <runtime kind="compaction"> summary. When req.ProfileDir
// (or req.Summarizer) is provided and req.Heuristic is false, it runs pi-style
// structured LLM summarization and seamlessly falls back to deterministic heuristic
// summarization on any provider or network error.
func Summarize(ctx context.Context, req Request) (Result, bool) {
	if strings.TrimSpace(req.SessionDir) == "" {
		return Result{}, false
	}
	l, err := store.Open(req.SessionDir)
	if err != nil {
		return Result{}, false
	}
	defer l.Close()

	path := l.ActivePath()
	cutIdx, ok := SelectCut(path, req.KeepSteps)
	if !ok {
		return Result{}, false
	}

	prefix := path[:cutIdx]
	firstKeptID := path[cutIdx].ID
	prevSummary, newEntries := splitFromPreviousCompaction(prefix)
	readFiles, modifiedFiles := extractFileOps(prevSummary, newEntries)

	res := Result{
		KeepFromID:      firstKeptID,
		CompactedEntries: len(prefix),
		ReadFiles:        readFiles,
		ModifiedFiles:    modifiedFiles,
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}

	if !req.Heuristic && (req.Summarizer != nil || strings.TrimSpace(req.ProfileDir) != "") {
		llmCtx, cancel := context.WithTimeout(ctx, timeout)
		userPrompt := BuildUserPrompt(prevSummary, newEntries, req.Focus)
		var (
			llmText string
			llmErr  error
		)
		if req.Summarizer != nil {
			llmText, llmErr = req.Summarizer(llmCtx, SystemPrompt, userPrompt)
		} else {
			llmText, llmErr = summarizeWithProfile(llmCtx, req.ProfileDir, SystemPrompt, userPrompt)
		}
		cancel()

		llmText = strings.TrimSpace(llmText)
		if llmErr == nil && isStructuredSummary(llmText) {
			res.UsedLLM = true
			res.Summary = wrapCompactionBody(appendFileOps(llmText, readFiles, modifiedFiles))
			return res, true
		}
		if llmErr != nil {
			res.Warning = fmt.Sprintf("llm compaction fallback to heuristic: %v", llmErr)
		} else if llmText != "" {
			res.Warning = "llm compaction output lacked required structured sections; fell back to heuristic"
		}
	}

	res.Summary = buildHeuristicSummary(prefix, firstKeptID, readFiles, modifiedFiles, req.Focus)
	return res, true
}

// RunExternal invokes an external compaction operator binary (e.g. $RELAY_COMPACT)
// in --once mode and parses its JSON Result.
func RunExternal(ctx context.Context, binPath string, req Request) (Result, error) {
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := []string{"--once", "--session", req.SessionDir}
	if strings.TrimSpace(req.ProfileDir) != "" {
		args = append(args, "--profile", req.ProfileDir)
	}
	if req.KeepSteps > 0 {
		args = append(args, "--keep-steps", strconv.Itoa(req.KeepSteps))
	}
	if strings.TrimSpace(req.Focus) != "" {
		args = append(args, "--focus", req.Focus)
	}
	if req.Heuristic {
		args = append(args, "--heuristic")
	}
	out, err := exec.CommandContext(runCtx, binPath, args...).Output()
	if err != nil {
		return Result{}, err
	}
	var res Result
	if err := json.Unmarshal(out, &res); err != nil {
		return Result{}, fmt.Errorf("decode external compact output: %w", err)
	}
	if strings.TrimSpace(res.Summary) == "" || strings.TrimSpace(res.KeepFromID) == "" {
		return Result{}, fmt.Errorf("external compact returned empty summary or first_kept_id")
	}
	return res, nil
}

// SummarizeOrExternal uses $RELAY_COMPACT when set, falling back to in-process Summarize.
func SummarizeOrExternal(ctx context.Context, req Request) (Result, bool) {
	if extBin := strings.TrimSpace(os.Getenv("RELAY_COMPACT")); extBin != "" && req.Summarizer == nil {
		if res, err := RunExternal(ctx, extBin, req); err == nil {
			return res, true
		}
	}
	return Summarize(ctx, req)
}

// SelectCut finds a safe user-observation boundary keeping the latest keepSteps
// user turns intact (never splitting a tool_use / tool_result pair).
func SelectCut(path []trace.Entry, keepSteps int) (int, bool) {
	if len(path) < 2 {
		return 0, false
	}
	if keepSteps <= 0 {
		keepSteps = 2
	}
	var userIdx []int
	for i, e := range path {
		if e.Type == trace.TypeObservation && e.Source == trace.SourceUser {
			userIdx = append(userIdx, i)
		}
	}
	if len(userIdx) < 2 {
		return 0, false
	}
	keepPos := len(userIdx) - keepSteps
	if keepPos <= 0 {
		keepPos = len(userIdx) - 1
	}
	cutIdx := userIdx[keepPos]
	if cutIdx <= 0 {
		return 0, false
	}
	return cutIdx, true
}

func splitFromPreviousCompaction(prefix []trace.Entry) (prevSummary string, entries []trace.Entry) {
	lastComp := -1
	for i, e := range prefix {
		if e.Type == trace.TypeCompaction {
			lastComp = i
		}
	}
	if lastComp < 0 {
		return "", prefix
	}
	prev := unwrapCompactionBody(prefix[lastComp].Summary)
	return prev, prefix[lastComp+1:]
}

func unwrapCompactionBody(s string) string {
	s = strings.TrimSpace(s)
	const openTag = "<runtime kind=\"compaction\">"
	const closeTag = "</runtime>"
	if strings.HasPrefix(s, openTag) {
		s = strings.TrimPrefix(s, openTag)
	}
	if strings.HasSuffix(s, closeTag) {
		s = strings.TrimSuffix(s, closeTag)
	}
	return strings.TrimSpace(s)
}

func wrapCompactionBody(body string) string {
	safe := strings.ReplaceAll(strings.TrimSpace(body), "</runtime>", "&lt;/runtime&gt;")
	return "<runtime kind=\"compaction\">\n" + safe + "\n</runtime>"
}

// BuildUserPrompt constructs the LLM summarization prompt from an optional
// previous summary, newly compacted trace entries, and optional user focus.
func BuildUserPrompt(prevSummary string, entries []trace.Entry, focus string) string {
	var b strings.Builder
	b.WriteString("<conversation>\n")
	b.WriteString(serializeConversation(entries, maxTranscriptRunes))
	b.WriteString("\n</conversation>\n\n")
	if strings.TrimSpace(prevSummary) != "" {
		b.WriteString("<previous-summary>\n")
		b.WriteString(strings.TrimSpace(prevSummary))
		b.WriteString("\n</previous-summary>\n\n")
		b.WriteString(UpdatePrompt)
	} else {
		b.WriteString(InitialPrompt)
	}
	if f := strings.TrimSpace(focus); f != "" {
		b.WriteString("\n\nAdditional focus instructions from the user:\n")
		b.WriteString(f)
	}
	return b.String()
}

func serializeConversation(entries []trace.Entry, maxRunes int) string {
	var b strings.Builder
	written := 0
	appendLine := func(line string) bool {
		if written >= maxRunes {
			return false
		}
		rem := maxRunes - written
		if len([]rune(line)) > rem {
			line = clipRunes(line, rem)
		}
		b.WriteString(line)
		b.WriteByte('\n')
		written += len([]rune(line)) + 1
		return true
	}

	for _, e := range entries {
		switch e.Type {
		case trace.TypeObservation:
			if e.Source == trace.SourceUser {
				if txt := firstEntryText(e.Content); txt != "" {
					if !appendLine("[User]: " + strings.TrimSpace(txt)) {
						return b.String()
					}
				}
			} else if e.Source == trace.SourceTool {
				for _, blk := range e.Content {
					if blk.Type == trace.BlockToolResult {
						prefix := "[Tool result]"
						if blk.IsError {
							prefix = "[Tool error]"
						}
						txt := clipRunes(strings.TrimSpace(blk.Content), maxToolResultRunes)
						if txt != "" && !appendLine(prefix+": "+txt) {
							return b.String()
						}
					}
				}
			}
		case trace.TypeAction:
			var textParts []string
			var toolCalls []string
			for _, blk := range e.Content {
				switch blk.Type {
				case trace.BlockText:
					if t := strings.TrimSpace(blk.Text); t != "" {
						textParts = append(textParts, t)
					}
				case trace.BlockToolUse:
					if op := formatToolOp(blk); op != "" {
						toolCalls = append(toolCalls, op)
					}
				}
			}
			if len(textParts) > 0 {
				if !appendLine("[Assistant]: " + strings.Join(textParts, "\n")) {
					return b.String()
				}
			}
			if len(toolCalls) > 0 {
				if !appendLine("[Assistant tool calls]: " + strings.Join(toolCalls, "; ")) {
					return b.String()
				}
			}
		}
	}
	return strings.TrimSpace(b.String())
}

func summarizeWithProfile(ctx context.Context, profileDir, systemPrompt, userPrompt string) (string, error) {
	prof, err := store.LoadProfile(profileDir)
	if err != nil {
		return "", err
	}
	client, err := provider.NewClientFromProfileDir(profileDir)
	if err != nil {
		return "", err
	}
	req := trace.ModelRequest{
		Model:   prof.Manifest.Provider.Model,
		Options: profile.Options{MaxTokens: maxSummaryMaxTokens},
		System:  systemPrompt,
		Messages: []trace.ModelMessage{
			{
				Role: "user",
				Content: []trace.Block{
					{Type: trace.BlockText, Text: userPrompt},
				},
			},
		},
	}
	res, err := client.Stream(ctx, req, nil)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	for _, blk := range res.Content {
		if blk.Type == trace.BlockText && strings.TrimSpace(blk.Text) != "" {
			if out.Len() > 0 {
				out.WriteByte('\n')
			}
			out.WriteString(strings.TrimSpace(blk.Text))
		}
	}
	return out.String(), nil
}

func extractFileOps(prevSummary string, entries []trace.Entry) (readFiles, modifiedFiles []string) {
	readSet := make(map[string]bool)
	modSet := make(map[string]bool)

	for _, p := range extractTaggedLines(prevSummary, "read-files") {
		readSet[p] = true
	}
	for _, p := range extractTaggedLines(prevSummary, "modified-files") {
		modSet[p] = true
	}

	for _, e := range entries {
		if e.Type != trace.TypeAction {
			continue
		}
		for _, blk := range e.Content {
			if blk.Type != trace.BlockToolUse {
				continue
			}
			p := extractPathArg(blk.Input)
			if p == "" {
				continue
			}
			switch strings.ToLower(strings.TrimSpace(blk.Name)) {
			case "read", "read_file", "view_file":
				readSet[p] = true
			case "write", "write_file", "edit", "edit_file":
				modSet[p] = true
			}
		}
	}
	for p := range modSet {
		delete(readSet, p)
	}
	for p := range readSet {
		readFiles = append(readFiles, p)
	}
	for p := range modSet {
		modifiedFiles = append(modifiedFiles, p)
	}
	sort.Strings(readFiles)
	sort.Strings(modifiedFiles)
	return readFiles, modifiedFiles
}

func extractTaggedLines(text, tag string) []string {
	open := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	start := strings.Index(text, open)
	if start < 0 {
		return nil
	}
	rest := text[start+len(open):]
	end := strings.Index(rest, closeTag)
	if end < 0 {
		return nil
	}
	var out []string
	for _, line := range strings.Split(rest[:end], "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

func extractPathArg(in map[string]any) string {
	for _, k := range []string{"path", "file_path"} {
		if v, ok := in[k].(string); ok {
			v = strings.TrimSpace(v)
			if v != "" {
				return v
			}
		}
	}
	return ""
}

func appendFileOps(summary string, readFiles, modifiedFiles []string) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(summary))
	if len(readFiles) > 0 && !strings.Contains(summary, "<read-files>") {
		b.WriteString("\n\n<read-files>\n")
		b.WriteString(strings.Join(readFiles, "\n"))
		b.WriteString("\n</read-files>")
	}
	if len(modifiedFiles) > 0 && !strings.Contains(summary, "<modified-files>") {
		b.WriteString("\n\n<modified-files>\n")
		b.WriteString(strings.Join(modifiedFiles, "\n"))
		b.WriteString("\n</modified-files>")
	}
	return b.String()
}

func buildHeuristicSummary(prefix []trace.Entry, firstKeptID string, readFiles, modifiedFiles []string, focus string) string {
	var (
		requests   []string
		toolOps    []string
		seenOps    = make(map[string]bool)
		toolErrors []string
		lastReply  string
	)
	for _, e := range prefix {
		switch e.Type {
		case trace.TypeObservation:
			if e.Source == trace.SourceUser {
				if txt := firstEntryText(e.Content); txt != "" {
					if len(requests) < 4 {
						requests = append(requests, clipSingleLine(txt, 140))
					} else {
						requests[len(requests)-1] = clipSingleLine(txt, 140)
					}
				}
			} else if e.Source == trace.SourceTool {
				for _, blk := range e.Content {
					if blk.Type == trace.BlockToolResult && blk.IsError {
						if errTxt := clipSingleLine(blk.Content, 120); errTxt != "" {
							if len(toolErrors) < 4 {
								toolErrors = append(toolErrors, errTxt)
							} else {
								toolErrors[len(toolErrors)-1] = errTxt
							}
						}
					}
				}
			}
		case trace.TypeAction:
			for _, blk := range e.Content {
				switch blk.Type {
				case trace.BlockText:
					if txt := clipSingleLine(blk.Text, 180); txt != "" {
						lastReply = txt
					}
				case trace.BlockToolUse:
					op := formatToolOp(blk)
					if op != "" && !seenOps[op] && len(toolOps) < 16 {
						seenOps[op] = true
						toolOps = append(toolOps, op)
					}
				}
			}
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Compacted %d earlier trace entries before %s.", len(prefix), firstKeptID)
	if f := strings.TrimSpace(focus); f != "" {
		fmt.Fprintf(&b, "\nFocus: %s", clipSingleLine(f, 200))
	}
	if len(requests) > 0 {
		b.WriteString("\nUser requests:")
		for _, r := range requests {
			fmt.Fprintf(&b, "\n- %s", r)
		}
	}
	if len(toolOps) > 0 {
		fmt.Fprintf(&b, "\nTool operations: %s", strings.Join(toolOps, ", "))
	}
	if len(toolErrors) > 0 {
		b.WriteString("\nRecent tool errors:")
		for _, te := range toolErrors {
			fmt.Fprintf(&b, "\n- %s", te)
		}
	}
	if lastReply != "" {
		fmt.Fprintf(&b, "\nLatest assistant note: %s", lastReply)
	}
	return wrapCompactionBody(appendFileOps(b.String(), readFiles, modifiedFiles))
}

func firstEntryText(blocks []trace.Block) string {
	for _, blk := range blocks {
		if blk.Type == trace.BlockText && strings.TrimSpace(blk.Text) != "" {
			return blk.Text
		}
	}
	return ""
}

func formatToolOp(blk trace.Block) string {
	name := strings.TrimSpace(blk.Name)
	if name == "" {
		return ""
	}
	for _, k := range []string{"path", "file_path", "pattern", "command", "url", "prompt"} {
		if v, ok := blk.Input[k].(string); ok && strings.TrimSpace(v) != "" {
			return fmt.Sprintf("%s(%s)", name, clipSingleLine(v, 48))
		}
	}
	return name
}

func clipSingleLine(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	return clipRunes(s, maxRunes)
}

func clipRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(r[:maxRunes])
	}
	return string(r[:maxRunes-3]) + "..."
}

// isStructuredSummary guards against degenerate or conversational model replies
// (e.g. "acknowledged" or refusals) that would otherwise wipe session history.
func isStructuredSummary(s string) bool {
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	matched := 0
	for _, h := range []string{"## goal", "## constraints", "## progress", "## key decisions", "## next steps", "## critical context"} {
		if strings.Contains(lower, h) {
			matched++
		}
	}
	return matched >= 2
}
