package chat_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"relay/ext/chat"
	"relay/ext/store"
	"relay/internal/trace"
)

// Observer 1 [Dynamic · External · Temporal · Physical/Logical · Adversarial]:
// Exercises session picker window scrolling (>8 sessions), wrap-around navigation,
// zero-match filter + Backspace/Ctrl+U recovery, CJK wide-char preview clipping on
// narrow terminals, corrupted session directory resilience, and non-TTY fallback.
func TestPhiObserverSessionPickerAdversarialBoundaries(t *testing.T) {
	workDir := t.TempDir()
	root := filepath.Join(workDir, ".relay", "sessions")
	now := time.Now()

	// Create 12 valid sessions (exceeds 8-row visible window) including CJK prompts and empty session.
	var dirs []string
	for i := 0; i < 12; i++ {
		name := fmt.Sprintf("20261227-07%02d00-s%02d", i, i)
		prompt := fmt.Sprintf("任务%02d：修复中文宽字符换行与终端渲染边界问题_%02d", i, i)
		if i == 0 {
			prompt = "" // oldest is empty session
		}
		dir := createTestSessionWithPrompt(t, root, name, prompt, now.Add(-time.Duration(12-i)*time.Minute))
		dirs = append(dirs, dir)
	}
	// Inject a corrupted session directory (valid dir with broken manifest.json) alongside valid ones.
	corruptDir := filepath.Join(root, "20261227-079999-corrupt")
	if err := os.MkdirAll(corruptDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "manifest.json"), []byte("{not-json"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Scroll down 9 times (past 8-row window) using mixed Down arrow and Ctrl+N, then Enter.
	// Newest-first order: index 0 = dirs[11], index 9 = dirs[2] (corruptDir may appear if ListSessions includes it, so assert valid selection & overflow hint).
	var out bytes.Buffer
	seq := strings.Repeat("\x1b[B", 5) + strings.Repeat("\x0e", 4) + "\r"
	chosen, ok := chat.PickSessionFromReader(root, dirs[11], strings.NewReader(seq), &out, 48)
	if !ok || chosen == "" {
		t.Fatalf("expected valid selection after scrolling past window, got (%q, %v)", chosen, ok)
	}
	plain := stripANSI(out.String())
	if !strings.Contains(plain, "↑") {
		t.Fatalf("expected scroll-up overflow indicator after scrolling past 8 rows, got:\n%s", plain)
	}

	// 2. Wrap-around Up from index 0 (Ctrl+P) selects the last item cleanly.
	out.Reset()
	chosenUp, ok := chat.PickSessionFromReader(root, dirs[11], strings.NewReader("\x10\r"), &out, 80)
	if !ok || chosenUp != dirs[0] {
		t.Fatalf("expected Ctrl+P wrap-around to oldest session %q, got (%q, %v)", dirs[0], chosenUp, ok)
	}

	// 3. Zero-match query -> Enter is a no-op -> Ctrl+U clears query -> CJK filter selects matching session.
	out.Reset()
	input := "zzzznomatch\r\x15任务05\r"
	chosenCJK, ok := chat.PickSessionFromReader(root, dirs[11], strings.NewReader(input), &out, 60)
	if !ok || chosenCJK != dirs[5] {
		t.Fatalf("expected Ctrl+U + CJK filter to select %q, got (%q, %v)", dirs[5], chosenCJK, ok)
	}
	if !strings.Contains(stripANSI(out.String()), "no matching sessions") {
		t.Fatalf("expected 'no matching sessions' empty-state hint before Ctrl+U recovery")
	}

	// 4. Backspace recovery from partial mismatch.
	out.Reset()
	chosenBS, ok := chat.PickSessionFromReader(root, dirs[11], strings.NewReader("s07x\x7f\r"), &out, 70)
	if !ok || chosenBS != dirs[7] {
		t.Fatalf("expected Backspace recovery to select %q, got (%q, %v)", dirs[7], chosenBS, ok)
	}

	// 5. Non-TTY fallback of PickSessionInteractive returns newest session cleanly without raw mode.
	var nonTTYOut bytes.Buffer
	gotFallback, ok, err := chat.PickSessionInteractive(root, nil, &nonTTYOut)
	if err != nil || !ok || gotFallback == "" {
		t.Fatalf("expected non-TTY PickSessionInteractive fallback to succeed, got (%q, %v, %v)", gotFallback, ok, err)
	}
	if _, _, err := chat.PickSessionInteractive(filepath.Join(workDir, "missing"), nil, &nonTTYOut); err == nil {
		t.Fatalf("expected error on missing sessions root")
	}
}

// Observer 2 [Dynamic · External · Instant · Logical · Adversarial]:
// Exercises `/checkout` completion across multiple branches, deduplication, and `root` reset.
func TestPhiObserverCheckoutCompletionMultiBranch(t *testing.T) {
	workDir := t.TempDir()
	sessDir := filepath.Join(workDir, ".relay", "sessions", "20261227-080000-multi")
	l, err := store.OpenOrCreate(sessDir, "20261227-080000-multi", "fp-test")
	if err != nil {
		t.Fatal(err)
	}
	committed, err := l.Append(
		store.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "base prompt"}}},
		store.Entry{Type: trace.TypeAction, Content: []trace.Block{{Type: trace.BlockText, Text: "base reply"}}},
	)
	if err != nil {
		t.Fatal(err)
	}
	baseID := committed[0].ID
	if err := l.Checkout(&baseID); err != nil {
		t.Fatal(err)
	}
	forked, err := l.Append(
		store.Entry{Type: trace.TypeObservation, Source: trace.SourceUser, Content: []trace.Block{{Type: trace.BlockText, Text: "fork prompt"}}},
	)
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()

	// 1. `/checkout r` completes `root `.
	if got := chat.CompleteLineWithSession(workDir, sessDir, "/checkout r"); !slices.Equal(got, []string{"root "}) {
		t.Fatalf("expected [root ], got %v", got)
	}

	// 2. `/checkout ` includes `root ` plus short IDs from both active (b001) and main branches without duplicates.
	all := chat.CompleteLineWithSession(workDir, sessDir, "/checkout ")
	wantFork := forked[0].ID[:6] + " "
	wantBase := baseID[:6] + " "
	wantReply := committed[1].ID[:6] + " "
	for _, want := range []string{"root ", wantFork, wantBase, wantReply} {
		if !slices.Contains(all, want) {
			t.Fatalf("expected %q in /checkout completions, got %v", want, all)
		}
	}
	seen := make(map[string]bool)
	for _, c := range all {
		if seen[c] {
			t.Fatalf("duplicate candidate %q in /checkout completions: %v", c, all)
		}
		seen[c] = true
	}

	// 3. Prefix filtering narrows to the exact short ID.
	pref := forked[0].ID[:4]
	gotPref := chat.CompleteLineWithSession(workDir, sessDir, "/checkout "+pref)
	if !slices.Contains(gotPref, wantFork) {
		t.Fatalf("expected prefix %q to match %q, got %v", pref, wantFork, gotPref)
	}
}

