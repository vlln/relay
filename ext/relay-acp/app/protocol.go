package app

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	piapp "relay/ext/relay-tool-pi/app"
	"relay/internal/trace"
)

const maxResourceLinkBytes = 256 * 1024

type acpPromptBlock struct {
	Type        string `json:"type"`
	Text        string `json:"text,omitempty"`
	URI         string `json:"uri,omitempty"`
	Name        string `json:"name,omitempty"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
	Data        string `json:"data,omitempty"`
	Resource    *struct {
		URI      string `json:"uri"`
		Text     string `json:"text,omitempty"`
		Blob     string `json:"blob,omitempty"`
		MimeType string `json:"mimeType,omitempty"`
	} `json:"resource,omitempty"`
}

func resolveAbsPath(cwd, p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if !filepath.IsAbs(p) && strings.TrimSpace(cwd) != "" {
		p = filepath.Join(cwd, p)
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

func toolKind(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "read", "read_file":
		return "read"
	case "edit", "edit_file", "write", "write_file":
		return "edit"
	case "delete", "delete_file", "remove", "rm":
		return "delete"
	case "move", "mv", "rename":
		return "move"
	case "grep", "find", "glob", "ls", "list_dir", "search":
		return "search"
	case "bash", "shell", "exec", "run_command", "pty_start", "pty_write", "pty_read", "pty_stop":
		return "execute"
	case "web_fetch", "web_search", "fetch":
		return "fetch"
	default:
		return "other"
	}
}

func extractToolPath(input map[string]any) string {
	for _, k := range []string{"path", "file_path"} {
		if v, ok := input[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func clipRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", " "), "\n", " "))
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes]) + "..."
}

func toolTitle(name string, input map[string]any) string {
	path := extractToolPath(input)
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "read", "read_file":
		if path != "" {
			return "Read " + path
		}
	case "edit", "edit_file":
		if path != "" {
			return "Edit " + path
		}
	case "write", "write_file":
		if path != "" {
			return "Write " + path
		}
	case "bash", "shell", "exec":
		if cmd, _ := input["command"].(string); strings.TrimSpace(cmd) != "" {
			return "Run: " + clipRunes(cmd, 80)
		}
	case "grep":
		if pat, _ := input["pattern"].(string); strings.TrimSpace(pat) != "" {
			if path != "" {
				return fmt.Sprintf("Search %q in %s", clipRunes(pat, 48), path)
			}
			return fmt.Sprintf("Search %q", clipRunes(pat, 60))
		}
	case "find", "glob", "ls", "list_dir":
		if path != "" {
			return "List " + path
		}
	case "web_fetch":
		if u, _ := input["url"].(string); strings.TrimSpace(u) != "" {
			return "Fetch " + clipRunes(u, 80)
		}
	case "web_search":
		if q, _ := input["query"].(string); strings.TrimSpace(q) != "" {
			return "Search web: " + clipRunes(q, 72)
		}
	}
	return name
}

func toolLocations(cwd, name string, input map[string]any) []map[string]any {
	path := extractToolPath(input)
	if path == "" {
		return nil
	}
	abs := resolveAbsPath(cwd, path)
	if abs == "" {
		return nil
	}
	loc := map[string]any{"path": abs}
	if off, ok := input["offset"].(float64); ok && off > 0 {
		loc["line"] = int(off)
	} else if line, ok := input["line"].(float64); ok && line > 0 {
		loc["line"] = int(line)
	}
	return []map[string]any{loc}
}

func buildToolCallUpdate(call trace.Block, cwd, status string, diffBlock map[string]any) map[string]any {
	u := map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    call.ID,
		"title":         toolTitle(call.Name, call.Input),
		"kind":          toolKind(call.Name),
		"status":        status,
		"rawInput":      call.Input,
	}
	if locs := toolLocations(cwd, call.Name, call.Input); len(locs) > 0 {
		u["locations"] = locs
	}
	if diffBlock != nil {
		u["content"] = []map[string]any{diffBlock}
	}
	return u
}

func buildPermissionToolCall(call trace.Block, cwd string, diffBlock map[string]any) map[string]any {
	tc := map[string]any{
		"toolCallId": call.ID,
		"title":      toolTitle(call.Name, call.Input),
		"kind":       toolKind(call.Name),
		"status":     "pending",
		"rawInput":   call.Input,
	}
	if locs := toolLocations(cwd, call.Name, call.Input); len(locs) > 0 {
		tc["locations"] = locs
	}
	if diffBlock != nil {
		tc["content"] = []map[string]any{diffBlock}
	}
	return tc
}

func makeDiffContent(absPath string, oldText *string, newText string) map[string]any {
	var oldVal any
	if oldText != nil {
		oldVal = *oldText
	}
	return map[string]any{
		"type":    "diff",
		"path":    absPath,
		"oldText": oldVal,
		"newText": newText,
	}
}

// previewToolDiff computes an ACP diff block for edit/write tools before execution
// when the target file can be read locally (without side effects).
func previewToolDiff(cwd string, call trace.Block) map[string]any {
	name := strings.ToLower(strings.TrimSpace(call.Name))
	path := extractToolPath(call.Input)
	if path == "" {
		return nil
	}
	absPath := resolveAbsPath(cwd, path)
	switch name {
	case "write", "write_file":
		newText, ok := call.Input["content"].(string)
		if !ok {
			return nil
		}
		var oldPtr *string
		if b, err := os.ReadFile(absPath); err == nil && utf8.Valid(b) {
			s := string(b)
			oldPtr = &s
		}
		return makeDiffContent(absPath, oldPtr, newText)
	case "edit", "edit_file":
		rawEdits, ok := call.Input["edits"].([]any)
		if !ok || len(rawEdits) == 0 {
			return nil
		}
		b, err := os.ReadFile(absPath)
		if err != nil || !utf8.Valid(b) {
			return nil
		}
		oldText := string(b)
		updated, _, errMsg := piapp.ApplyEdits(path, oldText, rawEdits)
		if errMsg != "" {
			return nil
		}
		return makeDiffContent(absPath, &oldText, updated)
	default:
		return nil
	}
}

func readFileURI(uri string) (string, string, bool) {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" {
		return "", "", false
	}
	p := u.Path
	if runtime.GOOS == "windows" {
		// Normalize Windows file URIs: file://C:/x -> host=C:, path=/x; file:///C:/x -> path=/C:/x.
		if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
			p = u.Host + u.Path
		}
		if len(p) >= 3 && (p[0] == '/' || p[0] == '\\') && p[2] == ':' {
			p = p[1:]
		}
		p = filepath.FromSlash(p)
	}
	if p == "" {
		return "", "", false
	}
	info, err := os.Stat(p)
	if err != nil || info.IsDir() || info.Size() > maxResourceLinkBytes {
		return p, "", false
	}
	b, err := os.ReadFile(p)
	if err != nil || !utf8.Valid(b) {
		return p, "", false
	}
	return p, string(b), true
}

// parsePromptBlocks converts ACP v1 prompt ContentBlocks into Relay trace.Blocks.
// It supports text, resource (embedded context), resource_link (mandatory per ACP v1),
// and image (mapped to Relay's native trace.BlockMedia). Unsupported blocks (e.g. audio)
// are never silently dropped.
func parsePromptBlocks(prompt []acpPromptBlock) ([]trace.Block, string, error) {
	var blocks []trace.Block
	var textParts []string
	var unsupported []string

	for _, blk := range prompt {
		switch blk.Type {
		case "", "text":
			if blk.Text != "" {
				blocks = append(blocks, trace.Block{Type: trace.BlockText, Text: blk.Text})
				textParts = append(textParts, blk.Text)
			}
		case "resource":
			if blk.Resource != nil && blk.Resource.Text != "" {
				rendered := fmt.Sprintf("<resource uri=%q>\n%s\n</resource>", blk.Resource.URI, blk.Resource.Text)
				blocks = append(blocks, trace.Block{Type: trace.BlockText, Text: rendered})
				textParts = append(textParts, rendered)
			} else if blk.Resource != nil && blk.Resource.Blob != "" && strings.HasPrefix(blk.Resource.MimeType, "image/") {
				blocks = append(blocks, trace.Block{
					Type:      trace.BlockMedia,
					MediaType: blk.Resource.MimeType,
					Data:      blk.Resource.Blob,
					Label:     blk.Resource.URI,
				})
			} else if blk.Resource != nil && blk.Resource.URI != "" {
				rendered := fmt.Sprintf("<resource uri=%q mimeType=%q />", blk.Resource.URI, blk.Resource.MimeType)
				blocks = append(blocks, trace.Block{Type: trace.BlockText, Text: rendered})
				textParts = append(textParts, rendered)
			}
		case "resource_link":
			uri := strings.TrimSpace(blk.URI)
			name := strings.TrimSpace(blk.Name)
			if uri == "" && name == "" {
				continue
			}
			var attrs []string
			if uri != "" {
				attrs = append(attrs, fmt.Sprintf("uri=%q", uri))
			}
			if name != "" {
				attrs = append(attrs, fmt.Sprintf("name=%q", name))
			}
			if title := strings.TrimSpace(blk.Title); title != "" {
				attrs = append(attrs, fmt.Sprintf("title=%q", title))
			}
			if mt := strings.TrimSpace(blk.MimeType); mt != "" {
				attrs = append(attrs, fmt.Sprintf("mimeType=%q", mt))
			}
			if desc := strings.TrimSpace(blk.Description); desc != "" {
				attrs = append(attrs, fmt.Sprintf("description=%q", desc))
			}
			var rendered string
			if _, content, ok := readFileURI(uri); ok {
				rendered = fmt.Sprintf("<resource_link %s>\n%s\n</resource_link>", strings.Join(attrs, " "), content)
			} else {
				rendered = fmt.Sprintf("<resource_link %s />", strings.Join(attrs, " "))
			}
			blocks = append(blocks, trace.Block{Type: trace.BlockText, Text: rendered})
			textParts = append(textParts, rendered)
		case "image":
			mt := strings.TrimSpace(blk.MimeType)
			if mt == "" {
				mt = "image/png"
			}
			if strings.TrimSpace(blk.Data) != "" {
				blocks = append(blocks, trace.Block{
					Type:      trace.BlockMedia,
					MediaType: mt,
					Data:      strings.TrimSpace(blk.Data),
					Label:     strings.TrimSpace(blk.URI),
				})
			} else if strings.TrimSpace(blk.URI) != "" {
				rendered := fmt.Sprintf("<image uri=%q mimeType=%q />", strings.TrimSpace(blk.URI), mt)
				blocks = append(blocks, trace.Block{Type: trace.BlockText, Text: rendered})
				textParts = append(textParts, rendered)
			}
		default:
			unsupported = append(unsupported, blk.Type)
		}
	}

	if len(blocks) == 0 && len(unsupported) > 0 {
		return nil, "", fmt.Errorf("unsupported prompt content block type(s): %s", strings.Join(unsupported, ", "))
	}
	if len(blocks) == 0 {
		return nil, "", fmt.Errorf("empty prompt")
	}
	if len(unsupported) > 0 {
		note := fmt.Sprintf("[unsupported content block(s) omitted: %s]", strings.Join(unsupported, ", "))
		blocks = append(blocks, trace.Block{Type: trace.BlockText, Text: note})
		textParts = append(textParts, note)
	}

	// Only treat as a slash command when the prompt is purely text with no media blocks.
	slashCandidate := ""
	hasMedia := false
	for _, b := range blocks {
		if b.Type == trace.BlockMedia {
			hasMedia = true
			break
		}
	}
	if !hasMedia {
		slashCandidate = strings.TrimSpace(strings.Join(textParts, "\n"))
	}
	return blocks, slashCandidate, nil
}

// formatProviderError turns raw provider errors + rpcclient metadata into a
// human-readable message and structured JSON-RPC error.data payload.
func formatProviderError(rawErr, errCode string, retryable bool, retryAfterMs int) (string, map[string]any) {
	raw := strings.TrimSpace(rawErr)
	if raw == "" {
		raw = "provider turn failed"
	}
	extracted := extractEmbeddedJSONMessage(raw)
	msg := raw
	switch {
	case strings.Contains(raw, "HTTP 401") || strings.Contains(raw, "HTTP 403") || errCode == "auth_error":
		detail := extracted
		if detail == "" {
			detail = raw
		}
		msg = fmt.Sprintf("Authentication failed (%s) — check your provider API key configuration.", detail)
	case strings.Contains(raw, "HTTP 429") || errCode == "rate_limit":
		detail := extracted
		if detail == "" {
			detail = "rate limit exceeded"
		}
		if retryAfterMs > 0 {
			msg = fmt.Sprintf("Rate limit exceeded (%s). Retry after %dms.", detail, retryAfterMs)
		} else {
			msg = fmt.Sprintf("Rate limit exceeded (%s). Please retry shortly.", detail)
		}
	case strings.Contains(raw, "HTTP 400") && extracted != "":
		msg = fmt.Sprintf("Provider rejected request (HTTP 400): %s", extracted)
	case extracted != "" && strings.Contains(raw, "{"):
		msg = extracted
	}

	data := map[string]any{
		"raw":       raw,
		"retryable": retryable,
	}
	if errCode != "" {
		data["code"] = errCode
	}
	if retryAfterMs > 0 {
		data["retryAfterMs"] = retryAfterMs
	}
	return msg, data
}

func extractEmbeddedJSONMessage(raw string) string {
	idx := strings.Index(raw, "{")
	if idx < 0 {
		return ""
	}
	var top map[string]any
	if json.Unmarshal([]byte(raw[idx:]), &top) != nil {
		return ""
	}
	if errObj, ok := top["error"].(map[string]any); ok {
		if m, ok := errObj["message"].(string); ok && strings.TrimSpace(m) != "" {
			return strings.TrimSpace(m)
		}
	}
	if m, ok := top["message"].(string); ok && strings.TrimSpace(m) != "" {
		return strings.TrimSpace(m)
	}
	return ""
}
