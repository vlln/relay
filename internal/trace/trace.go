// Package trace implements the append-only session event tree (events.jsonl),
// pure deterministic context projection, and static cross-profile session forking.
package trace

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"relay/internal/profile"
)

const (
	TypeSession     = "session"
	TypeObservation = "observation"
	TypeAction      = "action"
	TypeCompaction  = "compaction"
	TypeLeaf        = "leaf"

	BlockText       = "text"
	BlockThinking   = "thinking"
	BlockToolUse    = "tool_use"
	BlockToolResult = "tool_result"

	SourceUser = "user"
	SourceTool = "tool"
)

type Block struct {
	Type      string         `json:"type"`
	Text      string         `json:"text,omitempty"`
	Signature string         `json:"signature,omitempty"`
	ID        string         `json:"id,omitempty"`
	Name      string         `json:"name,omitempty"`
	Input     map[string]any `json:"input,omitempty"`
	ToolUseID string         `json:"tool_use_id,omitempty"`
	Content   string         `json:"content,omitempty"`
	IsError   bool           `json:"is_error,omitempty"`
}

type Usage struct {
	Input       int `json:"input,omitempty"`
	Output      int `json:"output,omitempty"`
	CacheRead   int `json:"cache_read,omitempty"`
	CacheWrite  int `json:"cache_write,omitempty"`
	TotalTokens int `json:"total_tokens,omitempty"`
}

type SessionHeader struct {
	Type                     string  `json:"type"`
	Version                  int     `json:"version"`
	ID                       string  `json:"id"`
	TS                       string  `json:"ts"`
	ProfileFingerprint       string  `json:"profile_fingerprint"`
	ParentSession            *string `json:"parent_session"`
	ParentProfileFingerprint *string `json:"parent_profile_fingerprint"`
	ForkedFrom               *string `json:"forked_from"`
	ForkBoundary             *string `json:"fork_boundary"`
}

type Entry struct {
	Type        string  `json:"type"`
	ID          string  `json:"id"`
	ParentID    *string `json:"parent_id"`
	TS          string  `json:"ts"`
	Source      string  `json:"source,omitempty"`
	Ephemeral   *bool   `json:"ephemeral,omitempty"`
	Content     []Block `json:"content,omitempty"`
	StopReason  string  `json:"stop_reason,omitempty"`
	ResponseID  string  `json:"response_id,omitempty"`
	Usage       *Usage  `json:"usage,omitempty"`
	Error       *string `json:"error,omitempty"`
	Summary     string  `json:"summary,omitempty"`
	FirstKeptID string  `json:"first_kept_id,omitempty"`
	TargetID    *string `json:"target_id,omitempty"`
}

func BoolPtr(v bool) *bool        { return &v }
func (e Entry) IsEphemeral() bool { return e.Ephemeral != nil && *e.Ephemeral }

type ModelMessage struct {
	Role    string  `json:"role"`
	Content []Block `json:"content"`
}

type ModelRequest struct {
	System   string                    `json:"system"`
	Messages []ModelMessage            `json:"messages"`
	Tools    []profile.ToolDeclaration `json:"tools,omitempty"`
	Model    string                    `json:"model"`
	Options  profile.Options           `json:"options"`
}

type Log struct {
	mu           sync.RWMutex
	path         string
	lockFile     *os.File
	header       SessionHeader
	entries      []Entry
	byID         map[string]Entry
	activeLeafID string
}

// Close releases the OS-level exclusive session lock (if held).
func (l *Log) Close() error {
	l.mu.Lock()
	f := l.lockFile
	l.lockFile = nil
	l.mu.Unlock()
	return releaseSessionLock(f)
}

// OpenOrCreate acquires an exclusive OS-level session lock and loads or creates events.jsonl.
func OpenOrCreate(path, sessionID, profileFingerprint string) (*Log, error) {
	lockFile, err := acquireSessionLock(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		hdr := SessionHeader{
			Type: TypeSession, Version: 2, ID: sessionID, TS: NowTS(), ProfileFingerprint: profileFingerprint,
		}
		if err := appendLinesFsync(path, []any{hdr}); err != nil {
			_ = releaseSessionLock(lockFile)
			return nil, fmt.Errorf("write session header: %w", err)
		}
		return &Log{path: path, lockFile: lockFile, header: hdr, byID: make(map[string]Entry)}, nil
	}
	l, err := Open(path)
	if err != nil {
		_ = releaseSessionLock(lockFile)
		return nil, err
	}
	if l.header.ProfileFingerprint != profileFingerprint {
		_ = releaseSessionLock(lockFile)
		return nil, fmt.Errorf("profile fingerprint mismatch: session has %s, loaded profile has %s",
			l.header.ProfileFingerprint, profileFingerprint)
	}
	l.lockFile = lockFile
	return l, nil
}

