// relay-tool-pty is a zero-dependency external resident-jsonl tool providing Tier-A
// streaming interactive PTY sessions (REPLs, debuggers, SSH, interactive CLIs) for Relay v3.
// It intentionally imports zero internal relay packages and cleans up all PTY process groups
// on stdin EOF (including parent SIGKILL).
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type request struct {
	Type   string         `json:"type,omitempty"`
	CallID string         `json:"call_id"`
	Name   string         `json:"name"`
	Input  map[string]any `json:"input"`
}

type progress struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Chunk  string `json:"chunk"`
}

type response struct {
	CallID  string `json:"call_id"`
	Content string `json:"content"`
	IsError bool   `json:"is_error"`
}

type ptyResult struct {
	PTYID          string `json:"pty_id"`
	Running        bool   `json:"running"`
	EchoOff        bool   `json:"echo_off"`
	ExitCode       *int   `json:"exit_code,omitempty"`
	Matched        *bool  `json:"matched,omitempty"`
	TruncatedBytes int    `json:"truncated_bytes,omitempty"`
	Output         string `json:"output"`
}

type ptySession struct {
	id        string
	pty       *osPTY
	maxBuf    int
	mu        sync.Mutex
	unread    []byte
	dropped   int
	lastUsed  time.Time
	exited    bool
	exitCode  int
	closed    bool
	notify    chan struct{}
	readDone  chan struct{}
	waitDone  chan struct{}
	closeOnce sync.Once
}

func newPTYSession(id string, p *osPTY, maxBuf int) *ptySession {
	s := &ptySession{
		id:       id,
		pty:      p,
		maxBuf:   maxBuf,
		lastUsed: time.Now(),
		notify:   make(chan struct{}, 1),
		readDone: make(chan struct{}),
		waitDone: make(chan struct{}),
	}
	go s.readLoop()
	go s.waitLoop()
	return s
}

func (s *ptySession) signal() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *ptySession) readLoop() {
	defer close(s.readDone)
	defer s.signal()
	buf := make([]byte, 4096)
	for {
		n, err := s.pty.Read(buf)
		if n > 0 {
			s.mu.Lock()
			s.unread = append(s.unread, buf[:n]...)
			if len(s.unread) > s.maxBuf {
				excess := len(s.unread) - s.maxBuf
				s.dropped += excess
				s.unread = append([]byte(nil), s.unread[excess:]...)
			}
			s.mu.Unlock()
			s.signal()
		}
		if err != nil {
			return
		}
	}
}

func (s *ptySession) waitLoop() {
	defer close(s.waitDone)
	defer s.signal()
	code := s.pty.Wait()
	s.mu.Lock()
	s.exited = true
	s.exitCode = code
	s.mu.Unlock()
}

func (s *ptySession) drain() ([]byte, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastUsed = time.Now()
	out := s.unread
	dropped := s.dropped
	s.unread = nil
	s.dropped = 0
	return out, dropped
}

func (s *ptySession) status() (running bool, exitCode int, echoOff bool) {
	s.mu.Lock()
	exited := s.exited
	code := s.exitCode
	s.mu.Unlock()
	if exited {
		return false, code, false
	}
	return true, 0, s.pty.EchoOff()
}

func (s *ptySession) close() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		s.pty.Kill()
		select {
		case <-s.waitDone:
		case <-time.After(150 * time.Millisecond):
			s.pty.ForceKill()
			select {
			case <-s.waitDone:
			case <-time.After(350 * time.Millisecond):
			}
		}
		select {
		case <-s.readDone:
		case <-time.After(150 * time.Millisecond):
		}
	})
}

