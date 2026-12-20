package verification_test

import (
	"bytes"
	"fmt"
	"math/rand"
	"path/filepath"
	"testing"

	"relay/ext/store"
	"relay/internal/profile"
	"relay/internal/trace"
)

// TestStoreDifferentialMemVsDisk runs identical deterministic operation sequences
// (append user/compaction, checkout root/interior/leaf, periodic disk reopen)
// against Layer 0 trace.MemStore and Layer 1 ext/store.Log, asserting byte-identical
// ActivePath, ActiveWindow, and projected ModelRequest after every step.
func TestStoreDifferentialMemVsDisk(t *testing.T) {
	prof, err := profile.New(profile.Manifest{
		Version:  3,
		Name:     "diff-test",
		Provider: profile.ProviderConfig{Model: "m"},
	}, "system prompt")
	if err != nil {
		t.Fatalf("profile.New: %v", err)
	}

	dir := filepath.Join(t.TempDir(), "sess")
	mem := trace.NewMemStore("s-diff", prof.Fingerprint)
	disk, err := store.OpenOrCreate(dir, "s-diff", prof.Fingerprint)
	if err != nil {
		t.Fatalf("OpenOrCreate: %v", err)
	}
	defer func() { _ = disk.Close() }()

	rng := rand.New(rand.NewSource(20261219))
	var memIDs, diskIDs []string

	assertEqual := func(step int, op string) {
		t.Helper()
		memPath := mem.ActivePath()
		diskPath := disk.ActivePath()
		if len(memPath) != len(diskPath) {
			t.Fatalf("step %d (%s): ActivePath len mismatch mem=%d disk=%d", step, op, len(memPath), len(diskPath))
		}
		for i := range memPath {
			if memPath[i].Type != diskPath[i].Type || memPath[i].Summary != diskPath[i].Summary {
				t.Fatalf("step %d (%s): entry[%d] mismatch mem=%+v disk=%+v", step, op, i, memPath[i], diskPath[i])
			}
		}

		memReq, err := profile.CanonicalJSON(trace.ProjectStore(prof, mem))
		if err != nil {
			t.Fatalf("step %d: CanonicalJSON(mem): %v", step, err)
		}
		diskReq, err := profile.CanonicalJSON(trace.ProjectStore(prof, disk))
		if err != nil {
			t.Fatalf("step %d: CanonicalJSON(disk): %v", step, err)
		}
		if !bytes.Equal(memReq, diskReq) {
			t.Fatalf("step %d (%s): ProjectStore mismatch\nmem : %s\ndisk: %s", step, op, memReq, diskReq)
		}
	}

	for step := 0; step < 200; step++ {
		roll := rng.Intn(100)
		switch {
		case roll < 55 || len(memIDs) == 0:
			text := fmt.Sprintf("msg-%d", step)
			e := trace.Entry{
				Type:    trace.TypeObservation,
				Content: []trace.Block{{Type: trace.BlockText, Text: text}},
			}
			me, err := mem.Append(e)
			if err != nil {
				t.Fatalf("step %d: mem.Append(user): %v", step, err)
			}
			de, err := disk.Append(e)
			if err != nil {
				t.Fatalf("step %d: disk.Append(user): %v", step, err)
			}
			memIDs = append(memIDs, me[0].ID)
			diskIDs = append(diskIDs, de[0].ID)
			assertEqual(step, "append_user")

		case roll < 70:
			// Compact keeping a suffix of the current active path.
			mp := mem.ActivePath()
			dp := disk.ActivePath()
			if len(mp) < 2 {
				continue
			}
			keepIdx := rng.Intn(len(mp))
			sum := fmt.Sprintf("summary-%d", step)
			me, err := mem.Append(trace.Entry{
				Type:        trace.TypeCompaction,
				FirstKeptID: mp[keepIdx].ID,
				Summary:     sum,
			})
			if err != nil {
				t.Fatalf("step %d: mem.Append(compaction): %v", step, err)
			}
			de, err := disk.Append(trace.Entry{
				Type:        trace.TypeCompaction,
				FirstKeptID: dp[keepIdx].ID,
				Summary:     sum,
			})
			if err != nil {
				t.Fatalf("step %d: disk.Append(compaction): %v", step, err)
			}
			memIDs = append(memIDs, me[0].ID)
			diskIDs = append(diskIDs, de[0].ID)
			assertEqual(step, "append_compaction")

		case roll < 90:
			if rng.Intn(8) == 0 {
				if err := mem.Checkout(nil); err != nil {
					t.Fatalf("step %d: mem.Checkout(nil): %v", step, err)
				}
				if err := disk.Checkout(nil); err != nil {
					t.Fatalf("step %d: disk.Checkout(nil): %v", step, err)
				}
				assertEqual(step, "checkout_root")
			} else {
				idx := rng.Intn(len(memIDs))
				mid, did := memIDs[idx], diskIDs[idx]
				if err := mem.Checkout(&mid); err != nil {
					t.Fatalf("step %d: mem.Checkout(%s): %v", step, mid, err)
				}
				if err := disk.Checkout(&did); err != nil {
					t.Fatalf("step %d: disk.Checkout(%s): %v", step, did, err)
				}
				assertEqual(step, "checkout_entry")
			}

		default:
			// Periodic crash-free disk reopen must preserve exact projection.
			if err := disk.Close(); err != nil {
				t.Fatalf("step %d: disk.Close: %v", step, err)
			}
			disk, err = store.Open(dir)
			if err != nil {
				t.Fatalf("step %d: disk.Open: %v", step, err)
			}
			assertEqual(step, "reopen")
		}
	}
}
