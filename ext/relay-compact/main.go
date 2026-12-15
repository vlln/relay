// relay-compact is the Layer 2 Compaction Operator.
// It reads egress JSONL from stdin and emits an `append(kind="compaction")` RPC frame
// on stdout whenever a completed non-tool action's input tokens reach --threshold,
// keeping the most recent --keep-steps assistant steps intact.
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
	threshold := flag.Int("threshold", 100000, "input token threshold to trigger compaction")
	keepSteps := flag.Int("keep-steps", 0, "recent assistant steps to keep after compaction (0 = compact prior turns keeping latest turn)")
	cooldown := flag.Int("cooldown", 1, "minimum completed non-tool turns between compactions")
	summary := flag.String("summary", "Compacted prior conversation history.", "summary text to emit")
	flag.Parse()

	if *cooldown < 1 {
		*cooldown = 1
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	enc := json.NewEncoder(os.Stdout)

	var (
		actionIDs         []string
		lastUserObsID     string
		userTurnsSinceCut int
		lastCompactedID   string
		hasCompacted      bool
		turnsSinceCompact int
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
			if src, _ := entry["source"].(string); src == "user" {
				if id, _ := entry["id"].(string); id != "" {
					lastUserObsID = id
					userTurnsSinceCut++
				}
			}
		case "compaction":
			hasCompacted = true
			turnsSinceCompact = 0
			userTurnsSinceCut = 0
			if fkid, _ := entry["first_kept_id"].(string); fkid != "" {
				lastCompactedID = fkid
				for i, aid := range actionIDs {
					if aid == fkid {
						actionIDs = append([]string(nil), actionIDs[i:]...)
						break
					}
				}
			}
		case "action":
			id, _ := entry["id"].(string)
			if id != "" {
				actionIDs = append(actionIDs, id)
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
			if hasCompacted {
				turnsSinceCompact++
			}
			usage, _ := entry["usage"].(map[string]any)
			if usage == nil || id == "" {
				continue
			}
			inTok, _ := usage["input"].(float64)
			if inTok == 0 {
				inTok, _ = usage["input_tokens"].(float64)
			}
			if inTok == 0 {
				inTok, _ = usage["total_tokens"].(float64)
			}
			if int(inTok) < *threshold {
				continue
			}
			if hasCompacted && turnsSinceCompact < *cooldown {
				continue
			}
			var firstKeptID string
			compactedSteps := 0
			keptSteps := 0
			if *keepSteps > 0 {
				if len(actionIDs) <= *keepSteps {
					continue
				}
				cutIdx := len(actionIDs) - *keepSteps
				firstKeptID = actionIDs[cutIdx]
				compactedSteps = cutIdx
				keptSteps = *keepSteps
			} else {
				if userTurnsSinceCut >= 2 && lastUserObsID != "" {
					firstKeptID = lastUserObsID
					keptSteps = 1
				} else {
					firstKeptID = id
				}
				compactedSteps = len(actionIDs)
				actionIDs = nil
				userTurnsSinceCut = 0
			}
			if firstKeptID == lastCompactedID {
				continue
			}
			msg := fmt.Sprintf("<runtime kind=\"compaction\">\n%s (compacted %d step(s) at %d input tokens; kept recent %d step(s))\n</runtime>", *summary, compactedSteps, int(inTok), keptSteps)
			_ = enc.Encode(map[string]any{
				"type":          "append",
				"kind":          "compaction",
				"summary":       msg,
				"first_kept_id": firstKeptID,
			})
			hasCompacted = true
			turnsSinceCompact = 0
			lastCompactedID = firstKeptID
		}
	}
}