func (s *ptySession) waitAndDrain(ctx context.Context, idleWait, maxWait time.Duration, expect string, onChunk func(string)) ptyResult {
	var accRaw []byte
	accDropped := 0
	matched := false

	maxTimer := time.NewTimer(maxWait)
	defer maxTimer.Stop()

	// Allow slightly longer initial wait for the very first byte (e.g., slow REPL startup),
	// then settle quickly after idleWait once output starts flowing.
	initialWait := idleWait * 3
	if initialWait < 600*time.Millisecond {
		initialWait = 600 * time.Millisecond
	}
	if initialWait > maxWait {
		initialWait = maxWait
	}
	idleTimer := time.NewTimer(initialWait)
	defer idleTimer.Stop()

	drainOnce := func() bool {
		chunk, dropped := s.drain()
		accDropped += dropped
		if len(chunk) == 0 {
			return false
		}
		accRaw = append(accRaw, chunk...)
		if len(accRaw) > s.maxBuf {
			excess := len(accRaw) - s.maxBuf
			accDropped += excess
			accRaw = append([]byte(nil), accRaw[excess:]...)
		}
		if onChunk != nil {
			if cleaned := cleanANSI(string(chunk)); cleaned != "" {
				onChunk(cleaned)
			}
		}
		if expect != "" && strings.Contains(cleanANSI(string(accRaw)), expect) {
			matched = true
		}
		if !idleTimer.Stop() {
			select {
			case <-idleTimer.C:
			default:
			}
		}
		idleTimer.Reset(idleWait)
		return true
	}

	for {
		drainOnce()
		if matched {
			break
		}
		// If both reader and process exited, drain any final bytes and return immediately.
		select {
		case <-s.readDone:
			select {
			case <-s.waitDone:
				drainOnce()
				goto done
			default:
			}
		default:
		}

		select {
		case <-s.notify:
			continue
		case <-idleTimer.C:
			drainOnce()
			goto done
		case <-maxTimer.C:
			drainOnce()
			goto done
		case <-ctx.Done():
			drainOnce()
			goto done
		}
	}

done:
	running, exitCode, echoOff := s.status()
	res := ptyResult{
		PTYID:          s.id,
		Running:        running,
		EchoOff:        echoOff,
		TruncatedBytes: accDropped,
		Output:         cleanANSI(string(accRaw)),
	}
	if !running {
		code := exitCode
		res.ExitCode = &code
	}
	if expect != "" {
		m := matched
		res.Matched = &m
	}
	return res
}

type ptyManager struct {
	maxSessions int
	maxBuffer   int
	idleTTL     time.Duration
	nextID      atomic.Int64
	mu          sync.Mutex
	sessions    map[string]*ptySession
}

func newPTYManager(maxSessions, maxBuffer int, idleTTL time.Duration) *ptyManager {
	return &ptyManager{
		maxSessions: maxSessions,
		maxBuffer:   maxBuffer,
		idleTTL:     idleTTL,
		sessions:    make(map[string]*ptySession),
	}
}

func (m *ptyManager) reapLocked() {
	now := time.Now()
	for id, s := range m.sessions {
		s.mu.Lock()
		expired := m.idleTTL > 0 && now.Sub(s.lastUsed) > m.idleTTL
		s.mu.Unlock()
		if expired {
			delete(m.sessions, id)
			go s.close()
		}
	}
}

func (m *ptyManager) open(command string, args []string, cwd string, envMap map[string]string, rows, cols int) (*ptySession, error) {
	m.mu.Lock()
	m.reapLocked()
	if len(m.sessions) >= m.maxSessions {
		m.mu.Unlock()
		return nil, fmt.Errorf("max concurrent PTY sessions (%d) reached; close an existing pty_id first", m.maxSessions)
	}
	m.mu.Unlock()

	env := os.Environ()
	hasTerm := false
	for _, kv := range env {
		if strings.HasPrefix(kv, "TERM=") {
			hasTerm = true
			break
		}
	}
	if !hasTerm {
		env = append(env, "TERM=xterm-256color")
	}
	for k, v := range envMap {
		env = append(env, k+"="+v)
	}

	p, err := startOSPTY(command, args, cwd, env, rows, cols)
	if err != nil {
		return nil, err
	}
	id := fmt.Sprintf("pty_%d", m.nextID.Add(1))
	sess := newPTYSession(id, p, m.maxBuffer)

	m.mu.Lock()
	m.sessions[id] = sess
	m.mu.Unlock()
	return sess, nil
}

func (m *ptyManager) get(id string) (*ptySession, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	return s, ok
}

func (m *ptyManager) closeOne(id string) bool {
	m.mu.Lock()
	s, ok := m.sessions[id]
	if ok {
		delete(m.sessions, id)
	}
	m.mu.Unlock()
	if ok {
		s.close()
	}
	return ok
}

func (m *ptyManager) closeAll() {
	m.mu.Lock()
	all := make([]*ptySession, 0, len(m.sessions))
	for id, s := range m.sessions {
		all = append(all, s)
		delete(m.sessions, id)
	}
	m.mu.Unlock()
	for _, s := range all {
		s.close()
	}
}

