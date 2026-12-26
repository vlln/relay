// Command relay-acp exposes Relay v3 (Layer 0 `relay rpc` + Layer 1 `ext/runtime`)
// as a standard Agent Client Protocol (ACP v1) JSON-RPC 2.0 server over stdio NDJSON,
// allowing editors (Zed, JetBrains, Toad, etc.) to act as the Layer 2 UI and permission host.
package app

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"relay/ext/compiler"
	"relay/ext/hooks"
	piapp "relay/ext/relay-tool-pi/app"
	"relay/ext/rpcclient"
	"relay/ext/runtime"
	"relay/ext/store"
	"relay/ext/toolhost"
	"relay/internal/profile"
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
	Data    any    `json:"data,omitempty"`
}

type acpKV struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type acpMCPServer struct {
	Name    string   `json:"name"`
	Command string   `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`
	URL     string   `json:"url,omitempty"`
	Env     []acpKV  `json:"env,omitempty"`
	Headers []acpKV  `json:"headers,omitempty"`
}

type acpServer struct {
	ctx           context.Context
	relayBin      string
	daemonSocket  string
	mcpBin        string
	profileDir    string
	modelSpec     string
	thinking      string
	toolSets      []string
	sessionsDir   string
	toolsCfg      string
	autoApprove   bool
	toolTimeout   time.Duration
	cancelGrace   time.Duration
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
	id           string
	dir          string
	cwd          string
	rpc          *rpcclient.Client
	reg          *runtime.Registry
	hookRunner   *hooks.Runner
	nestedAgents *compiler.NestedAgentsTracker
	promptMu     sync.Mutex
	turnMu       sync.Mutex
	turnCancel   context.CancelFunc
	allowAlways  map[string]bool
	allowMu      sync.Mutex
	diffMu       sync.Mutex
	toolDiffs    map[string]map[string]any
}

func (sess *acpSession) abort() {
	sess.turnMu.Lock()
	tc := sess.turnCancel
	sess.turnMu.Unlock()
	if tc != nil {
		tc()
	}
	_ = sess.rpc.Abort()
}

func (sess *acpSession) setToolDiff(callID string, diff map[string]any) {
	if callID == "" || diff == nil {
		return
	}
	sess.diffMu.Lock()
	if sess.toolDiffs == nil {
		sess.toolDiffs = make(map[string]map[string]any)
	}
	sess.toolDiffs[callID] = diff
	sess.diffMu.Unlock()
}

func (sess *acpSession) takeToolDiff(callID string) map[string]any {
	sess.diffMu.Lock()
	defer sess.diffMu.Unlock()
	if sess.toolDiffs == nil {
		return nil
	}
	d := sess.toolDiffs[callID]
	delete(sess.toolDiffs, callID)
	return d
}

func (s *acpServer) writeMsg(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.outMu.Lock()
	defer s.outMu.Unlock()
	_, err = os.Stdout.Write(append(b, '\n'))
	return err
}

func (s *acpServer) sendResult(id json.RawMessage, result any) {
	_ = s.writeMsg(jsonRPCMsg{JSONRPC: "2.0", ID: id, Result: result})
}

func (s *acpServer) sendError(id json.RawMessage, code int, msg string) {
	s.sendErrorData(id, code, msg, nil)
}

func (s *acpServer) sendErrorData(id json.RawMessage, code int, msg string, data any) {
	_ = s.writeMsg(jsonRPCMsg{JSONRPC: "2.0", ID: id, Error: &jsonRPCErr{Code: code, Message: msg, Data: data}})
}

func (s *acpServer) sendUpdate(sessionID string, update map[string]any) {
	raw, _ := json.Marshal(map[string]any{"sessionId": sessionID, "update": update})
	_ = s.writeMsg(jsonRPCMsg{JSONRPC: "2.0", Method: "session/update", Params: raw})
}

func (s *acpServer) sendChunk(sessionID, kind, text string) {
	if text != "" {
		s.sendUpdate(sessionID, map[string]any{"sessionUpdate": kind, "content": map[string]any{"type": "text", "text": text}})
	}
}

func (s *acpServer) sendImageChunk(sessionID, kind, mimeType, data string) {
	if data == "" {
		return
	}
	if mimeType == "" {
		mimeType = "image/png"
	}
	s.sendUpdate(sessionID, map[string]any{
		"sessionUpdate": kind,
		"content":       map[string]any{"type": "image", "mimeType": mimeType, "data": data},
	})
}

func (s *acpServer) sendToolCall(sessionID string, call trace.Block, cwd, status string, diffBlock map[string]any) {
	s.sendUpdate(sessionID, buildToolCallUpdate(call, cwd, status, diffBlock))
}

func (s *acpServer) sendToolUpdate(sessionID, callID, status, text string, diffBlock map[string]any) {
	var content []map[string]any
	if diffBlock != nil {
		content = append(content, diffBlock)
	}
	if text != "" || len(content) == 0 {
		content = append(content, map[string]any{
			"type":    "content",
			"content": map[string]any{"type": "text", "text": text},
		})
	}
	s.sendUpdate(sessionID, map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    callID,
		"status":        status,
		"content":       content,
	})
}

