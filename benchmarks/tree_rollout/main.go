// Controlled Agent-step Tree-Rollout benchmark for Relay v3.
//
// Workload matches the turn-boundary tree topology used in 2026 agentic RL
// systems (e.g., Tree-GRPO / Tree-Aware Rollout Scheduling):
//   - 16 leaves x 6 ReAct turns (action(tool_use) + observation(tool_result))
//   - Binary branching at turn boundaries 1, 2, 3, and 4
//   - Realistic ~1.2 KiB payload per ReAct step (reasoning + tool input + snippet)
//
// Measures (all on real ext/store disk persistence, zero mocks of storage):
//  1. Disk footprint: Relay append-only causal DAG vs. flattened leaf JSONL vs. copy-on-branch
//  2. Interior Checkout() fork latency (p50 / p95 / max)
//  3. Torn-tail crash injection -> cold reopen self-healing (0 lost committed entries)
//  4. Deduplicated node-level TreeRL reward export R(s_n) / sqrt(|L(s_n)|) vs. flat export
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"relay/ext/store"
)

const (
	turns       = 6
	branchTurns = 4 // splits after turn 0 (root), 1, 2, 3 -> 2^4 = 16 leaves
	seedLabel   = "tree-rollout-16x6-v1"
)

type stepNode struct {
	ID         string  `json:"id"`
	ParentID   string  `json:"parent_id,omitempty"`
	Depth      int     `json:"depth"`
	LeafCount  int     `json:"leaf_count"`
	RawReward  float64 `json:"raw_reward"`
	NormReward float64 `json:"norm_reward"` // R(s_n) / sqrt(|L(s_n)|) per TreeRL
	ActionID   string  `json:"action_id"`
	ObsID      string  `json:"obs_id"`
}

func makeSnippet(tag string, targetBytes int) string {
	base := fmt.Sprintf("Retrieved evidence chunk [%s]: causal DAG storage shares immutable prefixes across sibling agent rollouts and enforces strict tool-call/result adjacency on disk. ", tag)
	var b strings.Builder
	for b.Len() < targetBytes {
		b.WriteString(base)
	}
	return b.String()[:targetBytes]
}

