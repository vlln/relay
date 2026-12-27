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
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"relay/ext/compiler"
	"relay/ext/hooks"
	"relay/ext/rpcclient"
	"relay/ext/runtime"
	"relay/ext/session"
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

// DefaultIdleTTL is the inactivity timeout after which an idle ACP session is
// hibernated (releasing its RPC connection and tool/MCP subprocesses) until the
// next client request transparently wakes it up.
const DefaultIdleTTL = 5 * time.Minute

type hibernatedSession struct {
	dir         string
	cwd         string
	mcpServers  []acpMCPServer
	mode        string
	profileDir  string
	modelID     string
	thinking    string
	allowAlways map[string]bool
	keptReg     *runtime.Registry
	extraTools  []profile.ToolDeclaration
}

type acpServer struct {
	ctx           context.Context
	relayBin      string
	daemonSocket  string
	mcpBin        string
	mcpPrefixArgs []string
	noMCP         bool
	profileDir    string
	modelSpec     string
	thinking      string
	toolSets      []string
	sessionsDir   string
	toolsCfg      string
	autoApprove   bool
	toolTimeout   time.Duration
	cancelGrace   time.Duration
	idleTTL       time.Duration
	clientFSRead  bool
	clientFSWrite bool

	outMu      sync.Mutex
	pendMu     sync.Mutex
	pending    map[string]chan jsonRPCMsg
	nextID     atomic.Int64
	wakeMu     sync.Mutex
	sessMu     sync.Mutex
	sessions   map[string]*acpSession
	hibernated map[string]hibernatedSession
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
	cfgMu        sync.Mutex
	mode         string
	profileDir   string
	modelID      string
	thinking     string
	contextSize  int64
	extraTools    []profile.ToolDeclaration
	mcpServers    []acpMCPServer
	idleTimer     *time.Timer
	activePrompts int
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
		{"name": "compact", "description": "Compact earlier conversation history into a structured summary"},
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
	if sess.isAutoApprove() || call.Name == "read_file" || call.Name == "read" {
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
			"sessionCapabilities": map[string]any{
				"close":  map[string]any{},
				"resume": map[string]any{},
				"list":   map[string]any{},
				"delete": map[string]any{},
			},
			"promptCapabilities": map[string]any{
				"embeddedContext": true,
				"image":           true,
				"audio":           false,
			},
		},
	})
}

func defaultRelayBin() string {
	if exe, err := os.Executable(); err == nil && exe != "" {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
			exe = resolved
		}
		base := strings.TrimSuffix(filepath.Base(exe), ".exe")
		// A standalone relay-acp binary is not the chat/rpc CLI; only use self as
		// the relay CLI when the executable is a full relay multicall binary.
		if base != "relay-acp" && !strings.HasPrefix(base, "relay-tool-") {
			return exe
		}
	}
	return "relay"
}

func defaultMCPCommand(flagVal string) (string, []string) {
	return runtime.ResolveMCPBridge(flagVal)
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
	mcpBin := fs.String("mcp-bin", "", "optional path to external relay-mcp binary (defaults to bundled relay-mcp or $RELAY_MCP)")
	noMCP := fs.Bool("no-mcp", false, "disable automatic MCP server loading from config.json / .mcp.json")
	profileDir := fs.String("profile", "", "optional frozen EffectiveProfile directory (auto-compiled per session cwd if omitted)")
	modelSpec := fs.String("model", "", "optional model or <protocol>/<model> override for zero-config mode")
	thinking := fs.String("thinking", "", "optional reasoning/thinking level for zero-config mode (off, low, medium, high)")
	var toolSets multiFlag
	fs.Var(&toolSets, "tool-sets", "built-in tool sets for zero-config mode: fs, shell, pty, subagent, web, pi (repeatable or comma-separated)")
	sessionsDir := fs.String("sessions-dir", defaultACPSessionsDir(), "directory to store Relay session traces")
	toolsCfg := fs.String("tools", "", "optional external resident-jsonl tools JSON config")
	approve := fs.String("approve", "", "tool approval policy: ask, auto (matches relay chat --approve)")
	autoApprove := fs.Bool("auto-approve", false, "shorthand for --approve auto (skip ACP session/request_permission prompts)")
	daemonSock := fs.String("daemon", os.Getenv("RELAY_DAEMON"), "optional relay serve Unix socket path (defaults to $RELAY_DAEMON)")
	toolTimeout := fs.Duration("tool-timeout", 60*time.Second, "default timeout for built-in and session MCP tools")
	cancelGrace := fs.Duration("cancel-grace", 300*time.Millisecond, "soft cancel grace period for session MCP tools")
	idleTTL := fs.Duration("idle-ttl", DefaultIdleTTL, "idle timeout before hibernating inactive ACP sessions (0 disables)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := compiler.ValidateToolSets(toolSets); err != nil {
		return err
	}
	if _, _, err := compiler.ParseThinking(*thinking); err != nil {
		return err
	}
	resolvedAutoApprove := *autoApprove
	if strings.TrimSpace(*approve) != "" {
		mode, err := session.NormalizeMode(*approve)
		if err != nil {
			return fmt.Errorf("--approve: %w", err)
		}
		resolvedAutoApprove = (mode == session.ModeAuto)
	}
	if *profileDir != "" && (*modelSpec != "" || *thinking != "" || len(toolSets) > 0) {
		fmt.Fprintf(os.Stderr, "relay-acp: warning: --profile is set; ignoring zero-config flags (--model/--thinking/--tool-sets)\n")
	}

	srvCtx, srvCancel := context.WithCancel(context.Background())
	resolvedMCPBin, mcpPrefixArgs := defaultMCPCommand(*mcpBin)
	srv := &acpServer{
		ctx: srvCtx, relayBin: *relayBin, daemonSocket: *daemonSock, mcpBin: resolvedMCPBin, mcpPrefixArgs: mcpPrefixArgs, noMCP: *noMCP, profileDir: *profileDir, modelSpec: *modelSpec, thinking: *thinking,
		toolSets: toolSets, sessionsDir: *sessionsDir,
		toolsCfg: *toolsCfg, autoApprove: resolvedAutoApprove, toolTimeout: *toolTimeout, cancelGrace: *cancelGrace, idleTTL: *idleTTL,
		pending: make(map[string]chan jsonRPCMsg), sessions: make(map[string]*acpSession), hibernated: make(map[string]hibernatedSession),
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
		case "session/resume":
			srv.handleSessionResume(msg.ID, msg.Params)
		case "session/list":
			srv.handleSessionList(msg.ID, msg.Params)
		case "session/delete":
			srv.handleSessionDelete(msg.ID, msg.Params)
		case "session/prompt":
			wg.Add(1)
			go func(id, params json.RawMessage) {
				defer wg.Done()
				srv.handleSessionPrompt(id, params)
			}(msg.ID, msg.Params)
		case "session/cancel":
			srv.handleSessionCancel(msg.Params)
		case "session/set_mode":
			srv.handleSessionSetMode(msg.ID, msg.Params)
		case "session/set_config_option":
			srv.handleSessionSetConfigOption(msg.ID, msg.Params)
		case "session/close":
			srv.handleSessionClose(msg.ID, msg.Params)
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
