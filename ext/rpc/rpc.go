// Package rpc provides the Layer 1 full-duplex NDJSON stdin/stdout RPC server
// adapter over Layer 0's internal/kernel state machine.
package rpc

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"relay/internal/kernel"
	"relay/internal/trace"
)

type jsonlSink struct {
	mu sync.Mutex
	w  io.Writer
}

// NewJSONLSink returns a thread-safe EgressSink that writes newline-delimited JSON frames to w.
func NewJSONLSink(w io.Writer) kernel.EgressSink { return &jsonlSink{w: w} }

func (s *jsonlSink) Emit(event kernel.Event) { s.EmitRaw(event) }

func (s *jsonlSink) EmitRaw(event any) {
	b, err := json.Marshal(event)
	if err != nil {
		return
	}
	s.mu.Lock()
	_, _ = s.w.Write(append(b, '\n'))
	s.mu.Unlock()
}

type ingressFrame struct {
	ID          string          `json:"id,omitempty"`
	Type        string          `json:"type"`
	Kind        string          `json:"kind,omitempty"`
	Source      string          `json:"source,omitempty"`
	Ephemeral   bool            `json:"ephemeral,omitempty"`
	Content     json.RawMessage `json:"content,omitempty"`
	Summary     string          `json:"summary,omitempty"`
	FirstKeptID string          `json:"first_kept_id,omitempty"`
	TargetID    *string         `json:"target_id,omitempty"`
}

func nullableID(id string) any {
	if id == "" {
		return nil
	}
	return id
}

func emitRaw(k *kernel.Kernel, v any) {
	if raw, ok := k.Egress.(interface{ EmitRaw(any) }); ok {
		raw.EmitRaw(v)
	}
}

func emitAck(k *kernel.Kernel, id, verb string, extra map[string]any) {
	ev := map[string]any{"type": "ack", "verb": verb}
	if id != "" {
		ev["id"] = id
	}
	for key, val := range extra {
		ev[key] = val
	}
	emitRaw(k, ev)
}

func emitError(k *kernel.Kernel, id, code, message string) {
	if id == "" {
		if k.Egress != nil {
			k.Egress.Emit(kernel.Event{Type: "error", Code: code, Message: message})
		}
		return
	}
	emitRaw(k, map[string]any{"type": "error", "id": id, "code": code, "message": message})
}

// Serve runs the full-duplex NDJSON control loop over in until EOF.
func Serve(k *kernel.Kernel, in io.Reader) {
	hdr := k.Log.Header()
	ready := map[string]any{
		"type":                "ready",
		"session_id":          hdr.ID,
		"profile_fingerprint": hdr.ProfileFingerprint,
		"active_leaf_id":      nullableID(k.Log.ActiveLeafID()),
		"active_branch":       k.Log.ActiveBranch(),
	}
	if pending := k.PendingToolUses(); len(pending) > 0 {
		ready["pending_tool_uses"] = pending
	}
	emitRaw(k, ready)
	br := bufio.NewReaderSize(in, 64*1024)
	for {
		line, err := br.ReadString('\n')
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			handleFrame(k, trimmed)
		}
		if err != nil {
			break
		}
	}
	k.WaitIdle()
}

func handleFrame(k *kernel.Kernel, raw string) {
	var f ingressFrame
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		emitError(k, "", "invalid_frame", fmt.Sprintf("invalid JSON: %v", err))
		return
	}
	switch f.Type {
	case "append":
		entry, err := parseAppendEntry(f)
		if err != nil {
			emitError(k, f.ID, "invalid_frame", err.Error())
			return
		}
		queued, err := k.Append(entry)
		if err != nil {
			emitError(k, f.ID, "invalid_frame", err.Error())
			return
		}
		emitAck(k, f.ID, "append", map[string]any{"queued": queued})
	case "run":
		emitAck(k, f.ID, "run", map[string]any{"already_running": k.Run()})
	case "abort":
		emitAck(k, f.ID, "abort", map[string]any{"aborted": k.Abort()})
	case "checkout":
		if err := k.Checkout(f.TargetID); err != nil {
			code := "not_found"
			if errors.Is(err, kernel.ErrBusy) {
				code = "busy"
			}
			emitError(k, f.ID, code, err.Error())
			return
		}
		emitAck(k, f.ID, "checkout", map[string]any{"active_leaf_id": nullableID(k.Log.ActiveLeafID()), "active_branch": k.Log.ActiveBranch()})
	default:
		emitError(k, f.ID, "invalid_frame", fmt.Sprintf("unknown verb %q", f.Type))
	}
}

func parseAppendEntry(f ingressFrame) (trace.Entry, error) {
	kind := f.Kind
	if kind == "" {
		kind = trace.TypeObservation
	}
	switch kind {
	case trace.TypeObservation:
		src := strings.TrimSpace(f.Source)
		if src == "" {
			src = trace.SourceUser
		}
		blocks, err := parseContentBlocks(f.Content)
		if err != nil {
			return trace.Entry{}, err
		}
		return trace.Entry{Type: trace.TypeObservation, Source: src, Ephemeral: trace.BoolPtr(f.Ephemeral), Content: blocks}, nil
	case trace.TypeCompaction:
		if strings.TrimSpace(f.Summary) == "" {
			return trace.Entry{}, fmt.Errorf("compaction requires non-empty summary")
		}
		return trace.Entry{
			Type:        trace.TypeCompaction,
			Summary:     f.Summary,
			FirstKeptID: strings.TrimSpace(f.FirstKeptID),
		}, nil
	default:
		return trace.Entry{}, fmt.Errorf("unsupported append kind %q", kind)
	}
}

func parseContentBlocks(raw json.RawMessage) ([]trace.Block, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("observation requires content")
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return []trace.Block{{Type: trace.BlockText, Text: s}}, nil
	}
	var blocks []trace.Block
	if err := json.Unmarshal(raw, &blocks); err != nil || len(blocks) == 0 {
		return nil, fmt.Errorf("content must be string or non-empty block array")
	}
	return blocks, nil
}
