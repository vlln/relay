package storage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"relay/internal/contracts"
)

func recMessage(id, role, text string) contracts.Record {
	content, _ := json.Marshal(text)
	return contracts.Record{
		ID:        id,
		Type:      contracts.RecordTypeMessage,
		Timestamp: "2026-07-28T00:00:00Z",
		Message:   &contracts.MessagePayload{Role: role, Content: content},
	}
}

func TestRecordIOAppendAndRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "records", "main.jsonl")
	for _, id := range []string{"r1", "r2", "r3"} {
		if err := AppendRecordFsync(path, recMessage(id, "user", "hello "+id)); err != nil {
			t.Fatalf("append %s: %v", id, err)
		}
	}
	recs, err := ReadRecordsTearSafe(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(recs) != 3 {
		t.Fatalf("expected 3 records, got %d", len(recs))
	}
	for i, id := range []string{"r1", "r2", "r3"} {
		if recs[i].ID != id {
			t.Fatalf("record %d: expected %s, got %s", i, id, recs[i].ID)
		}
	}
}

func TestRecordIOTornTailDiscarded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "main.jsonl")
	if err := AppendRecordFsync(path, recMessage("r1", "user", "ok")); err != nil {
		t.Fatalf("append: %v", err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := f.WriteString(`{"id":"r2","type":"mess`); err != nil {
		t.Fatalf("write torn: %v", err)
	}
	f.Close()
	recs, err := ReadRecordsTearSafe(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(recs) != 1 || recs[0].ID != "r1" {
		t.Fatalf("torn tail should be discarded, got %+v", recs)
	}
}

func TestRecordIOMidCorruptionFatal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "main.jsonl")
	good, _ := json.Marshal(recMessage("r1", "user", "ok"))
	good2, _ := json.Marshal(recMessage("r2", "user", "ok"))
	content := string(good) + "\n{bad json\n" + string(good2) + "\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}
	_, err := ReadRecordsTearSafe(path)
	if err == nil {
		t.Fatalf("mid corruption should be fatal")
	}
	if !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("error should carry line number, got: %v", err)
	}
}

