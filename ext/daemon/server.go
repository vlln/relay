// Package daemon implements the optional Layer 2 multi-session Unix-socket
// server (`relay serve`) that hosts multiple in-process pkg/relay.Engine
// instances over a shared HTTP/2 + TLS connection pool with idle hibernation.
package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"relay/ext/provider"
	"relay/ext/store"
	"relay/pkg/relay"
)

const DefaultIdleTTL = 5 * time.Minute

// Config configures a Relay multi-session Unix-socket daemon.
type Config struct {
	SocketPath string
	IdleTTL    time.Duration
	HTTPClient *http.Client // optional override (e.g. tests); defaults to a shared pooled HTTP/2 client
}

// SessionInfo describes one live in-memory session hosted by the daemon.
type SessionInfo struct {
	SessionDir         string  `json:"session_dir"`
	SessionID          string  `json:"session_id"`
	ProfileDir         string  `json:"profile_dir"`
	ProfileFingerprint string  `json:"profile_fingerprint"`
	ActiveLeafID       *string `json:"active_leaf_id"`
	ActiveBranch       string  `json:"active_branch"`
	HasWriter          bool    `json:"has_writer"`
	Observers          int     `json:"observers"`
}

// DefaultSocketPath returns the default Unix socket path ($RELAY_HOME/relay.sock
// or ~/.relay/relay.sock).
func DefaultSocketPath() string {
	if h := strings.TrimSpace(os.Getenv("RELAY_HOME")); h != "" {
		return filepath.Join(h, "relay.sock")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".relay", "relay.sock")
	}
	return filepath.Join(os.TempDir(), "relay.sock")
}

// Server hosts multiple in-process Relay engines over a Unix domain socket.
type Server struct {
	socketPath string
	idleTTL    time.Duration
	httpClient *http.Client

	mu       sync.Mutex
	ln       net.Listener
	ownSock  bool
	closed   bool
	sessions map[string]*managedSession
	conns    map[*clientConn]struct{}
	wg       sync.WaitGroup
}

type clientConn struct {
	conn    net.Conn
	writeMu sync.Mutex
}

func (c *clientConn) writeRaw(line []byte) error {
	c.writeMu.Lock()
	_, err := c.conn.Write(line)
	c.writeMu.Unlock()
	return err
}

func (c *clientConn) writeFrame(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.writeRaw(append(b, '\n'))
}

type sessionSink struct {
	mu    sync.RWMutex
	conns map[*clientConn]struct{}
}

func newSessionSink() *sessionSink {
	return &sessionSink{conns: make(map[*clientConn]struct{})}
}

func (s *sessionSink) add(cc *clientConn) {
	s.mu.Lock()
	s.conns[cc] = struct{}{}
	s.mu.Unlock()
}

func (s *sessionSink) remove(cc *clientConn) {
	s.mu.Lock()
	delete(s.conns, cc)
	s.mu.Unlock()
}

func (s *sessionSink) Emit(ev relay.Event) {
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	line := append(b, '\n')
	s.mu.RLock()
	targets := make([]*clientConn, 0, len(s.conns))
	for cc := range s.conns {
		targets = append(targets, cc)
	}
	s.mu.RUnlock()
	for _, cc := range targets {
		_ = cc.writeRaw(line)
	}
}

type managedSession struct {
	key        string
	sessionDir string
	profileDir string
	sessionID  string
	profileFP  string
	log        *store.Log
	eng        *relay.Engine
	sink       *sessionSink

	writer    *clientConn
	observers map[*clientConn]struct{}
	idleTimer *time.Timer
	closed    bool
}

// NewServer constructs a Relay daemon Server with a shared pooled HTTP/2 client.
func NewServer(cfg Config) *Server {
	sock := strings.TrimSpace(cfg.SocketPath)
	if sock == "" {
		sock = DefaultSocketPath()
	}
	ttl := cfg.IdleTTL
	if ttl <= 0 {
		ttl = DefaultIdleTTL
	}
	hc := cfg.HTTPClient
	if hc == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.MaxIdleConns = 256
		tr.MaxIdleConnsPerHost = 64
		tr.IdleConnTimeout = 90 * time.Second
		tr.ResponseHeaderTimeout = 120 * time.Second
		tr.ForceAttemptHTTP2 = true
		hc = &http.Client{Transport: tr}
	}
	return &Server{
		socketPath: sock,
		idleTTL:    ttl,
		httpClient: hc,
		sessions:   make(map[string]*managedSession),
		conns:      make(map[*clientConn]struct{}),
	}
}

