package session

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"relay/internal/contracts"
)

// StdinIngressReader reads JSONL ingress frames from stdin.
type StdinIngressReader struct {
	reader    *bufio.Reader
	rawBuffer []byte
	eof       bool
}

// NewStdinIngressReader creates a reader for the process stdin.
func NewStdinIngressReader() *StdinIngressReader {
	return &StdinIngressReader{reader: bufio.NewReader(os.Stdin)}
}

// NextJSONEvent reads the next complete NDJSON line from stdin and parses it as an
// IngressEvent. Returns io.EOF when stdin is exhausted. Empty lines are skipped.
// Each line must be a self-contained JSON object.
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
			return nil, fmt.Errorf("invalid JSON frame: %w", err)
		}
		if evt.Type == "" {
			return nil, fmt.Errorf("input frame missing type field")
		}
		return &evt, nil
	}
}

// readLine reads a single raw line. It must return as soon as a newline arrives;
// JSONL rpc callers keep stdin open while waiting for egress.
func (r *StdinIngressReader) readLine() (string, error) {
	if r.reader == nil {
		return r.readLineFromBuffer()
	}
	line, err := r.reader.ReadString('\n')
	if err != nil {
		if err == io.EOF && line != "" {
			return line, nil
		}
		return "", err
	}
	return line, nil
}

func (r *StdinIngressReader) readLineFromBuffer() (string, error) {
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
		return "", io.EOF
	}
}
