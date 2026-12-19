package trace

import (
	"fmt"
	"sync"
	"time"

	"relay/internal/profile"
)

// Store is the minimal causal-DAG persistence seam required by Layer 0 Kernel.
// ext/store.*Log implements Store over AHS v4 POSIX files; *MemStore implements Store purely in memory.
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

var _ Store = (*MemStore)(nil)

// MemStore is a zero-disk, thread-safe in-memory Store implementing the exact
// same multi-branch causal DAG and compaction projection algebra as ext/store.Log.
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
			Branches:           map[string]BranchMeta{"main": {CreatedAt: now}},
			HEAD:               HeadPointer{Branch: "main"},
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
	var segs [][]Entry
	curID := leafID
	seen := map[string]bool{}
	for {
		loc, ok := m.byID[curID]
		if !ok || seen[loc.branch] {
			break
		}
		seen[loc.branch] = true
		segs = append(segs, m.branches[loc.branch][:loc.idx+1])
		meta, ok := m.header.Branches[loc.branch]
		if !ok || meta.ParentBranch == nil || meta.ParentRecordID == nil {
			break
		}
		curID = *meta.ParentRecordID
	}
	var total int
	for _, s := range segs {
		total += len(s)
	}
	out := make([]Entry, 0, total)
	for i := len(segs) - 1; i >= 0; i-- {
		out = append(out, segs[i]...)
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

	var activeIDs map[string]bool
	for _, e := range entries {
		if e.Type == TypeCompaction {
			path := m.walkLocked(m.activeLeafID)
			activeIDs = make(map[string]bool, len(path)+len(entries))
			for _, ae := range path {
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
			e.TS = time.Now().UTC().Format(time.RFC3339Nano)
		}
		if e.Type == TypeObservation && e.Ephemeral == nil {
			e.Ephemeral = BoolPtr(false)
		}
		if e.Type == TypeCompaction && e.FirstKeptID != "" && !activeIDs[e.FirstKeptID] {
			if _, existsElsewhere := m.byID[e.FirstKeptID]; existsElsewhere {
				return nil, fmt.Errorf("compaction first_kept_id %q belongs to a non-active branch", e.FirstKeptID)
			}
		}
		if activeIDs != nil {
			activeIDs[e.ID] = true
		}
		committed = append(committed, e)
	}

	curBranch := m.header.HEAD.Branch
	if m.header.HEAD.RecordID != nil {
		bEntries := m.branches[curBranch]
		if len(bEntries) == 0 || bEntries[len(bEntries)-1].ID != *m.header.HEAD.RecordID {
			newBranch := "b-" + NewID()
			pb, pr := curBranch, *m.header.HEAD.RecordID
			m.header.Branches[newBranch] = BranchMeta{
				ParentBranch:   &pb,
				ParentRecordID: &pr,
				CreatedAt:      time.Now().UTC().Format(time.RFC3339Nano),
			}
			m.header.HEAD = HeadPointer{Branch: newBranch}
			curBranch = newBranch
		}
	}

	for _, e := range committed {
		idx := len(m.branches[curBranch])
		m.branches[curBranch] = append(m.branches[curBranch], e)
		m.byID[e.ID] = entryLoc{branch: curBranch, idx: idx}
		m.activeLeafID = e.ID
	}
	m.header.HEAD.RecordID = nil
	return committed, nil
}

func (m *MemStore) Checkout(targetID *string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if targetID == nil || *targetID == "" {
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
