package storage

// SessionStore is the storage model v2 implementation (ADR-0002): pure-data typed
// records in records/<branch>.jsonl (line order is order), all pointers and mutable
// session state in manifest.json (atomic write). It exposes the same v1-shaped
// read surface as KernelEventLog (legacy maps with synthesized parentId) so the
// egress protocol stays byte-compatible (AR-005).

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	relaycompaction "relay/internal/compaction"
	"relay/internal/contracts"
	"relay/internal/runtime"
)

const mainBranchName = "main"

type SessionStore struct {
	mu          sync.RWMutex
	dir         string
	manifest    contracts.Manifest
	branchOrder []string // registration order, main first
	records     map[string][]contracts.Record
	warnings    []string
}

// position is a resolved active location. branch == "" means the empty position
// (before the first record of main).
type position struct {
	branch   string
	recordID string
}

func (s *SessionStore) manifestPath() string { return filepath.Join(s.dir, "manifest.json") }

func (s *SessionStore) branchPath(branch string) string {
	return filepath.Join(s.dir, "records", branch+".jsonl")
}

// NewSessionStore creates a v2 session directory: records/main.jsonl + manifest.json.
func NewSessionStore(dir, sessionID, cwd string) (*SessionStore, error) {
	s := &SessionStore{
		dir:         dir,
		records:     map[string][]contracts.Record{mainBranchName: nil},
		branchOrder: []string{mainBranchName},
	}
	s.manifest = contracts.Manifest{
		SessionID: sessionID,
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Cwd:       cwd,
		HEAD:      contracts.Head{Branch: mainBranchName},
		Branches:  map[string]contracts.BranchEntry{mainBranchName: {}},
	}
	if err := os.MkdirAll(filepath.Join(dir, "records"), 0755); err != nil {
		return nil, fmt.Errorf("mkdir records: %w", err)
	}
	// Create the empty main branch file, then the manifest (file → manifest order).
	f, err := os.OpenFile(s.branchPath(mainBranchName), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return nil, fmt.Errorf("create main branch file: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("close main branch file: %w", err)
	}
	if err := AtomicWriteJSON(s.manifestPath(), s.manifest); err != nil {
		return nil, fmt.Errorf("write manifest: %w", err)
	}
	return s, nil
}

// OpenSessionStore loads a v2 session, applying ADR-0002 crash-consistency rules
// 4 (HEAD recovery) and 5 (orphan branch files ignored). Recoverable
// inconsistencies are recorded in Warnings(); fatal ones return an error.
func OpenSessionStore(dir string) (*SessionStore, error) {
	s := &SessionStore{dir: dir, records: make(map[string][]contracts.Record)}
	data, err := os.ReadFile(s.manifestPath())
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}
	if err := json.Unmarshal(data, &s.manifest); err != nil {
		return nil, fmt.Errorf("parse manifest %s: %w", s.manifestPath(), err)
	}
	if s.manifest.Branches == nil {
		s.manifest.Branches = map[string]contracts.BranchEntry{}
	}

	// Rule 5: unregistered branch files are orphans (crashed rewind) — ignore.
	entries, err := os.ReadDir(filepath.Join(dir, "records"))
	if err != nil {
		return nil, fmt.Errorf("read records dir: %w", err)
	}
	onDisk := make(map[string]bool)
	for _, e := range entries {
		if name, ok := strings.CutSuffix(e.Name(), ".jsonl"); ok {
			onDisk[name] = true
		}
	}
	for name := range onDisk {
		if _, registered := s.manifest.Branches[name]; !registered {
			s.warnings = append(s.warnings, "ignoring orphan branch file: "+name+".jsonl")
		}
	}

	// Load registered branches in deterministic order (main first, then lexical).
	if _, ok := s.manifest.Branches[mainBranchName]; ok {
		s.branchOrder = append(s.branchOrder, mainBranchName)
	}
	var rest []string
	for name := range s.manifest.Branches {
		if name != mainBranchName {
			rest = append(rest, name)
		}
	}
	sortStrings(rest)
	s.branchOrder = append(s.branchOrder, rest...)
	for _, name := range s.branchOrder {
		if !onDisk[name] {
			if name == s.manifest.HEAD.Branch {
				return nil, fmt.Errorf("HEAD branch file missing: %s, registered branches: %s",
					name, strings.Join(s.branchOrder, ","))
			}
			s.warnings = append(s.warnings, "registered branch file missing: "+name+".jsonl")
			continue
		}
		recs, err := ReadRecordsTearSafe(s.branchPath(name))
		if err != nil {
			return nil, err
		}
		s.records[name] = recs
	}

	// Rule 4: validate HEAD.
	head := s.manifest.HEAD
	if _, registered := s.manifest.Branches[head.Branch]; !registered {
		return nil, fmt.Errorf("HEAD branch %q is not registered, registered branches: %s",
			head.Branch, strings.Join(s.branchOrder, ","))
	}
	if _, loaded := s.records[head.Branch]; !loaded {
		return nil, fmt.Errorf("HEAD branch file missing: %s, registered branches: %s",
			head.Branch, strings.Join(s.branchOrder, ","))
	}
	if head.RecordID != nil && *head.RecordID != "" {
		found := false
		for _, rec := range s.records[head.Branch] {
			if rec.ID == *head.RecordID {
				found = true
				break
			}
		}
		if !found {
			// Rule 4b: recordId not found → truncate to branch tail, warn.
			s.warnings = append(s.warnings, "HEAD.recordId "+*head.RecordID+
				" not found in branch "+head.Branch+", truncated to tail")
			s.manifest.HEAD.RecordID = nil
		}
	}
	return s, nil
}

