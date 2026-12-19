package trace

import (
	"fmt"
	"sync"
	"time"

	"relay/internal/profile"
)

// Store is the minimal causal-DAG persistence seam required by Layer 0 Kernel.
// *Log implements Store over AHS v4 POSIX files; *MemStore implements Store purely in memory.
type Store interface {
	Header() SessionHeader
	ActiveBranch() string
	ActiveLeaf() (Entry, bool)
	ActiveLeafID() string
	ActivePath() []Entry
	Append(entries ...Entry) ([]Entry, error)
	Checkout(targetID *string) error
	Project(prof *profile.EffectiveProfile) ModelRequest
	ReadBlob(sha256Hex string) ([]byte, error)
	Close() error
}

var (
	_ Store = (*Log)(nil)
	_ Store = (*MemStore)(nil)
)

// MemStore is a zero-disk, thread-safe in-memory Store implementing the exact
// same multi-branch causal DAG and compaction projection algebra as *Log.
type MemStore struct {
	mu           sync.RWMutex
	header       SessionHeader
	branches     map[string][]Entry
	byID         map[string]entryLoc
	activeLeafID string
}

// NewMemStore creates a new in-memory causal session store with zero filesystem I/O.
func NewMemStore(sessionID, profileFingerprint string) *MemStore {
	if sessionID == "" {
		sessionID = "mem-" + NewID()
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return &MemStore{
		header: SessionHeader{
			Type:               "session",
			Version:            3,
			ID:                 sessionID,
			TS:                 now,
			ProfileFingerprint: profileFingerprint,
			Branches: map[string]BranchMeta{
				"main": {CreatedAt: now},
			},
			HEAD: HeadPointer{Branch: "main"},
		},
		branches: map[string][]Entry{"main": nil},
		byID:     map[string]entryLoc{},
	}
}

func (m *MemStore) Header() SessionHeader {
	m.mu.RLock()
	defer m.mu.RUnlock()
	h := m.header
	h.Branches = make(map[string]BranchMeta, len(m.header.Branches))
	for k, v := range m.header.Branches {
		h.Branches[k] = v
	}
	if m.header.HEAD.RecordID != nil {
		cp := *m.header.HEAD.RecordID
		h.HEAD.RecordID = &cp
	}
	return h
}

func (m *MemStore) ActiveBranch() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.header.HEAD.Branch
}

func (m *MemStore) ActiveLeafID() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.activeLeafID
}

func (m *MemStore) ActiveLeaf() (Entry, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.activeLeafID == "" {
		return Entry{}, false
	}
	loc, ok := m.byID[m.activeLeafID]
	if !ok {
		return Entry{}, false
	}
	return m.branches[loc.branch][loc.idx], true
}

func (m *MemStore) walkLocked(leafID string) []Entry {
	if leafID == "" {
		return nil
	}
	type seg struct {
		entries []Entry
	}
	var segs []seg
	curID := leafID
	seen := map[string]bool{}
	for {
		loc, ok := m.byID[curID]
		if !ok || seen[loc.branch] {
			break
		}
		seen[loc.branch] = true
		segs = append(segs, seg{entries: m.branches[loc.branch][:loc.idx+1]})
		meta, ok := m.header.Branches[loc.branch]
		if !ok || meta.ParentBranch == nil || meta.ParentRecordID == nil {
			break
		}
		curID = *meta.ParentRecordID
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

func (m *MemStore) ActivePath() []Entry {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.walkLocked(m.activeLeafID)
}

func (m *MemStore) Append(entries ...Entry) ([]Entry, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	curBranch := m.header.HEAD.Branch
	needNewBranch := false
	var parentBranch *string
	var parentRecordID *string
	if m.header.HEAD.RecordID != nil {
		bEntries := m.branches[curBranch]
		if len(bEntries) == 0 || bEntries[len(bEntries)-1].ID != *m.header.HEAD.RecordID {
			needNewBranch = true
			pb := curBranch
			pr := *m.header.HEAD.RecordID
			parentBranch = &pb
			parentRecordID = &pr
		}
	}
	if needNewBranch {
		newBranch := "b-" + NewID()
		m.header.Branches[newBranch] = BranchMeta{
			ParentBranch:   parentBranch,
			ParentRecordID: parentRecordID,
			CreatedAt:      time.Now().UTC().Format(time.RFC3339Nano),
		}
		m.header.HEAD = HeadPointer{Branch: newBranch}
		curBranch = newBranch
	}

	out := make([]Entry, 0, len(entries))
	for _, e := range entries {
		if e.ID == "" {
			e.ID = NewID()
		}
		if e.TS == "" {
			e.TS = time.Now().UTC().Format(time.RFC3339Nano)
		}
		idx := len(m.branches[curBranch])
		m.branches[curBranch] = append(m.branches[curBranch], e)
		m.byID[e.ID] = entryLoc{branch: curBranch, idx: idx}
		m.activeLeafID = e.ID
		out = append(out, e)
	}
	m.header.HEAD.RecordID = nil
	return out, nil
}

func (m *MemStore) Checkout(targetID *string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if targetID == nil {
		newBranch := "b-" + NewID()
		m.header.Branches[newBranch] = BranchMeta{CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
		m.header.HEAD = HeadPointer{Branch: newBranch}
		m.activeLeafID = ""
		return nil
	}
	loc, ok := m.byID[*targetID]
	if !ok {
		return fmt.Errorf("checkout: unknown entry id %q", *targetID)
	}
	bEntries := m.branches[loc.branch]
	if loc.idx == len(bEntries)-1 {
		m.header.HEAD = HeadPointer{Branch: loc.branch}
	} else {
		cp := *targetID
		m.header.HEAD = HeadPointer{Branch: loc.branch, RecordID: &cp}
	}
	m.activeLeafID = *targetID
	return nil
}

func (m *MemStore) Project(prof *profile.EffectiveProfile) ModelRequest {
	return ProjectWithBlobStrings(prof, m.ActivePath(), nil)
}

func (m *MemStore) ReadBlob(sha256Hex string) ([]byte, error) {
	return nil, fmt.Errorf("memstore: blob %q not found", sha256Hex)
}

func (m *MemStore) Close() error { return nil }
