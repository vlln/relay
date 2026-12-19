package trace

import (
	"encoding/base64"
	"strings"

	"relay/internal/profile"
)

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

func ApplyCompactionCut(e Entry, gIdx int, startIdx *int, summary *string, resolve func(string) (int, bool)) {
	if e.FirstKeptID == "" && strings.TrimSpace(e.Summary) == "" {
		return
	}
	*summary = e.Summary
	candStart := gIdx + 1
	if e.FirstKeptID != "" {
		if kIdx, ok := resolve(e.FirstKeptID); ok {
			candStart = kIdx
		}
	}
	// Monotonicity guard: a later compaction cannot resurrect already-truncated entries.
	if candStart > *startIdx {
		*startIdx = candStart
	}
}

// CompactionWindow computes the post-compaction suffix and latest summary of activePath.
func CompactionWindow(activePath []Entry) ([]Entry, string) {
	startIdx := 0
	var summary string
	var idIndex map[string]int
	resolve := func(id string) (int, bool) {
		if idIndex == nil {
			idIndex = make(map[string]int, len(activePath))
			for j, ae := range activePath {
				idIndex[ae.ID] = j
			}
		}
		idx, ok := idIndex[id]
		return idx, ok
	}
	for i, e := range activePath {
		if e.Type == TypeCompaction {
			ApplyCompactionCut(e, i, &startIdx, &summary, resolve)
		}
	}
	return activePath[startIdx:], summary
}

// ProjectStore projects any Store via its O(k) ActiveWindow and optional CAS BlobReader.
func ProjectStore(prof *profile.EffectiveProfile, s Store) ModelRequest {
	window, summary := s.ActiveWindow()
	var readBlob func(string) (string, error)
	if bs, ok := s.(BlobStringReader); ok {
		readBlob = bs.ReadBlobStringCached
	} else if br, ok := s.(BlobReader); ok {
		readBlob = func(h string) (string, error) {
			b, err := br.ReadBlob(h)
			if err != nil {
				return "", err
			}
			return string(b), nil
		}
	}
	return ProjectWindowWithBlobStrings(prof, window, summary, readBlob)
}

func ProjectWithBlobStrings(prof *profile.EffectiveProfile, activePath []Entry, readBlob func(sha256 string) (string, error)) ModelRequest {
	window, summary := CompactionWindow(activePath)
	return ProjectWindowWithBlobStrings(prof, window, summary, readBlob)
}

func ProjectWindowWithBlobStrings(prof *profile.EffectiveProfile, window []Entry, summary string, readBlob func(sha256 string) (string, error)) ModelRequest {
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
		System: prof.System, Messages: messages, Tools: prof.Manifest.Tools,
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