// SocketPath returns the configured Unix socket path.
func (s *Server) SocketPath() string { return s.socketPath }

// ListenAndServe binds the configured Unix socket (cleaning stale sockets and
// enforcing 0600 permissions) and serves until ctx is canceled or Close is called.
func (s *Server) ListenAndServe(ctx context.Context) error {
	if err := os.MkdirAll(filepath.Dir(s.socketPath), 0o700); err != nil {
		return fmt.Errorf("create socket dir: %w", err)
	}
	if fi, err := os.Lstat(s.socketPath); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("path %s exists and is not a Unix socket", s.socketPath)
		}
		if probe, derr := net.DialTimeout("unix", s.socketPath, 300*time.Millisecond); derr == nil {
			_ = probe.Close()
			return fmt.Errorf("daemon already listening on %s", s.socketPath)
		}
		if rerr := os.Remove(s.socketPath); rerr != nil {
			return fmt.Errorf("remove stale socket %s: %w", s.socketPath, rerr)
		}
	}
	ln, err := net.Listen("unix", s.socketPath)
	if err != nil {
		return fmt.Errorf("listen unix %s: %w", s.socketPath, err)
	}
	_ = os.Chmod(s.socketPath, 0o600)
	s.mu.Lock()
	s.ownSock = true
	s.mu.Unlock()
	return s.Serve(ctx, ln)
}

// Serve accepts connections on ln until ctx is canceled or Close is called.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = ln.Close()
		return nil
	}
	s.ln = ln
	s.mu.Unlock()

	if ctx != nil {
		go func() {
			<-ctx.Done()
			_ = s.Close()
		}()
	}

	for {
		conn, err := ln.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed || errors.Is(err, net.ErrClosed) {
				s.wg.Wait()
				return nil
			}
			return err
		}
		cc := &clientConn{conn: conn}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			continue
		}
		s.conns[cc] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go func() {
			defer s.wg.Done()
			s.handleConn(cc)
		}()
	}
}

// Close gracefully stops accepting connections, closes active client sockets,
// shuts down all hosted engines, and unlinks the Unix socket if owned.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	ln := s.ln
	ownSock := s.ownSock
	sockPath := s.socketPath
	conns := make([]*clientConn, 0, len(s.conns))
	for cc := range s.conns {
		conns = append(conns, cc)
	}
	s.conns = make(map[*clientConn]struct{})
	sessions := make([]*managedSession, 0, len(s.sessions))
	for _, ms := range s.sessions {
		ms.closed = true
		if ms.idleTimer != nil {
			ms.idleTimer.Stop()
			ms.idleTimer = nil
		}
		sessions = append(sessions, ms)
	}
	s.sessions = make(map[string]*managedSession)
	s.mu.Unlock()

	if ln != nil {
		_ = ln.Close()
	}
	for _, cc := range conns {
		_ = cc.conn.Close()
	}
	for _, ms := range sessions {
		ms.eng.Close()
	}
	if ownSock && sockPath != "" {
		_ = os.Remove(sockPath)
	}
	return nil
}

// SessionCount returns the number of currently loaded in-memory sessions.
func (s *Server) SessionCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

type handshakeFrame struct {
	ID         string `json:"id,omitempty"`
	Type       string `json:"type"`
	SessionDir string `json:"session_dir,omitempty"`
	ProfileDir string `json:"profile_dir,omitempty"`
	Mode       string `json:"mode,omitempty"`
}

type rpcFrame struct {
	ID         string          `json:"id,omitempty"`
	Type       string          `json:"type"`
	Kind       string          `json:"kind,omitempty"`
	Source     string          `json:"source,omitempty"`
	Ephemeral  bool            `json:"ephemeral,omitempty"`
	Content    json.RawMessage `json:"content,omitempty"`
	Summary    string          `json:"summary,omitempty"`
	KeepFromID string          `json:"first_kept_id,omitempty"`
	TargetID   *string         `json:"target_id,omitempty"`
}

