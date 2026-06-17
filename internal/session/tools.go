package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"relay-go/internal/contracts"
	"relay-go/internal/ipc"
	"relay-go/internal/runtime"
	"relay-go/internal/storage"
)

const defaultToolCallTimeout = 60 * time.Second
const defaultToolStartupSurvivalCheck = 5 * time.Second

// SessionToolResult is the result of executing a tool.
type SessionToolResult struct {
	Raw     string
	IsError bool
}

// ToolPackageDefinition describes a discovered tool package.
type ToolPackageDefinition struct {
	Name      string
	Component string
	BaseDir   string
	Process   contracts.ProcessSpec
	Tools     []contracts.ToolDefinition
}

func (d *ToolPackageDefinition) ComponentName() string {
	if d == nil || d.Component == "" {
		if d == nil {
			return ""
		}
		return d.Name
	}
	return d.Component
}

// readComponentToolRuntimeDefinitions loads tool runtimes declared by one component.
func readComponentToolRuntimeDefinitions(componentDir string) ([]*ToolPackageDefinition, error) {
	return readToolRuntimeDefinitionsFromFile(filepath.Join(componentDir, "tools.json"), filepath.Base(componentDir))
}

func readProfileToolRuntimeDefinitions(profileDir string) ([]*ToolPackageDefinition, error) {
	return readToolRuntimeDefinitionsFromFile(filepath.Join(profileDir, "tools.json"), "profile")
}

func readToolRuntimeDefinitionsFromFile(toolsFile, label string) ([]*ToolPackageDefinition, error) {
	data, err := os.ReadFile(toolsFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("%s tools.json must be a JSON object", label)
	}

	runtimesRaw, ok := payload["toolRuntimes"].(map[string]any)
	if !ok || len(runtimesRaw) == 0 {
		return nil, fmt.Errorf("%s tools.json must provide non-empty toolRuntimes object", label)
	}

	names := make([]string, 0, len(runtimesRaw))
	for name := range runtimesRaw {
		names = append(names, name)
	}
	sort.Strings(names)

	var defs []*ToolPackageDefinition
	for _, name := range names {
		def, err := readToolRuntimeDefinition(toolsFile, name, runtimesRaw[name])
		if err != nil {
			return nil, err
		}
		defs = append(defs, def)
	}
	return defs, nil
}

func readToolRuntimeDefinition(configPath, name string, raw any) (*ToolPackageDefinition, error) {
	itemMap, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("tool runtime %s must be an object", name)
	}
	processObj := make(map[string]any)
	for key, value := range itemMap {
		switch key {
		case "type", "command", "args", "cwd", "env":
			processObj[key] = value
		case "tools", "component":
		default:
			return nil, fmt.Errorf("tool runtime %s contains unsupported field %q", name, key)
		}
	}
	spec, err := contracts.ParseProcessSpecObject(processObj, "tool runtime "+name)
	if err != nil {
		return nil, err
	}
	if spec.Type != "resident-jsonl" {
		return nil, fmt.Errorf("tool runtime %s type must be resident-jsonl", name)
	}
	component, _ := itemMap["component"].(string)

	toolsRaw, ok := itemMap["tools"].(map[string]any)
	if !ok || len(toolsRaw) == 0 {
		return nil, fmt.Errorf("tool runtime %s must provide non-empty tools object", name)
	}
	toolNames := make([]string, 0, len(toolsRaw))
	for toolName := range toolsRaw {
		toolNames = append(toolNames, toolName)
	}
	sort.Strings(toolNames)

	var tools []contracts.ToolDefinition
	for _, toolName := range toolNames {
		toolMap, ok := toolsRaw[toolName].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("tool runtime %s tool %s definition must be an object", name, toolName)
		}
		for key := range toolMap {
			switch key {
			case "description", "parameters", "input_schema":
			default:
				return nil, fmt.Errorf("tool runtime %s tool %s contains unsupported field %q", name, toolName, key)
			}
		}

		_, hasParams := toolMap["parameters"].(map[string]any)
		_, hasInputSchema := toolMap["input_schema"].(map[string]any)

		if hasParams && hasInputSchema {
			return nil, fmt.Errorf("tool runtime %s tool %s: cannot specify both parameters and input_schema", name, toolName)
		}
		if !hasParams && !hasInputSchema {
			return nil, fmt.Errorf("tool runtime %s tool %s: must specify either parameters or input_schema", name, toolName)
		}

		def := contracts.ToolDefinition{Name: toolName}
		if hasParams {
			def.Parameters = toolMap["parameters"].(map[string]any)
		} else {
			def.Parameters = toolMap["input_schema"].(map[string]any)
		}
		if desc, ok := toolMap["description"].(string); ok {
			def.Description = desc
		}
		tools = append(tools, def)
	}

	return &ToolPackageDefinition{
		Name:      name,
		Component: component,
		BaseDir:   filepath.Dir(configPath),
		Process:   spec,
		Tools:     tools,
	}, nil
}

