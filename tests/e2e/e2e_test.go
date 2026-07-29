package e2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ── Shared scenario helpers ─────────────────────────────────────────────

// treeNodes issues a tree request and returns the parsed nodes of its tree
// frame. The tree frame itself is the sync point: unlike other control
// ingress types, the tree case emits no trailing ready frame.
func treeNodes(t *testing.T, client *rpcClient) []map[string]any {
	t.Helper()
	id := client.send(map[string]any{"type": "tree"})
	for {
		frame := client.readFrame()
		frameID, _ := frame["id"].(string)
		if frame["type"] == "tree" && frameID == id {
			rawNodes, ok := frame["nodes"].([]any)
			if !ok {
				t.Fatalf("tree frame has no nodes array: %v", frame)
			}
			var nodes []map[string]any
			for _, raw := range rawNodes {
				node, _ := raw.(map[string]any)
				if node == nil {
					t.Fatalf("tree node is not an object: %v", raw)
				}
				nodes = append(nodes, node)
			}
			return nodes
		}
	}
}

// userMessageIDs returns the ids of user-authored message nodes in tree order.
func userMessageIDs(nodes []map[string]any) []string {
	var ids []string
	for _, node := range nodes {
		if role, _ := node["role"].(string); role == "user" {
			if id, _ := node["id"].(string); id != "" {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// frameTypesWithID returns the type sequence of frames carrying request id.
func frameTypesWithID(frames []map[string]any, id string) []string {
	var types []string
	for _, frame := range frames {
		if frameID, _ := frame["id"].(string); frameID == id {
			if typ, _ := frame["type"].(string); typ != "" {
				types = append(types, typ)
			}
		}
	}
	return types
}

// findFrameWithID returns the first frame of the given type carrying request id.
func findFrameWithID(frames []map[string]any, frameType, id string) map[string]any {
	for _, frame := range frames {
		frameID, _ := frame["id"].(string)
		if frame["type"] == frameType && frameID == id {
			return frame
		}
	}
	return nil
}

func prompt(t *testing.T, client *rpcClient, content string) {
	t.Helper()
	client.waitSync(client.send(map[string]any{"type": "prompt", "content": content}))
}

// assertStringsEqual fails when got does not equal want element-wise.
func assertStringsEqual(t *testing.T, what string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s = %v, want %v", what, got, want)
		}
	}
}

// ── Record purity (AC-0001) ─────────────────────────────────────────────

// recordPayloadKeys lists the allowed payload keys per record type, on top of
// the common envelope {id, type, timestamp} (contracts.Record JSON tags).
var recordPayloadKeys = map[string][]string{
	"message":              {"message"},
	"compaction":           {"summary", "firstKeptEntryId", "tokensBefore", "messageCountBefore", "fromId", "details", "model"},
	"branch_summary":       {"summary", "fromId", "details"},
	"model_change":         {"model", "contextWindow"},
	"model_options_change": {"options"},
}

// recordForbiddenKeys are pointer/state keys that must never be persisted in
// records/*.jsonl (they live in manifest.json or are synthesized on read).
var recordForbiddenKeys = []string{"parentId", "targetId", "name"}

func assertRecordPurity(t *testing.T, records []map[string]any) {
	t.Helper()
	for i, record := range records {
		recordType, _ := record["type"].(string)
		allowed, ok := recordPayloadKeys[recordType]
		if !ok {
			t.Fatalf("record %d has non-whitelisted type %q: %v", i, recordType, record)
		}
		if id, _ := record["id"].(string); id == "" {
			t.Fatalf("record %d missing id: %v", i, record)
		}
		if ts, _ := record["timestamp"].(string); ts == "" {
			t.Fatalf("record %d missing timestamp: %v", i, record)
		}
		for _, key := range recordForbiddenKeys {
			if _, present := record[key]; present {
				t.Fatalf("record %d persists forbidden key %q: %v", i, key, record)
			}
		}
		for key := range record {
			if key == "id" || key == "type" || key == "timestamp" {
				continue
			}
			ok := false
			for _, k := range allowed {
				if k == key {
					ok = true
					break
				}
			}
			if !ok {
				t.Fatalf("record %d (type %q) has unexpected key %q: %v", i, recordType, key, record)
			}
		}
	}
}

func recordIDs(records []map[string]any) []string {
	var ids []string
	for _, record := range records {
		id, _ := record["id"].(string)
		ids = append(ids, id)
	}
	return ids
}

// ── AC-0001: session lifecycle and record purity ────────────────────────

func TestE2ESessionLifecycleAndRecordPurity(t *testing.T) {
	env := newE2EEnv(t, "reply one")
	client := env.start(t, "--agent", "base")
	client.waitStartup()

	prompt(t, client, "hello relay")

	sessionDir := filepath.Join(env.sessionsRoot, client.sessionID)
	records := readRecordsFile(t, sessionDir, "main")
	if len(records) < 2 {
		t.Fatalf("records/main.jsonl has %d records after one turn, want >= 2", len(records))
	}
	assertRecordPurity(t, records)

	// The first two records of a fresh session are the user prompt and the
	// assistant reply.
	first := records[0]
	if first["type"] != "message" {
		t.Fatalf("first record type = %v, want message", first["type"])
	}
	msg, _ := first["message"].(map[string]any)
	if msg == nil || msg["role"] != "user" {
		t.Fatalf("first record is not the user message: %v", first)
	}

	manifest := readManifest(t, sessionDir)
	head, _ := manifest["HEAD"].(map[string]any)
	if head == nil {
		t.Fatalf("manifest missing HEAD: %v", manifest)
	}
	if head["branch"] != "main" {
		t.Fatalf("HEAD.branch = %v, want main", head["branch"])
	}
	// HEAD.recordId is tri-state; at the branch tail it must be JSON null or
	// absent — appends never persist a recordId pointer.
	if value, present := head["recordId"]; present && value != nil {
		t.Fatalf("HEAD.recordId = %v after append, want null/absent", value)
	}

	client.close()
}

// ── AC-0002: rewind, navigate, edit ─────────────────────────────────────

func TestE2ERewindNavigateEdit(t *testing.T) {
	env := newE2EEnv(t, "reply one", "reply two")
	client := env.start(t, "--agent", "base")
	client.waitStartup()

	prompt(t, client, "first question")
	prompt(t, client, "second question")

	sessionDir := filepath.Join(env.sessionsRoot, client.sessionID)
	mainPath := filepath.Join(sessionDir, "records", "main.jsonl")
	bytesBefore := readFileBytes(t, mainPath)

	nodes := treeNodes(t, client)
	userIDs := userMessageIDs(nodes)
	if len(userIDs) != 2 {
		t.Fatalf("user message nodes = %v, want 2", userIDs)
	}
	lastID, _ := nodes[len(nodes)-1]["id"].(string)
	if lastID == "" {
		t.Fatalf("last tree node has no id: %v", nodes[len(nodes)-1])
	}

	// Plain rewind to the first user message: HEAD moves to the branch start,
	// a leaf frame is emitted, and the branch file is untouched (rewind is a
	// manifest-only write).
	rewindID := client.send(map[string]any{"type": "rewind", "targetId": userIDs[0]})
	rewindFrames := client.waitSync(rewindID)
	if findFrameWithID(rewindFrames, "leaf", rewindID) == nil {
		t.Fatalf("rewind emitted no leaf frame: %v", frameTypesWithID(rewindFrames, rewindID))
	}
	if bytesAfter := readFileBytes(t, mainPath); !bytes.Equal(bytesBefore, bytesAfter) {
		t.Fatalf("records/main.jsonl changed across plain rewind")
	}
	manifest := readManifest(t, sessionDir)
	head, _ := manifest["HEAD"].(map[string]any)
	if recordID, present := head["recordId"]; !present || recordID != "" {
		t.Fatalf("HEAD.recordId = %v after rewind to first user message, want empty string (branch start)", head["recordId"])
	}

	// Navigate back to the tail: leaf frame points at the target record.
	navID := client.send(map[string]any{"type": "navigate", "targetId": lastID})
	navFrames := client.waitSync(navID)
	leaf := findFrameWithID(navFrames, "leaf", navID)
	if leaf == nil {
		t.Fatalf("navigate emitted no leaf frame: %v", frameTypesWithID(navFrames, navID))
	}
	if leaf["targetId"] != lastID {
		t.Fatalf("navigate leaf targetId = %v, want %s", leaf["targetId"], lastID)
	}

	// Edit the second user message: egress edit frame echoes the original content.
	editID := client.send(map[string]any{"type": "edit", "targetId": userIDs[1], "content": "rewritten question"})
	editFrames := client.waitSync(editID)
	edit := findFrameWithID(editFrames, "edit", editID)
	if edit == nil {
		t.Fatalf("edit emitted no edit frame: %v", frameTypesWithID(editFrames, editID))
	}
	if edit["entryId"] != userIDs[1] {
		t.Fatalf("edit frame entryId = %v, want %s", edit["entryId"], userIDs[1])
	}
	if edit["content"] != "second question" {
		t.Fatalf("edit frame content = %v, want original %q", edit["content"], "second question")
	}

	client.close()
}

// ── AC-0003: implicit fork after rewind ─────────────────────────────────

func TestE2EImplicitForkAfterRewind(t *testing.T) {
	env := newE2EEnv(t, "reply one", "reply two", "reply three")
	client := env.start(t, "--agent", "base")
	client.waitStartup()

	prompt(t, client, "first question")
	prompt(t, client, "second question")

	nodes := treeNodes(t, client)
	userIDs := userMessageIDs(nodes)
	if len(userIDs) != 2 {
		t.Fatalf("user message nodes = %v, want 2", userIDs)
	}
	// HEAD after rewinding to the second user message is its parent record;
	// that position becomes the fork point of the implicit branch.
	var forkPointID string
	for _, node := range nodes {
		if id, _ := node["id"].(string); id == userIDs[1] {
			forkPointID, _ = node["parentId"].(string)
		}
	}
	if forkPointID == "" {
		t.Fatalf("second user message has no parentId: %v", nodes)
	}

	// Rewind mid-branch, then append: the store must implicitly fork.
	client.waitSync(client.send(map[string]any{"type": "rewind", "targetId": userIDs[1]}))
	prompt(t, client, "after rewind")

	sessionDir := filepath.Join(env.sessionsRoot, client.sessionID)
	branches := listBranchFiles(t, sessionDir)
	if len(branches) != 2 {
		t.Fatalf("branch files = %v, want 2 (main + implicit fork)", branches)
	}

	manifest := readManifest(t, sessionDir)
	registered, _ := manifest["branches"].(map[string]any)
	if len(registered) != 2 {
		t.Fatalf("manifest branches = %v, want 2 entries", registered)
	}
	head, _ := manifest["HEAD"].(map[string]any)
	newBranch, _ := head["branch"].(string)
	if newBranch == "" || newBranch == "main" {
		t.Fatalf("HEAD.branch = %q after implicit fork, want a new branch", newBranch)
	}
	entry, _ := registered[newBranch].(map[string]any)
	if entry == nil {
		t.Fatalf("manifest has no registry entry for new branch %q: %v", newBranch, registered)
	}
	if entry["parentBranch"] != "main" {
		t.Fatalf("new branch parentBranch = %v, want main", entry["parentBranch"])
	}
	if entry["parentRecordId"] != forkPointID {
		t.Fatalf("new branch parentRecordId = %v, want %s", entry["parentRecordId"], forkPointID)
	}

	// The tree must expose the branch structure: the fork point node now has
	// two children (the rewound-away user message on main and the new prompt).
	forkNodes := treeNodes(t, client)
	var forkPointNode map[string]any
	newUserIDs := userMessageIDs(forkNodes)
	for _, node := range forkNodes {
		if id, _ := node["id"].(string); id == forkPointID {
			forkPointNode = node
		}
	}
	if forkPointNode == nil {
		t.Fatalf("fork point node %s missing from tree", forkPointID)
	}
	children, _ := forkPointNode["children"].([]any)
	if len(children) < 2 {
		t.Fatalf("fork point children = %v, want >= 2 (branch structure)", children)
	}
	if len(newUserIDs) != 3 {
		t.Fatalf("user message nodes after fork = %v, want 3", newUserIDs)
	}

	client.close()
}

// ── AC-0004: explicit session fork ──────────────────────────────────────

func TestE2EFork(t *testing.T) {
	env := newE2EEnv(t, "reply one")
	client := env.start(t, "--agent", "base")
	client.waitStartup()

	prompt(t, client, "fork me")

	sourceDir := filepath.Join(env.sessionsRoot, client.sessionID)
	sourceRecordsPath := filepath.Join(sourceDir, "records", "main.jsonl")
	sourceManifestPath := filepath.Join(sourceDir, "manifest.json")
	recordsBefore := readFileBytes(t, sourceRecordsPath)
	manifestBefore := readFileBytes(t, sourceManifestPath)

	nodes := treeNodes(t, client)
	leafID, _ := nodes[len(nodes)-1]["id"].(string)
	if leafID == "" {
		t.Fatalf("last tree node has no id: %v", nodes[len(nodes)-1])
	}

	forkID := client.send(map[string]any{"type": "fork"})
	forkFrames := client.waitSync(forkID)
	fork := findFrameWithID(forkFrames, "fork", forkID)
	if fork == nil {
		t.Fatalf("fork request emitted no fork frame: %v", frameTypesWithID(forkFrames, forkID))
	}

	// idMap is the identity mapping (record ids are session-level and preserved).
	rawIDMap, _ := fork["idMap"].(map[string]any)
	if len(rawIDMap) != 2 {
		t.Fatalf("fork idMap = %v, want 2 identity entries", rawIDMap)
	}
	for oldID, newID := range rawIDMap {
		if oldID != newID {
			t.Fatalf("fork idMap[%q] = %v, want identity", oldID, newID)
		}
	}

	newSessionID, _ := fork["newSessionId"].(string)
	if newSessionID == "" || newSessionID == client.sessionID {
		t.Fatalf("fork newSessionId = %q, want a fresh id", newSessionID)
	}
	if fork["sourceEntryId"] != leafID {
		t.Fatalf("fork sourceEntryId = %v, want active leaf %s", fork["sourceEntryId"], leafID)
	}
	if fork["activeLeafId"] != leafID {
		t.Fatalf("fork activeLeafId = %v, want %s", fork["activeLeafId"], leafID)
	}

	// The new session holds the source active path, record ids identical.
	newDir := filepath.Join(env.sessionsRoot, newSessionID)
	if info, err := os.Stat(newDir); err != nil || !info.IsDir() {
		t.Fatalf("fork session dir missing: %v", err)
	}
	sourceIDs := recordIDs(readRecordsFile(t, sourceDir, "main"))
	newIDs := recordIDs(readRecordsFile(t, newDir, "main"))
	assertStringsEqual(t, "fork record id sequence", newIDs, sourceIDs)

	// Lineage records the fork provenance.
	newManifest := readManifest(t, newDir)
	lineage, _ := newManifest["lineage"].(map[string]any)
	if lineage == nil {
		t.Fatalf("fork manifest missing lineage: %v", newManifest)
	}
	parentSession, _ := lineage["parentSession"].(string)
	if filepath.Base(parentSession) != client.sessionID {
		t.Fatalf("lineage.parentSession = %q, want source session %s", parentSession, client.sessionID)
	}
	if lineage["atRecordId"] != leafID {
		t.Fatalf("lineage.atRecordId = %v, want fork point %s", lineage["atRecordId"], leafID)
	}

	// Forking is read-only for the source session.
	if !bytes.Equal(readFileBytes(t, sourceRecordsPath), recordsBefore) {
		t.Fatalf("source records/main.jsonl changed across fork")
	}
	if !bytes.Equal(readFileBytes(t, sourceManifestPath), manifestBefore) {
		t.Fatalf("source manifest.json changed across fork")
	}

	client.close()
}

// ── AC-0005: configure persistence and session resume ───────────────────

func TestE2EConfigureAndResume(t *testing.T) {
	env := newE2EEnv(t, "reply one")
	client := env.start(t, "--agent", "base")
	client.waitStartup()
	sessionID := client.sessionID

	prompt(t, client, "remember this")

	configID := client.send(map[string]any{
		"type":    "configure",
		"options": map[string]any{"maxTokens": 1234},
	})
	configFrames := client.waitSync(configID)
	if findFrameWithID(configFrames, "model_options_change", configID) == nil {
		t.Fatalf("configure emitted no model_options_change frame: %v", frameTypesWithID(configFrames, configID))
	}

	sessionDir := filepath.Join(env.sessionsRoot, sessionID)
	records := readRecordsFile(t, sessionDir, "main")
	last := records[len(records)-1]
	if last["type"] != "model_options_change" {
		t.Fatalf("last record type = %v, want model_options_change", last["type"])
	}
	options, _ := last["options"].(map[string]any)
	if options["maxTokens"] != float64(1234) {
		t.Fatalf("persisted options.maxTokens = %v, want 1234", options["maxTokens"])
	}
	assertRecordPurity(t, records)
	client.close()

	// Resume the persisted session in a fresh process.
	resumed := env.start(t, "--session", sessionID)
	resumed.waitStartup()
	if resumed.sessionID != sessionID {
		t.Fatalf("resumed session id = %q, want %q", resumed.sessionID, sessionID)
	}

	histID := resumed.send(map[string]any{"type": "history", "offset": 0, "limit": 100})
	histFrames := resumed.waitSync(histID)
	batch := findFrameWithID(histFrames, "history_batch", histID)
	if batch == nil {
		t.Fatalf("history request emitted no history_batch frame")
	}
	if batch["total"] != float64(3) {
		t.Fatalf("history total = %v, want 3 (user, assistant, model_options_change)", batch["total"])
	}
	var messages, optionsChanges int
	for _, frame := range histFrames {
		switch frame["type"] {
		case "message":
			messages++
		case "model_options_change":
			optionsChanges++
		}
	}
	if messages != 2 || optionsChanges != 1 {
		t.Fatalf("resumed history frames: %d messages, %d options changes; want 2 and 1", messages, optionsChanges)
	}

	resumed.close()
}

// ── AC-0006: egress protocol shape and legacy layout rejection ──────────

func TestE2EProtocolShapeAndLegacyReject(t *testing.T) {
	env := newE2EEnv(t, "reply one", "branch summary text")
	client := env.start(t, "--agent", "base")
	client.waitStartup()

	prompt(t, client, "question to rewind")

	nodes := treeNodes(t, client)
	userIDs := userMessageIDs(nodes)
	if len(userIDs) != 1 {
		t.Fatalf("user message nodes = %v, want 1", userIDs)
	}

	// rewind(summarize=true): the abandoned tail is summarized by the model,
	// a new branch starts with a branch_summary record.
	rewindID := client.send(map[string]any{"type": "rewind", "targetId": userIDs[0], "summarize": true})
	rewindFrames := client.waitSync(rewindID)
	assertStringsEqual(t, "rewind(summarize) frame sequence",
		frameTypesWithID(rewindFrames, rewindID),
		[]string{"leaf", "branch_summary", "tree", "ready"})
	summary := findFrameWithID(rewindFrames, "branch_summary", rewindID)
	if summary["summary"] != "branch summary text" {
		t.Fatalf("branch_summary.summary = %v, want stub text", summary["summary"])
	}

	// navigate to the branch start (empty target).
	navID := client.send(map[string]any{"type": "navigate", "targetId": ""})
	assertStringsEqual(t, "navigate frame sequence",
		frameTypesWithID(client.waitSync(navID), navID),
		[]string{"leaf", "tree", "ready"})

	// session_info sets the session name.
	infoID := client.send(map[string]any{"type": "session_info", "name": "e2e-session"})
	infoFrames := client.waitSync(infoID)
	assertStringsEqual(t, "session_info frame sequence",
		frameTypesWithID(infoFrames, infoID),
		[]string{"session_info", "ready"})
	if frame := findFrameWithID(infoFrames, "session_info", infoID); frame["name"] != "e2e-session" {
		t.Fatalf("session_info frame name = %v, want e2e-session", frame["name"])
	}

	// configure with a model change.
	configID := client.send(map[string]any{"type": "configure", "model": "reasoning-large"})
	configFrames := client.waitSync(configID)
	assertStringsEqual(t, "configure frame sequence",
		frameTypesWithID(configFrames, configID),
		[]string{"model_change", "ready"})
	if frame := findFrameWithID(configFrames, "model_change", configID); frame["model"] != "reasoning-large" {
		t.Fatalf("model_change frame model = %v, want reasoning-large", frame["model"])
	}

	client.close()

	// A legacy layout session (session.json version=2 + events.jsonl) must be
	// rejected at startup with a layout version error.
	legacyDir := filepath.Join(env.sessionsRoot, "legacy")
	if err := os.MkdirAll(legacyDir, 0755); err != nil {
		t.Fatalf("mkdir legacy session: %v", err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "session.json"),
		[]byte(`{"version":2,"effectiveProfileHash":"hash123"}`), 0644); err != nil {
		t.Fatalf("write legacy session.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "events.jsonl"), []byte("{}\n"), 0644); err != nil {
		t.Fatalf("write legacy events.jsonl: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), frameTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, relayBin, "--mode", "rpc", "--session", "legacy")
	cmd.Env = append(os.Environ(),
		"RELAY_HOME="+env.home,
		"RELAY_E2E_API_KEY=dummy",
	)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		t.Fatalf("relay accepted legacy layout session; stderr: %s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "unsupported session layout version") {
		t.Fatalf("stderr = %q, want it to contain %q", stderr.String(), "unsupported session layout version")
	}
}
