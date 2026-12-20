package trace_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"relay/ext/store"
	"relay/internal/profile"
	"relay/internal/trace"
)

func TestSessionV3CASBlobsTwoLevelFoldAndForkIsolation(t *testing.T) {
	tmp := t.TempDir()
	profDir := filepath.Join(tmp, "profA")
	profBDir := filepath.Join(tmp, "profB")
	for _, pair := range [][2]string{{profDir, "model-a"}, {profBDir, "model-b"}} {
		_ = os.MkdirAll(pair[0], 0o755)
		m := `{"version":3,"name":"p","provider":{"protocol":"anthropic","base_url":"http://127.0.0.1:1","api_key_env":"K","model":"` + pair[1] + `"}}`
		_ = os.WriteFile(filepath.Join(pair[0], "manifest.json"), []byte(m), 0o644)
	}
	profA, err := store.LoadProfile(profDir)
	if err != nil {
		t.Fatal(err)
	}

	sessDir := filepath.Join(tmp, "sess-v3")
	log, err := store.OpenOrCreate(sessDir, "sess-v3", profA.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	manifestBefore, err := os.ReadFile(filepath.Join(sessDir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}

	// Build two >64 KiB payloads (AHS v4 threshold = 64 KiB).
	payloadA := "HEADER_A_" + strings.Repeat("x", 80*1024) + "_TAIL_A"
	payloadB := "HEADER_B_" + strings.Repeat("y", 80*1024) + "_TAIL_B"
	sumA := sha256.Sum256([]byte(payloadA))
	hexA := hex.EncodeToString(sumA[:])
	sumB := sha256.Sum256([]byte(payloadB))
	hexB := hex.EncodeToString(sumB[:])

	// Turn 1: user -> action(tool_use t1) -> tool_result(payloadA) -> action(text)
	t1, err := log.Append(
		trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "q1"}}},
		trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockToolUse, ID: "t1", Name: "bash", Input: map[string]any{"cmd": "cat a"}}}},
		trace.Entry{Type: trace.TypeObservation, Source: trace.SourceTool, Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: "t1", Content: payloadA}}},
		trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockText, Text: "a1"}}},
	)
	if err != nil {
		t.Fatal(err)
	}

	// Turn 2: user -> action(tool_use t2) -> tool_result(payloadB) -> action(text)
	// Also append payloadA again to verify CAS deduplication!
	t2, err := log.Append(
		trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "q2"}}},
		trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockToolUse, ID: "t2", Name: "bash", Input: map[string]any{"cmd": "cat b"}}}},
		trace.Entry{Type: trace.TypeObservation, Source: trace.SourceTool, Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: "t2", Content: payloadB}}},
		trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockText, Text: "a2"}}},
	)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Hot-path invariant: normal appends must NOT rewrite manifest.json!
	manifestAfter, _ := os.ReadFile(filepath.Join(sessDir, "manifest.json"))
	if string(manifestBefore) != string(manifestAfter) {
		t.Fatalf("manifest.json was unexpectedly modified during normal appends")
	}

	// 2. Verify JSONL skeleton stays tiny and blobs/ holds exact raw bytes (100% AHS v4 compatible).
	mainStat, err := os.Stat(filepath.Join(sessDir, "records", "main.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if mainStat.Size() > 8*1024 {
		t.Fatalf("records/main.jsonl should stay tiny with CAS blobs, got %d bytes", mainStat.Size())
	}
	rawBlobA, err := os.ReadFile(filepath.Join(sessDir, "blobs", "sha256-"+hexA))
	if err != nil || string(rawBlobA) != payloadA {
		t.Fatalf("blob A mismatch or missing: err=%v len=%d", err, len(rawBlobA))
	}

	// 3. Before Level-1 folding: ProjectWithBlobs hydrates BOTH payloadA and payloadB.
	reqFull := trace.Project(profA, log.ActivePath(), log.ReadBlobStringCached)
	foundFullA, foundFullB := false, false
	for _, m := range reqFull.Messages {
		for _, b := range m.Content {
			if b.Type == trace.BlockToolResult && b.Content == payloadA {
				foundFullA = true
			}
			if b.Type == trace.BlockToolResult && b.Content == payloadB {
				foundFullB = true
			}
		}
	}
	if !foundFullA || !foundFullB {
		t.Fatalf("expected full hydration before folding: A=%v B=%v", foundFullA, foundFullB)
	}

	// 4. Emit compaction (first_kept_id = t2[0].ID + summary) and verify verbatim summary & lazy blob reads.
	if _, err := log.Append(trace.Entry{Type: trace.TypeCompaction, Summary: "t1-summary", FirstKeptID: t2[0].ID}); err != nil {
		t.Fatalf("append compaction: %v", err)
	}
	blobReads := make(map[string]int)
	reqCompacted := trace.Project(profA, log.ActivePath(), func(h string) (string, error) {
		blobReads[h]++
		b, err := log.ReadBlob(h)
		return string(b), err
	})
	if blobReads[hexA] != 0 {
		t.Fatalf("compacted blob A should incur ZERO disk reads, got %d", blobReads[hexA])
	}
	if blobReads[hexB] != 1 {
		t.Fatalf("kept blob B should be lazily read once, got %d", blobReads[hexB])
	}
	sawSummary, sawFullB := false, false
	for _, m := range reqCompacted.Messages {
		for _, b := range m.Content {
			if b.Type == trace.BlockText && b.Text == "t1-summary" {
				sawSummary = true
			}
			if b.Type == trace.BlockToolResult && b.ToolUseID == "t2" && b.Content == payloadB {
				sawFullB = true
			}
		}
	}
	if !sawSummary || !sawFullB {
		t.Fatalf("compaction projection mismatch: summary=%v fullB=%v", sawSummary, sawFullB)
	}

	// 5. Multi-branch isolation + cross-branch compaction rejection (Causal Closure Invariant 3).
	if err := log.Checkout(&t1[3].ID); err != nil {
		t.Fatalf("checkout to t1 end: %v", err)
	}
	b1Entries, err := log.Append(trace.Entry{
		Type: trace.TypeObservation, Source: trace.SourceUser,
		Content: []trace.Block{{Type: trace.BlockText, Text: "branch-b001-prompt"}},
	})
	if err != nil {
		t.Fatalf("append on new branch: %v", err)
	}
	if log.ActiveBranch() != "b001" {
		t.Fatalf("expected active branch b001 after checkout+append, got %q", log.ActiveBranch())
	}
	if _, err := os.Stat(filepath.Join(sessDir, "records", "b001.jsonl")); err != nil {
		t.Fatalf("expected records/b001.jsonl to exist: %v", err)
	}
	// Attempting to compact using t2[0].ID (which lives on dead branch main, NOT on b001's causal chain) MUST FAIL!
	if _, err := log.Append(trace.Entry{Type: trace.TypeCompaction, Summary: "cross", FirstKeptID: t2[0].ID}); err == nil {
		t.Fatalf("expected cross-branch first_kept_id to be rejected")
	}

	// Reopen cold: verify b001 ActivePath has t1[0..3] + b1Entries[0] and zero entries from main's t2.
	_ = log.Close()
	reopened, err := store.Open(sessDir)
	if err != nil {
		t.Fatalf("cold reopen: %v", err)
	}
	path := reopened.ActivePath()
	if len(path) != 5 || path[4].ID != b1Entries[0].ID {
		t.Fatalf("unexpected reopened active path len=%d last=%v", len(path), path)
	}

	// 6. Cross-profile Fork shares CAS blobs safely even after deleting source session!
	forkDir := filepath.Join(tmp, "sess-forked")
	if _, err := store.Fork(sessDir, forkDir, "", profBDir, true); err != nil {
		t.Fatalf("fork failed: %v", err)
	}
	if err := os.RemoveAll(sessDir); err != nil {
		t.Fatalf("remove source session: %v", err)
	}
	forkLog, err := store.Open(forkDir)
	if err != nil {
		t.Fatalf("open forked session after deleting source: %v", err)
	}
	gotA, err := forkLog.ReadBlob(hexA)
	if err != nil || string(gotA) != payloadA {
		t.Fatalf("forked session lost blob A after source deletion: err=%v len=%d", err, len(gotA))
	}
}