func TestRecordIOUnknownTypeFatal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "main.jsonl")
	line := `{"id":"r1","type":"leaf","timestamp":"t","targetId":"x"}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := ReadRecordsTearSafe(path); err == nil {
		t.Fatalf("unknown record type should be rejected")
	}
}

// --- AC-0001: record 写入与纯净度 ---

func newTestStore(t *testing.T) (*SessionStore, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := NewSessionStore(dir, "sess1", "/tmp/work")
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	return s, dir
}

func readManifestFile(t *testing.T, dir string) contracts.Manifest {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var m contracts.Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("parse manifest: %v", err)
	}
	return m
}

func appendUser(t *testing.T, s *SessionStore, text string) string {
	t.Helper()
	before := s.LeafID()
	if err := s.AppendMessage(map[string]any{"role": "user", "content": text}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	after := s.LeafID()
	if after == "" || after == before {
		t.Fatalf("leaf did not advance: before=%q after=%q", before, after)
	}
	return after
}

func TestStoreV2CreateAndAppend(t *testing.T) {
	s, dir := newTestStore(t)
	manifestBefore, _ := os.ReadFile(filepath.Join(dir, "manifest.json"))

	appendUser(t, s, "hello")

	recs, err := ReadRecordsTearSafe(filepath.Join(dir, "records", "main.jsonl"))
	if err != nil {
		t.Fatalf("read records: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("expected 1 record, got %d", len(recs))
	}
	rec := recs[0]
	if rec.Type != contracts.RecordTypeMessage || rec.Message == nil || rec.Message.Role != "user" {
		t.Fatalf("unexpected record: %+v", rec)
	}

	// AR-004: manifest untouched by message append (HEAD.recordId stays null).
	manifestAfter, _ := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if string(manifestBefore) != string(manifestAfter) {
		t.Fatalf("manifest changed on message append:\n%s\n%s", manifestBefore, manifestAfter)
	}
	m := readManifestFile(t, dir)
	if m.HEAD.Branch != "main" || m.HEAD.RecordID != nil {
		t.Fatalf("HEAD should stay {main, null}, got %+v", m.HEAD)
	}

	// raw line field whitelist: envelope + message only
	raw, _ := os.ReadFile(filepath.Join(dir, "records", "main.jsonl"))
	var line map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &line); err != nil {
		t.Fatalf("parse raw line: %v", err)
	}
	for key := range line {
		switch key {
		case "id", "type", "timestamp", "message":
		default:
			t.Fatalf("unexpected field %q in record line", key)
		}
	}
}

func TestStoreV2RecordPurityAcrossTypes(t *testing.T) {
	s, dir := newTestStore(t)
	appendUser(t, s, "u1")
	if err := s.AppendModelChange("m1", 128000); err != nil {
		t.Fatalf("AppendModelChange: %v", err)
	}
	if err := s.AppendModelOptionsChange(contracts.ModelOptions{MaxTokens: 1024}); err != nil {
		t.Fatalf("AppendModelOptionsChange: %v", err)
	}
	if err := s.AppendCompaction("sum", "x", "m1", 100, 2, map[string]any{"chunks": 1}); err != nil {
		t.Fatalf("AppendCompaction: %v", err)
	}
	// branch_summary only via CreateBranchWithSummary
	if _, _, err := s.CreateBranchWithSummary(s.LeafID(), "", nil); err == nil {
		t.Fatalf("rewind target must be a user message")
	}

	raw, err := os.ReadFile(filepath.Join(dir, "records", "main.jsonl"))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	types := map[string]bool{}
	for _, ln := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(ln), &rec); err != nil {
			t.Fatalf("parse line: %v", err)
		}
		types[rec["type"].(string)] = true
		for _, banned := range []string{"parentId", "targetId", "name"} {
			if _, ok := rec[banned]; ok {
				t.Fatalf("record contains banned key %q: %s", banned, ln)
			}
		}
	}
	want := []string{"message", "model_change", "model_options_change", "compaction"}
	for _, ty := range want {
		if !types[ty] {
			t.Fatalf("missing record type %s in %v", ty, types)
		}
	}
}

func TestStoreV2AppendToRegisteredEmptyBranch(t *testing.T) {
	s, dir := newTestStore(t)
	appendUser(t, s, "u1")

	// Simulate a registered-but-empty branch with HEAD on it (crash window state).
	m := readManifestFile(t, dir)
	m.Branches["b2"] = contracts.BranchEntry{ParentBranch: "main", ParentRecordID: s.LeafID()}
	m.HEAD = contracts.Head{Branch: "b2"}
	if err := AtomicWriteJSON(filepath.Join(dir, "manifest.json"), m); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "records", "b2.jsonl"), nil, 0644); err != nil {
		t.Fatalf("create empty branch: %v", err)
	}

	reopened, err := OpenSessionStore(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	id := appendUser(t, reopened, "u2")
	recs, err := ReadRecordsTearSafe(filepath.Join(dir, "records", "b2.jsonl"))
	if err != nil {
		t.Fatalf("read b2: %v", err)
	}
	if len(recs) != 1 || recs[0].ID != id {
		t.Fatalf("record should land as first line of b2, got %+v", recs)
	}
}

func TestStoreV2ReopenDurability(t *testing.T) {
	s, dir := newTestStore(t)
	ids := make([]string, 0, 4)
	for i := 0; i < 4; i++ {
		ids = append(ids, appendUser(t, s, "msg"))
	}
	reopened, err := OpenSessionStore(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if got := reopened.LeafID(); got != ids[3] {
		t.Fatalf("active position should resolve to last line %s, got %s", ids[3], got)
	}
	path := reopened.ActivePath()
	if len(path) != 4 {
		t.Fatalf("active path should have 4 entries, got %d", len(path))
	}
	for i, id := range ids {
		if got, _ := path[i]["id"].(string); got != id {
			t.Fatalf("path[%d]: expected %s, got %s", i, id, got)
		}
	}
}

// --- AC-0002: rewind / navigate（存储层部分） ---

func TestStoreV2RewindManifestOnly(t *testing.T) {
	s, dir := newTestStore(t)
	u1 := appendUser(t, s, "first")
	u2 := appendUser(t, s, "second")
	appendUser(t, s, "third")

	recordsBefore, _ := os.ReadFile(filepath.Join(dir, "records", "main.jsonl"))
	leaf, err := s.RewindToUserMessage(u2)
	if err != nil {
		t.Fatalf("rewind: %v", err)
	}

	// records zero-written
	recordsAfter, _ := os.ReadFile(filepath.Join(dir, "records", "main.jsonl"))
	if string(recordsBefore) != string(recordsAfter) {
		t.Fatalf("records file must not change on rewind")
	}
	// HEAD moved to parent of u2 = u1
	m := readManifestFile(t, dir)
	if m.HEAD.Branch != "main" || m.HEAD.RecordID == nil || *m.HEAD.RecordID != u1 {
		t.Fatalf("HEAD should be {main, %s}, got %+v", u1, m.HEAD)
	}
	if s.LeafID() != u1 {
		t.Fatalf("leaf should be %s, got %s", u1, s.LeafID())
	}
	// synthesized leaf event shape
	if leaf["type"] != "leaf" || leaf["targetId"] != u1 {
		t.Fatalf("leaf event shape wrong: %+v", leaf)
	}
	if _, banned := leaf["message"]; banned {
		t.Fatalf("leaf event must not carry data: %+v", leaf)
	}
}

func TestStoreV2RewindToFirstMessage(t *testing.T) {
	s, dir := newTestStore(t)
	u1 := appendUser(t, s, "first")
	appendUser(t, s, "second")

	if _, err := s.RewindToUserMessage(u1); err != nil {
		t.Fatalf("rewind: %v", err)
	}
	m := readManifestFile(t, dir)
	if m.HEAD.Branch != "main" || m.HEAD.RecordID == nil || *m.HEAD.RecordID != "" {
		t.Fatalf("HEAD should be {main, \"\"} branch-start sentinel, got %+v", m.HEAD)
	}
	if path := s.ActivePath(); len(path) != 0 {
		t.Fatalf("projection from branch start should be empty, got %d entries", len(path))
	}
	if s.LeafID() != "" {
		t.Fatalf("leaf should be empty at branch start, got %q", s.LeafID())
	}
}

func TestStoreV2RewindErrors(t *testing.T) {
	s, dir := newTestStore(t)
	appendUser(t, s, "u1")
	manifestBefore, _ := os.ReadFile(filepath.Join(dir, "manifest.json"))

	if _, err := s.RewindToUserMessage("nonexistent"); err == nil {
		t.Fatalf("expected not-found error")
	} else if !strings.Contains(err.Error(), "not found") {
		t.Fatalf("error should say not found: %v", err)
	}

	// assistant message is not rewindable
	if err := s.AppendMessage(map[string]any{"role": "assistant", "content": "a1"}); err != nil {
		t.Fatalf("append assistant: %v", err)
	}
	assistantID := s.LeafID()
	if _, err := s.RewindToUserMessage(assistantID); err == nil {
		t.Fatalf("expected not-rewindable error")
	} else if !strings.Contains(err.Error(), "not a rewindable user message") {
		t.Fatalf("error should say not rewindable: %v", err)
	}

	manifestAfter, _ := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if string(manifestBefore) != string(manifestAfter) {
		t.Fatalf("manifest must not change on failed rewind")
	}
}

func TestStoreV2Navigate(t *testing.T) {
	s, dir := newTestStore(t)
	u1 := appendUser(t, s, "first")
	appendUser(t, s, "second")

	recordsBefore, _ := os.ReadFile(filepath.Join(dir, "records", "main.jsonl"))
	leaf, err := s.Navigate(u1)
	if err != nil {
		t.Fatalf("navigate: %v", err)
	}
	recordsAfter, _ := os.ReadFile(filepath.Join(dir, "records", "main.jsonl"))
	if string(recordsBefore) != string(recordsAfter) {
		t.Fatalf("records must not change on navigate")
	}
	if s.LeafID() != u1 {
		t.Fatalf("leaf should be %s, got %s", u1, s.LeafID())
	}
	if leaf["type"] != "leaf" || leaf["targetId"] != u1 {
		t.Fatalf("leaf event shape wrong: %+v", leaf)
	}
	if _, err := s.Navigate("nonexistent"); err == nil {
		t.Fatalf("navigate to missing entry should error")
	}
}

func TestStoreV2CreateBranchWithSummary(t *testing.T) {
	s, dir := newTestStore(t)
	appendUser(t, s, "first")
	u2 := appendUser(t, s, "second")
	oldLeaf := appendUser(t, s, "third")

	leaf, summaryID, err := s.CreateBranchWithSummary(u2, "branch sum", map[string]any{"k": "v"})
	if err != nil {
		t.Fatalf("CreateBranchWithSummary: %v", err)
	}

	m := readManifestFile(t, dir)
	if m.HEAD.Branch == "main" {
		t.Fatalf("HEAD should move to the new branch, got %+v", m.HEAD)
	}
	newBranch := m.HEAD.Branch
	entry, ok := m.Branches[newBranch]
	if !ok {
		t.Fatalf("new branch %s not registered", newBranch)
	}
	// fork point = parent of u2 = first message
	if entry.ParentBranch != "main" || entry.ParentRecordID == "" {
		t.Fatalf("registry fork point wrong: %+v", entry)
	}

	// branch file first record = branch_summary
	recs, err := ReadRecordsTearSafe(filepath.Join(dir, "records", newBranch+".jsonl"))
	if err != nil {
		t.Fatalf("read branch: %v", err)
	}
	if len(recs) != 1 || recs[0].Type != contracts.RecordTypeBranchSummary {
		t.Fatalf("branch file should start with branch_summary, got %+v", recs)
	}
	if recs[0].ID != summaryID || recs[0].Summary != "branch sum" || recs[0].FromID != oldLeaf {
		t.Fatalf("branch_summary payload wrong: %+v", recs[0])
	}
	if leaf["type"] != "leaf" {
		t.Fatalf("leaf event shape wrong: %+v", leaf)
	}
}

// --- AC-0003: 隐式分叉与分支注册 ---

func TestStoreV2ImplicitFork(t *testing.T) {
	s, dir := newTestStore(t)
	u1 := appendUser(t, s, "first")
	u2 := appendUser(t, s, "second")
	appendUser(t, s, "third")

	if _, err := s.RewindToUserMessage(u2); err != nil {
		t.Fatalf("rewind: %v", err)
	}
	mainBefore, _ := os.ReadFile(filepath.Join(dir, "records", "main.jsonl"))

	newID := appendUser(t, s, "replacement")

	m := readManifestFile(t, dir)
	newBranch := m.HEAD.Branch
	if newBranch == "main" {
		t.Fatalf("HEAD should be on the forked branch, got %+v", m.HEAD)
	}
	entry := m.Branches[newBranch]
	if entry.ParentBranch != "main" || entry.ParentRecordID != u1 {
		t.Fatalf("fork point should be {main, %s}, got %+v", u1, entry)
	}
	mainAfter, _ := os.ReadFile(filepath.Join(dir, "records", "main.jsonl"))
	if string(mainBefore) != string(mainAfter) {
		t.Fatalf("old branch file must not change on implicit fork")
	}
	recs, err := ReadRecordsTearSafe(filepath.Join(dir, "records", newBranch+".jsonl"))
	if err != nil {
		t.Fatalf("read new branch: %v", err)
	}
	if len(recs) != 1 || recs[0].ID != newID {
		t.Fatalf("new record should be first line of new branch, got %+v", recs)
	}

	// active path crosses the fork point: u1 → replacement
	path := s.ActivePath()
	if len(path) != 2 {
		t.Fatalf("active path should have 2 entries, got %d", len(path))
	}
	if got, _ := path[0]["id"].(string); got != u1 {
		t.Fatalf("path[0] should be %s, got %s", u1, got)
	}
	if got, _ := path[1]["id"].(string); got != newID {
		t.Fatalf("path[1] should be %s, got %s", newID, got)
	}
	if got, _ := path[1]["parentId"].(string); got != u1 {
		t.Fatalf("branch first record parentId should be fork point %s, got %v", u1, path[1]["parentId"])
	}
}

func TestStoreV2TreeNodes(t *testing.T) {
	s, _ := newTestStore(t)
	u1 := appendUser(t, s, "first")
	u2 := appendUser(t, s, "second")
	appendUser(t, s, "third")
	if _, err := s.RewindToUserMessage(u2); err != nil {
		t.Fatalf("rewind: %v", err)
	}
	repl := appendUser(t, s, "replacement")

	nodes := s.TreeNodes()
	if len(nodes) != 4 {
		t.Fatalf("expected 4 nodes, got %d", len(nodes))
	}
	byID := make(map[string]map[string]any)
	for _, n := range nodes {
		byID[n["id"].(string)] = n
		for _, key := range []string{"id", "type", "parentId", "children", "active", "activePath", "preview", "metadata"} {
			if _, ok := n[key]; !ok {
				t.Fatalf("node missing schema key %q: %+v", key, n)
			}
		}
	}
	// branch first record parentId = fork point
	if got, _ := byID[repl]["parentId"].(string); got != u1 {
		t.Fatalf("replacement parentId should be %s, got %v", u1, byID[repl]["parentId"])
	}
	// u1 has two children: u2 (main) and repl (b2)
	children, _ := byID[u1]["children"].([]string)
	if len(children) != 2 {
		t.Fatalf("u1 should have 2 children, got %v", byID[u1]["children"])
	}
	// active flags
	if byID[repl]["active"] != true || byID[repl]["activePath"] != true {
		t.Fatalf("replacement should be active leaf: %+v", byID[repl])
	}
	if byID[u2]["activePath"] != nil && byID[u2]["activePath"] != false {
		t.Fatalf("u2 should not be on active path: %+v", byID[u2])
	}
	if byID[u1]["rewindable"] != true {
		t.Fatalf("u1 should be rewindable: %+v", byID[u1])
	}
}

func TestStoreV2EmptyBranchRecovery(t *testing.T) {
	s, dir := newTestStore(t)
	u1 := appendUser(t, s, "first")
	appendUser(t, s, "second")

	m := readManifestFile(t, dir)
	m.Branches["b2"] = contracts.BranchEntry{ParentBranch: "main", ParentRecordID: u1}
	m.HEAD = contracts.Head{Branch: "b2"}
	if err := AtomicWriteJSON(filepath.Join(dir, "manifest.json"), m); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "records", "b2.jsonl"), nil, 0644); err != nil {
		t.Fatalf("create b2: %v", err)
	}

	reopened, err := OpenSessionStore(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if got := reopened.LeafID(); got != u1 {
		t.Fatalf("empty branch should resolve to fork point %s, got %s", u1, got)
	}
}

func TestStoreV2OrphanBranchFileIgnored(t *testing.T) {
	s, dir := newTestStore(t)
	appendUser(t, s, "first")
	u2 := appendUser(t, s, "second")

	// orphan: branch file with content but no registry entry
	orphan := contracts.Record{
		ID: "orphan1", Type: contracts.RecordTypeBranchSummary, Timestamp: nowTimestamp(),
		Summary: "orphan", FromID: "x",
	}
	if err := AppendRecordFsync(filepath.Join(dir, "records", "b9.jsonl"), orphan); err != nil {
		t.Fatalf("write orphan: %v", err)
	}

	reopened, err := OpenSessionStore(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if got := reopened.LeafID(); got != u2 {
		t.Fatalf("HEAD must not be hijacked by orphan, leaf=%s", got)
	}
	for _, e := range reopened.Entries() {
		if id, _ := e["id"].(string); id == "orphan1" {
			t.Fatalf("orphan record must not appear in Entries")
		}
	}
	if nodes := reopened.TreeNodes(); len(nodes) != 2 {
		t.Fatalf("orphan must not appear in tree, got %d nodes", len(nodes))
	}
	foundWarning := false
	for _, w := range reopened.Warnings() {
		if strings.Contains(w, "orphan") {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("expected orphan warning, got %v", reopened.Warnings())
	}
	// session remains writable
	appendUser(t, reopened, "third")
}

func TestStoreV2HeadBranchFileMissing(t *testing.T) {
	s, dir := newTestStore(t)
	appendUser(t, s, "first")
	u2 := appendUser(t, s, "second")
	if _, _, err := s.CreateBranchWithSummary(u2, "sum", nil); err != nil {
		t.Fatalf("branch: %v", err)
	}
	m := readManifestFile(t, dir)
	headBranch := m.HEAD.Branch
	if err := os.Remove(filepath.Join(dir, "records", headBranch+".jsonl")); err != nil {
		t.Fatalf("remove head branch: %v", err)
	}
	_, err := OpenSessionStore(dir)
	if err == nil {
		t.Fatalf("missing HEAD branch file should be fatal")
	}
	if !strings.Contains(err.Error(), "main") {
		t.Fatalf("error should list registered branches: %v", err)
	}
}

// --- AC-0005: 模型状态折叠与恢复 ---

func TestStoreV2RuntimeStateAcrossBranches(t *testing.T) {
	s, _ := newTestStore(t)
	appendUser(t, s, "u1")
	if err := s.AppendModelChange("model-main", 128000); err != nil {
		t.Fatalf("model change: %v", err)
	}
	if err := s.AppendModelOptionsChange(contracts.ModelOptions{MaxTokens: 1024, CacheRetention: "1h"}); err != nil {
		t.Fatalf("options change: %v", err)
	}
	u2 := appendUser(t, s, "u2")

	// fold on main sees main's model
	state := s.RuntimeState(contracts.ModelConfig{Model: "base"})
	if state.Model != "model-main" || state.Options.MaxTokens != 1024 || state.Options.CacheRetention != "1h" {
		t.Fatalf("runtime state on main wrong: %+v", state)
	}

	// fork with a model change on the new branch
	if _, _, err := s.CreateBranchWithSummary(u2, "sum", nil); err != nil {
		t.Fatalf("branch: %v", err)
	}
	if err := s.AppendModelChange("model-branch", 64000); err != nil {
		t.Fatalf("model change b2: %v", err)
	}
	state = s.RuntimeState(contracts.ModelConfig{Model: "base"})
	if state.Model != "model-branch" {
		t.Fatalf("runtime state should follow active branch, got %s", state.Model)
	}

	// rewind back on main before the fork: branch's model_change must not fold
	if _, err := s.RewindToUserMessage(u2); err != nil {
		t.Fatalf("rewind: %v", err)
	}
	state = s.RuntimeState(contracts.ModelConfig{Model: "base"})
	if state.Model != "model-main" {
		t.Fatalf("rewound branch state should be excluded, got %s", state.Model)
	}
}

func TestStoreV2HeadNullTakesTail(t *testing.T) {
	s, dir := newTestStore(t)
	appendUser(t, s, "u1")
	u2 := appendUser(t, s, "u2")
	m := readManifestFile(t, dir)
	m.HEAD = contracts.Head{Branch: "main", RecordID: nil}
	if err := AtomicWriteJSON(filepath.Join(dir, "manifest.json"), m); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	reopened, err := OpenSessionStore(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if got := reopened.LeafID(); got != u2 {
		t.Fatalf("null recordId should resolve to last line %s, got %s", u2, got)
	}
}

func TestStoreV2HeadRecordNotFound(t *testing.T) {
	s, dir := newTestStore(t)
	appendUser(t, s, "u1")
	u2 := appendUser(t, s, "u2")
	m := readManifestFile(t, dir)
	bogus := "nosuchid"
	m.HEAD = contracts.Head{Branch: "main", RecordID: &bogus}
	if err := AtomicWriteJSON(filepath.Join(dir, "manifest.json"), m); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	reopened, err := OpenSessionStore(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if got := reopened.LeafID(); got != u2 {
		t.Fatalf("missing recordId should truncate to tail %s, got %s", u2, got)
	}
	found := false
	for _, w := range reopened.Warnings() {
		if strings.Contains(w, "nosuchid") && strings.Contains(w, "truncated") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected truncation warning, got %v", reopened.Warnings())
	}
	// session remains usable
	appendUser(t, reopened, "u3")
}

func TestStoreV2ManifestCorrupted(t *testing.T) {
	s, dir := newTestStore(t)
	appendUser(t, s, "u1")
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{"sessionId": broken`), 0644); err != nil {
		t.Fatalf("corrupt manifest: %v", err)
	}
	if _, err := OpenSessionStore(dir); err == nil {
		t.Fatalf("corrupted manifest should be a parse error")
	} else if !strings.Contains(err.Error(), "parse manifest") {
		t.Fatalf("error should identify manifest parse failure: %v", err)
	}
	// records untouched
	recs, err := ReadRecordsTearSafe(filepath.Join(dir, "records", "main.jsonl"))
	if err != nil || len(recs) != 1 {
		t.Fatalf("records must be untouched, got %v %d", err, len(recs))
	}
}

