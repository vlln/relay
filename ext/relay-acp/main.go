// Command relay-acp exposes Relay v3 (Layer 0 `relay rpc` + Layer 1 `internal/runtime`)
// as a standard Agent Client Protocol (ACP v1) JSON-RPC 2.0 server over stdio NDJSON,
// allowing editors (Zed, JetBrains, etc.) to act as the Layer 2 UI and permission host.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"relay/internal/profile"
	"relay/internal/runtime"
	"relay/internal/trace"
)

type jsonRPCMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCErr     `json:"error,omitempty"`
}

type jsonRPCErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type acpMCPServer struct {
	Name    string `json:"name"`
	Command string `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`
	URL     string `json:"url,omitempty"`
	Env     []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"env,omitempty"`
	Headers []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"headers,omitempty"`
}

type acpServer struct {
	ctx         context.Context
	relayBin    string
	mcpBin      string
	profileDir  string
	sessionsDir string
	toolsCfg    string
	autoApprove bool
	toolTimeout time.Duration
	cancelGrace time.Duration

	clientFSRead  bool
	clientFSWrite bool

	outMu    sync.Mutex
	pendMu   sync.Mutex
	pending  map[string]chan jsonRPCMsg
	nextID   atomic.Int64
	sessMu   sync.Mutex
	sessions map[string]*acpSession
}

type acpSession struct {
	id          string
	dir         string
	cwd         string
	rpc         *relayRPC
	reg         *runtime.Registry
	promptMu    sync.Mutex
	turnMu      sync.Mutex
	turnCancel  context.CancelFunc
	allowAlways map[string]bool
	allowMu     sync.Mutex
}

func (s *acpServer) writeMsg(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	s.outMu.Lock()
	defer s.outMu.Unlock()
	_, err = os.Stdout.Write(b)
	return err
}

func (s *acpServer) sendResult(id json.RawMessage, result any) {
	_ = s.writeMsg(jsonRPCMsg{JSONRPC: "2.0", ID: id, Result: result})
}

func (s *acpServer) sendError(id json.RawMessage, code int, msg string) {
	_ = s.writeMsg(jsonRPCMsg{JSONRPC: "2.0", ID: id, Error: &jsonRPCErr{Code: code, Message: msg}})
}

func (s *acpServer) notify(method string, params any) {
	raw, _ := json.Marshal(params)
	_ = s.writeMsg(jsonRPCMsg{JSONRPC: "2.0", Method: method, Params: raw})
}

func (s *acpServer) callClient(ctx context.Context, method string, params any) (jsonRPCMsg, error) {
	idNum := s.nextID.Add(1)
	idKey := fmt.Sprintf("agent-%d", idNum)
	idRaw, _ := json.Marshal(idKey)
	ch := make(chan jsonRPCMsg, 1)
	s.pendMu.Lock()
	s.pending[idKey] = ch
	s.pendMu.Unlock()

	rawParams, _ := json.Marshal(params)
	if err := s.writeMsg(jsonRPCMsg{JSONRPC: "2.0", ID: idRaw, Method: method, Params: rawParams}); err != nil {
		s.pendMu.Lock()
		delete(s.pending, idKey)
		s.pendMu.Unlock()
		return jsonRPCMsg{}, err
	}
	select {
	case resp := <-ch:
		return resp, nil
	case <-ctx.Done():
		s.pendMu.Lock()
		delete(s.pending, idKey)
		s.pendMu.Unlock()
		return jsonRPCMsg{}, ctx.Err()
	}
}

func (s *acpServer) sendUpdate(sessionID string, update map[string]any) {
	s.notify("session/update", map[string]any{
		"sessionId": sessionID,
		"update":    update,
	})
}