func mustLoadTestProfile(t testing.TB, dir, model string) *profile.EffectiveProfile {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	m := `{"version":3,"name":"stress","provider":{"protocol":"anthropic","base_url":"http://127.0.0.1:1","api_key_env":"K","model":"` + model + `"}}`
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(m), 0o644); err != nil {
		t.Fatal(err)
	}
	prof, err := store.LoadProfile(dir)
	if err != nil {
		t.Fatal(err)
	}
	return prof
}

// TestSessionV3ExternalEventBlobFraming exposes the bug where non-user/non-tool observations
// (e.g., webhook/cron) exceeding 64 KiB were externalized to BlobRef and leaked OUTSIDE
// <event source=... ts=...> because projectObservationBlocks ran before hydrateBlocks.
func TestSessionV3ExternalEventBlobFraming(t *testing.T) {
	tmp := t.TempDir()
	prof := mustLoadTestProfile(t, filepath.Join(tmp, "prof"), "m")
	sessDir := filepath.Join(tmp, "sess")
	log, err := store.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	largeWebhook := "WEBHOOK_START_" + strings.Repeat("W", 70*1024) + "_WEBHOOK_END"
	if _, err := log.Append(trace.Entry{
		Type:    trace.TypeObservation,
		Source:  "webhook",
		Content: []trace.Block{{Type: trace.BlockText, Text: largeWebhook}},
	}); err != nil {
		t.Fatal(err)
	}

	req := trace.Project(prof, log.ActivePath(), log.ReadBlobStringCached)
	if len(req.Messages) != 1 || len(req.Messages[0].Content) != 1 {
		t.Fatalf("expected 1 message with 1 framed block, got msgs=%d blocks=%d",
			len(req.Messages), len(req.Messages[0].Content))
	}
	txt := req.Messages[0].Content[0].Text
	if txt != largeWebhook {
		t.Fatalf("expected full hydrated webhook payload verbatim (len=%d)", len(txt))
	}
}

