// Package trace defines Relay v3's pure causal-DAG types, projection algebra,
// Store interface, and zero-disk MemStore with zero OS/filesystem imports.
package trace

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"

	"relay/internal/profile"
)

const (
	TypeSession     = "session"
	TypeObservation = "observation"
	TypeAction      = "action"
	TypeCompaction  = "compaction"

	BlockText       = "text"
	BlockThinking   = "thinking"
	BlockToolUse    = "tool_use"
	BlockToolResult = "tool_result"
	BlockMedia      = "media"

	SourceUser = "user"
	SourceTool = "tool"

	DefaultBlobThreshold = 64 * 1024 // 64 KiB (matches AHS v4 default)
	BlobPreviewChars     = 256       // 256 runes (matches AHS v4 default)
)

// BlobRef references an immutable, content-addressed raw payload in blobs/sha256-<sha256>.
// Field names match AHS v4 BlobRefSchema 1-to-1.
type BlobRef struct {
	Type       string `json:"type"`
	SHA256     string `json:"sha256"`
	MediaType  string `json:"mediaType"`
	ByteLength int    `json:"byteLength"`
	Preview    string `json:"preview,omitempty"`
}

type Block struct {
	Type       string            `json:"type"`
	Text       string            `json:"text,omitempty"`
	Opaque     map[string]string `json:"opaque,omitempty"`
	ID         string            `json:"id,omitempty"`
	Name       string            `json:"name,omitempty"`
	Input      map[string]any    `json:"input,omitempty"`
	ToolUseID  string            `json:"tool_use_id,omitempty"`
	Content    string            `json:"content,omitempty"`
	IsError    bool              `json:"is_error,omitempty"`
	MediaType  string            `json:"media_type,omitempty"`
	Data       string            `json:"data,omitempty"`
	Label      string            `json:"label,omitempty"`
	BlobRef    *BlobRef          `json:"blob_ref,omitempty"`
	SessionIDs []string          `json:"session_ids,omitempty"`
}

type Usage struct {
	Input       int `json:"input,omitempty"`
	Output      int `json:"output,omitempty"`
	CacheRead   int `json:"cache_read,omitempty"`
	CacheWrite  int `json:"cache_write,omitempty"`
	TotalTokens int `json:"total_tokens,omitempty"`
}

type BranchMeta struct {
	ParentBranch   *string `json:"parentBranch"`
	ParentRecordID *string `json:"parentRecordId"`
	CreatedAt      string  `json:"createdAt,omitempty"`
}

type HeadPointer struct {
	Branch   string  `json:"branch"`
	RecordID *string `json:"recordId,omitempty"` // nil means tail of Branch
}

// SessionHeader is persisted in <session-dir>/manifest.json (or held in memory by MemStore).
type SessionHeader struct {
	Type                     string                `json:"type"`
	Version                  int                   `json:"version"`
	ID                       string                `json:"id"`
	TS                       string                `json:"ts"`
	ProfileFingerprint       string                `json:"profile_fingerprint"`
	Branches                 map[string]BranchMeta `json:"branches"`
	HEAD                     HeadPointer           `json:"HEAD"`
	ParentSession            *string               `json:"parent_session,omitempty"`
	ParentProfileFingerprint *string               `json:"parent_profile_fingerprint,omitempty"`
	ForkedFrom               *string               `json:"forked_from,omitempty"`
	ForkBoundary             *string               `json:"fork_boundary,omitempty"`
}

type Entry struct {
	Type        string            `json:"type"`
	ID          string            `json:"id"`
	TS          string            `json:"ts"`
	Source      string            `json:"source,omitempty"`
	Ephemeral   *bool             `json:"ephemeral,omitempty"`
	Content     []Block           `json:"content,omitempty"`
	StopReason  string            `json:"stop_reason,omitempty"`
	Opaque      map[string]string `json:"opaque,omitempty"`
	Usage       *Usage            `json:"usage,omitempty"`
	Error       *string           `json:"error,omitempty"`
	Summary     string            `json:"summary,omitempty"`
	FirstKeptID string            `json:"first_kept_id,omitempty"`
}

func BoolPtr(v bool) *bool        { return &v }
func (e Entry) IsEphemeral() bool { return e.Ephemeral != nil && *e.Ephemeral }

type ModelMessage struct {
	Role    string  `json:"role"`
	Content []Block `json:"content"`
}

type ModelRequest struct {
	System   string                    `json:"system"`
	Messages []ModelMessage            `json:"messages"`
	Tools    []profile.ToolDeclaration `json:"tools,omitempty"`
	Model    string                    `json:"model"`
	Options  profile.Options           `json:"options"`
}

type ForkResult struct {
	SessionID                string `json:"session_id"`
	SessionDir               string `json:"session_dir"`
	ProfileFingerprint       string `json:"profile_fingerprint"`
	ParentSession            string `json:"parent_session"`
	ParentProfileFingerprint string `json:"parent_profile_fingerprint"`
	ForkedFrom               string `json:"forked_from"`
	ForkBoundary             string `json:"fork_boundary"`
}

var ErrProfileMismatch = errors.New("profile fingerprint mismatch")

type entryLoc struct {
	branch string
	idx    int
}

func NewID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func NowTS() string { return time.Now().UTC().Format(time.RFC3339Nano) }
