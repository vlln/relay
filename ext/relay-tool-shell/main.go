// relay-tool-shell is a minimal reference external tool speaking the resident-jsonl contract.
// It intentionally imports zero internal relay packages.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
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
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	enc := json.NewEncoder(os.Stdout)

	for sc.Scan() {
		var req request
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue
		}
		content, isErr := dispatch(req.Name, req.Input)
		_ = enc.Encode(response{CallID: req.CallID, Content: content, IsError: isErr})
	}
}

func dispatch(name string, input map[string]any) (string, bool) {
	switch name {
	case "bash":
		cmdStr, _ := input["cmd"].(string)
		if cmdStr == "" {
			return "missing cmd", true
		}
		cmd := exec.Command("sh", "-c", cmdStr)
		var buf bytes.Buffer
		cmd.Stdout = &buf
		cmd.Stderr = &buf
		err := cmd.Run()
		if err != nil {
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
