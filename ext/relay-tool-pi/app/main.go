// Package app implements relay-tool-pi, a resident-jsonl Layer 2 tool server
// matching @mariozechner/pi-coding-agent 0.73.1 default tool semantics (read, bash, edit, write).
// It imports zero internal relay packages.
package app

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"relay/ext/toolhost"
	"relay/ext/toolschema"
)

const (
	defaultMaxLines = 2000
	defaultMaxBytes = 50 * 1024
)

// Declarations returns the verbatim pi 0.73.1 default tool declarations.
func Declarations() []toolschema.Declaration {
	return []toolschema.Declaration{
		{
			Name:        "read",
			Description: "Read the contents of a file. Supports text files and images (jpg, png, gif, webp). Images are sent as attachments. For text files, output is truncated to 2000 lines or 50KB (whichever is hit first). Use offset/limit for large files. When you need the full file, continue with offset until complete.",
			Parameters: map[string]any{
				"type":     "object",
				"required": []string{"path"},
				"properties": map[string]any{
					"path":   map[string]any{"type": "string", "description": "Path to the file to read (relative or absolute)"},
					"offset": map[string]any{"type": "number", "description": "Line number to start reading from (1-indexed)"},
					"limit":  map[string]any{"type": "number", "description": "Maximum number of lines to read"},
				},
			},
		},
		{
			Name:        "bash",
			Description: "Execute a bash command in the current working directory. Returns stdout and stderr. Output is truncated to last 2000 lines or 50KB (whichever is hit first). If truncated, full output is saved to a temp file. Optionally provide a timeout in seconds.",
			Parameters: map[string]any{
				"type":     "object",
				"required": []string{"command"},
				"properties": map[string]any{
					"command": map[string]any{"type": "string", "description": "Bash command to execute"},
					"timeout": map[string]any{"type": "number", "description": "Timeout in seconds (optional, no default timeout)"},
				},
			},
		},
		{
			Name:        "edit",
			Description: "Edit a single file using exact text replacement. Every edits[].oldText must match a unique, non-overlapping region of the original file. If two changes affect the same block or nearby lines, merge them into one edit instead of emitting overlapping edits. Do not include large unchanged regions just to connect distant changes.",
			Parameters: map[string]any{
				"type":                 "object",
				"required":             []string{"path", "edits"},
				"additionalProperties": false,
				"properties": map[string]any{
					"path": map[string]any{"type": "string", "description": "Path to the file to edit (relative or absolute)"},
					"edits": map[string]any{
						"type":        "array",
						"description": "One or more targeted replacements. Each edit is matched against the original file, not incrementally. Do not include overlapping or nested edits. If two changes touch the same block or nearby lines, merge them into one edit instead.",
						"items": map[string]any{
							"type":                 "object",
							"required":             []string{"oldText", "newText"},
							"additionalProperties": false,
							"properties": map[string]any{
								"oldText": map[string]any{"type": "string", "description": "Exact text for one targeted replacement. It must be unique in the original file and must not overlap with any other edits[].oldText in the same call."},
								"newText": map[string]any{"type": "string", "description": "Replacement text for this targeted edit."},
							},
						},
					},
				},
			},
		},
		{
			Name:        "write",
			Description: "Write content to a file. Creates the file if it doesn't exist, overwrites if it does. Automatically creates parent directories.",
			Parameters: map[string]any{
				"type":     "object",
				"required": []string{"path", "content"},
				"properties": map[string]any{
					"path":    map[string]any{"type": "string", "description": "Path to the file to write (relative or absolute)"},
					"content": map[string]any{"type": "string", "description": "Content to write to the file"},
				},
			},
		},
	}
}

// Main runs the relay-tool-pi resident-jsonl server or prints --list-tools JSON.
func Main() {
	fs := flag.NewFlagSet("relay-tool-pi", flag.ExitOnError)
	listTools := fs.Bool("list-tools", false, "print tool declarations as JSON and exit")
	workDir := fs.String("work-dir", ".", "working directory for relative paths and bash")
	_ = fs.Parse(os.Args[1:])

	if *listTools {
		toolhost.PrintTools(Declarations())
		return
	}
	absWork, err := filepath.Abs(*workDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "relay-tool-pi: %v\n", err)
		os.Exit(1)
	}
	h := NewHandler(absWork)
	toolhost.Serve(true, h)
}

// NewHandler returns a toolhost.Handler executing read, bash, edit, and write relative to workDir.
func NewHandler(workDir string) toolhost.Handler {
	return func(ctx context.Context, name string, input map[string]any, _ func(string)) (string, bool) {
		switch name {
		case "read":
			return execRead(workDir, input)
		case "bash":
			return execBash(ctx, workDir, input)
		case "edit":
			return execEdit(workDir, input)
		case "write":
			return execWrite(workDir, input)
		default:
			return fmt.Sprintf("unknown tool: %s", name), true
		}
	}
}