func (s *acpServer) sendAvailableCommands(sessionID, cwd string) {
	cmds := []map[string]any{
		{"name": "tree", "description": "Inspect Relay session branches and active leaf path"},
		{"name": "checkout", "description": "Switch HEAD to an entry id or root to branch non-destructively"},
	}
	for _, sk := range compiler.ListAvailableSkills(cwd, "") {
		cmds = append(cmds, map[string]any{
			"name":        "skill:" + sk.Name,
			"description": sk.Description,
		})
	}
	s.sendUpdate(sessionID, map[string]any{
		"sessionUpdate":     "available_commands_update",
		"availableCommands": cmds,
	})
}

func (s *acpServer) callClient(ctx context.Context, method string, params any) (jsonRPCMsg, error) {
	idKey := fmt.Sprintf("agent-%d", s.nextID.Add(1))
	idRaw, _ := json.Marshal(idKey)
	ch := make(chan jsonRPCMsg, 1)
	s.pendMu.Lock()
	s.pending[idKey] = ch
	s.pendMu.Unlock()
	defer func() {
		s.pendMu.Lock()
		delete(s.pending, idKey)
		s.pendMu.Unlock()
	}()

	rawParams, _ := json.Marshal(params)
	if err := s.writeMsg(jsonRPCMsg{JSONRPC: "2.0", ID: idRaw, Method: method, Params: rawParams}); err != nil {
		return jsonRPCMsg{}, err
	}
	select {
	case resp := <-ch:
		return resp, nil
	case <-ctx.Done():
		return jsonRPCMsg{}, ctx.Err()
	}
}

func (s *acpServer) requestPermission(ctx context.Context, sess *acpSession, call trace.Block, diffBlock map[string]any) (bool, string) {
	if s.autoApprove || call.Name == "read_file" || call.Name == "read" {
		return true, ""
	}
	sess.allowMu.Lock()
	allowed := sess.allowAlways[call.Name]
	sess.allowMu.Unlock()
	if allowed {
		return true, ""
	}

	alwaysLabel := fmt.Sprintf("Always allow %s in this session", call.Name)
	if toolKind(call.Name) == "execute" {
		alwaysLabel = fmt.Sprintf("Always allow all %s commands in this session", call.Name)
	}
	resp, err := s.callClient(ctx, "session/request_permission", map[string]any{
		"sessionId": sess.id,
		"toolCall":  buildPermissionToolCall(call, sess.cwd, diffBlock),
		"options": []map[string]any{
			{"optionId": "allow-once", "name": "Allow once", "kind": "allow_once"},
			{"optionId": "allow-always", "name": alwaysLabel, "kind": "allow_always"},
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
	if json.Unmarshal(raw, &parsed) != nil {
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

func (s *acpServer) handleInitialize(id, params json.RawMessage) {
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
		"agentInfo":       map[string]any{"name": "relay", "version": toolhost.Version},
		"agentCapabilities": map[string]any{
			"loadSession": true,
			"promptCapabilities": map[string]any{
				"embeddedContext": true,
				"image":           true,
				"audio":           false,
			},
		},
	})
}

func (s *acpServer) attachMCPServers(reg *runtime.Registry, cwd string, mcpServers []acpMCPServer) []profile.ToolDeclaration {
	if s.mcpBin == "" {
		return nil
	}
	var discovered []profile.ToolDeclaration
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
			bridgeArgs = append(append(bridgeArgs, "--", ms.Command), ms.Args...)
		} else {
			continue
		}
		listCmd := exec.Command(s.mcpBin, append([]string{"--list-tools"}, bridgeArgs...)...)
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
			discovered = append(discovered, d)
		}
		reg.RegisterExternal("", runtime.ExternalToolConfig{
			Name: ms.Name, Command: s.mcpBin, Args: bridgeArgs, Env: envMap,
			TimeoutMs: int(s.toolTimeout.Milliseconds()), CancelGraceMs: int(s.cancelGrace.Milliseconds()), Tools: toolNames,
		})
	}
	return discovered
}

func validateSessionCWD(cwd string) (string, error) {
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return "", nil
	}
	info, err := os.Stat(cwd)
	if err != nil {
		return "", fmt.Errorf("invalid cwd %q: %w", cwd, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("invalid cwd %q: not a directory", cwd)
	}
	if abs, err := filepath.Abs(cwd); err == nil {
		return abs, nil
	}
	return cwd, nil
}