func sortStrings(v []string) {
	for i := 1; i < len(v); i++ {
		for j := i; j > 0 && v[j] < v[j-1]; j-- {
			v[j], v[j-1] = v[j-1], v[j]
		}
	}
}

// Warnings returns recoverable inconsistencies found during open (orphan files,
// truncated HEAD, missing non-HEAD branch files). Caller logs them to kernel.log.
func (s *SessionStore) Warnings() []string { return s.warnings }

// resolveLocked computes the concrete active position from HEAD (ADR-0002 rule 4).
func (s *SessionStore) resolveLocked() position {
	head := s.manifest.HEAD
	recs := s.records[head.Branch]
	if head.RecordID == nil {
		if len(recs) == 0 {
			return s.forkPointLocked(head.Branch)
		}
		return position{head.Branch, recs[len(recs)-1].ID}
	}
	if *head.RecordID == "" {
		return s.forkPointLocked(head.Branch)
	}
	return position{head.Branch, *head.RecordID}
}

// forkPointLocked returns the position a branch forks from (its registry entry).
func (s *SessionStore) forkPointLocked(branch string) position {
	ref := s.manifest.Branches[branch]
	return position{ref.ParentBranch, ref.ParentRecordID}
}

func (s *SessionStore) SessionID() string { return s.manifest.SessionID }
func (s *SessionStore) CWD() string       { return s.manifest.Cwd }

// Name returns the session name (manifest.name, former session_info event).
func (s *SessionStore) Name() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.manifest.Name
}

// Head returns the current HEAD position (branch + recordId).
// recordId is the resolved concrete id (empty string = branch root sentinel).
func (s *SessionStore) Head() (branch, recordID string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	branch, recordID = s.manifest.HEAD.Branch, ""
	if s.manifest.HEAD.RecordID != nil {
		recordID = *s.manifest.HEAD.RecordID
	}
	return
}