func (s *Server) handleConn(cc *clientConn) {
	defer func() {
		s.mu.Lock()
		delete(s.conns, cc)
		s.mu.Unlock()
		_ = cc.conn.Close()
	}()

	br := bufio.NewReaderSize(cc.conn, 64*1024)
	line, err := readNonEmptyLine(br)
	if err != nil {
		return
	}

	var hs handshakeFrame
	if err := json.Unmarshal([]byte(line), &hs); err != nil {
		writeError(cc, "", "invalid_frame", fmt.Sprintf("invalid handshake JSON: %v", err))
		return
	}

	switch hs.Type {
	case "ping":
		resp := map[string]any{"type": "pong", "sessions": s.SessionCount()}
		if hs.ID != "" {
			resp["id"] = hs.ID
		}
		_ = cc.writeFrame(resp)
		return
	case "list":
		resp := map[string]any{"type": "sessions", "sessions": s.listSessions()}
		if hs.ID != "" {
			resp["id"] = hs.ID
		}
		_ = cc.writeFrame(resp)
		return
	case "shutdown":
		ack := map[string]any{"type": "ack", "verb": "shutdown"}
		if hs.ID != "" {
			ack["id"] = hs.ID
		}
		_ = cc.writeFrame(ack)
		go func() { _ = s.Close() }()
		return
	case "attach":
		mode := strings.ToLower(strings.TrimSpace(hs.Mode))
		if mode == "" {
			mode = "rw"
		}
		if mode != "rw" && mode != "ro" {
			writeError(cc, hs.ID, "invalid_frame", fmt.Sprintf("invalid attach mode %q (want rw or ro)", hs.Mode))
			return
		}
		ms, ready, code, err := s.attachSession(hs.SessionDir, hs.ProfileDir, mode, cc)
		if err != nil {
			writeError(cc, hs.ID, code, err.Error())
			return
		}
		defer s.detachSession(ms, cc, mode)

		readyFrame := map[string]any{
			"type":                "ready",
			"session_id":          ready.SessionID,
			"profile_fingerprint": ready.ProfileFingerprint,
			"active_leaf_id":      ready.ActiveLeafID,
			"active_branch":       ready.ActiveBranch,
		}
		if len(ready.PendingToolUses) > 0 {
			readyFrame["pending_tool_uses"] = ready.PendingToolUses
		}
		if err := cc.writeFrame(readyFrame); err != nil {
			return
		}
		s.serveAttachedLoop(ms, cc, br, mode)
	default:
		writeError(cc, hs.ID, "invalid_frame", fmt.Sprintf("unknown handshake verb %q", hs.Type))
	}
}

func (s *Server) listSessions() []SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]SessionInfo, 0, len(s.sessions))
	for _, ms := range s.sessions {
		var leafPtr *string
		if id := ms.log.ActiveLeafID(); id != "" {
			leafPtr = &id
		}
		out = append(out, SessionInfo{
			SessionDir:         ms.sessionDir,
			SessionID:          ms.sessionID,
			ProfileDir:         ms.profileDir,
			ProfileFingerprint: ms.profileFP,
			ActiveLeafID:       leafPtr,
			ActiveBranch:       ms.log.ActiveBranch(),
			HasWriter:          ms.writer != nil,
			Observers:          len(ms.observers),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SessionDir < out[j].SessionDir })
	return out
}

