package trace_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"relay/ext/store"
	"relay/internal/trace"
)

func TestStoreOpenIsStrictlyReadOnlyWhileOpenOrCreateRepairs(t *testing.T) {
	dir := t.TempDir()
	l, err := store.OpenOrCreate(dir, "ro-open-test", "sha256:test")
	if err != nil {
		t.Fatal(err)
	}
	e1, err := l.Append(
		trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "turn-1"}}},
		trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockText, Text: "reply-1"}}},
	)
	if err != nil {
		t.Fatal(err)
	}
	// Checkout interior node and append to mint b001 so branches.jsonl has 2 branches.
	if err := l.Checkout(&e1[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Append(trace.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockText, Text: "branch-reply"}}}); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	// 1. Strip trailing newline from branches.jsonl (valid JSON, missing trailing '\n').
	branchesPath := filepath.Join(dir, "branches.jsonl")
	rawBranches, err := os.ReadFile(branchesPath)
	if err != nil {
		t.Fatal(err)
	}
	noNLBranches := bytes.TrimRight(rawBranches, "\r\n")
	if err := os.WriteFile(branchesPath, noNLBranches, 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Append a torn trailing line to records/b001.jsonl.
	b1Path := filepath.Join(dir, "records", "b001.jsonl")
	f, err := os.OpenFile(b1Path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"id":"torn-line","type":"observ`); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	rawB1Before, err := os.ReadFile(b1Path)
	if err != nil {
		t.Fatal(err)
	}

	// 3. Mark both files read-only; store.Open MUST succeed without mutating disk.
	if err := os.Chmod(branchesPath, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(b1Path, 0o444); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = os.Chmod(branchesPath, 0o644)
		_ = os.Chmod(b1Path, 0o644)
	}()

	roLog, err := store.Open(dir)
	if err != nil {
		t.Fatalf("read-only store.Open failed: %v", err)
	}
	if roLog.ActiveBranch() != "b001" {
		t.Fatalf("expected active branch b001, got %q", roLog.ActiveBranch())
	}
	if path := roLog.ActivePath(); len(path) != 2 {
		t.Fatalf("expected 2 valid entries on b001 active path, got %d", len(path))
	}
	_ = roLog.Close()

	// Verify disk bytes were NOT modified by store.Open.
	if got, _ := os.ReadFile(branchesPath); !bytes.Equal(got, noNLBranches) {
		t.Fatalf("store.Open mutated branches.jsonl on disk")
	}
	if got, _ := os.ReadFile(b1Path); !bytes.Equal(got, rawB1Before) {
		t.Fatalf("store.Open mutated records/b001.jsonl on disk")
	}

	// 4. Restore write perms and reopen via OpenOrCreate: must repair torn b001 tail AND preserve b001 in branches.jsonl.
	if err := os.Chmod(branchesPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(b1Path, 0o644); err != nil {
		t.Fatal(err)
	}
	rwLog, err := store.OpenOrCreate(dir, "ro-open-test", "sha256:test")
	if err != nil {
		t.Fatalf("OpenOrCreate repair failed: %v", err)
	}
	if _, err := rwLog.Append(trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "post-repair"}}}); err != nil {
		t.Fatalf("append after repair failed: %v", err)
	}
	if err := rwLog.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen again to confirm b001 was NOT truncated away from branches.jsonl and b001.jsonl is clean.
	finalLog, err := store.Open(dir)
	if err != nil {
		t.Fatalf("final Open after repair failed: %v", err)
	}
	defer finalLog.Close()
	if finalLog.ActiveBranch() != "b001" {
		t.Fatalf("expected b001 preserved, got %q", finalLog.ActiveBranch())
	}
	if path := finalLog.ActivePath(); len(path) != 3 || path[2].Content[0].Text != "post-repair" {
		t.Fatalf("unexpected final active path: %+v", path)
	}
}