// SetName persists the session name to the manifest (atomic write) and returns
// the synthesized v1-shaped session_info event for egress (never persisted).
func (s *SessionStore) SetName(name string) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.manifest.Name = strings.TrimSpace(name)
	if err := AtomicWriteJSON(s.manifestPath(), s.manifest); err != nil {
		return nil, err
	}
	entry := map[string]any{
		"type":      contracts.KernelEventTypeSessionInfo,
		"id":        newRecordID(),
		"parentId":  nil,
		"timestamp": nowTimestamp(),
	}
	if leaf := s.resolveLocked().recordID; leaf != "" {
		entry["parentId"] = leaf
	}
	if s.manifest.Name != "" {
		entry["name"] = s.manifest.Name
	}
	return entry, nil
}

// Header returns a v1-shaped session header synthesized from the manifest.
func (s *SessionStore) Header() map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	header := map[string]any{
		"type":      contracts.KernelEventTypeSession,
		"sessionId": s.manifest.SessionID,
		"cwd":       s.manifest.Cwd,
		"timestamp": s.manifest.CreatedAt,
	}
	if s.manifest.Name != "" {
		header["name"] = s.manifest.Name
	}
	if s.manifest.Lineage != nil {
		header["lineage"] = map[string]any{
			"parentSession": s.manifest.Lineage.ParentSession,
			"atRecordId":    s.manifest.Lineage.AtRecordID,
		}
	}
	return header
}

// --- write paths ---

func newRecordID() string { return runtime.NewUUID()[:8] }

func nowTimestamp() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// synthLeafEvent builds the in-memory v1-shaped leaf event pushed to egress after
// a HEAD move (ADR-0002 protocol compat: leaf events are synthesized, never persisted).
func synthLeafEvent(parentID, targetID string) map[string]any {
	entry := map[string]any{
		"type":      contracts.KernelEventTypeLeaf,
		"id":        newRecordID(),
		"parentId":  nil,
		"timestamp": nowTimestamp(),
		"targetId":  nil,
	}
	if parentID != "" {
		entry["parentId"] = parentID
	}
	if targetID != "" {
		entry["targetId"] = targetID
	}
	return entry
}

// appendRecordLocked appends rec to the HEAD branch, forking implicitly first when
// HEAD sits at a historical position (ADR-0002 implicit fork: branch file → manifest
// → record; AR-003/AR-004).
func (s *SessionStore) appendRecordLocked(rec contracts.Record) error {
	head := s.manifest.HEAD
	recs := s.records[head.Branch]
	directAppend := len(recs) == 0 && head.RecordID == nil
	if !directAppend {
		pos := s.resolveLocked()
		atTail := len(recs) > 0 && pos.branch == head.Branch && pos.recordID == recs[len(recs)-1].ID
		if !atTail {
			if err := s.forkLocked(pos); err != nil {
				return err
			}
		}
	}
	branch := s.manifest.HEAD.Branch
	if err := AppendRecordFsync(s.branchPath(branch), rec); err != nil {
		return err
	}
	s.records[branch] = append(s.records[branch], rec)
	return nil
}

// forkLocked creates a new empty branch file at pos, registers it and moves HEAD.
// Write order is fixed: branch file → manifest (AR-003).
func (s *SessionStore) forkLocked(pos position) error {
	name := s.nextBranchNameLocked()
	f, err := os.OpenFile(s.branchPath(name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("create branch file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close branch file: %w", err)
	}
	s.manifest.Branches[name] = contracts.BranchEntry{ParentBranch: pos.branch, ParentRecordID: pos.recordID}
	s.manifest.HEAD = contracts.Head{Branch: name}
	if err := AtomicWriteJSON(s.manifestPath(), s.manifest); err != nil {
		return err
	}
	s.branchOrder = append(s.branchOrder, name)
	s.records[name] = nil
	return nil
}

func (s *SessionStore) nextBranchNameLocked() string {
	for n := 2; ; n++ {
		name := fmt.Sprintf("b%d", n)
		if _, taken := s.manifest.Branches[name]; !taken {
			return name
		}
	}
}

// AppendMessage appends a user/assistant message record to the HEAD branch.
func (s *SessionStore) AppendMessage(message map[string]any) error {
	payload, err := messagePayloadFromMap(message)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendRecordLocked(contracts.Record{
		ID: newRecordID(), Type: contracts.RecordTypeMessage, Timestamp: nowTimestamp(), Message: payload,
	})
}

func messagePayloadFromMap(m map[string]any) (*contracts.MessagePayload, error) {
	data, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("marshal message payload: %w", err)
	}
	var payload contracts.MessagePayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("invalid message payload: %w", err)
	}
	return &payload, nil
}

