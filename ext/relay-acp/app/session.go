package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"relay/ext/compiler"
	"relay/ext/hooks"
	"relay/ext/runtime"
	"relay/ext/session"
	"relay/ext/store"
	"relay/ext/toolhost"
	"relay/internal/profile"
	"relay/internal/trace"
)

const sessionListPageSize = 20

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
		listArgs := make([]string, 0, len(s.mcpPrefixArgs)+1+len(bridgeArgs))
		listArgs = append(listArgs, s.mcpPrefixArgs...)
		listArgs = append(listArgs, "--list-tools")
		listArgs = append(listArgs, bridgeArgs...)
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
			discovered = append(discovered, d)
		}
		toolArgs := append(append([]string{}, s.mcpPrefixArgs...), bridgeArgs...)
		reg.RegisterExternal("", runtime.ExternalToolConfig{
			Name: ms.Name, Command: s.mcpBin, Args: toolArgs, Env: envMap,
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
	return s.setupSessionWithRegistry(sessID, sessDir, cwd, mcpServers, nil, nil)
}

func (s *acpServer) setupSessionWithRegistry(sessID, sessDir, cwd string, mcpServers []acpMCPServer, reusedReg *runtime.Registry, reusedExtraTools []profile.ToolDeclaration) (*acpSession, error) {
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
	reg := reusedReg
	if reg == nil {
		reg = runtime.NewRegistry()
		reg.SetDaemonSocket(s.daemonSocket)
		reg.RegisterDefaults(s.toolTimeout, baseProfileDir, cwd, s.relayBin)
	}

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
				updated, count, errMsg := toolhost.ApplyEdits(rawPath, readOut.Content, rawEdits)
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
	discoveredTools := reusedExtraTools
	if reusedReg == nil {
		if s.toolsCfg != "" {
			if err := reg.LoadExternalFile(s.toolsCfg); err != nil {
				reg.Close()
				return nil, fmt.Errorf("load tools config: %w", err)
			}
		}
		discoveredTools = s.attachMCPServers(reg, cwd, mcpServers)
	}
	effectiveProfileDir, err := prepareSessionProfile(baseProfileDir, sessDir, discoveredTools)
	if err != nil {
		reg.Close()
		return nil, fmt.Errorf("prepare session profile: %w", err)
	}

	// Release any existing in-process session handle BEFORE starting the new relay rpc
	// so the OS-level exclusive <sessDir>/.lock is never contested on re-entrant session/load or session/resume.
	// Skip when waking a hibernated session with a preserved stateful registry.
	if reusedReg == nil {
		s.closeActiveSession(sessID)
	}

	rpc, err := s.startSessionRPC(sessID, effectiveProfileDir, sessDir)
	if err != nil {
		reg.Close()
		return nil, fmt.Errorf("start relay rpc: %w", err)
	}
	initMode := session.ModeAsk
	if s.autoApprove {
		initMode = session.ModeAuto
	}
	meta := session.InspectProfile(effectiveProfileDir, s.modelSpec, s.thinking)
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
		mode:         initMode,
		profileDir:   effectiveProfileDir,
		modelID:      meta.ModelID,
		thinking:     meta.Thinking,
		contextSize:  meta.ContextWindow,
		extraTools:   discoveredTools,
		mcpServers:   append([]acpMCPServer(nil), mcpServers...),
	}
	sessRef = sess
	if cwd != "" {
		_ = session.SaveSessionMeta(sessDir, cwd, "")
	}
	s.sessMu.Lock()
	delete(s.hibernated, sessID)
	s.sessions[sessID] = sess
	s.armIdleTimerLocked(sess)
	s.sessMu.Unlock()
	return sess, nil
}

func (s *acpServer) stopIdleTimerLocked(sess *acpSession) {
	if sess.idleTimer != nil {
		sess.idleTimer.Stop()
		sess.idleTimer = nil
	}
}