// --- 上下文投影 parity（MessagesForContext） ---

func TestStoreV2MessagesForContext(t *testing.T) {
	s, _ := newTestStore(t)
	appendUser(t, s, "u1")
	if err := s.AppendMessage(map[string]any{"role": "assistant", "content": "a1"}); err != nil {
		t.Fatalf("append assistant: %v", err)
	}
	// aborted empty assistant message is skipped
	if err := s.AppendMessage(map[string]any{
		"role": "assistant", "content": []any{}, "stopReason": "aborted",
	}); err != nil {
		t.Fatalf("append aborted: %v", err)
	}
	u2 := appendUser(t, s, "u2")
	if _, _, err := s.CreateBranchWithSummary(u2, "branch came back", nil); err != nil {
		t.Fatalf("branch: %v", err)
	}
	appendUser(t, s, "u3")

	msgs, err := s.MessagesForContext()
	if err != nil {
		t.Fatalf("MessagesForContext: %v", err)
	}
	var roles []string
	var sawBranchSummary bool
	for _, m := range msgs {
		roles = append(roles, m.Role)
		if text, ok := m.TextContent(); ok && strings.Contains(text, "branch came back") {
			sawBranchSummary = true
		}
	}
	if !sawBranchSummary {
		t.Fatalf("branch summary should be injected into context: %v", roles)
	}
	// path: u1 → a1 → (aborted skipped) → branch_summary → u3
	if len(msgs) != 4 {
		t.Fatalf("expected 4 context messages, got %d: %v", len(msgs), roles)
	}
}