// AppendCompaction appends a compaction record (participates in path projection).
func (s *SessionStore) AppendCompaction(summary, firstKeptEntryID, model string, tokensBefore, messageCountBefore int, details map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendRecordLocked(contracts.Record{
		ID: newRecordID(), Type: contracts.RecordTypeCompaction, Timestamp: nowTimestamp(),
		Summary: summary, FirstKeptEntryID: firstKeptEntryID, Model: model,
		TokensBefore: tokensBefore, MessageCountBefore: messageCountBefore, Details: details,
	})
}

// AppendModelChange appends a model_change record.
func (s *SessionStore) AppendModelChange(model string, contextWindow int) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return fmt.Errorf("model must be non-empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendRecordLocked(contracts.Record{
		ID: newRecordID(), Type: contracts.RecordTypeModelChange, Timestamp: nowTimestamp(),
		Model: model, ContextWindow: contextWindow,
	})
}

// AppendModelOptionsChange appends a model_options_change record.
func (s *SessionStore) AppendModelOptionsChange(options contracts.ModelOptions) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendRecordLocked(contracts.Record{
		ID: newRecordID(), Type: contracts.RecordTypeModelOptionsChange, Timestamp: nowTimestamp(),
		Options: &options,
	})
}

// --- HEAD moves (manifest-only writes, no record written) ---

// findRecordLocked locates a record across registered branches.
func (s *SessionStore) findRecordLocked(id string) (string, int, *contracts.Record) {
	for _, branch := range s.branchOrder {
		for i := range s.records[branch] {
			if s.records[branch][i].ID == id {
				return branch, i, &s.records[branch][i]
			}
		}
	}
	return "", -1, nil
}

// parentPositionLocked returns the position immediately before the given record:
// the previous record in its branch, or the branch's fork point for a first record.
func (s *SessionStore) parentPositionLocked(branch string, idx int) position {
	if idx > 0 {
		return position{branch, s.records[branch][idx-1].ID}
	}
	return s.forkPointLocked(branch)
}

// rewindTargetLocked validates a rewind target (ADR-0002: rewindable user text message).
func (s *SessionStore) rewindTargetLocked(targetID string) (string, int, error) {
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		return "", -1, fmt.Errorf("rewind target is empty")
	}
	branch, idx, rec := s.findRecordLocked(targetID)
	if rec == nil {
		return "", -1, fmt.Errorf("entry %s not found", targetID)
	}
	if rec.Type != contracts.RecordTypeMessage {
		return "", -1, fmt.Errorf("entry %s is not a message", targetID)
	}
	if !isUserAuthoredTextMessage(legacyMessageMap(rec.Message)) {
		return "", -1, fmt.Errorf("entry %s is not a rewindable user message", targetID)
	}
	return branch, idx, nil
}

// writeHeadLocked persists a HEAD move (manifest-only write).
func (s *SessionStore) writeHeadLocked(pos position) error {
	head := contracts.Head{Branch: pos.branch}
	if pos.branch == "" {
		head = contracts.Head{Branch: mainBranchName, RecordID: strPtr("")}
	} else if recs := s.records[pos.branch]; len(recs) > 0 && recs[len(recs)-1].ID == pos.recordID {
		head.RecordID = nil
	} else {
		head.RecordID = strPtr(pos.recordID)
	}
	s.manifest.HEAD = head
	return AtomicWriteJSON(s.manifestPath(), s.manifest)
}