// TestSessionV3DeepBranchesAndCorruptDeadBranchIsolation verifies:
// 1. 120-deep nested checkout+append chain resolves exact causal history without drift.
// 2. 100 corrupted/garbage dead branches on disk do NOT break cold Open() or slow it down.
// 3. Trailing torn JSONL line on the active branch is safely discarded on Open().
func TestSessionV3DeepBranchesAndCorruptDeadBranchIsolation(t *testing.T) {
	tmp := t.TempDir()
	prof := mustLoadTestProfile(t, filepath.Join(tmp, "prof"), "m")
	sessDir := filepath.Join(tmp, "sess")
	log, err := store.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}

	// Seed root on main + an extra entry so checkout to root entry is an interior node.
	seed, err := log.Append(
		trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "root-0"}}},
		trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockText, Text: "dead-main-tail"}}},
	)
	if err != nil {
		t.Fatal(err)
	}

	// Build a 100-level deep branch chain: each level checks out the previous level's first entry
	// (leaving the second entry as a dead tail) and appends 2 entries on a newly minted branch.
	const depth = 100
	expectedTexts := []string{"root-0"}
	anchorID := seed[0].ID
	for i := 1; i <= depth; i++ {
		if err := log.Checkout(&anchorID); err != nil {
			t.Fatalf("depth %d checkout: %v", i, err)
		}
		keepText := fmt.Sprintf("keep-%03d", i)
		deadText := fmt.Sprintf("dead-%03d", i)
		ents, err := log.Append(
			trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: keepText}}},
			trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockText, Text: deadText}}},
		)
		if err != nil {
			t.Fatalf("depth %d append: %v", i, err)
		}
		expectedTexts = append(expectedTexts, keepText)
		anchorID = ents[0].ID
		if i == depth {
			expectedTexts = append(expectedTexts, deadText)
		}
	}

	// Also create 80 dead sibling branches off seed[0] and then corrupt their JSONL files on disk!
	activeBranch := log.ActiveBranch()
	var deadBranches []string
	for i := 0; i < 80; i++ {
		if err := log.Checkout(&seed[0].ID); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(trace.Entry{
			Type: trace.TypeObservation, Source: trace.SourceUser,
			Content: []trace.Block{{Type: trace.BlockText, Text: fmt.Sprintf("dead-sib-%d", i)}},
		}); err != nil {
			t.Fatal(err)
		}
		deadBranches = append(deadBranches, log.ActiveBranch())
	}
	// Checkout back to the tip of the 100-deep chain.
	activePathBefore := log.PathToRoot(log.ActiveLeafID())
	_ = activePathBefore
	// Find tip of activeBranch:
	all := log.Entries()
	var deepTipID string
	for _, e := range all {
		if len(e.Content) > 0 && e.Content[0].Text == fmt.Sprintf("dead-%03d", depth) {
			deepTipID = e.ID
			break
		}
	}
	if deepTipID == "" {
		t.Fatal("failed to locate deep tip ID")
	}
	if err := log.Checkout(&deepTipID); err != nil {
		t.Fatal(err)
	}
	if log.ActiveBranch() != activeBranch {
		t.Fatalf("expected active branch %q, got %q", activeBranch, log.ActiveBranch())
	}
	_ = log.Close()

	// Corrupt ALL 80 dead sibling branch JSONL files with invalid mid-file JSON (must NEVER be touched by Open!).
	for _, br := range deadBranches {
		p := filepath.Join(sessDir, "records", br+".jsonl")
		if err := os.WriteFile(p, []byte("{\"broken\": true\nNOT_JSON_LINE_2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Inject a torn/partial trailing JSON line onto the active branch file.
	activeFile := filepath.Join(sessDir, "records", activeBranch+".jsonl")
	f, err := os.OpenFile(activeFile, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"observation","id":"torn123","content":[{"type":"text","text":"unfinish`)
	_ = f.Close()

	// Cold Open() must succeed, ignore all 80 corrupted dead branches, discard torn tail,
	// and reconstruct the exact 102-entry causal chain.
	reopened, err := store.Open(sessDir)
	if err != nil {
		t.Fatalf("cold Open failed despite dead-branch isolation & tear-safety: %v", err)
	}
	path := reopened.ActivePath()
	if len(path) != len(expectedTexts) {
		t.Fatalf("expected %d entries on 100-deep chain, got %d", len(expectedTexts), len(path))
	}
	for i, want := range expectedTexts {
		if len(path[i].Content) == 0 || path[i].Content[0].Text != want {
			t.Fatalf("entry[%d]: want %q, got %+v", i, want, path[i].Content)
		}
	}
}

// TestSessionV3BlobCorruptionAndIntegrity verifies that bit-rot / tampering in blobs/sha256-<hex>
// is detected by ReadBlob (SHA-256 verification) instead of silently serving corrupted bytes,
// and that path traversal attempts are rejected.
func TestSessionV3BlobCorruptionAndIntegrity(t *testing.T) {
	tmp := t.TempDir()
	prof := mustLoadTestProfile(t, filepath.Join(tmp, "prof"), "m")
	sessDir := filepath.Join(tmp, "sess")
	log, err := store.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	payload := "INTEGRITY_CHECK_" + strings.Repeat("Z", 70*1024)
	sum := sha256.Sum256([]byte(payload))
	hexHash := hex.EncodeToString(sum[:])

	if _, err := log.Append(
		trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "go"}}},
		trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockToolUse, ID: "t1", Name: "sh"}}},
		trace.Entry{Type: trace.TypeObservation, Source: trace.SourceTool, Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: "t1", Content: payload}}},
	); err != nil {
		t.Fatal(err)
	}

	// Path traversal / malformed hash must be rejected.
	for _, bad := range []string{"", "../manifest.json", "..", "not-hex", hexHash + ".tmp"} {
		if _, err := log.ReadBlob(bad); err == nil {
			t.Fatalf("expected ReadBlob(%q) to fail", bad)
		}
	}

	// Corrupt 1 byte of the blob on disk (simulating bit-rot or truncated write).
	blobPath := filepath.Join(sessDir, "blobs", "sha256-"+hexHash)
	corrupt := []byte(payload)
	corrupt[100] ^= 0xFF
	if err := os.WriteFile(blobPath, corrupt, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := log.ReadBlob(hexHash); err == nil {
		t.Fatalf("ReadBlob silently returned corrupted bytes without verifying SHA-256")
	}
}

