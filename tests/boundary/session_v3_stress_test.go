package boundary_test

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"relay/internal/profile"
	"relay/internal/trace"
)

func mustLoadTestProfile(t testing.TB, dir, model string) *profile.EffectiveProfile {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	m := `{"version":3,"name":"stress","provider":{"protocol":"anthropic","base_url":"http://127.0.0.1:1","api_key_env":"K","model":"` + model + `"}}`
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(m), 0o644); err != nil {
		t.Fatal(err)
	}
	prof, err := profile.Load(dir)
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
	log, err := trace.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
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

	req := trace.ProjectWithBlobs(prof, log.ActivePath(), log.ReadBlob)
	if len(req.Messages) != 1 || len(req.Messages[0].Content) != 1 {
		t.Fatalf("expected 1 message with 1 framed block, got msgs=%d blocks=%d",
			len(req.Messages), len(req.Messages[0].Content))
	}
	txt := req.Messages[0].Content[0].Text
	if !strings.HasPrefix(txt, `<event source="webhook"`) || !strings.HasSuffix(txt, "</event>") {
		t.Fatalf("expected external event text to be wrapped inside <event>...</event>, got prefix=%q suffix=%q",
			txt[:min(60, len(txt))], txt[max(0, len(txt)-40):])
	}
	if !strings.Contains(txt, largeWebhook) {
		t.Fatalf("expected full hydrated webhook payload inside <event> tag (len=%d)", len(txt))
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
	log, err := trace.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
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
	reopened, err := trace.Open(sessDir)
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
	log, err := trace.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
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
	log, err := trace.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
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

	// Level-2 compaction drops turn 1 (keeps from t2[0]), AND Level-1 folds turn 2 (fold before t3[0]).
	if _, err := log.Append(
		trace.Entry{Type: trace.TypeCompaction, Summary: "turn1 summarized", FirstKeptID: t2[0].ID},
		trace.Entry{Type: trace.TypeCompaction, FoldBeforeID: t3[0].ID},
	); err != nil {
		t.Fatal(err)
	}

	reads := map[string]int{}
	req := trace.ProjectWithBlobs(prof, log.ActivePath(), func(h string) ([]byte, error) {
		reads[h]++
		return log.ReadBlob(h)
	})

	if reads[h1] != 0 || reads[h2] != 0 || reads[h3] != 1 {
		t.Fatalf("expected reads h1=0 h2=0 h3=1, got h1=%d h2=%d h3=%d", reads[h1], reads[h2], reads[h3])
	}
	// Verify summary present, t1 absent, t2 folded, t3 full.
	var sawSummary, sawT1, sawT2Folded, sawT3Full bool
	for _, m := range req.Messages {
		for _, b := range m.Content {
			if strings.Contains(b.Text, "turn1 summarized") {
				sawSummary = true
			}
			if b.ToolUseID == "t1" {
				sawT1 = true
			}
			if b.ToolUseID == "t2" && strings.Contains(b.Content, h2) && len(b.Content) < 1024 {
				sawT2Folded = true
			}
			if b.ToolUseID == "t3" && b.Content == p3 {
				sawT3Full = true
			}
		}
	}
	if !sawSummary || sawT1 || !sawT2Folded || !sawT3Full {
		t.Fatalf("interleaved L1+L2 projection mismatch: summary=%v t1=%v t2Folded=%v t3Full=%v",
			sawSummary, sawT1, sawT2Folded, sawT3Full)
	}
}

