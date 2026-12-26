package toolhost

import (
	"fmt"
	"sort"
	"strings"
)

type editSpan struct {
	start   int
	end     int
	newText string
}

// ApplyEdits applies an array of {oldText, newText} replacements atomically to
// raw file content, preserving UTF-8 BOM and CRLF line endings.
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
		oldText, okOld := m["oldText"].(string)
		newText, okNew := m["newText"].(string)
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
