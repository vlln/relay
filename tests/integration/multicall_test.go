package integration_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"relay/tests/testutil"
)

func TestBusyBoxMulticallDispatch(t *testing.T) {
	relayBin := testutil.BuildRelay(t)

	// 1. Explicit `relay _ext <applet> --list-tools` without symlinks.
	for _, applet := range []string{"relay-tool-fs", "relay-tool-shell", "relay-tool-pty", "relay-tool-web", "relay-tool-subagent"} {
		out, err := exec.Command(relayBin, "_ext", applet, "--list-tools").CombinedOutput()
		if err != nil {
			t.Fatalf("relay _ext %s --list-tools failed: %v\n%s", applet, err, string(out))
		}
		var decls []map[string]any
		if err := json.Unmarshal(out, &decls); err != nil || len(decls) == 0 {
			t.Fatalf("relay _ext %s returned invalid tool list: err=%v out=%s", applet, err, string(out))
		}
	}

	// 2. BusyBox argv[0] symlink dispatch (`relay-tool-fs -> relay`).
	// Windows needs the .exe suffix on the link too, otherwise CreateProcess
	// cannot launch it; the applet name check still compares argv[0] above it.
	symDir := t.TempDir()
	fsLink := filepath.Join(symDir, testutil.ExeName("relay-tool-fs"))
	if err := os.Symlink(relayBin, fsLink); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	out, err := exec.Command(fsLink, "--list-tools").CombinedOutput()
	if err != nil {
		t.Fatalf("symlink relay-tool-fs --list-tools failed: %v\n%s", err, string(out))
	}
	var decls []map[string]any
	if err := json.Unmarshal(out, &decls); err != nil || len(decls) == 0 {
		t.Fatalf("symlink relay-tool-fs returned invalid tool list: err=%v out=%s", err, string(out))
	}
}