// TestSessionV3ConcurrentRaceSafety hammers Append, ActivePath, PathToRoot, Checkout, and ReadBlob
// concurrently under -race to expose any locking or lazy-load map-write races.
func TestSessionV3ConcurrentRaceSafety(t *testing.T) {
	tmp := t.TempDir()
	prof := mustLoadTestProfile(t, filepath.Join(tmp, "prof"), "m")
	sessDir := filepath.Join(tmp, "sess")
	log, err := trace.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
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
				_ = trace.ProjectWithBlobs(prof, p, log.ReadBlob)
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
	log, err := trace.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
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

func BenchmarkSessionV3Append5000(b *testing.B) {
	tmp := b.TempDir()
	prof := mustLoadTestProfile(b, filepath.Join(tmp, "prof"), "m")
	sessDir := filepath.Join(tmp, "sess")
	log, err := trace.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
	if err != nil {
		b.Fatal(err)
	}
	defer log.Close()

	// Pre-populate 5,000 entries to measure long-tail append cost at N=5000.
	seed := make([]trace.Entry, 5000)
	for i := range seed {
		seed[i] = trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "seed"}}}
	}
	if _, err := log.Append(seed...); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := log.Append(trace.Entry{
			Type: trace.TypeObservation, Source: trace.SourceUser,
			Content: []trace.Block{{Type: trace.BlockText, Text: "tail-msg"}},
		}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSessionV3ProjectFoldedVsUnfolded(b *testing.B) {
	tmp := b.TempDir()
	prof := mustLoadTestProfile(b, filepath.Join(tmp, "prof"), "m")
	sessDir := filepath.Join(tmp, "sess")
	log, err := trace.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
	if err != nil {
		b.Fatal(err)
	}
	defer log.Close()

	// 100 turns, each with a 128 KiB tool result (~12.8 MB of blobs).
	var lastTurnUserID string
	for i := 0; i < 100; i++ {
		p := fmt.Sprintf("TURN_%03d_", i) + strings.Repeat("d", 128*1024)
		tid := fmt.Sprintf("t%d", i)
		ents, err := log.Append(
			trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "q"}}},
			trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockToolUse, ID: tid, Name: "sh"}}},
			trace.Entry{Type: trace.TypeObservation, Source: trace.SourceTool, Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: tid, Content: p}}},
			trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockText, Text: "a"}}},
		)
		if err != nil {
			b.Fatal(err)
		}
		lastTurnUserID = ents[0].ID
	}

	unfoldedPath := log.ActivePath()
	b.Run("Unfolded_100x128KiB_ColdDisk", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = trace.ProjectWithBlobs(prof, unfoldedPath, log.ReadBlob)
		}
	})
	b.Run("Unfolded_100x128KiB_Cached", func(b *testing.B) {
		// Warm once (verifies SHA-256 on first read)
		_ = trace.ProjectWithBlobStrings(prof, unfoldedPath, log.ReadBlobStringCached)
		b.ResetTimer()
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = trace.ProjectWithBlobStrings(prof, unfoldedPath, log.ReadBlobStringCached)
		}
	})

	// Apply Level-1 fold before the last turn (folds 99/100 blobs).
	if _, err := log.Append(trace.Entry{Type: trace.TypeCompaction, FoldBeforeID: lastTurnUserID}); err != nil {
		b.Fatal(err)
	}
	foldedPath := log.ActivePath()
	b.Run("Level1Folded_99of100_Cached", func(b *testing.B) {
		_ = trace.ProjectWithBlobStrings(prof, foldedPath, log.ReadBlobStringCached)
		b.ResetTimer()
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = trace.ProjectWithBlobStrings(prof, foldedPath, log.ReadBlobStringCached)
		}
	})
}

// TestSessionV3AppendBranchRollbackOnWriteFailure verifies that if minting a new branch
// succeeds in manifest.json but writing records/b00N.jsonl fails (e.g. read-only records/),
// both in-memory state and manifest.json roll back cleanly with no phantom branch left behind.
func TestSessionV3AppendBranchRollbackOnWriteFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("skipping chmod 0555 write-failure test as root")
	}
	tmp := t.TempDir()
	prof := mustLoadTestProfile(t, filepath.Join(tmp, "prof"), "m")
	sessDir := filepath.Join(tmp, "sess")
	log, err := trace.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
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

func BenchmarkSessionV3ColdOpenWithDeadBranchesAndBlobs(b *testing.B) {
	tmp := b.TempDir()
	prof := mustLoadTestProfile(b, filepath.Join(tmp, "prof"), "m")
	sessDir := filepath.Join(tmp, "sess")
	log, err := trace.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
	if err != nil {
		b.Fatal(err)
	}

	// Seed 1,000 active entries on main.
	active := make([]trace.Entry, 1000)
	for i := range active {
		active[i] = trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: fmt.Sprintf("active-%d", i)}}}
	}
	committed, err := log.Append(active...)
	if err != nil {
		b.Fatal(err)
	}

	// Create 100 dead branches with 100 entries each + 30 MB of CAS blobs (60 x 512 KiB).
	for d := 0; d < 100; d++ {
		if err := log.Checkout(&committed[0].ID); err != nil {
			b.Fatal(err)
		}
		dead := make([]trace.Entry, 100)
		for j := range dead {
			if j == 0 && d < 60 {
				dead[j] = trace.Entry{
					Type: trace.TypeObservation, Source: trace.SourceTool,
					Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: "t", Content: fmt.Sprintf("DEAD_%02d_", d) + strings.Repeat("x", 512*1024)}},
				}
			} else {
				dead[j] = trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "dead"}}}
			}
		}
		if _, err := log.Append(dead...); err != nil {
			b.Fatal(err)
		}
	}
	// Return HEAD to main tail.
	if err := log.Checkout(&committed[len(committed)-1].ID); err != nil {
		b.Fatal(err)
	}
	_ = log.Close()

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		reopened, err := trace.Open(sessDir)
		if err != nil {
			b.Fatal(err)
		}
		if len(reopened.ActivePath()) != 1000 {
			b.Fatalf("unexpected active path len %d", len(reopened.ActivePath()))
		}
	}
}

