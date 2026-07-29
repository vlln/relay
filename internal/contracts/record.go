package contracts

import (
	"encoding/json"
	"fmt"
)

// Storage model v2 (ADR-0002): typed records replace map[string]any kernel events.
// Records live in records/<branch>.jsonl, one branch per file, line order is order.
// A record carries only data — pointers and session state live in the Manifest.

// Record type constants: the only five types allowed in records/*.jsonl (AR-001).
const (
	RecordTypeMessage            = "message"
	RecordTypeCompaction         = "compaction"
	RecordTypeBranchSummary      = "branch_summary"
	RecordTypeModelChange        = "model_change"
	RecordTypeModelOptionsChange = "model_options_change"
)

// Record is one line in a branch file. Common envelope is {id, type, timestamp};
// payload fields are populated according to Type (AR-002).
type Record struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`

	// message payload
	Message *MessagePayload `json:"message,omitempty"`

	// compaction payload (Summary/Details shared with branch_summary)
	Summary            string         `json:"summary,omitempty"`
	FirstKeptEntryID   string         `json:"firstKeptEntryId,omitempty"`
	TokensBefore       int            `json:"tokensBefore,omitempty"`
	MessageCountBefore int            `json:"messageCountBefore,omitempty"`
	FromID             string         `json:"fromId,omitempty"`
	Details            map[string]any `json:"details,omitempty"`

	// model_change payload
	Model         string `json:"model,omitempty"`
	ContextWindow int    `json:"contextWindow,omitempty"`

	// model_options_change payload
	Options *ModelOptions `json:"options,omitempty"`
}

// MessagePayload is the data of a message record. Content is a plain string or a
// content-block array, kept raw and interpreted via ContextMessage helpers.
type MessagePayload struct {
	Role         string          `json:"role"`
	Content      json.RawMessage `json:"content"`
	Model        string          `json:"model,omitempty"`
	Usage        *Usage          `json:"usage,omitempty"`
	StopReason   string          `json:"stopReason,omitempty"`
	ResponseID   string          `json:"responseId,omitempty"`
	CacheUsage   map[string]any  `json:"cacheUsage,omitempty"`
	Diagnostics  map[string]any  `json:"diagnostics,omitempty"`
	ErrorMessage string          `json:"errorMessage,omitempty"`
}

// Validate enforces the record type whitelist (AC-0001-E-1 runtime fallback;
// the compile-time guarantee comes from constructing records via this struct).
func (r *Record) Validate() error {
	switch r.Type {
	case RecordTypeMessage, RecordTypeCompaction, RecordTypeBranchSummary,
		RecordTypeModelChange, RecordTypeModelOptionsChange:
		return nil
	default:
		return fmt.Errorf("unknown record type %q", r.Type)
	}
}

// Manifest is the per-session metadata and pointer file (manifest.json),
// written atomically. It owns everything that is not pure conversation data.
type Manifest struct {
	SessionID string                 `json:"sessionId"`
	CreatedAt string                 `json:"createdAt"`
	Cwd       string                 `json:"cwd"`
	Name      string                 `json:"name,omitempty"`
	Lineage   *Lineage               `json:"lineage,omitempty"`
	HEAD      Head                   `json:"HEAD"`
	Branches  map[string]BranchEntry `json:"branches"`
}

// Lineage records fork provenance. Informational only — no structural dependency.
type Lineage struct {
	ParentSession string `json:"parentSession"`
	AtRecordID    string `json:"atRecordId"`
}

// Head is the active position. RecordID is tri-state: nil (JSON null) = take the
// branch file's last line on recovery; pointer to "" = branch start (before the
// branch's first record, projection along the branch is empty); otherwise the
// id of a specific record.
type Head struct {
	Branch   string  `json:"branch"`
	RecordID *string `json:"recordId"`
}

// BranchEntry registers one branch. Branch files not registered here are orphans
// (crashed rewind mid-write) and ignored on load. "main" is always present.
type BranchEntry struct {
	ParentBranch   string `json:"parentBranch,omitempty"`
	ParentRecordID string `json:"parentRecordId,omitempty"`
}
