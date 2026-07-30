package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"relay/internal/acp"
	"relay/internal/llm"
	"relay/internal/profile"
	"relay/internal/runtime"
	"relay/internal/session"
)

// runACP 以 ACP v1 协议在 stdio 上服务（interface-0001 §1：一进程一会话）。
// 会话绑定在启动期完成（--session/--resume/--continue/--fork）或由
// session/new 创建；未绑定时进程等待 client 的 session/new。
func runACP(agentName, boundSessionPath, forkSource string, scopeSearchPath profile.ScopeSearchPath, effectiveRoot, sessionsRoot string) int {
	provider := &acpProvider{
		agentName:       agentName,
		boundPath:       boundSessionPath,
		forkSource:      forkSource,
		scopeSearchPath: scopeSearchPath,
		effectiveRoot:   effectiveRoot,
		sessionsRoot:    sessionsRoot,
	}
	server := acp.NewServer(os.Stdout, provider, version)
	provider.attachConn(server.Conn())
	if err := server.Serve(context.Background(), os.Stdin); err != nil {
		reportError(fmt.Errorf("acp serve: %w", err))
		return 1
	}
	provider.closeEngine()
	return 0
}

// acpProvider 实现 acp.Provider：把 ACP 会话生命周期桥接到 KernelEngine。
type acpProvider struct {
	agentName       string
	boundPath       string // 启动期绑定的会话目录（空 = 未绑定）
	forkSource      string // --fork 源会话目录（绑定时先 fork 再绑定新目录）
	scopeSearchPath profile.ScopeSearchPath
	effectiveRoot   string
	sessionsRoot    string

	mu     sync.Mutex
	engine *session.KernelEngine
	conn   *acp.Conn
	driver *acpTurnDriver
}

// attachConn 在 server 创建后注入写侧（turn driver 经同一 conn 发通知，
// 与响应共用写锁串行化）。须在 Serve 前调用。
func (p *acpProvider) attachConn(conn *acp.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conn = conn
}

func (p *acpProvider) closeEngine() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.driver != nil {
		p.driver.stop()
		p.driver = nil
	}
	if p.engine != nil {
		p.engine.Close()
		p.engine = nil
	}
}

// Bound 返回启动期绑定会话；目录损坏时 err 携带底层错误（AC-0003-F-1）。
func (p *acpProvider) Bound() (*acp.SessionState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.boundPath == "" {
		return nil, nil
	}
	state, err := p.openLocked(p.boundPath)
	if err != nil {
		// 目录损坏（manifest 解析失败 / 布局版本不支持）：session/load
		// 回 -32603，id 仍取目录名以便 client 寻址。
		return &acp.SessionState{ID: filepath.Base(p.boundPath)}, err
	}
	if p.forkSource != "" {
		// --fork：绑定前先从源会话 fork（等价于 CLI 既有 --fork 行为）。
		result, err := p.engine.ForkSession("")
		p.engine.Close()
		p.engine = nil
		if p.driver != nil {
			p.driver.stop()
			p.driver = nil
		}
		if err != nil {
			return &acp.SessionState{ID: filepath.Base(p.boundPath)}, fmt.Errorf("fork session: %w", err)
		}
		p.boundPath = result.NewSessionDir
		p.forkSource = ""
		state, err = p.openLocked(p.boundPath)
		if err != nil {
			return &acp.SessionState{ID: filepath.Base(p.boundPath)}, err
		}
	}
	return state, nil
}

// Create 实现 session/new 创建路径：物化 profile、建会话目录、初始化内核。
func (p *acpProvider) Create(cwd string, _ json.RawMessage) (*acp.SessionState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.engine != nil {
		return nil, fmt.Errorf("session already created")
	}
	if p.agentName == "" {
		return nil, fmt.Errorf("agent profile required to create a session (start relay with --agent)")
	}
	profilePath, err := profile.MaterializeEffectiveProfileFromScope(p.agentName, p.scopeSearchPath, p.effectiveRoot)
	if err != nil {
		return nil, fmt.Errorf("load agent profile: %w", err)
	}
	// 会话工作目录 = ACP cwd 参数：在引擎创建前切换进程 cwd，
	// manifest 与工具执行工作目录随之对齐（interface-0001 §4.1）。
	if err := os.Chdir(cwd); err != nil {
		return nil, fmt.Errorf("chdir to session cwd: %w", err)
	}
	sessionID := runtime.NewUUID()
	sessionPath := filepath.Join(p.sessionsRoot, sessionID)
	p.boundPath = sessionPath
	return p.openLocked(sessionPath, profilePath)
}