func (s *acpServer) armIdleTimerLocked(sess *acpSession) {
	if s.idleTTL <= 0 || sess == nil {
		return
	}
	s.stopIdleTimerLocked(sess)
	sess.idleTimer = time.AfterFunc(s.idleTTL, func() {
		s.hibernateSession(sess)
	})
}

func (s *acpServer) hibernateSession(sess *acpSession) {
	s.sessMu.Lock()
	if s.sessions[sess.id] != sess || sess.activePrompts > 0 {
		s.sessMu.Unlock()
		return
	}
	sess.cfgMu.Lock()
	mode := sess.mode
	profDir := sess.profileDir
	modelID := sess.modelID
	thinking := sess.thinking
	sess.cfgMu.Unlock()

	sess.allowMu.Lock()
	allowCopy := make(map[string]bool, len(sess.allowAlways))
	for k, v := range sess.allowAlways {
		allowCopy[k] = v
	}
	sess.allowMu.Unlock()

	// Tier 1: always hibernate RPC (lossless, persisted on disk, releases .lock and history RAM).
	// Tier 2: preserve registry if MCP servers or any live stateful tool process (e.g. pty/shell)
	// are active, reclaiming only stateless tool processes so stateful handles are never disrupted.
	keepReg := len(sess.mcpServers) > 0 || sess.reg.HasLiveStatefulProcesses()
	var keptReg *runtime.Registry
	var keptExtra []profile.ToolDeclaration
	if keepReg {
		keptReg = sess.reg
		keptExtra = append([]profile.ToolDeclaration(nil), sess.extraTools...)
	}

	s.stopIdleTimerLocked(sess)
	delete(s.sessions, sess.id)
	s.hibernated[sess.id] = hibernatedSession{
		dir:         sess.dir,
		cwd:         sess.cwd,
		mcpServers:  append([]acpMCPServer(nil), sess.mcpServers...),
		mode:        mode,
		profileDir:  profDir,
		modelID:     modelID,
		thinking:    thinking,
		allowAlways: allowCopy,
		keptReg:     keptReg,
		extraTools:  keptExtra,
	}
	s.sessMu.Unlock()

	if keepReg {
		sess.reg.CloseStateless()
	} else {
		sess.reg.Close()
	}
	sess.rpc.Stop()
}