func (s *acpServer) requestPermission(ctx context.Context, sess *acpSession, call trace.Block) (bool, string) {
	if s.autoApprove {
		return true, ""
	}
	// Read-only built-ins do not require interactive approval.
	if call.Name == "read_file" || call.Name == "read_skill" {
		return true, ""
	}
	sess.allowMu.Lock()
	if sess.allowAlways[call.Name] {
		sess.allowMu.Unlock()
		return true, ""
	}
	sess.allowMu.Unlock()

	resp, err := s.callClient(ctx, "session/request_permission", map[string]any{
		"sessionId": sess.id,
		"toolCall": map[string]any{
			"toolCallId": call.ID,
			"title":      call.Name,
			"status":     "pending",
			"rawInput":   call.Input,
		},
		"options": []map[string]any{
			{"optionId": "allow-once", "name": "Allow once", "kind": "allow_once"},
			{"optionId": "allow-always", "name": fmt.Sprintf("Always allow %s in this session", call.Name), "kind": "allow_always"},
			{"optionId": "reject-once", "name": "Reject", "kind": "reject_once"},
		},
	})
	if err != nil || resp.Error != nil {
		return false, "permission request cancelled"
	}
	raw, _ := json.Marshal(resp.Result)
	var parsed struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return false, "invalid permission response"
	}
	if parsed.Outcome.Outcome != "selected" {
		return false, "permission request cancelled"
	}
	switch parsed.Outcome.OptionID {
	case "allow-once":
		return true, ""
	case "allow-always":
		sess.allowMu.Lock()
		sess.allowAlways[call.Name] = true
		sess.allowMu.Unlock()
		return true, ""
	default:
		return false, "rejected by user in ACP client"
	}
}

func (s *acpServer) handleInitialize(id json.RawMessage, params json.RawMessage) {
	var p struct {
		ClientCapabilities struct {
			FS struct {
				ReadTextFile  bool `json:"readTextFile"`
				WriteTextFile bool `json:"writeTextFile"`
			} `json:"fs"`
		} `json:"clientCapabilities"`
	}
	if len(params) > 0 {
		_ = json.Unmarshal(params, &p)
	}
	s.clientFSRead = p.ClientCapabilities.FS.ReadTextFile
	s.clientFSWrite = p.ClientCapabilities.FS.WriteTextFile

	s.sendResult(id, map[string]any{
		"protocolVersion": 1,
		"agentInfo": map[string]any{
			"name":    "relay",
			"version": "3.0.0",
		},
		"agentCapabilities": map[string]any{
			"loadSession": true,
		},
	})
}