// --- Plan 03 增量 API ---

func TestStoreV2NavigateEmpty(t *testing.T) {
	s, _ := newTestStore(t)
	appendUser(t, s, "u1")
	appendUser(t, s, "u2")
	leaf, err := s.Navigate("")
	if err != nil {
		t.Fatalf("navigate empty: %v", err)
	}
	if leaf["type"] != "leaf" {
		t.Fatalf("leaf event shape: %+v", leaf)
	}
	if tid, ok := leaf["targetId"]; ok && tid != nil {
		t.Fatalf("empty navigate targetId should be nil, got %v", tid)
	}
	if got := s.LeafID(); got != "" {
		t.Fatalf("leaf should be empty, got %q", got)
	}
	if path := s.ActivePath(); len(path) != 0 {
		t.Fatalf("path should be empty, got %d", len(path))
	}
}

func TestStoreV2RewindToParentOf(t *testing.T) {
	s, _ := newTestStore(t)
	u1 := appendUser(t, s, "first")
	u2 := appendUser(t, s, "second")
	appendUser(t, s, "third")

	leaf, err := s.RewindToParentOf(u2)
	if err != nil {
		t.Fatalf("RewindToParentOf: %v", err)
	}
	if got := s.LeafID(); got != u1 {
		t.Fatalf("HEAD should move to parent %s, got %s", u1, got)
	}
	if leaf["type"] != "leaf" || leaf["targetId"] != u1 {
		t.Fatalf("leaf event shape: %+v", leaf)
	}

	// parent of first record of main = root
	leaf, err = s.RewindToParentOf(u1)
	if err != nil {
		t.Fatalf("RewindToParentOf first: %v", err)
	}
	if got := s.LeafID(); got != "" {
		t.Fatalf("HEAD should be at root, got %q", got)
	}
	if tid, ok := leaf["targetId"]; ok && tid != nil {
		t.Fatalf("root leaf targetId should be nil, got %v", tid)
	}

	if _, err := s.RewindToParentOf("nonexistent"); err == nil {
		t.Fatalf("missing target should error")
	}
}

