//go:build windows

package process_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/supervisor/runtime/process"
	"golang.org/x/sys/windows"
)

// helperSpecWithPID builds a spec that writes the payload's own PID to
// pidFile as soon as it starts, independent of whatever PID the runtime
// itself is tracking (cmd.exe / sh). Use with waitForHelperPID to get the
// real payload PID for out-of-band liveness checks after Stop().
func helperSpecWithPID(mode, pidFile string) domain.ServiceSpec {
	return helperSpecWithArgs(mode, "PID_FILE="+pidFile)
}

// waitForHelperPID blocks until the helper process has reported its own PID
// via pidFile, and returns it. Fails the test on timeout or malformed content.
func waitForHelperPID(t *testing.T, pidFile string) int {
	t.Helper()

	var content []byte
	if !waitUntil(2*time.Second, 5*time.Millisecond, func() bool {
		data, statErr := os.ReadFile(pidFile)
		if statErr != nil || len(data) == 0 {
			return false
		}
		content = data
		return true
	}) {
		t.Fatalf("timed out waiting for helper process to report its pid (pid file: %s)", pidFile)
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(content)))
	if err != nil {
		t.Fatalf("helper process wrote malformed pid %q: %v", content, err)
	}
	return pid
}

func TestProcessRuntime_Stop_DoesNotOrphanRealPayload(t *testing.T) {
	t.Parallel()

	rt := process.NewProcessRuntime()
	ctx := context.Background()

	pidFile := filepath.Join(t.TempDir(), "payload.pid")
	spec := helperSpecWithPID("MODE_SLEEP", pidFile)
	std := newStd(t, spec.Name)
	handle, err := rt.Start(ctx, spec, std.session)
	std.session.Commit(err == nil)
	if err != nil {
		t.Fatalf("failed to start process: %v", err)
	}

	// The PID the payload reports about itself, independent of whatever PID
	// the runtime is tracking (cmd.exe's, in the current implementation).
	payloadPID := waitForHelperPID(t, pidFile)

	if err := handle.Stop(ctx, 500*time.Millisecond); err != nil {
		t.Fatalf("Stop() returned unexpected error: %v", err)
	}

	if !waitUntil(2*time.Second, 20*time.Millisecond, func() bool {
		return !processAlive(payloadPID)
	}) {
		t.Fatalf(
			"payload process (pid %d) is still running 2s after Stop() returned successfully — "+
				"the cmd.exe wrapper was killed but its child process tree was not",
			payloadPID,
		)
	}
}

func TestProcessRuntime_Stop_ParentContextDeadlineExceeded(t *testing.T) {
	t.Parallel()

	rt := process.NewProcessRuntime()

	readyFile := filepath.Join(t.TempDir(), "ready")
	spec := helperSpecWithReady("MODE_IGNORE_TERM", readyFile)
	std := newStd(t, spec.Name)

	handle, err := rt.Start(context.Background(), spec, std.session)
	std.session.Commit(err == nil)

	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(
			context.Background(),
			5*time.Second,
		)
		defer cancel()

		if err := handle.Stop(ctx, 0); err != nil {
			t.Errorf("cleanup Stop() error = %v", err)
		}
	})

	waitForHelperReady(t, readyFile)

	// The parent deadline expires before the graceful timeout.
	ctx, cancel := context.WithTimeout(
		context.Background(),
		150*time.Millisecond,
	)
	defer cancel()

	err = handle.Stop(ctx, 5*time.Second)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf(
			"expected context.DeadlineExceeded, got %v",
			err,
		)
	}

	// Cancellation must interrupt graceful waiting, not silently
	// escalate to force kill.
	status, err := handle.Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect() error = %v", err)
	}

	if !status.Alive {
		t.Fatal("process should remain alive after interrupted graceful wait")
	}
}

// processAlive reports whether pid refers to a still-running process, using
// the same low-level Windows API os/exec itself relies on for process
// bookkeeping (no extra dependency needed for this check).
func processAlive(pid int) bool {
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		// ERROR_INVALID_PARAMETER means no process with this PID exists.
		// Any other error is indeterminate: treat it as alive (fail-safe).
		return !errors.Is(err, windows.ERROR_INVALID_PARAMETER)
	}
	defer windows.CloseHandle(handle)

	event, err := windows.WaitForSingleObject(handle, 0)
	if err != nil {
		return true
	}
	switch event {
	case windows.WAIT_OBJECT_0:
		return false
	case uint32(windows.WAIT_TIMEOUT):
		return true
	default:
		return true
	}
}
