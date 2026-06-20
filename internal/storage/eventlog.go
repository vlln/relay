package storage

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	relaycompaction "relay/internal/compaction"
	"relay/internal/contracts"
	"relay/internal/runtime"
)

// KernelEventLog wraps kernel/events.jsonl, providing append-only access to the
// session event log with a typed session header line.
type KernelEventLog struct {
	mu           sync.RWMutex
	path         string
	header       map[string]any
	entries      []map[string]any
	byID         map[string]map[string]any
	activeLeafID string
}

// NewKernelEventLog creates a new event log or loads an existing one.
// If the file does not exist, a session header is written.
func NewKernelEventLog(path, sessionID, cwd string) (*KernelEventLog, error) {
	return NewKernelEventLogWithMetadata(path, sessionID, cwd, nil)
}

func NewKernelEventLogWithMetadata(path, sessionID, cwd string, metadata map[string]any) (*KernelEventLog, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("mkdir %s: %w", dir, err)
	}

	records, err := ReadJSONLTearSafe(path)
	if err != nil {
		return nil, fmt.Errorf("read event log %s: %w", path, err)
	}

	if len(records) == 0 {
		// New file: write header
		header := map[string]any{
			"type":      contracts.KernelEventTypeSession,
			"version":   1,
			"id":        sessionID,
			"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
			"cwd":       cwd,
		}
		for key, value := range metadata {
			switch key {
			case "parentSession", "forkedFromEntryId":
				if s, _ := value.(string); strings.TrimSpace(s) != "" {
					header[key] = strings.TrimSpace(s)
				}
			}
		}
		if err := AppendJSONLFsync(path, header); err != nil {
			return nil, fmt.Errorf("write header: %w", err)
		}
		return &KernelEventLog{
			path:   path,
			header: header,
			byID:   make(map[string]map[string]any),
		}, nil
	}

	// Existing file: parse header and entries
	header := records[0]
	if t, _ := header["type"].(string); t != contracts.KernelEventTypeSession {
		return nil, fmt.Errorf("event log %s: first line is not a session header", path)
	}

	entries := records[1:]
	log := &KernelEventLog{
		path:    path,
		header:  header,
		entries: entries,
		byID:    make(map[string]map[string]any),
	}
	log.rebuildIndex()
	return log, nil
}

func (l *KernelEventLog) SessionID() string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	id, _ := l.header["id"].(string)
	return id
}

func (l *KernelEventLog) CWD() string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	cwd, _ := l.header["cwd"].(string)
	return cwd
}

// Header returns the session header.
func (l *KernelEventLog) Header() map[string]any {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.header
}

// Entries returns all entries (excluding the header) for replay.
func (l *KernelEventLog) Entries() []map[string]any {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.entries
}

// LeafID returns the current active leaf entry id, or empty string.
func (l *KernelEventLog) LeafID() string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.activeLeafID
}

func (l *KernelEventLog) ActiveLeafID() string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.activeLeafID
}

func (l *KernelEventLog) EntryByID(id string) map[string]any {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.byID[id]
}

func (l *KernelEventLog) RewindLeafForUserMessage(targetID string) (string, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		return "", fmt.Errorf("rewind target is empty")
	}
	entry := l.byID[targetID]
	if entry == nil {
		return "", fmt.Errorf("entry %s not found", targetID)
	}
	if t, _ := entry["type"].(string); t != contracts.KernelEventTypeMessage {
		return "", fmt.Errorf("entry %s is not a message", targetID)
	}
	msg, _ := entry["message"].(map[string]any)
	if !isUserAuthoredTextMessage(msg) {
		return "", fmt.Errorf("entry %s is not a rewindable user message", targetID)
	}
	parentID, _ := entry["parentId"].(string)
	return parentID, nil
}

func (l *KernelEventLog) ActivePath() []map[string]any {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.activePathLocked()
}

func (l *KernelEventLog) activePathLocked() []map[string]any {
	return l.pathToRootLocked(l.activeLeafID)
}

func (l *KernelEventLog) PathToRoot(leafID string) []map[string]any {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.pathToRootLocked(leafID)
}

