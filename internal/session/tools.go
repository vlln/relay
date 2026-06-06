package session

import (
	"context"
	"encoding/json"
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

// SessionToolResult is the result of executing a tool.
type SessionToolResult struct {
	Raw     string
	IsError bool
}

// ToolPackageDefinition describes a discovered tool package.
type ToolPackageDefinition struct {
	Name    string
	BaseDir string
	Process contracts.ProcessSpec
	Tools   []contracts.ToolDefinition
}

// readComponentToolRuntimeDefinitions loads tool runtimes declared by one component.
func readComponentToolRuntimeDefinitions(componentDir string) ([]*ToolPackageDefinition, error) {
	toolsFile := filepath.Join(componentDir, "tools.json")
	data, err := os.ReadFile(toolsFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("component %s tools.json must be a JSON object", filepath.Base(componentDir))
	}

	runtimesRaw, ok := payload["toolRuntimes"].(map[string]any)
	if !ok || len(runtimesRaw) == 0 {
		return nil, fmt.Errorf("component %s tools.json must provide non-empty toolRuntimes object", filepath.Base(componentDir))
	}

	names := make([]string, 0, len(runtimesRaw))
	for name := range runtimesRaw {
		names = append(names, name)
	}
	sort.Strings(names)

	var defs []*ToolPackageDefinition
	for _, name := range names {
		def, err := readToolRuntimeDefinition(filepath.Join(componentDir, "tools.json"), name, runtimesRaw[name])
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
		case "tools":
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
			case "description", "parameters", "input_schema", "approval":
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
			def.InputSchema = toolMap["input_schema"].(map[string]any)
		}
		if desc, ok := toolMap["description"].(string); ok {
			def.Description = desc
		}
		if approval, ok := toolMap["approval"].(string); ok {
			if approval != "never" && approval != "always" {
				return nil, fmt.Errorf("tool runtime %s tool %s approval must be never or always", name, toolName)
			}
			def.Approval = approval
		}
		tools = append(tools, def)
	}

	return &ToolPackageDefinition{
		Name:    name,
		BaseDir: filepath.Dir(configPath),
		Process: spec,
		Tools:   tools,
	}, nil
}

// ResidentToolRuntime manages a long-lived tool runtime process.
type ResidentToolRuntime struct {
	Definition   *ToolPackageDefinition
	streamStore  *storage.AppendOnlyRecordStore
	historyStore *storage.AppendOnlyRecordStore
	supervisor   *ipc.ResidentProcessSupervisor
	channel      *ipc.JsonlChannel
}

// NewResidentToolRuntime creates and starts a resident tool runtime.
func NewResidentToolRuntime(definition *ToolPackageDefinition, workspace *Workspace) (*ResidentToolRuntime, error) {
	streamStore, err := storage.NewAppendOnlyRecordStore(workspace.ToolKernelStreamFile(definition.Name))
	if err != nil {
		return nil, err
	}
	historyStore, err := storage.NewAppendOnlyRecordStore(workspace.ToolKernelHistoryFile(definition.Name))
	if err != nil {
		return nil, err
	}

	relayEnv := []string{
		"RELAY_PROFILE_DIR=" + workspace.ProfileDir,
		"RELAY_SESSION_DIR=" + workspace.SessionDir,
		"RELAY_TOOL_RUNTIME_NAME=" + definition.Name,
		"RELAY_TOOL_RUNTIME_DIR=" + workspace.ToolRuntimeDir(definition.Name),
	}

	supervisor := ipc.NewResidentProcessSupervisor(
		definition.Process.Argv(definition.BaseDir),
		definition.Process.Environ(relayEnv),
		definition.Process.WorkingDir(definition.BaseDir),
		workspace.ToolRuntimeArtifactDir(definition.Name),
		"RELAY_TOOL_RUNTIME_FD",
	)

	channel, err := supervisor.Start()
	if err != nil {
		return nil, fmt.Errorf("start tool runtime %s: %w", definition.Name, err)
	}

	// Verify the process survived startup (Python imports can take several seconds)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !supervisor.IsAlive() {
			stderr := supervisor.StderrString()
			if stderr != "" {
				return nil, fmt.Errorf("tool runtime %s crashed at startup: %s", definition.Name, stderr)
			}
			return nil, fmt.Errorf("tool runtime %s crashed at startup (no stderr output)", definition.Name)
		}
		time.Sleep(100 * time.Millisecond)
	}

	return &ResidentToolRuntime{
		Definition:   definition,
		streamStore:  streamStore,
		historyStore: historyStore,
		supervisor:   supervisor,
		channel:      channel,
	}, nil
}

// Stop terminates the tool runtime.
func (r *ResidentToolRuntime) Stop() error {
	return r.supervisor.Stop()
}