func TestStoreV2CopyPathTo(t *testing.T) {
	s, dir := newTestStore(t)
	u1 := appendUser(t, s, "first")
	u2 := appendUser(t, s, "second")
	appendUser(t, s, "third")

	// make a branch so source has 2 branches
	if _, err := s.RewindToUserMessage(u2); err != nil {
		t.Fatalf("rewind: %v", err)
	}
	repl := appendUser(t, s, "replacement")

	// fork at u1 (historical position on main): only u1 copied, branch records not copied
	targetDir := t.TempDir()
	target, err := NewSessionStore(targetDir, "sess2", "/tmp")
	if err != nil {
		t.Fatalf("new target: %v", err)
	}
	if err := target.SetLineage(&contracts.Lineage{ParentSession: dir, AtRecordID: u1}); err != nil {
		t.Fatalf("set lineage: %v", err)
	}
	idMap, activeLeaf, err := s.CopyPathTo(target, u1)
	if err != nil {
		t.Fatalf("CopyPathTo: %v", err)
	}
	if activeLeaf != u1 {
		t.Fatalf("active leaf should be %s, got %s", u1, activeLeaf)
	}
	if idMap[u1] != u1 {
		t.Fatalf("idMap should be identity, got %v", idMap)
	}
	recs, err := ReadRecordsTearSafe(filepath.Join(targetDir, "records", "main.jsonl"))
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if len(recs) != 1 || recs[0].ID != u1 {
		t.Fatalf("target should contain exactly the truncated path, got %+v", recs)
	}
	if got := target.LeafID(); got != u1 {
		t.Fatalf("target leaf should resolve to %s, got %s", u1, got)
	}
	// lineage persisted
	m := readManifestFile(t, targetDir)
	if m.Lineage == nil || m.Lineage.AtRecordID != u1 {
		t.Fatalf("lineage missing: %+v", m.Lineage)
	}
	// source untouched
	if got := s.LeafID(); got != repl {
		t.Fatalf("source leaf changed: %s", got)
	}
	_ = u2
}

