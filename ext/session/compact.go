package session

import (
	"fmt"
	"strings"

	"relay/ext/rpcclient"
	"relay/ext/store"
	"relay/internal/trace"
)

// BuildCompactionSummary inspects the session's active path read-only and
// produces a structured <runtime kind="compaction"> summary covering entries
// before a safe user-turn boundary, keeping the most recent keepSteps user turns
// intact (never splitting a tool_use / tool_result pair).
func BuildCompactionSummary(sessionDir string, keepSteps int) (summary string, firstKeptID string, ok bool) {
	if strings.TrimSpace(sessionDir) == "" {
		return "", "", false
	}
	l, err := store.Open(sessionDir)
	if err != nil {
		return "", "", false
	}
	defer l.Close()

	path := l.ActivePath()
	if len(path) < 2 {
		return "", "", false
	}
	if keepSteps <= 0 {
		keepSteps = 2
	}

	// Collect indices of user observation entries (safe compaction boundaries).
	var userIdx []int
	for i, e := range path {
		if e.Type == trace.TypeObservation && e.Source == trace.SourceUser {
			userIdx = append(userIdx, i)
		}
	}
	if len(userIdx) < 2 {
		return "", "", false
	}

	// Pick the earliest user turn to keep so at least one prior turn is compacted.
	keepPos := len(userIdx) - keepSteps
	if keepPos <= 0 {
		keepPos = len(userIdx) - 1
	}
	cutIdx := userIdx[keepPos]
	if cutIdx <= 0 {
		return "", "", false
	}

	prefix := path[:cutIdx]
	firstKeptID = path[cutIdx].ID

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
	b.WriteString("<runtime kind=\"compaction\">\n")
	fmt.Fprintf(&b, "Compacted %d earlier trace entries before %s.\n", len(prefix), firstKeptID)
	if len(requests) > 0 {
		b.WriteString("User requests:\n")
		for _, r := range requests {
			fmt.Fprintf(&b, "- %s\n", r)
		}
	}
	if len(toolOps) > 0 {
		fmt.Fprintf(&b, "Tool operations: %s\n", strings.Join(toolOps, ", "))
	}
	if len(toolErrors) > 0 {
		b.WriteString("Recent tool errors:\n")
		for _, te := range toolErrors {
			fmt.Fprintf(&b, "- %s\n", te)
		}
	}
	if lastReply != "" {
		fmt.Fprintf(&b, "Latest assistant note: %s\n", lastReply)
	}
	b.WriteString("</runtime>")
	return b.String(), firstKeptID, true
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
	return ClipRunes(s, maxRunes)
}

// CompactManual appends a compaction record to the active session. When
// customNote is empty, it builds a structured summary from the persisted trace
// aligned to a safe user-turn boundary; otherwise it records the custom note
// at the current leaf.
func CompactManual(rpc *rpcclient.Client, sessionDir string, keepSteps int, customNote string) (string, error) {
	note := strings.TrimSpace(customNote)
	if note == "" {
		if summary, firstKeptID, ok := BuildCompactionSummary(sessionDir, keepSteps); ok {
			if err := rpc.AppendCompaction(summary, firstKeptID); err != nil {
				return "", err
			}
			return firstKeptID, nil
		}
		note = "Manual compaction requested by user."
	}
	_, leaf := rpc.Status()
	summary := fmt.Sprintf("<runtime kind=\"compaction\">\n%s\n</runtime>", note)
	if err := rpc.AppendCompaction(summary, leaf); err != nil {
		return "", err
	}
	return leaf, nil
}
