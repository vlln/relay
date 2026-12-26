package chat

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"relay/ext/compiler"
	"relay/ext/store"
)

func newSessionDir(sessionDir, tag string) string {
	name := time.Now().Format("20060102-150405.000")
	if tag != "" {
		name += "-" + tag
	}
	return filepath.Join(filepath.Dir(sessionDir), name)
}

func (s *chatSession) forkAndRestart(newProfile, newSession, newModelSpec string) (store.ForkResult, error) {
	if _, err := store.LoadProfile(newProfile); err != nil {
		return store.ForkResult{}, fmt.Errorf("invalid target profile %s: %w", newProfile, err)
	}
	forkRes, err := store.Fork(s.cfg.SessionDir, newSession, "", newProfile, true)
	if err != nil {
		return store.ForkResult{}, fmt.Errorf("fork failed: %w", err)
	}
	oldModel := s.cfg.ModelSpec
	if strings.TrimSpace(newModelSpec) != "" {
		s.cfg.ModelSpec = strings.TrimSpace(newModelSpec)
	}
	if err := s.restartSession(newProfile, newSession); err != nil {
		s.cfg.ModelSpec = oldModel
		return store.ForkResult{}, err
	}
	return forkRes, nil
}

// restartSession switches the live RPC backend to (newProfile, newSession) without copying
// history. If the target session fails to open (e.g. locked by another process), it rolls back
// to the previous session so the REPL stays usable.
func (s *chatSession) restartSession(newProfile, newSession string) error {
	oldProfile, oldSession := s.cfg.ProfileDir, s.cfg.SessionDir
	if p := s.getProc(); p != nil {
		p.Stop()
	}
	s.cfg.ProfileDir, s.cfg.SessionDir = newProfile, newSession
	resetComp := func() {
		if s.compOp != nil {
			s.compOp.stop()
		}
		s.compOp = startCompactOperator(s.cfg.CompactAtInputTokens, s.keepLast)
	}
	resetComp()
	nextProc, err := s.startSessionRPC()
	if err != nil {
		s.cfg.ProfileDir, s.cfg.SessionDir = oldProfile, oldSession
		resetComp()
		if oldProc, rerr := s.startSessionRPC(); rerr == nil {
			s.setProc(oldProc)
			s.reportStatus("idle", "", "")
		}
		return fmt.Errorf("open session %s: %w", newSession, err)
	}
	s.setProc(nextProc)
	s.reportStatus("idle", "", "")
	return nil
}

func (s *chatSession) resetSessionUsageAndTrackers() {
	s.turnMu.Lock()
	s.totalIn, s.totalOut, s.totalCacheRead, s.totalCacheWrite = 0, 0, 0, 0
	s.turnMu.Unlock()
	s.nestedAgents = compiler.NewNestedAgentsTracker(s.cfg.WorkDir)
	if ctxFiles, _ := compiler.DiscoverContextAndSkills(s.cfg.WorkDir, ""); len(ctxFiles) > 0 {
		s.nestedAgents.MarkSeen(ctxFiles...)
	}
}

// startFreshSession starts a brand-new empty session with the current profile (no history fork).
func (s *chatSession) startFreshSession(label string, clearScreen bool) error {
	newSession := filepath.Join(filepath.Dir(s.cfg.SessionDir), fmt.Sprintf("%s-%s", time.Now().Format("20060102-150405"), store.NewID()[:4]))
	if err := s.restartSession(s.cfg.ProfileDir, newSession); err != nil {
		return err
	}
	s.resetSessionUsageAndTrackers()
	if clearScreen && s.isTTY {
		fmt.Fprint(s.cfg.Out, "\x1b[2J\x1b[H")
	}
	fmt.Fprintf(s.cfg.Out, "[%s] new session=%s (fresh context)\n", label, filepath.Base(newSession))
	return nil
}

