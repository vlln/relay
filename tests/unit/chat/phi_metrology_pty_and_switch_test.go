package chat_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	cli "relay/ext/chat"
	"relay/ext/compiler"
	"relay/ext/store"
	"relay/internal/trace"
	"relay/tests/testutil"
)

func copyProfileToWorkDirCache(t *testing.T, srcProfDir, workDir string) (string, string) {
	t.Helper()
	prof, err := store.LoadProfile(srcProfDir)
	if err != nil {
		t.Fatalf("load profile %s: %v", srcProfDir, err)
	}
	dst := filepath.Join(workDir, ".relay", "profiles", compiler.ShortFingerprint(prof.Fingerprint))
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(srcProfDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(srcProfDir, ent.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, ent.Name()), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dst, prof.Fingerprint
}

func seedOfflineSession(t *testing.T, sessionsRoot, name, fp, userPrompt string, modTime time.Time) string {
	t.Helper()
	dir := filepath.Join(sessionsRoot, name)
	l, err := store.OpenOrCreate(dir, name, fp)
	if err != nil {
		t.Fatal(err)
	}
	if userPrompt != "" {
		if _, err := l.Append(
			store.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: userPrompt}}},
			store.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockText, Text: "seeded reply"}}},
		); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(dir, modTime, modTime)
	return dir
}

// Observer 6 [Dynamic · Internal/External · Temporal · Physical/Logical · Adversarial]:
// Verifies session_switch.go offline: OS exclusive lock rollback on /resume failure,
// profileDirForFingerprint lookup, successful /resume switch, and /new fresh session.
func TestPhiObserverSessionSwitchLockRollbackAndFingerprint(t *testing.T) {
	bin := testutil.BuildRelay(t)
	t.Setenv("TEST_KEY", "test-key")

	workDir := t.TempDir()
	srcProf := testutil.WriteCLITestProfile(t, "")
	cachedProf, fp := copyProfileToWorkDirCache(t, srcProf, workDir)

	sessionsRoot := filepath.Join(workDir, ".relay", "sessions")
	now := time.Now()
	alphaDir := seedOfflineSession(t, sessionsRoot, "20261227-060000-alpha", fp, "alpha task", now.Add(-10*time.Minute))
	betaDir := seedOfflineSession(t, sessionsRoot, "20261227-070000-beta", fp, "beta task", now.Add(-2*time.Minute))

	// Hold an OS exclusive lock on betaDir while RunChat tries to `/resume 20261227-070000-beta`.
	lockHolder, err := store.OpenOrCreate(betaDir, "20261227-070000-beta", fp)
	if err != nil {
		t.Fatalf("acquire lock on betaDir: %v", err)
	}

	var out, errOut bytes.Buffer
	err = cli.RunChat(cli.ChatConfig{
		BinaryPath: bin,
		ProfileDir: cachedProf,
		SessionDir: alphaDir,
		WorkDir:    workDir,
		NoMCP:      true,
		In:         strings.NewReader("/resume 20261227-070000-beta\n/status\n/quit\n"),
		Out:        &out,
		ErrOut:     &errOut,
	})
	_ = lockHolder.Close()
	if err != nil {
		t.Fatalf("RunChat failed during locked-session rollback test: %v\nstderr=%s", err, errOut.String())
	}
	if !strings.Contains(errOut.String(), "stayed on current session") {
		t.Fatalf("expected rollback notice on locked target session, got stderr:\n%s", errOut.String())
	}
	if !strings.Contains(out.String(), "session=20261227-060000-alpha") {
		t.Fatalf("expected REPL to stay usable on alpha after rollback, got stdout:\n%s", out.String())
	}

	// After releasing the lock, `/resume` switches cleanly and `/new` starts a fresh session.
	out.Reset()
	errOut.Reset()
	err = cli.RunChat(cli.ChatConfig{
		BinaryPath: bin,
		ProfileDir: cachedProf,
		SessionDir: alphaDir,
		WorkDir:    workDir,
		NoMCP:      true,
		In:         strings.NewReader("/resume 20261227-070000-beta\n/status\n/new\n/status\n/quit\n"),
		Out:        &out,
		ErrOut:     &errOut,
	})
	if err != nil {
		t.Fatalf("RunChat failed on /resume + /new: %v\nstderr=%s", err, errOut.String())
	}
	gotOut := out.String()
	if !strings.Contains(gotOut, "[resume] switched session=20261227-070000-beta") {
		t.Fatalf("expected successful switch to beta, got:\n%s\nstderr=%s", gotOut, errOut.String())
	}
	if !strings.Contains(gotOut, "[new] new session=") {
		t.Fatalf("expected /new fresh session notice, got:\n%s", gotOut)
	}
}