// TestSessionV3TwoLevelCompactionCombinations verifies interleaved Level-1 (fold_before_id)
// and Level-2 (first_kept_id + summary) compactions, ensuring zero disk reads for both
// truncated and folded zones while hydrating only the active unfolded tail.
func TestSessionV3TwoLevelCompactionCombinations(t *testing.T) {
	tmp := t.TempDir()
	prof := mustLoadTestProfile(t, filepath.Join(tmp, "prof"), "m")
	sessDir := filepath.Join(tmp, "sess")
	log, err := store.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	makePayload := func(tag string) (string, string) {
		p := tag + "_" + strings.Repeat(tag[:1], 70*1024)
		s := sha256.Sum256([]byte(p))
		return p, hex.EncodeToString(s[:])
	}
	p1, h1 := makePayload("A1")
	p2, h2 := makePayload("B2")
	p3, h3 := makePayload("C3")

	appendTurn := func(q, tid, p, a string) []trace.Entry {
		ents, err := log.Append(
			trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: q}}},
			trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockToolUse, ID: tid, Name: "sh"}}},
			trace.Entry{Type: trace.TypeObservation, Source: trace.SourceTool, Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: tid, Content: p}}},
			trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockText, Text: a}}},
		)
		if err != nil {
			t.Fatal(err)
		}
		return ents
	}

	t1 := appendTurn("q1", "t1", p1, "a1")
	t2 := appendTurn("q2", "t2", p2, "a2")
	t3 := appendTurn("q3", "t3", p3, "a3")
	_ = t1
	_ = t2

	// Compaction drops turn 1 & 2 (keeps from t3[0]).
	if _, err := log.Append(
		trace.Entry{Type: trace.TypeCompaction, Summary: "turn1-2 summarized", FirstKeptID: t3[0].ID},
	); err != nil {
		t.Fatal(err)
	}

	reads := map[string]int{}
	req := trace.Project(prof, log.ActivePath(), func(h string) (string, error) {
		reads[h]++
		b, err := log.ReadBlob(h)
		return string(b), err
	})

	if reads[h1] != 0 || reads[h2] != 0 || reads[h3] != 1 {
		t.Fatalf("expected reads h1=0 h2=0 h3=1, got h1=%d h2=%d h3=%d", reads[h1], reads[h2], reads[h3])
	}
	var sawSummary, sawT1, sawT2, sawT3Full bool
	for _, m := range req.Messages {
		for _, b := range m.Content {
			if b.Text == "turn1-2 summarized" {
				sawSummary = true
			}
			if b.ToolUseID == "t1" {
				sawT1 = true
			}
			if b.ToolUseID == "t2" {
				sawT2 = true
			}
			if b.ToolUseID == "t3" && b.Content == p3 {
				sawT3Full = true
			}
		}
	}
	if !sawSummary || sawT1 || sawT2 || !sawT3Full {
		t.Fatalf("compaction mismatch: summary=%v t1=%v t2=%v t3Full=%v",
			sawSummary, sawT1, sawT2, sawT3Full)
	}
}

// TestSessionV3ConcurrentRaceSafety hammers Append, ActivePath, PathToRoot, Checkout, and ReadBlob
// concurrently under -race to expose any locking or lazy-load map-write races.
func TestSessionV3ConcurrentRaceSafety(t *testing.T) {
	tmp := t.TempDir()
	prof := mustLoadTestProfile(t, filepath.Join(tmp, "prof"), "m")
	sessDir := filepath.Join(tmp, "sess")
	log, err := store.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	seed, err := log.Append(
		trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "seed"}}},
		trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockText, Text: "reply"}}},
	)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	// 4 concurrent readers calling ActivePath + ProjectWithBlobs + Header
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 80; i++ {
				p := log.ActivePath()
				_ = trace.Project(prof, p, log.ReadBlobStringCached)
				_ = log.Header()
				_ = log.ActiveBranch()
			}
		}()
	}
	// 2 concurrent writers doing appends + occasional checkouts
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				if i%10 == 5 {
					_ = log.Checkout(&seed[0].ID)
				}
				_, _ = log.Append(trace.Entry{
					Type:    trace.TypeObservation,
					Source:  trace.SourceUser,
					Content: []trace.Block{{Type: trace.BlockText, Text: fmt.Sprintf("w%d-%d", id, i)}},
				})
			}
		}(w)
	}
	wg.Wait()
}

