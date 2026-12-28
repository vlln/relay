// Command relay-compact reads `relay rpc` JSONL events from stdin and emits
// `append_compaction` control frames to stdout when input token usage exceeds a threshold.
package app

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	"relay/ext/compact"
)

const defaultSummary = "Earlier turns compacted by relay-compact."

type traceDigest struct {
	userPrompts []string
	toolOps     []string
	seenToolOp  map[string]bool
	lastAction  string
}

func (d *traceDigest) reset() {
	*d = traceDigest{}
}

func (d *traceDigest) addUser(entry map[string]any) {
	if txt := firstText(entry["content"]); txt != "" {
		if len(d.userPrompts) < 4 {
			d.userPrompts = append(d.userPrompts, clipOneLine(txt, 140))
		} else {
			d.userPrompts[len(d.userPrompts)-1] = clipOneLine(txt, 140)
		}
	}
}

func (d *traceDigest) addAction(entry map[string]any) bool {
	hasToolUse := false
	blocks, _ := entry["content"].([]any)
	for _, raw := range blocks {
		blk, _ := raw.(map[string]any)
		if blk == nil {
			continue
		}
		switch blk["type"] {
		case "tool_use":
			hasToolUse = true
			name, _ := blk["name"].(string)
			op := name
			if in, ok := blk["input"].(map[string]any); ok {
				for _, k := range []string{"path", "file_path", "pattern", "command", "url", "prompt"} {
					if v, ok := in[k].(string); ok && strings.TrimSpace(v) != "" {
						op = fmt.Sprintf("%s(%s)", name, clipOneLine(v, 48))
						break
					}
				}
			}
			if op != "" {
				if d.seenToolOp == nil {
					d.seenToolOp = make(map[string]bool)
				}
				if !d.seenToolOp[op] && len(d.toolOps) < 12 {
					d.seenToolOp[op] = true
					d.toolOps = append(d.toolOps, op)
				}
			}
		case "text":
			if txt, _ := blk["text"].(string); strings.TrimSpace(txt) != "" {
				d.lastAction = clipOneLine(txt, 160)
			}
		}
	}
	return hasToolUse
}

func (d *traceDigest) format(header string) string {
	var sb strings.Builder
	sb.WriteString("<runtime kind=\"compaction\">\n")
	sb.WriteString(header)
	if len(d.userPrompts) > 0 {
		sb.WriteString("\nUser requests: ")
		sb.WriteString(strings.Join(d.userPrompts, " | "))
	}
	if len(d.toolOps) > 0 {
		sb.WriteString("\nTools/targets: ")
		sb.WriteString(strings.Join(d.toolOps, ", "))
	}
	if d.lastAction != "" {
		sb.WriteString("\nLast outcome: ")
		sb.WriteString(d.lastAction)
	}
	sb.WriteString("\n</runtime>")
	return sb.String()
}

func firstText(raw any) string {
	blocks, _ := raw.([]any)
	for _, item := range blocks {
		if blk, ok := item.(map[string]any); ok && blk["type"] == "text" {
			if txt, _ := blk["text"].(string); strings.TrimSpace(txt) != "" {
				return txt
			}
		}
	}
	return ""
}

func clipOneLine(s string, max int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	s = strings.ReplaceAll(s, "</runtime>", "&lt;/runtime&gt;")
	if len(s) > max {
		return s[:max] + "..."
	}
	return s
}

func trimFromID(ids []string, target string) []string {
	for i, id := range ids {
		if id == target {
			return append([]string(nil), ids[i:]...)
		}
	}
	return ids
}

func popCut(ids *[]string, keep int) (string, int, bool) {
	if len(*ids) <= keep {
		return "", 0, false
	}
	cutIdx := len(*ids) - keep
	firstKept := (*ids)[cutIdx]
	*ids = append([]string(nil), (*ids)[cutIdx:]...)
	return firstKept, cutIdx, true
}