func TestStoreBranchesLogRejectsMidFileCorruption(t *testing.T) {
	dir := t.TempDir()
	l, err := store.OpenOrCreate(dir, "corrupt-br", "sha256:test")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	branchesPath := filepath.Join(dir, "branches.jsonl")
	corrupt := `{"name":"main","parent_branch":null,"parent_record_id":null,"created_at":"2026-01-01T00:00:00Z"}` + "\n" +
		`{BROKEN_MID_FILE` + "\n" +
		`{"name":"b001","parent_branch":"main","parent_record_id":null,"created_at":"2026-01-01T00:00:01Z"}` + "\n"
	if err := os.WriteFile(branchesPath, []byte(corrupt), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Open(dir); err == nil || !strings.Contains(err.Error(), "corrupted branch record") {
		t.Fatalf("expected mid-file branches.jsonl corruption error, got: %v", err)
	}
}

func TestStoreLargeTraceStreamingCompactionAndBlobReplay(t *testing.T) {
	dir := t.TempDir()
	l, err := store.OpenOrCreate(dir, "large-trace", "sha256:test")
	if err != nil {
		t.Fatal(err)
	}
	l.SetBlobThreshold(4096)

	// Append 400 entries (> 128 KiB JSONL) including externalized blobs and 2 compactions.
	var keepID string
	var blobHashes []string
	payload := strings.Repeat("line-of-output-for-large-trace-stress-test\n", 12) // ~516 B inline
	for i := 0; i < 400; i++ {
		text := fmt.Sprintf("turn-%03d: %s", i, payload)
		if i%50 == 0 {
			// Exceed 4 KiB blobThreshold to exercise CAS externalization + cache churn.
			text = fmt.Sprintf("blob-%03d:%s", i, strings.Repeat("B", 5000))
		}
		committed, err := l.Append(trace.Entry{
			Type:    trace.TypeObservation,
			Source:  trace.SourceUser,
			Content: []trace.Block{{Type: trace.BlockText, Text: text}},
		})
		if err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		if committed[0].Content[0].BlobRef != nil {
			blobHashes = append(blobHashes, committed[0].Content[0].BlobRef.SHA256)
		}
		if i == 350 {
			keepID = committed[0].ID
		}
		if i == 200 {
			if _, err := l.Append(trace.Entry{
				Type:        trace.TypeCompaction,
				FirstKeptID: committed[0].ID,
				Summary:     "first compaction summary",
			}); err != nil {
				t.Fatalf("first compaction: %v", err)
			}
		}
	}
	if _, err := l.Append(trace.Entry{
		Type:        trace.TypeCompaction,
		FirstKeptID: keepID,
		Summary:     "second compaction summary",
	}); err != nil {
		t.Fatalf("second compaction: %v", err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	// Cold open exercises compacted-tail fast path (> 64 KiB file).
	ro, err := store.Open(dir)
	if err != nil {
		t.Fatalf("cold Open failed: %v", err)
	}
	defer ro.Close()

	window, summary := ro.ActiveWindow()
	if summary != "second compaction summary" {
		t.Fatalf("expected latest compaction summary, got %q", summary)
	}
	// Entries 350..399 (50 entries) + final compaction entry (excluded or kept depending on cut; >= 50 entries).
	if len(window) < 50 || len(window) > 52 {
		t.Fatalf("expected ~50-51 entries in compacted window, got %d", len(window))
	}

	// ActivePath triggers streaming loadBranchPrefixLocked across the full prefix.
	full := ro.ActivePath()
	if len(full) != 402 {
		t.Fatalf("expected 402 total entries after streaming prefix load, got %d", len(full))
	}

	// Verify all externalized blobs round-trip cleanly via ReadBlobStringCached.
	if len(blobHashes) != 8 {
		t.Fatalf("expected 8 externalized blobs, got %d", len(blobHashes))
	}
	for i, h := range blobHashes {
		s, err := ro.ReadBlobStringCached(h)
		if err != nil || len(s) < 5000 {
			t.Fatalf("ReadBlobStringCached[%d] failed: len=%d err=%v", i, len(s), err)
		}
	}
}