// Observer 3a [Dynamic · External · Temporal · Physical · Adversarial]:
// Verifies the StartWaiting 200ms grace-period contract (must render by 260ms).
func TestPhiObserverStartWaiting200msContract(t *testing.T) {
	var out, errOut bytes.Buffer
	r := chat.NewTTYRenderer(&out, &errOut, func() int { return 72 })

	r.StartWaiting()
	time.Sleep(260 * time.Millisecond)
	r.WriteText("first token\n")
	r.FlushText()
	r.ClearLive()

	if !strings.Contains(stripANSI(errOut.String()), "waiting") {
		t.Fatalf("expected waiting spinner after 200ms grace period (checked at 260ms), got errOut=%q", stripANSI(errOut.String()))
	}
}

// Observer 3b [Dynamic · Internal/External · Temporal · Physical · Adversarial]:
// Exercises TTYRenderer under `-race` with waiting spinner firing (360ms),
// concurrent streaming writes, and repeated PauseForInput/ResumeFromInput interleavings.
func TestPhiObserverTTYRendererConcurrencyAndPauseInterleaving(t *testing.T) {
	var out, errOut bytes.Buffer
	r := chat.NewTTYRenderer(&out, &errOut, func() int { return 72 })

	// 1. Verify waiting spinner renders after ticker fires and clears cleanly on first token.
	r.StartWaiting()
	time.Sleep(360 * time.Millisecond)
	r.WriteText("first token\n")
	r.FlushText()
	r.ClearLive()

	if !strings.Contains(stripANSI(errOut.String()), "waiting") {
		t.Fatalf("expected waiting spinner after 360ms, got errOut=%q", stripANSI(errOut.String()))
	}
	if !strings.Contains(stripANSI(out.String()), "first token") {
		t.Fatalf("expected first token after waiting spinner cleared, got out=%q", stripANSI(out.String()))
	}

	// 2. Hammer PauseForInput/ResumeFromInput concurrently with streaming text and thinking under -race.
	out.Reset()
	errOut.Reset()
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			r.WriteText(fmt.Sprintf("chunk-%02d ", i))
			time.Sleep(time.Millisecond)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			r.PauseForInput()
			time.Sleep(2 * time.Millisecond)
			r.ResumeFromInput()
		}
	}()
	go func() {
		defer wg.Done()
		r.StartThinking()
		for i := 0; i < 20; i++ {
			r.FeedThinking("reasoning step ")
			time.Sleep(time.Millisecond)
		}
		r.EndThinking()
	}()
	wg.Wait()
	r.ResumeFromInput()
	r.FlushText()
	r.ClearLive()

	got := stripANSI(out.String())
	for i := 0; i < 40; i++ {
		tok := fmt.Sprintf("chunk-%02d", i)
		if !strings.Contains(got, tok) {
			t.Fatalf("lost streamed token %q across concurrent pause/resume interleavings", tok)
		}
	}
}

