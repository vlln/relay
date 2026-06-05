package storage_test

import (
	"os"
	"path/filepath"
	"testing"

	"relay-go/internal/storage"
)

func TestAtomicWriteAndRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.jsonl")

	records := []map[string]any{
		{"role": "user", "content": "hello"},
		{"role": "assistant", "content": "world"},
	}

	if err := storage.AtomicWriteJSONL(path, records); err != nil {
		t.Fatalf("AtomicWriteJSONL: %v", err)
	}

	read, err := storage.ReadJSONLTearSafe(path)
	if err != nil {
		t.Fatalf("ReadJSONLTearSafe: %v", err)
	}
	if len(read) != 2 {
		t.Fatalf("expected 2 records, got %d", len(read))
	}
	if read[0]["role"] != "user" {
		t.Errorf("expected first role='user', got %q", read[0]["role"])
	}
}

func TestAppendAndRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "append.jsonl")

	if err := storage.AppendJSONLFsync(path, map[string]any{"role": "user", "content": "one"}); err != nil {
		t.Fatalf("AppendJSONLFsync: %v", err)
	}
	if err := storage.AppendJSONLFsync(path, map[string]any{"role": "assistant", "content": "two"}); err != nil {
		t.Fatalf("AppendJSONLFsync: %v", err)
	}

	read, err := storage.ReadJSONLTearSafe(path)
	if err != nil {
		t.Fatalf("ReadJSONLTearSafe: %v", err)
	}
	if len(read) != 2 {
		t.Fatalf("expected 2 records, got %d", len(read))
	}
}

func TestAppendMany(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "many.jsonl")

	records := []map[string]any{
		{"role": "user", "content": "a"},
		{"role": "user", "content": "b"},
	}
	if err := storage.AppendJSONLManyFsync(path, records); err != nil {
		t.Fatalf("AppendJSONLManyFsync: %v", err)
	}

	read, err := storage.ReadJSONLTearSafe(path)
	if err != nil {
		t.Fatalf("ReadJSONLTearSafe: %v", err)
	}
	if len(read) != 2 {
		t.Fatalf("expected 2 records, got %d", len(read))
	}
}

func TestReadNonexistentFile(t *testing.T) {
	records, err := storage.ReadJSONLTearSafe("/nonexistent/path.jsonl")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if records != nil {
		t.Errorf("expected nil records, got %v", records)
	}
}

func TestTornTailRecovery(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "torn.jsonl")

	// Write valid records
	valid := []map[string]any{
		{"role": "user", "content": "hello"},
	}
	if err := storage.AtomicWriteJSONL(path, valid); err != nil {
		t.Fatalf("AtomicWriteJSONL: %v", err)
	}

	// Append a torn (incomplete) line
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0644)
	f.Write([]byte(`{"role": "broken`)) // no closing newline, no closing brace
	f.Close()

	// Should tolerate the torn tail
	read, err := storage.ReadJSONLTearSafe(path)
	if err != nil {
		t.Fatalf("ReadJSONLTearSafe: %v", err)
	}
	if len(read) != 1 {
		t.Fatalf("expected 1 valid record (torn tail discarded), got %d", len(read))
	}
}

func TestRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "store.jsonl")

	store, err := storage.NewAppendOnlyRecordStore(path)
	if err != nil {
		t.Fatalf("NewAppendOnlyRecordStore: %v", err)
	}

	store.Append(map[string]any{"role": "user", "content": "hello"})
	store.Append(map[string]any{"role": "assistant", "content": "hi"})

	records, err := store.ReadAll()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("expected 2 records, got %d", len(records))
	}

	// Archive
	archivePath := filepath.Join(dir, "archive.jsonl")
	if err := store.ArchiveTo(archivePath); err != nil {
		t.Fatalf("ArchiveTo: %v", err)
	}

	// After archive, active should be empty
	records, err = store.ReadAll()
	if err != nil {
		t.Fatalf("ReadAll after archive: %v", err)
	}
	if len(records) != 0 {
		t.Fatalf("expected 0 records after archive, got %d", len(records))
	}
}