func (l *KernelEventLog) pathToRootLocked(leafID string) []map[string]any {
	if strings.TrimSpace(leafID) == "" {
		return nil
	}
	var reversed []map[string]any
	seen := make(map[string]bool)
	currentID := leafID
	for currentID != "" {
		if seen[currentID] {
			break
		}
		seen[currentID] = true
		entry := l.byID[currentID]
		if entry == nil {
			break
		}
		reversed = append(reversed, entry)
		parentID, _ := entry["parentId"].(string)
		currentID = parentID
	}
	path := make([]map[string]any, 0, len(reversed))
	for i := len(reversed) - 1; i >= 0; i-- {
		path = append(path, reversed[i])
	}
	return path
}

func (l *KernelEventLog) TreeNodes() []map[string]any {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.promptTreeNodesLocked()
}

type promptTreePrompt struct {
	entry           map[string]any
	id              string
	contextParentID string
	contextIndex    int
	promptParentID  string
	displayParentID string
	leafID          string
	branchRoot      bool
	displayOrder    int
}

type promptTreeNode struct {
	id       string
	parentID string
	order    int
	node     map[string]any
}

func (l *KernelEventLog) promptTreeNodesLocked() []map[string]any {
	if len(l.entries) == 0 {
		return nil
	}
	activePath := make(map[string]bool)
	for _, entry := range l.activePathLocked() {
		if id, _ := entry["id"].(string); id != "" {
			activePath[id] = true
		}
	}

	var prompts []*promptTreePrompt
	promptByID := make(map[string]*promptTreePrompt)
	promptByLeafID := make(map[string]*promptTreePrompt)
	contextCounts := make(map[string]int)
	contextTotals := make(map[string]int)
	for _, entry := range l.entries {
		if t, _ := entry["type"].(string); t != contracts.KernelEventTypeMessage {
			continue
		}
		msg, _ := entry["message"].(map[string]any)
		if !isUserAuthoredTextMessage(msg) {
			continue
		}
		contextParentID, _ := entry["parentId"].(string)
		contextTotals[contextParentID]++
	}
	for i, entry := range l.entries {
		t, _ := entry["type"].(string)
		if t != contracts.KernelEventTypeMessage {
			continue
		}
		id, _ := entry["id"].(string)
		if id == "" {
			continue
		}
		msg, _ := entry["message"].(map[string]any)
		if !isUserAuthoredTextMessage(msg) {
			continue
		}
		contextParentID, _ := entry["parentId"].(string)
		contextIndex := contextCounts[contextParentID]
		contextCounts[contextParentID] = contextIndex + 1
		promptParentID := l.nearestUserPromptIDLocked(contextParentID)
		displayParentID := ""
		branchRoot := false
		if promptParentID != "" && contextTotals[contextParentID] > 1 {
			displayParentID = promptParentID
			branchRoot = true
		} else if promptParentID != "" {
			parentPrompt := promptByID[promptParentID]
			if parentPrompt != nil && parentPrompt.branchRoot {
				displayParentID = promptParentID
				branchRoot = true
			} else if parentPrompt != nil {
				displayParentID = parentPrompt.displayParentID
			}
		}
		prompt := &promptTreePrompt{
			entry:           entry,
			id:              id,
			contextParentID: contextParentID,
			contextIndex:    contextIndex,
			promptParentID:  promptParentID,
			displayParentID: displayParentID,
			leafID:          l.turnLeafIDAfterPromptLocked(id, i),
			branchRoot:      branchRoot,
			displayOrder:    i * 1000,
		}
		if contextIndex > 0 {
			if sourceLeafID := l.leafSourceForTargetBeforeLocked(contextParentID, i); sourceLeafID != "" {
				if sourcePrompt := promptByLeafID[sourceLeafID]; sourcePrompt != nil {
					prompt.displayOrder = replacementPromptOrder(prompt.displayParentID, sourcePrompt, promptByID, i)
				}
			}
		}
		prompts = append(prompts, prompt)
		promptByID[id] = prompt
		if prompt.leafID != "" {
			promptByLeafID[prompt.leafID] = prompt
		}
	}

	treeNodes := make([]promptTreeNode, 0, len(prompts)+4)
	for index, prompt := range prompts {
		node := map[string]any{
			"id":           prompt.id,
			"type":         "prompt",
			"promptId":     prompt.id,
			"parentId":     nullableString(prompt.displayParentID),
			"targetLeafId": prompt.contextParentID,
			"leafId":       prompt.leafID,
			"timestamp":    prompt.entry["timestamp"],
			"active":       prompt.leafID != "" && prompt.leafID == l.activeLeafID,
			"activePath":   activePath[prompt.id] || (prompt.leafID != "" && activePath[prompt.leafID]),
			"preview":      previewEntry(prompt.entry),
			"editorText":   previewEntry(prompt.entry),
			"rewindable":   true,
		}
		if prompt.leafID != "" {
			node["targetLeafId"] = prompt.contextParentID
		}
		treeNodes = append(treeNodes, promptTreeNode{id: prompt.id, parentID: prompt.displayParentID, order: prompt.displayOrder + index, node: node})
	}

	activePromptID := ""
	for _, prompt := range prompts {
		if prompt.leafID != "" && prompt.leafID == l.activeLeafID {
			activePromptID = prompt.id
			break
		}
	}
	activeParentID := ""
	if activePromptID != "" {
		activePrompt := promptByID[activePromptID]
		if activePrompt != nil && activePrompt.contextIndex > 0 && contextTotals[activePrompt.contextParentID] > 1 {
			activeParentID = activePrompt.id
		} else if activePrompt != nil {
			activeParentID = activePrompt.displayParentID
		}
	} else if l.activeLeafID != "" {
		activeParentID = l.displayParentForLeafLocked(l.activeLeafID, prompts)
	}
	if len(prompts) > 0 {
		treeNodes = append(treeNodes, promptTreeNode{id: "slot:current", parentID: activeParentID, order: maxPromptTreeOrder(), node: map[string]any{
			"id":           "slot:current",
			"type":         "slot",
			"slot":         "current",
			"parentId":     nullableString(activeParentID),
			"targetLeafId": nullableString(l.activeLeafID),
			"active":       true,
			"activePath":   true,
			"preview":      "(current)",
		}})
	}
	for _, parentID := range l.newSlotParentIDsLocked(prompts, activeParentID) {
		id := "slot:new:" + parentID
		treeNodes = append(treeNodes, promptTreeNode{id: id, parentID: parentID, order: maxPromptTreeOrder(), node: map[string]any{
			"id":           id,
			"type":         "slot",
			"slot":         "new",
			"parentId":     nullableString(parentID),
			"targetLeafId": nullableString(l.leafForPromptIDLocked(parentID, prompts)),
			"preview":      "(new)",
		}})
	}
	return l.flattenPromptTreeNodesLocked(treeNodes)
}

