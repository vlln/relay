// Package store implements the Layer 1 AHS v4-aligned POSIX filesystem Store
// (manifest.json + records/<branch>.jsonl + CAS blobs/sha256-<hex> + .lock),
// static cross-profile Fork, and disk EffectiveProfile loading.
package store

import (
	"crypto/rand"
	"encoding/hex"
	"time"

	"relay/internal/trace"
)

const (
	TypeSession     = trace.TypeSession
	TypeObservation = trace.TypeObservation
	TypeAction      = trace.TypeAction
	TypeCompaction  = trace.TypeCompaction

	BlockText       = trace.BlockText
	BlockThinking   = trace.BlockThinking
	BlockToolUse    = trace.BlockToolUse
	BlockToolResult = trace.BlockToolResult
	BlockMedia      = trace.BlockMedia

	SourceUser = trace.SourceUser
	SourceTool = trace.SourceTool

	DefaultBlobThreshold = 64 * 1024 // 64 KiB (matches AHS v4 default)
	BlobPreviewChars     = 256       // 256 runes (matches AHS v4 default)
)

type (
	BlobRef       = trace.BlobRef
	Block         = trace.Block
	Usage         = trace.Usage
	BranchMeta    = trace.BranchMeta
	HeadPointer   = trace.HeadPointer
	SessionHeader = trace.SessionHeader
	Entry         = trace.Entry
	ModelMessage  = trace.ModelMessage
	ModelRequest  = trace.ModelRequest
)

var (
	ErrProfileMismatch = trace.ErrProfileMismatch
	_ trace.Store      = (*Log)(nil)
)

func BoolPtr(v bool) *bool { return trace.BoolPtr(v) }
func NewID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
func NowTS() string        { return time.Now().UTC().Format(time.RFC3339Nano) }

type ForkResult struct {
	SessionID                string `json:"session_id"`
	SessionDir               string `json:"session_dir"`
	ProfileFingerprint       string `json:"profile_fingerprint"`
	ParentSession            string `json:"parent_session"`
	ParentProfileFingerprint string `json:"parent_profile_fingerprint"`
	ForkedFrom               string `json:"forked_from"`
	ForkBoundary             string `json:"fork_boundary"`
}
