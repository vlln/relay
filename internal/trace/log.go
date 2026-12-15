// Package trace implements the AHS v4-aligned multi-branch session directory store
// (manifest.json + records/<branch>.jsonl + blobs/sha256-<hex>), content-addressed
// blob externalization, lossless context projection, and static cross-profile forking.
package trace

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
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

	BlockText       = "text"
	BlockThinking   = "thinking"
	BlockToolUse    = "tool_use"
	BlockToolResult = "tool_result"
	BlockMedia      = "media"

	SourceUser = "user"
	SourceTool = "tool"

	DefaultBlobThreshold = 64 * 1024 // 64 KiB (matches AHS v4 default)
	BlobPreviewChars     = 256       // 256 runes (matches AHS v4 default)
)

// BlobRef references an immutable, content-addressed raw payload in blobs/sha256-<sha256>.
// Field names match AHS v4 BlobRefSchema 1-to-1.
type BlobRef struct {
	Type       string `json:"type"`
	SHA256     string `json:"sha256"`
	MediaType  string `json:"mediaType"`
	ByteLength int    `json:"byteLength"`
	Preview    string `json:"preview,omitempty"`
}

type Block struct {
	Type       string         `json:"type"`
	Text       string         `json:"text,omitempty"`
	Signature  string         `json:"signature,omitempty"`
	ID         string         `json:"id,omitempty"`
	Name       string         `json:"name,omitempty"`
	Input      map[string]any `json:"input,omitempty"`
	ToolUseID  string         `json:"tool_use_id,omitempty"`
	Content    string         `json:"content,omitempty"`
	IsError    bool           `json:"is_error,omitempty"`
	MediaType  string         `json:"media_type,omitempty"`
	Data       string         `json:"data,omitempty"`
	Label      string         `json:"label,omitempty"`
	BlobRef    *BlobRef       `json:"blob_ref,omitempty"`
	SessionIDs []string       `json:"session_ids,omitempty"`
}

type Usage struct {
	Input       int `json:"input,omitempty"`
	Output      int `json:"output,omitempty"`
	CacheRead   int `json:"cache_read,omitempty"`
	CacheWrite  int `json:"cache_write,omitempty"`
	TotalTokens int `json:"total_tokens,omitempty"`
}

type BranchMeta struct {
	ParentBranch   *string `json:"parentBranch"`
	ParentRecordID *string `json:"parentRecordId"`
	CreatedAt      string  `json:"createdAt,omitempty"`
}

type HeadPointer struct {
	Branch   string  `json:"branch"`
	RecordID *string `json:"recordId,omitempty"` // nil means tail of Branch
}

type LineageMeta struct {
	Type       string  `json:"type"` // "forked_from"
	SessionID  string  `json:"sessionId"`
	AtRecordID *string `json:"atRecordId,omitempty"`
}

type InvocationMeta struct {
	SessionID  string  `json:"sessionId"`
	AtRecordID *string `json:"atRecordId,omitempty"`
}

// SessionHeader is persisted in <session-dir>/manifest.json.
type SessionHeader struct {
	Type                     string                `json:"type"`
	Version                  int                   `json:"version"`
	ID                       string                `json:"id"`
	TS                       string                `json:"ts"`
	ProfileFingerprint       string                `json:"profile_fingerprint"`
	Branches                 map[string]BranchMeta `json:"branches"`
	HEAD                     HeadPointer           `json:"HEAD"`
	Lineage                  *LineageMeta          `json:"lineage,omitempty"`
	Invocation               *InvocationMeta       `json:"invocation,omitempty"`
	ParentSession            *string               `json:"parent_session,omitempty"`
	ParentProfileFingerprint *string               `json:"parent_profile_fingerprint,omitempty"`
	ForkedFrom               *string               `json:"forked_from,omitempty"`
	ForkBoundary             *string               `json:"fork_boundary,omitempty"`
}

