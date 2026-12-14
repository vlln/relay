// relay-tool-shell is a minimal reference external tool speaking the resident-jsonl v3 contract
// (including LSP-style soft cancel and live progress streaming).
// It intentionally imports zero internal relay packages and monitors stdin EOF for
// cross-platform cleanup even if the parent relay process is killed with SIGKILL.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"
)

type request struct {
	Type   string         `json:"type,omitempty"`
	CallID string         `json:"call_id"`
	Name   string         `json:"name"`
	Input  map[string]any `json:"input"`
}

type progress struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Chunk  string `json:"chunk"`
}

type response struct {
	CallID  string `json:"call_id"`
	Content string `json:"content"`
	IsError bool   `json:"is_error"`
}

type streamWriter struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	callID string
	enc    *json.Encoder
}

func (w *streamWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	_ = w.enc.Encode(progress{Type: "progress", CallID: w.callID, Chunk: string(p)})
	return len(p), nil
}

func (w *streamWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func main() {
	rootCtx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()

	var activeMu sync.Mutex
	var activeCallID string
	var activeCancel context.CancelFunc

	reqCh := make(chan request, 1)
	go func() {
		defer close(reqCh)
		defer rootCancel() // stdin EOF (including parent SIGKILL) cancels any active command
		sc := bufio.NewScanner(os.Stdin)
		sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for sc.Scan() {
			var req request
			if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
				continue
			}
			if req.Type == "cancel" {
				activeMu.Lock()
				if activeCancel != nil && (req.CallID == "" || req.CallID == activeCallID) {
					activeCancel()
				}
				activeMu.Unlock()
				continue
			}
			reqCh <- req
		}
	}()

	enc := json.NewEncoder(os.Stdout)
	for req := range reqCh {
		callCtx, callCancel := context.WithCancel(rootCtx)
		activeMu.Lock()
		activeCallID = req.CallID
		activeCancel = callCancel
		activeMu.Unlock()

		content, isErr := dispatch(callCtx, req.CallID, req.Name, req.Input, enc)

		activeMu.Lock()
		activeCallID = ""
		activeCancel = nil
		activeMu.Unlock()
		callCancel()

		if rootCtx.Err() != nil {
			return
		}
		_ = enc.Encode(response{CallID: req.CallID, Content: content, IsError: isErr})
	}
}

func dispatch(ctx context.Context, callID, name string, input map[string]any, enc *json.Encoder) (string, bool) {
	switch name {
	case "bash":
		cmdStr, _ := input["cmd"].(string)
		if cmdStr == "" {
			return "missing cmd", true
		}
		cmd := exec.CommandContext(ctx, "sh", "-c", cmdStr)
		configureProcGroup(cmd)
		cmd.Cancel = func() error { return killGroup(cmd) }
		cmd.WaitDelay = 200 * time.Millisecond
		sw := &streamWriter{callID: callID, enc: enc}
		cmd.Stdout = sw
		cmd.Stderr = sw
		if err := cmd.Run(); err != nil {
			if ctx.Err() != nil {
				return "cancelled", true
			}
			return fmt.Sprintf("%s\nexit error: %v", sw.String(), err), true
		}
		return sw.String(), false

	case "read_file":
		path, _ := input["path"].(string)
		b, err := os.ReadFile(path)
		if err != nil {
			return err.Error(), true
		}
		return string(b), false

	case "write_file":
		path, _ := input["path"].(string)
		content, _ := input["content"].(string)
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			return err.Error(), true
		}
		return "ok", false

	default:
		return fmt.Sprintf("unknown tool %q", name), true
	}
}
