package session

import (
	"context"
	"fmt"
	"strings"

	"relay/ext/compact"
	"relay/ext/rpcclient"
)

// BuildCompactionSummary inspects the session's active path read-only and
// produces a deterministic heuristic <runtime kind="compaction"> summary
// aligned to a safe user-turn boundary.
func BuildCompactionSummary(sessionDir string, keepSteps int) (summary string, firstKeptID string, ok bool) {
	res, ok := compact.Summarize(context.Background(), compact.Request{
		SessionDir: sessionDir,
		KeepSteps:  keepSteps,
		Heuristic:  true,
	})
	if !ok {
		return "", "", false
	}
	return res.Summary, res.KeepFromID, true
}

// BuildCompactionSummaryWithProfile runs the pluggable ext/compact engine
// (honoring $RELAY_COMPACT when set, otherwise pi-style structured LLM
// summarization using profileDir with automatic heuristic fallback).
func BuildCompactionSummaryWithProfile(ctx context.Context, sessionDir, profileDir string, keepSteps int, focus string) (summary string, firstKeptID string, ok bool) {
	res, ok := compact.SummarizeOrExternal(ctx, compact.Request{
		SessionDir: sessionDir,
		ProfileDir: profileDir,
		KeepSteps:  keepSteps,
		Focus:      focus,
	})
	if !ok {
		return "", "", false
	}
	return res.Summary, res.KeepFromID, true
}

// CompactManual appends a compaction record to the active session using
// deterministic heuristic summarization (or a literal customNote when provided).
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

// CompactManualWithProfile runs the standalone ext/compact engine (LLM structured
// summary with optional user focus instructions, $RELAY_COMPACT override, and
// heuristic fallback) and appends the resulting compaction entry to the session.
func CompactManualWithProfile(ctx context.Context, rpc *rpcclient.Client, sessionDir, profileDir string, keepSteps int, focus string) (string, error) {
	if summary, firstKeptID, ok := BuildCompactionSummaryWithProfile(ctx, sessionDir, profileDir, keepSteps, focus); ok {
		if err := rpc.AppendCompaction(summary, firstKeptID); err != nil {
			return "", err
		}
		return firstKeptID, nil
	}
	note := strings.TrimSpace(focus)
	if note == "" {
		note = "Manual compaction requested by user."
	}
	_, leaf := rpc.Status()
	summary := fmt.Sprintf("<runtime kind=\"compaction\">\n%s\n</runtime>", note)
	if err := rpc.AppendCompaction(summary, leaf); err != nil {
		return "", err
	}
	return leaf, nil
}
