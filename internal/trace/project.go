package trace

import (
	"encoding/base64"
	"strings"

	"relay/internal/profile"
)

func (l *Log) Project(prof *profile.EffectiveProfile) ModelRequest {
	window, summary := l.activeProjectWindow()
	return projectWindowWithBlobStrings(prof, window, summary, l.ReadBlobStringCached)
}

func (l *Log) activeProjectWindow() ([]Entry, string) {
	l.mu.RLock()
	needPrefix := len(l.branchPrefixOffset) > 0 && (l.header.HEAD.RecordID != nil || len(l.branchCompactions[l.header.HEAD.Branch]) == 0)
	if needPrefix {
		l.mu.RUnlock()
		l.mu.Lock()
		l.ensureAllBranchesLoadedLocked()
		l.mu.Unlock()
		l.mu.RLock()
	}
	defer l.mu.RUnlock()
	segs, total := l.walkBranchSegmentsLocked(l.activeLeafID)
	if len(segs) == 0 {
		return nil, ""
	}
	segByBranch := make(map[string]branchSeg, len(segs))
	for _, sg := range segs {
		segByBranch[sg.branch] = sg
	}
	resolveGlobal := func(id string) (int, bool) {
		if id == "" {
			return 0, false
		}
		lloc, ok := l.byID[id]
		if !ok {
			return 0, false
		}
		sg, ok := segByBranch[lloc.branch]
		if !ok || lloc.idx >= len(sg.entries) || sg.entries[lloc.idx].ID != id {
			return 0, false
		}
		return sg.base + lloc.idx, true
	}

	startIdx, lastCutIdx := 0, -1
	var lastCutEntry Entry
	for _, sg := range segs {
		for _, idx := range l.branchCompactions[sg.branch] {
			if idx >= len(sg.entries) {
				break
			}
			e := sg.entries[idx]
			gIdx := sg.base + idx
			if e.FirstKeptID != "" || strings.TrimSpace(e.Summary) != "" {
				lastCutIdx = gIdx
				lastCutEntry = e
				candStart := gIdx + 1
				if e.FirstKeptID != "" {
					if kIdx, ok := resolveGlobal(e.FirstKeptID); ok {
						candStart = kIdx
					}
				}
				if candStart > startIdx {
					startIdx = candStart
				}
			}
		}
	}
	var summary string
	if lastCutIdx >= 0 {
		summary = lastCutEntry.Summary
	}
	windowLen := total - startIdx
	if windowLen <= 0 {
		return nil, summary
	}
	window := make([]Entry, 0, windowLen)
	for _, sg := range segs {
		sgEnd := sg.base + len(sg.entries)
		if sgEnd <= startIdx {
			continue
		}
		from := 0
		if startIdx > sg.base {
			from = startIdx - sg.base
		}
		window = append(window, sg.entries[from:]...)
	}
	return window, summary
}

func Project(prof *profile.EffectiveProfile, activePath []Entry) ModelRequest {
	return ProjectWithBlobs(prof, activePath, nil)
}

// ProjectWithBlobs projects (EffectiveProfile, ActivePath) -> ModelRequest, applying
// compaction cuts (first_kept_id + summary) verbatim without synthesizing prompt markup.
func ProjectWithBlobs(prof *profile.EffectiveProfile, activePath []Entry, readBlob func(sha256 string) ([]byte, error)) ModelRequest {
	var readStr func(string) (string, error)
	if readBlob != nil {
		readStr = func(h string) (string, error) {
			b, err := readBlob(h)
			if err != nil {
				return "", err
			}
			return string(b), nil
		}
	}
	return ProjectWithBlobStrings(prof, activePath, readStr)
}

func ProjectWithBlobStrings(prof *profile.EffectiveProfile, activePath []Entry, readBlob func(sha256 string) (string, error)) ModelRequest {
	startIdx, lastCutIdx := 0, -1
	var idIndex map[string]int
	for i, e := range activePath {
		if e.Type == TypeCompaction {
			if idIndex == nil && e.FirstKeptID != "" {
				idIndex = make(map[string]int, len(activePath))
				for j, ae := range activePath {
					idIndex[ae.ID] = j
				}
			}
			if e.FirstKeptID != "" || strings.TrimSpace(e.Summary) != "" {
				lastCutIdx = i
				candStart := i + 1
				if e.FirstKeptID != "" {
					if kIdx, ok := idIndex[e.FirstKeptID]; ok {
						candStart = kIdx
					}
				}
				// Monotonicity guard: a later compaction cannot resurrect already-truncated entries.
				if candStart > startIdx {
					startIdx = candStart
				}
			}
		}
	}
	var summary string
	if lastCutIdx >= 0 {
		summary = activePath[lastCutIdx].Summary
	}
	return projectWindowWithBlobStrings(prof, activePath[startIdx:], summary, readBlob)
}