func (l *KernelEventLog) flattenPromptTreeNodesLocked(nodes []promptTreeNode) []map[string]any {
	children := make(map[string][]promptTreeNode)
	for _, node := range nodes {
		children[node.parentID] = append(children[node.parentID], node)
	}
	ordered := make([]map[string]any, 0, len(nodes))
	var visit func(parentID string)
	visit = func(parentID string) {
		siblings := append([]promptTreeNode(nil), children[parentID]...)
		sort.SliceStable(siblings, func(i, j int) bool {
			return siblings[i].order < siblings[j].order
		})
		for _, node := range siblings {
			ordered = append(ordered, node.node)
			visit(node.id)
		}
	}
	visit("")
	return ordered
}

func (l *KernelEventLog) leafSourceForTargetBeforeLocked(targetID string, beforeIndex int) string {
	for i := beforeIndex - 1; i >= 0; i-- {
		entry := l.entries[i]
		if t, _ := entry["type"].(string); t != contracts.KernelEventTypeLeaf {
			continue
		}
		entryTargetID, _ := entry["targetId"].(string)
		if entryTargetID != targetID {
			continue
		}
		sourceLeafID, _ := entry["parentId"].(string)
		return sourceLeafID
	}
	return ""
}

func replacementPromptOrder(parentID string, sourcePrompt *promptTreePrompt, promptByID map[string]*promptTreePrompt, fallbackIndex int) int {
	if sourcePrompt == nil {
		return fallbackIndex * 1000
	}
	if sourcePrompt.displayParentID == parentID {
		return sourcePrompt.displayOrder - 500
	}
	groupRoot := sourcePrompt
	for groupRoot != nil && groupRoot.displayParentID != parentID {
		next := promptByID[groupRoot.displayParentID]
		if next == nil {
			break
		}
		groupRoot = next
	}
	if groupRoot != nil && groupRoot.displayParentID == parentID {
		return groupRoot.displayOrder + 500
	}
	return fallbackIndex * 1000
}

