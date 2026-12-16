// relay-tool-shell is the Layer 2 external bash tool speaking resident-jsonl v3.
// It provides soft-timeout auto-backgrounding, job_id poll/wait/kill, head+tail
// truncation with temp log persistence, <runtime> control envelopes, and
// stdin-EOF orphan process-group cleanup. Imports zero internal relay packages.
package main

import (
	"context"
	"flag"
	"fmt"
	"time"

	"relay/ext/toolhost"
	"relay/ext/toolschema"
)

func main() {
	workDir := flag.String("work-dir", "", "working directory for bash commands")
	timeoutMs := flag.Int("timeout-ms", 60000, "default command timeout in milliseconds")
	listTools := flag.Bool("list-tools", false, "print ToolDeclaration JSON array and exit")
	flag.Parse()

	if *listTools {
		toolhost.PrintTools(toolschema.Shell())
		return
	}

	defaultTimeout := time.Duration(*timeoutMs) * time.Millisecond
	if defaultTimeout <= 0 {
		defaultTimeout = 60 * time.Second
	}

	jobs := newBashJobManager()
	defer jobs.closeAll()

	toolhost.Serve(false, func(ctx context.Context, name string, input map[string]any, onChunk func(string)) (string, bool) {
		if name != "bash" {
			return fmt.Sprintf("unknown tool %q", name), true
		}
		out, isErr, err := jobs.run(ctx, defaultTimeout, *workDir, input, onChunk)
		if err != nil && out == "" {
			return err.Error(), true
		}
		return out, isErr
	})
}
