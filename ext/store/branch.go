package store

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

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

// BranchEntries returns a shallow copy of all branches and their ordered entries.
func (l *Log) BranchEntries() map[string][]Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureAllBranchesLoadedLocked()
	out := make(map[string][]Entry, len(l.branches))
	for br, ents := range l.branches {
		cp := make([]Entry, len(ents))
		copy(cp, ents)
		out[br] = cp
	}
	return out
}

// ResolveEntryID resolves an exact entry ID or a unique ID prefix across all branches.
func (l *Log) ResolveEntryID(prefix string) (string, error) {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return "", fmt.Errorf("empty entry id")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.byID[prefix]; ok {
		return prefix, nil
	}
	if _, ok := l.ensureTargetLoadedLocked(prefix); ok {
		return prefix, nil
	}
	l.ensureAllBranchesLoadedLocked()
	var matches []string
	for id := range l.byID {
		if strings.HasPrefix(id, prefix) {
			matches = append(matches, id)
		}
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("checkout target %q not found", prefix)
	case 1:
		return matches[0], nil
	default:
		sort.Strings(matches)
		n := 3
		if len(matches) < n {
			n = len(matches)
		}
		return "", fmt.Errorf("ambiguous checkout prefix %q matches %d entries (%s)", prefix, len(matches), strings.Join(matches[:n], ", "))
	}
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
		if err := writeHeadAtomic(l.dir, l.header.HEAD); err != nil {
			return err
		}
		l.activeLeafID = ""
		return nil
	}

	tid := *targetID
	loc, ok := l.byID[tid]
	if !ok {
		loc, ok = l.ensureTargetLoadedLocked(tid)
		if !ok {
			return fmt.Errorf("checkout target %q not found", tid)
		}
	}
	ents := l.branches[loc.branch]
	if loc.idx == len(ents)-1 {
		l.header.HEAD = HeadPointer{Branch: loc.branch, RecordID: nil}
	} else {
		idCopy := tid
		l.header.HEAD = HeadPointer{Branch: loc.branch, RecordID: &idCopy}
	}
	if err := writeHeadAtomic(l.dir, l.header.HEAD); err != nil {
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
// 3. Compaction cut (first_kept_id) must exist on the active causal path.

func (l *Log) nextBranchNameLocked() string {
	for {
		l.nextBranchSeq++
		name := fmt.Sprintf("b%03d", l.nextBranchSeq)
		if _, exists := l.header.Branches[name]; !exists {
			return name
		}
	}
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

func (l *Log) ensureTargetLoadedLocked(targetID string) (entryLoc, bool) {
	loc, ok := l.byID[targetID]
	if !ok {
		l.ensureAllBranchesLoadedLocked()
		loc, ok = l.byID[targetID]
		if !ok {
			return entryLoc{}, false
		}
	}
	if chain, err := l.branchChainLocked(loc.branch); err == nil {
		for _, br := range chain {
			_ = l.loadBranchLocked(br)
		}
	}
	return l.byID[targetID], true
}

func (l *Log) PathToRoot(targetID string) []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	if targetID == "" {
		return nil
	}
	if _, ok := l.ensureTargetLoadedLocked(targetID); !ok {
		return nil
	}
	return l.pathToRootLocked(targetID)
}

// pathToRootLocked is strictly read-only (safe under RLock). Callers must ensure the
// target branch's ancestry chain is loaded (guaranteed for activeLeafID by Open/Checkout/Append).
type branchSeg struct {
	branch  string
	entries []Entry
	base    int
}

func (l *Log) walkBranchSegmentsLocked(targetID string) ([]branchSeg, int) {
	if targetID == "" {
		return nil, 0
	}
	loc, ok := l.byID[targetID]
	if !ok {
		return nil, 0
	}
	var rev []branchSeg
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
				end = 0
				for i, e := range ents {
					if e.ID == curLimitID {
						end = i + 1
						break
					}
				}
			}
		}
		if end > 0 {
			rev = append(rev, branchSeg{branch: curBranch, entries: ents[:end]})
		}
		meta := l.header.Branches[curBranch]
		if meta.ParentBranch == nil {
			break
		}
		curBranch = *meta.ParentBranch
		curLimitID = ""
		if meta.ParentRecordID != nil {
			curLimitID = *meta.ParentRecordID
		}
	}
	segs := make([]branchSeg, len(rev))
	total := 0
	for i := range rev {
		sg := rev[len(rev)-1-i]
		sg.base = total
		total += len(sg.entries)
		segs[i] = sg
	}
	return segs, total
}

func (l *Log) pathToRootLocked(targetID string) []Entry {
	segs, total := l.walkBranchSegmentsLocked(targetID)
	if total == 0 {
		return nil
	}
	out := make([]Entry, 0, total)
	for _, sg := range segs {
		out = append(out, sg.entries...)
	}
	return out
}

// Project is a pure deterministic function mapping (EffectiveProfile, ActivePath) -> ModelRequest.
// For sessions with externalized CAS blobs, prefer ProjectWithBlobs(prof, path, log.ReadBlob).

// Fork creates a new immutable session directory by copying PathToRoot(targetID) from srcPath
// into dstSessionDir bound to newProfileDir, hardlinking (or copying) referenced CAS blobs.
func Fork(srcPath, dstSessionDir, targetID, newProfileDir string, stripOpaque bool) (ForkResult, error) {
	srcLog, err := Open(srcPath)
	if err != nil {
		return ForkResult{}, fmt.Errorf("open source trace: %w", err)
	}
	defer srcLog.Close()
	newProf, err := LoadProfile(newProfileDir)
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
		if len(ne.Content) > 0 {
			cleaned := make([]Block, len(ne.Content))
			for i, b := range ne.Content {
				if stripOpaque && ne.Type == TypeAction {
					b.Opaque = nil
				}
				if b.BlobRef != nil && b.BlobRef.SHA256 != "" {
					neededBlobs[b.BlobRef.SHA256] = true
				}
				cleaned[i] = b
			}
			ne.Content = cleaned
		}
		if stripOpaque && ne.Type == TypeAction {
			ne.Opaque = nil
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
		HEAD:                     HeadPointer{Branch: "main"},
		ParentSession:            &parentID,
		ParentProfileFingerprint: &parentFP,
		ForkedFrom:               forkedFromPtr,
		ForkBoundary:             boundaryPtr,
	}

	if err := os.MkdirAll(filepath.Join(dstSessionDir, "records"), 0o755); err != nil {
		return ForkResult{}, fmt.Errorf("create dst records dir: %w", err)
	}
	if len(copied) > 0 {
		if err := writeAtomicFile(filepath.Join(dstSessionDir, "records", "main.jsonl"), func(w io.Writer) error {
			return encodeEntries(w, copied)
		}); err != nil {
			return ForkResult{}, fmt.Errorf("write forked records: %w", err)
		}
	}
	if err := writeManifestAtomic(dstManifestPath, hdr); err != nil {
		return ForkResult{}, fmt.Errorf("write forked manifest: %w", err)
	}
	if err := seedBranchesAndHead(dstSessionDir, hdr.Branches["main"], hdr.HEAD); err != nil {
		return ForkResult{}, fmt.Errorf("init forked branches/HEAD: %w", err)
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