func maxPromptTreeOrder() int {
	return int(^uint(0) >> 1)
}

func (l *KernelEventLog) nearestUserPromptIDLocked(startID string) string {
	currentID := startID
	seen := make(map[string]bool)
	for currentID != "" {
		if seen[currentID] {
			return ""
		}
		seen[currentID] = true
		entry := l.byID[currentID]
		if entry == nil {
			return ""
		}
		if t, _ := entry["type"].(string); t == contracts.KernelEventTypeMessage {
			msg, _ := entry["message"].(map[string]any)
			if isUserAuthoredTextMessage(msg) {
				id, _ := entry["id"].(string)
				return id
			}
		}
		parentID, _ := entry["parentId"].(string)
		currentID = parentID
	}
	return ""
}

func (l *KernelEventLog) turnLeafIDAfterPromptLocked(promptID string, promptIndex int) string {
	currentID := promptID
	for i := promptIndex + 1; i < len(l.entries); i++ {
		entry := l.entries[i]
		t, _ := entry["type"].(string)
		if t == contracts.KernelEventTypeLeaf {
			break
		}
		parentID, _ := entry["parentId"].(string)
		if parentID != currentID {
			break
		}
		if t == contracts.KernelEventTypeMessage {
			msg, _ := entry["message"].(map[string]any)
			if isUserAuthoredTextMessage(msg) {
				break
			}
		}
		id, _ := entry["id"].(string)
		if id == "" {
			break
		}
		currentID = id
	}
	return currentID
}

func (l *KernelEventLog) displayParentForLeafLocked(leafID string, prompts []*promptTreePrompt) string {
	for _, prompt := range prompts {
		if prompt.leafID == leafID {
			return prompt.id
		}
	}
	return ""
}

func (l *KernelEventLog) newSlotParentIDsLocked(prompts []*promptTreePrompt, activeParentID string) []string {
	counts := make(map[string]int)
	order := make([]string, 0)
	for _, prompt := range prompts {
		parentID := prompt.displayParentID
		if _, ok := counts[parentID]; !ok {
			order = append(order, parentID)
		}
		counts[parentID]++
	}
	var parents []string
	for _, parentID := range order {
		if counts[parentID] > 1 && parentID != activeParentID {
			parents = append(parents, parentID)
		}
	}
	seen := make(map[string]bool, len(parents))
	for _, parentID := range parents {
		seen[parentID] = true
	}
	for _, entry := range l.entries {
		if t, _ := entry["type"].(string); t != contracts.KernelEventTypeLeaf {
			continue
		}
		sourceLeafID, _ := entry["parentId"].(string)
		parentID := continuationParentForLeaf(sourceLeafID, prompts)
		if parentID == "" || parentID == activeParentID || seen[parentID] {
			continue
		}
		seen[parentID] = true
		parents = append(parents, parentID)
	}
	return parents
}

func continuationParentForLeaf(leafID string, prompts []*promptTreePrompt) string {
	var sourcePrompt *promptTreePrompt
	hasChildren := make(map[string]bool)
	for _, prompt := range prompts {
		if prompt.displayParentID != "" {
			hasChildren[prompt.displayParentID] = true
		}
		if prompt.leafID == leafID {
			sourcePrompt = prompt
		}
	}
	if sourcePrompt == nil {
		return ""
	}
	if sourcePrompt.branchRoot || hasChildren[sourcePrompt.id] {
		if !hasChildren[sourcePrompt.id] {
			return sourcePrompt.displayParentID
		}
		return sourcePrompt.id
	}
	return sourcePrompt.displayParentID
}