// ResidentToolRuntime manages a long-lived tool runtime process.
type ResidentToolRuntime struct {
	Definition   *ToolPackageDefinition
	streamStore  *storage.AppendOnlyRecordStore
	historyStore *storage.AppendOnlyRecordStore
	supervisor   *ipc.ResidentProcessSupervisor
	channel      *ipc.JsonlChannel
	callTimeout  time.Duration
}

// NewResidentToolRuntime creates and starts a resident tool runtime.
func NewResidentToolRuntime(definition *ToolPackageDefinition, workspace *Workspace) (*ResidentToolRuntime, error) {
	return newResidentToolRuntime(definition, workspace, defaultToolStartupSurvivalCheck)
}

func newResidentToolRuntime(definition *ToolPackageDefinition, workspace *Workspace, startupSurvivalCheck time.Duration) (*ResidentToolRuntime, error) {
	streamStore, err := storage.NewAppendOnlyRecordStore(workspace.ToolKernelStreamFileFor(definition))
	if err != nil {
		return nil, err
	}
	historyStore, err := storage.NewAppendOnlyRecordStore(workspace.ToolKernelHistoryFileFor(definition))
	if err != nil {
		return nil, err
	}

	relayEnv := []string{
		"RELAY_PROFILE_DIR=" + workspace.ProfileDir,
		"RELAY_SESSION_DIR=" + workspace.SessionDir,
		"RELAY_TOOL_RUNTIME_NAME=" + definition.Name,
		"RELAY_TOOL_COMPONENT_NAME=" + definition.ComponentName(),
		"RELAY_TOOL_RUNTIME_DIR=" + workspace.ToolRuntimeDirFor(definition),
	}

	supervisor := ipc.NewResidentProcessSupervisor(
		definition.Process.Argv(definition.BaseDir),
		definition.Process.Environ(relayEnv),
		definition.Process.WorkingDir(definition.BaseDir),
		workspace.ToolRuntimeArtifactDirFor(definition),
		"RELAY_TOOL_RUNTIME_FD",
	)

	channel, err := supervisor.Start()
	if err != nil {
		return nil, fmt.Errorf("start tool runtime %s: %w", definition.Name, err)
	}

	if err := verifyToolRuntimeSurvivedStartup(definition.Name, supervisor, startupSurvivalCheck); err != nil {
		return nil, err
	}

	return &ResidentToolRuntime{
		Definition:   definition,
		streamStore:  streamStore,
		historyStore: historyStore,
		supervisor:   supervisor,
		channel:      channel,
		callTimeout:  defaultToolCallTimeout,
	}, nil
}