type ptyScriptStep struct {
	WaitFor string  `json:"wait_for,omitempty"`
	Send    string  `json:"send,omitempty"`
	SleepMS int     `json:"sleep_ms,omitempty"`
	Timeout float64 `json:"timeout,omitempty"`
}

func runPTYSession(t *testing.T, workDir string, env []string, argv []string, cols, rows int, steps []ptyScriptStep) (string, int) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("PTY test requires POSIX pty")
	}
	pyBin, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required for PTY driver")
	}
	payload, err := json.Marshal(map[string]any{
		"argv":  argv,
		"cwd":   workDir,
		"cols":  cols,
		"rows":  rows,
		"steps": steps,
	})
	if err != nil {
		t.Fatal(err)
	}
	const driver = `
import fcntl, json, os, pty, select, struct, subprocess, sys, termios, time

cfg = json.loads(sys.argv[1])
master, slave = pty.openpty()
fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", cfg["rows"], cfg["cols"], 0, 0))
proc = subprocess.Popen(
    cfg["argv"],
    cwd=cfg["cwd"],
    stdin=slave,
    stdout=slave,
    stderr=slave,
    close_fds=True,
)
os.close(slave)

buf = bytearray()
def drain(deadline):
    while time.time() < deadline:
        rem = max(0.01, min(0.05, deadline - time.time()))
        r, _, _ = select.select([master], [], [], rem)
        if not r:
            if proc.poll() is not None:
                break
            continue
        try:
            chunk = os.read(master, 4096)
            if not chunk:
                break
            buf.extend(chunk)
        except OSError:
            break

for st in cfg["steps"]:
    if st.get("wait_for"):
        needle = st["wait_for"].encode("utf-8")
        deadline = time.time() + float(st.get("timeout", 6.0))
        while needle not in buf and time.time() < deadline:
            r, _, _ = select.select([master], [], [], 0.05)
            if r:
                try:
                    chunk = os.read(master, 4096)
                    if not chunk:
                        break
                    buf.extend(chunk)
                except OSError:
                    break
            elif proc.poll() is not None:
                break
    if st.get("sleep_ms"):
        drain(time.time() + st["sleep_ms"] / 1000.0)
    if st.get("send"):
        os.write(master, st["send"].encode("utf-8"))

drain(time.time() + 5.0)
try:
    rc = proc.wait(timeout=3.0)
except subprocess.TimeoutExpired:
    proc.kill()
    rc = proc.wait()
os.close(master)
sys.stdout.buffer.write(json.dumps({"rc": rc, "out": buf.decode("utf-8", "replace")}).encode("utf-8"))
`
	cmd := exec.Command(pyBin, "-c", driver, string(payload))
	cmd.Env = append(os.Environ(), env...)
	raw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("PTY driver failed: %v\nraw=%s", err, string(raw))
	}
	var res struct {
		RC  int    `json:"rc"`
		Out string `json:"out"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("decode PTY driver output: %v\nraw=%s", err, string(raw))
	}
	return res.Out, res.RC
}

// Observer 7 [Dynamic · External · Temporal · Physical · Adversarial]:
// Drives the real compiled `./relay chat` binary inside a POSIX PTY (60x24) to verify
// raw-mode termios lifecycle, bracketed paste (>8 lines) folding to `[pasted N lines]`,
// multiline input (`\` + Enter and Shift+Enter CSI u) with CJK wide chars, and clean exit.
func TestPhiObserverRealPTYLineEditMultilineAndPaste(t *testing.T) {
	bin := testutil.BuildRelay(t)
	workDir := t.TempDir()
	srcProf := testutil.WriteCLITestProfile(t, "")
	cachedProf, fp := copyProfileToWorkDirCache(t, srcProf, workDir)
	sessDir := seedOfflineSession(t, filepath.Join(workDir, ".relay", "sessions"), "20261227-080000-pty", fp, "", time.Now())

	paste10 := "\x1b[200~" + strings.Join([]string{"L1", "L2", "L3", "L4", "L5", "L6", "L7", "L8", "L9", "L10"}, "\n") + "\x1b[201~"
	out, rc := runPTYSession(
		t,
		workDir,
		[]string{"TEST_KEY=test-key", "TERM=xterm-256color"},
		[]string{bin, "chat", "--no-mcp", "--profile", cachedProf, "--session", sessDir, "-C", workDir},
		60, 24,
		[]ptyScriptStep{
			{WaitFor: "relay", Timeout: 5},
			{SleepMS: 120, Send: paste10},
			{WaitFor: "[pasted 10 lines]", Timeout: 3},
			{SleepMS: 80, Send: "\x15"}, // Ctrl+U clear
			{SleepMS: 80, Send: "hello \\\r中文宽字符\x1b[13;2u第三行"},
			{SleepMS: 120, Send: "\x15\x15\x15"}, // clear multiline buffer
			{SleepMS: 80, Send: "/quit\r"},
		},
	)
	if rc != 0 {
		t.Fatalf("expected PTY relay chat exit 0, got rc=%d\nout=%s", rc, stripANSI(out))
	}
	if !strings.Contains(out, "\x1b[?2004h") || !strings.Contains(out, "\x1b[?2004l") {
		t.Fatalf("expected bracketed paste enable (?2004h) and clean restore (?2004l) in PTY output")
	}
	plain := stripANSI(out)
	if !strings.Contains(plain, "[pasted 10 lines]") {
		t.Fatalf("expected 10-line bracketed paste to fold to '[pasted 10 lines]', got:\n%s", plain)
	}
	if !strings.Contains(plain, "中文宽字符") {
		t.Fatalf("expected CJK multiline continuation to render in PTY, got:\n%s", plain)
	}
}

// Observer 8 [Dynamic · External · Temporal · Physical · Adversarial]:
// Drives real compiled `./relay` in a POSIX PTY to verify:
//  1. REPL `/resume` opens the inline picker, switches live to the selected session, and
//     hands stdin cleanly back via `readCtrl` so subsequent `/status` & `/quit` work.
//  2. CLI `relay resume` (no target, real TTY) opens the picker and exits 0 cleanly on Esc.
func TestPhiObserverRealPTYResumePickerAndReadCtrlHandoff(t *testing.T) {
	bin := testutil.BuildRelay(t)
	workDir := t.TempDir()
	srcProf := testutil.WriteCLITestProfile(t, "")
	cachedProf, fp := copyProfileToWorkDirCache(t, srcProf, workDir)
	sessionsRoot := filepath.Join(workDir, ".relay", "sessions")
	now := time.Now()
	sOld := seedOfflineSession(t, sessionsRoot, "20261227-060000-old", fp, "old prompt", now.Add(-15*time.Minute))
	_ = seedOfflineSession(t, sessionsRoot, "20261227-070000-new", fp, "newest prompt", now.Add(-1*time.Minute))

	// Part A: Start REPL on sOld, open `/resume` picker, press Enter to pick #1 (sNew),
	// then run `/status` to prove `readCtrl` returned stdin exclusively to lineEditor.
	outA, rcA := runPTYSession(
		t,
		workDir,
		[]string{"TEST_KEY=test-key", "TERM=xterm-256color"},
		[]string{bin, "chat", "--no-mcp", "--profile", cachedProf, "--session", sOld, "-C", workDir},
		80, 24,
		[]ptyScriptStep{
			{WaitFor: "relay", Timeout: 5},
			{SleepMS: 120, Send: "/resume\r"},
			{WaitFor: "newest prompt", Timeout: 3},
			{SleepMS: 80, Send: "\r"},
			{WaitFor: "resumed", Timeout: 4},
			{SleepMS: 120, Send: "/status\r"},
			{WaitFor: "20261227-070000-new", Timeout: 3},
			{SleepMS: 80, Send: "/quit\r"},
		},
	)
	plainA := stripANSI(outA)
	if rcA != 0 {
		t.Fatalf("Part A PTY exit=%d (expected 0)\nout:\n%s", rcA, plainA)
	}
	if !strings.Contains(plainA, "resumed") || !strings.Contains(plainA, "20261227-070000-new") {
		t.Fatalf("expected live /resume picker switch + /status confirmation, got:\n%s", plainA)
	}

	// Part B: CLI `relay resume -C <workDir>` opens interactive picker and exits 0 cleanly on Esc.
	outB, rcB := runPTYSession(
		t,
		workDir,
		[]string{"TEST_KEY=test-key", "TERM=xterm-256color"},
		[]string{bin, "resume", "--no-mcp", "-C", workDir},
		80, 24,
		[]ptyScriptStep{
			{WaitFor: "newest prompt", Timeout: 4},
			{SleepMS: 80, Send: "\x1b"},
		},
	)
	if rcB != 0 {
		t.Fatalf("Part B CLI relay resume Esc expected exit 0, got rc=%d\nout:\n%s", rcB, stripANSI(outB))
	}
	if !strings.Contains(stripANSI(outB), "newest prompt") {
		t.Fatalf("expected CLI relay resume to render interactive picker, got:\n%s", stripANSI(outB))
	}
}
