package compiler_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"relay/ext/compiler"
)

func writeFakeSession(t *testing.T, root, name string, mtime time.Time, valid bool) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if valid {
		rec := filepath.Join(dir, "records")
		if err := os.MkdirAll(rec, 0o755); err != nil {
			t.Fatal(err)
		}
		// ListSessions stats manifest.json, falling back to records/.
		if err := os.Chtimes(rec, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	} else if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(dir, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestResolveSessionSelectionByIndexNameAndPrefix(t *testing.T) {
	root := t.TempDir()
	base := time.Now().Add(-time.Hour)
	s1 := writeFakeSession(t, root, "alpha-001", base, true)
	s2 := writeFakeSession(t, root, "alpha-002", base.Add(10*time.Minute), true)
	s3 := writeFakeSession(t, root, "beta-003", base.Add(20*time.Minute), true)
	writeFakeSession(t, root, "not-a-session", base.Add(30*time.Minute), false)

	items, err := compiler.ListSessions(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("expected 3 valid sessions (non-session dir ignored), got %d: %+v", len(items), items)
	}
	// ListSessions is newest-first: [beta-003, alpha-002, alpha-001].
	if items[0].Path != s3 || items[1].Path != s2 || items[2].Path != s1 {
		t.Fatalf("unexpected ListSessions order: %+v", items)
	}

	cases := []struct {
		arg  string
		want string
	}{
		{"1", s3},
		{"2", s2},
		{"3", s1},
		{" beta-003 ", s3},
		{"beta", s3},
		{"alpha-002", s2},
		{"-001", s1}, // unique substring fallback (pure numbers are indices)
	}
	for _, tc := range cases {
		got, err := compiler.ResolveSessionSelection(items, tc.arg)
		if err != nil || got != tc.want {
			t.Errorf("ResolveSessionSelection(%q) = %q, %v; want %q", tc.arg, got, err, tc.want)
		}
	}

	errCases := []struct {
		arg     string
		wantSub string
	}{
		{"", "required"},
		{"0", "out of range"},
		{"4", "out of range"},
		{"alpha", "ambiguous prefix"},
		{"does-not-exist", "no session matching"},
	}
	for _, tc := range errCases {
		_, err := compiler.ResolveSessionSelection(items, tc.arg)
		if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
			t.Errorf("ResolveSessionSelection(%q) err = %v; want substring %q", tc.arg, err, tc.wantSub)
		}
	}
}

func TestResolveResumeSessionPathsAndStrictness(t *testing.T) {
	root := t.TempDir()
	base := time.Now().Add(-time.Hour)
	s1 := writeFakeSession(t, root, "task-alpha", base, true)
	s2 := writeFakeSession(t, root, "task-beta", base.Add(time.Minute), true)
	nonSession := writeFakeSession(t, root, "plain-folder", base.Add(2*time.Minute), false)

	got, err := compiler.ResolveResumeSession(root, "task-beta")
	if err != nil || got != s2 {
		t.Fatalf("ResolveResumeSession by name = %q, %v; want %q", got, err, s2)
	}
	got, err = compiler.ResolveResumeSession(root, "1")
	if err != nil || got != s2 {
		t.Fatalf("ResolveResumeSession by index 1 = %q, %v; want %q", got, err, s2)
	}
	// Explicit path containing separator works even when outside sessionsRoot.
	otherRoot := t.TempDir()
	external := writeFakeSession(t, otherRoot, "external-sess", base, true)
	got, err = compiler.ResolveResumeSession(root, external)
	if err != nil || got != filepath.Clean(external) {
		t.Fatalf("ResolveResumeSession by external path = %q, %v; want %q", got, err, external)
	}
	// Only 2 valid sessions exist (nonSession ignored): index 1 = newest task-beta, index 2 = task-alpha.
	got, err = compiler.ResolveResumeSession(root, "2")
	if err != nil || got != s1 {
		t.Fatalf("ResolveResumeSession by index 2 = %q, %v; want %q", got, err, s1)
	}

	for _, target := range []string{"missing-name", filepath.Join(root, "no-such-dir"), nonSession, "   "} {
		if _, err := compiler.ResolveResumeSession(root, target); err == nil {
			t.Errorf("expected error resolving non-resumable target %q, got nil", target)
		}
	}
	if _, err := compiler.ResolveResumeSession(filepath.Join(root, "empty-root"), "1"); err == nil {
		t.Fatalf("expected error for empty sessionsRoot")
	}
}

func TestResolveSessionDirArgPreservesNewPathBehavior(t *testing.T) {
	root := t.TempDir()
	base := time.Now().Add(-time.Hour)
	s1 := writeFakeSession(t, root, "20261226-101010-aaaa", base, true)
	s2 := writeFakeSession(t, root, "20261226-111111-bbbb", base.Add(time.Minute), true)
	writeFakeSession(t, root, "20261226-121212-cccc", base.Add(2*time.Minute), true)

	// Legacy explicit path for a brand-new session must remain untouched (not under sessionsRoot).
	for _, pathArg := range []string{"./sess-new", "/tmp/some-new-session", filepath.Join(root, "sess-new")} {
		got, matched, err := compiler.ResolveSessionDirArg(root, pathArg)
		if err != nil || matched || got != strings.TrimSpace(pathArg) {
			t.Errorf("ResolveSessionDirArg(%q) = %q, %v, %v; want unchanged path, matched=false", pathArg, got, matched, err)
		}
	}
	// Bare unknown name keeps legacy behavior (caller treats it as a directory name).
	got, matched, err := compiler.ResolveSessionDirArg(root, "my-custom-name")
	if err != nil || matched || got != "my-custom-name" {
		t.Errorf("unknown bare name = %q, %v, %v; want my-custom-name, false, nil", got, matched, err)
	}
	// Exact name and unique prefix resolve to existing session.
	got, matched, err = compiler.ResolveSessionDirArg(root, "20261226-101010-aaaa")
	if err != nil || !matched || got != s1 {
		t.Errorf("exact session name = %q, %v, %v; want %q, true, nil", got, matched, err, s1)
	}
	got, matched, err = compiler.ResolveSessionDirArg(root, "20261226-1111")
	if err != nil || !matched || got != s2 {
		t.Errorf("unique prefix = %q, %v, %v; want %q, true, nil", got, matched, err, s2)
	}
	// Ambiguous prefix and out-of-range index fail rather than creating a weird directory.
	if _, _, err := compiler.ResolveSessionDirArg(root, "20261226"); err == nil {
		t.Errorf("expected ambiguous prefix error")
	}
	if _, _, err := compiler.ResolveSessionDirArg(root, "99"); err == nil {
		t.Errorf("expected out-of-range index error")
	}
	if _, _, err := compiler.ResolveSessionDirArg(root, "  "); err == nil {
		t.Errorf("expected empty session argument error")
	}
}