func Main() {
	once := flag.Bool("once", false, "run one-shot compaction over --session and print JSON result")
	sessionDir := flag.String("session", "", "session directory for --once mode")
	profileDir := flag.String("profile", "", "optional frozen EffectiveProfile directory for LLM summarization in --once mode")
	focus := flag.String("focus", "", "optional focus instructions for --once mode")
	heuristic := flag.Bool("heuristic", false, "force deterministic heuristic compaction without LLM in --once mode")
	threshold := flag.Int("threshold", 100000, "input token threshold to trigger compaction")
	keepSteps := flag.Int("keep-steps", 0, "recent turns/steps to keep after compaction (0 = compact prior turns keeping latest turn)")
	cooldown := flag.Int("cooldown", 1, "minimum completed non-tool turns between compactions")
	summary := flag.String("summary", defaultSummary, "summary text to emit")
	flag.Parse()

	if *once {
		res, ok := compact.Summarize(context.Background(), compact.Request{
			SessionDir: *sessionDir,
			ProfileDir: *profileDir,
			KeepSteps:  *keepSteps,
			Focus:      *focus,
			Heuristic:  *heuristic,
		})
		if !ok {
			fmt.Fprintln(os.Stderr, "relay-compact: nothing to compact (need at least 2 user turns)")
			os.Exit(1)
		}
		_ = json.NewEncoder(os.Stdout).Encode(res)
		return
	}

	if *cooldown < 1 {
		*cooldown = 1
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	enc := json.NewEncoder(os.Stdout)

	var (
		actionIDs         []string
		toolStepIDs       []string
		turnStartIDs      []string
		lastUserObsID     string
		userTurnsSinceCut int
		lastCompactedID   string
		hasCompacted      bool
		turnsSinceCompact int
		digest            traceDigest
	)

	for sc.Scan() {
		var ev map[string]any
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			continue
		}
		if ev["type"] == "ping" {
			resp := map[string]any{"type": "pong"}
			if seq, ok := ev["seq"]; ok {
				resp["seq"] = seq
			}
			_ = enc.Encode(resp)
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
				digest.addUser(entry)
				if id, _ := entry["id"].(string); id != "" {
					lastUserObsID = id
					turnStartIDs = append(turnStartIDs, id)
					userTurnsSinceCut++
				}
			}
		case "compaction":
			hasCompacted = true
			turnsSinceCompact = 0
			userTurnsSinceCut = 0
			digest.reset()
			if fkid, _ := entry["first_kept_id"].(string); fkid != "" {
				lastCompactedID = fkid
				actionIDs = trimFromID(actionIDs, fkid)
				toolStepIDs = trimFromID(toolStepIDs, fkid)
				turnStartIDs = trimFromID(turnStartIDs, fkid)
			}
		case "action":
			hasToolUse := digest.addAction(entry)
			id, _ := entry["id"].(string)
			if id != "" {
				if hasToolUse {
					toolStepIDs = append(toolStepIDs, id)
				} else {
					actionIDs = append(actionIDs, id)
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
				var ok bool
				for _, list := range []*[]string{&turnStartIDs, &actionIDs, &toolStepIDs} {
					if firstKeptID, compactedSteps, ok = popCut(list, *keepSteps); ok {
						keptSteps = *keepSteps
						break
					}
				}
				if !ok {
					continue
				}
			} else {
				if hasToolUse {
					continue
				}
				if userTurnsSinceCut >= 2 && lastUserObsID != "" {
					firstKeptID = lastUserObsID
					keptSteps = 1
				} else {
					firstKeptID = id
				}
				compactedSteps = len(actionIDs)
				actionIDs = nil
				toolStepIDs = nil
				userTurnsSinceCut = 0
			}
			if firstKeptID == lastCompactedID {
				continue
			}
			var msg string
			if *summary == defaultSummary {
				header := fmt.Sprintf("Compacted %d step(s) at %d input tokens (kept recent %d step(s)).", compactedSteps, int(inTok), keptSteps)
				msg = digest.format(header)
			} else {
				msg = fmt.Sprintf("<runtime kind=\"compaction\">\n%s (compacted %d step(s) at %d input tokens; kept recent %d step(s))\n</runtime>", *summary, compactedSteps, int(inTok), keptSteps)
			}
			_ = enc.Encode(map[string]any{
				"type":          "append",
				"kind":          "compaction",
				"summary":       msg,
				"first_kept_id": firstKeptID,
			})
			hasCompacted = true
			turnsSinceCompact = 0
			lastCompactedID = firstKeptID
			digest.reset()
		}
	}
}
