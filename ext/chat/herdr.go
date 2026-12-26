package chat

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"relay/ext/store"
)

type herdrEvent struct {
	method, state, msg, sessionID string
	resumeArgv                    []string
	params                        map[string]any
}

var herdrSeq atomic.Int64

func nextHerdrSeq() int64 {
	for {
		prev := herdrSeq.Load()
		next := time.Now().UnixMicro()
		if next <= prev {
			next = prev + 1
		}
		if herdrSeq.CompareAndSwap(prev, next) {
			return next
		}
	}
}

func emitOSCStatus(out io.Writer, state, kind, msg string) {
	if os.Getenv("RELAY_OSC_STATUS") == "0" || os.Getenv("TERM") == "dumb" || !isTTYWriter(out) {
		return
	}
	var b strings.Builder
	b.WriteString("\x1b]7501;state=")
	b.WriteString(state)
	b.WriteString(":app=relay")
	if kind != "" {
		b.WriteString(":kind=")
		b.WriteString(kind)
	}
	if msg = strings.TrimSpace(strings.ReplaceAll(msg, "\n", " ")); msg != "" {
		b.WriteString(":msg=")
		b.WriteString(base64.StdEncoding.EncodeToString([]byte(clipText(msg, 120))))
	}
	b.WriteString("\x1b\\")
	_, _ = io.WriteString(out, b.String())
}

func (s *chatSession) herdrSessionArgv(relayBin, sessionDir string) []string {
	if strings.TrimSpace(relayBin) == "" {
		relayBin = "relay"
	}
	sessAbs, err := filepath.Abs(sessionDir)
	if err != nil {
		sessAbs = sessionDir
	}
	argv := []string{relayBin, "chat", "--session", sessAbs}
	if s.cfg.WorkDir != "" {
		if cwdAbs, err := filepath.Abs(s.cfg.WorkDir); err == nil {
			argv = append(argv, "--cwd", cwdAbs)
		}
	}
	if strings.TrimSpace(s.cfg.ModelSpec) != "" {
		argv = append(argv, "--model", strings.TrimSpace(s.cfg.ModelSpec))
	} else if strings.TrimSpace(s.cfg.ProfileDir) != "" {
		if profAbs, err := filepath.Abs(s.cfg.ProfileDir); err == nil {
			argv = append(argv, "--profile", profAbs)
		}
	}
	if strings.TrimSpace(s.cfg.Thinking) != "" {
		argv = append(argv, "--thinking", strings.TrimSpace(s.cfg.Thinking))
	}
	if len(s.cfg.ToolSets) > 0 {
		argv = append(argv, "--tool-sets", strings.Join(s.cfg.ToolSets, ","))
	}
	if strings.TrimSpace(s.cfg.ToolsConfigPath) != "" {
		if toolsAbs, err := filepath.Abs(s.cfg.ToolsConfigPath); err == nil {
			argv = append(argv, "--tools", toolsAbs)
		}
	}
	if strings.EqualFold(strings.TrimSpace(s.cfg.ApproveMode), "ask") {
		argv = append(argv, "--approve", "ask")
	}
	if strings.TrimSpace(s.cfg.DaemonSocket) != "" {
		argv = append(argv, "--daemon", strings.TrimSpace(s.cfg.DaemonSocket))
	}
	if s.cfg.CompactAtInputTokens > 0 {
		argv = append(argv, "--compact-at", strconv.Itoa(s.cfg.CompactAtInputTokens))
	}
	if s.cfg.KeepLastSteps > 0 {
		argv = append(argv, "--keep-steps", strconv.Itoa(s.cfg.KeepLastSteps))
	}
	if s.cfg.ToolTimeout > 0 && s.cfg.ToolTimeout != 60*time.Second {
		argv = append(argv, "--tool-timeout", s.cfg.ToolTimeout.String())
	}
	if s.cfg.MaxRetries != 0 {
		argv = append(argv, "--max-retries", strconv.Itoa(s.cfg.MaxRetries))
	}
	return argv
}

