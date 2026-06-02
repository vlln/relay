package runtime

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"

	"relay-go/internal/contracts"
)

// NewUUID generates a random UUID v4 string for event identification.
func NewUUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ---- EgressSink implementations ----

// TextEgressSink outputs plain text, suitable for CLI interaction and simple pipes.
type TextEgressSink struct{}

func (s *TextEgressSink) OnEvent(event map[string]any) {
	eventType, _ := event["type"].(string)

	// Extract text from message entries
	if eventType == "message" {
		msg, _ := event["message"].(map[string]any)
		if msg == nil {
			return
		}
		role, _ := msg["role"].(string)
		if role != "assistant" {
			return
		}
		content, _ := msg["content"].([]any)
		for _, block := range content {
			bm, ok := block.(map[string]any)
			if !ok {
				continue
			}
			if bm["type"] == "text" {
				text, _ := bm["text"].(string)
				if text != "" {
					fmt.Println(text)
				}
			}
		}
		return
	}

	// Result is a turn boundary summary. Text mode prints assistant message
	// content directly, so printing result too would duplicate responses.
	if eventType == "result" {
		return
	}

	// Print error messages
	if eventType == "error" {
		msg, _ := event["message"].(string)
		subtype, _ := event["subtype"].(string)
		fmt.Printf("[%s] %s\n", subtype, msg)
		return
	}
}

func (s *TextEgressSink) Flush() {
	os.Stdout.Sync()
	os.Stderr.Sync()
}

// StreamJsonEgressSink outputs machine-friendly JSON events, one per line.
type StreamJsonEgressSink struct {
	includePartial bool
}

// NewStreamJsonEgressSink creates a stream-json egress sink.
func NewStreamJsonEgressSink(includePartial bool) *StreamJsonEgressSink {
	return &StreamJsonEgressSink{includePartial: includePartial}
}

func (s *StreamJsonEgressSink) emit(event map[string]any) {
	data, err := json.Marshal(event)
	if err != nil {
		fmt.Fprintf(os.Stderr, "stream-json: marshal error: %v\n", err)
		return
	}
	os.Stdout.Write(append(data, '\n'))
}

func (s *StreamJsonEgressSink) OnEvent(event map[string]any) {
	eventType, _ := event["type"].(string)

	// Filter stream_event if partial messages are not requested
	if eventType == "stream_event" && !s.includePartial {
		return
	}

	s.emit(event)
	s.Flush()
}

func (s *StreamJsonEgressSink) Flush() {
	os.Stdout.Sync()
}

// JsonBufferEgressSink buffers all events and outputs a single JSON array at the end.
type JsonBufferEgressSink struct {
	buffer []map[string]any
}

// NewJsonBufferEgressSink creates a buffered JSON egress sink.
func NewJsonBufferEgressSink() *JsonBufferEgressSink {
	return &JsonBufferEgressSink{}
}

func (s *JsonBufferEgressSink) OnEvent(event map[string]any) {
	s.buffer = append(s.buffer, event)
}

func (s *JsonBufferEgressSink) Flush() {
	if len(s.buffer) > 0 {
		data, _ := json.Marshal(s.buffer)
		os.Stdout.Write(append(data, '\n'))
		s.buffer = nil
	}
	os.Stdout.Sync()
}

// Ensure the sinks satisfy the interface
var _ contracts.EgressSink = (*TextEgressSink)(nil)
var _ contracts.EgressSink = (*StreamJsonEgressSink)(nil)
var _ contracts.EgressSink = (*JsonBufferEgressSink)(nil)
