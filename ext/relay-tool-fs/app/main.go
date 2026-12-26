// Command relay-tool-fs implements Claude-Code-style structured file and search tools
// (read_file, write_file, edit_file, glob, grep) over Relay v3's Layer 1 `resident-jsonl`
// protocol. It uses pure Go stdlib with zero os/exec and zero internal relay imports.
package app

import (
	"bufio"
	"bytes"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"context"
	"relay/ext/toolhost"
	"relay/ext/toolschema"
)

func Main() {
	workDir := flag.String("work-dir", ".", "default working directory for relative paths")
	allowOutside := flag.Bool("allow-outside", false, "allow accessing paths outside work-dir")
	listTools := flag.Bool("list-tools", false, "print ToolDeclaration JSON array and exit")
	flag.Parse()

	if *listTools {
		toolhost.PrintTools(toolschema.FS())
		return
	}

	absWork, err := filepath.Abs(*workDir)
	if err != nil {
		absWork = *workDir
	}
	if realWork, rerr := filepath.EvalSymlinks(absWork); rerr == nil {
		absWork = realWork
	}
	fsAllowOutside = *allowOutside

	toolhost.Serve(false, func(_ context.Context, name string, input map[string]any, _ func(string)) (string, bool) {
		return dispatch(absWork, name, input)
	})
}

var fsAllowOutside bool

func resolvePath(workDir, raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", fmt.Errorf("path is required")
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(workDir, p)
	}
	clean := filepath.Clean(p)
	if fsAllowOutside {
		return clean, nil
	}
	resolved, err := evalPathWithAncestor(clean)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(workDir, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes workspace %q", raw, workDir)
	}
	return resolved, nil
}

// evalPathWithAncestor resolves symlinks on path or, if it does not yet exist,
// resolves symlinks on its nearest existing ancestor and re-joins the tail.
func evalPathWithAncestor(clean string) (string, error) {
	if real, err := filepath.EvalSymlinks(clean); err == nil {
		return real, nil
	}
	cur := clean
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean, nil
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{real}, tail...)
			return filepath.Join(parts...), nil
		}
	}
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


const (
	maxReadFileBytes = 16 << 20 // 16 MiB cap for read_file / edit_file
	maxGrepFileBytes = 8 << 20  // 8 MiB cap per file during grep
)

func clipUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func handleReadFile(workDir string, input map[string]any) (string, bool) {
	p, _ := input["path"].(string)
	target, err := resolvePath(workDir, p)
	if err != nil {
		return err.Error(), true
	}
	if st, err := os.Stat(target); err == nil {
		if st.IsDir() {
			return fmt.Sprintf("%s is a directory (use glob to list files)", displayPath(workDir, target)), true
		}
		if st.Size() > maxReadFileBytes {
			return fmt.Sprintf("file %s is too large (%d bytes, max %d bytes)", displayPath(workDir, target), st.Size(), maxReadFileBytes), true
		}
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return err.Error(), true
	}
	if isBinary(raw) {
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
		ln := strings.TrimSuffix(lines[i], "\r")
		if len(ln) > 2000 {
			ln = clipUTF8Bytes(ln, 2000) + " ... [truncated]"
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
	if st.Size() > maxReadFileBytes {
		return fmt.Sprintf("file %s is too large to edit (%d bytes, max %d bytes)", displayPath(workDir, target), st.Size(), maxReadFileBytes), true
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return err.Error(), true
	}
	src := string(raw)
	count := strings.Count(src, oldStr)
	if count == 0 && strings.Contains(src, "\r\n") && !strings.Contains(oldStr, "\r\n") {
		if oldCRLF := strings.ReplaceAll(oldStr, "\n", "\r\n"); strings.Count(src, oldCRLF) > 0 {
			oldStr = oldCRLF
			newStr = strings.ReplaceAll(strings.ReplaceAll(newStr, "\r\n", "\n"), "\n", "\r\n")
			count = strings.Count(src, oldStr)
		}
	}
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
	firstLine := 1 + strings.Count(src[:strings.Index(src, oldStr)], "\n")
	return fmt.Sprintf("updated %s:%d (%d replacement(s))", displayPath(workDir, target), firstLine, count), false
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

func isBinary(raw []byte) bool {
	if len(raw) > 8192 {
		raw = raw[:8192]
	}
	return bytes.IndexByte(raw, 0) >= 0
}

func resolveBase(workDir string, input map[string]any) (string, error) {
	if p, _ := input["path"].(string); strings.TrimSpace(p) != "" {
		return resolvePath(workDir, p)
	}
	return workDir, nil
}

func walkFiles(base string, fn func(path, rel string) error) error {
	return filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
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
		return fn(path, rel)
	})
}

func handleGlob(workDir string, input map[string]any) (string, bool) {
	pat, _ := input["pattern"].(string)
	pat = strings.TrimSpace(pat)
	if pat == "" {
		return "pattern is required", true
	}
	base, err := resolveBase(workDir, input)
	if err != nil {
		return err.Error(), true
	}
	const maxMatches = 500
	var matches []string
	truncated := false
	err = walkFiles(base, func(_, rel string) error {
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
	base, err := resolveBase(workDir, input)
	if err != nil {
		return err.Error(), true
	}
	fileGlob, _ := input["glob"].(string)
	maxResults := intArg(input, "max_results", 100)
	if maxResults > 500 {
		maxResults = 500
	}

	var results []string
	truncated := false
	searchFile := func(path, display string) error {
		st, err := os.Stat(path)
		if err != nil || st.IsDir() || st.Size() > maxGrepFileBytes {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return nil
		}
		defer f.Close()
		var sniff [512]byte
		n, rerr := f.Read(sniff[:])
		if rerr != nil && rerr != io.EOF {
			return nil
		}
		if isBinary(sniff[:n]) {
			return nil
		}
		sc := bufio.NewScanner(io.MultiReader(bytes.NewReader(sniff[:n]), f))
		sc.Buffer(make([]byte, 0, 16*1024), 1024*1024)
		lineNo := 0
		for sc.Scan() {
			lineNo++
			line := sc.Text()
			if rx.MatchString(line) {
				if len(line) > 300 {
					line = clipUTF8Bytes(line, 300) + "..."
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
		_ = searchFile(base, displayPath(workDir, base))
	} else {
		_ = walkFiles(base, func(path, rel string) error {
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

func displayPath(workDir, target string) string {
	if rel, err := filepath.Rel(workDir, target); err == nil && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(target)
}