func (l *KernelEventLog) leafForPromptIDLocked(promptID string, prompts []*promptTreePrompt) string {
	for _, prompt := range prompts {
		if prompt.id == promptID {
			return prompt.leafID
		}
	}
	return ""
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func isUserAuthoredTextMessage(msg map[string]any) bool {
	role, _ := msg["role"].(string)
	if role != "user" {
		return false
	}
	content := msg["content"]
	if text, ok := content.(string); ok {
		return strings.TrimSpace(text) != ""
	}
	blocks, ok := content.([]any)
	if !ok {
		return false
	}
	for _, block := range blocks {
		bm, ok := block.(map[string]any)
		if !ok {
			continue
		}
		blockType, _ := bm["type"].(string)
		if blockType == "text" {
			text, _ := bm["text"].(string)
			if strings.TrimSpace(text) != "" {
				return true
			}
		}
	}
	return false
}

func previewEntry(entry map[string]any) string {
	switch t, _ := entry["type"].(string); t {
	case contracts.KernelEventTypeMessage:
		msg, _ := entry["message"].(map[string]any)
		return previewContent(msg["content"])
	case contracts.KernelEventTypeCompaction, contracts.KernelEventTypeBranchSummary:
		summary, _ := entry["summary"].(string)
		return truncatePreview(summary)
	default:
		return ""
	}
}

func previewContent(content any) string {
	switch v := content.(type) {
	case string:
		return truncatePreview(v)
	case []any:
		var parts []string
		for _, block := range v {
			bm, ok := block.(map[string]any)
			if !ok {
				continue
			}
			switch bm["type"] {
			case "text":
				if text, _ := bm["text"].(string); text != "" {
					parts = append(parts, text)
				}
			case "tool_use":
				name, _ := bm["name"].(string)
				if name == "" {
					name = "tool"
				}
				parts = append(parts, "Tool call: "+name)
			case "tool_result":
				parts = append(parts, "Tool result")
			}
		}
		return truncatePreview(strings.Join(parts, "\n"))
	default:
		return ""
	}
}

func truncatePreview(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= 160 {
		return s
	}
	return strings.TrimSpace(s[:157]) + "..."
}

func metadataEntry(entry map[string]any) map[string]any {
	metadata := make(map[string]any)
	if msg, ok := entry["message"].(map[string]any); ok {
		for _, key := range []string{"model", "usage", "stopReason", "responseId", "cacheUsage", "diagnostics"} {
			if value, ok := msg[key]; ok {
				metadata[key] = value
			}
		}
	}
	for _, key := range []string{"details", "model", "tokensBefore", "messageCountBefore", "firstKeptEntryId", "fromId"} {
		if value, ok := entry[key]; ok {
			metadata[key] = value
		}
	}
	return metadata
}

func (l *KernelEventLog) CopyPathTo(target *KernelEventLog, targetID string) (map[string]string, string, error) {
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		targetID = l.activeLeafID
	}
	if targetID == "" {
		return nil, "", fmt.Errorf("cannot fork empty session")
	}
	if l.byID[targetID] == nil {
		return nil, "", fmt.Errorf("entry %s not found", targetID)
	}
	path := l.PathToRoot(targetID)
	if len(path) == 0 {
		return nil, "", fmt.Errorf("entry %s is not reachable", targetID)
	}
	idMap := make(map[string]string, len(path))
	var activeLeafID string
	for _, entry := range path {
		copied := copyEntryForFork(entry, idMap)
		oldID, _ := entry["id"].(string)
		newID, _ := copied["id"].(string)
		idMap[oldID] = newID
		if err := target.AppendEntry(copied); err != nil {
			return nil, "", err
		}
		activeLeafID = newID
	}
	return idMap, activeLeafID, nil
}

