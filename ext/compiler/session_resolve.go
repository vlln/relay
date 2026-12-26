package compiler

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ResolveSessionSelection selects a session from items (typically ListSessions output,
// sorted newest-first) by 1-based index matching the printed list, exact session
// directory name, unique name prefix, or (fallback) unique name substring.
func ResolveSessionSelection(items []SessionInfo, arg string) (string, error) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return "", fmt.Errorf("session name or number is required")
	}
	if isASCIIDigits(arg) {
		n, err := strconv.Atoi(arg)
		if err != nil {
			return "", fmt.Errorf("invalid session number %q", arg)
		}
		if n < 1 || n > len(items) {
			return "", fmt.Errorf("index %d out of range (1-%d)", n, len(items))
		}
		return items[n-1].Path, nil
	}
	var prefixMatches []SessionInfo
	for _, it := range items {
		if it.Name == arg {
			return it.Path, nil
		}
		if strings.HasPrefix(it.Name, arg) {
			prefixMatches = append(prefixMatches, it)
		}
	}
	if len(prefixMatches) == 1 {
		return prefixMatches[0].Path, nil
	}
	if len(prefixMatches) > 1 {
		return "", fmt.Errorf("ambiguous prefix %q matches %d sessions (pick by number)", arg, len(prefixMatches))
	}
	var substrMatches []SessionInfo
	for _, it := range items {
		if strings.Contains(it.Name, arg) {
			substrMatches = append(substrMatches, it)
		}
	}
	if len(substrMatches) == 1 {
		return substrMatches[0].Path, nil
	}
	if len(substrMatches) > 1 {
		return "", fmt.Errorf("ambiguous name fragment %q matches %d sessions (pick by number or exact name)", arg, len(substrMatches))
	}
	return "", fmt.Errorf("no session matching %q", arg)
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isPathLikeSessionArg(arg string) bool {
	return filepath.IsAbs(arg) ||
		arg == "." || arg == ".." ||
		strings.HasPrefix(arg, "./") || strings.HasPrefix(arg, "../") ||
		strings.ContainsRune(arg, '/') || strings.ContainsRune(arg, '\\')
}

func isExistingSessionDir(dir string) bool {
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return false
	}
	if st, err := os.Stat(filepath.Join(dir, "manifest.json")); err == nil && !st.IsDir() {
		return true
	}
	if st, err := os.Stat(filepath.Join(dir, "records")); err == nil && st.IsDir() {
		return true
	}
	return false
}

// ResolveResumeSession resolves a --resume / `relay resume` target that must refer to an
// existing session: either a session directory path or a 1-based index, exact session
// name, or unique name prefix under sessionsRoot.
func ResolveResumeSession(sessionsRoot, target string) (string, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return "", fmt.Errorf("resume session target is required")
	}
	if isPathLikeSessionArg(target) {
		if isExistingSessionDir(target) {
			return filepath.Clean(target), nil
		}
		return "", fmt.Errorf("session directory %q does not exist or is not a session", target)
	}
	items, err := ListSessions(sessionsRoot)
	if err != nil || len(items) == 0 {
		return "", fmt.Errorf("no saved sessions found in %s", sessionsRoot)
	}
	path, err := ResolveSessionSelection(items, target)
	if err != nil {
		return "", fmt.Errorf("%v (in %s)", err, sessionsRoot)
	}
	return path, nil
}

// ResolveSessionDirArg resolves --session <arg>. Path-like arguments (and bare names that
// do not match any saved session) keep their legacy directory-path meaning for creating or
// opening a session directory. Bare numbers, exact names, and unique prefixes matching an
// existing session under sessionsRoot resolve to that session and return matchedExisting=true.
func ResolveSessionDirArg(sessionsRoot, arg string) (resolved string, matchedExisting bool, err error) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return "", false, fmt.Errorf("session argument is empty")
	}
	if !isPathLikeSessionArg(arg) {
		if items, lerr := ListSessions(sessionsRoot); lerr == nil && len(items) > 0 {
			if path, serr := ResolveSessionSelection(items, arg); serr == nil {
				return path, true, nil
			} else if !strings.HasPrefix(serr.Error(), "no session matching") {
				return "", false, serr
			}
		}
	}
	return arg, false, nil
}