// resumeSession switches the REPL to an existing saved session selected by 1-based
// index (matching the printed list), exact directory name, or unique name prefix.
func (s *chatSession) resumeSession(arg string) {
	root := filepath.Dir(s.cfg.SessionDir)
	items, err := compiler.ListSessions(root)
	if err != nil || len(items) == 0 {
		fmt.Fprintf(s.cfg.Out, "[resume] no saved sessions in %s\n", root)
		return
	}
	targetPath, err := resolveSessionSelection(items, arg)
	if err != nil {
		fmt.Fprintf(s.cfg.ErrOut, "[resume] error: %v (run /resume to list)\n", err)
		return
	}
	curAbs, _ := filepath.Abs(s.cfg.SessionDir)
	tgtAbs, _ := filepath.Abs(targetPath)
	if curAbs == tgtAbs {
		fmt.Fprintf(s.cfg.Out, "[resume] already on session %s\n", filepath.Base(targetPath))
		return
	}

	l, err := store.Open(targetPath)
	if err != nil {
		fmt.Fprintf(s.cfg.ErrOut, "[resume] error: open target session: %v\n", err)
		return
	}
	hdr := l.Header()
	_ = l.Close()

	profDir, err := s.profileDirForFingerprint(hdr.ProfileFingerprint, targetPath)
	if err != nil {
		fmt.Fprintf(s.cfg.ErrOut, "[resume] error: %v\n", err)
		return
	}
	if err := s.restartSession(profDir, targetPath); err != nil {
		fmt.Fprintf(s.cfg.ErrOut, "[resume] error: %v (stayed on current session)\n", err)
		return
	}
	s.resetSessionUsageAndTrackers()
	fmt.Fprintf(s.cfg.Out, "[resume] switched session=%s\n", filepath.Base(targetPath))
	s.printSessionBanner()
}

func resolveSessionSelection(items []compiler.SessionInfo, arg string) (string, error) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return "", fmt.Errorf("session name or number is required")
	}
	if n, err := strconv.Atoi(arg); err == nil {
		if n < 1 || n > len(items) {
			return "", fmt.Errorf("index %d out of range (1-%d)", n, len(items))
		}
		return items[n-1].Path, nil
	}
	var matches []compiler.SessionInfo
	for _, it := range items {
		if it.Name == arg {
			return it.Path, nil
		}
		if strings.HasPrefix(it.Name, arg) {
			matches = append(matches, it)
		}
	}
	if len(matches) == 1 {
		return matches[0].Path, nil
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("ambiguous prefix %q matches %d sessions (pick by number)", arg, len(matches))
	}
	return "", fmt.Errorf("no session matching %q", arg)
}

func (s *chatSession) profileDirForFingerprint(fp, sessionDir string) (string, error) {
	if strings.TrimSpace(fp) == "" {
		return s.cfg.ProfileDir, nil
	}
	short := compiler.ShortFingerprint(fp)
	candidates := []string{
		s.cfg.ProfileDir,
		filepath.Join(s.workDirAbs(), ".relay", "profiles", short),
		filepath.Join(filepath.Dir(filepath.Dir(sessionDir)), "profiles", short),
	}
	for _, dir := range candidates {
		if prof, err := store.LoadProfile(dir); err == nil && prof.Fingerprint == fp {
			abs, _ := filepath.Abs(dir)
			return abs, nil
		}
	}
	// Scan profile cache directories in case the session was compiled with a non-standard cache name.
	profRoot := filepath.Join(s.workDirAbs(), ".relay", "profiles")
	if entries, err := filepath.Glob(filepath.Join(profRoot, "*")); err == nil {
		for _, dir := range entries {
			if prof, perr := store.LoadProfile(dir); perr == nil && prof.Fingerprint == fp {
				abs, _ := filepath.Abs(dir)
				return abs, nil
			}
		}
	}
	return "", fmt.Errorf("profile %s for session %s not found in .relay/profiles", short, filepath.Base(sessionDir))
}