func shellQuoteArg(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func parseHerdrPaneID(raw []byte) string {
	var resp struct {
		PaneID string `json:"pane_id"`
		Pane   struct {
			PaneID string `json:"pane_id"`
		} `json:"pane"`
		Result struct {
			PaneID string `json:"pane_id"`
			Pane   struct {
				PaneID string `json:"pane_id"`
			} `json:"pane"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &resp) != nil {
		return ""
	}
	for _, id := range []string{resp.Result.Pane.PaneID, resp.Result.PaneID, resp.Pane.PaneID, resp.PaneID} {
		if strings.TrimSpace(id) != "" {
			return strings.TrimSpace(id)
		}
	}
	return ""
}

func (s *chatSession) splitInHerdr(targetSession string) (string, string, error) {
	herdrBin := strings.TrimSpace(os.Getenv("HERDR_BIN_PATH"))
	if os.Getenv("HERDR_ENV") != "1" && herdrBin == "" {
		return "", "", fmt.Errorf("not running inside Herdr (HERDR_ENV=1 or HERDR_BIN_PATH required)")
	}
	if herdrBin == "" {
		herdrBin = "herdr"
	}
	newSession := strings.TrimSpace(targetSession)
	if newSession == "" {
		newSession = filepath.Join(filepath.Dir(s.cfg.SessionDir), time.Now().Format("20060102-150405")+"-"+store.NewID()[:4])
	}
	_, statErr := os.Stat(newSession)
	createdNew := os.IsNotExist(statErr)
	if _, err := store.Fork(s.cfg.SessionDir, newSession, "", s.cfg.ProfileDir, true); err != nil {
		return "", "", fmt.Errorf("fork session: %w", err)
	}
	cleanupOnErr := func() {
		if createdNew {
			_ = os.RemoveAll(newSession)
		}
	}
	workDir := s.cfg.WorkDir
	if workDir == "" {
		workDir = "."
	}
	workAbs, err := filepath.Abs(workDir)
	if err != nil {
		workAbs = workDir
	}
	splitOut, err := exec.Command(herdrBin, "pane", "split", "--current", "--direction", "right", "--cwd", workAbs, "--focus").Output()
	if err != nil {
		cleanupOnErr()
		return "", "", fmt.Errorf("herdr pane split: %w", err)
	}
	paneID := parseHerdrPaneID(splitOut)
	if paneID == "" {
		cleanupOnErr()
		return "", "", fmt.Errorf("herdr pane split returned no pane_id: %s", strings.TrimSpace(string(splitOut)))
	}
	relayBin := s.cfg.BinaryPath
	if relayBin == "" {
		if exe, err := os.Executable(); err == nil && exe != "" {
			relayBin = exe
		} else {
			relayBin = "relay"
		}
	}
	argv := s.herdrSessionArgv(relayBin, newSession)
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = shellQuoteArg(a)
	}
	runCmd := strings.Join(quoted, " ") + " && exit"
	if out, err := exec.Command(herdrBin, "pane", "run", paneID, runCmd).CombinedOutput(); err != nil {
		cleanupOnErr()
		return "", "", fmt.Errorf("herdr pane run: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return newSession, paneID, nil
}

func (s *chatSession) herdrResumeArgv() []string {
	if s == nil || s.cfg.SessionDir == "" {
		return nil
	}
	argv := s.herdrSessionArgv("relay", s.cfg.SessionDir)
	if len(argv) > 64 {
		return nil
	}
	totalBytes := 0
	for _, a := range argv {
		if strings.ContainsRune(a, '\'') || strings.ContainsAny(a, "\r\n\x00") {
			return nil
		}
		totalBytes += len(a)
	}
	if totalBytes > 8192 {
		return nil
	}
	return argv
}

func (s *chatSession) startHerdrWorker() {
	if os.Getenv("HERDR_ENV") == "0" || os.Getenv("HERDR_SOCKET_PATH") == "" || os.Getenv("HERDR_PANE_ID") == "" {
		return
	}
	wake := make(chan struct{}, 1)
	done := make(chan struct{})
	s.herdrMu.Lock()
	s.herdrWake = wake
	s.herdrDone = done
	s.herdrMu.Unlock()
	go func() {
		defer close(done)
		for range wake {
			for {
				s.herdrMu.Lock()
				var ev *herdrEvent
				if len(s.herdrQueue) > 0 {
					first := s.herdrQueue[0]
					s.herdrQueue = s.herdrQueue[1:]
					ev = &first
				}
				rel := len(s.herdrQueue) == 0 && ev == nil && s.herdrRelease
				s.herdrMu.Unlock()

				if ev != nil {
					sendHerdrRPC(ev.method, ev.state, ev.msg, ev.sessionID, ev.resumeArgv, ev.params)
					continue
				}
				if rel {
					sendHerdrRPC("pane.release_agent", "", "", "", nil, nil)
					return
				}
				break
			}
		}
	}()
	s.reportHerdrMetadata("", 0, 0, 0)
}

func (s *chatSession) signalHerdrLocked() {
	if s.herdrWake != nil {
		select {
		case s.herdrWake <- struct{}{}:
		default:
		}
	}
}

const maxHerdrQueue = 32

func (s *chatSession) enqueueHerdr(ev herdrEvent) {
	if s == nil {
		return
	}
	s.herdrMu.Lock()
	if s.herdrWake != nil && !s.herdrClosed {
		// Bounded drop-oldest queue: under backpressure, older queued events are dropped so latest state always wins.
		if len(s.herdrQueue) >= maxHerdrQueue {
			s.herdrQueue = s.herdrQueue[1:]
		}
		s.herdrQueue = append(s.herdrQueue, ev)
		s.signalHerdrLocked()
	}
	s.herdrMu.Unlock()
}

func (s *chatSession) reportHerdrMetadata(errLabel string, inTok, outTok, cacheRead int) {
	if s == nil {
		return
	}
	tokens := map[string]string{}
	if s.cfg.SessionDir != "" {
		tokens["session"] = filepath.Base(s.cfg.SessionDir)
	}
	if m := strings.TrimSpace(s.cfg.ModelSpec); m != "" {
		tokens["model"] = m
	} else if s.cfg.ProfileDir != "" {
		if prof, err := store.LoadProfile(s.cfg.ProfileDir); err == nil && prof.Manifest.Provider.Model != "" {
			tokens["model"] = prof.Manifest.Provider.Model
		}
	}
	if inTok > 0 || outTok > 0 {
		tokens["tokens"] = fmt.Sprintf("%d/%d", inTok, outTok)
	}
	if cacheRead > 0 {
		tokens["cache_read"] = fmt.Sprintf("%d", cacheRead)
	}
	params := map[string]any{
		"display_agent": "relay",
		"tokens":        tokens,
	}
	if errLabel != "" {
		params["state_labels"] = map[string]string{"idle": errLabel}
	} else {
		params["state_labels"] = map[string]string{"idle": "idle"}
	}
	s.enqueueHerdr(herdrEvent{
		method: "pane.report_metadata",
		params: params,
	})
}

func (s *chatSession) reportHerdrError(firstLine string, inTok, outTok, cacheRead int) {
	clean := clipText(strings.TrimSpace(strings.ReplaceAll(firstLine, "\n", " ")), 120)
	s.reportHerdrMetadata("error: "+clipText(clean, 60), inTok, outTok, cacheRead)
	s.enqueueHerdr(herdrEvent{
		method: "notification.show",
		params: map[string]any{
			"title":   "relay error",
			"message": clean,
		},
	})
}

func (s *chatSession) reportStatus(oscState, herdrState, kind, msg string) {
	emitOSCStatus(s.cfg.Out, oscState, kind, msg)
	var sessID string
	if s != nil && s.cfg.SessionDir != "" {
		sessID = filepath.Base(s.cfg.SessionDir)
	}
	s.enqueueHerdr(herdrEvent{
		method:     "pane.report_agent",
		state:      herdrState,
		msg:        msg,
		sessionID:  sessID,
		resumeArgv: s.herdrResumeArgv(),
	})
}

func collapseHerdrQueueLatestByMethod(q []herdrEvent) []herdrEvent {
	if len(q) <= 1 {
		return q
	}
	lastIdx := make(map[string]int, 4)
	for i, ev := range q {
		lastIdx[ev.method] = i
	}
	out := make([]herdrEvent, 0, len(lastIdx))
	for i, ev := range q {
		if lastIdx[ev.method] == i {
			out = append(out, ev)
		}
	}
	return out
}

func (s *chatSession) releaseHerdr() {
	if s == nil {
		return
	}
	s.herdrMu.Lock()
	if s.herdrClosed {
		s.herdrMu.Unlock()
		return
	}
	s.herdrClosed = true
	s.herdrRelease = true
	s.herdrQueue = collapseHerdrQueueLatestByMethod(s.herdrQueue)
	s.signalHerdrLocked()
	done := s.herdrDone
	s.herdrMu.Unlock()
	emitOSCStatus(s.cfg.Out, "clear", "", "")
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}
}

func sendHerdrRPC(method, state, msg, sessionID string, resumeArgv []string, extra map[string]any) {
	sock, paneID := os.Getenv("HERDR_SOCKET_PATH"), os.Getenv("HERDR_PANE_ID")
	if sock == "" || paneID == "" {
		return
	}
	params := map[string]any{
		"pane_id": paneID,
		"source":  "relay",
		"agent":   "relay",
		"seq":     nextHerdrSeq(),
	}
	for k, v := range extra {
		params[k] = v
	}
	if state != "" {
		params["state"] = state
	}
	if msg != "" && state == "blocked" {
		params["message"] = clipText(strings.TrimSpace(strings.ReplaceAll(msg, "\n", " ")), 120)
	}
	if sessionID != "" && method == "pane.report_agent" {
		params["agent_session_id"] = sessionID
	}
	if len(resumeArgv) > 0 && method == "pane.report_agent" {
		params["resume_argv"] = resumeArgv
	}
	payload, err := json.Marshal(map[string]any{"id": "relay", "method": method, "params": params})
	if err != nil {
		return
	}
	conn, err := net.DialTimeout("unix", sock, 500*time.Millisecond)
	if err != nil {
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
	_, _ = conn.Write(append(payload, '\n'))
	var buf [256]byte
	_, _ = conn.Read(buf[:])
}