// Open loads an existing events.jsonl tear-safely (tolerating an incomplete final line).
func Open(path string) (*Log, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	var rawLines []string
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" {
			rawLines = append(rawLines, line)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan %s: %w", path, err)
	}
	if len(rawLines) == 0 {
		return nil, fmt.Errorf("empty trace file %s", path)
	}

	var hdr SessionHeader
	if err := json.Unmarshal([]byte(rawLines[0]), &hdr); err != nil || hdr.Type != TypeSession {
		return nil, fmt.Errorf("invalid session header in %s", path)
	}
	l := &Log{path: path, header: hdr, byID: make(map[string]Entry)}
	for i := 1; i < len(rawLines); i++ {
		var e Entry
		if err := json.Unmarshal([]byte(rawLines[i]), &e); err != nil {
			if i == len(rawLines)-1 {
				break // tear-safe: discard incomplete trailing line
			}
			return nil, fmt.Errorf("corrupted JSON at line %d of %s: %w", i+1, path, err)
		}
		l.indexEntryLocked(e)
	}
	return l, nil
}

func (l *Log) indexEntryLocked(e Entry) {
	l.entries = append(l.entries, e)
	l.byID[e.ID] = e
	if e.Type == TypeLeaf {
		if e.TargetID != nil {
			l.activeLeafID = *e.TargetID
		} else {
			l.activeLeafID = ""
		}
		return
	}
	l.activeLeafID = e.ID
}

func (l *Log) Header() SessionHeader { l.mu.RLock(); defer l.mu.RUnlock(); return l.header }
func (l *Log) ActiveLeafID() string  { l.mu.RLock(); defer l.mu.RUnlock(); return l.activeLeafID }
func (l *Log) Entries() []Entry {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]Entry, len(l.entries))
	copy(out, l.entries)
	return out
}

// Append commits one or more entries atomically to events.jsonl with a single fsync.
func (l *Log) Append(entries ...Entry) ([]Entry, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	committed := make([]Entry, 0, len(entries))
	raw := make([]any, 0, len(entries))
	curLeaf := l.activeLeafID

	for _, e := range entries {
		if e.Type == TypeLeaf && e.TargetID != nil && *e.TargetID != "" {
			if _, ok := l.byID[*e.TargetID]; !ok {
				return nil, fmt.Errorf("checkout target %q not found", *e.TargetID)
			}
		}
		if e.ID == "" {
			e.ID = NewID()
		}
		if e.TS == "" {
			e.TS = NowTS()
		}
		if e.Type == TypeObservation && e.Ephemeral == nil {
			e.Ephemeral = BoolPtr(false)
		}
		if curLeaf != "" {
			p := curLeaf
			e.ParentID = &p
		} else {
			e.ParentID = nil
		}
		committed = append(committed, e)
		raw = append(raw, e)
		if e.Type == TypeLeaf {
			if e.TargetID != nil {
				curLeaf = *e.TargetID
			} else {
				curLeaf = ""
			}
		} else {
			curLeaf = e.ID
		}
	}
	if err := appendLinesFsync(l.path, raw); err != nil {
		return nil, err
	}
	for _, e := range committed {
		l.indexEntryLocked(e)
	}
	return committed, nil
}

func (l *Log) ActivePath() []Entry {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.pathToRootLocked(l.activeLeafID)
}

func (l *Log) PathToRoot(targetID string) []Entry {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.pathToRootLocked(targetID)
}