func TestStoreV2CopyPathEmptySession(t *testing.T) {
	s, _ := newTestStore(t)
	target, _ := NewSessionStore(t.TempDir(), "sess2", "/tmp")
	if _, _, err := s.CopyPathTo(target, ""); err == nil {
		t.Fatalf("fork of empty session should error")
	} else if !strings.Contains(err.Error(), "cannot fork empty session") {
		t.Fatalf("error message: %v", err)
	}
}

// --- 移植自 eventlog_test.go 的行为测试（v1 → v2 语义对齐） ---

func TestStoreV2MessagesForContextAppliesLatestCompaction(t *testing.T) {
	s, _ := newTestStore(t)
	if err := s.AppendMessage(map[string]any{"role": "user", "content": "old"}); err != nil {
		t.Fatalf("AppendMessage old: %v", err)
	}
	if err := s.AppendMessage(map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "middle"}}}); err != nil {
		t.Fatalf("AppendMessage middle: %v", err)
	}
	firstKeptID := s.LeafID()
	if err := s.AppendCompaction("summary", firstKeptID, "summary-model", 12, 2, nil); err != nil {
		t.Fatalf("AppendCompaction: %v", err)
	}
	if err := s.AppendMessage(map[string]any{"role": "user", "content": "new"}); err != nil {
		t.Fatalf("AppendMessage new: %v", err)
	}

	messages, err := s.MessagesForContext()
	if err != nil {
		t.Fatalf("MessagesForContext: %v", err)
	}
	if len(messages) != 3 {
		t.Fatalf("messages = %#v, want 3", messages)
	}
	if messages[0].Role != "user" {
		t.Fatalf("summary message role = %q", messages[0].Role)
	}
	if text, _ := messages[0].TextContent(); text != "The conversation history before this point was compacted into the following summary:\n\n<summary>\nsummary\n</summary>" {
		t.Fatalf("summary message = %#v", messages[0])
	}
	if messages[1].Role != "assistant" {
		t.Fatalf("kept message = %#v", messages[1])
	}
	if messages[2].Role != "user" {
		t.Fatalf("new message role = %q", messages[2].Role)
	}
	if text, _ := messages[2].TextContent(); text != "new" {
		t.Fatalf("new message = %#v", messages[2])
	}
}