func (s *acpServer) setupSession(sessID, sessDir, cwd string, mcpServers []acpMCPServer) (*acpSession, error) {
	cwd = strings.TrimSpace(cwd)
	reg := runtime.NewRegistry()
	reg.RegisterBuiltinsInDir(s.toolTimeout, cwd)
	reg.RegisterSkills(filepath.Join(s.profileDir, "skills"))

	resolveAbs := func(p string) string {
		if p == "" {
			return ""
		}
		if !filepath.IsAbs(p) && cwd != "" {
			p = filepath.Join(cwd, p)
		}
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
		return p
	}

	// Delegate file read/write to ACP client when advertised so IDEs can provide native buffers & diff views.
	if s.clientFSRead {
		reg.Register("read_file", func(ctx context.Context, callID string, input map[string]any, _ func(string)) (string, bool, error) {
			path, _ := input["path"].(string)
			resp, err := s.callClient(ctx, "fs/read_text_file", map[string]any{
				"sessionId": sessID,
				"path":      resolveAbs(path),
			})
			if err != nil {
				return "", true, err
			}
			if resp.Error != nil {
				return resp.Error.Message, true, nil
			}
			raw, _ := json.Marshal(resp.Result)
			var out struct {
				Content string `json:"content"`
			}
			if err := json.Unmarshal(raw, &out); err != nil {
				return string(raw), false, nil
			}
			return out.Content, false, nil
		})
	}
	if s.clientFSWrite {
		reg.Register("write_file", func(ctx context.Context, callID string, input map[string]any, _ func(string)) (string, bool, error) {
			path, _ := input["path"].(string)
			content, _ := input["content"].(string)
			resp, err := s.callClient(ctx, "fs/write_text_file", map[string]any{
				"sessionId": sessID,
				"path":      resolveAbs(path),
				"content":   content,
			})
			if err != nil {
				return "", true, err
			}
			if resp.Error != nil {
				return resp.Error.Message, true, nil
			}
			return "ok", false, nil
		})
	}

	if s.toolsCfg != "" {
		if err := reg.LoadExternalFile(s.toolsCfg); err != nil {
			reg.Close()
			return nil, fmt.Errorf("load tools config: %w", err)
		}
	}

	// Auto-attach ACP session mcpServers via relay-mcp bridge when available.
	var discoveredTools []profile.ToolDeclaration
	if len(mcpServers) > 0 && s.mcpBin != "" {
		for _, ms := range mcpServers {
			var bridgeArgs []string
			if ms.URL != "" {
				bridgeArgs = append(bridgeArgs, "--url", ms.URL)
				for _, h := range ms.Headers {
					bridgeArgs = append(bridgeArgs, "--header", h.Name+": "+h.Value)
				}
			} else if ms.Command != "" {
				if cwd != "" {
					bridgeArgs = append(bridgeArgs, "--cwd", cwd)
				}
				bridgeArgs = append(bridgeArgs, "--", ms.Command)
				bridgeArgs = append(bridgeArgs, ms.Args...)
			} else {
				continue
			}
			listArgs := append([]string{"--list-tools"}, bridgeArgs...)
			listCmd := exec.Command(s.mcpBin, listArgs...)
			envMap := make(map[string]string)
			if len(ms.Env) > 0 {
				listCmd.Env = os.Environ()
				for _, e := range ms.Env {
					listCmd.Env = append(listCmd.Env, e.Name+"="+e.Value)
					envMap[e.Name] = e.Value
				}
			}
			out, err := listCmd.Output()
			if err != nil {
				continue
			}
			var decls []profile.ToolDeclaration
			if json.Unmarshal(out, &decls) != nil || len(decls) == 0 {
				continue
			}
			toolNames := make([]string, 0, len(decls))
			for _, d := range decls {
				toolNames = append(toolNames, d.Name)
				discoveredTools = append(discoveredTools, d)
			}
			reg.RegisterExternal("", runtime.ExternalToolConfig{
				Name:          ms.Name,
				Command:       s.mcpBin,
				Args:          bridgeArgs,
				Env:           envMap,
				TimeoutMs:     int(s.toolTimeout.Milliseconds()),
				CancelGraceMs: int(s.cancelGrace.Milliseconds()),
				Tools:         toolNames,
			})
		}
	}

	effectiveProfileDir, err := prepareSessionProfile(s.profileDir, sessDir, discoveredTools)
	if err != nil {
		reg.Close()
		return nil, fmt.Errorf("prepare session profile: %w", err)
	}

	// Release any existing in-process session handle BEFORE starting the new relay rpc
	// so the OS-level exclusive <sessDir>/.lock is never contested on re-entrant session/load.
	s.sessMu.Lock()
	prev, hadPrev := s.sessions[sessID]
	if hadPrev {
		delete(s.sessions, sessID)
	}
	s.sessMu.Unlock()
	if hadPrev {
		prev.turnMu.Lock()
		tc := prev.turnCancel
		prev.turnMu.Unlock()
		if tc != nil {
			tc()
		}
		_ = prev.rpc.send(map[string]any{"type": "abort"})
		prev.promptMu.Lock()
		prev.promptMu.Unlock()
		prev.reg.Close()
		prev.rpc.stop()
	}

	rpc, err := startRelayRPC(s.relayBin, effectiveProfileDir, sessDir, func(blockType, text string) {
		switch blockType {
		case "text":
			s.sendUpdate(sessID, map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": text},
			})
		case "thinking":
			s.sendUpdate(sessID, map[string]any{
				"sessionUpdate": "agent_thought_chunk",
				"content":       map[string]any{"type": "text", "text": text},
			})
		}
	})
	if err != nil {
		reg.Close()
		return nil, fmt.Errorf("start relay rpc: %w", err)
	}
	sess := &acpSession{
		id:          sessID,
		dir:         sessDir,
		cwd:         cwd,
		rpc:         rpc,
		reg:         reg,
		allowAlways: make(map[string]bool),
	}
	s.sessMu.Lock()
	s.sessions[sessID] = sess
	s.sessMu.Unlock()
	return sess, nil
}

