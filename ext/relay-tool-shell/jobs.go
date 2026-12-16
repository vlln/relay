package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"relay/ext/procutil"
)

var xmlAttrReplacer = strings.NewReplacer(
	"&", "&amp;",
	`"`, "&quot;",
	"<", "&lt;",
	">", "&gt;",
)

func formatControlEvent(event, toolName, body string) string {
	return FormatControlEventAttrs(event, toolName, nil, body)
}

const (
	defaultMaxToolOutputBytes = 16 * 1024
	defaultHeadOutputBytes    = 4 * 1024
)

// FormatControlEventAttrs wraps Layer 1 runtime control-plane signals with sorted XML attributes
// and closing-tag escaping so models distinguish runtime control envelopes from raw stdout/stderr.
func FormatControlEventAttrs(event, toolName string, attrs map[string]string, body string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `<runtime event="%s" tool="%s"`, xmlAttrReplacer.Replace(event), xmlAttrReplacer.Replace(toolName))
	if len(attrs) > 0 {
		keys := make([]string, 0, len(attrs))
		for k := range attrs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, ` %s="%s"`, xmlAttrReplacer.Replace(k), xmlAttrReplacer.Replace(attrs[k]))
		}
	}
	safeBody := strings.ReplaceAll(strings.TrimSpace(body), "</runtime>", "&lt;/runtime&gt;")
	if safeBody == "" {
		b.WriteString(" />")
		return b.String()
	}
	b.WriteByte('>')
	b.WriteString(safeBody)
	b.WriteString("</runtime>")
	return b.String()
}

func truncateHeadTail(s string, maxBytes int, logPath string) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	headLen := defaultHeadOutputBytes
	if headLen >= maxBytes {
		headLen = maxBytes / 4
	}
	tailStart := len(s) - (maxBytes - headLen)
	for headLen > 0 && !utf8.RuneStart(s[headLen]) {
		headLen--
	}
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	head := s[:headLen]
	tail := s[tailStart:]
	kept := headLen + (len(s) - tailStart)
	attrs := map[string]string{
		"total_bytes": strconv.Itoa(len(s)),
		"kept_bytes":  strconv.Itoa(kept),
	}
	if logPath != "" {
		attrs["log_path"] = logPath
	}
	notice := FormatControlEventAttrs("truncated", "bash", attrs, fmt.Sprintf("omitted %d bytes from middle", tailStart-headLen))
	return head + "\n" + notice + "\n" + tail
}

type bashJob struct {
	id         string
	cmd        *exec.Cmd
	logPath    string
	logFile    *os.File
	startedAt  time.Time
	done       chan struct{}
	mu         sync.Mutex
	buf        bytes.Buffer
	readCursor int
	exited     bool
	exitCode   int
	waitErr    error
	onProgress func(string)
}

func (j *bashJob) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	j.mu.Lock()
	j.buf.Write(p)
	if j.logFile != nil {
		_, _ = j.logFile.Write(p)
	}
	cb := j.onProgress
	j.mu.Unlock()
	if cb != nil {
		cb(string(p))
	}
	return len(p), nil
}

func (j *bashJob) setProgress(cb func(string)) {
	j.mu.Lock()
	j.onProgress = cb
	j.mu.Unlock()
}

func (j *bashJob) readDelta() (delta string, exited bool, exitCode int, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	b := j.buf.Bytes()
	if j.readCursor < len(b) {
		delta = string(b[j.readCursor:])
		j.readCursor = len(b)
	}
	return delta, j.exited, j.exitCode, j.waitErr
}

type bashJobManager struct {
	mu     sync.Mutex
	dir    string
	nextID int
	jobs   map[string]*bashJob
	closed bool
}

func newBashJobManager() *bashJobManager {
	return &bashJobManager{jobs: make(map[string]*bashJob)}
}

func (m *bashJobManager) ensureDirLocked() string {
	if m.dir == "" {
		if d, err := os.MkdirTemp("", "relay-bash-jobs-*"); err == nil {
			m.dir = d
		}
	}
	return m.dir
}