func strPtr(v string) *string { return &v }

// RewindToUserMessage moves HEAD to the parent of the target user message
// (manifest-only). Returns the synthesized v1-shaped leaf event for egress.
func (s *SessionStore) RewindToUserMessage(targetID string) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	branch, idx, err := s.rewindTargetLocked(targetID)
	if err != nil {
		return nil, err
	}
	oldLeaf := s.resolveLocked().recordID
	pos := s.parentPositionLocked(branch, idx)
	if err := s.writeHeadLocked(pos); err != nil {
		return nil, err
	}
	return synthLeafEvent(oldLeaf, pos.recordID), nil
}

// Navigate moves HEAD to the target record itself (manifest-only). An empty
// target moves HEAD to the root ({main,""} branch-start sentinel).
// Returns the synthesized v1-shaped leaf event for egress.
func (s *SessionStore) Navigate(targetID string) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	targetID = strings.TrimSpace(targetID)
	oldLeaf := s.resolveLocked().recordID
	if targetID == "" {
		if err := s.writeHeadLocked(position{}); err != nil {
			return nil, err
		}
		return synthLeafEvent(oldLeaf, ""), nil
	}
	branch, _, rec := s.findRecordLocked(targetID)
	if rec == nil {
		return nil, fmt.Errorf("entry %s not found", targetID)
	}
	if err := s.writeHeadLocked(position{branch, targetID}); err != nil {
		return nil, err
	}
	return synthLeafEvent(oldLeaf, targetID), nil
}

// RewindToParentOf moves HEAD to the parent position of the target record
// (edit path: no message-type validation, the caller checks role first).
// Returns the synthesized v1-shaped leaf event for egress.
func (s *SessionStore) RewindToParentOf(targetID string) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		return nil, fmt.Errorf("edit target is empty")
	}
	branch, idx, rec := s.findRecordLocked(targetID)
	if rec == nil {
		return nil, fmt.Errorf("entry %s not found", targetID)
	}
	oldLeaf := s.resolveLocked().recordID
	pos := s.parentPositionLocked(branch, idx)
	if err := s.writeHeadLocked(pos); err != nil {
		return nil, err
	}
	return synthLeafEvent(oldLeaf, pos.recordID), nil
}

// CopyPathTo copies the record path from the root to targetID into the target
// store's main branch. Record ids are preserved (session-level id space), so the
// returned idMap is the identity mapping (egress protocol compat, ADR-0002).
func (s *SessionStore) CopyPathTo(target *SessionStore, targetID string) (map[string]string, string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		targetID = s.resolveLocked().recordID
	}
	if targetID == "" {
		return nil, "", fmt.Errorf("cannot fork empty session")
	}
	branch, _, rec := s.findRecordLocked(targetID)
	if rec == nil {
		return nil, "", fmt.Errorf("entry %s not found", targetID)
	}
	segs := s.pathSegsLocked(position{branch, targetID})
	if len(segs) == 0 {
		return nil, "", fmt.Errorf("entry %s is not reachable", targetID)
	}
	idMap := make(map[string]string, len(segs))
	target.mu.Lock()
	defer target.mu.Unlock()
	for _, seg := range segs {
		rec := s.records[seg.branch][seg.idx]
		if err := AppendRecordFsync(target.branchPath(mainBranchName), rec); err != nil {
			return nil, "", err
		}
		target.records[mainBranchName] = append(target.records[mainBranchName], rec)
		idMap[rec.ID] = rec.ID
	}
	return idMap, targetID, nil
}

// SetLineage writes fork provenance into the manifest (atomic write).
func (s *SessionStore) SetLineage(lineage *contracts.Lineage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.manifest.Lineage = lineage
	return AtomicWriteJSON(s.manifestPath(), s.manifest)
}

