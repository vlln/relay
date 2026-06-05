package storage

import (
	"os"
	"path/filepath"
)

// AppendOnlyRecordStore is a streaming memory storage layer backed by a JSONL file.
// It encapsulates physical I/O behind a clean contract for session persistence.
type AppendOnlyRecordStore struct {
	path string
}

// NewAppendOnlyRecordStore creates the backing file and parent directories if needed.
func NewAppendOnlyRecordStore(path string) (*AppendOnlyRecordStore, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0644)
	if err != nil {
		return nil, err
	}
	f.Close()
	return &AppendOnlyRecordStore{path: path}, nil
}

// Append writes a single record and fsyncs.
func (s *AppendOnlyRecordStore) Append(record map[string]any) error {
	return AppendJSONLFsync(s.path, record)
}

// AppendMany writes multiple records with a single fsync.
func (s *AppendOnlyRecordStore) AppendMany(records []map[string]any) error {
	return AppendJSONLManyFsync(s.path, records)
}

// ReadAll safely reads all records, tolerating a torn tail.
func (s *AppendOnlyRecordStore) ReadAll() ([]map[string]any, error) {
	return ReadJSONLTearSafe(s.path)
}

// ArchiveTo moves the current active file to targetPath and creates a fresh empty active file.
func (s *AppendOnlyRecordStore) ArchiveTo(targetPath string) error {
	if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
		return err
	}
	info, err := os.Stat(s.path)
	if err == nil && info.Size() > 0 {
		if err := os.Rename(s.path, targetPath); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_RDONLY, 0644)
	if err != nil {
		return err
	}
	return f.Close()
}

// ReplaceAll atomically replaces the entire file with the given records.
func (s *AppendOnlyRecordStore) ReplaceAll(records []map[string]any) error {
	return AtomicWriteJSONL(s.path, records)
}

// Path returns the file path of this store.
func (s *AppendOnlyRecordStore) Path() string {
	return s.path
}
