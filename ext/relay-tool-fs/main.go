// Command relay-tool-fs implements Claude-Code-style structured file and search tools
// (read_file, write_file, edit_file, glob, grep) over Relay v3's Layer 1 `resident-jsonl`
// protocol. It uses pure Go stdlib with zero os/exec and zero internal relay imports.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

type rpcReq struct {
	Type   string         `json:"type,omitempty"`
	CallID string         `json:"call_id"`
	Name   string         `json:"name"`
	Input  map[string]any `json:"input,omitempty"`
}

var fsTools = []map[string]any{
	{
		"name":        "read_file",
		"description": "Read a UTF-8 text file with 1-indexed line numbers. Supports offset (1-based line) and limit (max lines).",
		"parameters": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":   map[string]any{"type": "string", "description": "File path (relative to work_dir or absolute)"},
				"offset": map[string]any{"type": "integer", "description": "1-indexed start line (default 1)"},
				"limit":  map[string]any{"type": "integer", "description": "Max lines to return (default 200, max 2000)"},
			},
			"required": []string{"path"},
		},
	},
	{
		"name":        "write_file",
		"description": "Atomically create or overwrite a file with exact UTF-8 content, creating parent directories if needed.",
		"parameters": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":    map[string]any{"type": "string", "description": "File path"},
				"content": map[string]any{"type": "string", "description": "Complete file content"},
			},
			"required": []string{"path", "content"},
		},
	},
	{
		"name":        "edit_file",
		"description": "Replace exact text in a file. Fails unless old_string matches uniquely (or replace_all is true).",
		"parameters": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":        map[string]any{"type": "string", "description": "File path"},
				"old_string":  map[string]any{"type": "string", "description": "Exact substring to replace"},
				"new_string":  map[string]any{"type": "string", "description": "Replacement substring"},
				"replace_all": map[string]any{"type": "boolean", "description": "Replace all occurrences instead of requiring uniqueness"},
			},
			"required": []string{"path", "old_string", "new_string"},
		},
	},
	{
		"name":        "glob",
		"description": "Find files matching a glob pattern (supports ** for recursive directory matching), ignoring .git and node_modules.",
		"parameters": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern": map[string]any{"type": "string", "description": "Glob pattern (e.g. **/*.go, src/*.ts)"},
				"path":    map[string]any{"type": "string", "description": "Optional base directory (default work_dir)"},
			},
			"required": []string{"pattern"},
		},
	},
	{
		"name":        "grep",
		"description": "Search file contents using a regular expression, returning path:line:text matches.",
		"parameters": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern":          map[string]any{"type": "string", "description": "Regular expression pattern"},
				"path":             map[string]any{"type": "string", "description": "Optional file or directory to search (default work_dir)"},
				"glob":             map[string]any{"type": "string", "description": "Optional filename glob filter (e.g. *.go)"},
				"case_insensitive": map[string]any{"type": "boolean", "description": "Case-insensitive regex matching"},
				"max_results":      map[string]any{"type": "integer", "description": "Max matching lines (default 100, max 500)"},
			},
			"required": []string{"pattern"},
		},
	},
}

func main() {
	workDir := flag.String("work-dir", ".", "default working directory for relative paths")
	listTools := flag.Bool("list-tools", false, "print ToolDeclaration JSON array and exit")
	flag.Parse()

	if *listTools {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(fsTools)
		return
	}

	absWork, err := filepath.Abs(*workDir)
	if err != nil {
		absWork = *workDir
	}

	var outMu sync.Mutex
	emit := func(v any) {
		outMu.Lock()
		defer outMu.Unlock()
		_ = json.NewEncoder(os.Stdout).Encode(v)
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req rpcReq
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		switch req.Type {
		case "cancel":
			// FS operations are fast and bounded; acknowledge cancel cleanly.
		case "", "call":
			content, isErr := dispatch(absWork, req.Name, req.Input)
			emit(map[string]any{
				"call_id":  req.CallID,
				"content":  content,
				"is_error": isErr,
			})
		default:
			emit(map[string]any{"call_id": req.CallID, "content": fmt.Sprintf("unknown request type %q", req.Type), "is_error": true})
		}
	}
}

func resolvePath(workDir, raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", fmt.Errorf("path is required")
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(workDir, p)
	}
	return filepath.Clean(p), nil
}

func dispatch(workDir, tool string, input map[string]any) (string, bool) {
	switch tool {
	case "read_file":
		return handleReadFile(workDir, input)
	case "write_file":
		return handleWriteFile(workDir, input)
	case "edit_file":
		return handleEditFile(workDir, input)
	case "glob":
		return handleGlob(workDir, input)
	case "grep":
		return handleGrep(workDir, input)
	default:
		return fmt.Sprintf("unknown tool %q", tool), true
	}
}

func intArg(input map[string]any, key string, def int) int {
	if v, ok := input[key].(float64); ok && int(v) > 0 {
		return int(v)
	}
	return def
}

func handleReadFile(workDir string, input map[string]any) (string, bool) {
	p, _ := input["path"].(string)
	target, err := resolvePath(workDir, p)
	if err != nil {
		return err.Error(), true
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return err.Error(), true
	}
	probe := raw
	if len(probe) > 8192 {
		probe = probe[:8192]
	}
	if bytes.IndexByte(probe, 0) >= 0 {
		return fmt.Sprintf("cannot read binary file %s (%d bytes)", target, len(raw)), true
	}

	offset := intArg(input, "offset", 1)
	limit := intArg(input, "limit", 200)
	if limit > 2000 {
		limit = 2000
	}

	lines := strings.Split(string(raw), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	total := len(lines)
	if total == 0 {
		return "(empty file)", false
	}
	if offset > total {
		return fmt.Sprintf("offset %d exceeds file length (%d lines)", offset, total), true
	}
	start := offset - 1
	end := start + limit
	if end > total {
		end = total
	}

	var sb strings.Builder
	for i := start; i < end; i++ {
		ln := lines[i]
		if len(ln) > 2000 {
			ln = ln[:2000] + " ... [truncated]"
		}
		fmt.Fprintf(&sb, "%d: %s\n", i+1, ln)
	}
	if end < total {
		fmt.Fprintf(&sb, "[lines %d-%d of %d; use offset=%d to read more]\n", offset, end, total, end+1)
	}
	return sb.String(), false
}

func atomicWrite(target string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".relay-fs-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func handleWriteFile(workDir string, input map[string]any) (string, bool) {
	p, _ := input["path"].(string)
	target, err := resolvePath(workDir, p)
	if err != nil {
		return err.Error(), true
	}
	content, ok := input["content"].(string)
	if !ok {
		return "content string is required", true
	}
	perm := os.FileMode(0o644)
	if st, err := os.Stat(target); err == nil {
		perm = st.Mode().Perm()
	}
	if err := atomicWrite(target, []byte(content), perm); err != nil {
		return err.Error(), true
	}
	lines := strings.Count(content, "\n")
	if content != "" && !strings.HasSuffix(content, "\n") {
		lines++
	}
	return fmt.Sprintf("wrote %d bytes (%d lines) to %s", len(content), lines, target), false
}

func handleEditFile(workDir string, input map[string]any) (string, bool) {
	p, _ := input["path"].(string)
	target, err := resolvePath(workDir, p)
	if err != nil {
		return err.Error(), true
	}
	oldStr, okOld := input["old_string"].(string)
	newStr, okNew := input["new_string"].(string)
	if !okOld || oldStr == "" || !okNew {
		return "non-empty old_string and new_string are required", true
	}
	if oldStr == newStr {
		return "old_string and new_string must differ", true
	}
	replaceAll, _ := input["replace_all"].(bool)

	st, err := os.Stat(target)
	if err != nil {
		return err.Error(), true
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return err.Error(), true
	}
	src := string(raw)
	count := strings.Count(src, oldStr)
	if count == 0 {
		return fmt.Sprintf("old_string not found in %s", target), true
	}
	if count > 1 && !replaceAll {
		return fmt.Sprintf("old_string matched %d times in %s; provide more context or set replace_all=true", count, target), true
	}

	var updated string
	if replaceAll {
		updated = strings.ReplaceAll(src, oldStr, newStr)
	} else {
		updated = strings.Replace(src, oldStr, newStr, 1)
	}
	if err := atomicWrite(target, []byte(updated), st.Mode().Perm()); err != nil {
		return err.Error(), true
	}
	return fmt.Sprintf("updated %s (%d replacement(s))", target, count), false
}

func shouldSkipDir(name string) bool {
	switch name {
	case ".git", "node_modules", ".venv", "__pycache__":
		return true
	}
	return false
}

func matchGlob(pattern, rel string) bool {
	pattern = filepath.ToSlash(pattern)
	rel = filepath.ToSlash(rel)
	if !strings.Contains(pattern, "**") {
		if ok, _ := filepath.Match(pattern, rel); ok {
			return true
		}
		if !strings.Contains(pattern, "/") {
			ok, _ := filepath.Match(pattern, filepath.Base(rel))
			return ok
		}
		return false
	}
	// Convert ** glob to regexp cleanly.
	var re strings.Builder
	re.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		if i+1 < len(pattern) && pattern[i] == '*' && pattern[i+1] == '*' {
			if i+2 < len(pattern) && pattern[i+2] == '/' {
				re.WriteString("(?:.*/)?")
				i += 2
			} else {
				re.WriteString(".*")
				i++
			}
			continue
		}
		switch c := pattern[i]; c {
		case '*':
			re.WriteString("[^/]*")
		case '?':
			re.WriteString("[^/]")
		case '.', '+', '(', ')', '|', '^', '$', '[', ']', '{', '}', '\\':
			re.WriteByte('\\')
			re.WriteByte(c)
		default:
			re.WriteByte(c)
		}
	}
	re.WriteString("$")
	rx, err := regexp.Compile(re.String())
	if err != nil {
		return false
	}
	return rx.MatchString(rel)
}