func resolvePath(workDir, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(workDir, p)
}

func asString(input map[string]any, key string) (string, bool) {
	v, ok := input[key]
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

func asInt(input map[string]any, key string) (int, bool) {
	v, ok := input[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	default:
		return 0, false
	}
}

func execRead(workDir string, input map[string]any) (string, bool) {
	rawPath, ok := asString(input, "path")
	if !ok || strings.TrimSpace(rawPath) == "" {
		return "missing required string parameter: path", true
	}
	absPath := resolvePath(workDir, rawPath)
	data, err := os.ReadFile(absPath)
	if err != nil {
		return err.Error(), true
	}
	allLines := strings.Split(string(data), "\n")
	totalLines := len(allLines)

	startLine := 0
	if offset, hasOffset := asInt(input, "offset"); hasOffset && offset > 0 {
		startLine = offset - 1
	}
	if startLine >= totalLines {
		return fmt.Sprintf("Offset %d is beyond end of file (%d lines total)", startLine+1, totalLines), true
	}
	startDisplay := startLine + 1

	endLine := totalLines
	hasLimit := false
	if limit, ok := asInt(input, "limit"); ok && limit >= 0 {
		hasLimit = true
		if startLine+limit < endLine {
			endLine = startLine + limit
		}
	}
	selected := allLines[startLine:endLine]
	if len(selected) > 0 && len(selected[0]) > defaultMaxBytes {
		return fmt.Sprintf(
			"[Line %d is %s, exceeds %s limit. Use bash: sed -n '%dp' %s | head -c %d]",
			startDisplay, formatSize(len(selected[0])), formatSize(defaultMaxBytes), startDisplay, rawPath, defaultMaxBytes,
		), false
	}

	var kept []string
	bytesUsed := 0
	truncByLines := false
	truncByBytes := false
	for i, line := range selected {
		if len(kept) >= defaultMaxLines {
			truncByLines = true
			break
		}
		add := len(line)
		if i > 0 {
			add++ // '\n'
		}
		if bytesUsed+add > defaultMaxBytes {
			truncByBytes = true
			break
		}
		kept = append(kept, line)
		bytesUsed += add
	}
	out := strings.Join(kept, "\n")
	endDisplay := startDisplay + len(kept) - 1
	nextOffset := endDisplay + 1
	if truncByLines {
		out += fmt.Sprintf("\n\n[Showing lines %d-%d of %d. Use offset=%d to continue.]", startDisplay, endDisplay, totalLines, nextOffset)
	} else if truncByBytes {
		out += fmt.Sprintf("\n\n[Showing lines %d-%d of %d (%s limit). Use offset=%d to continue.]", startDisplay, endDisplay, totalLines, formatSize(defaultMaxBytes), nextOffset)
	} else if hasLimit && endLine < totalLines {
		out += fmt.Sprintf("\n\n[%d more lines in file. Use offset=%d to continue.]", totalLines-endLine, endLine+1)
	}
	return out, false
}

func execBash(ctx context.Context, workDir string, input map[string]any) (string, bool) {
	command, ok := asString(input, "command")
	if !ok || strings.TrimSpace(command) == "" {
		return "missing required string parameter: command", true
	}
	if timeoutSec, hasTimeout := asInt(input, "timeout"); hasTimeout && timeoutSec > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
		defer cancel()
	}

	cmd := exec.CommandContext(ctx, "bash", "--noprofile", "--norc", "-c", command)
	cmd.Dir = workDir
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "BASH_ENV=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	runErr := cmd.Run()

	raw := buf.String()
	output, truncNotice := truncateTail(raw)
	if output == "" {
		output = "(no output)"
	}
	if truncNotice != "" {
		output += "\n\n" + truncNotice
	}
	if runErr != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Sprintf("%s\n\nCommand timed out", output), true
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return fmt.Sprintf("%s\n\nCommand aborted", output), true
		}
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			return fmt.Sprintf("%s\n\nCommand exited with code %d", output, exitErr.ExitCode()), true
		}
		return fmt.Sprintf("%s\n\n%s", output, runErr.Error()), true
	}
	return output, false
}

func truncateTail(raw string) (string, string) {
	if raw == "" {
		return "", ""
	}
	lines := strings.Split(raw, "\n")
	if len(lines) <= defaultMaxLines && len(raw) <= defaultMaxBytes {
		return raw, ""
	}
	start := len(lines) - 1
	bytesUsed := 0
	truncByBytes := false
	for start >= 0 {
		lineLen := len(lines[start])
		if start < len(lines)-1 {
			lineLen++ // '\n'
		}
		if len(lines)-start > defaultMaxLines {
			break
		}
		if bytesUsed+lineLen > defaultMaxBytes {
			truncByBytes = true
			break
		}
		bytesUsed += lineLen
		start--
	}
	keptStart := start + 1
	kept := strings.Join(lines[keptStart:], "\n")
	tmpPath := writeTempOutput(raw)
	startLine := keptStart + 1
	endLine := len(lines)
	if truncByBytes {
		return kept, fmt.Sprintf("[Showing lines %d-%d of %d (%s limit). Full output: %s]", startLine, endLine, len(lines), formatSize(defaultMaxBytes), tmpPath)
	}
	return kept, fmt.Sprintf("[Showing lines %d-%d of %d. Full output: %s]", startLine, endLine, len(lines), tmpPath)
}

