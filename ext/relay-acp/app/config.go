package app

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"relay/ext/compiler"
	"relay/ext/runtime"
	"relay/ext/rpcclient"
	"relay/ext/session"
	"relay/internal/profile"
)

func (sess *acpSession) isAutoApprove() bool {
	sess.cfgMu.Lock()
	defer sess.cfgMu.Unlock()
	return sess.mode == session.ModeAuto
}

func (sess *acpSession) currentMode() string {
	sess.cfgMu.Lock()
	defer sess.cfgMu.Unlock()
	if sess.mode == session.ModeAuto {
		return session.ModeAuto
	}
	return session.ModeAsk
}

func (s *acpServer) buildModesState(sess *acpSession) map[string]any {
	return map[string]any{
		"currentModeId": sess.currentMode(),
		"availableModes": []map[string]any{
			{
				"id":          session.ModeAsk,
				"name":        "Ask",
				"description": "Request approval before running tools",
			},
			{
				"id":          session.ModeAuto,
				"name":        "Auto",
				"description": "Auto-approve tool calls without prompting",
			},
		},
	}
}

func (s *acpServer) buildConfigOptions(sess *acpSession) []map[string]any {
	sess.cfgMu.Lock()
	curMode := sess.mode
	if curMode != session.ModeAuto {
		curMode = session.ModeAsk
	}
	curModel := sess.modelID
	curThinking := sess.thinking
	if curThinking == "" {
		curThinking = "off"
	}
	sess.cfgMu.Unlock()

	opts := []map[string]any{
		{
			"id":           "mode",
			"name":         "Mode",
			"description":  "Tool execution approval policy",
			"category":     "mode",
			"type":         "select",
			"currentValue": curMode,
			"options": []map[string]any{
				{"value": session.ModeAsk, "name": "Ask", "description": "Request approval before running tools"},
				{"value": session.ModeAuto, "name": "Auto", "description": "Auto-approve tool calls without prompting"},
			},
		},
	}

	// Only advertise mutable model and thought_level selectors when not pinned to an explicit --profile.
	if s.profileDir == "" {
		modelChoices := make([]map[string]any, 0, 8)
		seenModel := make(map[string]bool)
		addModel := func(val, name, desc string) {
			val = strings.TrimSpace(val)
			if val == "" || seenModel[val] {
				return
			}
			seenModel[val] = true
			if name == "" {
				name = val
			}
			item := map[string]any{"value": val, "name": name}
			if desc != "" {
				item["description"] = desc
			}
			modelChoices = append(modelChoices, item)
		}
		if curModel != "" {
			addModel(curModel, curModel, "Active session model")
		}
		for _, m := range compiler.ListModelChoices("") {
			addModel(m.Value, m.Name, m.Description)
		}
		if len(modelChoices) > 0 {
			opts = append(opts, map[string]any{
				"id":           "model",
				"name":         "Model",
				"description":  "Model or configured provider for this session",
				"category":     "model",
				"type":         "select",
				"currentValue": curModel,
				"options":      modelChoices,
			})
		}

		// ACP spec: thought_level values ordered from lowest to highest.
		thoughtDescs := map[string][2]string{
			"off":    {"Off", "Disable extended thinking"},
			"low":    {"Low", "Light reasoning effort"},
			"medium": {"Medium", "Balanced reasoning effort"},
			"high":   {"High", "Maximum reasoning effort"},
		}
		thoughtOpts := make([]map[string]any, 0, len(session.ThinkingLevels))
		for _, lvl := range session.ThinkingLevels {
			meta := thoughtDescs[lvl]
			thoughtOpts = append(thoughtOpts, map[string]any{
				"value":       lvl,
				"name":        meta[0],
				"description": meta[1],
			})
		}
		opts = append(opts, map[string]any{
			"id":           "thought_level",
			"name":         "Thought Level",
			"description":  "Reasoning effort level",
			"category":     "thought_level",
			"type":         "select",
			"currentValue": curThinking,
			"options":      thoughtOpts,
		})
	}
	return opts
}

func (s *acpServer) sendCurrentModeUpdate(sessionID, modeID string) {
	s.sendUpdate(sessionID, map[string]any{
		"sessionUpdate": "current_mode_update",
		"currentModeId": modeID,
	})
}

func (s *acpServer) sendConfigOptionsUpdate(sess *acpSession) {
	s.sendUpdate(sess.id, map[string]any{
		"sessionUpdate": "config_option_update",
		"configOptions": s.buildConfigOptions(sess),
	})
}

func (s *acpServer) sendUsageUpdate(sessionID string, used, size int64) {
	if used <= 0 {
		return
	}
	if size <= 0 {
		size = session.DefaultContextWindow
	}
	s.sendUpdate(sessionID, map[string]any{
		"sessionUpdate": "usage_update",
		"used":          used,
		"size":          size,
	})
}

func (s *acpServer) switchSessionProfile(sess *acpSession, derivedProfileDir, newModelID, newThinking string) error {
	sess.promptMu.Lock()
	defer sess.promptMu.Unlock()

	sess.cfgMu.Lock()
	oldProfileDir := sess.profileDir
	extraTools := append([]profile.ToolDeclaration(nil), sess.extraTools...)
	sess.cfgMu.Unlock()

	var newRPC *rpcclient.Client
	activeProfDir, err := session.ForkInPlace(
		sess.dir,
		func(stagingDir string) (string, error) {
			return runtime.PrepareSessionProfile(derivedProfileDir, stagingDir, extraTools)
		},
		func() {
			sess.rpc.Stop()
		},
		func(activeDir string) error {
			c, err := s.startSessionRPC(sess.id, activeDir, sess.dir)
			if err != nil {
				return err
			}
			newRPC = c
			return nil
		},
		func() {
			if oldRPC, rerr := s.startSessionRPC(sess.id, oldProfileDir, sess.dir); rerr == nil {
				sess.rpc = oldRPC
			}
		},
	)
	if err != nil {
		return err
	}

	sess.rpc = newRPC
	sess.cfgMu.Lock()
	sess.profileDir = activeProfDir
	if newModelID != "" {
		sess.modelID = newModelID
	}
	if newThinking != "" {
		sess.thinking = newThinking
	}
	sess.cfgMu.Unlock()
	return nil
}