func (m *bashJobManager) closeAll() {
	m.mu.Lock()
	m.closed = true
	jobs := make([]*bashJob, 0, len(m.jobs))
	for _, j := range m.jobs {
		jobs = append(jobs, j)
	}
	m.jobs = make(map[string]*bashJob)
	dir := m.dir
	m.dir = ""
	m.mu.Unlock()

	for _, j := range jobs {
		procutil.KillGroup(j.cmd)
		select {
		case <-j.done:
		case <-time.After(300 * time.Millisecond):
		}
		j.mu.Lock()
		if j.logFile != nil {
			_ = j.logFile.Close()
			j.logFile = nil
		}
		j.mu.Unlock()
	}
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

func (m *bashJobManager) start(cmdStr, workDir string, onProgress func(string)) (*bashJob, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, fmt.Errorf("registry closed")
	}
	m.nextID++
	id := fmt.Sprintf("j%d", m.nextID)
	dir := m.ensureDirLocked()
	var logPath string
	var logFile *os.File
	if dir != "" {
		logPath = filepath.Join(dir, id+".log")
		logFile, _ = os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	}

	cmd := exec.Command("sh", "-c", cmdStr)
	if workDir != "" {
		cmd.Dir = workDir
	}
	procutil.SetGroup(cmd)

	job := &bashJob{
		id:         id,
		cmd:        cmd,
		logPath:    logPath,
		logFile:    logFile,
		startedAt:  time.Now(),
		done:       make(chan struct{}),
		onProgress: onProgress,
	}
	cmd.Stdout = job
	cmd.Stderr = job
	if err := cmd.Start(); err != nil {
		if logFile != nil {
			_ = logFile.Close()
		}
		m.mu.Unlock()
		return nil, err
	}
	m.jobs[id] = job
	m.mu.Unlock()

	go func() {
		err := cmd.Wait()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				code = -1
			}
		}
		job.mu.Lock()
		job.exited = true
		job.exitCode = code
		job.waitErr = err
		if job.logFile != nil {
			_ = job.logFile.Close()
			job.logFile = nil
		}
		job.mu.Unlock()
		close(job.done)
	}()
	return job, nil
}

func (m *bashJobManager) get(id string) (*bashJob, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	return j, ok
}

func (m *bashJobManager) run(ctx context.Context, defaultTimeout time.Duration, workDir string, input map[string]any, onProgress func(string)) (string, bool, error) {
	if jobID, _ := input["job_id"].(string); jobID != "" {
		return m.handleJob(ctx, defaultTimeout, jobID, input)
	}
	cmdStr, _ := input["command"].(string)
	if cmdStr == "" {
		cmdStr, _ = input["cmd"].(string)
	}
	if cmdStr == "" {
		return "missing command", true, nil
	}

	bg, _ := input["run_in_background"].(bool)
	if !bg {
		bg, _ = input["background"].(bool)
	}
	waitMs, hasWaitMs := parseIntArg(input["soft_timeout_ms"])
	if !hasWaitMs {
		waitMs, hasWaitMs = parseIntArg(input["wait_ms"])
	}
	useSoftWait := bg || hasWaitMs
	if hardMs, hasHard := parseIntArg(input["timeout_ms"]); hasHard && hardMs > 0 {
		defaultTimeout = time.Duration(hardMs) * time.Millisecond
	}

	job, err := m.start(cmdStr, workDir, onProgress)
	if err != nil {
		return err.Error(), true, nil
	}

	if bg {
		job.setProgress(nil)
		return FormatControlEventAttrs("backgrounded", "bash", map[string]string{
			"job_id":   job.id,
			"status":   "running",
			"log_path": job.logPath,
		}, ""), false, nil
	}

	waitDur := defaultTimeout
	if hasWaitMs {
		if waitMs <= 0 {
			waitMs = 1
		}
		waitDur = time.Duration(waitMs) * time.Millisecond
	}

	timer := time.NewTimer(waitDur)
	defer timer.Stop()

	select {
	case <-job.done:
		delta, _, code, waitErr := job.readDelta()
		out := truncateHeadTail(delta, defaultMaxToolOutputBytes, job.logPath)
		if waitErr != nil {
			if out == "" {
				return fmt.Sprintf("exit error (code=%d): %v", code, waitErr), true, nil
			}
			return fmt.Sprintf("%s\nexit error: %v", out, waitErr), true, nil
		}
		return out, false, nil

	case <-ctx.Done():
		procutil.KillGroup(job.cmd)
		<-job.done
		return formatControlEvent("aborted", "bash", "Execution was interrupted before completion."), true, ctx.Err()

	case <-timer.C:
		if !useSoftWait {
			procutil.KillGroup(job.cmd)
			<-job.done
			delta, _, _, _ := job.readDelta()
			msg := fmt.Sprintf("Command timed out after %v.", defaultTimeout)
			if partial := strings.TrimSpace(truncateHeadTail(delta, defaultMaxToolOutputBytes, job.logPath)); partial != "" {
				msg += "\n" + partial
			}
			return formatControlEvent("timeout", "bash", msg), true, nil
		}
		job.setProgress(nil)
		delta, _, _, _ := job.readDelta()
		elapsed := time.Since(job.startedAt).Milliseconds()
		return FormatControlEventAttrs("backgrounded", "bash", map[string]string{
			"job_id":     job.id,
			"status":     "running",
			"elapsed_ms": strconv.FormatInt(elapsed, 10),
			"log_path":   job.logPath,
		}, truncateHeadTail(delta, defaultMaxToolOutputBytes, job.logPath)), false, nil
	}
}