func projectWindowWithBlobStrings(prof *profile.EffectiveProfile, window []Entry, summary string, readBlob func(sha256 string) (string, error)) ModelRequest {
	messages := make([]ModelMessage, 0, len(window)+1)
	if strings.TrimSpace(summary) != "" {
		messages = appendMessage(messages, "user", []Block{{
			Type: BlockText,
			Text: summary,
		}})
	}

	lastActionIdx := -1
	for i, e := range window {
		if e.Type == TypeAction {
			lastActionIdx = i
		}
	}

	var lastActionToolUseIDs map[string]bool
	var pendingMissing []Block
	for i, e := range window {
		switch e.Type {
		case TypeObservation:
			if e.IsEphemeral() && i < lastActionIdx {
				continue
			}
			blocks := hydrateBlocks(e.Content, prof, readBlob)
			if e.Source == SourceTool {
				var valid []Block
				for _, b := range blocks {
					if b.Type != BlockToolResult || lastActionToolUseIDs[b.ToolUseID] {
						valid = append(valid, b)
					}
				}
				if len(pendingMissing) > 0 {
					valid = append(valid, pendingMissing...)
					pendingMissing = nil
				}
				blocks = valid
			}
			if len(blocks) > 0 {
				messages = appendMessage(messages, "user", blocks)
			}
			lastActionToolUseIDs = nil
		case TypeAction:
			lastActionToolUseIDs = nil
			pendingMissing = nil
			if len(e.Content) > 0 {
				hydrated := hydrateBlocks(e.Content, prof, readBlob)
				messages = appendMessage(messages, "assistant", hydrated)
				for _, b := range hydrated {
					if b.Type == BlockToolUse {
						if lastActionToolUseIDs == nil {
							lastActionToolUseIDs = make(map[string]bool)
						}
						lastActionToolUseIDs[b.ID] = true
					}
				}
				if len(lastActionToolUseIDs) > 0 {
					missing, hasNextTool := missingToolResults(hydrated, window[i+1:])
					if !hasNextTool {
						if len(missing) > 0 {
							messages = appendMessage(messages, "user", missing)
						}
						lastActionToolUseIDs = nil
					} else {
						pendingMissing = missing
					}
				}
			}
		}
	}

	return ModelRequest{
		System: prof.System, Messages: messages, Tools: prof.AllToolDeclarations(),
		Model: prof.Manifest.Provider.Model, Options: prof.Manifest.Options,
	}
}

func hydrateBlocks(in []Block, prof *profile.EffectiveProfile, readBlob func(sha256 string) (string, error)) []Block {
	hasBlob := false
	for i := range in {
		if in[i].BlobRef != nil {
			hasBlob = true
			break
		}
	}
	if !hasBlob {
		return in
	}
	out := make([]Block, 0, len(in))
	for _, b := range in {
		if b.BlobRef != nil {
			if b.Type == BlockMedia {
				if prof == nil || !prof.Manifest.Provider.SupportsMedia(b.BlobRef.MediaType) {
					continue
				}
				if maxB := prof.Manifest.Provider.MaxMediaBytes; maxB > 0 && b.BlobRef.ByteLength > maxB {
					continue
				}
				if readBlob == nil {
					continue
				}
				rawStr, err := readBlob(b.BlobRef.SHA256)
				if err != nil {
					continue
				}
				b.MediaType = b.BlobRef.MediaType
				b.Data = base64.StdEncoding.EncodeToString([]byte(rawStr))
				b.BlobRef = nil
				out = append(out, b)
				continue
			}
			var resolved string
			if readBlob != nil {
				if s, err := readBlob(b.BlobRef.SHA256); err == nil {
					resolved = s
				}
			}
			if resolved == "" {
				resolved = b.BlobRef.Preview
			}
			if b.Type == BlockToolResult {
				b.Content = resolved
			} else {
				b.Text = resolved
			}
			b.BlobRef = nil
		}
		out = append(out, b)
	}
	return out
}

func missingToolResults(actionBlocks []Block, rest []Entry) ([]Block, bool) {
	answered := map[string]bool{}
	hasNextTool := false
	for _, r := range rest {
		if r.Type == TypeCompaction {
			continue
		}
		if r.Type == TypeObservation && r.Source == SourceTool {
			hasNextTool = true
			for _, b := range r.Content {
				if b.Type == BlockToolResult {
					answered[b.ToolUseID] = true
				}
			}
		}
		break
	}
	var synth []Block
	for _, b := range actionBlocks {
		if b.Type == BlockToolUse && !answered[b.ID] {
			synth = append(synth, Block{Type: BlockToolResult, ToolUseID: b.ID, Content: "interrupted", IsError: true})
		}
	}
	return synth, hasNextTool
}

func appendMessage(msgs []ModelMessage, role string, blocks []Block) []ModelMessage {
	if len(blocks) == 0 {
		return msgs
	}
	cp := append([]Block(nil), blocks...)
	if len(msgs) > 0 && msgs[len(msgs)-1].Role == role {
		msgs[len(msgs)-1].Content = append(msgs[len(msgs)-1].Content, cp...)
		return msgs
	}
	return append(msgs, ModelMessage{Role: role, Content: cp})
}