// openLocked 在给定目录上创建并初始化 KernelEngine（幂等：已打开则复用）。
func (p *acpProvider) openLocked(sessionPath string, profilePath ...string) (*acp.SessionState, error) {
	if p.engine != nil {
		return p.stateLocked(), nil
	}
	profile := ""
	if len(profilePath) > 0 {
		profile = profilePath[0]
	}
	engine, err := session.NewKernelEngine(profile, sessionPath)
	if err != nil {
		return nil, err
	}
	if err := engine.Init(); err != nil {
		engine.Close()
		return nil, err
	}
	p.engine = engine
	if p.conn != nil {
		p.driver = newACPTurnDriver(engine, p.conn)
		p.driver.SetPermissionHook()
	}
	return p.stateLocked(), nil
}

// stateLocked 把当前引擎投影为 acp.SessionState。
func (p *acpProvider) stateLocked() *acp.SessionState {
	engine := p.engine
	state := &acp.SessionState{
		ID:         engine.EventLog.SessionID(),
		CWD:        engine.EventLog.CWD(),
		ActivePath: engine.EventLog.ActivePath,
		ConfigOptions: func() []any {
			return configOptions(engine, false)
		},
		InitialConfigOptions: func() []any {
			return configOptions(engine, true)
		},
	}
	if p.driver != nil {
		state.Turn = p.driver
	}
	return state
}

// configOptions 构建 interface-0001 §8.1 的两个 select option（model /
// thought_level）。initial=true 时取 profile 基础配置（重放追踪起点），
// 否则折叠活跃路径上的 model_change / model_options_change（RuntimeState）。
func configOptions(engine *session.KernelEngine, initial bool) []any {
	cfg := engine.Model.ModelConfig()
	if !initial {
		cfg = engine.EventLog.RuntimeState(cfg)
	}

	var modelChoices []any
	var thoughtChoices []any
	if registry, _, err := llm.LoadRegistry(""); err == nil {
		aliases := make([]string, 0, len(registry.Models))
		for alias := range registry.Models {
			aliases = append(aliases, alias)
		}
		sort.Strings(aliases)
		for _, alias := range aliases {
			modelChoices = append(modelChoices, map[string]any{"value": alias, "name": alias})
		}
		if target, err := registry.Resolve(cfg.Model); err == nil {
			for _, level := range target.Capabilities.SupportedReasoningLevels {
				thoughtChoices = append(thoughtChoices, map[string]any{"value": level, "name": level})
			}
		}
	}

	return []any{
		map[string]any{
			"id": "model", "name": "Model", "category": "model", "type": "select",
			"currentValue": cfg.Model,
			"options":      orEmpty(modelChoices),
		},
		map[string]any{
			"id": "thought_level", "name": "Thought Level", "category": "thought_level", "type": "select",
			"currentValue": cfg.Options.Reasoning.Effort,
			"options":      orEmpty(thoughtChoices),
		},
	}
}

func orEmpty(v []any) []any {
	if v == nil {
		return []any{}
	}
	return v
}

// resolveACPBoundPath 解析 ACP 模式的启动期绑定会话目录：
// RELAY_SESSION_ID / --session / --resume / --continue（--fork 单独返回源目录）。
func resolveACPBoundPath(sessionsRoot, sessionAlias, forkSession string, resumeLatest bool) (boundPath, forkSource string, err error) {
	resumeSessionID := os.Getenv("RELAY_SESSION_ID")
	if resumeSessionID == "" {
		resumeSessionID = sessionAlias
	}
	if forkSession != "" {
		resolved, err := resolveSessionID(sessionsRoot, forkSession)
		if err != nil {
			return "", "", err
		}
		source := filepath.Join(sessionsRoot, resolved)
		if !sessionExists(source) {
			return "", "", fmt.Errorf("session %s does not exist", forkSession)
		}
		return source, source, nil
	}
	if resumeSessionID == "" && resumeLatest {
		resumeSessionID, err = latestSessionID(sessionsRoot)
		if err != nil {
			return "", "", err
		}
	}
	resumeSessionID = strings.TrimSpace(resumeSessionID)
	if resumeSessionID == "" {
		return "", "", nil
	}
	resolved, err := resolveSessionID(sessionsRoot, resumeSessionID)
	if err != nil {
		return "", "", err
	}
	candidate := filepath.Join(sessionsRoot, resolved)
	if !sessionExists(candidate) {
		return "", "", fmt.Errorf("session %s does not exist", resumeSessionID)
	}
	return candidate, "", nil
}