func (s *acpServer) handleSessionNew(id json.RawMessage, params json.RawMessage) {
	var p struct {
		CWD        string         `json:"cwd"`
		MCPServers []acpMCPServer `json:"mcpServers"`
	}
	if len(params) > 0 {
		_ = json.Unmarshal(params, &p)
	}
	sessID := "sess_" + randHex(8)
	sessDir := filepath.Join(s.sessionsDir, sessID)
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		s.sendError(id, -32000, fmt.Sprintf("create session dir: %v", err))
		return
	}
	if _, err := s.setupSession(sessID, sessDir, p.CWD, p.MCPServers); err != nil {
		s.sendError(id, -32000, err.Error())
		return
	}
	s.sendResult(id, map[string]any{"sessionId": sessID})
}

// prepareSessionProfile preserves Layer 0 Axiom 1 (frozen EffectiveProfile + deterministic
// profile_fingerprint) while allowing ACP session/new mcpServers tool declarations to be
// materialized into a session-scoped frozen EffectiveProfile at <sessDir>/.profile.
func prepareSessionProfile(baseProfileDir, sessDir string, extraTools []profile.ToolDeclaration) (string, error) {
	sessProfileDir := filepath.Join(sessDir, ".profile")
	_, hasSessProfile := os.Stat(filepath.Join(sessProfileDir, "manifest.json"))

	// On session/load of an existing session, reuse its frozen <sessDir>/.profile if it already exists
	// and matches the trace header's profile_fingerprint.
	if hasSessProfile == nil {
		if log, err := trace.Open(sessDir); err == nil {
			if sp, err := profile.Load(sessProfileDir); err == nil && sp.Fingerprint == log.Header().ProfileFingerprint {
				return sessProfileDir, nil
			}
		}
	}
	if len(extraTools) == 0 {
		if hasSessProfile == nil {
			return sessProfileDir, nil
		}
		return baseProfileDir, nil
	}

	baseProf, err := profile.Load(baseProfileDir)
	if err != nil {
		return "", err
	}
	seen := make(map[string]bool, len(baseProf.Manifest.Tools))
	for _, t := range baseProf.Manifest.Tools {
		seen[t.Name] = true
	}
	merged := baseProf.Manifest
	merged.Tools = append([]profile.ToolDeclaration(nil), baseProf.Manifest.Tools...)
	added := 0
	for _, t := range extraTools {
		if strings.TrimSpace(t.Name) == "" || seen[t.Name] {
			continue
		}
		seen[t.Name] = true
		merged.Tools = append(merged.Tools, t)
		added++
	}
	if added == 0 {
		if hasSessProfile == nil {
			return sessProfileDir, nil
		}
		return baseProfileDir, nil
	}

	if err := os.MkdirAll(sessProfileDir, 0o755); err != nil {
		return "", err
	}
	manifestBytes, err := json.MarshalIndent(merged, "", "  ")
	if err != nil {
		return "", err
	}
	manifestBytes = append(manifestBytes, '\n')
	if err := os.WriteFile(filepath.Join(sessProfileDir, "manifest.json"), manifestBytes, 0o644); err != nil {
		return "", err
	}
	if sysBytes, err := os.ReadFile(filepath.Join(baseProfileDir, "system.md")); err == nil {
		if err := os.WriteFile(filepath.Join(sessProfileDir, "system.md"), sysBytes, 0o644); err != nil {
			return "", err
		}
	}
	return sessProfileDir, nil
}