func (s *acpServer) resolveSessionProfile(sessDir, cwd string) (string, error) {
	if s.profileDir != "" {
		return s.profileDir, nil
	}
	workDir := strings.TrimSpace(cwd)
	if workDir == "" {
		workDir = "."
	}
	if log, err := store.Open(sessDir); err == nil {
		fp := log.Header().ProfileFingerprint
		_ = log.Close()
		if fp != "" {
			sessProf := filepath.Join(sessDir, ".profile")
			if sp, err := store.LoadProfile(sessProf); err == nil && sp.Fingerprint == fp {
				return sessProf, nil
			}
			if s.modelSpec == "" {
				cand := filepath.Join(workDir, ".relay", "profiles", compiler.ShortFingerprint(fp))
				if sp, err := store.LoadProfile(cand); err == nil && sp.Fingerprint == fp {
					if abs, err := filepath.Abs(cand); err == nil {
						return abs, nil
					}
					return cand, nil
				}
			}
		}
	}
	res, err := compiler.BuildAuto(compiler.AutoConfig{WorkDir: workDir, ModelSpec: s.modelSpec, Thinking: s.thinking, ToolSets: s.toolSets})
	if err != nil {
		return "", fmt.Errorf("auto-compile profile: %w", err)
	}
	return res.OutDir, nil
}

func (s *acpServer) setupSession(sessID, sessDir, cwd string, mcpServers []acpMCPServer) (*acpSession, error) {
	cwd = strings.TrimSpace(cwd)
	baseProfileDir, err := s.resolveSessionProfile(sessDir, cwd)
	if err != nil {
		return nil, err
	}
	hookRunner, err := hooks.Load(compiler.RelayHome(""), cwd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "relay-acp: warning: load hooks: %v\n", err)
		hookRunner = nil
	}
	reg := runtime.NewRegistry()
	reg.RegisterDefaults(s.toolTimeout, baseProfileDir, cwd, s.relayBin)

	// Reference to the session created below so client-FS handlers can record exact diffs.
	var sessRef *acpSession
	resolveAbs := func(p string) string { return resolveAbsPath(cwd, p) }

	if s.clientFSRead {
		clientRead := func(ctx context.Context, _ string, input map[string]any, _ func(string)) (string, bool, error) {
			path, _ := input["path"].(string)
			params := map[string]any{"sessionId": sessID, "path": resolveAbs(path)}
			if off, ok := input["offset"].(float64); ok && off > 0 {
				params["line"] = int(off)
			}
			if lim, ok := input["limit"].(float64); ok && lim > 0 {
				params["limit"] = int(lim)
			}
			resp, err := s.callClient(ctx, "fs/read_text_file", params)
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
			if json.Unmarshal(raw, &out) != nil {
				return string(raw), false, nil
			}
			return out.Content, false, nil
		}
		origRead := reg.Handler("read")
		reg.Register("read_file", clientRead)
		reg.Register("read", func(ctx context.Context, callID string, input map[string]any, onProgress func(string)) (string, bool, error) {
			if origRead != nil {
				if path, _ := input["path"].(string); isImageExt(path) {
					return origRead(ctx, callID, input, onProgress)
				}
			}
			return clientRead(ctx, callID, input, onProgress)
		})
	}
	if s.clientFSWrite {
		clientWrite := func(ctx context.Context, callID string, input map[string]any, _ func(string)) (string, bool, error) {
			path, _ := input["path"].(string)
			content, _ := input["content"].(string)
			absPath := resolveAbs(path)
			var oldPtr *string
			if s.clientFSRead {
				if readResp, err := s.callClient(ctx, "fs/read_text_file", map[string]any{"sessionId": sessID, "path": absPath}); err == nil && readResp.Error == nil {
					rawRes, _ := json.Marshal(readResp.Result)
					var readOut struct {
						Content string `json:"content"`
					}
					if json.Unmarshal(rawRes, &readOut) == nil {
						oldPtr = &readOut.Content
					}
				}
			}
			resp, err := s.callClient(ctx, "fs/write_text_file", map[string]any{"sessionId": sessID, "path": absPath, "content": content})
			if err != nil {
				return "", true, err
			}
			if resp.Error != nil {
				return resp.Error.Message, true, nil
			}
			if sessRef != nil {
				sessRef.setToolDiff(callID, makeDiffContent(absPath, oldPtr, content))
			}
			return "ok", false, nil
		}
		reg.Register("write_file", clientWrite)
		reg.Register("write", clientWrite)
		if s.clientFSRead {
			clientEdit := func(ctx context.Context, callID string, input map[string]any, _ func(string)) (string, bool, error) {
				rawPath, _ := input["path"].(string)
				if strings.TrimSpace(rawPath) == "" {
					return "missing required string parameter: path", true, nil
				}
				rawEdits, ok := input["edits"].([]any)
				if !ok || len(rawEdits) == 0 {
					return "Edit tool input is invalid. edits must contain at least one replacement.", true, nil
				}
				absPath := resolveAbs(rawPath)
				readResp, err := s.callClient(ctx, "fs/read_text_file", map[string]any{"sessionId": sessID, "path": absPath})
				if err != nil {
					return "", true, err
				}
				if readResp.Error != nil {
					return readResp.Error.Message, true, nil
				}
				rawRes, _ := json.Marshal(readResp.Result)
				var readOut struct {
					Content string `json:"content"`
				}
				if err := json.Unmarshal(rawRes, &readOut); err != nil {
					return fmt.Sprintf("Could not decode fs/read_text_file response: %v", err), true, nil
				}
				updated, count, errMsg := piapp.ApplyEdits(rawPath, readOut.Content, rawEdits)
				if errMsg != "" {
					return errMsg, true, nil
				}
				writeResp, err := s.callClient(ctx, "fs/write_text_file", map[string]any{"sessionId": sessID, "path": absPath, "content": updated})
				if err != nil {
					return "", true, err
				}
				if writeResp.Error != nil {
					return writeResp.Error.Message, true, nil
				}
				if sessRef != nil {
					oldText := readOut.Content
					sessRef.setToolDiff(callID, makeDiffContent(absPath, &oldText, updated))
				}
				return fmt.Sprintf("Successfully replaced %d block(s) in %s.", count, rawPath), false, nil
			}
			reg.Register("edit", clientEdit)
		}
	}
	if s.toolsCfg != "" {
		if err := reg.LoadExternalFile(s.toolsCfg); err != nil {
			reg.Close()
			return nil, fmt.Errorf("load tools config: %w", err)
		}
	}

	discoveredTools := s.attachMCPServers(reg, cwd, mcpServers)
	effectiveProfileDir, err := prepareSessionProfile(baseProfileDir, sessDir, discoveredTools)
	if err != nil {
		reg.Close()
		return nil, fmt.Errorf("prepare session profile: %w", err)
	}

	// Release any existing in-process session handle BEFORE starting the new relay rpc
	// so the OS-level exclusive <sessDir>/.lock is never contested on re-entrant session/load.
	s.sessMu.Lock()
	prev, hadPrev := s.sessions[sessID]
	delete(s.sessions, sessID)
	s.sessMu.Unlock()
	if hadPrev {
		prev.abort()
		prev.promptMu.Lock()
		prev.promptMu.Unlock()
		prev.reg.Close()
		prev.rpc.Stop()
	}

	rpc, err := rpcclient.Start(rpcclient.Config{
		BinaryPath:   s.relayBin,
		DaemonSocket: s.daemonSocket,
		ProfileDir:   effectiveProfileDir,
		SessionDir:   sessDir,
		OnDelta: func(blockType, text string) {
			switch blockType {
			case "text":
				s.sendChunk(sessID, "agent_message_chunk", text)
			case "thinking":
				s.sendChunk(sessID, "agent_thought_chunk", text)
			}
		},
	})
	if err != nil {
		reg.Close()
		return nil, fmt.Errorf("start relay rpc: %w", err)
	}
	sess := &acpSession{
		id:           sessID,
		dir:          sessDir,
		cwd:          cwd,
		rpc:          rpc,
		reg:          reg,
		hookRunner:   hookRunner,
		nestedAgents: compiler.NewNestedAgentsTracker(cwd),
		allowAlways:  make(map[string]bool),
		toolDiffs:    make(map[string]map[string]any),
	}
	sessRef = sess
	s.sessMu.Lock()
	s.sessions[sessID] = sess
	s.sessMu.Unlock()
	return sess, nil
}

