// Package trace implements the AHS v4-aligned multi-branch session directory store
// (manifest.json + records/<branch>.jsonl + blobs/sha256-<hex>), content-addressed
// blob externalization, two-level lossless context projection, and static cross-profile forking.
package trace

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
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
	Type         string  `json:"type"`
	ID           string  `json:"id"`
	TS           string  `json:"ts"`
	Source       string  `json:"source,omitempty"`
	Ephemeral    *bool   `json:"ephemeral,omitempty"`
	Content      []Block `json:"content,omitempty"`
	StopReason   string  `json:"stop_reason,omitempty"`
	ResponseID   string  `json:"response_id,omitempty"`
	Usage        *Usage  `json:"usage,omitempty"`
	Error        *string `json:"error,omitempty"`
	Summary      string  `json:"summary,omitempty"`
	FirstKeptID  string  `json:"first_kept_id,omitempty"`
	FoldBeforeID string  `json:"fold_before_id,omitempty"`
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

const defaultBlobCacheBytes = 32 * 1024 * 1024 // 32 MiB bounded cache for immutable verified CAS blobs

type blobCache struct {
	mu       sync.RWMutex
	maxBytes int
	curBytes int
	items    map[string]string
	order    []string
}

func newBlobCache(maxBytes int) *blobCache {
	return &blobCache{maxBytes: maxBytes, items: make(map[string]string)}
}

func (c *blobCache) get(k string) (string, bool) {
	c.mu.RLock()
	v, ok := c.items[k]
	c.mu.RUnlock()
	return v, ok
}

func (c *blobCache) put(k string, v string) {
	if len(v) > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.items[k]; exists {
		return
	}
	for c.curBytes+len(v) > c.maxBytes && len(c.order) > 0 {
		evict := c.order[0]
		c.order = c.order[1:]
		if old, ok := c.items[evict]; ok {
			c.curBytes -= len(old)
			delete(c.items, evict)
		}
	}
	c.items[k] = v
	c.order = append(c.order, k)
	c.curBytes += len(v)
}

var encodeBufPool = sync.Pool{
	New: func() any { return bytes.NewBuffer(make([]byte, 0, 4096)) },
}

type Log struct {
	mu               sync.RWMutex
	dir              string
	lockFile         *os.File
	activeFile       *os.File
	activeFileBranch string
	blobThreshold    int
	blobCache        *blobCache
	header           SessionHeader
	branches           map[string][]Entry // branchName -> linear entries loaded on demand or active chain
	branchLoaded       map[string]bool
	branchCompactions  map[string][]int
	branchPrefixOffset map[string]int64
	byID             map[string]entryLoc
	activeLeafID     string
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
			dir:           dir,
			lockFile:      lockFile,
			blobThreshold: DefaultBlobThreshold,
			blobCache:     newBlobCache(defaultBlobCacheBytes),
			header:        hdr,
			branches:           map[string][]Entry{"main": nil},
			branchLoaded:       map[string]bool{"main": true},
			branchCompactions:  make(map[string][]int),
			branchPrefixOffset: make(map[string]int64),
			byID:          make(map[string]entryLoc),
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
		dir:           dir,
		blobThreshold: DefaultBlobThreshold,
		blobCache:     newBlobCache(defaultBlobCacheBytes),
		header:        hdr,
		branches:           make(map[string][]Entry),
		branchLoaded:       make(map[string]bool),
		branchCompactions:  make(map[string][]int),
		branchPrefixOffset: make(map[string]int64),
		byID:          make(map[string]entryLoc),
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

func (l *Log) branchChainLocked(branch string) ([]string, error) {
	var rev []string
	seen := make(map[string]bool)
	for cur := branch; cur != ""; {
		if seen[cur] {
			return nil, fmt.Errorf("cycle in branch topology at %q", cur)
		}
		meta, ok := l.header.Branches[cur]
		if !ok {
			return nil, fmt.Errorf("unknown branch %q", cur)
		}
		seen[cur] = true
		rev = append(rev, cur)
		if meta.ParentBranch == nil {
			break
		}
		cur = *meta.ParentBranch
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev, nil
}

func (l *Log) branchPath(branch string) string {
	return filepath.Join(l.dir, "records", branch+".jsonl")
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
					if e.FoldBeforeID != "" {
						return false, nil
					}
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

func (l *Log) resolveHeadLeafLocked() string {
	if l.header.HEAD.RecordID != nil {
		return *l.header.HEAD.RecordID
	}
	// Walk from HEAD.Branch upward to find the most recent non-empty branch tail (or parentRecordId).
	for cur := l.header.HEAD.Branch; cur != ""; {
		if ents := l.branches[cur]; len(ents) > 0 {
			return ents[len(ents)-1].ID
		}
		meta := l.header.Branches[cur]
		if meta.ParentRecordID != nil && *meta.ParentRecordID != "" {
			return *meta.ParentRecordID
		}
		if meta.ParentBranch == nil {
			break
		}
		cur = *meta.ParentBranch
	}
	return ""
}

func (l *Log) Header() SessionHeader {
	l.mu.RLock()
	defer l.mu.RUnlock()
	cp := l.header
	cp.Branches = make(map[string]BranchMeta, len(l.header.Branches))
	for k, v := range l.header.Branches {
		cp.Branches[k] = v
	}
	return cp
}

func (l *Log) ActiveLeafID() string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.activeLeafID
}

// ActiveLeaf returns the current active leaf entry in O(1) without loading branch prefixes.
func (l *Log) ActiveLeaf() (Entry, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.activeLeafID == "" {
		return Entry{}, false
	}
	loc, ok := l.byID[l.activeLeafID]
	if !ok {
		return Entry{}, false
	}
	ents := l.branches[loc.branch]
	if loc.idx < 0 || loc.idx >= len(ents) {
		return Entry{}, false
	}
	return ents[loc.idx], true
}

func (l *Log) ActiveBranch() string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.header.HEAD.Branch
}

// Entries returns all entries across all branches (loading non-active branches on demand).
func (l *Log) Entries() []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureAllBranchesLoadedLocked()
	var out []Entry
	for _, ents := range l.branches {
		out = append(out, ents...)
	}
	return out
}