func (s *acpServer) handleSessionLoad(id json.RawMessage, params json.RawMessage) {
	var p struct {
		SessionID  string         `json:"sessionId"`
		CWD        string         `json:"cwd"`
		MCPServers []acpMCPServer `json:"mcpServers"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.SessionID == "" {
		s.sendError(id, -32602, "session/load requires sessionId")
		return
	}
	if strings.ContainsAny(p.SessionID, `/\`) || p.SessionID == "." || p.SessionID == ".." {
		s.sendError(id, -32602, "invalid sessionId")
		return
	}
	sessDir := filepath.Join(s.sessionsDir, p.SessionID)
	log, err := trace.Open(sessDir)
	if err != nil {
		s.sendError(id, -32000, fmt.Sprintf("open session %q: %v", p.SessionID, err))
		return
	}
	if _, err := s.setupSession(p.SessionID, sessDir, p.CWD, p.MCPServers); err != nil {
		s.sendError(id, -32000, err.Error())
		return
	}

	path := log.PathToRoot(log.ActiveLeafID())

	// Mirror trace.Project semantics: respect latest Level-2 compaction cut (ignore Level-1 fold-only entries)
	// and omit stale ephemeral observations.
	startIdx, lastCompactIdx := 0, -1
	for i, e := range path {
		if e.Type == trace.TypeCompaction && (e.FirstKeptID != "" || strings.TrimSpace(e.Summary) != "") {
			lastCompactIdx = i
		}
	}
	if lastCompactIdx >= 0 {
		comp := path[lastCompactIdx]
		if strings.TrimSpace(comp.Summary) != "" {
			s.sendUpdate(p.SessionID, map[string]any{
				"sessionUpdate": "user_message_chunk",
				"content":       map[string]any{"type": "text", "text": "<compaction_summary>\n" + comp.Summary + "\n</compaction_summary>"},
			})
		}
		startIdx = lastCompactIdx + 1
		if comp.FirstKeptID != "" {
			for i, e := range path {
				if e.ID == comp.FirstKeptID {
					startIdx = i
					break
				}
			}
		}
	}
	window := path[startIdx:]
	lastActionIdx := -1
	for i, e := range window {
		if e.Type == trace.TypeAction {
			lastActionIdx = i
		}
	}

	resolveBlob := func(b trace.Block) string {
		if b.BlobRef != nil {
			if raw, err := log.ReadBlob(b.BlobRef.SHA256); err == nil {
				return string(raw)
			}
			return fmt.Sprintf("[blob_ref sha256=%s bytes=%d]\n%s", b.BlobRef.SHA256, b.BlobRef.ByteLength, b.BlobRef.Preview)
		}
		if b.Type == trace.BlockToolResult {
			return b.Content
		}
		return b.Text
	}

	// Replay projected active timeline back to client as ACP session/update notifications before responding.
	for i, e := range window {
		switch e.Type {
		case trace.TypeObservation:
			if e.IsEphemeral() && i < lastActionIdx {
				continue
			}
			if e.Source == "user" {
				for _, b := range e.Content {
					if b.Type == trace.BlockText {
						if txt := resolveBlob(b); txt != "" {
							s.sendUpdate(p.SessionID, map[string]any{
								"sessionUpdate": "user_message_chunk",
								"content":       map[string]any{"type": "text", "text": txt},
							})
						}
					}
				}
			} else if e.Source == "tool" {
				for _, b := range e.Content {
					if b.Type == trace.BlockToolResult {
						st := "completed"
						if b.IsError {
							st = "failed"
						}
						s.sendUpdate(p.SessionID, map[string]any{
							"sessionUpdate": "tool_call_update",
							"toolCallId":    b.ToolUseID,
							"status":        st,
							"content": []map[string]any{
								{"type": "content", "content": map[string]any{"type": "text", "text": resolveBlob(b)}},
							},
						})
					}
				}
			}
		case trace.TypeAction:
			for _, b := range e.Content {
				switch b.Type {
				case trace.BlockThinking:
					if b.Text != "" {
						s.sendUpdate(p.SessionID, map[string]any{
							"sessionUpdate": "agent_thought_chunk",
							"content":       map[string]any{"type": "text", "text": b.Text},
						})
					}
				case trace.BlockText:
					if b.Text != "" {
						s.sendUpdate(p.SessionID, map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": b.Text},
						})
					}
				case trace.BlockToolUse:
					s.sendUpdate(p.SessionID, map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    b.ID,
						"title":         b.Name,
						"status":        "pending",
						"rawInput":      b.Input,
					})
				}
			}
		}
	}

	s.sendResult(id, map[string]any{})
}

func (s *acpServer) handleSessionPrompt(id json.RawMessage, params json.RawMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
		Prompt    []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Resource *struct {
				URI  string `json:"uri"`
				Text string `json:"text"`
			} `json:"resource,omitempty"`
		} `json:"prompt"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		s.sendError(id, -32602, fmt.Sprintf("invalid params: %v", err))
		return
	}
	s.sessMu.Lock()
	sess, ok := s.sessions[p.SessionID]
	s.sessMu.Unlock()
	if !ok {
		s.sendError(id, -32602, fmt.Sprintf("unknown sessionId %q", p.SessionID))
		return
	}
	if !sess.promptMu.TryLock() {
		s.sendError(id, -32000, fmt.Sprintf("session %q already has an active prompt turn", p.SessionID))
		return
	}
	defer sess.promptMu.Unlock()

	var parts []string
	for _, blk := range p.Prompt {
		if blk.Text != "" {
			parts = append(parts, blk.Text)
		} else if blk.Resource != nil && blk.Resource.Text != "" {
			parts = append(parts, fmt.Sprintf("<resource uri=%q>\n%s\n</resource>", blk.Resource.URI, blk.Resource.Text))
		}
	}
	userText := strings.Join(parts, "\n")
	if strings.TrimSpace(userText) == "" {
		s.sendError(id, -32602, "empty prompt")
		return
	}

	tctx, tcancel := context.WithCancel(s.ctx)
	sess.turnMu.Lock()
	sess.turnCancel = tcancel
	sess.turnMu.Unlock()
	defer func() {
		sess.turnMu.Lock()
		sess.turnCancel = nil
		sess.turnMu.Unlock()
		tcancel()
	}()

	if err := sess.rpc.send(map[string]any{"type": "append", "source": "user", "content": userText}); err != nil {
		s.sendError(id, -32000, err.Error())
		return
	}

	stopReason := "end_turn"
	for {
		if err := sess.rpc.send(map[string]any{"type": "run"}); err != nil {
			s.sendError(id, -32000, err.Error())
			return
		}
		end := sess.rpc.waitTurnEnd()
		if end.Status == "aborted" || tctx.Err() != nil {
			stopReason = "cancelled"
			break
		}
		if end.Status == "closed" {
			s.sendError(id, -32000, "relay rpc closed unexpectedly")
			return
		}
		if end.Status != "awaiting_tool" || len(end.PendingToolUses) == 0 {
			break
		}
		for _, tc := range end.PendingToolUses {
			s.sendUpdate(sess.id, map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    tc.ID,
				"title":         tc.Name,
				"status":        "pending",
				"rawInput":      tc.Input,
			})
		}
		approve := func(ctx context.Context, call trace.Block) (bool, string) {
			allowed, reason := s.requestPermission(ctx, sess, call)
			if allowed {
				s.sendUpdate(sess.id, map[string]any{
					"sessionUpdate": "tool_call_update",
					"toolCallId":    call.ID,
					"status":        "in_progress",
				})
			}
			return allowed, reason
		}
		onProgress := func(callID, name, chunk string) {
			if chunk == "" {
				return
			}
			s.sendUpdate(sess.id, map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    callID,
				"status":        "in_progress",
				"content": []map[string]any{
					{"type": "content", "content": map[string]any{"type": "text", "text": chunk}},
				},
			})
		}
		results, aborted := sess.reg.Execute(tctx, end.PendingToolUses, approve, onProgress)
		for _, r := range results {
			st := "completed"
			if r.IsError {
				st = "failed"
			}
			s.sendUpdate(sess.id, map[string]any{
				"sessionUpdate": "tool_call_update",
				"toolCallId":    r.ToolUseID,
				"status":        st,
				"content": []map[string]any{
					{"type": "content", "content": map[string]any{"type": "text", "text": r.Content}},
				},
			})
		}
		if err := sess.rpc.send(map[string]any{"type": "append", "source": "tool", "content": results}); err != nil {
			s.sendError(id, -32000, err.Error())
			return
		}
		if aborted || tctx.Err() != nil {
			stopReason = "cancelled"
			break
		}
	}
	s.sendResult(id, map[string]any{"stopReason": stopReason})
}

