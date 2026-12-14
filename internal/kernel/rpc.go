package kernel

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"relay/internal/trace"
)

type jsonlSink struct {
	mu sync.Mutex
	w  io.Writer
}

func NewJSONLSink(w io.Writer) EgressSink { return &jsonlSink{w: w} }

func (s *jsonlSink) Emit(event Event) { s.EmitRaw(event) }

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
	FirstKeptID  string          `json:"first_kept_id,omitempty"`
	FoldBeforeID string          `json:"fold_before_id,omitempty"`
	TargetID    *string         `json:"target_id,omitempty"`
}

// ServeRPC runs the full-duplex NDJSON control loop over in until EOF.
func (k *Kernel) ServeRPC(in io.Reader) {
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
	k.emitRaw(ready)
	br := bufio.NewReaderSize(in, 64*1024)
	for {
		line, err := br.ReadString('\n')
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			k.handleFrame(trimmed)
		}
		if err != nil {
			break
		}
	}
	k.WaitIdle()
}

func (k *Kernel) handleFrame(raw string) {
	var f ingressFrame
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		k.emitError("", "invalid_frame", fmt.Sprintf("invalid JSON: %v", err))
		return
	}
	switch f.Type {
	case "append":
		entry, err := parseAppendEntry(f)
		if err != nil {
			k.emitError(f.ID, "invalid_frame", err.Error())
			return
		}
		queued, err := k.Append(entry)
		if err != nil {
			k.emitError(f.ID, "invalid_frame", err.Error())
			return
		}
		k.emitAck(f.ID, "append", map[string]any{"queued": queued})
	case "run":
		k.emitAck(f.ID, "run", map[string]any{"already_running": k.Run()})
	case "abort":
		k.emitAck(f.ID, "abort", map[string]any{"aborted": k.Abort()})
	case "checkout":
		if err := k.Checkout(f.TargetID); err != nil {
			code := "not_found"
			if errors.Is(err, ErrBusy) {
				code = "busy"
			}
			k.emitError(f.ID, code, err.Error())
			return
		}
		k.emitAck(f.ID, "checkout", map[string]any{"active_leaf_id": nullableID(k.Log.ActiveLeafID()), "active_branch": k.Log.ActiveBranch()})
	default:
		k.emitError(f.ID, "invalid_frame", fmt.Sprintf("unknown verb %q", f.Type))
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
		foldID := strings.TrimSpace(f.FoldBeforeID)
		if strings.TrimSpace(f.Summary) == "" && foldID == "" {
			return trace.Entry{}, fmt.Errorf("compaction requires non-empty summary or fold_before_id")
		}
		return trace.Entry{
			Type:         trace.TypeCompaction,
			Summary:      f.Summary,
			FirstKeptID:  strings.TrimSpace(f.FirstKeptID),
			FoldBeforeID: foldID,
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

func (k *Kernel) emitAck(id, verb string, extra map[string]any) {
	ev := map[string]any{"type": "ack", "verb": verb}
	if id != "" {
		ev["id"] = id
	}
	for key, val := range extra {
		ev[key] = val
	}
	k.emitRaw(ev)
}

func (k *Kernel) emitError(id, code, message string) {
	if id == "" {
		k.emit(Event{Type: "error", Code: code, Message: message})
		return
	}
	k.emitRaw(map[string]any{"type": "error", "id": id, "code": code, "message": message})
}

func (k *Kernel) emitRaw(v any) {
	if raw, ok := k.Egress.(interface{ EmitRaw(any) }); ok {
		raw.EmitRaw(v)
	}
}