func (s *acpServer) handleSessionNew(id, params json.RawMessage) {
	var p struct {
		CWD        string         `json:"cwd"`
		MCPServers []acpMCPServer `json:"mcpServers"`
	}
	if len(params) > 0 {
		if err := json.Unmarshal(params, &p); err != nil {
			s.sendError(id, -32602, fmt.Sprintf("invalid params: %v", err))
			return
		}
	}
	cwd, err := validateSessionCWD(p.CWD)
	if err != nil {
		s.sendError(id, -32602, err.Error())
		return
	}
	sessID := "sess_" + store.NewID()
	sessDir := filepath.Join(s.sessionsDir, sessID)
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		s.sendError(id, -32000, fmt.Sprintf("create session dir: %v", err))
		return
	}
	if _, err := s.setupSession(sessID, sessDir, cwd, p.MCPServers); err != nil {
		_ = os.RemoveAll(sessDir)
		s.sendError(id, -32000, err.Error())
		return
	}
	s.sendResult(id, map[string]any{"sessionId": sessID})
	s.sendAvailableCommands(sessID, cwd)
}

func prepareSessionProfile(baseProfileDir, sessDir string, extraTools []profile.ToolDeclaration) (string, error) {
	sessProfileDir := filepath.Join(sessDir, ".profile")
	_, hasSessProfile := os.Stat(filepath.Join(sessProfileDir, "manifest.json"))
	if hasSessProfile == nil {
		if log, err := store.Open(sessDir); err == nil {
			fp := log.Header().ProfileFingerprint
			_ = log.Close()
			if sp, err := store.LoadProfile(sessProfileDir); err == nil && sp.Fingerprint == fp {
				return sessProfileDir, nil
			}
		}
	}
	fallback := baseProfileDir
	if hasSessProfile == nil {
		fallback = sessProfileDir
	}
	if len(extraTools) == 0 {
		return fallback, nil
	}

	baseProf, err := store.LoadProfile(baseProfileDir)
	if err != nil {
		return "", err
	}
	seen := make(map[string]bool, len(baseProf.Manifest.Tools))
	for _, t := range baseProf.Manifest.Tools {
		seen[t.Name] = true
	}
	tools := append([]profile.ToolDeclaration(nil), baseProf.Manifest.Tools...)
	added := 0
	for _, t := range extraTools {
		if strings.TrimSpace(t.Name) != "" && !seen[t.Name] {
			seen[t.Name] = true
			tools = append(tools, t)
			added++
		}
	}
	if added == 0 {
		return fallback, nil
	}
	if err := os.MkdirAll(sessProfileDir, 0o755); err != nil {
		return "", err
	}
	mergedMap := map[string]any{}
	_ = json.Unmarshal(baseProf.RawManifest, &mergedMap)
	mergedMap["tools"] = tools
	manifestBytes, err := json.MarshalIndent(mergedMap, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(sessProfileDir, "manifest.json"), append(manifestBytes, '\n'), 0o644); err != nil {
		return "", err
	}
	if sysBytes, err := os.ReadFile(filepath.Join(baseProfileDir, "system.md")); err == nil {
		if err := os.WriteFile(filepath.Join(sessProfileDir, "system.md"), sysBytes, 0o644); err != nil {
			return "", err
		}
	}
	return sessProfileDir, nil
}