func handleGlob(workDir string, input map[string]any) (string, bool) {
	pat, _ := input["pattern"].(string)
	pat = strings.TrimSpace(pat)
	if pat == "" {
		return "pattern is required", true
	}
	base := workDir
	if p, _ := input["path"].(string); strings.TrimSpace(p) != "" {
		resolved, err := resolvePath(workDir, p)
		if err != nil {
			return err.Error(), true
		}
		base = resolved
	}
	const maxMatches = 500
	var matches []string
	truncated := false
	err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != base && shouldSkipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(base, path)
		if err != nil {
			rel = path
		}
		if matchGlob(pat, rel) {
			matches = append(matches, filepath.ToSlash(rel))
			if len(matches) >= maxMatches {
				truncated = true
				return fs.SkipAll
			}
		}
		return nil
	})
	if err != nil {
		return err.Error(), true
	}
	if len(matches) == 0 {
		return "(no matches)", false
	}
	sort.Strings(matches)
	out := strings.Join(matches, "\n")
	if truncated {
		out += fmt.Sprintf("\n[truncated at %d matches]", maxMatches)
	}
	return out, false
}

func handleGrep(workDir string, input map[string]any) (string, bool) {
	pat, _ := input["pattern"].(string)
	if pat == "" {
		return "pattern is required", true
	}
	if ci, _ := input["case_insensitive"].(bool); ci && !strings.HasPrefix(pat, "(?i)") {
		pat = "(?i)" + pat
	}
	rx, err := regexp.Compile(pat)
	if err != nil {
		return fmt.Sprintf("invalid regex: %v", err), true
	}
	base := workDir
	if p, _ := input["path"].(string); strings.TrimSpace(p) != "" {
		resolved, err := resolvePath(workDir, p)
		if err != nil {
			return err.Error(), true
		}
		base = resolved
	}
	fileGlob, _ := input["glob"].(string)
	maxResults := intArg(input, "max_results", 100)
	if maxResults > 500 {
		maxResults = 500
	}

	var results []string
	truncated := false
	searchFile := func(path, display string) error {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		probe := raw
		if len(probe) > 8192 {
			probe = probe[:8192]
		}
		if bytes.IndexByte(probe, 0) >= 0 {
			return nil
		}
		sc := bufio.NewScanner(bytes.NewReader(raw))
		sc.Buffer(make([]byte, 0, 16*1024), 1024*1024)
		lineNo := 0
		for sc.Scan() {
			lineNo++
			line := sc.Text()
			if rx.MatchString(line) {
				if len(line) > 300 {
					line = line[:300] + "..."
				}
				results = append(results, fmt.Sprintf("%s:%d:%s", display, lineNo, line))
				if len(results) >= maxResults {
					truncated = true
					return fs.SkipAll
				}
			}
		}
		return nil
	}

	info, err := os.Stat(base)
	if err != nil {
		return err.Error(), true
	}
	if !info.IsDir() {
		_ = searchFile(base, filepath.ToSlash(base))
	} else {
		_ = filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if path != base && shouldSkipDir(d.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			rel, err := filepath.Rel(base, path)
			if err != nil {
				rel = d.Name()
			}
			if fileGlob != "" && !matchGlob(fileGlob, rel) {
				return nil
			}
			return searchFile(path, filepath.ToSlash(rel))
		})
	}
	if len(results) == 0 {
		return "(no matches)", false
	}
	out := strings.Join(results, "\n")
	if truncated {
		out += fmt.Sprintf("\n[truncated at %d results]", maxResults)
	}
	return out, false
}
