// Package ipc provides inter-process communication primitives: JSONL framing,
// short-lived subprocess invocation, and long-lived resident process supervision.
package ipc

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"

	"relay/internal/contracts"
)

const MaxJSONLFrameBytes = 16 * 1024 * 1024

// JsonlChannel is a JSONL codec over an io.ReadWriter (socket, pipe, or file descriptor).
// It supports framed send/receive with caller-managed timeouts via context cancellation.
type JsonlChannel struct {
	rw      io.ReadWriter
	scanner *bufio.Scanner
}

// NewJsonlChannel wraps an io.ReadWriter as a JSONL channel.
func NewJsonlChannel(rw io.ReadWriter) *JsonlChannel {
	scanner := bufio.NewScanner(rw)
	scanner.Buffer(make([]byte, 0, 64*1024), MaxJSONLFrameBytes)
	return &JsonlChannel{
		rw:      rw,
		scanner: scanner,
	}
}

// Send marshals a payload as JSONL and writes it to the channel.
func (c *JsonlChannel) Send(payload map[string]any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	data = append(data, '\n')
	n, err := c.rw.Write(data)
	if err != nil {
		return contracts.NewIPCDisconnectedError("failed to write to channel: %v", err)
	}
	if n < len(data) {
		// Partial write — write the remainder
		for n < len(data) {
			m, err := c.rw.Write(data[n:])
			if err != nil {
				return contracts.NewIPCDisconnectedError("failed to write to channel: %v", err)
			}
			n += m
		}
	}
	return nil
}

// Receive reads and decodes one JSONL frame. The caller is responsible for
// applying a deadline (e.g. via SetReadDeadline on a net.Conn, or by cancelling
// a context that closes the underlying reader).
// Returns an error if the frame is malformed or the underlying reader fails.
func (c *JsonlChannel) Receive() (map[string]any, error) {
	if !c.scanner.Scan() {
		if err := c.scanner.Err(); err != nil {
			return nil, contracts.NewIPCDisconnectedError("IPC channel disconnected: %v", err)
		}
		return nil, contracts.NewIPCDisconnectedError("IPC channel disconnected (EOF)")
	}

	line := c.scanner.Bytes()
	var payload map[string]any
	if err := json.Unmarshal(line, &payload); err != nil {
		return nil, contracts.NewIPCError("malformed JSON frame received: %s", string(line))
	}
	return payload, nil
}

// Close closes the underlying io.ReadWriter if it implements io.Closer.
// This unblocks any pending Receive() calls with an error.
func (c *JsonlChannel) Close() error {
	if closer, ok := c.rw.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}
