// Package toolhost implements the Layer 2 resident-jsonl server loop shared by
// ext/relay-tool-* binaries. It handles --list-tools, stdin JSONL framing,
// per-call context cancellation, progress streaming, and EOF cleanup.
// It intentionally imports zero internal relay packages.
package toolhost

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"sync"

	"relay/ext/toolschema"
)

type Request struct {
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

// Handler executes a single tool call. onChunk may be called concurrently or serially
// to stream incremental output chunks back to Layer 1.
type Handler func(ctx context.Context, name string, input map[string]any, onChunk func(string)) (content string, isError bool)

// PrintTools writes tool declarations as formatted JSON to stdout.
func PrintTools(decls []toolschema.Declaration) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(decls)
}

// Serve runs the resident-jsonl stdin/stdout loop until stdin reaches EOF.
// When concurrent is true, each call runs in its own goroutine; otherwise calls
// execute sequentially while cancel frames are still processed immediately.
func Serve(concurrent bool, fn Handler) {
	rootCtx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()

	var cancelMu sync.Mutex
	cancels := make(map[string]context.CancelFunc)

	var encMu sync.Mutex
	enc := json.NewEncoder(os.Stdout)
	emit := func(v any) {
		encMu.Lock()
		_ = enc.Encode(v)
		encMu.Unlock()
	}

	runCall := func(req Request) {
		ctx, cancel := context.WithCancel(rootCtx)
		cancelMu.Lock()
		cancels[req.CallID] = cancel
		cancelMu.Unlock()

		onChunk := func(chunk string) {
			if chunk != "" {
				emit(progress{Type: "progress", CallID: req.CallID, Chunk: chunk})
			}
		}
		content, isErr := fn(ctx, req.Name, req.Input, onChunk)

		cancelMu.Lock()
		delete(cancels, req.CallID)
		cancelMu.Unlock()
		cancel()

		if rootCtx.Err() != nil {
			return
		}
		emit(response{CallID: req.CallID, Content: content, IsError: isErr})
	}

	var reqCh chan Request
	var wg sync.WaitGroup
	if !concurrent {
		reqCh = make(chan Request, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for req := range reqCh {
				runCall(req)
			}
		}()
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		var req Request
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue
		}
		if req.Type == "cancel" {
			cancelMu.Lock()
			if req.CallID == "" {
				for _, c := range cancels {
					c()
				}
			} else if c, ok := cancels[req.CallID]; ok {
				c()
			}
			cancelMu.Unlock()
			continue
		}
		if concurrent {
			wg.Add(1)
			go func(r Request) {
				defer wg.Done()
				runCall(r)
			}(req)
		} else {
			reqCh <- req
		}
	}

	rootCancel()
	if reqCh != nil {
		close(reqCh)
	}
	wg.Wait()
}
