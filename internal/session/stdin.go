package session

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"relay-go/internal/contracts"
)

// StdinIngressReader handles multi-line stdin input with continuation (trailing \) and
// base64-encoded state handoff for refresh/re-exec scenarios.
type StdinIngressReader struct {
	rawBuffer      []byte
	continuedParts []string
	eof            bool
}

const stdinStateEnv = "RELAY_STDIN_STATE_B64"

// NewStdinIngressReader creates a reader, restoring state from RELAY_STDIN_STATE_B64 if present.
func NewStdinIngressReader() *StdinIngressReader {
	r := &StdinIngressReader{}
	encoded := os.Getenv(stdinStateEnv)
	if encoded == "" {
		return r
	}

	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return r
	}

	var payload struct {
		Raw            string   `json:"raw"`
		ContinuedParts []string `json:"continued_parts"`
	}
	if err := json.Unmarshal(decoded, &payload); err != nil {
		return r
	}

	if payload.Raw != "" {
		rawBytes, err := base64.StdEncoding.DecodeString(payload.Raw)
		if err == nil {
			r.rawBuffer = rawBytes
		}
	}
	if payload.ContinuedParts != nil {
		r.continuedParts = payload.ContinuedParts
	}
	return r
}

func (r *StdinIngressReader) consumeLine(line []byte) string {
	s := string(line)
	if strings.HasSuffix(s, "\\") {
		r.continuedParts = append(r.continuedParts, s[:len(s)-1])
		return ""
	}
	ingress := strings.Join(r.continuedParts, "") + s
	r.continuedParts = nil
	if strings.TrimSpace(ingress) == "" {
		return ""
	}
	return ingress
}

// NextIngress reads the next complete input line from stdin, handling continuations.
// Returns empty string when EOF is reached and no more input is available.
func (r *StdinIngressReader) NextIngress() string {
	for {
		// Check for complete line in buffer
		for i, b := range r.rawBuffer {
			if b == '\n' {
				line := r.rawBuffer[:i]
				r.rawBuffer = r.rawBuffer[i+1:]
				ingress := r.consumeLine(line)
				if ingress != "" {
					return ingress
				}
				continue
			}
		}

		if r.eof {
			if len(r.rawBuffer) == 0 && len(r.continuedParts) == 0 {
				return ""
			}
			trailing := r.rawBuffer
			r.rawBuffer = nil
			ingress := r.consumeLine(trailing)
			if ingress != "" {
				return ingress
			}
			trailingOnly := strings.Join(r.continuedParts, "")
			r.continuedParts = nil
			if strings.TrimSpace(trailingOnly) != "" {
				return trailingOnly
			}
			return ""
		}

		buf := make([]byte, 4096)
		n, err := os.Stdin.Read(buf)
		if n == 0 || err != nil {
			r.eof = true
			continue
		}
		r.rawBuffer = append(r.rawBuffer, buf[:n]...)
	}
}

// NextJSONEvent reads the next complete NDJSON line from stdin and parses it as an
// IngressEvent. Returns io.EOF when stdin is exhausted. Empty lines are skipped.
// Unlike NextIngress, this does NOT apply continuation logic — each line must be a
// self-contained JSON object.
func (r *StdinIngressReader) NextJSONEvent() (*contracts.IngressEvent, error) {
	for {
		line, err := r.readLine()
		if err != nil {
			return nil, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if !strings.HasPrefix(trimmed, "{") {
			continue
		}
		var evt contracts.IngressEvent
		if err := json.Unmarshal([]byte(trimmed), &evt); err != nil {
			return nil, fmt.Errorf("invalid JSON ingress: %w", err)
		}
		if evt.Type == "" {
			return nil, fmt.Errorf("ingress event missing type field")
		}
		return &evt, nil
	}
}

// readLine reads a single raw line from the internal buffer without continuation logic.
func (r *StdinIngressReader) readLine() (string, error) {
	for {
		for i, b := range r.rawBuffer {
			if b == '\n' {
				line := string(r.rawBuffer[:i])
				r.rawBuffer = r.rawBuffer[i+1:]
				return line, nil
			}
		}
		if r.eof {
			if len(r.rawBuffer) > 0 {
				line := string(r.rawBuffer)
				r.rawBuffer = nil
				return line, nil
			}
			return "", io.EOF
		}
		buf := make([]byte, 4096)
		n, err := os.Stdin.Read(buf)
		if n == 0 || err != nil {
			r.eof = true
			continue
		}
		r.rawBuffer = append(r.rawBuffer, buf[:n]...)
	}
}

// ExportHandoffEnv returns environment variables encoding the current reader state
// for handoff during refresh/re-exec.
func (r *StdinIngressReader) ExportHandoffEnv() map[string]string {
	if len(r.rawBuffer) == 0 && len(r.continuedParts) == 0 {
		return nil
	}
	payload := map[string]any{
		"raw":             base64.StdEncoding.EncodeToString(r.rawBuffer),
		"continued_parts": r.continuedParts,
	}
	data, _ := json.Marshal(payload)
	return map[string]string{
		stdinStateEnv: base64.StdEncoding.EncodeToString(data),
	}
}