// CreateBranchWithSummary implements rewind+summarize (ADR-0002): the old branch is
// summarized, a new branch file is created with the branch_summary as its first
// record, then the manifest registers the branch and moves HEAD (file → manifest).
// Returns the synthesized leaf event and the branch_summary record id for egress.
func (s *SessionStore) CreateBranchWithSummary(targetID, summary string, details map[string]any) (map[string]any, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	branch, idx, err := s.rewindTargetLocked(targetID)
	if err != nil {
		return nil, "", err
	}
	oldLeaf := s.resolveLocked().recordID
	pos := s.parentPositionLocked(branch, idx)

	name := s.nextBranchNameLocked()
	summaryRec := contracts.Record{
		ID: newRecordID(), Type: contracts.RecordTypeBranchSummary, Timestamp: nowTimestamp(),
		Summary: summary, FromID: oldLeaf, Details: details,
	}
	if err := AppendRecordFsync(s.branchPath(name), summaryRec); err != nil {
		return nil, "", err
	}
	s.manifest.Branches[name] = contracts.BranchEntry{ParentBranch: pos.branch, ParentRecordID: pos.recordID}
	s.manifest.HEAD = contracts.Head{Branch: name}
	if err := AtomicWriteJSON(s.manifestPath(), s.manifest); err != nil {
		return nil, "", err
	}
	s.branchOrder = append(s.branchOrder, name)
	s.records[name] = []contracts.Record{summaryRec}
	return synthLeafEvent(oldLeaf, pos.recordID), summaryRec.ID, nil
}

// --- projections (v1-shaped read surface, AR-005) ---

// legacyEntry converts a typed record to the v1 map shape, injecting the
// synthesized parentId (branch-internal predecessor or registry fork point).
func legacyEntry(rec contracts.Record, parentID any) map[string]any {
	data, _ := json.Marshal(rec)
	var m map[string]any
	_ = json.Unmarshal(data, &m)
	m["parentId"] = parentID
	return m
}

// legacyMessageMap converts a message payload to its v1 map shape (for the
// shared preview/metadata/rewindable helpers that operate on maps).
func legacyMessageMap(payload *contracts.MessagePayload) map[string]any {
	if payload == nil {
		return nil
	}
	data, _ := json.Marshal(payload)
	var m map[string]any
	_ = json.Unmarshal(data, &m)
	return m
}

// parentIDForLocked returns the v1 parentId of records[branch][idx].
func (s *SessionStore) parentIDForLocked(branch string, idx int) any {
	if idx > 0 {
		return s.records[branch][idx-1].ID
	}
	ref := s.manifest.Branches[branch]
	if ref.ParentRecordID != "" {
		return ref.ParentRecordID
	}
	return nil
}

// Entries returns all records across registered branches (registration order)
// in v1 entry shape. Leaf/session_info events no longer exist — HEAD and the
// session name live in the manifest.
func (s *SessionStore) Entries() []map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []map[string]any
	for _, branch := range s.branchOrder {
		for i, rec := range s.records[branch] {
			out = append(out, legacyEntry(rec, s.parentIDForLocked(branch, i)))
		}
	}
	return out
}

// EntryByID returns the v1-shaped entry for id, or nil.
func (s *SessionStore) EntryByID(id string) map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	branch, idx, rec := s.findRecordLocked(id)
	if rec == nil {
		return nil
	}
	return legacyEntry(*rec, s.parentIDForLocked(branch, idx))
}

// LeafID returns the resolved active record id ("" when the session is empty or
// HEAD sits at the branch-start sentinel).
func (s *SessionStore) LeafID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.resolveLocked().recordID
}

// ActiveLeafID is an alias of LeafID (v1 interface parity).
func (s *SessionStore) ActiveLeafID() string { return s.LeafID() }