// Checkout moves HEAD to targetID (or root if targetID is nil or empty).
// Persists manifest.json atomically; if subsequent Append occurs on an interior node,
// a new branch records/b00N.jsonl is minted automatically.
func (l *Log) Checkout(targetID *string) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if targetID == nil || *targetID == "" {
		empty := ""
		l.header.HEAD = HeadPointer{Branch: "main", RecordID: &empty}
		if err := writeManifestAtomic(filepath.Join(l.dir, "manifest.json"), l.header); err != nil {
			return err
		}
		l.activeLeafID = ""
		return nil
	}

	tid := *targetID
	loc, ok := l.byID[tid]
	if !ok {
		l.ensureAllBranchesLoadedLocked()
		loc, ok = l.byID[tid]
		if !ok {
			return fmt.Errorf("checkout target %q not found", tid)
		}
	}
	// Ensure ancestry chain of target branch is loaded.
	if chain, err := l.branchChainLocked(loc.branch); err == nil {
		for _, br := range chain {
			_ = l.loadBranchLocked(br)
		}
	}
	ents := l.branches[loc.branch]
	if loc.idx == len(ents)-1 {
		l.header.HEAD = HeadPointer{Branch: loc.branch, RecordID: nil}
	} else {
		idCopy := tid
		l.header.HEAD = HeadPointer{Branch: loc.branch, RecordID: &idCopy}
	}
	if err := writeManifestAtomic(filepath.Join(l.dir, "manifest.json"), l.header); err != nil {
		return err
	}
	l.activeLeafID = tid
	return nil
}