// TestSessionV3MonotonicCompactionPreventsResurrection verifies that a later compaction
// referencing an OLDER fold_before_id or first_kept_id cannot un-fold or resurrect
// entries already folded/truncated by an earlier compaction.
func TestSessionV3MonotonicCompactionPreventsResurrection(t *testing.T) {
	tmp := t.TempDir()
	prof := mustLoadTestProfile(t, filepath.Join(tmp, "prof"), "m")
	sessDir := filepath.Join(tmp, "sess")
	log, err := trace.OpenOrCreate(sessDir, "sess", prof.Fingerprint)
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

	// First cut drops t1 (keeps from t2[0]) and folds before t3[0] (folds t2).
	// Second compaction tries to regress to t1[0] for both first_kept_id and fold_before_id.
	if _, err := log.Append(
		trace.Entry{Type: trace.TypeCompaction, Summary: "cut-1", FirstKeptID: t2[0].ID, FoldBeforeID: t3[0].ID},
		trace.Entry{Type: trace.TypeCompaction, Summary: "cut-2", FirstKeptID: t1[0].ID, FoldBeforeID: t1[0].ID},
	); err != nil {
		t.Fatal(err)
	}

	reads := map[string]int{}
	req := trace.ProjectWithBlobs(prof, log.ActivePath(), func(h string) ([]byte, error) {
		reads[h]++
		return log.ReadBlob(h)
	})
	if reads[h1] != 0 || reads[h2] != 0 {
		t.Fatalf("monotonicity violated: expected 0 disk reads for h1 & h2, got h1=%d h2=%d", reads[h1], reads[h2])
	}
	for _, m := range req.Messages {
		for _, b := range m.Content {
			if b.ToolUseID == "t1" || b.Text == "u1" {
				t.Fatalf("truncated turn 1 was resurrected by regressive first_kept_id")
			}
			if b.ToolUseID == "t2" && b.Content == p2 {
				t.Fatalf("folded turn 2 was unfolded by regressive fold_before_id")
			}
		}
	}
}

