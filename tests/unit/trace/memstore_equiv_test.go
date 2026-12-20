package trace_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"relay/ext/store"
	"relay/internal/profile"
	"relay/internal/trace"
)

func assertStoresEqual(t testing.TB, step string, prof *profile.EffectiveProfile, mem trace.Store, disk trace.Store) {
	t.Helper()
	if mem.ActiveLeafID() != disk.ActiveLeafID() {
		t.Fatalf("%s: ActiveLeafID mismatch: mem=%q disk=%q", step, mem.ActiveLeafID(), disk.ActiveLeafID())
	}
	mp := mem.ActivePath()
	dp := disk.ActivePath()
	if len(mp) != len(dp) {
		t.Fatalf("%s: ActivePath len mismatch: mem=%d disk=%d", step, len(mp), len(dp))
	}
	for i := range mp {
		if mp[i].ID != dp[i].ID || mp[i].Type != dp[i].Type || mp[i].Source != dp[i].Source ||
			mp[i].Summary != dp[i].Summary || mp[i].FirstKeptID != dp[i].FirstKeptID ||
			!reflect.DeepEqual(mp[i].Content, dp[i].Content) || !reflect.DeepEqual(mp[i].Opaque, dp[i].Opaque) {
			t.Fatalf("%s: ActivePath[%d] mismatch:\n  mem =%+v\n  disk=%+v", step, i, mp[i], dp[i])
		}
	}
	mProj, err := json.Marshal(trace.ProjectStore(prof, mem))
	if err != nil {
		t.Fatalf("%s: marshal mem Project: %v", step, err)
	}
	dProj, err := json.Marshal(trace.ProjectStore(prof, disk))
	if err != nil {
		t.Fatalf("%s: marshal disk Project: %v", step, err)
	}
	if string(mProj) != string(dProj) {
		t.Fatalf("%s: Project() mismatch:\n  mem =%s\n  disk=%s", step, mProj, dProj)
	}
}