func copyEntryForFork(entry map[string]any, idMap map[string]string) map[string]any {
	copied := cloneMap(entry)
	oldParentID, _ := entry["parentId"].(string)
	if oldParentID == "" {
		copied["parentId"] = nil
	} else {
		copied["parentId"] = idMap[oldParentID]
	}
	copied["id"] = runtime.NewUUID()[:8]
	copied["timestamp"] = time.Now().UTC().Format(time.RFC3339Nano)
	if oldFirstKeptID, _ := entry["firstKeptEntryId"].(string); oldFirstKeptID != "" {
		if newFirstKeptID, ok := idMap[oldFirstKeptID]; ok {
			copied["firstKeptEntryId"] = newFirstKeptID
		}
	}
	if oldFromID, _ := entry["fromId"].(string); oldFromID != "" {
		if newFromID, ok := idMap[oldFromID]; ok {
			copied["fromId"] = newFromID
		}
	}
	return copied
}

func cloneMap(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src))
	for key, value := range src {
		switch v := value.(type) {
		case map[string]any:
			dst[key] = cloneMap(v)
		case []any:
			dst[key] = cloneSlice(v)
		default:
			dst[key] = v
		}
	}
	return dst
}

func cloneSlice(src []any) []any {
	dst := make([]any, len(src))
	for i, value := range src {
		switch v := value.(type) {
		case map[string]any:
			dst[i] = cloneMap(v)
		case []any:
			dst[i] = cloneSlice(v)
		default:
			dst[i] = v
		}
	}
	return dst
}

// AppendEntry appends a kernel event entry to the log and fsyncs.
func (l *KernelEventLog) AppendEntry(entry map[string]any) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.appendEntryLocked(entry)
}

func (l *KernelEventLog) appendEntryLocked(entry map[string]any) error {
	if _, ok := entry["parentId"]; !ok {
		if l.activeLeafID != "" {
			entry["parentId"] = l.activeLeafID
		} else {
			entry["parentId"] = nil
		}
	}
	if err := AppendJSONLFsync(l.path, entry); err != nil {
		return err
	}
	l.entries = append(l.entries, entry)
	l.applyEntry(entry)
	return nil
}

// MessagesForContext filters entries with type="message" and returns
// ContextMessage suitable for session-side provider request projection.
func (l *KernelEventLog) MessagesForContext() ([]contracts.ContextMessage, error) {
	return l.MessagesForContextWithHandoff(relaycompaction.DefaultHandoffTemplate)
}

func (l *KernelEventLog) MessagesForContextWithHandoff(handoffTemplate string) ([]contracts.ContextMessage, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	var msgs []contracts.ContextMessage
	path := l.activePathLocked()
	if compaction := latestCompaction(path); compaction != nil {
		summary, _ := compaction["summary"].(string)
		firstKeptID, _ := compaction["firstKeptEntryId"].(string)
		if strings.TrimSpace(summary) != "" {
			template := handoffTemplateForCompaction(compaction, handoffTemplate)
			msgs = append(msgs, contracts.ContextMessage{
				Role:    "user",
				Content: relaycompaction.RenderHandoff(template, summary),
			})
		}
		if firstKeptID != "" {
			for i, entry := range path {
				id, _ := entry["id"].(string)
				if id == firstKeptID {
					path = path[i:]
					break
				}
			}
		}
	}
	for _, e := range path {
		t, _ := e["type"].(string)
		if t == contracts.KernelEventTypeBranchSummary {
			if summary, _ := e["summary"].(string); strings.TrimSpace(summary) != "" {
				msgs = append(msgs, contracts.ContextMessage{
					Role:    "user",
					Content: "The following is a summary of a branch that this conversation came back from:\n\n<summary>\n" + strings.TrimSpace(summary) + "\n</summary>",
				})
			}
			continue
		}
		if t != contracts.KernelEventTypeMessage {
			continue
		}
		msg, _ := e["message"].(map[string]any)
		if msg == nil {
			continue
		}
		role, _ := msg["role"].(string)
		if role == "" {
			continue
		}
		content := msg["content"]
		if content == nil {
			continue
		}
		msgs = append(msgs, contracts.ContextMessage{
			Role:    role,
			Content: content,
		})
	}
	return msgs, nil
}