func (s *acpServer) handleSessionLoad(id, params json.RawMessage) {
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
	cwd, err := validateSessionCWD(p.CWD)
	if err != nil {
		s.sendError(id, -32602, err.Error())
		return
	}
	sessDir := filepath.Join(s.sessionsDir, p.SessionID)
	log, err := store.Open(sessDir)
	if err != nil {
		s.sendError(id, -32000, fmt.Sprintf("open session %q: %v", p.SessionID, err))
		return
	}
	replayProf := &profile.EffectiveProfile{
		Manifest: profile.Manifest{
			Provider: profile.ProviderConfig{
				Modalities: []string{"image/*"},
			},
		},
	}
	req := log.Project(replayProf)
	_ = log.Close()

	if _, err := s.setupSession(p.SessionID, sessDir, cwd, p.MCPServers); err != nil {
		s.sendError(id, -32000, err.Error())
		return
	}
	pendingCalls := make(map[string]bool)
	for _, m := range req.Messages {
		for _, b := range m.Content {
			switch b.Type {
			case trace.BlockText:
				if m.Role == "user" {
					s.sendChunk(p.SessionID, "user_message_chunk", b.Text)
				} else {
					s.sendChunk(p.SessionID, "agent_message_chunk", b.Text)
				}
			case trace.BlockMedia:
				if m.Role == "user" {
					s.sendImageChunk(p.SessionID, "user_message_chunk", b.MediaType, b.Data)
				} else {
					s.sendImageChunk(p.SessionID, "agent_message_chunk", b.MediaType, b.Data)
				}
			case trace.BlockThinking:
				s.sendChunk(p.SessionID, "agent_thought_chunk", b.Text)
			case trace.BlockToolUse:
				pendingCalls[b.ID] = true
				s.sendToolCall(p.SessionID, b, cwd, "pending", nil)
			case trace.BlockToolResult:
				delete(pendingCalls, b.ToolUseID)
				s.sendToolUpdate(p.SessionID, b.ToolUseID, toolStatus(b.IsError), b.Content, nil)
			}
		}
	}
	// Normalize any dangling tool_use (e.g. from an aborted/crashed turn) so UI doesn't spin forever.
	for callID := range pendingCalls {
		s.sendToolUpdate(p.SessionID, callID, "failed", "interrupted", nil)
	}
	s.sendResult(id, map[string]any{})
	s.sendAvailableCommands(p.SessionID, cwd)
}

