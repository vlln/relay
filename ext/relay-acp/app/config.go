package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"relay/ext/compiler"
	"relay/ext/rpcclient"
	"relay/ext/store"
	"relay/internal/profile"
)

const (
	modeAsk  = "ask"
	modeAuto = "auto"

	defaultContextWindow int64 = 200000
)

func (sess *acpSession) isAutoApprove() bool {
	sess.cfgMu.Lock()
	defer sess.cfgMu.Unlock()
	return sess.mode == modeAuto
}

func (sess *acpSession) currentMode() string {
	sess.cfgMu.Lock()
	defer sess.cfgMu.Unlock()
	if sess.mode == modeAuto {
		return modeAuto
	}
	return modeAsk
}

func (s *acpServer) buildModesState(sess *acpSession) map[string]any {
	return map[string]any{
		"currentModeId": sess.currentMode(),
		"availableModes": []map[string]any{
			{
				"id":          modeAsk,
				"name":        "Ask",
				"description": "Request approval before running tools",
			},
			{
				"id":          modeAuto,
				"name":        "Auto",
				"description": "Auto-approve tool calls without prompting",
			},
		},
	}
}

func (s *acpServer) buildConfigOptions(sess *acpSession) []map[string]any {
	sess.cfgMu.Lock()
	curMode := sess.mode
	if curMode != modeAuto {
		curMode = modeAsk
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
				{"value": modeAsk, "name": "Ask", "description": "Request approval before running tools"},
				{"value": modeAuto, "name": "Auto", "description": "Auto-approve tool calls without prompting"},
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
		opts = append(opts, map[string]any{
			"id":           "thought_level",
			"name":         "Thought Level",
			"description":  "Reasoning effort level",
			"category":     "thought_level",
			"type":         "select",
			"currentValue": curThinking,
			"options": []map[string]any{
				{"value": "off", "name": "Off", "description": "Disable extended thinking"},
				{"value": "low", "name": "Low", "description": "Light reasoning effort"},
				{"value": "medium", "name": "Medium", "description": "Balanced reasoning effort"},
				{"value": "high", "name": "High", "description": "Maximum reasoning effort"},
			},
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
		size = defaultContextWindow
	}
	s.sendUpdate(sessionID, map[string]any{
		"sessionUpdate": "usage_update",
		"used":          used,
		"size":          size,
	})
}

func inferSessionProfileMeta(profileDir, fallbackModelSpec, fallbackThinking string) (modelID, thinking string, ctxSize int64) {
	modelID = strings.TrimSpace(fallbackModelSpec)
	thinking = strings.ToLower(strings.TrimSpace(fallbackThinking))
	ctxSize = defaultContextWindow
	if prof, err := store.LoadProfile(profileDir); err == nil {
		var cm compiler.CompiledManifest
		_ = json.Unmarshal(prof.RawManifest, &cm)
		if m := strings.TrimSpace(cm.Provider.Model); m != "" {
			if modelID == "" {
				if proto := strings.TrimSpace(cm.Provider.Protocol); proto != "" && !strings.Contains(m, "/") {
					modelID = proto + "/" + m
				} else {
					modelID = m
				}
			}
		}
		if prof.Manifest.Options.Reasoning != nil {
			if eff := strings.ToLower(strings.TrimSpace(prof.Manifest.Options.Reasoning.Effort)); eff != "" {
				thinking = eff
			}
		} else if thinking == "" {
			thinking = "off"
		}
	}
	if thinking == "" {
		thinking = "off"
	}
	return modelID, thinking, ctxSize
}

func (s *acpServer) switchSessionProfile(sess *acpSession, derivedProfileDir, newModelID, newThinking string) error {
	sess.promptMu.Lock()
	defer sess.promptMu.Unlock()

	sess.cfgMu.Lock()
	oldProfileDir := sess.profileDir
	extraTools := append([]profile.ToolDeclaration(nil), sess.extraTools...)
	sess.cfgMu.Unlock()

	stagingDir := sess.dir + ".switch." + store.NewID()
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		return fmt.Errorf("create staging dir: %w", err)
	}
	cleanupStaging := true
	defer func() {
		if cleanupStaging {
			_ = os.RemoveAll(stagingDir)
		}
	}()

	finalProfDir, err := prepareSessionProfile(derivedProfileDir, stagingDir, extraTools)
	if err != nil {
		return fmt.Errorf("prepare derived profile: %w", err)
	}

	// Stop live RPC client to release <sess.dir>/.lock before forking and swapping.
	sess.rpc.Stop()

	if _, err := store.Fork(sess.dir, stagingDir, "", finalProfDir, true); err != nil {
		// Restart previous RPC backend on failure so the session remains alive.
		if oldRPC, rerr := s.startSessionRPC(sess.id, oldProfileDir, sess.dir); rerr == nil {
			sess.rpc = oldRPC
		}
		return fmt.Errorf("fork session to updated profile: %w", err)
	}

	backupDir := sess.dir + ".backup." + store.NewID()
	if err := os.Rename(sess.dir, backupDir); err != nil {
		if oldRPC, rerr := s.startSessionRPC(sess.id, oldProfileDir, sess.dir); rerr == nil {
			sess.rpc = oldRPC
		}
		return fmt.Errorf("backup session dir: %w", err)
	}
	if err := os.Rename(stagingDir, sess.dir); err != nil {
		_ = os.Rename(backupDir, sess.dir)
		if oldRPC, rerr := s.startSessionRPC(sess.id, oldProfileDir, sess.dir); rerr == nil {
			sess.rpc = oldRPC
		}
		return fmt.Errorf("swap session dir: %w", err)
	}
	cleanupStaging = false

	// If prepareSessionProfile wrote stagingDir/.profile, it moved into sess.dir/.profile.
	activeProfDir := finalProfDir
	if strings.HasPrefix(finalProfDir, stagingDir) {
		activeProfDir = filepath.Join(sess.dir, strings.TrimPrefix(finalProfDir, stagingDir))
	}

	newRPC, err := s.startSessionRPC(sess.id, activeProfDir, sess.dir)
	if err != nil {
		_ = os.RemoveAll(sess.dir)
		_ = os.Rename(backupDir, sess.dir)
		if oldRPC, rerr := s.startSessionRPC(sess.id, oldProfileDir, sess.dir); rerr == nil {
			sess.rpc = oldRPC
		}
		return fmt.Errorf("restart session rpc: %w", err)
	}
	_ = os.RemoveAll(backupDir)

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
	s.sessMu.Lock()
	sess, ok := s.sessions[p.SessionID]
	s.sessMu.Unlock()
	if !ok {
		s.sendError(id, -32602, fmt.Sprintf("unknown sessionId %q", p.SessionID))
		return
	}
	mode := strings.ToLower(strings.TrimSpace(p.ModeID))
	if mode != modeAsk && mode != modeAuto {
		s.sendError(id, -32602, fmt.Sprintf("unsupported modeId %q (supported: ask, auto)", p.ModeID))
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

	s.sessMu.Lock()
	sess, ok := s.sessions[p.SessionID]
	s.sessMu.Unlock()
	if !ok {
		s.sendError(id, -32602, fmt.Sprintf("unknown sessionId %q", p.SessionID))
		return
	}

	switch p.ConfigID {
	case "mode":
		mode := strings.ToLower(val)
		if mode != modeAsk && mode != modeAuto {
			s.sendError(id, -32602, fmt.Sprintf("unsupported mode value %q (supported: ask, auto)", val))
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
		res, norm, err := compiler.DeriveThinkingProfile(baseProf, val, cacheRoot)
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
		res, err := compiler.DeriveModelProfile(baseProf, val, cacheRoot, "")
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

func (s *acpServer) handleSessionClose(id, params json.RawMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.SessionID == "" {
		s.sendError(id, -32602, "session/close requires sessionId")
		return
	}
	s.sessMu.Lock()
	sess, ok := s.sessions[p.SessionID]
	delete(s.sessions, p.SessionID)
	s.sessMu.Unlock()
	if ok {
		sess.abort()
		sess.promptMu.Lock()
		sess.promptMu.Unlock()
		sess.reg.Close()
		sess.rpc.Stop()
	}
	s.sendResult(id, map[string]any{})
}
