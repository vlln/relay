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

	DefaultBlobThreshold = trace.DefaultBlobThreshold
	BlobPreviewChars     = trace.BlobPreviewChars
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
	ForkResult    = trace.ForkResult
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