func dirSize(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

func percentile(vals []float64, p float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	idx := int(math.Ceil(p*float64(len(cp)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

func main() {
	tmpRoot, err := os.MkdirTemp("", "relay-tree-rollout-*")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(tmpRoot)

	fpHash := sha256.Sum256([]byte(seedLabel + "|profile=v3|tool=search"))
	profileFP := hex.EncodeToString(fpHash[:])

	sessDir := filepath.Join(tmpRoot, "relay_session")
	log, err := store.OpenOrCreate(sessDir, "tree-rollout-demo", profileFP)
	if err != nil {
		panic(err)
	}

	// Root user prompt observation
	rootEntry := store.Entry{
		Type:   store.TypeObservation,
		ID:     "root_prompt",
		TS:     store.NowTS(),
		Source: store.SourceUser,
		Content: []store.Block{{
			Type: store.BlockText,
			Text: "Find verified evidence explaining how zero-copy causal DAGs reduce agent rollout storage overhead and prevent torn-tail data loss.",
		}},
	}
	if _, err := log.Append(rootEntry); err != nil {
		panic(err)
	}

	nodes := map[string]*stepNode{}
	children := map[string][]string{}
	leafPaths := make([][]store.Entry, 0, 16)
	var leafNodeIDs []string
	var forkLatenciesUS []float64

	uniqueSteps := 0
	forkCount := 0

	// Build 16-leaf x 6-turn balanced binary tree in depth-first order.
	// Splits occur after turns 0, 1, 2, 3 (so depths 1..4 double: 2, 4, 8, 16).
	var expand func(parentObsID string, parentNodeID string, depth int, pathPrefix string)
	expand = func(parentObsID string, parentNodeID string, depth int, pathPrefix string) {
		if depth >= turns {
			leafNodeIDs = append(leafNodeIDs, parentNodeID)
			leafPaths = append(leafPaths, log.PathToRoot(parentObsID))
			return
		}
		branchesHere := 1
		if depth < branchTurns {
			branchesHere = 2
		}
		for b := 0; b < branchesHere; b++ {
			if b > 0 || depth > 0 {
				t0 := time.Now()
				target := parentObsID
				if err := log.Checkout(&target); err != nil {
					panic(err)
				}
				if log.ActiveLeafID() != parentObsID {
					panic("checkout leaf mismatch")
				}
				if b > 0 {
					forkLatenciesUS = append(forkLatenciesUS, float64(time.Since(t0).Microseconds()))
					forkCount++
				}
			}

			stepTag := fmt.Sprintf("%s.%d", pathPrefix, b)
			nodeID := "node_" + stepTag
			actionID := "act_" + stepTag
			obsID := "obs_" + stepTag
			callID := "call_" + stepTag

			thinkingText := fmt.Sprintf("Step %d branch %s: decompose query and inspect prefix-shared evidence chunk.", depth+1, stepTag)
			obsSnippet := makeSnippet(stepTag, 960) // ~1.2 KiB total step with JSON overhead

			actEntry := store.Entry{
				Type:       store.TypeAction,
				ID:         actionID,
				TS:         store.NowTS(),
				StopReason: "tool_use",
				Content: []store.Block{
					{Type: store.BlockThinking, Text: thinkingText},
					{
						Type:  store.BlockToolUse,
						ID:    callID,
						Name:  "search",
						Input: map[string]any{"query": fmt.Sprintf("causal dag prefix %s", stepTag), "top_k": 3},
					},
				},
			}
			obsEntry := store.Entry{
				Type:   store.TypeObservation,
				ID:     obsID,
				TS:     store.NowTS(),
				Source: store.SourceTool,
				Content: []store.Block{{
					Type:      store.BlockToolResult,
					ToolUseID: callID,
					Content:   obsSnippet,
				}},
			}
			if _, err := log.Append(actEntry, obsEntry); err != nil {
				panic(err)
			}
			uniqueSteps++

			nodes[nodeID] = &stepNode{
				ID:       nodeID,
				ParentID: parentNodeID,
				Depth:    depth + 1,
				ActionID: actionID,
				ObsID:    obsID,
			}
			children[parentNodeID] = append(children[parentNodeID], nodeID)

			expand(obsID, nodeID, depth+1, stepTag)
		}
	}

	tBuildStart := time.Now()
	expand(rootEntry.ID, "", 0, "r")
	buildWallMS := float64(time.Since(tBuildStart).Microseconds()) / 1000.0

	// 1. Measure Relay on-disk causal DAG size
	relayBytes := dirSize(sessDir)

	// 2. Measure flattened leaf-trajectory JSONL size (typical RL rollout export)
	var flatBytes int64
	var copyOnBranchBytes int64
	flatStepCount := 0
	for i, path := range leafPaths {
		var buf []byte
		for _, e := range path {
			line, _ := json.Marshal(e)
			buf = append(buf, line...)
			buf = append(buf, '\n')
			if e.Type == store.TypeAction {
				flatStepCount++
			}
		}
		flatBytes += int64(len(buf))
		// Naive copy-on-branch (full trajectory per leaf)
		copyOnBranchBytes += int64(len(buf))
		_ = i
	}

	// 3. TreeRL-style reward backpropagation: R(s_n) / sqrt(|L(s_n)|)
	// Assign deterministic binary outcomes to the 16 leaves (6 successes, 10 failures).
	for i, lid := range leafNodeIDs {
		r := 0.0
		if i%3 == 0 {
			r = 1.0
		}
		nodes[lid].LeafCount = 1
		nodes[lid].RawReward = r
		nodes[lid].NormReward = r
	}
	var aggregate func(nid string) (int, float64)
	aggregate = func(nid string) (int, float64) {
		n := nodes[nid]
		if len(children[nid]) == 0 {
			return n.LeafCount, n.RawReward
		}
		lc := 0
		rs := 0.0
		for _, cid := range children[nid] {
			clc, crs := aggregate(cid)
			lc += clc
			rs += crs
		}
		n.LeafCount = lc
		n.RawReward = rs
		n.NormReward = rs / math.Sqrt(float64(lc))
		return lc, rs
	}
	for _, rootChild := range children[""] {
		aggregate(rootChild)
	}

	var dagSignalBytes int64
	for _, n := range nodes {
		b, _ := json.Marshal(n)
		dagSignalBytes += int64(len(b) + 1)
	}
	var flatSignalBytes int64
	for _, lid := range leafNodeIDs {
		cur := lid
		for cur != "" {
			b, _ := json.Marshal(nodes[cur])
			flatSignalBytes += int64(len(b) + 1)
			cur = nodes[cur].ParentID
		}
	}

	// 4. Torn-tail crash injection -> cold reopen self-healing check
	activeBranch := log.ActiveBranch()
	committedLeaf := log.ActiveLeafID()
	committedLen := len(log.ActivePath())
	if err := log.Close(); err != nil {
		panic(err)
	}
	branchFile := filepath.Join(sessDir, "records", activeBranch+".jsonl")
	f, err := os.OpenFile(branchFile, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		panic(err)
	}
	if _, err := f.WriteString("{\"type\":\"action\",\"id\":\"torn_mid_write\""); err != nil {
		panic(err)
	}
	_ = f.Close()

	tRecStart := time.Now()
	reopened, err := store.OpenOrCreate(sessDir, "tree-rollout-demo", profileFP)
	if err != nil {
		panic(err)
	}
	reopenRecoverMS := float64(time.Since(tRecStart).Microseconds()) / 1000.0
	recoveredLeaf := reopened.ActiveLeafID()
	recoveredLen := len(reopened.ActivePath())
	recoveredFP := reopened.Header().ProfileFingerprint
	_ = reopened.Close()

	if recoveredLeaf != committedLeaf || recoveredLen != committedLen || recoveredFP != profileFP {
		panic(fmt.Sprintf("crash recovery mismatch: leaf %s vs %s, len %d vs %d", recoveredLeaf, committedLeaf, recoveredLen, committedLen))
	}

	result := map[string]any{
		"benchmark":                "tree-rollout-control-plane",
		"workload":                 "16 leaves x 6 ReAct turns, binary branching at turn boundaries 0..3 (~1.2 KiB/step)",
		"seed_label":               seedLabel,
		"profile_fingerprint":      profileFP,
		"topology": map[string]any{
			"leaves":              len(leafNodeIDs),
			"turns_per_leaf":      turns,
			"unique_dag_steps":    uniqueSteps,
			"flattened_leaf_steps": flatStepCount,
			"step_duplication_ratio": float64(flatStepCount) / float64(uniqueSteps),
			"interior_forks":      forkCount,
		},
		"storage_bytes": map[string]any{
			"relay_causal_dag_bytes":       relayBytes,
			"flat_leaf_jsonl_bytes":        flatBytes,
			"naive_copy_on_branch_bytes":   copyOnBranchBytes,
			"dag_vs_flat_savings_ratio":    float64(flatBytes) / float64(relayBytes),
			"dedup_dag_signal_export_bytes": dagSignalBytes,
			"flat_signal_export_bytes":     flatSignalBytes,
			"signal_export_savings_ratio":  float64(flatSignalBytes) / float64(dagSignalBytes),
		},
		"latency": map[string]any{
			"full_tree_build_ms": buildWallMS,
			"fork_checkout_p50_us": percentile(forkLatenciesUS, 0.50),
			"fork_checkout_p95_us": percentile(forkLatenciesUS, 0.95),
			"fork_checkout_max_us": percentile(forkLatenciesUS, 1.00),
			"torn_tail_reopen_ms":  reopenRecoverMS,
		},
		"crash_recovery": map[string]any{
			"injected_fault":         "torn_half_written_jsonl_tail",
			"committed_entries_kept": recoveredLen,
			"lost_committed_entries": committedLen - recoveredLen,
			"fingerprint_preserved":  recoveredFP == profileFP,
			"status":                 "pass",
		},
	}

	enc, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		panic(err)
	}
	fmt.Println(string(enc))
}
