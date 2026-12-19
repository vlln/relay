package pkg_relay_test

import (
	"os"
	"path/filepath"
	"testing"

	"relay/ext/store"
	"relay/pkg/relay"
)

func FuzzRelayForkOnArbitrarySessionJSONL(f *testing.F) {
	f.Add([]byte(`{"type":"session","version":3,"id":"s1","created_at":"2026-01-01T00:00:00Z","profile_fingerprint":"abc"}` + "\n" +
		`{"id":"01","parent_id":null,"role":"user","timestamp":"2026-01-01T00:00:01Z","content":[{"type":"text","text":"hello"}]}` + "\n"))
	f.Add([]byte(`{"type":"session","version":3,"id":"s1"}` + "\n" + `{"id":"01","truncated`))
	f.Add([]byte(`not json at all`))
	f.Add([]byte{})
	f.Add([]byte(`{"type":"session","version":3,"id":"s1","created_at":"2026-01-01T00:00:00Z","profile_fingerprint":"abc"}` + "\n" +
		`{"id":"01","parent_id":null,"role":"assistant","timestamp":"2026-01-01T00:00:01Z","content":[{"type":"thinking","thinking":"secret"},{"type":"text","text":"hi"}]}` + "\n"))

	f.Setenv("RELAY_FORK_FUZZ_KEY", "k")
	profDir := filepath.Join(f.TempDir(), "prof")
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		f.Fatal(err)
	}
	manifest := `{"version":3,"name":"fork-fuzz","provider":{"protocol":"openai_chat","base_url":"http://127.0.0.1:1","api_key_env":"RELAY_FORK_FUZZ_KEY","model":"m"}}`
	if err := os.WriteFile(filepath.Join(profDir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		f.Fatal(err)
	}

	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 64*1024 {
			return
		}
		tmp := t.TempDir()
		srcDir := filepath.Join(tmp, "src")
		dstDir := filepath.Join(tmp, "dst")
		if err := os.MkdirAll(srcDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcDir, "session.jsonl"), raw, 0o644); err != nil {
			t.Fatal(err)
		}

		res, err := store.Fork(srcDir, dstDir, "", profDir, true)
		if err != nil {
			return
		}
		// Any session produced by Fork must be cleanly openable by Layer 0.
		prof, perr := store.LoadProfile(profDir)
		if perr != nil {
			t.Fatalf("LoadProfile: %v", perr)
		}
		st, serr := store.OpenOrCreate(dstDir, filepath.Base(dstDir), prof.Fingerprint)
		if serr != nil {
			t.Fatalf("Fork succeeded (session=%s) but dst failed store.OpenOrCreate: %v", res.SessionID, serr)
		}
		eng, _, openErr := relay.Open(relay.OpenOptions{
			Profile: prof,
			Store:   st,
		})
		if openErr != nil {
			t.Fatalf("Fork succeeded (session=%s) but dst failed relay.Open: %v", res.SessionID, openErr)
		}
		eng.Close()
	})
}