func (s *Server) attachSession(sessionDir, profileDir, mode string, cc *clientConn) (*managedSession, relay.ReadyInfo, string, error) {
	if strings.TrimSpace(sessionDir) == "" {
		return nil, relay.ReadyInfo{}, "invalid_frame", fmt.Errorf("attach requires session_dir")
	}
	absSess, err := filepath.Abs(sessionDir)
	if err != nil {
		return nil, relay.ReadyInfo{}, "invalid_frame", fmt.Errorf("resolve session_dir: %w", err)
	}
	absProf := ""
	if strings.TrimSpace(profileDir) != "" {
		absProf, err = filepath.Abs(profileDir)
		if err != nil {
			return nil, relay.ReadyInfo{}, "invalid_frame", fmt.Errorf("resolve profile_dir: %w", err)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, relay.ReadyInfo{}, "shutdown", fmt.Errorf("daemon is shutting down")
	}

	if ms, ok := s.sessions[absSess]; ok && !ms.closed {
		if absProf != "" && absProf != ms.profileDir {
			prof, perr := store.LoadProfile(absProf)
			if perr != nil {
				return nil, relay.ReadyInfo{}, "invalid_frame", perr
			}
			if prof.Fingerprint != ms.profileFP {
				return nil, relay.ReadyInfo{}, "profile_mismatch", fmt.Errorf("%w: active=%s requested=%s", relay.ErrProfileMismatch, ms.profileFP, prof.Fingerprint)
			}
		}
		if mode == "rw" {
			if ms.writer != nil {
				return nil, relay.ReadyInfo{}, "busy", fmt.Errorf("session %s already has an active writer", ms.sessionID)
			}
			ms.writer = cc
		} else {
			ms.observers[cc] = struct{}{}
		}
		if ms.idleTimer != nil {
			ms.idleTimer.Stop()
			ms.idleTimer = nil
		}
		ms.sink.add(cc)
		var leafPtr *string
		if id := ms.log.ActiveLeafID(); id != "" {
			leafPtr = &id
		}
		ready := relay.ReadyInfo{
			SessionID:          ms.sessionID,
			ProfileFingerprint: ms.profileFP,
			ActiveLeafID:       leafPtr,
			ActiveBranch:       ms.log.ActiveBranch(),
			PendingToolUses:    ms.eng.PendingToolUses(),
		}
		return ms, ready, "", nil
	}

	if absProf == "" {
		return nil, relay.ReadyInfo{}, "invalid_frame", fmt.Errorf("attach requires profile_dir for cold session %s", absSess)
	}
	prof, err := store.LoadProfile(absProf)
	if err != nil {
		return nil, relay.ReadyInfo{}, "invalid_frame", err
	}
	sessID := filepath.Base(absSess)
	log, err := store.OpenOrCreate(absSess, sessID, prof.Fingerprint)
	if err != nil {
		code := "open_failed"
		if errors.Is(err, relay.ErrProfileMismatch) {
			code = "profile_mismatch"
		}
		return nil, relay.ReadyInfo{}, code, err
	}
	sink := newSessionSink()
	prov := provider.NewClient(prof, provider.WithHTTPClient(s.httpClient), provider.WithPromptCacheKey(sessID))
	eng, ready, err := relay.Open(relay.OpenOptions{
		Profile:  prof,
		Store:    log,
		Provider: prov,
		Egress:   sink,
	})
	if err != nil {
		_ = log.Close()
		code := "open_failed"
		if errors.Is(err, relay.ErrProfileMismatch) {
			code = "profile_mismatch"
		}
		return nil, relay.ReadyInfo{}, code, err
	}
	ms := &managedSession{
		key:        absSess,
		sessionDir: absSess,
		profileDir: absProf,
		sessionID:  ready.SessionID,
		profileFP:  ready.ProfileFingerprint,
		log:        log,
		eng:        eng,
		sink:       sink,
		observers:  make(map[*clientConn]struct{}),
	}
	if mode == "rw" {
		ms.writer = cc
	} else {
		ms.observers[cc] = struct{}{}
	}
	ms.sink.add(cc)
	s.sessions[absSess] = ms
	return ms, ready, "", nil
}

func (s *Server) detachSession(ms *managedSession, cc *clientConn, mode string) {
	s.mu.Lock()
	ms.sink.remove(cc)
	if mode == "rw" && ms.writer == cc {
		ms.writer = nil
	} else {
		delete(ms.observers, cc)
	}
	if !s.closed && !ms.closed && ms.writer == nil && len(ms.observers) == 0 {
		if ms.idleTimer != nil {
			ms.idleTimer.Stop()
		}
		ms.idleTimer = time.AfterFunc(s.idleTTL, func() {
			s.hibernateSession(ms)
		})
	}
	s.mu.Unlock()
}

func (s *Server) hibernateSession(ms *managedSession) {
	s.mu.Lock()
	if s.closed || ms.closed || ms.writer != nil || len(ms.observers) > 0 || s.sessions[ms.key] != ms {
		s.mu.Unlock()
		return
	}
	ms.closed = true
	ms.idleTimer = nil
	delete(s.sessions, ms.key)
	s.mu.Unlock()

	ms.eng.Close()
}

func (s *Server) serveAttachedLoop(ms *managedSession, cc *clientConn, br *bufio.Reader, mode string) {
	for {
		line, err := br.ReadString('\n')
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			s.handleAttachedFrame(ms, cc, mode, trimmed)
		}
		if err != nil {
			break
		}
	}
}