// ActivePath returns the v1-shaped entries from the session root to the active
// position, crossing branch boundaries at fork points.
func (s *SessionStore) ActivePath() []map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.pathToLocked(s.resolveLocked())
}

// PathToRoot returns the v1-shaped path from the root to the given record.
func (s *SessionStore) PathToRoot(recordID string) []map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	recordID = strings.TrimSpace(recordID)
	if recordID == "" {
		return nil
	}
	branch, _, rec := s.findRecordLocked(recordID)
	if rec == nil {
		return nil
	}
	return s.pathToLocked(position{branch, recordID})
}

// segRec identifies one record on a path walk (branch + index within branch).
type segRec struct {
	branch string
	idx    int
}

// pathSegsLocked walks from pos towards the root across the parentBranch chain,
// returning the segment coordinates in root-to-leaf order.
func (s *SessionStore) pathSegsLocked(pos position) []segRec {
	if pos.branch == "" {
		return nil
	}
	var out []segRec
	current := pos
	seen := make(map[string]bool)
	for current.branch != "" {
		if seen[current.branch] {
			break
		}
		seen[current.branch] = true
		recs := s.records[current.branch]
		upto := -1
		if current.recordID != "" {
			for i := range recs {
				upto = i
				if recs[i].ID == current.recordID {
					break
				}
			}
		}
		var segment []segRec
		for i := 0; i <= upto && i < len(recs); i++ {
			segment = append(segment, segRec{current.branch, i})
		}
		out = append(segment, out...)
		ref := s.manifest.Branches[current.branch]
		if ref.ParentBranch == "" {
			break
		}
		current = position{ref.ParentBranch, ref.ParentRecordID}
	}
	return out
}

// pathToLocked walks from pos towards the root across the parentBranch chain.
func (s *SessionStore) pathToLocked(pos position) []map[string]any {
	segs := s.pathSegsLocked(pos)
	out := make([]map[string]any, 0, len(segs))
	for _, seg := range segs {
		out = append(out, legacyEntry(s.records[seg.branch][seg.idx], s.parentIDForLocked(seg.branch, seg.idx)))
	}
	return out
}

// TreeNodes derives the tree from the branch registry (ADR-0002: 分支内 parentId
// 为前一条 record，分支首条 parentId 为 parentRecordId). Output schema matches v1.
func (s *SessionStore) TreeNodes() []map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	children := make(map[string][]string)
	for _, branch := range s.branchOrder {
		for i, rec := range s.records[branch] {
			if pid, ok := s.parentIDForLocked(branch, i).(string); ok && pid != "" {
				children[pid] = append(children[pid], rec.ID)
			}
		}
	}
	activePos := s.resolveLocked()
	activePathIDs := make(map[string]bool)
	for _, e := range s.pathToLocked(activePos) {
		if id, _ := e["id"].(string); id != "" {
			activePathIDs[id] = true
		}
	}
	var nodes []map[string]any
	for _, branch := range s.branchOrder {
		for i, rec := range s.records[branch] {
			entry := legacyEntry(rec, s.parentIDForLocked(branch, i))
			node := map[string]any{
				"id":         rec.ID,
				"type":       rec.Type,
				"parentId":   entry["parentId"],
				"timestamp":  rec.Timestamp,
				"children":   children[rec.ID],
				"active":     rec.ID == activePos.recordID,
				"activePath": activePathIDs[rec.ID],
				"preview":    previewEntry(entry),
				"metadata":   metadataEntry(entry),
			}
			if msg, ok := entry["message"].(map[string]any); ok {
				if role, _ := msg["role"].(string); role != "" {
					node["role"] = role
				}
				node["rewindable"] = isUserAuthoredTextMessage(msg)
			}
			if rec.Summary != "" {
				node["summary"] = rec.Summary
			}
			nodes = append(nodes, node)
		}
	}
	return nodes
}