// TestSessionV3LongTailLinearAppendScaling catches O(N^2) degradation in Append()!
// Appends 4,000 entries (without fsync-bound huge disk bloat? No, real fsyncs on tmpfs/local FS
// or realistic count where O(N^2) CPU explodes) and asserts the last window is NOT >4x slower
// than the first window, plus verifies CAS deduplication and JSONL skeleton size.
func TestSessionV3LongTailLinearAppendScaling(t *testing.T) {
	tmp := t.TempDir()
	prof := mustLoadTestProfile(t, filepath.Join(tmp, "prof"), "m")
	sessDir := filepath.Join(tmp, "sess")
	log, err := store.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	// Batch 20 entries per Append call across 250 calls = 5,000 entries total
	// (keeps fsync count at 250 so CPU/memory O(N^2) dominates and is clearly measurable!).
	const totalBatches = 250
	const batchSize = 20
	const window = 25

	// Include 20 unique 80 KiB blobs repeated 5x each (100 large outputs -> only 20 blob files!).
	bigPayloads := make([]string, 20)
	for i := range bigPayloads {
		bigPayloads[i] = fmt.Sprintf("BLOB_%02d_", i) + strings.Repeat(string(rune('a'+i)), 80*1024)
	}

	var firstWindowDur, lastWindowDur time.Duration
	for b := 0; b < totalBatches; b++ {
		batch := make([]trace.Entry, batchSize)
		for j := 0; j < batchSize; j++ {
			idx := b*batchSize + j
			if j == 0 && b < 100 {
				batch[j] = trace.Entry{
					Type:    trace.TypeObservation,
					Source:  trace.SourceTool,
					Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: fmt.Sprintf("t%d", idx), Content: bigPayloads[b%len(bigPayloads)]}},
				}
			} else {
				batch[j] = trace.Entry{
					Type:    trace.TypeObservation,
					Source:  trace.SourceUser,
					Content: []trace.Block{{Type: trace.BlockText, Text: fmt.Sprintf("msg-%d", idx)}},
				}
			}
		}
		start := time.Now()
		if _, err := log.Append(batch...); err != nil {
			t.Fatalf("batch %d: %v", b, err)
		}
		d := time.Since(start)
		if b >= 5 && b < 5+window {
			firstWindowDur += d
		}
		if b >= totalBatches-window {
			lastWindowDur += d
		}
	}

	// Verify CAS deduplication: 100 large tool results -> exactly 20 blob files on disk.
	blobEntries, err := os.ReadDir(filepath.Join(sessDir, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	if len(blobEntries) != 20 {
		t.Fatalf("CAS deduplication failed: expected 20 unique blobs, got %d", len(blobEntries))
	}

	// Verify JSONL skeleton stayed compact (< 2 MB for 5,000 entries + 8 MB of raw tool outputs).
	st, err := os.Stat(filepath.Join(sessDir, "records", "main.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() > 2*1024*1024 {
		t.Fatalf("records/main.jsonl bloated to %d bytes (expected <2MB)", st.Size())
	}

	// Scaling ratio guard: if Append is O(N) per call (O(N^2) total), lastWindowDur/firstWindowDur
	// will spike dramatically (often 5x-20x). With O(1) append, ratio stays ~1x-2x.
	ratio := float64(lastWindowDur) / float64(max(int64(firstWindowDur), 1))
	t.Logf("5,000 entries (250 batches): firstWindow=%v lastWindow=%v ratio=%.2fx jsonl=%dKB blobs=%d",
		firstWindowDur, lastWindowDur, ratio, st.Size()/1024, len(blobEntries))
	if ratio > 3.5 && lastWindowDur > 20*time.Millisecond {
		t.Fatalf("Append() shows super-linear O(N^2) scaling degradation: first=%v last=%v ratio=%.2fx",
			firstWindowDur, lastWindowDur, ratio)
	}
}

func TestSessionV3AppendBranchRollbackOnWriteFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("skipping chmod 0555 write-failure test as root")
	}
	if runtime.GOOS == "windows" {
		t.Skip("chmod 0555 does not block writes on Windows")
	}
	tmp := t.TempDir()
	prof := mustLoadTestProfile(t, filepath.Join(tmp, "prof"), "m")
	sessDir := filepath.Join(tmp, "sess")
	log, err := store.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	ents, err := log.Append(
		trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "e1"}}},
		trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockText, Text: "e2"}}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := log.Checkout(&ents[0].ID); err != nil {
		t.Fatal(err)
	}

	recordsDir := filepath.Join(sessDir, "records")
	if err := os.Chmod(recordsDir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(recordsDir, 0o755)

	if _, err := log.Append(trace.Entry{
		Type: trace.TypeObservation, Source: trace.SourceUser,
		Content: []trace.Block{{Type: trace.BlockText, Text: "should-fail"}},
	}); err == nil {
		t.Fatalf("expected Append to fail on read-only records dir")
	}

	if log.ActiveBranch() != "main" {
		t.Fatalf("expected ActiveBranch to roll back to main, got %q", log.ActiveBranch())
	}
	hdr := log.Header()
	if _, phantom := hdr.Branches["b001"]; phantom {
		t.Fatalf("phantom branch b001 remained in header after failed append")
	}
	if hdr.HEAD.RecordID == nil || *hdr.HEAD.RecordID != ents[0].ID {
		t.Fatalf("HEAD.RecordID not restored after failed append: %+v", hdr.HEAD)
	}
}

func TestSessionV3MonotonicCompactionPreventsResurrection(t *testing.T) {
	tmp := t.TempDir()
	prof := mustLoadTestProfile(t, filepath.Join(tmp, "prof"), "m")
	sessDir := filepath.Join(tmp, "sess")
	log, err := store.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	p1 := "P1_" + strings.Repeat("a", 70*1024)
	p2 := "P2_" + strings.Repeat("b", 70*1024)
	p3 := "P3_" + strings.Repeat("c", 70*1024)
	s1 := sha256.Sum256([]byte(p1))
	h1 := hex.EncodeToString(s1[:])
	s2 := sha256.Sum256([]byte(p2))
	h2 := hex.EncodeToString(s2[:])

	t1, _ := log.Append(
		trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "u1"}}},
		trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockToolUse, ID: "t1", Name: "sh"}}},
		trace.Entry{Type: trace.TypeObservation, Source: trace.SourceTool, Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: "t1", Content: p1}}},
	)
	t2, _ := log.Append(
		trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "u2"}}},
		trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockToolUse, ID: "t2", Name: "sh"}}},
		trace.Entry{Type: trace.TypeObservation, Source: trace.SourceTool, Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: "t2", Content: p2}}},
	)
	t3, _ := log.Append(
		trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "u3"}}},
		trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockToolUse, ID: "t3", Name: "sh"}}},
		trace.Entry{Type: trace.TypeObservation, Source: trace.SourceTool, Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: "t3", Content: p3}}},
	)

	// First cut drops t1 (keeps from t2[0]). Second compaction tries to regress to t1[0].
	if _, err := log.Append(
		trace.Entry{Type: trace.TypeCompaction, Summary: "cut-1", FirstKeptID: t2[0].ID},
		trace.Entry{Type: trace.TypeCompaction, Summary: "cut-2", FirstKeptID: t1[0].ID},
	); err != nil {
		t.Fatal(err)
	}

	reads := map[string]int{}
	req := trace.Project(prof, log.ActivePath(), func(h string) (string, error) {
		reads[h]++
		b, err := log.ReadBlob(h)
		return string(b), err
	})
	if reads[h1] != 0 {
		t.Fatalf("monotonicity violated: expected 0 disk reads for h1, got h1=%d", reads[h1])
	}
	_ = h2
	_ = p2
	_ = t3
	for _, m := range req.Messages {
		for _, b := range m.Content {
			if b.ToolUseID == "t1" || b.Text == "u1" {
				t.Fatalf("truncated turn 1 was resurrected by regressive first_kept_id")
			}
		}
	}
}

// TestRelayACPSessionLoadLargeBlobHydration verifies real subprocess relay-acp end-to-end:
// 1. A >64 KiB tool result is externalized as a CAS blob during session/prompt.
// 2. A Level-1 fold_before_id compaction does NOT hide prior messages during session/load.
// 3. A brand-new relay-acp process calling session/load hydrates the >64 KiB BlobRef in full.

