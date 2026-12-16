// relay-tool-shell is the Layer 2 external bash tool speaking resident-jsonl v3.
// It provides soft-timeout auto-backgrounding, job_id poll/wait/kill, head+tail
// truncation with temp log persistence, <runtime> control envelopes, and
// stdin-EOF orphan process-group cleanup. Imports zero internal relay packages.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sync"
	"time"

	"relay/ext/toolschema"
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

func main() {
	workDir := flag.String("work-dir", "", "working directory for bash commands")
	timeoutMs := flag.Int("timeout-ms", 60000, "default command timeout in milliseconds")
	listTools := flag.Bool("list-tools", false, "print ToolDeclaration JSON array and exit")
	flag.Parse()
	if *listTools {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(toolschema.Shell())
		return
	}

	defaultTimeout := time.Duration(*timeoutMs) * time.Millisecond
	if defaultTimeout <= 0 {
		defaultTimeout = 60 * time.Second
	}

	jobs := newBashJobManager()
	defer jobs.closeAll()

	rootCtx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()

	var activeMu sync.Mutex
	var activeCallID string
	var activeCancel context.CancelFunc

	reqCh := make(chan request, 1)
	go func() {
		defer close(reqCh)
		defer rootCancel()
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
	var encMu sync.Mutex
	for req := range reqCh {
		callCtx, callCancel := context.WithCancel(rootCtx)
		activeMu.Lock()
		activeCallID = req.CallID
		activeCancel = callCancel
		activeMu.Unlock()

		var content string
		var isErr bool
		if req.Name != "bash" {
			content = fmt.Sprintf("unknown tool %q", req.Name)
			isErr = true
		} else {
			onProgress := func(chunk string) {
				if chunk == "" {
					return
				}
				encMu.Lock()
				_ = enc.Encode(progress{Type: "progress", CallID: req.CallID, Chunk: chunk})
				encMu.Unlock()
			}
			var err error
			content, isErr, err = jobs.run(callCtx, defaultTimeout, *workDir, req.Input, onProgress)
			if err != nil && content == "" {
				content = err.Error()
				isErr = true
			}
		}

		activeMu.Lock()
		activeCallID = ""
		activeCancel = nil
		activeMu.Unlock()
		callCancel()

		if rootCtx.Err() != nil {
			return
		}
		encMu.Lock()
		_ = enc.Encode(response{CallID: req.CallID, Content: content, IsError: isErr})
		encMu.Unlock()
	}
}
