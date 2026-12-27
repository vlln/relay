package relay_acp_test

import (
	"os/exec"
	"strings"
	"testing"

	"relay/tests/testutil"
)

func TestACPApproveFlagValidationAndSymmetry(t *testing.T) {
	relayBin := testutil.BuildRelay(t)

	// Invalid --approve value must fail fast with a clear error.
	cmd := exec.Command(relayBin, "acp", "--approve", "bogus")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected error for --approve bogus, got nil; out=%s", string(out))
	}
	if !strings.Contains(string(out), "--approve:") {
		t.Fatalf("expected --approve validation error, got:\n%s", string(out))
	}

	// Valid --approve auto must start cleanly and exit 0 on immediate stdin EOF.
	okCmd := exec.Command(relayBin, "acp", "--approve", "auto", "--no-mcp")
	okCmd.Stdin = strings.NewReader("")
	if okOut, err := okCmd.CombinedOutput(); err != nil {
		t.Fatalf("expected --approve auto to exit cleanly on EOF, got err=%v out=%s", err, string(okOut))
	}
}