func (l *Log) pathToRootLocked(targetID string) []Entry {
	if targetID == "" {
		return nil
	}
	var rev []Entry
	seen := make(map[string]bool)
	for cur := targetID; cur != "" && !seen[cur]; {
		e, ok := l.byID[cur]
		if !ok {
			break
		}
		seen[cur] = true
		rev = append(rev, e)
		if e.ParentID == nil {
			break
		}
		cur = *e.ParentID
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

// Project is a pure deterministic function mapping (EffectiveProfile, ActivePath) -> ModelRequest.
func Project(prof *profile.EffectiveProfile, activePath []Entry) ModelRequest {
	var messages []ModelMessage
	startIdx, lastCompactIdx := 0, -1
	for i, e := range activePath {
		if e.Type == TypeCompaction {
			lastCompactIdx = i
		}
	}
	if lastCompactIdx >= 0 {
		comp := activePath[lastCompactIdx]
		if strings.TrimSpace(comp.Summary) != "" {
			messages = appendMessage(messages, "user", []Block{{
				Type: BlockText,
				Text: "<compaction_summary>\n" + comp.Summary + "\n</compaction_summary>",
			}})
		}
		startIdx = lastCompactIdx + 1
		if comp.FirstKeptID != "" {
			for i, e := range activePath {
				if e.ID == comp.FirstKeptID {
					startIdx = i
					break
				}
			}
		}
	}

	window := activePath[startIdx:]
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
			blocks := projectObservationBlocks(e)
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
				messages = appendMessage(messages, "assistant", e.Content)
				for _, b := range e.Content {
					if b.Type == BlockToolUse {
						if lastActionToolUseIDs == nil {
							lastActionToolUseIDs = make(map[string]bool)
						}
						lastActionToolUseIDs[b.ID] = true
					}
				}
				if len(lastActionToolUseIDs) > 0 {
					missing, hasNextTool := missingToolResults(e.Content, window[i+1:])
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

func projectObservationBlocks(e Entry) []Block {
	if e.Source == SourceUser || e.Source == SourceTool {
		return e.Content
	}
	var textParts []string
	var other []Block
	for _, b := range e.Content {
		if b.Type == BlockText {
			textParts = append(textParts, b.Text)
		} else {
			other = append(other, b)
		}
	}
	framed := fmt.Sprintf("<event source=%q ts=%q>\n%s\n</event>", e.Source, e.TS, strings.Join(textParts, "\n"))
	return append([]Block{{Type: BlockText, Text: framed}}, other...)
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

type ForkResult struct {
	SessionID                string `json:"session_id"`
	SessionDir               string `json:"session_dir"`
	ProfileFingerprint       string `json:"profile_fingerprint"`
	ParentSession            string `json:"parent_session"`
	ParentProfileFingerprint string `json:"parent_profile_fingerprint"`
	ForkedFrom               string `json:"forked_from"`
	ForkBoundary             string `json:"fork_boundary"`
}

// Fork creates a new immutable session by copying PathToRoot(targetID) from srcEventsPath
// into dstSessionDir bound to newProfileDir.
func Fork(srcEventsPath, dstSessionDir, targetID, newProfileDir string, stripThinkingSignatures bool) (ForkResult, error) {
	srcLog, err := Open(srcEventsPath)
	if err != nil {
		return ForkResult{}, fmt.Errorf("open source trace: %w", err)
	}
	newProf, err := profile.Load(newProfileDir)
	if err != nil {
		return ForkResult{}, fmt.Errorf("load target profile: %w", err)
	}
	if strings.TrimSpace(targetID) == "" {
		targetID = srcLog.ActiveLeafID()
	}
	path := srcLog.PathToRoot(targetID)
	if targetID != "" && len(path) == 0 {
		return ForkResult{}, fmt.Errorf("entry %q not found in source trace", targetID)
	}
	dstEventsPath := filepath.Join(dstSessionDir, "events.jsonl")
	if _, err := os.Stat(dstEventsPath); err == nil {
		return ForkResult{}, fmt.Errorf("destination session %s already exists", dstSessionDir)
	}

	idMap := make(map[string]string, len(path))
	copied := make([]Entry, 0, len(path))
	var prevNewID *string
	for _, e := range path {
		if e.Type == TypeLeaf {
			continue
		}
		ne := e
		ne.ID, ne.ParentID = NewID(), prevNewID
		idMap[e.ID] = ne.ID
		if mapped, ok := idMap[ne.FirstKeptID]; ok && ne.FirstKeptID != "" {
			ne.FirstKeptID = mapped
		}
		if stripThinkingSignatures && ne.Type == TypeAction {
			cleaned := make([]Block, len(ne.Content))
			for i, b := range ne.Content {
				if b.Type == BlockThinking {
					b.Signature = ""
				}
				cleaned[i] = b
			}
			ne.Content = cleaned
		}
		copied = append(copied, ne)
		idCopy := ne.ID
		prevNewID = &idCopy
	}

	parentID := srcLog.Header().ID
	parentFP := srcLog.Header().ProfileFingerprint
	var forkedFromPtr, boundaryPtr *string
	if targetID != "" {
		f := targetID
		forkedFromPtr = &f
	}
	if prevNewID != nil {
		b := *prevNewID
		boundaryPtr = &b
	}

	newSessionID := filepath.Base(dstSessionDir)
	hdr := SessionHeader{
		Type: TypeSession, Version: 2, ID: newSessionID, TS: NowTS(),
		ProfileFingerprint: newProf.Fingerprint, ParentSession: &parentID,
		ParentProfileFingerprint: &parentFP,
		ForkedFrom:               forkedFromPtr, ForkBoundary: boundaryPtr,
	}
	records := make([]any, 0, 1+len(copied))
	records = append(records, hdr)
	for _, e := range copied {
		records = append(records, e)
	}
	if err := appendLinesFsync(dstEventsPath, records); err != nil {
		return ForkResult{}, fmt.Errorf("write forked trace: %w", err)
	}
	res := ForkResult{
		SessionID: newSessionID, SessionDir: dstSessionDir,
		ProfileFingerprint: newProf.Fingerprint, ParentSession: parentID,
		ParentProfileFingerprint: parentFP, ForkedFrom: targetID,
	}
	if boundaryPtr != nil {
		res.ForkBoundary = *boundaryPtr
	}
	return res, nil
}

func appendLinesFsync(path string, records []any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer f.Close()
	for _, rec := range records {
		b, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		if _, err := f.Write(append(b, '\n')); err != nil {
			return err
		}
	}
	return f.Sync()
}

func NewID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func NowTS() string { return time.Now().UTC().Format(time.RFC3339Nano) }