func intParam(m map[string]any, key string, def, minV, maxV int) int {
	v, ok := m[key]
	if !ok {
		return def
	}
	var n int
	switch t := v.(type) {
	case float64:
		n = int(t)
	case int:
		n = t
	default:
		return def
	}
	if n < minV {
		return minV
	}
	if n > maxV {
		return maxV
	}
	return n
}

func stringSliceParam(m map[string]any, key string) []string {
	raw, ok := m[key].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func stringMapParam(m map[string]any, key string) map[string]string {
	raw, ok := m[key].(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}

func toolDeclarations() []map[string]any {
	return []map[string]any{
		{
			"name":        "pty_open",
			"description": "Start an interactive process attached to a pseudo-terminal (PTY) for REPLs, debuggers, SSH, or interactive CLIs. Returns a pty_id and initial cleaned output.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command":     map[string]any{"type": "string", "description": "Executable name or path (e.g. python3, bash, gdb)"},
					"args":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional command arguments"},
					"cwd":         map[string]any{"type": "string", "description": "Optional working directory"},
					"env":         map[string]any{"type": "object", "description": "Optional extra environment variables (key -> value)"},
					"rows":        map[string]any{"type": "integer", "description": "Terminal height in rows (default 24)"},
					"cols":        map[string]any{"type": "integer", "description": "Terminal width in columns (default 100)"},
					"expect":      map[string]any{"type": "string", "description": "Optional substring to wait for before returning early"},
					"idle_ms":     map[string]any{"type": "integer", "description": "Settle idle window in ms after output stops (default 250)"},
					"max_wait_ms": map[string]any{"type": "integer", "description": "Maximum wait duration in ms (default 5000)"},
				},
				"required": []string{"command"},
			},
		},
		{
			"name":        "pty_send",
			"description": "Send text input and/or named control keys (e.g. enter, ctrl+c, ctrl+d, up, tab) to an open PTY session and return cleaned output.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pty_id":         map[string]any{"type": "string", "description": "Session ID returned by pty_open"},
					"input":          map[string]any{"type": "string", "description": "Text to write to the PTY"},
					"append_newline": map[string]any{"type": "boolean", "description": "If true, append Enter (\\r) after input"},
					"keys":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Named control keys to send (enter, tab, esc, backspace, up, down, left, right, ctrl+c, ctrl+d, etc.)"},
					"expect":         map[string]any{"type": "string", "description": "Optional substring to wait for before returning early"},
					"idle_ms":        map[string]any{"type": "integer", "description": "Settle idle window in ms (default 250)"},
					"max_wait_ms":    map[string]any{"type": "integer", "description": "Maximum wait duration in ms (default 5000)"},
				},
				"required": []string{"pty_id"},
			},
		},
		{
			"name":        "pty_read",
			"description": "Read/wait for further cleaned output from an open PTY session without sending input.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pty_id":      map[string]any{"type": "string", "description": "Session ID returned by pty_open"},
					"expect":      map[string]any{"type": "string", "description": "Optional substring to wait for before returning early"},
					"idle_ms":     map[string]any{"type": "integer", "description": "Settle idle window in ms (default 250)"},
					"max_wait_ms": map[string]any{"type": "integer", "description": "Maximum wait duration in ms (default 5000)"},
				},
				"required": []string{"pty_id"},
			},
		},
		{
			"name":        "pty_close",
			"description": "Terminate a PTY session's process group and release its pseudo-terminal.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pty_id": map[string]any{"type": "string", "description": "Session ID returned by pty_open"},
				},
				"required": []string{"pty_id"},
			},
		},
	}
}

