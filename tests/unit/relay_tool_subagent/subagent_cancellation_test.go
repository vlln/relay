//go:build !windows

package relay_tool_subagent_test

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"relay/ext/runtime"
	"relay/internal/trace"
	"relay/tests/testutil"
)

func TestRelayToolSubagentCancelKillsChildProcessGroup(t *testing.T) {
	tmp := t.TempDir()
	subBin := testutil.BuildBinary(t, "ext/relay-tool-subagent")
	t.Setenv("RELAY_TOOL_SUBAGENT", subBin)

	pidFile := filepath.Join(tmp, "grandchild.pid")
	readyFile := filepath.Join(tmp, "ready")
	fakeRelay := filepath.Join(tmp, "slow-relay.sh")
	script := "#!/bin/sh\n" +
		"sleep 30 &\n" +
		"echo $! > " + strconv.Quote(pidFile) + "\n" +
		"touch " + strconv.Quote(readyFile) + "\n" +
		"wait\n"
	if err := os.WriteFile(fakeRelay, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	reg := runtime.NewRegistry()
	reg.RegisterDefaultSubagent(15*time.Second, "/tmp/unused-prof", tmp, fakeRelay)
	defer reg.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Cancel as soon as grandchild is spawned.
	go func() {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(readyFile); err == nil {
				cancel()
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		cancel()
	}()

	start := time.Now()
	res, aborted := reg.Execute(ctx, []trace.Block{{
		Type:  trace.BlockToolUse,
		ID:    "sub-cancel-1",
		Name:  "subagent",
		Input: map[string]any{"prompt": "hang forever"},
	}}, nil, nil)
	elapsed := time.Since(start)
	if elapsed > 3*time.Second {
		t.Fatalf("subagent cancellation took too long: %v", elapsed)
	}
	if !aborted && (len(res) == 0 || !res[0].IsError) {
		t.Fatalf("expected aborted or error result on cancel, got aborted=%v res=%#v", aborted, res)
	}

	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("grandchild pid file missing (script never started): %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid grandchild pid %q: %v", string(rawPID), err)
	}

	// Poll briefly for kernel teardown; on Linux containers without an immediate
	// PID 1 reaper, a killed grandchild may briefly remain as a zombie ('Z').
	dead := false
	for i := 0; i < 30; i++ {
		if err := syscall.Kill(pid, 0); err != nil {
			dead = true
			break
		}
		if stat, rerr := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat")); rerr == nil {
			if idx := strings.LastIndexByte(string(stat), ')'); idx >= 0 && idx+2 < len(stat) && stat[idx+2] == 'Z' {
				dead = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !dead {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("grandchild process %d survived subagent cancellation (process group leak)", pid)
	}
}