func handoffTemplateForCompaction(compaction map[string]any, fallback string) string {
	if template, _ := compaction["handoffTemplate"].(string); strings.TrimSpace(template) != "" {
		return template
	}
	if details, _ := compaction["details"].(map[string]any); details != nil {
		if template, _ := details["handoffTemplate"].(string); strings.TrimSpace(template) != "" {
			return template
		}
	}
	return fallback
}

func (l *KernelEventLog) LatestCompaction() map[string]any {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return latestCompaction(l.activePathLocked())
}

func (l *KernelEventLog) AppendCompaction(summary, firstKeptEntryID, model string, tokensBefore, messageCountBefore int, details map[string]any) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := map[string]any{
		"type":               contracts.KernelEventTypeCompaction,
		"id":                 runtime.NewUUID()[:8],
		"parentId":           nil,
		"timestamp":          time.Now().UTC().Format(time.RFC3339Nano),
		"summary":            summary,
		"firstKeptEntryId":   firstKeptEntryID,
		"tokensBefore":       tokensBefore,
		"messageCountBefore": messageCountBefore,
	}
	if model != "" {
		entry["model"] = model
	}
	if len(details) > 0 {
		entry["details"] = details
	}
	if l.activeLeafID != "" {
		entry["parentId"] = l.activeLeafID
	}
	return l.appendEntryLocked(entry)
}

// AppendMessage is a convenience method that creates a message entry and appends it.
func (l *KernelEventLog) AppendMessage(message map[string]any) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := map[string]any{
		"type":      contracts.KernelEventTypeMessage,
		"id":        runtime.NewUUID()[:8],
		"parentId":  nil,
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"message":   message,
	}
	// Set parentId to the current leaf
	if l.activeLeafID != "" {
		entry["parentId"] = l.activeLeafID
	}
	return l.appendEntryLocked(entry)
}

func (l *KernelEventLog) SetLeaf(targetID string) (map[string]any, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	targetID = strings.TrimSpace(targetID)
	if targetID != "" {
		if _, ok := l.byID[targetID]; !ok {
			return nil, fmt.Errorf("entry %s not found", targetID)
		}
	}
	entry := map[string]any{
		"type":      contracts.KernelEventTypeLeaf,
		"id":        runtime.NewUUID()[:8],
		"parentId":  nil,
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"targetId":  nil,
	}
	if l.activeLeafID != "" {
		entry["parentId"] = l.activeLeafID
	}
	if targetID != "" {
		entry["targetId"] = targetID
	}
	if err := l.appendEntryLocked(entry); err != nil {
		return nil, err
	}
	return entry, nil
}

func (l *KernelEventLog) AppendBranchSummary(summary, fromID string, details map[string]any) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := map[string]any{
		"type":      contracts.KernelEventTypeBranchSummary,
		"id":        runtime.NewUUID()[:8],
		"parentId":  nil,
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"summary":   summary,
		"fromId":    fromID,
	}
	if l.activeLeafID != "" {
		entry["parentId"] = l.activeLeafID
	}
	if len(details) > 0 {
		entry["details"] = details
	}
	return l.appendEntryLocked(entry)
}

func (l *KernelEventLog) AppendModelChange(model string, contextWindow int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	model = strings.TrimSpace(model)
	if model == "" {
		return fmt.Errorf("model must be non-empty")
	}
	entry := map[string]any{
		"type":      contracts.KernelEventTypeModelChange,
		"id":        runtime.NewUUID()[:8],
		"parentId":  nil,
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"model":     model,
	}
	if contextWindow > 0 {
		entry["contextWindow"] = contextWindow
	}
	if l.activeLeafID != "" {
		entry["parentId"] = l.activeLeafID
	}
	return l.appendEntryLocked(entry)
}

func (l *KernelEventLog) AppendModelOptionsChange(options contracts.ModelOptions) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	data, err := json.Marshal(options)
	if err != nil {
		return err
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return err
	}
	entry := map[string]any{
		"type":      contracts.KernelEventTypeOptionsChange,
		"id":        runtime.NewUUID()[:8],
		"parentId":  nil,
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"options":   obj,
	}
	if l.activeLeafID != "" {
		entry["parentId"] = l.activeLeafID
	}
	return l.appendEntryLocked(entry)
}