// RewindLeafForUserMessage validates a rewind target and returns the id HEAD would
// move to ("" when the target is the first record of the root branch).
// v1 interface parity; prefer RewindToUserMessage which performs the move.
func (s *SessionStore) RewindLeafForUserMessage(targetID string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	branch, idx, err := s.rewindTargetLocked(targetID)
	if err != nil {
		return "", err
	}
	return s.parentPositionLocked(branch, idx).recordID, nil
}

// LatestCompaction returns the v1-shaped latest compaction entry on the active path.
func (s *SessionStore) LatestCompaction() map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return latestCompaction(s.pathToLocked(s.resolveLocked()))
}

// MessagesForContext projects the active path to model-context messages.
func (s *SessionStore) MessagesForContext() ([]contracts.ContextMessage, error) {
	return s.MessagesForContextWithHandoff(relaycompaction.DefaultHandoffTemplate)
}

// MessagesForContextWithHandoff mirrors the v1 projection: latest compaction
// becomes a handoff user message and truncates the path at firstKeptEntryId;
// branch_summary records inject a branch-return summary; aborted empty assistant
// messages are skipped.
func (s *SessionStore) MessagesForContextWithHandoff(handoffTemplate string) ([]contracts.ContextMessage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var msgs []contracts.ContextMessage
	path := s.pathToLocked(s.resolveLocked())
	if compaction := latestCompaction(path); compaction != nil {
		summary, _ := compaction["summary"].(string)
		firstKeptID, _ := compaction["firstKeptEntryId"].(string)
		if strings.TrimSpace(summary) != "" {
			template := handoffTemplateForCompaction(compaction, handoffTemplate)
			msgs = append(msgs, contracts.ContextMessage{
				Role:    "user",
				Content: jsonString(relaycompaction.RenderHandoff(template, summary)),
			})
		}
		if firstKeptID != "" {
			for i, entry := range path {
				id, _ := entry["id"].(string)
				if id == firstKeptID {
					path = path[i:]
					break
				}
			}
		}
	}
	for _, e := range path {
		t, _ := e["type"].(string)
		if t == contracts.KernelEventTypeBranchSummary {
			if summary, _ := e["summary"].(string); strings.TrimSpace(summary) != "" {
				msgs = append(msgs, contracts.ContextMessage{
					Role:    "user",
					Content: jsonString("The following is a summary of a branch that this conversation came back from:\n\n<summary>\n" + strings.TrimSpace(summary) + "\n</summary>"),
				})
			}
			continue
		}
		if t != contracts.KernelEventTypeMessage {
			continue
		}
		msg, _ := e["message"].(map[string]any)
		if msg == nil {
			continue
		}
		role, _ := msg["role"].(string)
		if role == "" {
			continue
		}
		content := msg["content"]
		if content == nil {
			continue
		}
		if role == "assistant" && isEmptyAbortedAssistantMessage(msg, content) {
			continue
		}
		msgs = append(msgs, contracts.ContextMessage{
			Role:    role,
			Content: marshalContent(content),
		})
	}
	return msgs, nil
}

// RuntimeState folds model_change / model_options_change records along the active
// path over base (last model_change wins; options merge per-field non-zero).
func (s *SessionStore) RuntimeState(base contracts.ModelConfig) contracts.ModelConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	state := base
	for _, entry := range s.pathToLocked(s.resolveLocked()) {
		switch entry["type"] {
		case contracts.KernelEventTypeModelChange:
			if model, _ := entry["model"].(string); strings.TrimSpace(model) != "" {
				state.Model = strings.TrimSpace(model)
			}
		case contracts.KernelEventTypeOptionsChange:
			raw, ok := entry["options"].(map[string]any)
			if !ok {
				continue
			}
			data, err := json.Marshal(raw)
			if err != nil {
				continue
			}
			var options contracts.ModelOptions
			if err := json.Unmarshal(data, &options); err != nil {
				continue
			}
			state.Options = mergeModelOptions(state.Options, options)
		}
	}
	return state
}
