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
	cooldown := flag.Int("cooldown", 2, "minimum completed non-tool turns between compactions")
	summary := flag.String("summary", "Compacted prior conversation history.", "summary text to emit")
	flag.Parse()

	if *cooldown < 1 {
		*cooldown = 1
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	enc := json.NewEncoder(os.Stdout)

	var (
		lastUserObsID     string
		lastCompactedID   string
		hasCompacted      bool
		turnsSinceCompact int
		userTurnsSinceCut int
	)

	for sc.Scan() {
		var ev map[string]any
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			continue
		}
		if ev["type"] != "trace" {
			continue
		}
		entry, _ := ev["entry"].(map[string]any)
		if entry == nil {
			continue
		}
		switch entry["type"] {
		case "observation":
			if entry["source"] == "user" {
				if eph, _ := entry["ephemeral"].(bool); !eph {
					if id, _ := entry["id"].(string); id != "" {
						lastUserObsID = id
						userTurnsSinceCut++
					}
				}
			}
		case "compaction":
			hasCompacted = true
			turnsSinceCompact = 0
			userTurnsSinceCut = 0
			if fkid, _ := entry["first_kept_id"].(string); fkid != "" {
				lastCompactedID = fkid
			}
		case "action":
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
			if hasCompacted {
				turnsSinceCompact++
			}
			id, _ := entry["id"].(string)
			usage, _ := entry["usage"].(map[string]any)
			if usage == nil || id == "" {
				continue
			}
			total, _ := usage["total_tokens"].(float64)
			if int(total) < *threshold {
				continue
			}
			if hasCompacted && turnsSinceCompact < *cooldown {
				continue
			}
			// When at least 2 user turns exist since the last cut, keep the latest user observation
			// so the current (user, assistant) pair stays intact while compacting all prior turns.
			// On a single massive turn (userTurnsSinceCut < 2), cut at the action ID so the huge
			// user prompt itself is compacted into the summary.
			firstKeptID := id
			keptUser := false
			if userTurnsSinceCut >= 2 && lastUserObsID != "" {
				firstKeptID = lastUserObsID
				keptUser = true
			}
			if firstKeptID == lastCompactedID {
				continue
			}
			_ = enc.Encode(map[string]any{
				"type":          "append",
				"kind":          "compaction",
				"summary":       fmt.Sprintf("%s (triggered at %d tokens)", *summary, int(total)),
				"first_kept_id": firstKeptID,
			})
			hasCompacted = true
			turnsSinceCompact = 0
			lastCompactedID = firstKeptID
			if keptUser {
				userTurnsSinceCut = 1
			} else {
				userTurnsSinceCut = 0
			}
		}
	}
}