func (s *acpServer) handleSessionCancel(params json.RawMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return
	}
	s.sessMu.Lock()
	sess, ok := s.sessions[p.SessionID]
	s.sessMu.Unlock()
	if !ok {
		return
	}
	sess.turnMu.Lock()
	tc := sess.turnCancel
	sess.turnMu.Unlock()
	if tc != nil {
		tc()
	}
	_ = sess.rpc.send(map[string]any{"type": "abort"})
}

func (s *acpServer) cancelAllActive() {
	s.sessMu.Lock()
	all := make([]*acpSession, 0, len(s.sessions))
	for _, sess := range s.sessions {
		all = append(all, sess)
	}
	s.sessMu.Unlock()
	for _, sess := range all {
		sess.turnMu.Lock()
		tc := sess.turnCancel
		sess.turnMu.Unlock()
		if tc != nil {
			tc()
		}
		_ = sess.rpc.send(map[string]any{"type": "abort"})
	}
}

func (s *acpServer) closeAll() {
	s.sessMu.Lock()
	all := s.sessions
	s.sessions = make(map[string]*acpSession)
	s.sessMu.Unlock()
	for _, sess := range all {
		sess.reg.Close()
		sess.rpc.stop()
	}
}

type turnEndEvent struct {
	Status          string        `json:"status"`
	PendingToolUses []trace.Block `json:"pending_tool_uses"`
}