type Entry struct {
	Type        string  `json:"type"`
	ID          string  `json:"id"`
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

var encodeBufPool = sync.Pool{
	New: func() any { return bytes.NewBuffer(make([]byte, 0, 4096)) },
}

type Log struct {
	mu                 sync.RWMutex
	dir                string
	lockFile           *os.File
	activeFile         *os.File
	activeFileBranch   string
	blobThreshold      int
	blobCache          *blobCache
	header             SessionHeader
	branches           map[string][]Entry // branchName -> linear entries loaded on demand or active chain
	branchLoaded       map[string]bool
	branchCompactions  map[string][]int
	branchPrefixOffset map[string]int64
	byID               map[string]entryLoc
	activeLeafID       string
}

type entryLoc struct {
	branch string
	idx    int
}

func sessionDirFromPath(p string) string {
	base := filepath.Base(p)
	if base == "events.jsonl" || base == "manifest.json" {
		return filepath.Dir(p)
	}
	return p
}

// SetBlobThreshold overrides the externalization threshold in bytes (defaults to 64 KiB).
func (l *Log) SetBlobThreshold(n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n > 0 {
		l.blobThreshold = n
	}
}

// Dir returns the session directory path.
func (l *Log) Dir() string { return l.dir }

// Close releases the active branch file descriptor and OS-level exclusive session lock.
func (l *Log) Close() error {
	l.mu.Lock()
	f := l.lockFile
	l.lockFile = nil
	af := l.activeFile
	l.activeFile = nil
	l.activeFileBranch = ""
	l.mu.Unlock()
	if af != nil {
		_ = af.Close()
	}
	return releaseSessionLock(f)
}

// OpenOrCreate acquires an exclusive OS-level session lock and loads or initializes a
// multi-branch session directory (manifest.json + records/main.jsonl + blobs/).
func OpenOrCreate(path, sessionID, profileFingerprint string) (*Log, error) {
	dir := sessionDirFromPath(path)
	lockFile, err := acquireSessionLock(dir)
	if err != nil {
		return nil, err
	}
	manifestPath := filepath.Join(dir, "manifest.json")
	if _, err := os.Stat(manifestPath); os.IsNotExist(err) {
		now := NowTS()
		hdr := SessionHeader{
			Type:               TypeSession,
			Version:            3,
			ID:                 sessionID,
			TS:                 now,
			ProfileFingerprint: profileFingerprint,
			Branches: map[string]BranchMeta{
				"main": {ParentBranch: nil, ParentRecordID: nil, CreatedAt: now},
			},
			HEAD: HeadPointer{Branch: "main"},
		}
		if err := os.MkdirAll(filepath.Join(dir, "records"), 0o755); err != nil {
			_ = releaseSessionLock(lockFile)
			return nil, fmt.Errorf("create records dir: %w", err)
		}
		if err := writeManifestAtomic(manifestPath, hdr); err != nil {
			_ = releaseSessionLock(lockFile)
			return nil, fmt.Errorf("write manifest.json: %w", err)
		}
		return &Log{
			dir:                dir,
			lockFile:           lockFile,
			blobThreshold:      DefaultBlobThreshold,
			blobCache:          newBlobCache(defaultBlobCacheBytes),
			header:             hdr,
			branches:           map[string][]Entry{"main": nil},
			branchLoaded:       map[string]bool{"main": true},
			branchCompactions:  make(map[string][]int),
			branchPrefixOffset: make(map[string]int64),
			byID:               make(map[string]entryLoc),
		}, nil
	}
	l, err := Open(dir)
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

// Open loads an existing session directory tear-safely.
// On cold start it loads ONLY the active branch ancestry chain (skipping dead rewind branches
// and never reading blobs/ from disk).
func Open(path string) (*Log, error) {
	dir := sessionDirFromPath(path)
	manifestBytes, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	var hdr SessionHeader
	if err := json.Unmarshal(manifestBytes, &hdr); err != nil || hdr.Type != TypeSession {
		return nil, fmt.Errorf("invalid session manifest in %s", dir)
	}
	if len(hdr.Branches) == 0 {
		hdr.Branches = map[string]BranchMeta{"main": {ParentBranch: nil, ParentRecordID: nil, CreatedAt: hdr.TS}}
	}
	if hdr.HEAD.Branch == "" {
		hdr.HEAD.Branch = "main"
	}
	if _, ok := hdr.Branches[hdr.HEAD.Branch]; !ok {
		return nil, fmt.Errorf("HEAD branch %q not found in manifest %s", hdr.HEAD.Branch, dir)
	}

	l := &Log{
		dir:                dir,
		blobThreshold:      DefaultBlobThreshold,
		blobCache:          newBlobCache(defaultBlobCacheBytes),
		header:             hdr,
		branches:           make(map[string][]Entry),
		branchLoaded:       make(map[string]bool),
		branchCompactions:  make(map[string][]int),
		branchPrefixOffset: make(map[string]int64),
		byID:               make(map[string]entryLoc),
	}

	// Load only the active branch ancestry chain on Open() so dead branches are never scanned.
	chain, err := l.branchChainLocked(hdr.HEAD.Branch)
	if err != nil {
		return nil, err
	}
	for _, br := range chain {
		if br == hdr.HEAD.Branch && hdr.HEAD.RecordID == nil {
			if loaded, err := l.tryLoadBranchCompactedTailLocked(br); err != nil {
				return nil, err
			} else if loaded {
				continue
			}
		}
		if err := l.loadBranchLocked(br); err != nil {
			return nil, err
		}
	}
	l.activeLeafID = l.resolveHeadLeafLocked()
	return l, nil
}

func parseBranchLines(p string, data []byte, allowTrailingTear bool) ([]Entry, []int, error) {
	approxLines := bytes.Count(data, []byte{'\n'}) + 1
	entries := make([]Entry, 0, approxLines)
	var compactions []int
	lineNum := 0
	rest := data
	for len(rest) > 0 {
		var line []byte
		if nl := bytes.IndexByte(rest, '\n'); nl >= 0 {
			line = rest[:nl]
			rest = rest[nl+1:]
		} else {
			line = rest
			rest = nil
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		lineNum++
		var e Entry
		if err := json.Unmarshal(line, &e); err != nil {
			if allowTrailingTear && len(bytes.TrimSpace(rest)) == 0 {
				break // tear-safe: discard incomplete trailing line
			}
			return nil, nil, fmt.Errorf("corrupted JSON at line %d of %s: %w", lineNum, p, err)
		}
		if e.Type == TypeCompaction {
			compactions = append(compactions, len(entries))
		}
		entries = append(entries, e)
	}
	return entries, compactions, nil
}

func (l *Log) loadBranchLocked(branch string) error {
	if l.branchLoaded[branch] {
		return l.loadBranchPrefixLocked(branch)
	}
	p := l.branchPath(branch)
	data, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		l.branches[branch] = nil
		l.branchLoaded[branch] = true
		return nil
	}
	if err != nil {
		return err
	}
	entries, compactions, err := parseBranchLines(p, data, true)
	if err != nil {
		return err
	}
	for i, e := range entries {
		l.byID[e.ID] = entryLoc{branch: branch, idx: i}
	}
	l.branchCompactions[branch] = compactions
	l.branches[branch] = entries
	l.branchLoaded[branch] = true
	return nil
}

func (l *Log) tryLoadBranchCompactedTailLocked(branch string) (bool, error) {
	p := l.branchPath(branch)
	f, err := os.Open(p)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() <= 64*1024 {
		return false, nil
	}
	const chunkSize = 64 * 1024
	const maxScanBytes = 4 * 1024 * 1024
	size := st.Size()
	end := size
	var carry []byte
	var needID string
	var foundCompaction, foundCut, seenNonEmpty bool
	var cutOff int64
	for end > 0 && size-end < maxScanBytes {
		start := end - chunkSize
		if start < 0 {
			start = 0
		}
		work := make([]byte, int(end-start)+len(carry))
		if _, err := io.ReadFull(io.NewSectionReader(f, start, end-start), work[:int(end-start)]); err != nil {
			return false, nil
		}
		copy(work[int(end-start):], carry)
		pos := len(work)
		for pos > 0 {
			nl := bytes.LastIndexByte(work[:pos], '\n')
			var line []byte
			var lineOffset int64
			if nl >= 0 {
				line = work[nl+1 : pos]
				lineOffset = start + int64(nl+1)
				pos = nl
			} else if start == 0 {
				line = work[:pos]
				lineOffset = 0
				pos = 0
			} else {
				carry = append(carry[:0], work[:pos]...)
				break
			}
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) == 0 {
				continue
			}
			var e Entry
			if err := json.Unmarshal(trimmed, &e); err != nil {
				if !seenNonEmpty {
					seenNonEmpty = true
					continue // tear-safe: ignore incomplete trailing line
				}
				return false, nil
			}
			seenNonEmpty = true
			if !foundCompaction {
				if e.Type == TypeCompaction {
					if e.FirstKeptID != "" {
						foundCompaction = true
						needID = e.FirstKeptID
					} else if strings.TrimSpace(e.Summary) != "" {
						cutOff = lineOffset
						foundCut = true
						break
					}
				}
			} else if e.ID == needID {
				cutOff = lineOffset
				foundCut = true
				break
			}
			if nl < 0 && start == 0 {
				carry = nil
			}
		}
		if foundCut {
			break
		}
		if pos == 0 && start > 0 {
			carry = nil
		}
		end = start
	}
	if !foundCut {
		return false, nil
	}
	tail := make([]byte, size-cutOff)
	if _, err := io.ReadFull(io.NewSectionReader(f, cutOff, size-cutOff), tail); err != nil {
		return false, nil
	}
	entries, compactions, err := parseBranchLines(p, tail, true)
	if err != nil || len(entries) == 0 {
		return false, nil
	}
	for i, e := range entries {
		l.byID[e.ID] = entryLoc{branch: branch, idx: i}
	}
	l.branchCompactions[branch] = compactions
	l.branches[branch] = entries
	l.branchLoaded[branch] = true
	if cutOff > 0 {
		l.branchPrefixOffset[branch] = cutOff
	}
	return true, nil
}

func (l *Log) loadBranchPrefixLocked(branch string) error {
	off := l.branchPrefixOffset[branch]
	if off <= 0 {
		return nil
	}
	p := l.branchPath(branch)
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	buf := make([]byte, off)
	if _, err := io.ReadFull(f, buf); err != nil {
		return err
	}
	prefix, prefixComps, err := parseBranchLines(p, buf, false)
	if err != nil {
		return err
	}
	shift := len(prefix)
	if shift > 0 {
		existing := l.branches[branch]
		for _, e := range existing {
			if loc, ok := l.byID[e.ID]; ok && loc.branch == branch {
				loc.idx += shift
				l.byID[e.ID] = loc
			}
		}
		existingComps := l.branchCompactions[branch]
		for i := range existingComps {
			existingComps[i] += shift
		}
		for i, e := range prefix {
			l.byID[e.ID] = entryLoc{branch: branch, idx: i}
		}
		l.branchCompactions[branch] = append(prefixComps, existingComps...)
		l.branches[branch] = append(prefix, existing...)
	}
	delete(l.branchPrefixOffset, branch)
	return nil
}

func (l *Log) ensureAllBranchesLoadedLocked() {
	for br := range l.header.Branches {
		if !l.branchLoaded[br] || l.branchPrefixOffset[br] > 0 {
			_ = l.loadBranchLocked(br)
		}
	}
}

func (l *Log) Append(entries ...Entry) ([]Entry, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	// Build active causal ID set ONLY when validating a compaction entry (keeps normal Append O(1)).
	var activeIDs map[string]bool
	for _, e := range entries {
		if e.Type == TypeCompaction {
			activePath := l.activePathLocked()
			activeIDs = make(map[string]bool, len(activePath)+len(entries))
			for _, ae := range activePath {
				activeIDs[ae.ID] = true
			}
			break
		}
	}

	committed := make([]Entry, 0, len(entries))

	for _, e := range entries {
		if e.ID == "" {
			e.ID = NewID()
		}
		if e.TS == "" {
			e.TS = NowTS()
		}
		if e.Type == TypeObservation && e.Ephemeral == nil {
			e.Ephemeral = BoolPtr(false)
		}
		if e.Type == TypeCompaction {
			if e.FirstKeptID != "" && !activeIDs[e.FirstKeptID] {
				l.ensureAllBranchesLoadedLocked()
				if _, existsElsewhere := l.byID[e.FirstKeptID]; existsElsewhere {
					return nil, fmt.Errorf("compaction first_kept_id %q belongs to a non-active branch", e.FirstKeptID)
				}
			}
		}
		// Externalize large blocks to CAS blobs BEFORE appending records (Invariant 1).
		if len(e.Content) > 0 {
			blocks := make([]Block, len(e.Content))
			copy(blocks, e.Content)
			for i := range blocks {
				if err := l.externalizeBlockLocked(&blocks[i]); err != nil {
					return nil, err
				}
			}
			e.Content = blocks
		}
		if activeIDs != nil {
			activeIDs[e.ID] = true
		}
		committed = append(committed, e)
	}

	// If HEAD points to an interior node or root checkout, mint a new branch BEFORE appending (Invariant 2).
	targetBranch := l.header.HEAD.Branch
	var mintedBranch string
	prevHead := l.header.HEAD
	if l.header.HEAD.RecordID != nil {
		parentRec := *l.header.HEAD.RecordID
		newBranch := l.nextBranchNameLocked()
		var meta BranchMeta
		if parentRec == "" {
			meta = BranchMeta{ParentBranch: nil, ParentRecordID: nil, CreatedAt: NowTS()}
		} else {
			pBranch := l.header.HEAD.Branch
			pRec := parentRec
			meta = BranchMeta{ParentBranch: &pBranch, ParentRecordID: &pRec, CreatedAt: NowTS()}
		}
		l.header.Branches[newBranch] = meta
		l.header.HEAD = HeadPointer{Branch: newBranch, RecordID: nil}
		if err := writeManifestAtomic(filepath.Join(l.dir, "manifest.json"), l.header); err != nil {
			delete(l.header.Branches, newBranch)
			l.header.HEAD = prevHead
			return nil, fmt.Errorf("register branch %s: %w", newBranch, err)
		}
		l.branches[newBranch] = nil
		l.branchLoaded[newBranch] = true
		targetBranch = newBranch
		mintedBranch = newBranch
	}

	if err := l.appendBranchEntriesLocked(targetBranch, committed); err != nil {
		if mintedBranch != "" {
			delete(l.header.Branches, mintedBranch)
			delete(l.branches, mintedBranch)
			delete(l.branchLoaded, mintedBranch)
			l.header.HEAD = prevHead
			_ = writeManifestAtomic(filepath.Join(l.dir, "manifest.json"), l.header)
		}
		return nil, err
	}
	for _, e := range committed {
		idx := len(l.branches[targetBranch])
		if e.Type == TypeCompaction {
			l.branchCompactions[targetBranch] = append(l.branchCompactions[targetBranch], idx)
		}
		l.branches[targetBranch] = append(l.branches[targetBranch], e)
		l.byID[e.ID] = entryLoc{branch: targetBranch, idx: idx}
		l.activeLeafID = e.ID
	}
	return committed, nil
}

func (l *Log) appendBranchEntriesLocked(branch string, entries []Entry) error {
	if l.activeFile == nil || l.activeFileBranch != branch {
		if l.activeFile != nil {
			_ = l.activeFile.Close()
			l.activeFile = nil
			l.activeFileBranch = ""
		}
		p := l.branchPath(branch)
		f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			if os.IsNotExist(err) {
				if mkErr := os.MkdirAll(filepath.Dir(p), 0o755); mkErr != nil {
					return mkErr
				}
				f, err = os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
			}
			if err != nil {
				return err
			}
		}
		l.activeFile = f
		l.activeFileBranch = branch
	}

	buf := encodeBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= 1024*1024 {
			encodeBufPool.Put(buf)
		}
	}()
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	for i := range entries {
		if err := enc.Encode(&entries[i]); err != nil {
			return err
		}
	}
	if _, err := l.activeFile.Write(buf.Bytes()); err != nil {
		return err
	}
	return syncData(l.activeFile)
}

func writeManifestAtomic(path string, hdr SessionHeader) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(hdr, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := path + ".tmp." + NewID()
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func appendLinesFsync(path string, records []any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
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