func (s *acpServer) handleSessionPrompt(id, params json.RawMessage) {
	var p struct {
		SessionID string           `json:"sessionId"`
		Prompt    []acpPromptBlock `json:"prompt"`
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
	promptUnlocked := false
	unlockPrompt := func() {
		if !promptUnlocked {
			promptUnlocked = true
			sess.promptMu.Unlock()
		}
	}
	defer unlockPrompt()

	blocks, slashCandidate, err := parsePromptBlocks(p.Prompt)
	if err != nil {
		s.sendError(id, -32602, err.Error())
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

	if slashCandidate != "" {
		if handled, reply, err := handleSessionSlash(sess, slashCandidate); handled {
			if err != nil {
				s.sendError(id, -32000, err.Error())
				return
			}
			s.sendChunk(sess.id, "agent_message_chunk", reply)
			unlockPrompt()
			s.sendResult(id, map[string]any{"stopReason": "end_turn"})
			return
		}
		if strings.HasPrefix(slashCandidate, "/skill:") {
			expanded, err := compiler.ExpandSkillCommand(sess.cwd, "", slashCandidate)
			if err != nil {
				s.sendError(id, -32602, err.Error())
				return
			}
			blocks = []trace.Block{{Type: trace.BlockText, Text: expanded}}
		}
	}

	if len(blocks) == 1 && blocks[0].Type == trace.BlockText {
		if err := sess.rpc.AppendUser(blocks[0].Text); err != nil {
			s.sendError(id, -32000, err.Error())
			return
		}
	} else {
		if err := sess.rpc.AppendBlocks(blocks); err != nil {
			s.sendError(id, -32000, err.Error())
			return
		}
	}

	stopReason := "end_turn"
	turnStatus := "completed"
	defer func() {
		if sess.hookRunner == nil {
			return
		}
		_, leaf := sess.rpc.Status()
		for _, w := range sess.hookRunner.RunTurnEnd(s.ctx, hooks.Event{
			SessionDir:   sess.dir,
			Cwd:          sess.cwd,
			Status:       turnStatus,
			ActiveLeafID: leaf,
		}) {
			fmt.Fprintf(os.Stderr, "relay-acp: [hook] %s\n", w)
		}
	}()

	for {
		sess.rpc.ClearLastError()
		if err := sess.rpc.Run(); err != nil {
			turnStatus = "error"
			s.sendError(id, -32000, err.Error())
			return
		}
		end := sess.rpc.WaitTurnEnd()
		if end.Status == "aborted" || tctx.Err() != nil {
			stopReason = "cancelled"
			turnStatus = "aborted"
			break
		}
		if end.Status == "closed" {
			turnStatus = "error"
			s.sendError(id, -32000, "relay rpc closed unexpectedly")
			return
		}
		if end.Status == "error" {
			turnStatus = "error"
			rawErr := ""
			if end.Error != nil {
				rawErr = *end.Error
			}
			errCode, retryable, retryAfterMs := sess.rpc.LastError()
			msg, data := formatProviderError(rawErr, errCode, retryable, retryAfterMs)
			s.sendErrorData(id, -32000, msg, data)
			return
		}
		if end.Status != "awaiting_tool" || len(end.PendingToolUses) == 0 {
			break
		}

		byID := make(map[string]trace.Block, len(end.PendingToolUses))
		for _, tc := range end.PendingToolUses {
			byID[tc.ID] = tc
			diffBlock := previewToolDiff(sess.cwd, tc)
			if diffBlock != nil {
				sess.setToolDiff(tc.ID, diffBlock)
			}
			s.sendToolCall(sess.id, tc, sess.cwd, "pending", diffBlock)
		}

		approve := func(ctx context.Context, call trace.Block) (bool, string) {
			if sess.hookRunner != nil && sess.hookRunner.HasPreToolUse() {
				ok, reason := sess.hookRunner.RunPreToolUse(ctx, hooks.Event{
					SessionDir: sess.dir,
					Cwd:        sess.cwd,
					ToolName:   call.Name,
					ToolInput:  call.Input,
				})
				if !ok {
					return false, reason
				}
			}
			sess.diffMu.Lock()
			diffPreview := sess.toolDiffs[call.ID]
			sess.diffMu.Unlock()
			allowed, reason := s.requestPermission(ctx, sess, call, diffPreview)
			if allowed {
				s.sendUpdate(sess.id, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": call.ID, "status": "in_progress"})
			}
			return allowed, reason
		}

		var progMu sync.Mutex
		progBufs := make(map[string]*strings.Builder)
		onProgress := func(callID, _, chunk string) {
			if chunk == "" {
				return
			}
			progMu.Lock()
			b := progBufs[callID]
			if b == nil {
				b = &strings.Builder{}
				progBufs[callID] = b
			}
			b.WriteString(chunk)
			accum := b.String()
			progMu.Unlock()
			s.sendToolUpdate(sess.id, callID, "in_progress", accum, nil)
		}

		results, aborted := sess.reg.Execute(tctx, end.PendingToolUses, approve, onProgress)
		for i := range results {
			r := &results[i]
			call := byID[r.ToolUseID]
			diffBlock := sess.takeToolDiff(r.ToolUseID)
			if r.IsError {
				diffBlock = nil
			}
			s.sendToolUpdate(sess.id, r.ToolUseID, toolStatus(r.IsError), r.Content, diffBlock)

			if !aborted {
				if extra := sess.nestedAgents.DiscoverForToolCall(call.Name, call.Input); extra != "" {
					r.Content = strings.TrimRight(r.Content, "\n") + "\n\n" + extra
				}
				if sess.hookRunner != nil {
					for _, w := range sess.hookRunner.RunPostToolUse(tctx, hooks.Event{
						SessionDir: sess.dir,
						Cwd:        sess.cwd,
						ToolName:   call.Name,
						ToolInput:  call.Input,
						IsError:    r.IsError,
						Output:     clipRunes(r.Content, 4096),
					}) {
						fmt.Fprintf(os.Stderr, "relay-acp: [hook] %s\n", w)
					}
				}
			}
		}
		if err := sess.rpc.AppendTool(results); err != nil {
			turnStatus = "error"
			s.sendError(id, -32000, err.Error())
			return
		}
		if aborted || tctx.Err() != nil {
			stopReason = "cancelled"
			turnStatus = "aborted"
			break
		}
	}
	unlockPrompt()
	s.sendResult(id, map[string]any{"stopReason": stopReason})
}

func (s *acpServer) handleSessionCancel(params json.RawMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(params, &p) != nil {
		return
	}
	s.sessMu.Lock()
	sess, ok := s.sessions[p.SessionID]
	s.sessMu.Unlock()
	if ok {
		sess.abort()
	}
}

func toolStatus(isErr bool) string {
	if isErr {
		return "failed"
	}
	return "completed"
}

func (s *acpServer) snapshotSessions(clear bool) []*acpSession {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	all := make([]*acpSession, 0, len(s.sessions))
	for _, sess := range s.sessions {
		all = append(all, sess)
	}
	if clear {
		s.sessions = make(map[string]*acpSession)
	}
	return all
}

func (s *acpServer) cancelAllActive() {
	for _, sess := range s.snapshotSessions(false) {
		sess.abort()
	}
}

func (s *acpServer) closeAll() {
	for _, sess := range s.snapshotSessions(true) {
		sess.reg.Close()
		sess.rpc.Stop()
	}
}

func handleSessionSlash(sess *acpSession, line string) (bool, string, error) {
	cmd, arg, _ := strings.Cut(line, " ")
	arg = strings.TrimSpace(arg)
	switch cmd {
	case "/tree":
		return true, formatSessionTree(sess.dir), nil
	case "/checkout":
		if arg == "" {
			return true, "[checkout] usage: /checkout <id|root>\n", nil
		}
		var target *string
		if arg != "root" {
			resolved, err := resolveSessionEntryID(sess.dir, arg)
			if err != nil {
				return true, "", err
			}
			target = &resolved
		}
		if err := sess.rpc.Checkout(target); err != nil {
			return true, "", err
		}
		branch, leaf := "main", "root"
		if l, err := store.Open(sess.dir); err == nil {
			branch = l.ActiveBranch()
			if lid := l.ActiveLeafID(); lid != "" {
				leaf = lid
			}
			_ = l.Close()
		}
		return true, fmt.Sprintf("[checkout] branch=%s leaf=%s\n", branch, leaf), nil
	default:
		return false, "", nil
	}
}

func formatSessionTree(sessDir string) string {
	l, err := store.Open(sessDir)
	if err != nil {
		return fmt.Sprintf("[tree] error: %v\n", err)
	}
	defer l.Close()
	hdr := l.Header()
	activeBranch, activeLeaf := l.ActiveBranch(), l.ActiveLeafID()
	shortActive := activeLeaf
	if shortActive == "" {
		shortActive = "root"
	} else if len(shortActive) > 6 {
		shortActive = shortActive[:6]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[tree] session=%s  %s@%s\n", hdr.ID, activeBranch, shortActive)
	branches := make([]string, 0, len(hdr.Branches))
	for name := range hdr.Branches {
		branches = append(branches, name)
	}
	sort.Strings(branches)
	for _, name := range branches {
		meta := hdr.Branches[name]
		mark := " "
		if name == activeBranch {
			mark = "*"
		}
		parent := "root"
		if meta.ParentBranch != nil {
			parent = *meta.ParentBranch
			if meta.ParentRecordID != nil {
				parent += "@" + *meta.ParentRecordID
			}
		}
		fmt.Fprintf(&b, "  %s %s  (from %s)\n", mark, name, parent)
	}
	path := l.PathToRoot(activeLeaf)
	start := 0
	if len(path) > 12 {
		start = len(path) - 12
		fmt.Fprintf(&b, "  ... (%d earlier entries)\n", start)
	}
	for _, e := range path[start:] {
		head := ""
		if e.ID == activeLeaf {
			head = " <- HEAD"
		}
		shortID := e.ID
		if len(shortID) > 6 {
			shortID = shortID[:6]
		}
		preview := ""
		if e.Type == trace.TypeCompaction {
			preview = strings.ReplaceAll(strings.TrimSpace(e.Summary), "\n", " ")
		} else {
			for _, blk := range e.Content {
				if blk.Type == trace.BlockText && strings.TrimSpace(blk.Text) != "" {
					preview = strings.ReplaceAll(strings.TrimSpace(blk.Text), "\n", " ")
					break
				}
				if blk.Type == trace.BlockToolUse {
					preview = "tool_use(" + blk.Name + ")"
					break
				}
			}
		}
		role := "asst"
		switch {
		case e.Type == trace.TypeCompaction:
			role = "comp"
		case e.Source == "user":
			role = "user"
		case e.Source == "tool":
			role = "tool"
			if preview == "" {
				preview = "(result)"
			}
		case strings.HasPrefix(preview, "tool_use(") && strings.HasSuffix(preview, ")"):
			role = "call"
			preview = strings.TrimSuffix(strings.TrimPrefix(preview, "tool_use("), ")")
		}
		if len(preview) > 60 {
			preview = preview[:60] + "..."
		}
		fmt.Fprintf(&b, "  %s  %-4s  %s%s\n", shortID, role, preview, head)
	}
	return b.String()
}

func defaultRelayBin() string {
	if exe, err := os.Executable(); err == nil && exe != "" {
		base := strings.TrimSuffix(filepath.Base(exe), ".exe")
		if base == "relay" || strings.HasPrefix(base, "relay-") {
			if base == "relay" {
				return exe
			}
		}
	}
	return "relay"
}

func defaultACPSessionsDir() string {
	if home := compiler.RelayHome(""); home != "" {
		return filepath.Join(home, "acp-sessions")
	}
	return filepath.Join(os.TempDir(), "relay-acp-sessions")
}

func Main() {
	if err := Run(os.Args[1:]); err != nil {
		if err == flag.ErrHelp {
			os.Exit(0)
		}
		fmt.Fprintf(os.Stderr, "relay-acp: %v\n", err)
		os.Exit(2)
	}
}

func Run(args []string) error {
	fs := flag.NewFlagSet("acp", flag.ContinueOnError)
	relayBin := fs.String("relay", defaultRelayBin(), "path to relay binary")
	mcpBin := fs.String("mcp-bin", runtime.FindExtBinary("RELAY_MCP", "relay-mcp"), "optional path to relay-mcp binary for ACP session mcpServers")
	profileDir := fs.String("profile", "", "optional frozen EffectiveProfile directory (auto-compiled per session cwd if omitted)")
	modelSpec := fs.String("model", "", "optional model or <protocol>/<model> override for zero-config mode")
	thinking := fs.String("thinking", "", "optional reasoning/thinking level for zero-config mode (off, low, medium, high)")
	var toolSets multiFlag
	fs.Var(&toolSets, "tool-sets", "built-in tool sets for zero-config mode: fs, shell, pty, subagent, web, pi (repeatable or comma-separated)")
	sessionsDir := fs.String("sessions-dir", defaultACPSessionsDir(), "directory to store Relay session traces")
	toolsCfg := fs.String("tools", "", "optional external resident-jsonl tools JSON config")
	autoApprove := fs.Bool("auto-approve", false, "skip ACP session/request_permission prompts and auto-approve tools")
	daemonSock := fs.String("daemon", os.Getenv("RELAY_DAEMON"), "optional relay serve Unix socket path (defaults to $RELAY_DAEMON)")
	toolTimeout := fs.Duration("tool-timeout", 60*time.Second, "default timeout for built-in and session MCP tools")
	cancelGrace := fs.Duration("cancel-grace", 300*time.Millisecond, "soft cancel grace period for session MCP tools")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := compiler.ValidateToolSets(toolSets); err != nil {
		return err
	}
	if _, _, err := compiler.ParseThinking(*thinking); err != nil {
		return err
	}
	if *profileDir != "" && (*modelSpec != "" || *thinking != "" || len(toolSets) > 0) {
		fmt.Fprintf(os.Stderr, "relay-acp: warning: --profile is set; ignoring zero-config flags (--model/--thinking/--tool-sets)\n")
	}

	srvCtx, srvCancel := context.WithCancel(context.Background())
	srv := &acpServer{
		ctx: srvCtx, relayBin: *relayBin, daemonSocket: *daemonSock, mcpBin: *mcpBin, profileDir: *profileDir, modelSpec: *modelSpec, thinking: *thinking,
		toolSets: toolSets, sessionsDir: *sessionsDir,
		toolsCfg: *toolsCfg, autoApprove: *autoApprove, toolTimeout: *toolTimeout, cancelGrace: *cancelGrace,
		pending: make(map[string]chan jsonRPCMsg), sessions: make(map[string]*acpSession),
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
		if json.Unmarshal([]byte(line), &msg) != nil {
			continue
		}
		if msg.Method == "" && len(msg.ID) > 0 {
			var idStr string
			if json.Unmarshal(msg.ID, &idStr) == nil {
				srv.pendMu.Lock()
				ch, ok := srv.pending[idStr]
				delete(srv.pending, idStr)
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
	srvCancel()
	srv.cancelAllActive()
	wg.Wait()
	return nil
}

func isImageExt(path string) bool {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(path))) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return true
	default:
		return false
	}
}

func resolveSessionEntryID(sessDir, arg string) (string, error) {
	l, err := store.Open(sessDir)
	if err != nil {
		return "", err
	}
	defer l.Close()
	return l.ResolveEntryID(arg)
}

type multiFlag []string

func (m *multiFlag) String() string { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		if p := strings.TrimSpace(part); p != "" {
			*m = append(*m, p)
		}
	}
	return nil
}