func TestStoreV2MessagesForContextUsesPersistedCompactionHandoffTemplate(t *testing.T) {
	s, _ := newTestStore(t)
	if err := s.AppendMessage(map[string]any{"role": "user", "content": "old"}); err != nil {
		t.Fatalf("AppendMessage old: %v", err)
	}
	firstKeptID := s.LeafID()
	if err := s.AppendCompaction("summary", firstKeptID, "summary-model", 12, 1, map[string]any{"handoffTemplate": "HOOK HANDOFF {{summary}}"}); err != nil {
		t.Fatalf("AppendCompaction: %v", err)
	}

	messages, err := s.MessagesForContext()
	if err != nil {
		t.Fatalf("MessagesForContext: %v", err)
	}
	if len(messages) != 2 {
		t.Fatalf("messages = %#v, want 2", messages)
	}
	if text, _ := messages[0].TextContent(); text != "HOOK HANDOFF summary" {
		t.Fatalf("handoff = %#v", messages[0].Content)
	}
}

func TestStoreV2BranchContextUsesActivePath(t *testing.T) {
	s, _ := newTestStore(t)
	if err := s.AppendMessage(map[string]any{"role": "user", "content": "root"}); err != nil {
		t.Fatalf("AppendMessage root: %v", err)
	}
	rootID := s.LeafID()
	if err := s.AppendMessage(map[string]any{"role": "assistant", "content": "first branch"}); err != nil {
		t.Fatalf("AppendMessage first branch: %v", err)
	}
	leafEntry, err := s.Navigate(rootID)
	if err != nil {
		t.Fatalf("Navigate: %v", err)
	}
	if leafEntry["type"] != "leaf" || leafEntry["targetId"] != rootID {
		t.Fatalf("leaf entry = %#v", leafEntry)
	}
	if err := s.AppendMessage(map[string]any{"role": "assistant", "content": "second branch"}); err != nil {
		t.Fatalf("AppendMessage second branch: %v", err)
	}

	messages, err := s.MessagesForContext()
	if err != nil {
		t.Fatalf("MessagesForContext: %v", err)
	}
	if len(messages) != 2 {
		t.Fatalf("messages = %#v, want root + second branch", messages)
	}
	if text, _ := messages[0].TextContent(); text != "root" {
		t.Fatalf("messages[0] = %q", text)
	}
	if text, _ := messages[1].TextContent(); text != "second branch" {
		t.Fatalf("messages = %#v", messages)
	}
	for _, msg := range messages {
		if text, _ := msg.TextContent(); text == "first branch" {
			t.Fatalf("inactive branch leaked into context: %#v", messages)
		}
	}
}

func TestTreeNodesUsesStableSchema(t *testing.T) {
	s, _ := newTestStore(t)
	if err := s.AppendMessage(map[string]any{"role": "user", "content": "hello world"}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	if err := s.AppendMessage(map[string]any{
		"role":       "assistant",
		"content":    []any{map[string]any{"type": "text", "text": "answer"}},
		"model":      "model-a",
		"stopReason": "end_turn",
	}); err != nil {
		t.Fatalf("AppendMessage assistant: %v", err)
	}
	nodes := s.TreeNodes()
	if len(nodes) != 2 {
		t.Fatalf("nodes = %#v, want 2", nodes)
	}
	if nodes[0]["type"] != contracts.KernelEventTypeMessage || nodes[0]["role"] != "user" || nodes[0]["preview"] != "hello world" || nodes[0]["rewindable"] != true {
		t.Fatalf("user node = %#v", nodes[0])
	}
	if _, ok := nodes[0]["message"]; ok {
		t.Fatalf("tree node leaked raw message: %#v", nodes[0])
	}
	if nodes[1]["type"] != contracts.KernelEventTypeMessage || nodes[1]["role"] != "assistant" || nodes[1]["rewindable"] != false {
		t.Fatalf("assistant node = %#v", nodes[1])
	}
}

func TestTreeNodesOnlyUserAuthoredTextIsRewindable(t *testing.T) {
	s, _ := newTestStore(t)
	if err := s.AppendMessage(map[string]any{"role": "user", "content": "hi"}); err != nil {
		t.Fatalf("AppendMessage user: %v", err)
	}
	if err := s.AppendMessage(map[string]any{
		"role": "assistant",
		"content": []any{
			map[string]any{"type": "text", "text": "I'll run ls."},
			map[string]any{"type": "tool_use", "id": "call_1", "name": "pty"},
		},
	}); err != nil {
		t.Fatalf("AppendMessage assistant: %v", err)
	}
	if err := s.AppendMessage(map[string]any{
		"role": "user",
		"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "call_1", "content": "result"},
		},
	}); err != nil {
		t.Fatalf("AppendMessage tool result: %v", err)
	}
	nodes := s.TreeNodes()
	if len(nodes) != 3 {
		t.Fatalf("nodes = %#v", nodes)
	}
	if nodes[0]["type"] != contracts.KernelEventTypeMessage || nodes[0]["rewindable"] != true {
		t.Fatalf("user text should be rewindable: %#v", nodes[0])
	}
	if nodes[1]["role"] != "assistant" || nodes[1]["rewindable"] != false {
		t.Fatalf("assistant should be visible but not rewindable: %#v", nodes[1])
	}
	if nodes[2]["role"] != "user" || nodes[2]["rewindable"] != false {
		t.Fatalf("tool result user message should not be rewindable: %#v", nodes[2])
	}
}