func (s *acpServer) getOrWakeSession(sessionID string) (*acpSession, bool, error) {
	s.sessMu.Lock()
	if sess, ok := s.sessions[sessionID]; ok {
		if sess.activePrompts == 0 {
			s.armIdleTimerLocked(sess)
		}
		s.sessMu.Unlock()
		return sess, true, nil
	}
	_, wasHibernated := s.hibernated[sessionID]
	s.sessMu.Unlock()
	if !wasHibernated {
		return nil, false, nil
	}

	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()

	s.sessMu.Lock()
	if sess, ok := s.sessions[sessionID]; ok {
		if sess.activePrompts == 0 {
			s.armIdleTimerLocked(sess)
		}
		s.sessMu.Unlock()
		return sess, true, nil
	}
	hib, ok := s.hibernated[sessionID]
	s.sessMu.Unlock()
	if !ok {
		return nil, false, nil
	}

	sess, err := s.setupSessionWithRegistry(sessionID, hib.dir, hib.cwd, hib.mcpServers, hib.keptReg, hib.extraTools)
	if err != nil {
		return nil, false, err
	}
	sess.cfgMu.Lock()
	sess.mode = hib.mode
	curProf := sess.profileDir
	sess.cfgMu.Unlock()

	sess.allowMu.Lock()
	for k, v := range hib.allowAlways {
		sess.allowAlways[k] = v
	}
	sess.allowMu.Unlock()

	if hib.profileDir != "" && hib.profileDir != curProf {
		if err := s.switchSessionProfile(sess, hib.profileDir, hib.modelID, hib.thinking); err != nil {
			return nil, false, err
		}
	}
	return sess, true, nil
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
	sess, err := s.setupSession(sessID, sessDir, cwd, p.MCPServers)
	if err != nil {
		_ = os.RemoveAll(sessDir)
		s.sendError(id, -32000, err.Error())
		return
	}
	s.sendResult(id, map[string]any{
		"sessionId":     sessID,
		"modes":         s.buildModesState(sess),
		"configOptions": s.buildConfigOptions(sess),
	})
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
	if err := session.ValidateSessionID(p.SessionID); err != nil {
		s.sendError(id, -32602, err.Error())
		return
	}
	cwd, err := validateSessionCWD(p.CWD)
	if err != nil {
		s.sendError(id, -32602, err.Error())
		return
	}
	sessDir := filepath.Join(s.sessionsDir, p.SessionID)
	if _, statErr := os.Stat(sessDir); errors.Is(statErr, os.ErrNotExist) {
		s.sendError(id, -32002, fmt.Sprintf("session %q not found", p.SessionID))
		return
	}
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

	sess, err := s.setupSession(p.SessionID, sessDir, cwd, p.MCPServers)
	if err != nil {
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
	s.sendResult(id, map[string]any{
		"modes":         s.buildModesState(sess),
		"configOptions": s.buildConfigOptions(sess),
	})
	s.sendAvailableCommands(p.SessionID, cwd)
}

// handleSessionResume implements ACP v1 session/resume: restores an existing
// persisted session without replaying historical message/tool chunks.
func (s *acpServer) handleSessionResume(id, params json.RawMessage) {
	var p struct {
		SessionID  string         `json:"sessionId"`
		CWD        string         `json:"cwd"`
		MCPServers []acpMCPServer `json:"mcpServers"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.SessionID == "" {
		s.sendError(id, -32602, "session/resume requires sessionId")
		return
	}
	if err := session.ValidateSessionID(p.SessionID); err != nil {
		s.sendError(id, -32602, err.Error())
		return
	}
	cwd, err := validateSessionCWD(p.CWD)
	if err != nil {
		s.sendError(id, -32602, err.Error())
		return
	}
	sessDir := filepath.Join(s.sessionsDir, p.SessionID)
	if _, statErr := os.Stat(sessDir); errors.Is(statErr, os.ErrNotExist) {
		s.sendError(id, -32002, fmt.Sprintf("session %q not found", p.SessionID))
		return
	}
	log, err := store.Open(sessDir)
	if err != nil {
		s.sendError(id, -32000, fmt.Sprintf("open session %q: %v", p.SessionID, err))
		return
	}
	_ = log.Close()

	sess, err := s.setupSession(p.SessionID, sessDir, cwd, p.MCPServers)
	if err != nil {
		s.sendError(id, -32000, err.Error())
		return
	}
	s.sendResult(id, map[string]any{
		"modes":         s.buildModesState(sess),
		"configOptions": s.buildConfigOptions(sess),
	})
	s.sendAvailableCommands(p.SessionID, cwd)
}

type listCursor struct {
	Offset int `json:"o"`
}

func encodeListCursor(offset int) string {
	b, _ := json.Marshal(listCursor{Offset: offset})
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeListCursor(raw string) (int, error) {
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid cursor")
	}
	var c listCursor
	if err := json.Unmarshal(b, &c); err != nil || c.Offset < 0 {
		return 0, fmt.Errorf("invalid cursor")
	}
	return c.Offset, nil
}

// handleSessionList implements ACP v1 session/list with newest-first ordering,
// optional cwd filtering, and opaque cursor pagination.
func (s *acpServer) handleSessionList(id, params json.RawMessage) {
	var p struct {
		CWD    string `json:"cwd"`
		Cursor string `json:"cursor"`
	}
	if len(params) > 0 {
		if err := json.Unmarshal(params, &p); err != nil {
			s.sendError(id, -32602, fmt.Sprintf("invalid params: %v", err))
			return
		}
	}
	offset := 0
	if p.Cursor != "" {
		off, err := decodeListCursor(p.Cursor)
		if err != nil {
			s.sendError(id, -32602, err.Error())
			return
		}
		offset = off
	}
	all, err := session.ListSessions(s.sessionsDir, p.CWD)
	if err != nil {
		s.sendError(id, -32000, fmt.Sprintf("list sessions: %v", err))
		return
	}
	if offset > len(all) {
		s.sendError(id, -32602, "cursor out of range")
		return
	}
	end := offset + sessionListPageSize
	if end > len(all) {
		end = len(all)
	}
	page := make([]map[string]any, 0, end-offset)
	for _, it := range all[offset:end] {
		entry := map[string]any{
			"sessionId": it.ID,
			"cwd":       it.CWD,
			"updatedAt": it.UpdatedAt.UTC().Format(time.RFC3339),
		}
		if it.Title != "" {
			entry["title"] = it.Title
		}
		page = append(page, entry)
	}
	res := map[string]any{
		"sessions": page,
	}
	if end < len(all) {
		res["nextCursor"] = encodeListCursor(end)
	}
	s.sendResult(id, res)
}

// handleSessionDelete implements ACP v1 session/delete: closes any active handle
// and deletes the persisted session directory from disk.
func (s *acpServer) handleSessionDelete(id, params json.RawMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.SessionID == "" {
		s.sendError(id, -32602, "session/delete requires sessionId")
		return
	}
	if err := session.ValidateSessionID(p.SessionID); err != nil {
		s.sendError(id, -32602, err.Error())
		return
	}
	s.closeActiveSession(p.SessionID)
	if err := session.DeleteSession(s.sessionsDir, p.SessionID); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.sendError(id, -32002, fmt.Sprintf("session %q not found", p.SessionID))
			return
		}
		s.sendError(id, -32000, fmt.Sprintf("delete session %q: %v", p.SessionID, err))
		return
	}
	s.sendResult(id, map[string]any{})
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
	var sess *acpSession
	for attempt := 0; attempt < 2; attempt++ {
		got, ok, err := s.getOrWakeSession(p.SessionID)
		if err != nil {
			s.sendError(id, -32000, fmt.Sprintf("wake session %q: %v", p.SessionID, err))
			return
		}
		if !ok {
			s.sendError(id, -32602, fmt.Sprintf("unknown sessionId %q", p.SessionID))
			return
		}
		s.sessMu.Lock()
		if s.sessions[p.SessionID] == got {
			got.activePrompts++
			s.stopIdleTimerLocked(got)
			sess = got
			s.sessMu.Unlock()
			break
		}
		s.sessMu.Unlock()
	}
	if sess == nil {
		s.sendError(id, -32602, fmt.Sprintf("unknown sessionId %q", p.SessionID))
		return
	}
	defer func() {
		s.sessMu.Lock()
		sess.activePrompts--
		if sess.activePrompts == 0 && s.sessions[sess.id] == sess {
			s.armIdleTimerLocked(sess)
		}
		s.sessMu.Unlock()
	}()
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

	// Record first user prompt text as session title if unset.
	if session.LoadSessionMeta(sess.dir).Title == "" {
		for _, b := range blocks {
			if b.Type == trace.BlockText && strings.TrimSpace(b.Text) != "" {
				_ = session.SaveSessionMeta(sess.dir, sess.cwd, b.Text)
				break
			}
		}
	}

	var progMu sync.Mutex
	progBufs := make(map[string]*strings.Builder)
	host := &session.Host{
		SessionDir:   sess.dir,
		WorkDir:      sess.cwd,
		RPC:          sess.rpc,
		Registry:     sess.reg,
		Hooks:        sess.hookRunner,
		NestedAgents: sess.nestedAgents,
	}
	res := host.RunTurn(tctx, blocks, nil, session.TurnCallbacks{
		OnToolsStart: func(calls []trace.Block) {
			progMu.Lock()
			progBufs = make(map[string]*strings.Builder)
			progMu.Unlock()
			for _, tc := range calls {
				diffBlock := previewToolDiff(sess.cwd, tc)
				if diffBlock != nil {
					sess.setToolDiff(tc.ID, diffBlock)
				}
				s.sendToolCall(sess.id, tc, sess.cwd, "pending", diffBlock)
			}
		},
		RequestApproval: func(ctx context.Context, call trace.Block) (bool, string) {
			sess.diffMu.Lock()
			diffPreview := sess.toolDiffs[call.ID]
			sess.diffMu.Unlock()
			allowed, reason := s.requestPermission(ctx, sess, call, diffPreview)
			if allowed {
				s.sendUpdate(sess.id, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": call.ID, "status": "in_progress"})
			}
			return allowed, reason
		},
		OnToolProgress: func(callID, _, chunk string) {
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
		},
		OnToolsDone: func(_ []trace.Block, results []trace.Block, _ bool) {
			for i := range results {
				r := &results[i]
				diffBlock := sess.takeToolDiff(r.ToolUseID)
				if r.IsError {
					diffBlock = nil
				}
				s.sendToolUpdate(sess.id, r.ToolUseID, toolStatus(r.IsError), r.Content, diffBlock)
			}
		},
		OnHookWarning: func(w string) {
			fmt.Fprintf(os.Stderr, "relay-acp: [hook] %s\n", w)
		},
		OnContextOverflow: func(_ context.Context) (string, string, bool) {
			return session.BuildCompactionSummary(sess.dir, 2)
		},
		OnCompacted: func(firstKeptID string) {
			fmt.Fprintf(os.Stderr, "relay-acp: [compact] auto-compacted on context_overflow (first_kept_id=%s)\n", firstKeptID)
		},
	})
	if res.Status == "error" && res.Err != nil {
		msg, data := formatProviderError(res.Err.Message, res.Err.Code, res.Err.Retryable, res.Err.RetryAfterMs)
		s.sendErrorData(id, -32000, msg, data)
		return
	}
	if used := res.TotalTokens(); used > 0 {
		s.sendUsageUpdate(sess.id, used, sess.contextSize)
	}
	stopReason := "end_turn"
	if res.Status == "aborted" {
		stopReason = "cancelled"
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
		if clear {
			s.stopIdleTimerLocked(sess)
		}
		all = append(all, sess)
	}
	if clear {
		s.sessions = make(map[string]*acpSession)
		s.hibernated = make(map[string]hibernatedSession)
	}
	return all
}

func (s *acpServer) cancelAllActive() {
	for _, sess := range s.snapshotSessions(false) {
		sess.abort()
	}
}

func (s *acpServer) closeAll() {
	s.sessMu.Lock()
	var keptRegs []*runtime.Registry
	for _, hib := range s.hibernated {
		if hib.keptReg != nil {
			keptRegs = append(keptRegs, hib.keptReg)
		}
	}
	s.sessMu.Unlock()
	for _, sess := range s.snapshotSessions(true) {
		sess.reg.Close()
		sess.rpc.Stop()
	}
	for _, reg := range keptRegs {
		reg.Close()
	}
}

func handleSessionSlash(sess *acpSession, line string) (bool, string, error) {
	cmd, arg, _ := strings.Cut(line, " ")
	arg = strings.TrimSpace(arg)
	switch cmd {
	case "/tree":
		return true, session.FormatTree(sess.dir, session.TreeOptions{}), nil
	case "/compact":
		kept, err := session.CompactManual(sess.rpc, sess.dir, 2, arg)
		if err != nil {
			return true, "", err
		}
		return true, fmt.Sprintf("[compact] first_kept_id=%s\n", kept), nil
	case "/checkout":
		if arg == "" {
			return true, "[checkout] usage: /checkout <id|root>\n", nil
		}
		var target *string
		if arg != "root" {
			resolved, err := session.ResolveEntryID(sess.dir, arg)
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
