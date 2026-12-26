// Package app implements relay-tool-pi, a resident-jsonl Layer 2 tool server
// matching @mariozechner/pi-coding-agent 0.73.1 default tool semantics (read, bash, edit, write).
// It imports zero internal relay packages.
package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"relay/ext/procutil"
	"relay/ext/toolhost"
	"relay/ext/toolschema"
)

const (
	defaultMaxLines = 2000
	defaultMaxBytes = 50 * 1024
)

// Declarations returns the verbatim pi 0.73.1 default tool declarations.
func Declarations() []toolschema.Declaration {
	return toolschema.Pi()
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

type fileTracker struct {
	mu     sync.Mutex
	hashes map[string][32]byte
}

func newFileTracker() *fileTracker {
	return &fileTracker{hashes: make(map[string][32]byte)}
}

func (ft *fileTracker) record(absPath string, data []byte) {
	if ft == nil {
		return
	}
	h := sha256.Sum256(data)
	ft.mu.Lock()
	ft.hashes[absPath] = h
	ft.mu.Unlock()
}

func (ft *fileTracker) checkStale(absPath, rawPath string, current []byte) string {
	if ft == nil {
		return ""
	}
	ft.mu.Lock()
	prev, ok := ft.hashes[absPath]
	ft.mu.Unlock()
	if !ok {
		return ""
	}
	if sha256.Sum256(current) != prev {
		return fmt.Sprintf("File %s was modified externally since your last read (another agent or process may have edited it). Call read on %s again to inspect the latest content before modifying.", rawPath, rawPath)
	}
	return ""
}

// NewHandler returns a toolhost.Handler executing read, bash, edit, and write relative to workDir.
func NewHandler(workDir string) toolhost.Handler {
	ft := newFileTracker()
	return func(ctx context.Context, name string, input map[string]any, onProgress func(string)) (string, bool) {
		switch name {
		case "read":
			return execRead(workDir, ft, input)
		case "bash":
			return execBash(ctx, workDir, input, onProgress)
		case "edit":
			return execEdit(workDir, ft, input)
		case "write":
			return execWrite(workDir, ft, input)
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


const maxPiReadFileBytes = 16 << 20 // 16 MiB cap to prevent OOM on huge logs/artifacts

func readFileBounded(absPath, rawPath string) ([]byte, error) {
	st, err := os.Stat(absPath)
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		return nil, fmt.Errorf("%s is a directory", rawPath)
	}
	if st.Size() > maxPiReadFileBytes {
		return nil, fmt.Errorf("file %s is too large (%d bytes, max %d bytes)", rawPath, st.Size(), maxPiReadFileBytes)
	}
	return os.ReadFile(absPath)
}

func execRead(workDir string, ft *fileTracker, input map[string]any) (string, bool) {
	rawPath, ok := asString(input, "path")
	if !ok || strings.TrimSpace(rawPath) == "" {
		return "missing required string parameter: path", true
	}
	absPath := resolvePath(workDir, rawPath)
	data, err := readFileBounded(absPath, rawPath)
	if err != nil {
		return err.Error(), true
	}
	ft.record(absPath, data)
	if mime, ok := imageMIME(absPath); ok {
		const maxImageBytes = 5 * 1024 * 1024
		if len(data) > maxImageBytes {
			return fmt.Sprintf("image %s is %s, exceeds 5MB limit", rawPath, formatSize(len(data))), true
		}
		b64 := base64.StdEncoding.EncodeToString(data)
		return fmt.Sprintf("[image: %s (%s, %s)]\ndata:%s;base64,%s", rawPath, mime, formatSize(len(data)), mime, b64), false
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

type progressBuffer struct {
	mu         sync.Mutex
	buf        bytes.Buffer
	onProgress func(string)
}

func (b *progressBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	n, err := b.buf.Write(p)
	b.mu.Unlock()
	if n > 0 && b.onProgress != nil {
		b.onProgress(string(p[:n]))
	}
	return n, err
}

func (b *progressBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func execBash(ctx context.Context, workDir string, input map[string]any, onProgress func(string)) (string, bool) {
	command, ok := asString(input, "command")
	if !ok || strings.TrimSpace(command) == "" {
		return "missing required string parameter: command", true
	}
	if timeoutSec, hasTimeout := asInt(input, "timeout"); hasTimeout && timeoutSec > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
		defer cancel()
	}

	cmd := exec.Command("bash", "--noprofile", "--norc", "-c", command)
	procutil.SetGroup(cmd)
	cmd.Dir = workDir
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "BASH_ENV=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	buf := &progressBuffer{onProgress: onProgress}
	cmd.Stdout = buf
	cmd.Stderr = buf
	if err := cmd.Start(); err != nil {
		return err.Error(), true
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = procutil.KillGroup(cmd)
		case <-done:
		}
	}()
	runErr := cmd.Wait()
	close(done)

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
	tmpPath := writeTempOutput(raw)
	if keptStart >= len(lines) {
		// Final line alone exceeds defaultMaxBytes: keep its UTF-8-safe tail within budget.
		last := lines[len(lines)-1]
		cut := len(last) - defaultMaxBytes
		if cut < 0 {
			cut = 0
		}
		for cut < len(last) && !utf8.RuneStart(last[cut]) {
			cut++
		}
		kept := last[cut:]
		return kept, fmt.Sprintf("[Showing last %s of line %d (of %d). Full output: %s]", formatSize(len(kept)), len(lines), len(lines), tmpPath)
	}
	kept := strings.Join(lines[keptStart:], "\n")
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

func execEdit(workDir string, ft *fileTracker, input map[string]any) (string, bool) {
	rawPath, ok := asString(input, "path")
	if !ok || strings.TrimSpace(rawPath) == "" {
		return "missing required string parameter: path", true
	}
	rawEdits, ok := input["edits"].([]any)
	if !ok || len(rawEdits) == 0 {
		return "Edit tool input is invalid. edits must contain at least one replacement.", true
	}

	absPath := resolvePath(workDir, rawPath)
	buf, err := readFileBounded(absPath, rawPath)
	if err != nil {
		return fmt.Sprintf("Could not edit file: %s. %v.", rawPath, err), true
	}
	if staleMsg := ft.checkStale(absPath, rawPath, buf); staleMsg != "" {
		return staleMsg, true
	}

	updated, count, errMsg := ApplyEdits(rawPath, string(buf), rawEdits)
	if errMsg != "" {
		return errMsg, true
	}
	if err := os.WriteFile(absPath, []byte(updated), 0644); err != nil {
		return fmt.Sprintf("Could not write file: %s. %v.", rawPath, err), true
	}
	ft.record(absPath, []byte(updated))
	return fmt.Sprintf("Successfully replaced %d block(s) in %s.", count, rawPath), false
}

func execWrite(workDir string, ft *fileTracker, input map[string]any) (string, bool) {
	rawPath, ok := asString(input, "path")
	if !ok || strings.TrimSpace(rawPath) == "" {
		return "missing required string parameter: path", true
	}
	content, ok := asString(input, "content")
	if !ok {
		return "missing required string parameter: content", true
	}
	absPath := resolvePath(workDir, rawPath)
	if cur, err := os.ReadFile(absPath); err == nil {
		if staleMsg := ft.checkStale(absPath, rawPath, cur); staleMsg != "" {
			return staleMsg, true
		}
	}
	if err := os.MkdirAll(filepath.Dir(absPath), 0755); err != nil {
		return err.Error(), true
	}
	if err := os.WriteFile(absPath, []byte(content), 0644); err != nil {
		return err.Error(), true
	}
	ft.record(absPath, []byte(content))
	return fmt.Sprintf("Successfully wrote %d bytes to %s", len(content), rawPath), false
}

func formatSize(b int) string {
	if b >= 1024 {
		return fmt.Sprintf("%dKB", b/1024)
	}
	return fmt.Sprintf("%dB", b)
}

// ApplyEdits applies a pi edits array atomically to raw file content, preserving UTF-8 BOM and CRLF.
func ApplyEdits(rawPath, raw string, rawEdits []any) (string, int, string) {
	if len(rawEdits) == 0 {
		return "", 0, "Edit tool input is invalid. edits must contain at least one replacement."
	}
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
			return "", 0, fmt.Sprintf("Edit %d must be an object with oldText and newText.", i)
		}
		oldText, okOld := asString(m, "oldText")
		newText, okNew := asString(m, "newText")
		if !okOld || !okNew {
			return "", 0, fmt.Sprintf("Edit %d requires string oldText and newText.", i)
		}
		oldNorm := strings.ReplaceAll(strings.ReplaceAll(oldText, "\r\n", "\n"), "\r", "\n")
		newNorm := strings.ReplaceAll(strings.ReplaceAll(newText, "\r\n", "\n"), "\r", "\n")
		if oldNorm == "" {
			return "", 0, fmt.Sprintf("Edit %d has empty oldText.", i)
		}
		idx := strings.Index(content, oldNorm)
		if idx == -1 {
			return "", 0, fmt.Sprintf("Could not find exact text in %s for edit %d.", rawPath, i)
		}
		if strings.Index(content[idx+1:], oldNorm) != -1 {
			return "", 0, fmt.Sprintf("Found multiple occurrences of oldText in %s for edit %d. Please provide more context.", rawPath, i)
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
			return "", 0, fmt.Sprintf("Overlapping edits detected in %s. Merge nearby changes into one edit.", rawPath)
		}
	}

	out := content
	for i := len(spans) - 1; i >= 0; i-- {
		s := spans[i]
		out = out[:s.start] + s.newText + out[s.end:]
	}
	if crlf {
		out = strings.ReplaceAll(out, "\n", "\r\n")
	}
	return bom + out, len(spans), ""
}

func imageMIME(path string) (string, bool) {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(path))) {
	case ".png":
		return "image/png", true
	case ".jpg", ".jpeg":
		return "image/jpeg", true
	case ".gif":
		return "image/gif", true
	case ".webp":
		return "image/webp", true
	default:
		return "", false
	}
}
