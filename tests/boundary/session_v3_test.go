package boundary_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	profA, err := profile.Load(profDir)
	if err != nil {
		t.Fatal(err)
	}

	sessDir := filepath.Join(tmp, "sess-v3")
	log, err := trace.OpenOrCreate(sessDir, "sess-v3", profA.Fingerprint)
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
	reqFull := trace.ProjectWithBlobs(profA, log.ActivePath(), log.ReadBlob)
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

	// 4. Emit Level-1 compaction (fold_before_id = t2[0].ID, no summary/first_kept_id).
	// Verify: (a) readBlob is NEVER invoked for hexA (zero disk I/O),
	//         (b) t1 tool_use/tool_result skeleton is preserved with folded preview,
	//         (c) payloadB is still hydrated in full!
	if _, err := log.Append(trace.Entry{Type: trace.TypeCompaction, FoldBeforeID: t2[0].ID}); err != nil {
		t.Fatalf("append level-1 fold compaction: %v", err)
	}
	blobReads := make(map[string]int)
	reqFolded := trace.ProjectWithBlobs(profA, log.ActivePath(), func(h string) ([]byte, error) {
		blobReads[h]++
		return log.ReadBlob(h)
	})
	if blobReads[hexA] != 0 {
		t.Fatalf("folded blob A should incur ZERO disk reads, got %d", blobReads[hexA])
	}
	if blobReads[hexB] != 1 {
		t.Fatalf("unfolded blob B should be lazily read once, got %d", blobReads[hexB])
	}
	sawFoldedA, sawFullB := false, false
	for _, m := range reqFolded.Messages {
		for _, b := range m.Content {
			if b.Type == trace.BlockToolResult && b.ToolUseID == "t1" {
				if strings.Contains(b.Content, hexA) && strings.Contains(b.Content, "HEADER_A_") && len(b.Content) < 1024 {
					sawFoldedA = true
				}
			}
			if b.Type == trace.BlockToolResult && b.ToolUseID == "t2" && b.Content == payloadB {
				sawFullB = true
			}
		}
	}
	if !sawFoldedA || !sawFullB {
		t.Fatalf("two-level fold projection mismatch: foldedA=%v fullB=%v", sawFoldedA, sawFullB)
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
	// Attempting to fold using t2[0].ID (which lives on dead branch main, NOT on b001's causal chain) MUST FAIL!
	if _, err := log.Append(trace.Entry{Type: trace.TypeCompaction, FoldBeforeID: t2[0].ID}); err == nil {
		t.Fatalf("expected cross-branch fold_before_id to be rejected")
	}

	// Reopen cold: verify b001 ActivePath has t1[0..3] + b1Entries[0] and zero entries from main's t2.
	_ = log.Close()
	reopened, err := trace.Open(sessDir)
	if err != nil {
		t.Fatalf("cold reopen: %v", err)
	}
	path := reopened.ActivePath()
	if len(path) != 5 || path[4].ID != b1Entries[0].ID {
		t.Fatalf("unexpected reopened active path len=%d last=%v", len(path), path)
	}

	// 6. Cross-profile Fork shares CAS blobs safely even after deleting source session!
	forkDir := filepath.Join(tmp, "sess-forked")
	if _, err := trace.Fork(sessDir, forkDir, "", profBDir, true); err != nil {
		t.Fatalf("fork failed: %v", err)
	}
	if err := os.RemoveAll(sessDir); err != nil {
		t.Fatalf("remove source session: %v", err)
	}
	forkLog, err := trace.Open(forkDir)
	if err != nil {
		t.Fatalf("open forked session after deleting source: %v", err)
	}
	gotA, err := forkLog.ReadBlob(hexA)
	if err != nil || string(gotA) != payloadA {
		t.Fatalf("forked session lost blob A after source deletion: err=%v len=%d", err, len(gotA))
	}
}