func TestMemStoreVsDiskLogEquivalence(t *testing.T) {
	prof, err := profile.New(profile.Manifest{
		Version:  3,
		Name:     "equiv",
		Provider: profile.ProviderConfig{Model: "m-equiv"},
		Tools:    []profile.ToolDeclaration{{Name: "echo", Description: "echo"}},
	}, "sys prompt")
	if err != nil {
		t.Fatal(err)
	}

	mem := trace.NewMemStore("equiv-sess", prof.Fingerprint)
	disk, err := store.OpenOrCreate(filepath.Join(t.TempDir(), "sess"), "equiv-sess", prof.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()
	defer mem.Close()

	appendBoth := func(step string, e trace.Entry) {
		t.Helper()
		if _, err := mem.Append(e); err != nil {
			t.Fatalf("%s mem.Append: %v", step, err)
		}
		if _, err := disk.Append(e); err != nil {
			t.Fatalf("%s disk.Append: %v", step, err)
		}
		assertStoresEqual(t, step, prof, mem, disk)
	}
	checkoutBoth := func(step string, target *string) {
		t.Helper()
		if err := mem.Checkout(target); err != nil {
			t.Fatalf("%s mem.Checkout: %v", step, err)
		}
		if err := disk.Checkout(target); err != nil {
			t.Fatalf("%s disk.Checkout: %v", step, err)
		}
		assertStoresEqual(t, step, prof, mem, disk)
	}

	// 1. Linear turn + ephemeral + tool_use + tool_result + opaque state
	appendBoth("u1", trace.Entry{ID: "e1", TS: "2026-01-01T00:00:01Z", Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "hello"}}})
	appendBoth("ephem", trace.Entry{ID: "e2", TS: "2026-01-01T00:00:02Z", Type: trace.TypeObservation, Source: trace.SourceUser, Ephemeral: trace.BoolPtr(true), Content: []trace.Block{{Type: trace.BlockText, Text: "temp note"}}})
	appendBoth("a1_tool", trace.Entry{
		ID: "e3", TS: "2026-01-01T00:00:03Z", Type: trace.TypeAction, StopReason: "tool_use",
		Opaque: map[string]string{"response_id": "resp_1"},
		Content: []trace.Block{
			{Type: trace.BlockThinking, Text: "think", Opaque: map[string]string{"signature": "sig_1"}},
			{Type: trace.BlockToolUse, ID: "tc1", Name: "echo", Input: map[string]any{"x": "1"}},
		},
	})
	appendBoth("t1", trace.Entry{ID: "e4", TS: "2026-01-01T00:00:04Z", Type: trace.TypeObservation, Source: trace.SourceTool, Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: "tc1", Content: "ok"}}})
	appendBoth("a2", trace.Entry{ID: "e5", TS: "2026-01-01T00:00:05Z", Type: trace.TypeAction, StopReason: "end_turn", Content: []trace.Block{{Type: trace.BlockText, Text: "done"}}})

	// 2. Compaction with first_kept_id + monotonic second compaction
	appendBoth("c1", trace.Entry{ID: "e6", TS: "2026-01-01T00:00:06Z", Type: trace.TypeCompaction, Summary: "sum1", FirstKeptID: "e4"})
	appendBoth("u2", trace.Entry{ID: "e7", TS: "2026-01-01T00:00:07Z", Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "after c1"}}})
	// Attempt to resurrect e1 via earlier FirstKeptID must be monotonically clamped identically.
	appendBoth("c2_mono", trace.Entry{ID: "e8", TS: "2026-01-01T00:00:08Z", Type: trace.TypeCompaction, Summary: "sum2", FirstKeptID: "e1"})

	// 3. Checkout interior node e3 -> mint new branch on next append
	e3 := "e3"
	checkoutBoth("co_e3", &e3)
	appendBoth("alt_t1", trace.Entry{ID: "e9", TS: "2026-01-01T00:00:09Z", Type: trace.TypeObservation, Source: trace.SourceTool, Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: "tc1", Content: "alt"}}})

	// 4. Checkout(nil) -> fresh empty root branch
	checkoutBoth("co_nil", nil)
	appendBoth("fresh_u", trace.Entry{ID: "e10", TS: "2026-01-01T00:00:10Z", Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "brand new"}}})
}

