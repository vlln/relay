// Package runtime provides foreground process tracking for signal routing and
// the KernelTurnContext that manages signal handlers during a turn's lifecycle.
package runtime

import (
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
)

// ForegroundTracker is a global tracker for the currently-running foreground child process.
// It is used to route SIGINT to the correct process group.
type foregroundTracker struct {
	mu                      sync.Mutex
	foregroundPID           int
	lastInterruptTargetPID  int
	hasInterruptTarget      bool
}

var tracker = &foregroundTracker{}

// ForegroundTracker exposes the global tracker's methods.
var ForegroundTracker = foregroundTrackerAPI{}

type foregroundTrackerAPI struct{}

func (foregroundTrackerAPI) Set(pid int) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	tracker.foregroundPID = pid
}

func (foregroundTrackerAPI) Clear() {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	tracker.foregroundPID = 0
}

func (foregroundTrackerAPI) Get() int {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	return tracker.foregroundPID
}

func (foregroundTrackerAPI) RecordInterruptTarget(pid int) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	tracker.lastInterruptTargetPID = pid
	tracker.hasInterruptTarget = true
}

func (foregroundTrackerAPI) ConsumeInterruptTarget() (int, bool) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if !tracker.hasInterruptTarget {
		return 0, false
	}
	pid := tracker.lastInterruptTargetPID
	tracker.lastInterruptTargetPID = 0
	tracker.hasInterruptTarget = false
	return pid, true
}

// KernelTurnContext manages signal handling for the duration of a turn.
// It installs a SIGINT handler that forwards the signal to the foreground process group,
// then restores the original handler on exit.
type KernelTurnContext struct {
	originalSigint chan os.Signal
	signalCh       chan os.Signal
	done           chan struct{}
	interrupted    atomic.Bool
}

// Begin installs the SIGINT handler. Returns the context for use with defer End().
func Begin() *KernelTurnContext {
	ktc := &KernelTurnContext{
		signalCh: make(chan os.Signal, 1),
		done:     make(chan struct{}),
	}

	// Start a goroutine that listens for SIGINT and forwards it
	go func() {
		signal.Notify(ktc.signalCh, syscall.SIGINT)
		defer signal.Stop(ktc.signalCh)
		for {
			select {
			case <-ktc.signalCh:
				pid := ForegroundTracker.Get()
				ForegroundTracker.RecordInterruptTarget(pid)
				if pid > 0 {
					// Route SIGINT to the foreground process group
					pgid, err := syscall.Getpgid(pid)
					if err == nil {
						syscall.Kill(-pgid, syscall.SIGINT)
					}
				}
				ktc.interrupted.Store(true)
				os.Exit(130)
			case <-ktc.done:
				return
			}
		}
	}()

	return ktc
}

// End restores the original SIGINT handler and cleans up foreground tracking.
// It reports whether an interrupt was received during the turn.
func (ktc *KernelTurnContext) End() bool {
	close(ktc.done)
	ForegroundTracker.Clear()
	ForegroundTracker.RecordInterruptTarget(0)
	return ktc.interrupted.Load()
}