func (s *Server) handleAttachedFrame(ms *managedSession, cc *clientConn, mode, raw string) {
	var f rpcFrame
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		writeError(cc, "", "invalid_frame", fmt.Sprintf("invalid JSON: %v", err))
		return
	}
	if mode == "ro" {
		switch f.Type {
		case "append", "run", "abort", "checkout":
			writeError(cc, f.ID, "read_only", "connection is attached in read-only mode")
		default:
			writeError(cc, f.ID, "invalid_frame", fmt.Sprintf("unknown verb %q", f.Type))
		}
		return
	}

	switch f.Type {
	case "append":
		queued, err := applyAppend(ms.eng, f)
		if err != nil {
			writeError(cc, f.ID, "invalid_frame", err.Error())
			return
		}
		writeAck(cc, f.ID, "append", map[string]any{"queued": queued})
	case "run":
		ms.eng.Run()
		writeAck(cc, f.ID, "run", nil)
	case "abort":
		ms.eng.Abort()
		writeAck(cc, f.ID, "abort", nil)
	case "checkout":
		leafPtr, branch, err := ms.eng.Checkout(f.TargetID)
		if err != nil {
			code := "not_found"
			if errors.Is(err, relay.ErrBusy) {
				code = "busy"
			}
			writeError(cc, f.ID, code, err.Error())
			return
		}
		writeAck(cc, f.ID, "checkout", map[string]any{
			"active_leaf_id": leafPtr,
			"active_branch":  branch,
		})
	default:
		writeError(cc, f.ID, "invalid_frame", fmt.Sprintf("unknown verb %q", f.Type))
	}
}

func applyAppend(eng *relay.Engine, f rpcFrame) (bool, error) {
	kind := f.Kind
	if kind == "" {
		kind = "observation"
	}
	switch kind {
	case "observation":
		blocks, err := parseContentBlocks(f.Content)
		if err != nil {
			return false, err
		}
		return eng.AppendObservation(f.Source, f.Ephemeral, blocks)
	case "compaction":
		return eng.AppendCompaction(f.Summary, strings.TrimSpace(f.KeepFromID))
	default:
		return false, fmt.Errorf("unsupported append kind %q", kind)
	}
}

func parseContentBlocks(raw json.RawMessage) ([]relay.Block, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("observation requires content")
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return []relay.Block{{Type: "text", Text: s}}, nil
	}
	var blocks []relay.Block
	if err := json.Unmarshal(raw, &blocks); err != nil || len(blocks) == 0 {
		return nil, fmt.Errorf("content must be string or non-empty block array")
	}
	return blocks, nil
}

func readNonEmptyLine(br *bufio.Reader) (string, error) {
	for {
		line, err := br.ReadString('\n')
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed, nil
		}
		if err != nil {
			return "", err
		}
	}
}

func writeAck(cc *clientConn, id, verb string, extra map[string]any) {
	ev := map[string]any{"type": "ack", "verb": verb}
	if id != "" {
		ev["id"] = id
	}
	for k, v := range extra {
		ev[k] = v
	}
	_ = cc.writeFrame(ev)
}

func writeError(cc *clientConn, id, code, message string) {
	ev := map[string]any{"type": "error", "code": code, "message": message}
	if id != "" {
		ev["id"] = id
	}
	_ = cc.writeFrame(ev)
}