func verifyToolRuntimeSurvivedStartup(name string, supervisor *ipc.ResidentProcessSupervisor, duration time.Duration) error {
	deadline := time.Now().Add(duration)
	for time.Now().Before(deadline) {
		if !supervisor.IsAlive() {
			stderr := supervisor.StderrString()
			if stderr != "" {
				return fmt.Errorf("tool runtime %s crashed at startup: %s", name, stderr)
			}
			return fmt.Errorf("tool runtime %s crashed at startup (no stderr output)", name)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}

// Stop terminates the tool runtime.
func (r *ResidentToolRuntime) Stop() error {
	return r.supervisor.Stop()
}

func (r *ResidentToolRuntime) failCall(name, message string, stopRuntime bool) SessionToolResult {
	if r.historyStore != nil {
		r.historyStore.Append(map[string]any{
			"type":    "error",
			"name":    name,
			"content": message,
		})
	}
	if stopRuntime {
		_ = r.Stop()
		r.channel = nil
	}
	return SessionToolResult{Raw: message, IsError: true}
}

// Call invokes a tool by name with the given arguments and returns the result.
func (r *ResidentToolRuntime) Call(ctx context.Context, name string, arguments map[string]any) SessionToolResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return r.failCall(name, err.Error(), false)
	}
	if r.channel == nil {
		return r.failCall(name, fmt.Sprintf("tool runtime %s is not running", r.Definition.Name), false)
	}

	if !r.supervisor.IsAlive() {
		stderr := r.supervisor.StderrString()
		if stderr != "" {
			return r.failCall(name, fmt.Sprintf("tool runtime %s crashed: %s", r.Definition.Name, stderr), true)
		}
		return r.failCall(name, fmt.Sprintf("tool runtime %s crashed (no stderr output)", r.Definition.Name), true)
	}

	frame := map[string]any{
		"type":      "call",
		"name":      name,
		"arguments": arguments,
	}
	r.historyStore.Append(map[string]any{
		"type":  "call",
		"name":  name,
		"input": arguments,
	})

	foregroundPID := r.supervisor.PID()

	// Send the call frame
	if err := r.channel.Send(frame); err != nil {
		return r.failCall(name, fmt.Sprintf("tool runtime %s: send failed: %v", r.Definition.Name, err), true)
	}

	var chunks []string
	started := false

	for {
		if foregroundPID > 0 {
			runtime.ForegroundTracker.Set(foregroundPID)
		}
		response, err := receiveWithContext(ctx, r.channel, r.callTimeout)
		if foregroundPID > 0 {
			runtime.ForegroundTracker.Clear()
		}

		if err != nil {
			if ctx.Err() != nil {
				return r.failCall(name, ctx.Err().Error(), true)
			}
			return r.failCall(name, fmt.Sprintf("tool runtime %s: receive failed: %v", r.Definition.Name, err), true)
		}

		r.streamStore.Append(response)

		eventType, _ := response["type"].(string)
		content, _ := response["content"].(string)

		switch eventType {
		case "start":
			if started {
				return r.failCall(name, fmt.Sprintf("tool runtime %s emitted duplicate start", r.Definition.Name), true)
			}
			started = true
		case "delta":
			if !started {
				return r.failCall(name, fmt.Sprintf("tool runtime %s emitted delta before start", r.Definition.Name), true)
			}
			chunks = append(chunks, content)
		case "done":
			if !started {
				return r.failCall(name, fmt.Sprintf("tool runtime %s ended without start", r.Definition.Name), true)
			}
			result := ""
			for _, c := range chunks {
				result += c
			}
			r.historyStore.Append(map[string]any{
				"type":    "result",
				"name":    name,
				"content": result,
			})
			return SessionToolResult{Raw: result}
		case "error":
			if !started {
				return r.failCall(name, fmt.Sprintf("tool runtime %s errored without start", r.Definition.Name), true)
			}
			r.historyStore.Append(map[string]any{
				"type":    "error",
				"name":    name,
				"content": content,
			})
			return SessionToolResult{Raw: content, IsError: true}
		default:
			return r.failCall(name, fmt.Sprintf("tool runtime %s: unknown event type: %s", r.Definition.Name, eventType), true)
		}
	}
}

// SessionToolRegistry discovers and manages all tool runtimes for a session.
type SessionToolRegistry struct {
	workspace     *Workspace
	runtimes      []*ResidentToolRuntime
	mcpServers    []mcpToolServer
	toolToRuntime map[string]*ResidentToolRuntime
	toolToMCP     map[string]mcpToolServer
	Definitions   []contracts.ToolDefinition
	executeFunc   func(context.Context, string, map[string]any) SessionToolResult
}