func FuzzMemStoreEquivalence(f *testing.F) {
	f.Add([]byte{0, 2, 3, 4, 5, 6, 0, 7, 0})
	f.Add([]byte{0, 1, 2, 5, 0, 6, 0, 5, 7, 0})

	prof, err := profile.New(profile.Manifest{
		Version:  3,
		Name:     "fuzz-equiv",
		Provider: profile.ProviderConfig{Model: "m-fuzz"},
		Tools:    []profile.ToolDeclaration{{Name: "t", Description: "t"}},
	}, "sys")
	if err != nil {
		f.Fatal(err)
	}

	f.Fuzz(func(t *testing.T, ops []byte) {
		if len(ops) > 32 {
			ops = ops[:32]
		}
		mem := trace.NewMemStore("fuzz-sess", prof.Fingerprint)
		disk, err := store.OpenOrCreate(filepath.Join(t.TempDir(), "sess"), "fuzz-sess", prof.Fingerprint)
		if err != nil {
			t.Fatal(err)
		}
		defer disk.Close()
		defer mem.Close()

		var ids []string
		for i, b := range ops {
			id := fmt.Sprintf("e%d", i)
			ts := fmt.Sprintf("2026-01-01T00:00:%02dZ", i%60)
			op := b % 8
			switch op {
			case 0: // user observation
				e := trace.Entry{ID: id, TS: ts, Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: fmt.Sprintf("u%d", i)}}}
				_, _ = mem.Append(e)
				_, _ = disk.Append(e)
				ids = append(ids, id)
			case 1: // ephemeral observation
				e := trace.Entry{ID: id, TS: ts, Type: trace.TypeObservation, Source: trace.SourceUser, Ephemeral: trace.BoolPtr(true), Content: []trace.Block{{Type: trace.BlockText, Text: "ephem"}}}
				_, _ = mem.Append(e)
				_, _ = disk.Append(e)
				ids = append(ids, id)
			case 2: // action with text
				e := trace.Entry{ID: id, TS: ts, Type: trace.TypeAction, StopReason: "end_turn", Content: []trace.Block{{Type: trace.BlockText, Text: fmt.Sprintf("a%d", i)}}}
				_, _ = mem.Append(e)
				_, _ = disk.Append(e)
				ids = append(ids, id)
			case 3: // action with tool_use
				e := trace.Entry{ID: id, TS: ts, Type: trace.TypeAction, StopReason: "tool_use", Content: []trace.Block{{Type: trace.BlockToolUse, ID: fmt.Sprintf("tc%d", i), Name: "t", Input: map[string]any{"k": i}}}}
				_, _ = mem.Append(e)
				_, _ = disk.Append(e)
				ids = append(ids, id)
			case 4: // tool_result
				tcID := fmt.Sprintf("tc%d", max(0, i-1))
				e := trace.Entry{ID: id, TS: ts, Type: trace.TypeObservation, Source: trace.SourceTool, Content: []trace.Block{{Type: trace.BlockToolResult, ToolUseID: tcID, Content: "res"}}}
				_, _ = mem.Append(e)
				_, _ = disk.Append(e)
				ids = append(ids, id)
			case 5: // compaction
				kept := ""
				if len(ids) > 0 && (b/8)%2 == 1 {
					kept = ids[int(b/16)%len(ids)]
				}
				e := trace.Entry{ID: id, TS: ts, Type: trace.TypeCompaction, Summary: fmt.Sprintf("s%d", i), FirstKeptID: kept}
				_, mErr := mem.Append(e)
				_, dErr := disk.Append(e)
				if (mErr == nil) != (dErr == nil) {
					t.Fatalf("step_%d_op_5 compaction err parity mismatch: mem=%v disk=%v", i, mErr, dErr)
				}
				if mErr == nil {
					ids = append(ids, id)
				}
			case 6: // checkout existing entry
				if len(ids) > 0 {
					target := ids[int(b/8)%len(ids)]
					_ = mem.Checkout(&target)
					_ = disk.Checkout(&target)
				}
			case 7: // checkout nil (fresh root branch)
				_ = mem.Checkout(nil)
				_ = disk.Checkout(nil)
			}
			assertStoresEqual(t, fmt.Sprintf("step_%d_op_%d", i, op), prof, mem, disk)
		}
	})
}