func (s *acpServer) startSessionRPC(sessID, effectiveProfileDir, sessDir string) (*rpcclient.Client, error) {
	return rpcclient.Start(rpcclient.Config{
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
}

func (s *acpServer) handleSessionSetMode(id, params json.RawMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
		ModeID    string `json:"modeId"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.SessionID == "" || p.ModeID == "" {
		s.sendError(id, -32602, "session/set_mode requires sessionId and modeId")
		return
	}
	sess, ok, err := s.getOrWakeSession(p.SessionID)
	if err != nil {
		s.sendError(id, -32000, fmt.Sprintf("wake session %q: %v", p.SessionID, err))
		return
	}
	if !ok {
		s.sendError(id, -32602, fmt.Sprintf("unknown sessionId %q", p.SessionID))
		return
	}
	mode, err := session.NormalizeMode(p.ModeID)
	if err != nil {
		s.sendError(id, -32602, err.Error())
		return
	}
	sess.cfgMu.Lock()
	sess.mode = mode
	sess.cfgMu.Unlock()

	s.sendResult(id, map[string]any{})
	s.sendCurrentModeUpdate(sess.id, mode)
	s.sendConfigOptionsUpdate(sess)
}

func (s *acpServer) handleSessionSetConfigOption(id, params json.RawMessage) {
	var p struct {
		SessionID string          `json:"sessionId"`
		ConfigID  string          `json:"configId"`
		Value     json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.SessionID == "" || p.ConfigID == "" || len(p.Value) == 0 {
		s.sendError(id, -32602, "session/set_config_option requires sessionId, configId, and value")
		return
	}
	var val string
	if err := json.Unmarshal(p.Value, &val); err != nil {
		s.sendError(id, -32602, "config option value must be a string")
		return
	}
	val = strings.TrimSpace(val)

	sess, ok, err := s.getOrWakeSession(p.SessionID)
	if err != nil {
		s.sendError(id, -32000, fmt.Sprintf("wake session %q: %v", p.SessionID, err))
		return
	}
	if !ok {
		s.sendError(id, -32602, fmt.Sprintf("unknown sessionId %q", p.SessionID))
		return
	}

	switch p.ConfigID {
	case "mode":
		mode, err := session.NormalizeMode(val)
		if err != nil {
			s.sendError(id, -32602, err.Error())
			return
		}
		sess.cfgMu.Lock()
		sess.mode = mode
		sess.cfgMu.Unlock()
		s.sendResult(id, map[string]any{"configOptions": s.buildConfigOptions(sess)})
		s.sendCurrentModeUpdate(sess.id, mode)

	case "thought_level":
		if s.profileDir != "" {
			s.sendError(id, -32602, "thought_level cannot be changed when using explicit --profile")
			return
		}
		sess.cfgMu.Lock()
		baseProf := sess.profileDir
		sess.cfgMu.Unlock()
		cacheRoot := filepath.Join(s.sessionsDir, ".profiles")
		res, norm, err := session.DeriveThinking(baseProf, val, cacheRoot)
		if err != nil {
			s.sendError(id, -32602, err.Error())
			return
		}
		if err := s.switchSessionProfile(sess, res.OutDir, "", norm); err != nil {
			s.sendError(id, -32000, err.Error())
			return
		}
		s.sendResult(id, map[string]any{"configOptions": s.buildConfigOptions(sess)})

	case "model":
		if s.profileDir != "" {
			s.sendError(id, -32602, "model cannot be changed when using explicit --profile")
			return
		}
		if val == "" {
			s.sendError(id, -32602, "model value cannot be empty")
			return
		}
		sess.cfgMu.Lock()
		baseProf := sess.profileDir
		sess.cfgMu.Unlock()
		cacheRoot := filepath.Join(s.sessionsDir, ".profiles")
		res, err := session.DeriveModel(baseProf, val, cacheRoot, "")
		if err != nil {
			s.sendError(id, -32602, err.Error())
			return
		}
		if err := s.switchSessionProfile(sess, res.OutDir, val, ""); err != nil {
			s.sendError(id, -32000, err.Error())
			return
		}
		s.sendResult(id, map[string]any{"configOptions": s.buildConfigOptions(sess)})

	default:
		s.sendError(id, -32602, fmt.Sprintf("unknown configId %q", p.ConfigID))
	}
}

func (s *acpServer) closeActiveSession(sessionID string) bool {
	s.sessMu.Lock()
	sess, ok := s.sessions[sessionID]
	if ok {
		s.stopIdleTimerLocked(sess)
	}
	delete(s.sessions, sessionID)
	hib, wasHibernated := s.hibernated[sessionID]
	delete(s.hibernated, sessionID)
	s.sessMu.Unlock()
	if ok {
		sess.abort()
		sess.promptMu.Lock()
		sess.promptMu.Unlock()
		sess.reg.Close()
		sess.rpc.Stop()
	}
	if wasHibernated && hib.keptReg != nil {
		hib.keptReg.Close()
	}
	return ok || wasHibernated
}

func (s *acpServer) handleSessionClose(id, params json.RawMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.SessionID == "" {
		s.sendError(id, -32602, "session/close requires sessionId")
		return
	}
	s.closeActiveSession(p.SessionID)
	s.sendResult(id, map[string]any{})
}