func (l *KernelEventLog) RuntimeState(base contracts.ModelConfig) contracts.ModelConfig {
	l.mu.RLock()
	defer l.mu.RUnlock()
	state := base
	for _, entry := range l.activePathLocked() {
		switch entry["type"] {
		case contracts.KernelEventTypeModelChange:
			if model, _ := entry["model"].(string); strings.TrimSpace(model) != "" {
				state.Model = strings.TrimSpace(model)
			}
		case contracts.KernelEventTypeOptionsChange:
			raw, ok := entry["options"].(map[string]any)
			if !ok {
				continue
			}
			data, err := json.Marshal(raw)
			if err != nil {
				continue
			}
			var options contracts.ModelOptions
			if err := json.Unmarshal(data, &options); err != nil {
				continue
			}
			state.Options = mergeModelOptions(state.Options, options)
		}
	}
	return state
}

func mergeModelOptions(base, override contracts.ModelOptions) contracts.ModelOptions {
	result := base
	if override.MaxTokens != 0 {
		result.MaxTokens = override.MaxTokens
	}
	if override.Sampling.Temperature != nil {
		result.Sampling.Temperature = override.Sampling.Temperature
	}
	if override.Sampling.TopP != nil {
		result.Sampling.TopP = override.Sampling.TopP
	}
	if len(override.Sampling.StopSequences) > 0 {
		result.Sampling.StopSequences = override.Sampling.StopSequences
	}
	if override.Reasoning.Enabled != nil {
		result.Reasoning.Enabled = override.Reasoning.Enabled
	}
	if override.Reasoning.Effort != "" {
		result.Reasoning.Effort = override.Reasoning.Effort
	}
	if override.Reasoning.BudgetTokens != 0 {
		result.Reasoning.BudgetTokens = override.Reasoning.BudgetTokens
	}
	if override.Reasoning.Display != "" {
		result.Reasoning.Display = override.Reasoning.Display
	}
	if override.CacheRetention != "" {
		result.CacheRetention = override.CacheRetention
	}
	if override.TimeoutMs != 0 {
		result.TimeoutMs = override.TimeoutMs
	}
	if override.MaxRetries != 0 {
		result.MaxRetries = override.MaxRetries
	}
	if len(override.ToolChoice) > 0 {
		result.ToolChoice = override.ToolChoice
	}
	if len(override.ResponseFormat) > 0 {
		result.ResponseFormat = override.ResponseFormat
	}
	return result
}

func (l *KernelEventLog) AppendSessionInfo(name string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := map[string]any{
		"type":      contracts.KernelEventTypeSessionInfo,
		"id":        runtime.NewUUID()[:8],
		"parentId":  nil,
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
	}
	if strings.TrimSpace(name) != "" {
		entry["name"] = strings.TrimSpace(name)
	}
	if l.activeLeafID != "" {
		entry["parentId"] = l.activeLeafID
	}
	return l.appendEntryLocked(entry)
}

func (l *KernelEventLog) rebuildIndex() {
	l.byID = make(map[string]map[string]any)
	l.activeLeafID = ""
	for _, entry := range l.entries {
		l.applyEntry(entry)
	}
}

func (l *KernelEventLog) applyEntry(entry map[string]any) {
	t, _ := entry["type"].(string)
	id, _ := entry["id"].(string)
	if id != "" {
		l.byID[id] = entry
	}
	if t == contracts.KernelEventTypeLeaf {
		targetID, _ := entry["targetId"].(string)
		l.activeLeafID = targetID
		return
	}
	if id != "" {
		l.activeLeafID = id
	}
}

func latestCompaction(entries []map[string]any) map[string]any {
	for i := len(entries) - 1; i >= 0; i-- {
		entry := entries[i]
		if t, _ := entry["type"].(string); t == contracts.KernelEventTypeCompaction {
			return entry
		}
	}
	return nil
}