func writeTempOutput(raw string) string {
	f, err := os.CreateTemp("", "pi-bash-*.log")
	if err != nil {
		return "(failed to create temp file)"
	}
	_, _ = f.WriteString(raw)
	_ = f.Close()
	return f.Name()
}

type editSpan struct {
	start   int
	end     int
	newText string
}

func execEdit(workDir string, input map[string]any) (string, bool) {
	rawPath, ok := asString(input, "path")
	if !ok || strings.TrimSpace(rawPath) == "" {
		return "missing required string parameter: path", true
	}
	rawEdits, ok := input["edits"].([]any)
	if !ok || len(rawEdits) == 0 {
		return "Edit tool input is invalid. edits must contain at least one replacement.", true
	}

	absPath := resolvePath(workDir, rawPath)
	buf, err := os.ReadFile(absPath)
	if err != nil {
		return fmt.Sprintf("Could not edit file: %s. %v.", rawPath, err), true
	}

	raw := string(buf)
	bom := ""
	if strings.HasPrefix(raw, "\ufeff") {
		bom = "\ufeff"
		raw = raw[len("\ufeff"):]
	}
	crlf := strings.Contains(raw, "\r\n")
	content := strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")

	spans := make([]editSpan, 0, len(rawEdits))
	for i, item := range rawEdits {
		m, ok := item.(map[string]any)
		if !ok {
			return fmt.Sprintf("Edit %d must be an object with oldText and newText.", i), true
		}
		oldText, okOld := asString(m, "oldText")
		newText, okNew := asString(m, "newText")
		if !okOld || !okNew {
			return fmt.Sprintf("Edit %d requires string oldText and newText.", i), true
		}
		oldNorm := strings.ReplaceAll(strings.ReplaceAll(oldText, "\r\n", "\n"), "\r", "\n")
		newNorm := strings.ReplaceAll(strings.ReplaceAll(newText, "\r\n", "\n"), "\r", "\n")
		if oldNorm == "" {
			return fmt.Sprintf("Edit %d has empty oldText.", i), true
		}
		idx := strings.Index(content, oldNorm)
		if idx == -1 {
			return fmt.Sprintf("Could not find exact text in %s for edit %d.", rawPath, i), true
		}
		if strings.Index(content[idx+1:], oldNorm) != -1 {
			return fmt.Sprintf("Found multiple occurrences of oldText in %s for edit %d. Please provide more context.", rawPath, i), true
		}
		spans = append(spans, editSpan{start: idx, end: idx + len(oldNorm), newText: newNorm})
	}

	sort.Slice(spans, func(i, j int) bool {
		if spans[i].start != spans[j].start {
			return spans[i].start < spans[j].start
		}
		return spans[i].end < spans[j].end
	})
	for i := 1; i < len(spans); i++ {
		if spans[i].start < spans[i-1].end {
			return fmt.Sprintf("Overlapping edits detected in %s. Merge nearby changes into one edit.", rawPath), true
		}
	}

	// Apply in reverse offset order against original content.
	out := content
	for i := len(spans) - 1; i >= 0; i-- {
		s := spans[i]
		out = out[:s.start] + s.newText + out[s.end:]
	}
	if crlf {
		out = strings.ReplaceAll(out, "\n", "\r\n")
	}
	if err := os.WriteFile(absPath, []byte(bom+out), 0644); err != nil {
		return fmt.Sprintf("Could not write file: %s. %v.", rawPath, err), true
	}
	return fmt.Sprintf("Successfully replaced %d block(s) in %s.", len(spans), rawPath), false
}

func execWrite(workDir string, input map[string]any) (string, bool) {
	rawPath, ok := asString(input, "path")
	if !ok || strings.TrimSpace(rawPath) == "" {
		return "missing required string parameter: path", true
	}
	content, ok := asString(input, "content")
	if !ok {
		return "missing required string parameter: content", true
	}
	absPath := resolvePath(workDir, rawPath)
	if err := os.MkdirAll(filepath.Dir(absPath), 0755); err != nil {
		return err.Error(), true
	}
	if err := os.WriteFile(absPath, []byte(content), 0644); err != nil {
		return err.Error(), true
	}
	return fmt.Sprintf("Successfully wrote %d bytes to %s", len(content), rawPath), false
}

func formatSize(b int) string {
	if b >= 1024 {
		return fmt.Sprintf("%dKB", b/1024)
	}
	return fmt.Sprintf("%dB", b)
}