// Call invokes a tool by name with the given arguments and returns the result.
func (r *ResidentToolRuntime) Call(ctx context.Context, name string, arguments map[string]any) SessionToolResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SessionToolResult{Raw: err.Error(), IsError: true}
	}
	if r.channel == nil {
		return SessionToolResult{Raw: fmt.Sprintf("tool runtime %s is not running", r.Definition.Name), IsError: true}
	}

	if !r.supervisor.IsAlive() {
		stderr := r.supervisor.StderrString()
		if stderr != "" {
			return SessionToolResult{Raw: fmt.Sprintf("tool runtime %s crashed: %s", r.Definition.Name, stderr), IsError: true}
		}
		return SessionToolResult{Raw: fmt.Sprintf("tool runtime %s crashed (no stderr output)", r.Definition.Name), IsError: true}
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
		return SessionToolResult{Raw: fmt.Sprintf("tool runtime %s: send failed: %v", r.Definition.Name, err), IsError: true}
	}

	var chunks []string
	started := false

	for {
		if foregroundPID > 0 {
			runtime.ForegroundTracker.Set(foregroundPID)
		}
		response, err := receiveWithContext(ctx, r.channel, defaultToolCallTimeout)
		if foregroundPID > 0 {
			runtime.ForegroundTracker.Clear()
		}

		if err != nil {
			if ctx.Err() != nil {
				return SessionToolResult{
					Raw:     ctx.Err().Error(),
					IsError: true,
				}
			}
			return SessionToolResult{
				Raw:     fmt.Sprintf("tool runtime %s: receive failed: %v", r.Definition.Name, err),
				IsError: true,
			}
		}

		r.streamStore.Append(response)

		eventType, _ := response["type"].(string)
		content, _ := response["content"].(string)

		switch eventType {
		case "start":
			if started {
				return SessionToolResult{
					Raw:     fmt.Sprintf("tool runtime %s emitted duplicate start", r.Definition.Name),
					IsError: true,
				}
			}
			started = true
		case "delta":
			if !started {
				return SessionToolResult{
					Raw:     fmt.Sprintf("tool runtime %s emitted delta before start", r.Definition.Name),
					IsError: true,
				}
			}
			chunks = append(chunks, content)
		case "done":
			if !started {
				return SessionToolResult{
					Raw:     fmt.Sprintf("tool runtime %s ended without start", r.Definition.Name),
					IsError: true,
				}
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
				return SessionToolResult{
					Raw:     fmt.Sprintf("tool runtime %s errored without start", r.Definition.Name),
					IsError: true,
				}
			}
			r.historyStore.Append(map[string]any{
				"type":    "error",
				"name":    name,
				"content": content,
			})
			return SessionToolResult{Raw: content, IsError: true}
		default:
			return SessionToolResult{
				Raw:     fmt.Sprintf("tool runtime %s: unknown event type: %s", r.Definition.Name, eventType),
				IsError: true,
			}
		}
	}
}

// SessionToolRegistry discovers and manages all tool runtimes for a session.
type SessionToolRegistry struct {
	workspace     *Workspace
	runtimes      []*ResidentToolRuntime
	toolToRuntime map[string]*ResidentToolRuntime
	toolPolicies  map[string]string
	Definitions   []contracts.ToolDefinition
	executeFunc   func(context.Context, string, map[string]any) SessionToolResult
}

// NewSessionToolRegistry creates the registry and starts all tool runtimes.
func NewSessionToolRegistry(workspace *Workspace) (*SessionToolRegistry, error) {
	reg := &SessionToolRegistry{
		workspace:     workspace,
		toolToRuntime: make(map[string]*ResidentToolRuntime),
		toolPolicies:  make(map[string]string),
	}

	componentDirs, err := workspace.ComponentDirs()
	if err != nil {
		return nil, err
	}

	var packageDefs []*ToolPackageDefinition
	toolToPackage := make(map[string]*ToolPackageDefinition)

	for _, dir := range componentDirs {
		defs, err := readComponentToolRuntimeDefinitions(dir)
		if err != nil {
			return nil, err
		}
		for _, def := range defs {
			if _, exists := toolToPackage[def.Name]; exists {
				return nil, fmt.Errorf("duplicate tool runtime definition: %s", def.Name)
			}
			packageDefs = append(packageDefs, def)
			for _, tool := range def.Tools {
				if _, exists := toolToPackage[tool.Name]; exists {
					return nil, fmt.Errorf("duplicate tool definition: %s", tool.Name)
				}
				toolToPackage[tool.Name] = def
			}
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
			reg.toolPolicies[tool.Name] = tool.Approval
			reg.Definitions = append(reg.Definitions, tool)
		}
	}

	return reg, nil
}

// Close terminates all tool runtimes in reverse order.
func (reg *SessionToolRegistry) Close() {
	for i := len(reg.runtimes) - 1; i >= 0; i-- {
		reg.runtimes[i].Stop()
	}
	reg.runtimes = nil
	reg.toolToRuntime = make(map[string]*ResidentToolRuntime)
	reg.toolPolicies = make(map[string]string)
	reg.Definitions = nil
}

func (reg *SessionToolRegistry) RequiresApproval(name string) bool {
	if reg == nil {
		return false
	}
	return reg.toolPolicies[name] == "always"
}

// Execute dispatches a tool call to the appropriate runtime.
func (reg *SessionToolRegistry) Execute(ctx context.Context, name string, arguments map[string]any) SessionToolResult {
	if reg.executeFunc != nil {
		return reg.executeFunc(ctx, name, arguments)
	}
	runtime, ok := reg.toolToRuntime[name]
	if !ok {
		return SessionToolResult{Raw: fmt.Sprintf("unsupported tool: %s", name), IsError: true}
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