func TestSemanticProfileAndOpaqueForkContract(t *testing.T) {
	// 1. profile.Parse allows zero-HTTP manifest (no protocol, no base_url) and rejects unknown fields.
	minJSON := []byte(`{"version":3,"name":"local","provider":{"model":"qwen-local"}}`)
	pMin, err := profile.Parse(minJSON, []byte("sys"))
	if err != nil {
		t.Fatalf("Parse minimal transport-free manifest failed: %v", err)
	}
	if _, err := profile.Parse([]byte(`{"version":3,"name":"bad","unknown_key":1,"provider":{"model":"m"}}`), nil); err == nil {
		t.Fatalf("expected Parse to reject unknown manifest field")
	}

	// 2. Semantic fingerprint must be invariant to ALL 5 transport/deployment fields.
	httpJSON := []byte(`{
		"version": 3,
		"name": "local",
		"provider": {
			"protocol": "openai_chat",
			"base_url": "https://gateway.internal/v1",
			"api_key_env": "MY_KEY",
			"headers": {"X-Env": "prod"},
			"model": "qwen-local"
		},
		"options": {"timeout_ms": 9999}
	}`)
	pHTTP, err := profile.Parse(httpJSON, []byte("sys"))
	if err != nil {
		t.Fatalf("Parse http manifest failed: %v", err)
	}
	if pMin.Fingerprint != pHTTP.Fingerprint {
		t.Fatalf("fingerprint drifted on transport-only fields: %s vs %s", pMin.Fingerprint, pHTTP.Fingerprint)
	}

	// 3. Semantic field changes MUST change fingerprint.
	diffModel, _ := profile.Parse([]byte(`{"version":3,"name":"local","provider":{"model":"qwen-local-v2"}}`), []byte("sys"))
	diffSys, _ := profile.Parse(minJSON, []byte("sys-v2"))
	if diffModel.Fingerprint == pMin.Fingerprint || diffSys.Fingerprint == pMin.Fingerprint {
		t.Fatalf("semantic change failed to alter fingerprint")
	}

	// 4. Fork stripOpaque=true strips BOTH Block.Opaque and Entry.Opaque; stripOpaque=false preserves both.
	tmp := t.TempDir()
	profDirA := filepath.Join(tmp, "profA")
	profDirB := filepath.Join(tmp, "profB")
	for dir, model := range map[string]string{profDirA: "model-a", profDirB: "model-b"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(fmt.Sprintf(`{"version":3,"name":"p","provider":{"model":%q}}`, model)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	profA, err := store.LoadProfile(profDirA)
	if err != nil {
		t.Fatal(err)
	}
	srcDir := filepath.Join(tmp, "src")
	srcLog, err := store.OpenOrCreate(srcDir, "src", profA.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srcLog.Append(
		trace.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "hi"}}},
		trace.Entry{
			Type:       trace.TypeAction,
			StopReason: "end_turn",
			Opaque:     map[string]string{"response_id": "resp_secret_99"},
			Content: []trace.Block{
				{Type: trace.BlockThinking, Text: "plan", Opaque: map[string]string{"signature": "sig_secret_99"}},
				{Type: trace.BlockText, Text: "answer"},
			},
		},
	); err != nil {
		t.Fatal(err)
	}
	srcLog.Close()

	dstStrip := filepath.Join(tmp, "dst_strip")
	if _, err := store.Fork(srcDir, dstStrip, "", profDirB, true); err != nil {
		t.Fatalf("Fork(stripOpaque=true): %v", err)
	}
	strippedLog, err := store.Open(dstStrip)
	if err != nil {
		t.Fatal(err)
	}
	defer strippedLog.Close()
	for _, e := range strippedLog.ActivePath() {
		if e.Type == trace.TypeAction {
			if len(e.Opaque) != 0 {
				t.Fatalf("expected Entry.Opaque stripped, got %v", e.Opaque)
			}
			for _, b := range e.Content {
				if len(b.Opaque) != 0 {
					t.Fatalf("expected Block.Opaque stripped, got %v", b.Opaque)
				}
			}
		}
	}

	dstKeep := filepath.Join(tmp, "dst_keep")
	if _, err := store.Fork(srcDir, dstKeep, "", profDirB, false); err != nil {
		t.Fatalf("Fork(stripOpaque=false): %v", err)
	}
	keptLog, err := store.Open(dstKeep)
	if err != nil {
		t.Fatal(err)
	}
	defer keptLog.Close()
	var sawEntryOpaque, sawBlockOpaque bool
	for _, e := range keptLog.ActivePath() {
		if e.Type == trace.TypeAction {
			if e.Opaque["response_id"] == "resp_secret_99" {
				sawEntryOpaque = true
			}
			for _, b := range e.Content {
				if b.Opaque["signature"] == "sig_secret_99" {
					sawBlockOpaque = true
				}
			}
		}
	}
	if !sawEntryOpaque || !sawBlockOpaque {
		t.Fatalf("expected stripOpaque=false to preserve both Entry.Opaque and Block.Opaque")
	}
}