// NewSessionToolRegistry creates the registry and starts all tool runtimes.
func NewSessionToolRegistry(workspace *Workspace) (*SessionToolRegistry, error) {
	reg := &SessionToolRegistry{
		workspace:     workspace,
		toolToRuntime: make(map[string]*ResidentToolRuntime),
		toolToMCP:     make(map[string]mcpToolServer),
	}

	var packageDefs []*ToolPackageDefinition
	toolToPackage := make(map[string]*ToolPackageDefinition)

	if _, err := os.Stat(filepath.Join(workspace.ProfileDir, "tools.json")); err == nil {
		defs, err := readProfileToolRuntimeDefinitions(workspace.ProfileDir)
		if err != nil {
			return nil, err
		}
		packageDefs = append(packageDefs, defs...)
	} else {
		componentDirs, err := workspace.ComponentDirs()
		if err != nil {
			return nil, err
		}
		for _, dir := range componentDirs {
			defs, err := readComponentToolRuntimeDefinitions(dir)
			if err != nil {
				return nil, err
			}
			packageDefs = append(packageDefs, defs...)
		}
	}

	for _, def := range packageDefs {
		if _, exists := toolToPackage[def.Name]; exists {
			return nil, fmt.Errorf("duplicate tool runtime definition: %s", def.Name)
		}
		for _, tool := range def.Tools {
			if _, exists := toolToPackage[tool.Name]; exists {
				return nil, fmt.Errorf("duplicate tool definition: %s", tool.Name)
			}
			toolToPackage[tool.Name] = def
		}
	}

	for _, def := range packageDefs {
		runtime, err := NewResidentToolRuntime(def, workspace)
		if err != nil {
			reg.Close()
			return nil, err
		}
		reg.runtimes = append(reg.runtimes, runtime)
		for _, tool := range def.Tools {
			reg.toolToRuntime[tool.Name] = runtime
			reg.Definitions = append(reg.Definitions, tool)
		}
	}

	mcpDefs, err := readProfileMCPServerDefinitions(workspace.ProfileDir)
	if err != nil {
		reg.Close()
		return nil, err
	}
	for _, def := range mcpDefs {
		server, err := newMCPToolServer(def, workspace)
		if err != nil {
			reg.Close()
			return nil, err
		}
		reg.mcpServers = append(reg.mcpServers, server)

		tools, err := server.DiscoverTools(context.Background())
		if err != nil {
			reg.Close()
			return nil, err
		}
		for _, tool := range tools {
			if _, exists := reg.toolToRuntime[tool.Name]; exists {
				reg.Close()
				return nil, fmt.Errorf("duplicate tool definition: %s", tool.Name)
			}
			if _, exists := reg.toolToMCP[tool.Name]; exists {
				reg.Close()
				return nil, fmt.Errorf("duplicate tool definition: %s", tool.Name)
			}
			reg.toolToMCP[tool.Name] = server
			reg.Definitions = append(reg.Definitions, tool)
		}
	}

	return reg, nil
}

// Close terminates all tool runtimes in reverse order.
func (reg *SessionToolRegistry) Close() error {
	var errs []error
	for i := len(reg.mcpServers) - 1; i >= 0; i-- {
		if err := reg.mcpServers[i].Stop(); err != nil {
			errs = append(errs, err)
		}
	}
	for i := len(reg.runtimes) - 1; i >= 0; i-- {
		if err := reg.runtimes[i].Stop(); err != nil {
			errs = append(errs, err)
		}
	}
	reg.mcpServers = nil
	reg.runtimes = nil
	reg.toolToRuntime = make(map[string]*ResidentToolRuntime)
	reg.toolToMCP = make(map[string]mcpToolServer)
	reg.Definitions = nil
	return errors.Join(errs...)
}

// Execute dispatches a tool call to the appropriate runtime.
func (reg *SessionToolRegistry) Execute(ctx context.Context, name string, arguments map[string]any) SessionToolResult {
	if reg.executeFunc != nil {
		return reg.executeFunc(ctx, name, arguments)
	}
	runtime, ok := reg.toolToRuntime[name]
	if !ok {
		server, ok := reg.toolToMCP[name]
		if !ok {
			return SessionToolResult{Raw: fmt.Sprintf("unsupported tool: %s", name), IsError: true}
		}
		return server.Call(ctx, name, arguments)
	}
	return runtime.Call(ctx, name, arguments)
}

// receiveWithContext performs a channel receive with a deadline and cancellation.
func receiveWithContext(ctx context.Context, channel *ipc.JsonlChannel, timeout time.Duration) (map[string]any, error) {
	type result struct {
		msg map[string]any
		err error
	}
	ch := make(chan result, 1)
	go func() {
		msg, err := channel.Receive()
		ch <- result{msg, err}
	}()
	select {
	case res := <-ch:
		return res.msg, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(timeout):
		return nil, fmt.Errorf("tool runtime receive timed out after %v", timeout)
	}
}