func main() {
	listTools := flag.Bool("list-tools", false, "print Relay ToolDeclaration JSON array for PTY tools and exit")
	maxSessions := flag.Int("max-sessions", 4, "maximum concurrent open PTY sessions")
	maxBuffer := flag.Int("max-buffer", 131072, "maximum unread ring buffer bytes per PTY session")
	idleTTL := flag.Duration("idle-ttl", 10*time.Minute, "auto-close PTY sessions idle longer than this duration")
	flag.Parse()

	if *listTools {
		b, _ := json.MarshalIndent(toolDeclarations(), "", "  ")
		_, _ = os.Stdout.Write(append(b, '\n'))
		return
	}

	mgr := newPTYManager(*maxSessions, *maxBuffer, *idleTTL)
	defer mgr.closeAll()

	rootCtx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()

	var activeMu sync.Mutex
	var activeCallID string
	var activeCancel context.CancelFunc

	reqCh := make(chan request, 1)
	go func() {
		defer close(reqCh)
		defer rootCancel()
		sc := bufio.NewScanner(os.Stdin)
		sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for sc.Scan() {
			var req request
			if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
				continue
			}
			if req.Type == "cancel" {
				activeMu.Lock()
				if activeCancel != nil && (req.CallID == "" || req.CallID == activeCallID) {
					activeCancel()
				}
				activeMu.Unlock()
				continue
			}
			reqCh <- req
		}
	}()

	var outMu sync.Mutex
	enc := json.NewEncoder(os.Stdout)
	emit := func(v any) {
		outMu.Lock()
		_ = enc.Encode(v)
		outMu.Unlock()
	}

	for req := range reqCh {
		callCtx, callCancel := context.WithCancel(rootCtx)
		activeMu.Lock()
		activeCallID = req.CallID
		activeCancel = callCancel
		activeMu.Unlock()

		onChunk := func(chunk string) {
			emit(progress{Type: "progress", CallID: req.CallID, Chunk: chunk})
		}
		content, isErr := dispatch(callCtx, mgr, req.Name, req.Input, onChunk)

		activeMu.Lock()
		activeCallID = ""
		activeCancel = nil
		activeMu.Unlock()
		callCancel()

		if rootCtx.Err() != nil {
			return
		}
		emit(response{CallID: req.CallID, Content: content, IsError: isErr})
	}
}

func dispatch(ctx context.Context, mgr *ptyManager, name string, input map[string]any, onChunk func(string)) (string, bool) {
	idleMs := intParam(input, "idle_ms", 250, 20, 10000)
	maxWaitMs := intParam(input, "max_wait_ms", 5000, 50, 60000)
	expect, _ := input["expect"].(string)

	switch name {
	case "pty_open":
		command, _ := input["command"].(string)
		if strings.TrimSpace(command) == "" {
			return "missing required field: command", true
		}
		args := stringSliceParam(input, "args")
		cwd, _ := input["cwd"].(string)
		envMap := stringMapParam(input, "env")
		rows := intParam(input, "rows", 24, 4, 200)
		cols := intParam(input, "cols", 100, 20, 400)

		sess, err := mgr.open(command, args, cwd, envMap, rows, cols)
		if err != nil {
			return err.Error(), true
		}
		res := sess.waitAndDrain(ctx, time.Duration(idleMs)*time.Millisecond, time.Duration(maxWaitMs)*time.Millisecond, expect, onChunk)
		b, _ := json.Marshal(res)
		return string(b), false

	case "pty_send":
		ptyID, _ := input["pty_id"].(string)
		sess, ok := mgr.get(ptyID)
		if !ok {
			return fmt.Sprintf("unknown pty_id %q", ptyID), true
		}
		var payload []byte
		if text, ok := input["input"].(string); ok && text != "" {
			payload = append(payload, []byte(text)...)
		}
		if appendNL, _ := input["append_newline"].(bool); appendNL {
			payload = append(payload, '\r')
		}
		if keys := stringSliceParam(input, "keys"); len(keys) > 0 {
			kb, err := encodeKeys(keys)
			if err != nil {
				return err.Error(), true
			}
			payload = append(payload, kb...)
		}
		if len(payload) > 0 {
			if _, err := sess.pty.Write(payload); err != nil {
				return fmt.Sprintf("write to %s failed: %v", ptyID, err), true
			}
		}
		res := sess.waitAndDrain(ctx, time.Duration(idleMs)*time.Millisecond, time.Duration(maxWaitMs)*time.Millisecond, expect, onChunk)
		b, _ := json.Marshal(res)
		return string(b), false

	case "pty_read":
		ptyID, _ := input["pty_id"].(string)
		sess, ok := mgr.get(ptyID)
		if !ok {
			return fmt.Sprintf("unknown pty_id %q", ptyID), true
		}
		res := sess.waitAndDrain(ctx, time.Duration(idleMs)*time.Millisecond, time.Duration(maxWaitMs)*time.Millisecond, expect, onChunk)
		b, _ := json.Marshal(res)
		return string(b), false

	case "pty_close":
		ptyID, _ := input["pty_id"].(string)
		if !mgr.closeOne(ptyID) {
			return fmt.Sprintf("unknown pty_id %q", ptyID), true
		}
		return fmt.Sprintf(`{"pty_id":%q,"closed":true}`, ptyID), false

	default:
		return fmt.Sprintf("unknown tool %q", name), true
	}
}