func (m *bashJobManager) handleJob(ctx context.Context, defaultTimeout time.Duration, jobID string, input map[string]any) (string, bool, error) {
	job, ok := m.get(jobID)
	if !ok {
		return FormatControlEventAttrs("unknown_job", "bash", map[string]string{"job_id": jobID}, fmt.Sprintf("No active or recorded bash job %q.", jobID)), true, nil
	}
	action, _ := input["action"].(string)
	if kill, _ := input["kill"].(bool); kill || strings.EqualFold(strings.TrimSpace(action), "kill") {
		procutil.KillGroup(job.cmd)
		select {
		case <-job.done:
		case <-time.After(500 * time.Millisecond):
		}
		delta, _, code, _ := job.readDelta()
		return FormatControlEventAttrs("killed", "bash", map[string]string{
			"job_id":    job.id,
			"exit_code": strconv.Itoa(code),
			"log_path":  job.logPath,
		}, truncateHeadTail(delta, defaultMaxToolOutputBytes, job.logPath)), false, nil
	}
	if waitMs, ok := parseIntArg(input["wait_ms"]); ok && waitMs > 0 {
		waitDur := time.Duration(waitMs) * time.Millisecond
		if defaultTimeout > 0 && waitDur > defaultTimeout {
			waitDur = defaultTimeout
		}
		timer := time.NewTimer(waitDur)
		select {
		case <-job.done:
			timer.Stop()
		case <-ctx.Done():
			timer.Stop()
			return formatControlEvent("aborted", "bash", "Wait interrupted."), true, ctx.Err()
		case <-timer.C:
		}
	}
	delta, exited, code, _ := job.readDelta()
	attrs := map[string]string{
		"job_id":     job.id,
		"elapsed_ms": strconv.FormatInt(time.Since(job.startedAt).Milliseconds(), 10),
		"log_path":   job.logPath,
	}
	if exited {
		attrs["status"] = "exited"
		attrs["exit_code"] = strconv.Itoa(code)
		return FormatControlEventAttrs("exited", "bash", attrs, truncateHeadTail(delta, defaultMaxToolOutputBytes, job.logPath)), code != 0, nil
	}
	attrs["status"] = "running"
	return FormatControlEventAttrs("running", "bash", attrs, truncateHeadTail(delta, defaultMaxToolOutputBytes, job.logPath)), false, nil
}

func parseIntArg(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	default:
		return 0, false
	}
}
