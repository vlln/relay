// relay-tool-shell is a minimal reference external tool speaking the resident-jsonl contract.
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
	"time"
)

type request struct {
	CallID string         `json:"call_id"`
	Name   string         `json:"name"`
	Input  map[string]any `json:"input"`
}

type response struct {
	CallID  string `json:"call_id"`
	Content string `json:"content"`
	IsError bool   `json:"is_error"`
}

func main() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	reqCh := make(chan request, 1)
	go func() {
		defer close(reqCh)
		defer cancel() // stdin EOF (including parent SIGKILL) cancels any active command
		sc := bufio.NewScanner(os.Stdin)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var req request
			if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
				continue
			}
			reqCh <- req
		}
	}()

	enc := json.NewEncoder(os.Stdout)
	for req := range reqCh {
		content, isErr := dispatch(ctx, req.Name, req.Input)
		if ctx.Err() != nil {
			return
		}
		_ = enc.Encode(response{CallID: req.CallID, Content: content, IsError: isErr})
	}
}

func dispatch(ctx context.Context, name string, input map[string]any) (string, bool) {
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
		var buf bytes.Buffer
		cmd.Stdout = &buf
		cmd.Stderr = &buf
		if err := cmd.Run(); err != nil {
			return fmt.Sprintf("%s\nexit error: %v", buf.String(), err), true
		}
		return buf.String(), false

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