// v2 语义差异：navigate 到分支末尾后 append 不产生新分支（与 v1 SetLeaf 同文件
// 追加等价）；树中没有 leaf 节点行，分支按注册顺序分组。
func TestStoreV2TreeNodesMatchesRewindBranches(t *testing.T) {
	s, _ := newTestStore(t)
	appendTurn := func(text string) (userID string, assistantID string) {
		t.Helper()
		if err := s.AppendMessage(map[string]any{"role": "user", "content": text}); err != nil {
			t.Fatalf("AppendMessage user %q: %v", text, err)
		}
		userID = s.LeafID()
		if err := s.AppendMessage(map[string]any{"role": "assistant", "content": "answer " + text}); err != nil {
			t.Fatalf("AppendMessage assistant %q: %v", text, err)
		}
		assistantID = s.LeafID()
		return userID, assistantID
	}
	rows := func() []string {
		t.Helper()
		var out []string
		for _, node := range s.TreeNodes() {
			parent, _ := node["parentId"].(string)
			role, _ := node["role"].(string)
			active := ""
			if node["active"] == true || node["activePath"] == true {
				active = "+"
			}
			out = append(out, role+":"+parent+":"+active+":"+node["preview"].(string))
		}
		return out
	}

	u1, a1 := appendTurn("1")
	u2, a2 := appendTurn("2")
	if got := rows(); !equalStringSlices(got, []string{
		"user::+:1",
		"assistant:" + u1 + ":+:answer 1",
		"user:" + a1 + ":+:2",
		"assistant:" + u2 + ":+:answer 2",
	}) {
		t.Fatalf("linear tree rows = %#v", got)
	}

	if _, err := s.Navigate(a1); err != nil {
		t.Fatalf("Navigate a1: %v", err)
	}
	ua, aa := appendTurn("a")
	ub, _ := appendTurn("b")
	if got := rows(); !equalStringSlices(got, []string{
		"user::+:1",
		"assistant:" + u1 + ":+:answer 1",
		"user:" + a1 + "::2",
		"assistant:" + u2 + "::answer 2",
		"user:" + a1 + ":+:a",
		"assistant:" + ua + ":+:answer a",
		"user:" + aa + ":+:b",
		"assistant:" + ub + ":+:answer b",
	}) {
		t.Fatalf("rewind branch rows = %#v", got)
	}

	// a2 是 main 末尾：navigate 到末尾 + append 留在 main（不分叉）
	if _, err := s.Navigate(a2); err != nil {
		t.Fatalf("Navigate a2: %v", err)
	}
	u3, _ := appendTurn("3")
	if got := rows(); !equalStringSlices(got, []string{
		"user::+:1",
		"assistant:" + u1 + ":+:answer 1",
		"user:" + a1 + ":+:2",
		"assistant:" + u2 + ":+:answer 2",
		"user:" + a2 + ":+:3",
		"assistant:" + u3 + ":+:answer 3",
		"user:" + a1 + "::a",
		"assistant:" + ua + "::answer a",
		"user:" + aa + "::b",
		"assistant:" + ub + "::answer b",
	}) {
		t.Fatalf("tail navigate rows = %#v", got)
	}

	if _, err := s.Navigate(a1); err != nil {
		t.Fatalf("Navigate a1 again: %v", err)
	}
	uA, _ := appendTurn("A")
	if got := rows(); !equalStringSlices(got, []string{
		"user::+:1",
		"assistant:" + u1 + ":+:answer 1",
		"user:" + a1 + "::2",
		"assistant:" + u2 + "::answer 2",
		"user:" + a2 + "::3",
		"assistant:" + u3 + "::answer 3",
		"user:" + a1 + "::a",
		"assistant:" + ua + "::answer a",
		"user:" + aa + "::b",
		"assistant:" + ub + "::answer b",
		"user:" + a1 + ":+:A",
		"assistant:" + uA + ":+:answer A",
	}) {
		t.Fatalf("second rewind branch rows = %#v", got)
	}
}

func TestStoreV2RuntimeStateMergesOptionsOnActivePath(t *testing.T) {
	s, _ := newTestStore(t)
	temp := 0.2
	base := contracts.ModelConfig{
		Model: "base-model",
		Options: contracts.ModelOptions{
			MaxTokens: 100,
			Sampling:  contracts.Sampling{Temperature: &temp},
		},
	}
	if err := s.AppendMessage(map[string]any{"role": "user", "content": "root"}); err != nil {
		t.Fatalf("AppendMessage root: %v", err)
	}
	rootID := s.LeafID()
	if err := s.AppendModelChange("branch-a-model", 0); err != nil {
		t.Fatalf("AppendModelChange branch a: %v", err)
	}
	if _, err := s.Navigate(rootID); err != nil {
		t.Fatalf("Navigate: %v", err)
	}
	enabled := true
	if err := s.AppendModelOptionsChange(contracts.ModelOptions{
		MaxTokens: 200,
		Reasoning: contracts.Reasoning{
			Enabled:      &enabled,
			Effort:       "high",
			BudgetTokens: 128,
		},
	}); err != nil {
		t.Fatalf("AppendModelOptionsChange: %v", err)
	}
	state := s.RuntimeState(base)
	if state.Model != "base-model" {
		t.Fatalf("model = %q, want base-model from active path", state.Model)
	}
	if state.Options.MaxTokens != 200 || state.Options.Reasoning.Enabled == nil || !*state.Options.Reasoning.Enabled || state.Options.Reasoning.Effort != "high" {
		t.Fatalf("options = %#v", state.Options)
	}
	if state.Options.Sampling.Temperature == nil || *state.Options.Sampling.Temperature != temp {
		t.Fatalf("base sampling not preserved: %#v", state.Options.Sampling)
	}
}

func equalStringSlices(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}
