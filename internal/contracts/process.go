package contracts

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ProcessSpec is the shared subprocess launch shape used by providers, tools,
// hooks, and MCP servers. It intentionally matches Claude Code's MCP stdio form.
type ProcessSpec struct {
	Type    string            `json:"type,omitempty"`
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	CWD     string            `json:"cwd,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// ParseProcessSpec decodes and validates a process spec object.
func ParseProcessSpec(value any, label string) (ProcessSpec, error) {
	obj, ok := value.(map[string]any)
	if !ok {
		return ProcessSpec{}, fmt.Errorf("%s must be an object", label)
	}
	return ParseProcessSpecObject(obj, label)
}

// ParseProcessSpecObject validates a process spec map.
func ParseProcessSpecObject(obj map[string]any, label string) (ProcessSpec, error) {
	var spec ProcessSpec

	for key := range obj {
		switch key {
		case "type", "command", "args", "cwd", "env":
		default:
			return ProcessSpec{}, fmt.Errorf("%s contains unsupported process field %q", label, key)
		}
	}

	if v, ok := obj["type"]; ok {
		s, ok := v.(string)
		if !ok {
			return ProcessSpec{}, fmt.Errorf("%s type must be a string", label)
		}
		spec.Type = strings.TrimSpace(s)
	}
	if spec.Type == "" {
		spec.Type = "stdio"
	}

	command, ok := obj["command"].(string)
	if !ok || strings.TrimSpace(command) == "" {
		return ProcessSpec{}, fmt.Errorf("%s command must be a non-empty string", label)
	}
	spec.Command = strings.TrimSpace(command)

	if v, ok := obj["args"]; ok {
		raw, ok := v.([]any)
		if !ok {
			return ProcessSpec{}, fmt.Errorf("%s args must be an array of strings", label)
		}
		for _, item := range raw {
			s, ok := item.(string)
			if !ok {
				return ProcessSpec{}, fmt.Errorf("%s args must be an array of strings", label)
			}
			spec.Args = append(spec.Args, s)
		}
	}

	if v, ok := obj["cwd"]; ok {
		s, ok := v.(string)
		if !ok {
			return ProcessSpec{}, fmt.Errorf("%s cwd must be a string", label)
		}
		spec.CWD = strings.TrimSpace(s)
	}

	if v, ok := obj["env"]; ok {
		raw, ok := v.(map[string]any)
		if !ok {
			return ProcessSpec{}, fmt.Errorf("%s env must be an object of string values", label)
		}
		spec.Env = make(map[string]string)
		for key, value := range raw {
			s, ok := value.(string)
			if !ok {
				return ProcessSpec{}, fmt.Errorf("%s env.%s must be a string", label, key)
			}
			spec.Env[key] = s
		}
	}

	return spec, nil
}

// ParseProcessSpecJSON decodes a JSON document containing a process spec plus
// optional caller-owned fields.
func ParseProcessSpecJSON(data []byte, label string, allowedExtra map[string]bool) (ProcessSpec, map[string]any, error) {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return ProcessSpec{}, nil, fmt.Errorf("%s must be a JSON object", label)
	}
	if obj == nil {
		return ProcessSpec{}, nil, fmt.Errorf("%s must be a JSON object", label)
	}

	processFields := map[string]bool{"type": true, "command": true, "args": true, "cwd": true, "env": true}
	processObj := make(map[string]any)
	extra := make(map[string]any)
	for key, value := range obj {
		if processFields[key] {
			processObj[key] = value
			continue
		}
		if allowedExtra != nil && allowedExtra[key] {
			extra[key] = value
			continue
		}
		return ProcessSpec{}, nil, fmt.Errorf("%s contains unsupported field %q", label, key)
	}

	spec, err := ParseProcessSpecObject(processObj, label)
	if err != nil {
		return ProcessSpec{}, nil, err
	}
	return spec, extra, nil
}

// Argv returns the executable argv, resolving explicit relative script paths
// against baseDir while leaving PATH commands like "npx" untouched.
func (p ProcessSpec) Argv(baseDir string) []string {
	command := p.Command
	if baseDir != "" && isExplicitRelativePath(command) {
		command = filepath.Join(baseDir, command)
	}
	argv := []string{command}
	argv = append(argv, p.Args...)
	return argv
}

// WorkingDir returns the resolved working directory for the process.
func (p ProcessSpec) WorkingDir(baseDir string) string {
	if p.CWD == "" {
		return ""
	}
	if filepath.IsAbs(p.CWD) || baseDir == "" {
		return p.CWD
	}
	return filepath.Join(baseDir, p.CWD)
}

// Environ returns os.Environ plus spec env and extra environment values.
func (p ProcessSpec) Environ(extra []string) []string {
	env := os.Environ()
	env = append(env, p.EnvPairs(extra)...)
	return env
}

// EnvPairs returns only the spec env and extra environment values.
func (p ProcessSpec) EnvPairs(extra []string) []string {
	var env []string
	keys := make([]string, 0, len(p.Env))
	for key := range p.Env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		env = append(env, key+"="+p.Env[key])
	}
	env = append(env, extra...)
	return env
}

func isExplicitRelativePath(command string) bool {
	return strings.HasPrefix(command, "./") || strings.HasPrefix(command, "../")
}