type relayRPC struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	mu       sync.Mutex
	turnDone chan turnEndEvent
	readDone chan struct{}
	closed   bool
}

func startRelayRPC(binPath, profileDir, sessionDir string, onDelta func(blockType, text string)) (*relayRPC, error) {
	cmd := exec.Command(binPath, "rpc", "--profile", profileDir, "--session", sessionDir)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	r := &relayRPC{
		cmd:      cmd,
		stdin:    stdin,
		turnDone: make(chan turnEndEvent, 16),
		readDone: make(chan struct{}),
	}
	readyCh := make(chan struct{}, 1)
	go func() {
		defer close(r.readDone)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for sc.Scan() {
			raw := sc.Bytes()
			var ev map[string]any
			if err := json.Unmarshal(raw, &ev); err != nil {
				continue
			}
			switch ev["type"] {
			case "ready":
				select {
				case readyCh <- struct{}{}:
				default:
				}
			case "delta":
				bt, _ := ev["block_type"].(string)
				txt, _ := ev["text"].(string)
				if txt != "" && onDelta != nil {
					onDelta(bt, txt)
				}
			case "turn_end":
				var te turnEndEvent
				_ = json.Unmarshal(raw, &te)
				select {
				case r.turnDone <- te:
				default:
				}
			}
		}
	}()
	select {
	case <-readyCh:
		return r, nil
	case <-r.readDone:
		err := cmd.Wait()
		if err == nil {
			err = fmt.Errorf("relay rpc exited before ready")
		}
		return nil, err
	}
}

func (r *relayRPC) send(frame map[string]any) error {
	b, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	r.mu.Lock()
	defer r.mu.Unlock()
	_, err = r.stdin.Write(b)
	return err
}