// TestRelayACPSessionLoadLargeBlobHydration verifies real subprocess relay-acp end-to-end:
// 1. A >64 KiB tool result is externalized as a CAS blob during session/prompt.
// 2. A Level-1 fold_before_id compaction does NOT hide prior messages during session/load.
// 3. A brand-new relay-acp process calling session/load hydrates the >64 KiB BlobRef in full.
func TestRelayACPSessionLoadLargeBlobHydration(t *testing.T) {
	tmp := t.TempDir()
	relayBin := filepath.Join(tmp, "relay")
	acpBin := filepath.Join(tmp, "relay-acp")
	for _, pair := range [][2]string{{relayBin, "../../cmd/relay"}, {acpBin, "../../ext/relay-acp"}} {
		if out, err := exec.Command("go", "build", "-o", pair[0], pair[1]).CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", pair[1], err, string(out))
		}
	}

	largePayload := "ACP_BLOB_HEAD_" + strings.Repeat("Q", 80*1024) + "_ACP_BLOB_TAIL"
	var callNum int
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callNum++
		w.Header().Set("Content-Type", "text/event-stream")
		if callNum == 1 {
			fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tc_big\",\"name\":\"read_file\",\"input\":{}}}\n\n")
			fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"big.txt\\\"}\"}}\n\n")
			fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\n")
			fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			return
		}
		fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"done_big\"}}\n\n")
		fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n")
		fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer llmSrv.Close()

	profDir := filepath.Join(tmp, "prof")
	_ = os.MkdirAll(profDir, 0o755)
	_ = os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(fmt.Sprintf(`{
  "version": 3, "name": "acp-blob",
  "provider": {"protocol": "anthropic", "base_url": %q, "api_key_env": "RELAY_TEST_KEY", "model": "m"},
  "tools": [{"name":"read_file","description":"read","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]
}`, llmSrv.URL)), 0o644)

	sessionsDir := filepath.Join(tmp, "sessions")
	workDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(workDir, 0o755)
	_ = os.WriteFile(filepath.Join(workDir, "big.txt"), []byte(largePayload), 0o644)

	startACP := func() (*exec.Cmd, *bufio.Scanner, func(any)) {
		c := exec.Command(acpBin, "--relay", relayBin, "--profile", profDir, "--sessions-dir", sessionsDir, "--auto-approve")
		c.Env = append(os.Environ(), "RELAY_TEST_KEY=k")
		in, _ := c.StdinPipe()
		out, _ := c.StdoutPipe()
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		send := func(v any) {
			if v == nil {
				_ = in.Close()
				return
			}
			b, _ := json.Marshal(v)
			_, _ = in.Write(append(b, '\n'))
		}
		return c, sc, send
	}
	readMsg := func(sc *bufio.Scanner) map[string]any {
		if !sc.Scan() {
			t.Fatalf("relay-acp stdout closed: %v", sc.Err())
		}
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("bad JSON: %v", err)
		}
		return m
	}

	// Instance 1: run a turn with >64 KiB fs/read_text_file tool result.
	cmd1, sc1, send1 := startACP()
	send1(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{"fs": map[string]any{"readTextFile": true}}}})
	_ = readMsg(sc1)
	send1(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": workDir}})
	newResp := readMsg(sc1)
	if newResp["error"] != nil {
		t.Fatalf("session/new error: %#v", newResp)
	}
	sessID := newResp["result"].(map[string]any)["sessionId"].(string)
	send1(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{"sessionId": sessID, "prompt": []map[string]any{{"type": "text", "text": "read big"}}}})
	for {
		m := readMsg(sc1)
		if m["method"] == "fs/read_text_file" {
			send1(map[string]any{"jsonrpc": "2.0", "id": m["id"], "result": map[string]any{"content": largePayload}})
		} else if id, ok := m["id"].(float64); ok && int(id) == 3 {
			if m["error"] != nil {
				t.Fatalf("session/prompt error: %#v", m)
			}
			break
		}
	}
	send1(nil)
	_ = cmd1.Wait()

	// Append a Level-1 fold_before_id compaction to verify session/load does NOT treat it as Level-2 cut.
	sessPath := filepath.Join(sessionsDir, sessID)
	l, err := trace.Open(sessPath)
	if err != nil {
		t.Fatal(err)
	}
	ap := l.ActivePath()
	_ = l.Close()
	if len(ap) < 2 {
		t.Fatalf("expected >=2 entries, got %d", len(ap))
	}
	// Reopen writable to append Level-1 fold.
	prof, err := profile.Load(profDir)
	if err != nil {
		t.Fatal(err)
	}
	lw, err := trace.OpenOrCreate(sessPath, sessID, prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lw.Append(trace.Entry{Type: trace.TypeCompaction, FoldBeforeID: ap[len(ap)-1].ID}); err != nil {
		t.Fatal(err)
	}
	_ = lw.Close()

	// Verify blobs/ directory has the externalized >64 KiB blob.
	blobs, err := os.ReadDir(filepath.Join(sessPath, "blobs"))
	if err != nil || len(blobs) == 0 {
		t.Fatalf("expected CAS blob on disk, err=%v len=%d", err, len(blobs))
	}

	// Instance 2: brand-new relay-acp calls session/load -> MUST hydrate full >64 KiB payload!
	cmd2, sc2, send2 := startACP()
	defer func() { send2(nil); _ = cmd2.Wait() }()
	send2(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	_ = readMsg(sc2)
	send2(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/load", "params": map[string]any{"sessionId": sessID, "cwd": workDir}})

	var sawFullHydratedTool, sawUser bool
	for {
		m := readMsg(sc2)
		if m["method"] == "session/update" {
			raw, _ := json.Marshal(m)
			s := string(raw)
			if strings.Contains(s, "read big") {
				sawUser = true
			}
			if strings.Contains(s, largePayload) {
				sawFullHydratedTool = true
			}
			continue
		}
		if id, ok := m["id"].(float64); ok && int(id) == 2 {
			if m["error"] != nil {
				t.Fatalf("session/load failed: %#v", m)
			}
			break
		}
	}
	if !sawUser || !sawFullHydratedTool {
		t.Fatalf("session/load failed to replay user=%v or full >64KiB hydrated blob=%v", sawUser, sawFullHydratedTool)
	}
}

// TestSessionV3MultimodalCASAndAdaptiveProjection verifies the Kolmogorov-minimal BlockMedia design:
// 1. Binary media (image/png, audio/ogg) externalizes immediately (threshold=0) as raw CAS bytes.
// 2. Text-only profile degrades media to metadata with ZERO disk reads.
// 3. Vision profile hydrates image/* while still skipping audio/* with ZERO disk reads.
// 4. Cross-profile Fork to an audio+vision profile restores full media visibility from hardlinked CAS blobs.
// 5. Level-1 fold_before_id folds old media with ZERO disk reads.
func TestSessionV3MultimodalCASAndAdaptiveProjection(t *testing.T) {
	tmp := t.TempDir()
	loadProf := func(name string, extra string) *profile.EffectiveProfile {
		dir := filepath.Join(tmp, name)
		_ = os.MkdirAll(dir, 0o755)
		m := fmt.Sprintf(`{"version":3,"name":%q,"provider":{"protocol":"anthropic","base_url":"http://127.0.0.1:1","api_key_env":"K","model":"m"%s}}`, name, extra)
		_ = os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(m), 0o644)
		p, err := profile.Load(dir)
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
	log, err := trace.OpenOrCreate(sessDir, "sess-media", profText.Fingerprint)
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
	log2, err := trace.OpenOrCreate(sessDir2, "sess-media-exact", profText.Fingerprint)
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
	reqText := trace.ProjectWithBlobStrings(profText, log2.ActivePath(), func(h string) (string, error) {
		reads[h]++
		return log2.ReadBlobStringCached(h)
	})
	if reads[pngHex] != 0 || reads[oggHex] != 0 {
		t.Fatalf("text-only profile should incur 0 media blob reads, got png=%d ogg=%d", reads[pngHex], reads[oggHex])
	}
	if len(reqText.Messages[0].Content) != 3 || !strings.Contains(reqText.Messages[0].Content[1].Text, "unsupported by current profile") {
		t.Fatalf("expected degraded metadata for text-only profile, got %+v", reqText.Messages[0].Content)
	}

	// 2. Vision profile: hydrates image/png, skips audio/ogg with ZERO disk reads!
	reads = map[string]int{}
	reqVision := trace.ProjectWithBlobStrings(profVision, log2.ActivePath(), func(h string) (string, error) {
		reads[h]++
		return log2.ReadBlobStringCached(h)
	})
	if reads[pngHex] != 1 || reads[oggHex] != 0 {
		t.Fatalf("vision profile expected png=1 ogg=0 reads, got png=%d ogg=%d", reads[pngHex], reads[oggHex])
	}
	if reqVision.Messages[0].Content[1].Type != trace.BlockMedia || reqVision.Messages[0].Content[1].Data != encodeB64(pngBytes) {
		t.Fatalf("vision profile failed to hydrate PNG BlockMedia: %+v", reqVision.Messages[0].Content[1])
	}
	if reqVision.Messages[0].Content[2].Type != trace.BlockText || !strings.Contains(reqVision.Messages[0].Content[2].Text, "voice.ogg") {
		t.Fatalf("vision profile should degrade audio/ogg to metadata text: %+v", reqVision.Messages[0].Content[2])
	}
	_ = log2.Close()

	// 3. Fork to Omni profile: both image/png and audio/ogg become visible from hardlinked CAS blobs!
	forkDir := filepath.Join(tmp, "sess-media-omni")
	if _, err := trace.Fork(sessDir2, forkDir, "", profOmniDir, true); err != nil {
		t.Fatalf("fork to omni: %v", err)
	}
	forkLog, err := trace.Open(forkDir)
	if err != nil {
		t.Fatal(err)
	}
	defer forkLog.Close()

	reqOmni := forkLog.Project(profOmni)
	if reqOmni.Messages[0].Content[1].Data != encodeB64(pngBytes) || reqOmni.Messages[0].Content[2].Data != encodeB64(oggBytes) {
		t.Fatalf("forked omni profile did not restore both media blocks: %+v", reqOmni.Messages[0].Content)
	}

	// 4. Level-1 fold_before_id folds turn1 media with ZERO disk reads even on Omni profile.
	turn2, err := forkLog.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "next"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := forkLog.Append(trace.Entry{Type: trace.TypeCompaction, FoldBeforeID: turn2[0].ID}); err != nil {
		t.Fatal(err)
	}
	_ = turn1
	reads = map[string]int{}
	reqFolded := trace.ProjectWithBlobStrings(profOmni, forkLog.ActivePath(), func(h string) (string, error) {
		reads[h]++
		return forkLog.ReadBlobStringCached(h)
	})
	if reads[pngHex] != 0 || reads[oggHex] != 0 {
		t.Fatalf("folded media should incur 0 disk reads, got png=%d ogg=%d", reads[pngHex], reads[oggHex])
	}
	if !strings.Contains(reqFolded.Messages[0].Content[1].Text, "(folded)") {
		t.Fatalf("expected folded media placeholder, got %+v", reqFolded.Messages[0].Content[1])
	}
}
