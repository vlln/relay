// relay-compact is a minimal reference external Compaction Operator.
// It reads egress JSONL from stdin and emits an `append(kind="compaction")` RPC frame
// on stdout whenever a completed non-tool action's total_tokens exceeds --threshold.
// It intentionally imports zero internal relay packages.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
)

func main() {
	threshold := flag.Int("threshold", 100000, "token threshold to trigger compaction")
	summary := flag.String("summary", "Compacted prior conversation history.", "summary text to emit")
	flag.Parse()

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	enc := json.NewEncoder(os.Stdout)

	for sc.Scan() {
		var ev map[string]any
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			continue
		}
		if ev["type"] != "trace" {
			continue
		}
		entry, _ := ev["entry"].(map[string]any)
		if entry == nil || entry["type"] != "action" {
			continue
		}
		// Never emit compaction between an action(tool_use) and its pending observation(source="tool").
		if content, ok := entry["content"].([]any); ok {
			hasToolUse := false
			for _, raw := range content {
				if blk, ok := raw.(map[string]any); ok && blk["type"] == "tool_use" {
					hasToolUse = true
					break
				}
			}
			if hasToolUse {
				continue
			}
		}
		id, _ := entry["id"].(string)
		usage, _ := entry["usage"].(map[string]any)
		if usage == nil || id == "" {
			continue
		}
		total, _ := usage["total_tokens"].(float64)
		if int(total) >= *threshold {
			_ = enc.Encode(map[string]any{
				"type":          "append",
				"kind":          "compaction",
				"summary":       fmt.Sprintf("%s (triggered at %d tokens)", *summary, int(total)),
				"first_kept_id": id,
			})
		}
	}
}
