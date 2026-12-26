// relay-tool-pty is a zero-dependency external resident-jsonl tool providing Tier-A
// streaming interactive PTY sessions (REPLs, debuggers, SSH, interactive CLIs) for Relay v3.
// It intentionally imports zero internal relay packages and cleans up all PTY process groups
// on stdin EOF (including parent SIGKILL).
package app

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"relay/ext/toolhost"
	"relay/ext/toolschema"
)

type ptyResult struct {
	PTYID          string `json:"pty_id"`
	Running        bool   `json:"running"`
	EchoOff        bool   `json:"echo_off"`
	ExitCode       *int   `json:"exit_code,omitempty"`
	Matched        *bool  `json:"matched,omitempty"`
	TruncatedBytes int    `json:"truncated_bytes,omitempty"`
	Output         string `json:"output"`
}

type ptyInfo struct {
	PTYID       string `json:"pty_id"`
	Command     string `json:"command"`
	Running     bool   `json:"running"`
	EchoOff     bool   `json:"echo_off"`
	ExitCode    *int   `json:"exit_code,omitempty"`
	UnreadBytes int    `json:"unread_bytes"`
	IdleMs      int64  `json:"idle_ms"`
}

type ptySession struct {
	id        string
	command   string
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

func newPTYSession(id, command string, p *osPTY, maxBuf int) *ptySession {
	s := &ptySession{
		id:       id,
		command:  command,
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
			var dropped int
			s.unread, dropped = appendBounded(s.unread, buf[:n], s.maxBuf)
			s.dropped += dropped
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
	var pendingUTF8 []byte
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
		if dropped > 0 && len(accRaw) > 0 {
			// Bytes were dropped between accRaw and chunk; drop the discontinuous pre-gap prefix
			// so an incomplete trailing UTF-8 lead byte in accRaw is never glued onto chunk.
			accDropped += len(accRaw)
			accRaw = nil
		}
		var excess int
		accRaw, excess = appendBounded(accRaw, chunk, s.maxBuf)
		accDropped += excess
		if onChunk != nil {
			var emit []byte
			emit, pendingUTF8 = splitCompleteUTF8(pendingUTF8, chunk, dropped > 0)
			if len(emit) > 0 {
				if cleaned := cleanANSI(string(emit)); cleaned != "" {
					onChunk(cleaned)
				}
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
	if onChunk != nil && len(pendingUTF8) > 0 {
		if cleaned := cleanANSI(string(pendingUTF8)); cleaned != "" {
			onChunk(cleaned)
		}
	}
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
	sess := newPTYSession(id, command, p, m.maxBuffer)

	m.mu.Lock()
	m.reapLocked()
	if len(m.sessions) >= m.maxSessions {
		m.mu.Unlock()
		sess.close()
		return nil, fmt.Errorf("max concurrent PTY sessions (%d) reached; close an existing pty_id first", m.maxSessions)
	}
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

func (m *ptyManager) list() []ptyInfo {
	m.mu.Lock()
	m.reapLocked()
	sessions := make([]*ptySession, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	m.mu.Unlock()

	now := time.Now()
	out := make([]ptyInfo, 0, len(sessions))
	for _, s := range sessions {
		running, exitCode, echoOff := s.status()
		s.mu.Lock()
		unread := len(s.unread)
		idleMs := now.Sub(s.lastUsed).Milliseconds()
		s.mu.Unlock()
		info := ptyInfo{
			PTYID:       s.id,
			Command:     s.command,
			Running:     running,
			EchoOff:     echoOff,
			UnreadBytes: unread,
			IdleMs:      idleMs,
		}
		if !running {
			code := exitCode
			info.ExitCode = &code
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PTYID < out[j].PTYID })
	return out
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

func Main() {
	listTools := flag.Bool("list-tools", false, "print Relay ToolDeclaration JSON array for PTY tools and exit")
	maxSessions := flag.Int("max-sessions", 4, "maximum concurrent open PTY sessions")
	maxBuffer := flag.Int("max-buffer", 131072, "maximum unread ring buffer bytes per PTY session")
	idleTTL := flag.Duration("idle-ttl", 10*time.Minute, "auto-close PTY sessions idle longer than this duration")
	flag.Parse()

	if *listTools {
		toolhost.PrintTools(toolschema.PTY())
		return
	}

	mgr := newPTYManager(*maxSessions, *maxBuffer, *idleTTL)
	defer mgr.closeAll()

	toolhost.Serve(false, func(ctx context.Context, name string, input map[string]any, onChunk func(string)) (string, bool) {
		return dispatch(ctx, mgr, name, input, onChunk)
	})
}

// alignUTF8Start advances idx past up to 3 orphaned UTF-8 continuation bytes (10xxxxxx)
// so ring-buffer truncation never leaves a half-decoded multi-byte rune at index 0.
func alignUTF8Start(b []byte, idx int) int {
	limit := idx + 3
	if limit > len(b) {
		limit = len(b)
	}
	for idx < limit && (b[idx]&0xC0) == 0x80 {
		idx++
	}
	return idx
}

// appendBounded appends chunk into buf capped at maxBuf bytes, shifting in-place on steady-state
// overflow and aligning the kept head to a valid UTF-8 rune boundary.
func appendBounded(buf, chunk []byte, maxBuf int) ([]byte, int) {
	if maxBuf <= 0 {
		return nil, len(buf) + len(chunk)
	}
	if len(chunk) >= maxBuf {
		start := alignUTF8Start(chunk, len(chunk)-maxBuf)
		dropped := len(buf) + start
		keep := chunk[start:]
		if cap(buf) >= len(keep) && cap(buf) <= maxBuf*2 {
			buf = buf[:len(keep)]
			copy(buf, keep)
			return buf, dropped
		}
		out := make([]byte, len(keep))
		copy(out, keep)
		return out, dropped
	}
	total := len(buf) + len(chunk)
	if total <= maxBuf {
		return append(buf, chunk...), 0
	}
	excess := total - maxBuf
	buf = append(buf, chunk...)
	start := alignUTF8Start(buf, excess)
	keepLen := len(buf) - start
	if cap(buf) > maxBuf*2 {
		out := make([]byte, keepLen)
		copy(out, buf[start:])
		return out, start
	}
	copy(buf, buf[start:])
	return buf[:keepLen], start
}

// splitCompleteUTF8 stitches pending trailing rune bytes with the new chunk (discarding stale
// pending bytes if the ring buffer dropped bytes in between) and holds back any incomplete
// trailing UTF-8 sequence (1..3 bytes) for the next chunk.
func splitCompleteUTF8(pending, chunk []byte, hadDrop bool) (emit, nextPending []byte) {
	if hadDrop {
		pending = nil
	}
	data := chunk
	if len(pending) > 0 {
		data = make([]byte, len(pending)+len(chunk))
		copy(data, pending)
		copy(data[len(pending):], chunk)
	}
	n := len(data)
	// Walk back at most 3 bytes to see if data ends with an incomplete UTF-8 lead sequence.
	cut := n
	for back := 1; back <= 3 && back <= n; back++ {
		tail := data[n-back:]
		if utf8.RuneStart(tail[0]) {
			if !utf8.FullRune(tail) {
				cut = n - back
			}
			break
		}
	}
	if cut == n {
		return data, nil
	}
	rem := make([]byte, n-cut)
	copy(rem, data[cut:])
	return data[:cut], rem
}

func dispatch(ctx context.Context, mgr *ptyManager, name string, input map[string]any, onChunk func(string)) (string, bool) {
	idleWait := time.Duration(intParam(input, "idle_ms", 250, 20, 10000)) * time.Millisecond
	maxWait := time.Duration(intParam(input, "max_wait_ms", 5000, 50, 60000)) * time.Millisecond
	expect, _ := input["expect"].(string)
	drainJSON := func(sess *ptySession) (string, bool) {
		b, _ := json.Marshal(sess.waitAndDrain(ctx, idleWait, maxWait, expect, onChunk))
		return string(b), false
	}
	ptyID, _ := input["pty_id"].(string)

	switch name {
	case "pty_open":
		command, _ := input["command"].(string)
		if strings.TrimSpace(command) == "" {
			return "missing required field: command", true
		}
		sess, err := mgr.open(command, stringSliceParam(input, "args"), func() string { s, _ := input["cwd"].(string); return s }(), stringMapParam(input, "env"), intParam(input, "rows", 24, 4, 200), intParam(input, "cols", 100, 20, 400))
		if err != nil {
			return err.Error(), true
		}
		return drainJSON(sess)

	case "pty_send":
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
		return drainJSON(sess)

	case "pty_read":
		sess, ok := mgr.get(ptyID)
		if !ok {
			return fmt.Sprintf("unknown pty_id %q", ptyID), true
		}
		return drainJSON(sess)

	case "pty_list":
		b, _ := json.Marshal(map[string]any{"sessions": mgr.list()})
		return string(b), false

	case "pty_close":
		if !mgr.closeOne(ptyID) {
			return fmt.Sprintf("unknown pty_id %q", ptyID), true
		}
		return fmt.Sprintf(`{"pty_id":%q,"closed":true}`, ptyID), false

	default:
		return fmt.Sprintf("unknown tool %q", name), true
	}
}
