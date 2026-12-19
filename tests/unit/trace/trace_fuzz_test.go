package trace_test

import (
	"os"
	"path/filepath"
	"relay/ext/store"
	"relay/internal/trace"
	"relay/tests/testutil"
	"testing"
)

func FuzzTraceOpenAndProject(f *testing.F) {
	f.Add([]byte(`{"version":3,"id":"s1","profile_fingerprint":"sha256:t","active_branch":"b000","branches":{"b000":{}}}`), []byte(`{"id":"e1","type":"observation","source":"user","content":[{"type":"text","text":"hi"}]}`+"\n"))
	f.Add([]byte(`{"version":3,"id":"s1","active_branch":"b000","branches":{"b000":{}}}`), []byte(`{"id":"c1","type":"compaction","first_kept_id":"missing","summary":"x"}`+"\n{\"truncated"))
	f.Add([]byte(`{corrupt`), []byte("\xff\x00\n"))

	f.Fuzz(func(t *testing.T, manifestBytes, recBytes []byte) {
		if len(manifestBytes) > 16*1024 || len(recBytes) > 64*1024 {
			return
		}
		dir := t.TempDir()
		_ = os.MkdirAll(filepath.Join(dir, "records"), 0o755)
		_ = os.MkdirAll(filepath.Join(dir, "blobs"), 0o755)
		_ = os.WriteFile(filepath.Join(dir, "manifest.json"), manifestBytes, 0o644)
		_ = os.WriteFile(filepath.Join(dir, "records", "b000.jsonl"), recBytes, 0o644)

		log, err := store.Open(dir)
		if err != nil {
			return
		}
		defer log.Close()
		prof := testutil.MakeProfile(t, "http://127.0.0.1:9", nil)
		_ = log.PathToRoot(log.ActiveLeafID())
		_ = trace.ProjectWithBlobStrings(prof, log.ActivePath(), log.ReadBlobStringCached)
	})
}