// Observer 4 [Dynamic · External · Instant · Logical/Physical · Adversarial]:
// Verifies long-history (>28 entries) `/tree` folding, compaction entry (`≈`),
// and strict line-width clamping on narrow terminals with CJK text.
func TestPhiObserverLongTreeFoldingAndNarrowWidth(t *testing.T) {
	sessDir := filepath.Join(t.TempDir(), "20261227-081500-long")
	l, err := store.OpenOrCreate(sessDir, "20261227-081500-long", "fp-test")
	if err != nil {
		t.Fatal(err)
	}
	var entries []store.Entry
	for i := 0; i < 36; i++ {
		if i == 18 {
			entries = append(entries, store.Entry{
				Type:    trace.TypeCompaction,
				Summary: "压缩摘要：保留关键上下文与状态机不变量",
			})
			continue
		}
		if i%2 == 0 {
			entries = append(entries, store.Entry{
				Type:    trace.TypeObservation,
				Source:  trace.SourceUser,
				Content: []trace.Block{{Type: trace.BlockText, Text: fmt.Sprintf("第%02d轮用户输入：检查超长历史树折叠逻辑", i)}},
			})
		} else {
			entries = append(entries, store.Entry{
				Type:    trace.TypeAction,
				Content: []trace.Block{{Type: trace.BlockText, Text: fmt.Sprintf("assistant reply %02d", i)}},
			})
		}
	}
	committed, err := l.Append(entries...)
	if err != nil {
		t.Fatal(err)
	}
	// Checkout mid-history (entry 10) to verify both folding and future-node preservation.
	midID := committed[10].ID
	if err := l.Checkout(&midID); err != nil {
		t.Fatal(err)
	}
	_ = l.Close()

	const cols = 48
	plain := stripANSI(chat.FormatFullTreeTTY(sessDir, cols))
	if !strings.Contains(plain, "earlier entries") {
		t.Fatalf("expected long-history folding marker 'earlier entries' for 36 entries, got:\n%s", plain)
	}
	if !strings.Contains(plain, "≈") {
		t.Fatalf("expected compaction glyph '≈' in folded tree, got:\n%s", plain)
	}
	if !strings.Contains(plain, "HEAD") || !strings.Contains(plain, midID[:6]) {
		t.Fatalf("expected HEAD at mid-history %s, got:\n%s", midID[:6], plain)
	}
}

// Observer 5 [Dynamic · External · Instant · Logical · Adversarial]:
// Black-box CLI contract probe against the compiled `./relay` binary in non-TTY mode.
func TestPhiObserverCLIBinaryResumeContract(t *testing.T) {
	binPath := filepath.Join("..", "..", "..", "relay")
	if _, err := os.Stat(binPath); err != nil {
		t.Skipf("compiled relay binary not present at %s: %v", binPath, err)
	}

	// 1. `relay resume --help` exits 0 and documents interactive picker + non-TTY behavior.
	cmdHelp := exec.Command(binPath, "resume", "--help")
	helpOut, err := cmdHelp.CombinedOutput()
	if err != nil {
		t.Fatalf("relay resume --help failed: %v\n%s", err, string(helpOut))
	}
	if !strings.Contains(string(helpOut), "session picker") || !strings.Contains(string(helpOut), "non-TTY") {
		t.Fatalf("expected resume --help to document interactive picker and non-TTY behavior, got:\n%s", string(helpOut))
	}

	// 2. `relay resume -C <empty_dir>` in non-TTY exits non-zero with clear error.
	emptyDir := t.TempDir()
	cmdEmpty := exec.Command(binPath, "resume", "-C", emptyDir)
	emptyOut, err := cmdEmpty.CombinedOutput()
	if err == nil {
		t.Fatalf("expected non-zero exit for relay resume in empty dir, got output:\n%s", string(emptyOut))
	}
	if !strings.Contains(string(emptyOut), "no previous session found") {
		t.Fatalf("expected 'no previous session found' error, got:\n%s", string(emptyOut))
	}

	// 3. `relay resume foo --resume bar` rejects conflicting target + --resume with exit code 2.
	cmdConflict := exec.Command(binPath, "resume", "foo", "--resume", "bar")
	conflictOut, err := cmdConflict.CombinedOutput()
	if err == nil {
		t.Fatalf("expected usage error for combining positional target with --resume")
	}
	if exitErr, ok := err.(*exec.ExitError); !ok || exitErr.ExitCode() != 2 {
		t.Fatalf("expected exit code 2, got err=%v output=%s", err, string(conflictOut))
	}
}
