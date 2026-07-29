// In-process stub ACP server for harness self-verification (container 0006).
// Implements just enough of ACP v1 to prove the client harness mechanics:
// initialize/session/new/session/prompt (canned chunks), a slow prompt that
// session/cancel interrupts, one reverse session/request_permission, and
// JSON-RPC error behavior. DEVELOP replaces this with the real --mode acp.
package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"
)

// stubACPServer is a minimal in-process ACP server over an io pair.
type stubACPServer struct {
	conn *acpConn

	sessionSeq int

	promptMu sync.Mutex
	cancelCh chan struct{} // rebuilt per slow prompt

	permOutcomeCh chan map[string]any // last permission outcome received
}

func newStubACPServer(r io.Reader, w io.Writer) *stubACPServer {
	return &stubACPServer{
		conn:          newACPConn(r, w),
		permOutcomeCh: make(chan map[string]any, 1),
	}
}

// stubPair wires a client and a stub server back to back over io.Pipe.
func stubPair(t *testing.T) (*acpClient, *stubACPServer) {
	t.Helper()
	clientToServerR, clientToServerW := io.Pipe()
	serverToClientR, serverToClientW := io.Pipe()
	srv := newStubACPServer(clientToServerR, serverToClientW)
	go srv.serve(t)
	t.Cleanup(func() {
		_ = clientToServerW.Close()
		_ = serverToClientW.Close()
	})
	return newACPClient(t, serverToClientR, clientToServerW), srv
}

func (s *stubACPServer) serve(t *testing.T) {
	for {
		line, err := s.conn.readFrame()
		if err != nil {
			return // pipes closed by test cleanup
		}
		var f acpFrame
		if err := json.Unmarshal(line, &f); err != nil {
			_ = s.conn.send(map[string]any{
				"jsonrpc": "2.0", "id": nil,
				"error": map[string]any{"code": -32700, "message": "parse error"},
			})
			continue
		}
		s.dispatch(t, f)
	}
}

func (s *stubACPServer) reply(id json.RawMessage, result any) {
	var idv any
	_ = json.Unmarshal(id, &idv)
	_ = s.conn.send(map[string]any{"jsonrpc": "2.0", "id": idv, "result": result})
}

func (s *stubACPServer) replyErr(id json.RawMessage, code int, message string) {
	var idv any
	_ = json.Unmarshal(id, &idv)
	_ = s.conn.send(map[string]any{
		"jsonrpc": "2.0", "id": idv,
		"error": map[string]any{"code": code, "message": message},
	})
}

func (s *stubACPServer) update(sessionID string, update map[string]any) {
	_ = s.conn.send(map[string]any{
		"jsonrpc": "2.0", "method": "session/update",
		"params": map[string]any{"sessionId": sessionID, "update": update},
	})
}

func (s *stubACPServer) dispatch(t *testing.T, f acpFrame) {
	if f.Method == "" {
		s.handleResponse(f)
		return
	}
	isNotif := len(f.ID) == 0
	switch f.Method {
	case "initialize":
		s.reply(f.ID, map[string]any{
			"protocolVersion": 1,
			"agentCapabilities": map[string]any{
				"loadSession": true,
				"_meta":       map[string]any{"relay": map[string]any{"tree": true, "fork": true}},
			},
			"authMethods": []any{},
		})
	case "session/new":
		s.sessionSeq++
		s.reply(f.ID, map[string]any{"sessionId": fmt.Sprintf("stub-session-%d", s.sessionSeq)})
	case "session/prompt":
		var p struct {
			SessionID string `json:"sessionId"`
			Slow      bool   `json:"_slow"`
			AskPerm   bool   `json:"_askPermission"`
		}
		_ = json.Unmarshal(f.Params, &p)
		go s.runPrompt(t, f.ID, p.SessionID, p.Slow, p.AskPerm)
	case "session/cancel":
		if !isNotif {
			s.replyErr(f.ID, -32600, "session/cancel must be a notification")
			return
		}
		s.promptMu.Lock()
		if s.cancelCh != nil {
			close(s.cancelCh)
			s.cancelCh = nil
		}
		s.promptMu.Unlock()
	default:
		if !isNotif {
			s.replyErr(f.ID, -32601, "method not found")
		}
	}
}

// runPrompt emits canned chunks then resolves the prompt. Slow prompts block
// until cancelled. askPermission triggers one reverse request first.
func (s *stubACPServer) runPrompt(t *testing.T, id json.RawMessage, sessionID string, slow, askPerm bool) {
	if askPerm {
		s.promptMu.Lock()
		permID := fmt.Sprintf("perm-%d", s.sessionSeq)
		s.promptMu.Unlock()
		_ = s.conn.send(map[string]any{
			"jsonrpc": "2.0", "id": permID, "method": "session/request_permission",
			"params": map[string]any{
				"sessionId": sessionID,
				"toolCall":  map[string]any{"toolCallId": "tc-stub", "title": "stub_tool"},
				"options": []map[string]any{
					{"optionId": "allow", "name": "Allow", "kind": "allow_once"},
					{"optionId": "reject", "name": "Reject", "kind": "reject_once"},
				},
			},
		})
		// The outcome arrives as a response frame in serve(); wait for it.
		select {
		case <-time.After(frameTimeout):
			s.replyErr(id, -32603, "permission response timeout")
			return
		case outcome := <-s.permOutcomeCh:
			s.update(sessionID, map[string]any{
				"sessionUpdate": "agent_message_chunk", "messageId": "m-perm",
				"content": map[string]any{"type": "text", "text": fmt.Sprintf("outcome=%v", outcome["outcome"])},
			})
		}
	}

	if slow {
		s.promptMu.Lock()
		s.cancelCh = make(chan struct{})
		ch := s.cancelCh
		s.promptMu.Unlock()
		// Handshake chunk so the client can synchronize before cancelling.
		s.update(sessionID, map[string]any{
			"sessionUpdate": "agent_message_chunk", "messageId": "m-slow",
			"content": map[string]any{"type": "text", "text": "started"},
		})
		<-ch // blocks until session/cancel closes it
		s.reply(id, map[string]any{"stopReason": "cancelled"})
		return
	}

	for _, text := range []string{"hello ", "stub ", "world"} {
		s.update(sessionID, map[string]any{
			"sessionUpdate": "agent_message_chunk", "messageId": "m-1",
			"content": map[string]any{"type": "text", "text": text},
		})
	}
	s.reply(id, map[string]any{"stopReason": "end_turn"})
}

// handleResponse routes client responses (e.g. permission outcomes) — called
// from dispatch for frames without a method.
func (s *stubACPServer) handleResponse(f acpFrame) {
	var result struct {
		Outcome map[string]any `json:"outcome"`
	}
	if err := json.Unmarshal(f.Result, &result); err == nil && result.Outcome != nil {
		s.permOutcomeCh <- result.Outcome
	}
}
