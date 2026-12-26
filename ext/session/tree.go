// Package session provides the shared Layer 2 agent session runtime used by
// interactive frontends (relay chat, relay acp, etc.): turn/tool execution loop
// with Layer 2 hooks and nested AGENTS.md injection, plus session tree formatting.
package session

import (
	"fmt"
	"sort"
	"strings"

	"relay/ext/store"
	"relay/internal/trace"
)

// TreeOptions controls formatting of the session branch/entry tree.
type TreeOptions struct {
	Color    bool
	MaxItems int // defaults to 12 when <= 0
}

func styleANSI(color bool, code, text string) string {
	if !color || text == "" {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

// ClipRunes truncates s to at most maxRunes UTF-8 runes, appending "..." when clipped.
func ClipRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "..."
}

// FormatTree renders the session's branches and recent active path entries.
func FormatTree(sessionDir string, opts TreeOptions) string {
	l, err := store.Open(sessionDir)
	if err != nil {
		return fmt.Sprintf("[tree] error: %v\n", err)
	}
	defer l.Close()

	maxItems := opts.MaxItems
	if maxItems <= 0 {
		maxItems = 12
	}
	hdr := l.Header()
	activeBranch, activeLeaf := l.ActiveBranch(), l.ActiveLeafID()
	shortActive := activeLeaf
	if shortActive == "" {
		shortActive = "root"
	} else if len(shortActive) > 6 {
		shortActive = shortActive[:6]
	}

	var b strings.Builder
	fmt.Fprintf(&b, "[tree] session=%s  %s@%s\n", hdr.ID, activeBranch, shortActive)

	branches := make([]string, 0, len(hdr.Branches))
	for name := range hdr.Branches {
		branches = append(branches, name)
	}
	sort.Strings(branches)
	for _, name := range branches {
		meta := hdr.Branches[name]
		mark := " "
		if name == activeBranch {
			mark = styleANSI(opts.Color, "31", "*")
		}
		parent := "root"
		if meta.ParentBranch != nil {
			parent = *meta.ParentBranch
			if meta.ParentRecordID != nil {
				parent += "@" + *meta.ParentRecordID
			}
		}
		fmt.Fprintf(&b, "  %s %s  (from %s)\n", mark, name, parent)
	}

	path := l.PathToRoot(activeLeaf)
	start := 0
	if len(path) > maxItems {
		start = len(path) - maxItems
		fmt.Fprintf(&b, "  ... (%d earlier entries)\n", start)
	}
	for _, e := range path[start:] {
		head := ""
		if e.ID == activeLeaf {
			head = styleANSI(opts.Color, "31", " <- HEAD")
		}
		preview := ""
		if e.Type == trace.TypeCompaction {
			preview = strings.ReplaceAll(strings.TrimSpace(e.Summary), "\n", " ")
		} else {
			for _, blk := range e.Content {
				if blk.Type == trace.BlockText && strings.TrimSpace(blk.Text) != "" {
					preview = strings.ReplaceAll(strings.TrimSpace(blk.Text), "\n", " ")
					break
				}
				if blk.Type == trace.BlockToolUse {
					preview = "tool_use(" + blk.Name + ")"
					break
				}
			}
		}
		shortID := e.ID
		if len(shortID) > 6 {
			shortID = shortID[:6]
		}
		role := "asst"
		switch {
		case e.Type == trace.TypeCompaction:
			role = "comp"
		case e.Source == "user":
			role = "user"
		case e.Source == "tool":
			role = "tool"
			if preview == "" {
				preview = "(result)"
			}
		case strings.HasPrefix(preview, "tool_use(") && strings.HasSuffix(preview, ")"):
			role = "call"
			preview = strings.TrimSuffix(strings.TrimPrefix(preview, "tool_use("), ")")
		}
		preview = ClipRunes(preview, 60)
		fmt.Fprintf(&b, "  %s  %-4s  %s%s\n",
			styleANSI(opts.Color, "2", shortID),
			styleANSI(opts.Color, "2", role),
			preview,
			head,
		)
	}
	return b.String()
}

// ResolveEntryID resolves an entry ID or unique short prefix in sessionDir.
func ResolveEntryID(sessionDir, arg string) (string, error) {
	l, err := store.Open(sessionDir)
	if err != nil {
		return "", err
	}
	defer l.Close()
	return l.ResolveEntryID(arg)
}