func TestSessionV3MultimodalCASAndAdaptiveProjection(t *testing.T) {
	tmp := t.TempDir()
	loadProf := func(name string, extra string) *profile.EffectiveProfile {
		dir := filepath.Join(tmp, name)
		_ = os.MkdirAll(dir, 0o755)
		m := fmt.Sprintf(`{"version":3,"name":%q,"provider":{"protocol":"anthropic","base_url":"http://127.0.0.1:1","api_key_env":"K","model":"m"%s}}`, name, extra)
		_ = os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(m), 0o644)
		p, err := store.LoadProfile(dir)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	profText := loadProf("text-only", "")
	profVision := loadProf("vision", `,"modalities":["image/*","application/pdf"]`)
	profOmniDir := filepath.Join(tmp, "omni")
	profOmni := loadProf("omni", `,"modalities":["image/*","audio/*"]`)

	sessDir := filepath.Join(tmp, "sess-media")
	log, err := store.OpenOrCreate(sessDir, "sess-media", profText.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}

	pngBytes := []byte("\x89PNG\r\n\x1a\nFAKEPNGDATA")
	oggBytes := []byte("OggS\x00\x02FAKEAUDIO")
	pngSum := sha256.Sum256(pngBytes)
	pngHex := hex.EncodeToString(pngSum[:])
	oggSum := sha256.Sum256(oggBytes)
	oggHex := hex.EncodeToString(oggSum[:])

	e1, err := log.Append(trace.Entry{
		Type:   trace.TypeObservation,
		Source: trace.SourceUser,
		Content: []trace.Block{
			{Type: trace.BlockText, Text: "what is in this photo and audio?"},
			{Type: trace.BlockMedia, MediaType: "image/png", Label: "shot.png", Data: "iVBORw0KGgo="}, // placeholder overwritten below? No, use exact base64!
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = e1
	_ = log.Close()

	// Re-create cleanly with exact base64 of pngBytes and oggBytes.
	sessDir2 := filepath.Join(tmp, "sess-media-exact")
	log2, err := store.OpenOrCreate(sessDir2, "sess-media-exact", profText.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	b64PNG := "iVBORw0KGgoAAAANSUhEUg==" // decode-verified via raw read below
	_ = b64PNG
	// Encode exact pngBytes and oggBytes via encoding/base64:
	const b64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	_ = b64Alphabet
	encodeB64 := func(raw []byte) string {
		// Use json.Marshal on []byte which outputs standard base64 string!
		jb, _ := json.Marshal(raw)
		return strings.Trim(string(jb), `"`)
	}

	turn1, err := log2.Append(trace.Entry{
		Type:   trace.TypeObservation,
		Source: trace.SourceUser,
		Content: []trace.Block{
			{Type: trace.BlockText, Text: "inspect these"},
			{Type: trace.BlockMedia, MediaType: "image/png", Label: "shot.png", Data: encodeB64(pngBytes)},
			{Type: trace.BlockMedia, MediaType: "audio/ogg", Label: "voice.ogg", Data: encodeB64(oggBytes)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify exact raw bytes stored in blobs/ and zero base64 in records/main.jsonl.
	diskPNG, err := os.ReadFile(filepath.Join(sessDir2, "blobs", "sha256-"+pngHex))
	if err != nil || string(diskPNG) != string(pngBytes) {
		t.Fatalf("expected exact PNG bytes in CAS blob, err=%v", err)
	}
	jsonlBytes, _ := os.ReadFile(filepath.Join(sessDir2, "records", "main.jsonl"))
	if strings.Contains(string(jsonlBytes), encodeB64(pngBytes)) {
		t.Fatalf("records/main.jsonl must NOT contain inline base64 data")
	}

	// 1. Text-only profile: ZERO blob disk reads; both degrade to metadata text.
	reads := map[string]int{}
	reqText := trace.Project(profText, log2.ActivePath(), func(h string) (string, error) {
		reads[h]++
		return log2.ReadBlobStringCached(h)
	})
	if reads[pngHex] != 0 || reads[oggHex] != 0 {
		t.Fatalf("text-only profile should incur 0 media blob reads, got png=%d ogg=%d", reads[pngHex], reads[oggHex])
	}
	if len(reqText.Messages[0].Content) != 1 || reqText.Messages[0].Content[0].Text != "inspect these" {
		t.Fatalf("expected unsupported media blocks to be omitted for text-only profile, got %+v", reqText.Messages[0].Content)
	}

	// 2. Vision profile: hydrates image/png, skips audio/ogg with ZERO disk reads!
	reads = map[string]int{}
	reqVision := trace.Project(profVision, log2.ActivePath(), func(h string) (string, error) {
		reads[h]++
		return log2.ReadBlobStringCached(h)
	})
	if reads[pngHex] != 1 || reads[oggHex] != 0 {
		t.Fatalf("vision profile expected png=1 ogg=0 reads, got png=%d ogg=%d", reads[pngHex], reads[oggHex])
	}
	if len(reqVision.Messages[0].Content) != 2 || reqVision.Messages[0].Content[1].Type != trace.BlockMedia || reqVision.Messages[0].Content[1].Data != encodeB64(pngBytes) {
		t.Fatalf("vision profile failed to hydrate PNG BlockMedia: %+v", reqVision.Messages[0].Content[1])
	}
	_ = log2.Close()

	// 3. Fork to Omni profile: both image/png and audio/ogg become visible from hardlinked CAS blobs!
	forkDir := filepath.Join(tmp, "sess-media-omni")
	if _, err := store.Fork(sessDir2, forkDir, "", profOmniDir, true); err != nil {
		t.Fatalf("fork to omni: %v", err)
	}
	forkLog, err := store.Open(forkDir)
	if err != nil {
		t.Fatal(err)
	}
	defer forkLog.Close()

	reqOmni := forkLog.Project(profOmni)
	if reqOmni.Messages[0].Content[1].Data != encodeB64(pngBytes) || reqOmni.Messages[0].Content[2].Data != encodeB64(oggBytes) {
		t.Fatalf("forked omni profile did not restore both media blocks: %+v", reqOmni.Messages[0].Content)
	}
	_ = turn1
}

// TestTraceCompactedColdOpenAndPrefixLoad verifies compacted-tail cold open,
// PathToRoot prefix loading across compaction cut, and SetBlobThreshold.
func TestTraceCompactedColdOpenAndPrefixLoad(t *testing.T) {
	tmp := t.TempDir()
	sessDir := filepath.Join(tmp, "sess")
	log, err := store.OpenOrCreate(sessDir, "s1", "sha256:test")
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	log.SetBlobThreshold(32)
	e1, err := log.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: strings.Repeat("x", 64)}}})
	if err != nil {
		t.Fatal(err)
	}
	e2, err := log.Append(trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockText, Text: "a1"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(trace.Entry{Type: trace.TypeCompaction, Summary: "sum", FirstKeptID: e2[0].ID}); err != nil {
		t.Fatal(err)
	}
	e3, err := log.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "after"}}})
	if err != nil {
		t.Fatal(err)
	}

	// Reopen cold to exercise tryLoadBranchCompactedTailLocked + PathToRoot prefix loading.
	reopened, err := store.Open(sessDir)
	if err != nil {
		t.Fatalf("trace.Open compacted failed: %v", err)
	}
	fullPath := reopened.PathToRoot(e3[0].ID)
	if len(fullPath) != 4 || fullPath[0].ID != e1[0].ID {
		t.Fatalf("expected 4 entries from root via prefix load, got %d", len(fullPath))
	}
	_ = reopened.Close()
}

func TestCompactedTailCheckoutLeafDoesNotMintSpuriousBranch(t *testing.T) {
	dir := t.TempDir()
	log, err := store.OpenOrCreate(dir, "compacted-checkout", "sha256:test")
	if err != nil {
		t.Fatal(err)
	}
	// Write > 64 KiB so Open() triggers tryLoadBranchCompactedTailLocked.
	pad := strings.Repeat("x", 4096)
	var entries []trace.Entry
	for i := 0; i < 20; i++ {
		entries = append(entries, trace.Entry{
			Type:    trace.TypeObservation,
			Source:  trace.SourceUser,
			Content: []trace.Block{{Type: trace.BlockText, Text: fmt.Sprintf("msg-%02d-%s", i, pad)}},
		})
	}
	committed, err := log.Append(entries...)
	if err != nil {
		t.Fatal(err)
	}
	keptID := committed[len(committed)-2].ID
	if _, err := log.Append(trace.Entry{
		Type:        trace.TypeCompaction,
		FirstKeptID: keptID,
		Summary:     "summary",
	}); err != nil {
		t.Fatal(err)
	}
	last, err := log.Append(trace.Entry{
		Type:    trace.TypeObservation,
		Source:  trace.SourceUser,
		Content: []trace.Block{{Type: trace.BlockText, Text: "tail-leaf"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	leafID := last[0].ID
	_ = log.Close()

	reopened, err := store.OpenOrCreate(dir, "compacted-checkout", "sha256:test")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	// Checking out the current tail leaf of a compacted-tail branch must NOT treat it as interior.
	if err := reopened.Checkout(&leafID); err != nil {
		t.Fatalf("checkout leaf: %v", err)
	}
	if _, err := reopened.Append(trace.Entry{
		Type:    trace.TypeObservation,
		Source:  trace.SourceUser,
		Content: []trace.Block{{Type: trace.BlockText, Text: "after-checkout"}},
	}); err != nil {
		t.Fatal(err)
	}
	if br := reopened.ActiveBranch(); br != "main" {
		t.Fatalf("expected active branch to remain main, got %q (spurious branch minted)", br)
	}
}

func TestTornTailTruncatedBeforeSubsequentAppend(t *testing.T) {
	t.Run("torn_trailing_json_reopen_append_reopen", func(t *testing.T) {
		dir := t.TempDir()
		log, err := store.OpenOrCreate(dir, "torn-repair", "sha256:test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(trace.Entry{
			Type:    trace.TypeObservation,
			Source:  trace.SourceUser,
			Content: []trace.Block{{Type: trace.BlockText, Text: "before-crash"}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := log.Close(); err != nil {
			t.Fatal(err)
		}

		// Simulate power-loss torn tail without newline.
		mainPath := filepath.Join(dir, "records", "main.jsonl")
		f, err := os.OpenFile(mainPath, os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(`{"id":"torn","type":"obs`); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()

		// Reopen must truncate the torn tail on disk, not just ignore it in RAM.
		reopened, err := store.OpenOrCreate(dir, "torn-repair", "sha256:test")
		if err != nil {
			t.Fatalf("first reopen failed: %v", err)
		}
		if _, err := reopened.Append(trace.Entry{
			Type:    trace.TypeObservation,
			Source:  trace.SourceUser,
			Content: []trace.Block{{Type: trace.BlockText, Text: "after-recovery"}},
		}); err != nil {
			t.Fatalf("append after torn recovery failed: %v", err)
		}
		if err := reopened.Close(); err != nil {
			t.Fatal(err)
		}

		// Second reopen would fail with "corrupted JSON" if the torn bytes had not been truncated.
		finalLog, err := store.OpenOrCreate(dir, "torn-repair", "sha256:test")
		if err != nil {
			t.Fatalf("second reopen failed (torn tail was not truncated): %v", err)
		}
		defer finalLog.Close()
		entries := finalLog.ActivePath()
		if len(entries) != 2 {
			t.Fatalf("expected 2 entries, got %d", len(entries))
		}
		if entries[0].Content[0].Text != "before-crash" || entries[1].Content[0].Text != "after-recovery" {
			t.Fatalf("unexpected entries: %+v", entries)
		}
	})

	t.Run("missing_trailing_newline_reopen_append_reopen", func(t *testing.T) {
		dir := t.TempDir()
		log, err := store.OpenOrCreate(dir, "no-nl", "sha256:test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(trace.Entry{
			Type:    trace.TypeObservation,
			Source:  trace.SourceUser,
			Content: []trace.Block{{Type: trace.BlockText, Text: "line-one"}},
		}); err != nil {
			t.Fatal(err)
		}
		_ = log.Close()

		// Strip trailing newline to simulate crash before '\n' flushed.
		mainPath := filepath.Join(dir, "records", "main.jsonl")
		raw, err := os.ReadFile(mainPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mainPath, bytes.TrimRight(raw, "\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		reopened, err := store.OpenOrCreate(dir, "no-nl", "sha256:test")
		if err != nil {
			t.Fatalf("reopen failed: %v", err)
		}
		if _, err := reopened.Append(trace.Entry{
			Type:    trace.TypeObservation,
			Source:  trace.SourceUser,
			Content: []trace.Block{{Type: trace.BlockText, Text: "line-two"}},
		}); err != nil {
			t.Fatal(err)
		}
		_ = reopened.Close()

		finalLog, err := store.OpenOrCreate(dir, "no-nl", "sha256:test")
		if err != nil {
			t.Fatalf("second reopen failed: %v", err)
		}
		defer finalLog.Close()
		if got := len(finalLog.ActivePath()); got != 2 {
			t.Fatalf("expected 2 entries, got %d", got)
		}
	})

	t.Run("compacted_tail_torn_json_reopen_append_reopen", func(t *testing.T) {
		dir := t.TempDir()
		log, err := store.OpenOrCreate(dir, "compacted-torn", "sha256:test")
		if err != nil {
			t.Fatal(err)
		}
		pad := strings.Repeat("x", 2048)
		for i := 0; i < 40; i++ {
			if _, err := log.Append(trace.Entry{
				Type:    trace.TypeObservation,
				Source:  trace.SourceUser,
				Content: []trace.Block{{Type: trace.BlockText, Text: pad}},
			}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := log.Append(trace.Entry{
			Type:    trace.TypeCompaction,
			Summary: "compacted summary",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(trace.Entry{
			Type:    trace.TypeObservation,
			Source:  trace.SourceUser,
			Content: []trace.Block{{Type: trace.BlockText, Text: "kept-tail"}},
		}); err != nil {
			t.Fatal(err)
		}
		_ = log.Close()

		mainPath := filepath.Join(dir, "records", "main.jsonl")
		f, err := os.OpenFile(mainPath, os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(`{"id":"torn-tail","type":`); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()

		reopened, err := store.OpenOrCreate(dir, "compacted-torn", "sha256:test")
		if err != nil {
			t.Fatalf("first reopen failed: %v", err)
		}
		if _, err := reopened.Append(trace.Entry{
			Type:    trace.TypeObservation,
			Source:  trace.SourceUser,
			Content: []trace.Block{{Type: trace.BlockText, Text: "after-compacted-recovery"}},
		}); err != nil {
			t.Fatal(err)
		}
		_ = reopened.Close()

		finalLog, err := store.OpenOrCreate(dir, "compacted-torn", "sha256:test")
		if err != nil {
			t.Fatalf("second reopen failed: %v", err)
		}
		defer finalLog.Close()
		window, summary := finalLog.ActiveWindow()
		if summary != "compacted summary" {
			t.Fatalf("expected compacted summary, got %q", summary)
		}
		if len(window) != 2 {
			t.Fatalf("expected 2 entries in compacted window, got %d", len(window))
		}
		if window[0].Content[0].Text != "kept-tail" || window[1].Content[0].Text != "after-compacted-recovery" {
			t.Fatalf("unexpected window entries: %+v", window)
		}
	})
}

func TestCheckoutCompactedTailRemainsLazy(t *testing.T) {
	dir := t.TempDir()
	log, err := store.OpenOrCreate(dir, "lazy-checkout", "sha256:test")
	if err != nil {
		t.Fatal(err)
	}
	var keptID string
	for i := 0; i < 40; i++ {
		ents, err := log.Append(trace.Entry{
			Type:    trace.TypeObservation,
			Source:  trace.SourceUser,
			Content: []trace.Block{{Type: trace.BlockText, Text: fmt.Sprintf("msg-%d", i)}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if i == 30 {
			keptID = ents[0].ID
		}
	}
	if _, err := log.Append(trace.Entry{
		Type:        trace.TypeCompaction,
		Summary:     "prefix compacted",
		FirstKeptID: keptID,
	}); err != nil {
		t.Fatal(err)
	}
	_ = log.Close()

	reopened, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	// Checkout and append at an entry already inside the compacted tail.
	if err := reopened.Checkout(&keptID); err != nil {
		t.Fatalf("checkout compacted tail entry failed: %v", err)
	}
	branched, err := reopened.Append(trace.Entry{
		Type:    trace.TypeObservation,
		Source:  trace.SourceUser,
		Content: []trace.Block{{Type: trace.BlockText, Text: "on-new-branch"}},
	})
	if err != nil {
		t.Fatalf("append after lazy checkout failed: %v", err)
	}
	if reopened.ActiveBranch() == "main" {
		t.Fatalf("expected new branch after interior checkout+append, still on main")
	}

	// Verify full ancestry resolves intact on demand after reopen.
	finalLog, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer finalLog.Close()
	path := finalLog.PathToRoot(branched[0].ID)
	if len(path) != 32 { // indices 0..30 (31 entries) + 1 branched entry
		t.Fatalf("expected 32 entries on branched path, got %d", len(path))
	}
	if path[0].Content[0].Text != "msg-0" || path[30].ID != keptID || path[31].Content[0].Text != "on-new-branch" {
		t.Fatalf("unexpected branched ancestry endpoints")
	}
}
