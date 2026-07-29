package contracts

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRecordRoundTripAllTypes(t *testing.T) {
	tests := []struct {
		name   string
		record Record
	}{
		{
			name: "message with full payload",
			record: Record{
				ID:        "r1",
				Type:      RecordTypeMessage,
				Timestamp: "2026-07-28T00:00:00Z",
				Message: &MessagePayload{
					Role:         "assistant",
					Content:      json.RawMessage(`"hello"`),
					Model:        "m1",
					Usage:        &Usage{Input: 10, Output: 20},
					StopReason:   "end_turn",
					ResponseID:   "resp1",
					CacheUsage:   map[string]any{"cacheRead": 5},
					Diagnostics:  map[string]any{"source": "test"},
					ErrorMessage: "boom",
				},
			},
		},
		{
			name: "message minimal",
			record: Record{
				ID:        "r2",
				Type:      RecordTypeMessage,
				Timestamp: "2026-07-28T00:00:00Z",
				Message:   &MessagePayload{Role: "user", Content: json.RawMessage(`"hi"`)},
			},
		},
		{
			name: "compaction",
			record: Record{
				ID:                 "r3",
				Type:               RecordTypeCompaction,
				Timestamp:          "2026-07-28T00:00:00Z",
				Summary:            "sum",
				FirstKeptEntryID:   "r2",
				TokensBefore:       1000,
				MessageCountBefore: 7,
				Model:              "m1",
				Details:            map[string]any{"chunks": 1},
			},
		},
		{
			name: "branch_summary",
			record: Record{
				ID:        "r4",
				Type:      RecordTypeBranchSummary,
				Timestamp: "2026-07-28T00:00:00Z",
				Summary:   "branch sum",
				FromID:    "r1",
			},
		},
		{
			name: "model_change",
			record: Record{
				ID:            "r5",
				Type:          RecordTypeModelChange,
				Timestamp:     "2026-07-28T00:00:00Z",
				Model:         "m2",
				ContextWindow: 128000,
			},
		},
		{
			name: "model_options_change",
			record: Record{
				ID:        "r6",
				Type:      RecordTypeModelOptionsChange,
				Timestamp: "2026-07-28T00:00:00Z",
				Options:   &ModelOptions{MaxTokens: 4096, CacheRetention: "1h"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := json.Marshal(tt.record)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var got Record
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			again, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("re-marshal: %v", err)
			}
			if string(data) != string(again) {
				t.Fatalf("round-trip mismatch:\nfirst:  %s\nsecond: %s", data, again)
			}
			if got.Type != tt.record.Type || got.ID != tt.record.ID {
				t.Fatalf("envelope mismatch: got %+v", got)
			}
		})
	}
}

func TestRecordOmitsAbsentPayload(t *testing.T) {
	r := Record{
		ID:        "r1",
		Type:      RecordTypeMessage,
		Timestamp: "2026-07-28T00:00:00Z",
		Message:   &MessagePayload{Role: "user", Content: json.RawMessage(`"hi"`)},
	}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(data)
	for _, banned := range []string{"parentId", "targetId", "summary", "fromId", "options", "contextWindow", `"name"`} {
		if strings.Contains(s, banned) {
			t.Fatalf("record JSON contains banned/absent key %q: %s", banned, s)
		}
	}
	if !strings.Contains(s, `"message"`) {
		t.Fatalf("record JSON missing message payload: %s", s)
	}
}

func TestRecordValidateTypes(t *testing.T) {
	valid := []string{
		RecordTypeMessage, RecordTypeCompaction, RecordTypeBranchSummary,
		RecordTypeModelChange, RecordTypeModelOptionsChange,
	}
	for _, ty := range valid {
		r := Record{ID: "x", Type: ty, Timestamp: "t"}
		if err := r.Validate(); err != nil {
			t.Fatalf("type %s should validate: %v", ty, err)
		}
	}
	for _, ty := range []string{"", "leaf", "session", "session_info", "bogus"} {
		r := Record{ID: "x", Type: ty, Timestamp: "t"}
		if err := r.Validate(); err == nil {
			t.Fatalf("type %q should be rejected", ty)
		}
	}
}

func TestHeadRecordIDThreeStates(t *testing.T) {
	// null → nil
	var h1 Head
	if err := json.Unmarshal([]byte(`{"branch":"main","recordId":null}`), &h1); err != nil {
		t.Fatalf("unmarshal null: %v", err)
	}
	if h1.RecordID != nil {
		t.Fatalf("null should decode to nil, got %q", *h1.RecordID)
	}
	data, _ := json.Marshal(h1)
	if !strings.Contains(string(data), `"recordId":null`) {
		t.Fatalf("nil should marshal to null: %s", data)
	}

	// "" → branch start sentinel
	var h2 Head
	if err := json.Unmarshal([]byte(`{"branch":"main","recordId":""}`), &h2); err != nil {
		t.Fatalf("unmarshal empty: %v", err)
	}
	if h2.RecordID == nil || *h2.RecordID != "" {
		t.Fatalf("empty string should decode to non-nil empty pointer, got %+v", h2.RecordID)
	}
	data, _ = json.Marshal(h2)
	if !strings.Contains(string(data), `"recordId":""`) {
		t.Fatalf("empty pointer should marshal to empty string: %s", data)
	}

	// specific record
	var h3 Head
	if err := json.Unmarshal([]byte(`{"branch":"b2","recordId":"r9"}`), &h3); err != nil {
		t.Fatalf("unmarshal value: %v", err)
	}
	if h3.RecordID == nil || *h3.RecordID != "r9" {
		t.Fatalf("value should decode to pointer, got %+v", h3.RecordID)
	}
}

func TestManifestRoundTrip(t *testing.T) {
	empty := ""
	m := Manifest{
		SessionID: "s1",
		CreatedAt: "2026-07-28T00:00:00Z",
		Cwd:       "/tmp",
		Name:      "session-name",
		Lineage:   &Lineage{ParentSession: "s0", AtRecordID: "r7"},
		HEAD:      Head{Branch: "b2", RecordID: &empty},
		Branches: map[string]BranchEntry{
			"main": {},
			"b2":   {ParentBranch: "main", ParentRecordID: "r3"},
		},
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got Manifest
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.HEAD.Branch != "b2" || got.HEAD.RecordID == nil || *got.HEAD.RecordID != "" {
		t.Fatalf("HEAD mismatch: %+v", got.HEAD)
	}
	if got.Branches["b2"].ParentRecordID != "r3" {
		t.Fatalf("branches mismatch: %+v", got.Branches)
	}
	if got.Lineage == nil || got.Lineage.AtRecordID != "r7" {
		t.Fatalf("lineage mismatch: %+v", got.Lineage)
	}

	// optional fields omitted when absent
	minimal := Manifest{SessionID: "s2", CreatedAt: "t", Cwd: "/x", HEAD: Head{Branch: "main"}, Branches: map[string]BranchEntry{"main": {}}}
	data, _ = json.Marshal(minimal)
	s := string(data)
	for _, banned := range []string{"lineage", `"name"`} {
		if strings.Contains(s, banned) {
			t.Fatalf("minimal manifest should omit %q: %s", banned, s)
		}
	}
}