func (r *relayRPC) waitTurnEnd() turnEndEvent {
	select {
	case te := <-r.turnDone:
		return te
	case <-r.readDone:
		return turnEndEvent{Status: "closed"}
	}
}

func (r *relayRPC) stop() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	_, _ = r.stdin.Write([]byte(`{"type":"abort"}` + "\n"))
	_ = r.stdin.Close()
	r.mu.Unlock()
	<-r.readDone
	_ = r.cmd.Wait()
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func defaultMCPBin() string {
	name := "relay-mcp"
	if goruntime.GOOS == "windows" {
		name += ".exe"
	}
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), name)
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}

func main() {
	relayBin := flag.String("relay", "relay", "path to relay binary")
	mcpBin := flag.String("mcp-bin", defaultMCPBin(), "optional path to relay-mcp binary for ACP session mcpServers")
	profileDir := flag.String("profile", "", "frozen EffectiveProfile directory")
	sessionsDir := flag.String("sessions-dir", filepath.Join(os.TempDir(), "relay-acp-sessions"), "directory to store Relay session traces")
	toolsCfg := flag.String("tools", "", "optional external resident-jsonl tools JSON config")
	autoApprove := flag.Bool("auto-approve", false, "skip ACP session/request_permission prompts and auto-approve tools")
	toolTimeout := flag.Duration("tool-timeout", 60*time.Second, "default timeout for built-in and session MCP tools")
	cancelGrace := flag.Duration("cancel-grace", 300*time.Millisecond, "soft cancel grace period for session MCP tools")
	flag.Parse()

	if *profileDir == "" {
		fmt.Fprintln(os.Stderr, "usage: relay-acp --profile <effective-profile-dir> [--relay <bin>] [--mcp-bin <bin>] [--sessions-dir <dir>] [--tools <tools.json>] [--auto-approve]")
		os.Exit(2)
	}

	srvCtx, srvCancel := context.WithCancel(context.Background())
	srv := &acpServer{
		ctx:         srvCtx,
		relayBin:    *relayBin,
		mcpBin:      *mcpBin,
		profileDir:  *profileDir,
		sessionsDir: *sessionsDir,
		toolsCfg:    *toolsCfg,
		autoApprove: *autoApprove,
		toolTimeout: *toolTimeout,
		cancelGrace: *cancelGrace,
		pending:     make(map[string]chan jsonRPCMsg),
		sessions:    make(map[string]*acpSession),
	}
	defer srv.closeAll()

	var wg sync.WaitGroup
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var msg jsonRPCMsg
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		// Response to an Agent-initiated request (e.g., session/request_permission, fs/read_text_file).
		if msg.Method == "" && len(msg.ID) > 0 {
			var idStr string
			if err := json.Unmarshal(msg.ID, &idStr); err == nil {
				srv.pendMu.Lock()
				ch, ok := srv.pending[idStr]
				if ok {
					delete(srv.pending, idStr)
				}
				srv.pendMu.Unlock()
				if ok {
					ch <- msg
				}
			}
			continue
		}
		switch msg.Method {
		case "initialize":
			srv.handleInitialize(msg.ID, msg.Params)
		case "session/new":
			srv.handleSessionNew(msg.ID, msg.Params)
		case "session/load":
			srv.handleSessionLoad(msg.ID, msg.Params)
		case "session/prompt":
			wg.Add(1)
			go func(id, params json.RawMessage) {
				defer wg.Done()
				srv.handleSessionPrompt(id, params)
			}(msg.ID, msg.Params)
		case "session/cancel":
			srv.handleSessionCancel(msg.Params)
		default:
			if len(msg.ID) > 0 {
				srv.sendError(msg.ID, -32601, fmt.Sprintf("method not found: %s", msg.Method))
			}
		}
	}
	// Cancel all active turns/permission waiters on stdin EOF so wg.Wait() never deadlocks.
	srvCancel()
	srv.cancelAllActive()
	wg.Wait()
}