// Append commits one or more entries atomically to the active branch JSONL.
// Invariants enforced:
// 1. Large payloads (> blobThreshold) are written to blobs/sha256-<hex> BEFORE appending records.
// 2. If HEAD points to an interior node (or root), a new branch is registered atomically in
//    manifest.json BEFORE writing records/<newBranch>.jsonl.
// 3. Compaction cuts (first_kept_id, fold_before_id) must exist on the active causal path.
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
			if e.FoldBeforeID != "" && !activeIDs[e.FoldBeforeID] {
				l.ensureAllBranchesLoadedLocked()
				if _, existsElsewhere := l.byID[e.FoldBeforeID]; existsElsewhere {
					return nil, fmt.Errorf("compaction fold_before_id %q belongs to a non-active branch", e.FoldBeforeID)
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
	return l.activeFile.Sync()
}

func (l *Log) nextBranchNameLocked() string {
	for i := 1; ; i++ {
		name := fmt.Sprintf("b%03d", i)
		if _, exists := l.header.Branches[name]; !exists {
			return name
		}
	}
}

func (l *Log) externalizeBlockLocked(b *Block) error {
	if b.BlobRef != nil {
		return nil
	}
	var raw []byte
	mediaType := "text/plain"
	switch b.Type {
	case BlockToolResult:
		if len(b.Content) <= l.blobThreshold {
			return nil
		}
		raw = []byte(b.Content)
	case BlockText:
		if len(b.Text) <= l.blobThreshold {
			return nil
		}
		raw = []byte(b.Text)
	case BlockMedia:
		if b.Data == "" {
			return fmt.Errorf("media block requires base64 data or blob_ref")
		}
		decoded, err := base64.StdEncoding.DecodeString(b.Data)
		if err != nil {
			decoded, err = base64.RawStdEncoding.DecodeString(b.Data)
			if err != nil {
				return fmt.Errorf("decode media base64: %w", err)
			}
		}
		raw = decoded
		if mt := strings.TrimSpace(b.MediaType); mt != "" {
			mediaType = mt
		} else {
			mediaType = "application/octet-stream"
		}
	default:
		return nil
	}
	ref, err := writeBlobAtomic(l.dir, raw, mediaType)
	if err != nil {
		return err
	}
	b.BlobRef = &ref
	switch b.Type {
	case BlockToolResult:
		b.Content = ""
	case BlockText:
		b.Text = ""
	case BlockMedia:
		b.Data = ""
		b.MediaType = ""
	}
	return nil
}

func isValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// ReadBlob retrieves and verifies the raw bytes of a content-addressed blob from blobs/sha256-<sha256>.
func (l *Log) ReadBlob(sha256Hex string) ([]byte, error) {
	if !isValidSHA256Hex(sha256Hex) {
		return nil, fmt.Errorf("invalid blob sha256 %q", sha256Hex)
	}
	data, err := os.ReadFile(filepath.Join(l.dir, "blobs", "sha256-"+sha256Hex))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != sha256Hex {
		return nil, fmt.Errorf("corrupt blob %s: sha256 mismatch (got %s)", sha256Hex, got)
	}
	return data, nil
}

// ReadBlobStringCached returns immutable CAS blob text from an in-memory bounded cache
// (zero-copy on cache hit), verifying SHA-256 via ReadBlob on the first disk miss.
func (l *Log) ReadBlobStringCached(sha256Hex string) (string, error) {
	if l.blobCache != nil {
		if s, ok := l.blobCache.get(sha256Hex); ok {
			return s, nil
		}
	}
	data, err := l.ReadBlob(sha256Hex)
	if err != nil {
		return "", err
	}
	s := string(data)
	if l.blobCache != nil {
		l.blobCache.put(sha256Hex, s)
	}
	return s, nil
}

// Project projects the active causal path using the bounded immutable CAS blob string cache.
func (l *Log) Project(prof *profile.EffectiveProfile) ModelRequest {
	window, summary, localFoldIdx := l.activeProjectWindow()
	return projectWindowWithBlobStrings(prof, window, summary, localFoldIdx, l.ReadBlobStringCached)
}

func (l *Log) activeProjectWindow() ([]Entry, string, int) {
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
	if l.activeLeafID == "" {
		return nil, "", -1
	}
	loc, ok := l.byID[l.activeLeafID]
	if !ok {
		return nil, "", -1
	}
	type seg struct {
		branch  string
		entries []Entry
		base    int
	}
	var rev []seg
	curBranch := loc.branch
	curLimitID := l.activeLeafID
	seen := make(map[string]bool)
	for curBranch != "" && !seen[curBranch] {
		seen[curBranch] = true
		ents := l.branches[curBranch]
		end := len(ents)
		if curLimitID != "" {
			if lloc, ok := l.byID[curLimitID]; ok && lloc.branch == curBranch && lloc.idx < len(ents) && ents[lloc.idx].ID == curLimitID {
				end = lloc.idx + 1
			} else {
				found := false
				for i, e := range ents {
					if e.ID == curLimitID {
						end = i + 1
						found = true
						break
					}
				}
				if !found {
					end = 0
				}
			}
		}
		if end > 0 {
			rev = append(rev, seg{branch: curBranch, entries: ents[:end]})
		}
		meta := l.header.Branches[curBranch]
		if meta.ParentBranch == nil {
			break
		}
		curBranch = *meta.ParentBranch
		if meta.ParentRecordID != nil {
			curLimitID = *meta.ParentRecordID
		} else {
			curLimitID = ""
		}
	}
	if len(rev) == 0 {
		return nil, "", -1
	}
	segs := make([]seg, len(rev))
	segByBranch := make(map[string]seg, len(rev))
	total := 0
	for i := 0; i < len(rev); i++ {
		sg := rev[len(rev)-1-i]
		sg.base = total
		total += len(sg.entries)
		segs[i] = sg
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
	maxFoldIdx := -1
	var lastCutEntry Entry
	for _, sg := range segs {
		for _, idx := range l.branchCompactions[sg.branch] {
			if idx >= len(sg.entries) {
				break
			}
			e := sg.entries[idx]
			gIdx := sg.base + idx
			if e.FoldBeforeID != "" {
				if fIdx, ok := resolveGlobal(e.FoldBeforeID); ok && fIdx > maxFoldIdx {
					maxFoldIdx = fIdx
				}
			}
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
		return nil, summary, -1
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
	localFoldIdx := -1
	if maxFoldIdx >= 0 {
		localFoldIdx = maxFoldIdx - startIdx
	}
	return window, summary, localFoldIdx
}

func (l *Log) ActivePath() []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.branchPrefixOffset) > 0 {
		l.ensureAllBranchesLoadedLocked()
	}
	return l.activePathLocked()
}

func (l *Log) activePathLocked() []Entry {
	if l.activeLeafID == "" {
		return nil
	}
	if len(l.branchPrefixOffset) > 0 {
		l.ensureAllBranchesLoadedLocked()
	}
	return l.pathToRootLocked(l.activeLeafID)
}

func (l *Log) PathToRoot(targetID string) []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	if targetID == "" {
		return nil
	}
	loc, ok := l.byID[targetID]
	if !ok {
		l.ensureAllBranchesLoadedLocked()
		loc, ok = l.byID[targetID]
		if !ok {
			return nil
		}
	}
	if chain, err := l.branchChainLocked(loc.branch); err == nil {
		for _, br := range chain {
			_ = l.loadBranchLocked(br)
		}
	}
	return l.pathToRootLocked(targetID)
}

// pathToRootLocked is strictly read-only (safe under RLock). Callers must ensure the
// target branch's ancestry chain is loaded (guaranteed for activeLeafID by Open/Checkout/Append).
func (l *Log) pathToRootLocked(targetID string) []Entry {
	if targetID == "" {
		return nil
	}
	loc, ok := l.byID[targetID]
	if !ok {
		return nil
	}
	// Walk branch ancestry from loc.branch upward, slicing each branch at its anchor point.
	type seg struct {
		entries []Entry
	}
	var segs []seg
	curBranch := loc.branch
	curLimitID := targetID
	seen := make(map[string]bool)
	for curBranch != "" && !seen[curBranch] {
		seen[curBranch] = true
		ents := l.branches[curBranch]
		end := len(ents)
		if curLimitID != "" {
			if lloc, ok := l.byID[curLimitID]; ok && lloc.branch == curBranch && lloc.idx < len(ents) && ents[lloc.idx].ID == curLimitID {
				end = lloc.idx + 1
			} else {
				found := false
				for i, e := range ents {
					if e.ID == curLimitID {
						end = i + 1
						found = true
						break
					}
				}
				if !found {
					end = 0
				}
			}
		}
		if end > 0 {
			segs = append(segs, seg{entries: ents[:end]})
		}
		meta := l.header.Branches[curBranch]
		if meta.ParentBranch == nil {
			break
		}
		curBranch = *meta.ParentBranch
		if meta.ParentRecordID != nil {
			curLimitID = *meta.ParentRecordID
		} else {
			curLimitID = ""
		}
	}
	var total int
	for _, s := range segs {
		total += len(s.entries)
	}
	out := make([]Entry, 0, total)
	for i := len(segs) - 1; i >= 0; i-- {
		out = append(out, segs[i].entries...)
	}
	return out
}

// Project is a pure deterministic function mapping (EffectiveProfile, ActivePath) -> ModelRequest.
// For sessions with externalized CAS blobs, prefer ProjectWithBlobs(prof, path, log.ReadBlob).
func Project(prof *profile.EffectiveProfile, activePath []Entry) ModelRequest {
	return ProjectWithBlobs(prof, activePath, nil)
}

// ProjectWithBlobs projects (EffectiveProfile, ActivePath) -> ModelRequest with two-level
// lossless compression:
// - Level 1 (fold_before_id): BlobRefs strictly before fold_before_id are projected as compact
//   previews without reading blobs/ from disk (preserving full tool_use/tool_result causality).
// - Level 2 (first_kept_id + summary): entries strictly before first_kept_id are replaced by
//   <compaction_summary>.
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
	maxFoldIdx := -1
	var idIndex map[string]int
	for i, e := range activePath {
		if e.Type == TypeCompaction {
			if idIndex == nil && (e.FoldBeforeID != "" || e.FirstKeptID != "") {
				idIndex = make(map[string]int, len(activePath))
				for j, ae := range activePath {
					idIndex[ae.ID] = j
				}
			}
			if e.FoldBeforeID != "" {
				if fIdx, ok := idIndex[e.FoldBeforeID]; ok && fIdx > maxFoldIdx {
					maxFoldIdx = fIdx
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
	localFoldIdx := -1
	if maxFoldIdx >= 0 {
		localFoldIdx = maxFoldIdx - startIdx
	}
	return projectWindowWithBlobStrings(prof, activePath[startIdx:], summary, localFoldIdx, readBlob)
}

func projectWindowWithBlobStrings(prof *profile.EffectiveProfile, window []Entry, summary string, localFoldIdx int, readBlob func(sha256 string) (string, error)) ModelRequest {
	messages := make([]ModelMessage, 0, len(window)+1)
	if strings.TrimSpace(summary) != "" {
		messages = appendMessage(messages, "user", []Block{{
			Type: BlockText,
			Text: "<compaction_summary>\n" + summary + "\n</compaction_summary>",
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
		folded := localFoldIdx >= 0 && i < localFoldIdx
		switch e.Type {
		case TypeObservation:
			if e.IsEphemeral() && i < lastActionIdx {
				continue
			}
			blocks := projectObservationBlocks(e.Source, e.TS, hydrateBlocks(e.Content, folded, prof, readBlob))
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
				hydrated := hydrateBlocks(e.Content, folded, prof, readBlob)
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

func formatFoldedBlobRef(ref *BlobRef) string {
	var sb strings.Builder
	sb.Grow(len(ref.SHA256) + len(ref.Preview) + 40)
	sb.WriteString("[blob_ref sha256=")
	sb.WriteString(ref.SHA256)
	sb.WriteString(" bytes=")
	sb.WriteString(strconv.Itoa(ref.ByteLength))
	sb.WriteString(" folded]\n")
	sb.WriteString(ref.Preview)
	return sb.String()
}

func formatMediaDegraded(b Block, reason string) string {
	var sb strings.Builder
	sb.WriteString("[media sha256=")
	sb.WriteString(b.BlobRef.SHA256)
	sb.WriteString(" mediaType=")
	sb.WriteString(b.BlobRef.MediaType)
	sb.WriteString(" bytes=")
	sb.WriteString(strconv.Itoa(b.BlobRef.ByteLength))
	if b.Label != "" {
		sb.WriteString(" label=")
		sb.WriteString(b.Label)
	}
	sb.WriteString(" (")
	sb.WriteString(reason)
	sb.WriteString(")]")
	return sb.String()
}

func hydrateBlocks(in []Block, folded bool, prof *profile.EffectiveProfile, readBlob func(sha256 string) (string, error)) []Block {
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
	out := make([]Block, len(in))
	for i, b := range in {
		if b.BlobRef != nil {
			if b.Type == BlockMedia {
				reason := ""
				if folded {
					reason = "folded"
				} else if prof == nil || !prof.Manifest.Provider.SupportsMedia(b.BlobRef.MediaType) {
					reason = "unsupported by current profile"
				} else if maxB := prof.Manifest.Provider.MaxMediaBytes; maxB > 0 && b.BlobRef.ByteLength > maxB {
					reason = "exceeds max_media_bytes"
				}
				var rawStr string
				if reason == "" && readBlob != nil {
					if s, err := readBlob(b.BlobRef.SHA256); err == nil {
						rawStr = s
					} else {
						reason = "blob unreadable"
					}
				} else if reason == "" {
					reason = "blob reader unavailable"
				}
				if reason != "" {
					b = Block{Type: BlockText, Text: formatMediaDegraded(b, reason)}
				} else {
					b.MediaType = b.BlobRef.MediaType
					b.Data = base64.StdEncoding.EncodeToString([]byte(rawStr))
					b.BlobRef = nil
				}
				out[i] = b
				continue
			}
			var resolved string
			if !folded && readBlob != nil {
				if s, err := readBlob(b.BlobRef.SHA256); err == nil {
					resolved = s
				}
			}
			if resolved == "" {
				resolved = formatFoldedBlobRef(b.BlobRef)
			}
			if b.Type == BlockToolResult {
				b.Content = resolved
			} else {
				b.Text = resolved
			}
			b.BlobRef = nil
		}
		out[i] = b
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

func projectObservationBlocks(source, ts string, content []Block) []Block {
	if source == SourceUser || source == SourceTool {
		return content
	}
	var textParts []string
	var other []Block
	for _, b := range content {
		if b.Type == BlockText {
			textParts = append(textParts, b.Text)
		} else {
			other = append(other, b)
		}
	}
	framed := fmt.Sprintf("<event source=%q ts=%q>\n%s\n</event>", source, ts, strings.Join(textParts, "\n"))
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

// Fork creates a new immutable session directory by copying PathToRoot(targetID) from srcPath
// into dstSessionDir bound to newProfileDir, hardlinking (or copying) referenced CAS blobs.
func Fork(srcPath, dstSessionDir, targetID, newProfileDir string, stripThinkingSignatures bool) (ForkResult, error) {
	srcLog, err := Open(srcPath)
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
	dstManifestPath := filepath.Join(dstSessionDir, "manifest.json")
	if _, err := os.Stat(dstManifestPath); err == nil {
		return ForkResult{}, fmt.Errorf("destination session %s already exists", dstSessionDir)
	}

	idMap := make(map[string]string, len(path))
	copied := make([]Entry, 0, len(path))
	neededBlobs := make(map[string]bool)
	var lastNewID string

	for _, e := range path {
		ne := e
		ne.ID = NewID()
		idMap[e.ID] = ne.ID
		if mapped, ok := idMap[ne.FirstKeptID]; ok && ne.FirstKeptID != "" {
			ne.FirstKeptID = mapped
		}
		if mapped, ok := idMap[ne.FoldBeforeID]; ok && ne.FoldBeforeID != "" {
			ne.FoldBeforeID = mapped
		}
		if len(ne.Content) > 0 {
			cleaned := make([]Block, len(ne.Content))
			for i, b := range ne.Content {
				if stripThinkingSignatures && ne.Type == TypeAction && b.Type == BlockThinking {
					b.Signature = ""
				}
				if b.BlobRef != nil && b.BlobRef.SHA256 != "" {
					neededBlobs[b.BlobRef.SHA256] = true
				}
				cleaned[i] = b
			}
			ne.Content = cleaned
		}
		copied = append(copied, ne)
		lastNewID = ne.ID
	}

	// Share referenced CAS blobs via hardlink (falling back to copy across filesystems).
	if len(neededBlobs) > 0 {
		dstBlobsDir := filepath.Join(dstSessionDir, "blobs")
		if err := os.MkdirAll(dstBlobsDir, 0o755); err != nil {
			return ForkResult{}, fmt.Errorf("create dst blobs dir: %w", err)
		}
		for hexHash := range neededBlobs {
			srcBlob := filepath.Join(srcLog.Dir(), "blobs", "sha256-"+hexHash)
			dstBlob := filepath.Join(dstBlobsDir, "sha256-"+hexHash)
			if err := linkOrCopyFile(srcBlob, dstBlob); err != nil {
				return ForkResult{}, fmt.Errorf("share blob %s: %w", hexHash, err)
			}
		}
	}

	parentID := srcLog.Header().ID
	parentFP := srcLog.Header().ProfileFingerprint
	var forkedFromPtr, boundaryPtr *string
	if targetID != "" {
		f := targetID
		forkedFromPtr = &f
	}
	if lastNewID != "" {
		b := lastNewID
		boundaryPtr = &b
	}

	now := NowTS()
	newSessionID := filepath.Base(dstSessionDir)
	hdr := SessionHeader{
		Type:               TypeSession,
		Version:            3,
		ID:                 newSessionID,
		TS:                 now,
		ProfileFingerprint: newProf.Fingerprint,
		Branches: map[string]BranchMeta{
			"main": {ParentBranch: nil, ParentRecordID: nil, CreatedAt: now},
		},
		HEAD: HeadPointer{Branch: "main"},
		Lineage: &LineageMeta{
			Type:       "forked_from",
			SessionID:  parentID,
			AtRecordID: forkedFromPtr,
		},
		ParentSession:            &parentID,
		ParentProfileFingerprint: &parentFP,
		ForkedFrom:               forkedFromPtr,
		ForkBoundary:             boundaryPtr,
	}

	if err := os.MkdirAll(filepath.Join(dstSessionDir, "records"), 0o755); err != nil {
		return ForkResult{}, fmt.Errorf("create dst records dir: %w", err)
	}
	records := make([]any, 0, len(copied))
	for _, e := range copied {
		records = append(records, e)
	}
	if len(records) > 0 {
		if err := appendLinesFsync(filepath.Join(dstSessionDir, "records", "main.jsonl"), records); err != nil {
			return ForkResult{}, fmt.Errorf("write forked records: %w", err)
		}
	}
	if err := writeManifestAtomic(dstManifestPath, hdr); err != nil {
		return ForkResult{}, fmt.Errorf("write forked manifest: %w", err)
	}

	res := ForkResult{
		SessionID:                newSessionID,
		SessionDir:               dstSessionDir,
		ProfileFingerprint:       newProf.Fingerprint,
		ParentSession:            parentID,
		ParentProfileFingerprint: parentFP,
		ForkedFrom:               targetID,
	}
	if boundaryPtr != nil {
		res.ForkBoundary = *boundaryPtr
	}
	return res, nil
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

func writeBlobAtomic(sessionDir string, data []byte, mediaType string) (BlobRef, error) {
	sum := sha256.Sum256(data)
	hexHash := hex.EncodeToString(sum[:])
	blobsDir := filepath.Join(sessionDir, "blobs")
	dst := filepath.Join(blobsDir, "sha256-"+hexHash)
	if _, err := os.Stat(dst); os.IsNotExist(err) {
		if err := os.MkdirAll(blobsDir, 0o755); err != nil {
			return BlobRef{}, err
		}
		tmp := dst + ".tmp." + NewID()
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return BlobRef{}, err
		}
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
			return BlobRef{}, err
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
			return BlobRef{}, err
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(tmp)
			return BlobRef{}, err
		}
		if err := os.Rename(tmp, dst); err != nil {
			_ = os.Remove(tmp)
			// If another writer won a race on the exact same content hash, verify dst exists.
			if _, serr := os.Stat(dst); serr != nil {
				return BlobRef{}, err
			}
		}
	}
	var preview string
	if strings.HasPrefix(mediaType, "text/") {
		preview = previewRunes(string(data), BlobPreviewChars)
	}
	return BlobRef{
		Type:       "blob_ref",
		SHA256:     hexHash,
		MediaType:  mediaType,
		ByteLength: len(data),
		Preview:    preview,
	}, nil
}

func previewRunes(s string, maxRunes int) string {
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i]
		}
		n++
	}
	return s
}

func linkOrCopyFile(src, dst string) error {
	if _, err := os.Stat(dst); err == nil {
		return nil
	}
	if err := os.Link(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp." + NewID()
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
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
