package process_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/logs"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/supervisor/runtime/process"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

func TestHelperProcess(t *testing.T) {
	var mode, readyFile, pidFile string

	for _, arg := range os.Args {
		switch {
		case arg == "MODE_EXIT_42", arg == "MODE_IGNORE_TERM", arg == "MODE_SLEEP", arg == "MODE_WRITE_ON_TERM", arg == "MODE_WRITE_AND_EXIT", arg == "MODE_WRITE_AND_WAIT":
			mode = arg
		case strings.HasPrefix(arg, "READY_FILE="):
			readyFile = strings.TrimPrefix(arg, "READY_FILE=")
		case strings.HasPrefix(arg, "PID_FILE="):
			pidFile = strings.TrimPrefix(arg, "PID_FILE=")
		}
	}

	// Report our own PID before doing anything else. This is how a test can
	// tell "the wrapper's PID" (cmd.exe / sh, tracked by the runtime) apart
	// from "the PID that actually ran the payload" — the two are only
	// guaranteed identical on unix, and only after the exec-prefix fix.
	if pidFile != "" {
		if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
			panic(fmt.Sprintf("failed to write pid file: %v", err))
		}
	}

	switch mode {
	case "MODE_EXIT_42":
		os.Exit(42)

	case "MODE_IGNORE_TERM":
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGTERM)

		// Only announce readiness AFTER Notify has taken effect. Without this,
		// the parent has no way to know when the handler is actually installed,
		// so a SIGTERM sent too early hits the default disposition (terminate)
		// instead of being intercepted — which is exactly why the escalation
		// path was flaky: the "graceful" signal was killing the process outright.
		if readyFile != "" {
			if err := os.WriteFile(readyFile, []byte("ready"), 0o644); err != nil {
				panic(fmt.Sprintf("failed to write ready file: %v", err))
			}
		}
		select {}

	case "MODE_SLEEP":
		time.Sleep(10 * time.Minute)
	case "MODE_WRITE_ON_TERM":
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGTERM)
		defer signal.Stop(sigCh)

		if readyFile != "" {
			if err := os.WriteFile(readyFile, []byte("ready"), 0o644); err != nil {
				panic(fmt.Sprintf("failed to write ready file: %v", err))
			}
		}

		<-sigCh

		if _, err := fmt.Fprintln(os.Stdout, "final-stdout-marker"); err != nil {
			panic(err)
		}

		if _, err := fmt.Fprintln(os.Stderr, "final-stderr-marker"); err != nil {
			panic(err)
		}

	case "MODE_WRITE_AND_WAIT":
		if _, err := fmt.Fprintln(os.Stdout, "start-stdout-marker"); err != nil {
			panic(fmt.Sprintf("write stdout: %v", err))
		}

		if _, err := fmt.Fprintln(os.Stderr, "start-stderr-marker"); err != nil {
			panic(fmt.Sprintf("write stderr: %v", err))
		}

		if readyFile != "" {
			if err := os.WriteFile(readyFile, []byte("ready"), 0o644); err != nil {
				panic(fmt.Sprintf("write ready file: %v", err))
			}
		}

		select {}

	case "MODE_WRITE_AND_EXIT":
		if readyFile != "" {
			if err := os.WriteFile(readyFile, []byte("ready"), 0o644); err != nil {
				panic(fmt.Sprintf("failed to write ready file: %v", err))
			}
		}

		if _, err := fmt.Fprintln(os.Stdout, "final-stdout-marker"); err != nil {
			panic(err)
		}

		if _, err := fmt.Fprintln(os.Stderr, "final-stderr-marker"); err != nil {
			panic(err)
		}

		os.Exit(0)
	}
}

func helperSpec(mode string) domain.ServiceSpec {
	return helperSpecWithArgs(mode)
}

// helperSpecWithReady builds a spec for MODE_IGNORE_TERM that writes readyFile
// once the child has registered its SIGTERM handler. Callers MUST wait on that
// file before sending any signal — see waitForHelperReady.
func helperSpecWithReady(mode, readyFile string) domain.ServiceSpec {
	return helperSpecWithArgs(mode, "READY_FILE="+readyFile)
}

func helperSpecWithArgs(mode string, extraArgs ...string) domain.ServiceSpec {
	execPath, err := os.Executable()
	if err != nil {
		panic(fmt.Sprintf("failed to get os.Executable: %v", err))
	}

	args := append([]string{mode}, extraArgs...)
	return domain.ServiceSpec{
		Name:    "test-service",
		Command: fmt.Sprintf("%q -test.run=^TestHelperProcess$ -- %s", execPath, strings.Join(args, " ")),
	}
}

// waitForHelperReady blocks until the helper process has confirmed (via
// readyFile) that its signal handler is installed, or fails the test.
// This replaces a fixed time.Sleep, which is a race by construction: no
// sleep duration is provably sufficient under CI scheduling jitter, GOMAXPROCS
// contention, or -race instrumentation overhead.
func waitForHelperReady(t *testing.T, readyFile string) {
	t.Helper()
	if !waitUntil(2*time.Second, 5*time.Millisecond, func() bool {
		_, statErr := os.Stat(readyFile)
		return statErr == nil
	}) {
		t.Fatalf("timed out waiting for helper process to install its SIGTERM handler (ready file: %s)", readyFile)
	}
}

func newSpec(cmd string) domain.ServiceSpec {
	return domain.ServiceSpec{
		Name:    "test-service",
		Command: cmd,
	}
}

type testStdio struct {
	stdio   *logs.Stdio
	session *logs.Session
	sink    *logs.MemorySink
}

func newStd(
	t *testing.T,
	service values.ServiceName,
) *testStdio {
	t.Helper()

	sink, err := logs.NewMemorySink(100)
	if err != nil {
		t.Fatal(err)
		return nil
	}

	manager, err := logs.NewManager(sink)
	if err != nil {
		t.Fatal(err)
		return nil
	}

	session, err := manager.Open(
		t.Context(),
		values.NewWorkspaceId(),
		service,
	)
	if err != nil {
		t.Fatal(err)
		return nil
	}

	return &testStdio{
		stdio:   session.Stdio,
		session: session,
		sink:    sink,
	}
}

func assertLogRecords(
	t *testing.T,
	sink *logs.MemorySink,
	expected map[logs.Stream]string,
) {
	t.Helper()

	received := make(map[logs.Stream][]string)

	// Read only records currently buffered in the sink.
	count := sink.Len()

	for range count {
		rec, err := sink.Read(t.Context())
		if err != nil {
			t.Fatalf("failed to read log record: %v", err)
		}

		if rec == nil {
			t.Fatal("received nil log record")
		}

		received[rec.Stream] = append(
			received[rec.Stream],
			string(bytes.TrimSpace(rec.Line)),
		)
	}

	for stream, expectedLine := range expected {
		found := false

		for _, actual := range received[stream] {
			if actual == expectedLine {
				found = true
				break
			}
		}

		if !found {
			t.Errorf(
				"missing expected log record for stream %v: %q; received: %q",
				stream,
				expectedLine,
				received[stream],
			)
		}
	}
}

func waitForLogRecords(
	t *testing.T,
	sink *logs.MemorySink,
	expected map[logs.Stream]string,
) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	remaining := make(map[logs.Stream]string, len(expected))
	received := make(map[logs.Stream][]string)

	for stream, line := range expected {
		remaining[stream] = line
	}

	for len(remaining) > 0 {
		rec, err := sink.Read(ctx)
		if err != nil {
			t.Fatalf(
				"failed waiting for log records: %v; missing: %v; received: %v",
				err,
				remaining,
				received,
			)
		}

		if rec == nil {
			t.Fatal("received nil log record")
		}

		line := string(bytes.TrimSpace(rec.Line))
		received[rec.Stream] = append(received[rec.Stream], line)

		if want, ok := remaining[rec.Stream]; ok && line == want {
			delete(remaining, rec.Stream)
		}
	}
}

func TestProcessRuntime_Start_Validation(t *testing.T) {
	t.Parallel()

	rt := process.NewProcessRuntime()

	t.Run("returns error on empty command", func(t *testing.T) {
		t.Parallel()

		spec := newSpec("   ")
		std := newStd(t, spec.Name)
		handle, err := rt.Start(t.Context(), spec, std.session)
		std.session.Commit(err == nil)

		if !errors.Is(err, process.ErrEmptyCommand) {
			t.Fatalf("expected ErrEmptyCommand, got: %v", err)
		}
		if handle != nil {
			t.Fatal("expected handle to be nil on error")
		}
	})

	t.Run("returns error when spec.Directory is not null and directory not exists", func(t *testing.T) {
		t.Parallel()

		spec := helperSpec("MODE_SLEEP")
		spec.Directory = "/non_existent_dir"

		std := newStd(t, spec.Name)
		handle, err := rt.Start(t.Context(), spec, std.session)
		std.session.Commit(err == nil)

		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected ErrNotExist, got: %v", err)
		}
		if handle != nil {
			t.Fatal("expected handle to be nil on error")
		}
	})

	t.Run("returns error when spec.Directory is not null and directory is file", func(t *testing.T) {
		t.Parallel()

		// Self-contained fixture: a regular file that definitely exists on every OS.
		// t.TempDir() is unique per (sub)test, so t.Parallel() is safe.
		filePath := filepath.Join(t.TempDir(), "not-a-directory")
		if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
			t.Fatalf("create fixture file: %v", err)
		}

		spec := helperSpec("MODE_SLEEP")
		spec.Directory = filePath

		std := newStd(t, spec.Name)
		handle, err := rt.Start(t.Context(), spec, std.session)
		std.session.Commit(err == nil)

		if !errors.Is(err, process.ErrDirectoryIsFile) {
			t.Fatalf("expected ErrDirectoryIsFile, got: %v", err)
		}
		if handle != nil {
			t.Fatal("expected handle to be nil on error")
		}
	})

	t.Run("returns error if context is already canceled pre-start", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		spec := helperSpec("MODE_SLEEP")
		std := newStd(t, spec.Name)
		handle, err := rt.Start(ctx, spec, std.session)
		std.session.Commit(err == nil)

		if err == nil {
			t.Fatal("expected error for pre-canceled context, got nil")
		}
		if handle != nil {
			t.Fatal("expected handle to be nil on error")
		}
	})
}

func TestProcessRuntime_Start_CapturesStdoutAndStderr(t *testing.T) {
	t.Parallel()

	rt := process.NewProcessRuntime()

	spec := helperSpec("MODE_WRITE_AND_WAIT")
	std := newStd(t, spec.Name)

	handle, err := rt.Start(t.Context(), spec, std.session)
	std.session.Commit(err == nil)

	if err != nil {
		t.Fatalf("start process: %v", err)
	}

	if handle == nil {
		t.Fatal("expected non-nil handle")
	}

	// Ensure the process is stopped even if an assertion fails.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(
			context.Background(),
			5*time.Second,
		)
		defer cancel()

		if err := handle.Stop(ctx, 0); err != nil {
			t.Errorf("stop process during cleanup: %v", err)
		}
	})

	waitForLogRecords(t, std.sink, map[logs.Stream]string{
		logs.StreamStdout: "start-stdout-marker",
		logs.StreamStderr: "start-stderr-marker",
	})
}

func TestProcessRuntime_Lifecycle_InspectAndExit(t *testing.T) {
	t.Parallel()

	rt := process.NewProcessRuntime()
	ctx := t.Context()

	spec := helperSpec("MODE_EXIT_42")
	std := newStd(t, spec.Name)
	handle, err := rt.Start(ctx, spec, std.session)
	std.session.Commit(err == nil)
	if err != nil {
		t.Fatalf("failed to start process: %v", err)
	}

	if handle.ID() == "" || handle.ID() == "0" {
		t.Errorf("expected valid PID in ID(), got: %q", handle.ID())
	}

	success := waitUntil(2*time.Second, 10*time.Millisecond, func() bool {
		st, err := handle.Inspect(ctx)
		if err != nil {
			t.Errorf("Inspect returned error: %v", err)
			return false
		}
		if !st.Alive {
			if st.ExitCode != nil && *st.ExitCode == 42 {
				return true
			}
		}
		return false
	})

	if !success {
		st, _ := handle.Inspect(ctx)
		var code int32 = -1
		if st.ExitCode != nil {
			code = *st.ExitCode
		}
		t.Fatalf("expected process to exit with code 42, got Alive=%v, ExitCode=%d", st.Alive, code)
	}

	st, err := handle.Inspect(ctx)
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if st.Metadata["runtime"] != "process" {
		t.Errorf("expected metadata runtime=process, got %s", st.Metadata["runtime"])
	}
	if st.Metadata["pid"] != handle.ID() {
		t.Errorf("expected metadata pid=%s, got %s", handle.ID(), st.Metadata["pid"])
	}
}

func TestProcessRuntime_Stop_Graceful(t *testing.T) {
	t.Parallel()

	rt := process.NewProcessRuntime()
	ctx := context.Background()

	spec := helperSpec("MODE_SLEEP")
	std := newStd(t, spec.Name)
	handle, err := rt.Start(ctx, spec, std.session)
	std.session.Commit(err == nil)
	if err != nil {
		t.Fatalf("failed to start process: %v", err)
	}

	st, err := handle.Inspect(ctx)
	if err != nil || !st.Alive {
		t.Fatalf("expected process to be alive, status: %+v, err: %v", st, err)
	}

	stopErr := handle.Stop(ctx, 1*time.Second)
	if stopErr != nil {
		t.Fatalf("Stop() returned unexpected error: %v", stopErr)
	}

	st, err = handle.Inspect(ctx)
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if st.Alive {
		t.Fatal("expected process to be stopped after Stop()")
	}
}

func TestProcessRuntime_Stop_EscalateToForceKill(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("Windows does not support trapping/ignoring SIGTERM signals")
	}

	rt := process.NewProcessRuntime()
	ctx := context.Background()

	readyFile := filepath.Join(t.TempDir(), "ready")
	spec := helperSpecWithReady("MODE_IGNORE_TERM", readyFile)
	std := newStd(t, spec.Name)
	handle, err := rt.Start(ctx, spec, std.session)
	std.session.Commit(err == nil)
	if err != nil {
		t.Fatalf("failed to start process: %v", err)
	}

	waitForHelperReady(t, readyFile)

	start := time.Now()
	gracePeriod := 100 * time.Millisecond
	err = handle.Stop(ctx, gracePeriod)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("Stop() returned unexpected error: %v", err)
	}

	if elapsed < gracePeriod {
		t.Errorf("expected Stop() to wait at least %v for grace period, took %v", gracePeriod, elapsed)
	}

	st, inspectErr := handle.Inspect(ctx)
	if inspectErr != nil || st.Alive {
		t.Fatalf("expected process to be killed by SIGKILL, status: %+v", st)
	}
}

func TestProcessRuntime_Stop_ParentContextCanceled(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("Windows does not support graceful SIGTERM grace periods")
	}

	rt := process.NewProcessRuntime()

	readyFile := filepath.Join(t.TempDir(), "ready")
	spec := helperSpecWithReady("MODE_IGNORE_TERM", readyFile)
	ctx, cancel := context.WithCancel(context.Background())

	std := newStd(t, spec.Name)
	handle, err := rt.Start(ctx, spec, std.session)
	std.session.Commit(err == nil)
	if err != nil {
		t.Fatalf("failed to start process: %v", err)
	}

	waitForHelperReady(t, readyFile)

	errCh := make(chan error, 1)
	go func() {
		errCh <- handle.Stop(ctx, 5*time.Second)
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case stopErr := <-errCh:
		if !errors.Is(stopErr, context.Canceled) {
			t.Fatalf("expected context.Canceled error when parent ctx is canceled, got: %v", stopErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for Stop() to return after context cancellation")
	}

	_ = handle.Stop(context.Background(), 0)
}

func TestProcessRuntime_Stop_LogSessionDrained(t *testing.T) {
	t.Parallel()

	rt := process.NewProcessRuntime()
	readyFile := filepath.Join(t.TempDir(), "ready")
	spec := helperSpecWithReady("MODE_IGNORE_TERM", readyFile)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	std := newStd(t, spec.Name)

	handle, err := rt.Start(ctx, spec, std.session)
	std.session.Commit(err == nil)
	if err != nil {
		t.Fatalf("failed to start process: %v", err)
	}

	waitForHelperReady(t, readyFile)

	if err := handle.Stop(ctx, 100*time.Millisecond); err != nil {
		t.Fatalf("failed to stop process: %v", err)
	}

	select {
	case <-std.session.Drained:
		// Expected.
	case <-time.After(time.Second):
		t.Fatal("session was not drained after process termination")
	}
}

func TestProcessRuntime_Stop_GracefulTerminationFlushesRemainingOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows runtime uses forceful process termination")
	}

	t.Parallel()

	rt := process.NewProcessRuntime()

	readyFile := filepath.Join(t.TempDir(), "ready")
	spec := helperSpecWithReady("MODE_WRITE_ON_TERM", readyFile)

	ctx := t.Context()

	std := newStd(t, spec.Name)

	handle, err := rt.Start(ctx, spec, std.session)
	std.session.Commit(err == nil)

	if err != nil {
		t.Fatalf("failed to start process: %v", err)
	}

	waitForHelperReady(t, readyFile)

	if err := handle.Stop(ctx, 5*time.Second); err != nil {
		t.Fatalf("failed to stop process: %v", err)
	}

	select {
	case <-std.session.Drained:
	case <-time.After(2 * time.Second):
		t.Fatal("session was not drained after process termination")
	}

	assertLogRecords(t, std.sink, map[logs.Stream]string{
		logs.StreamStdout: "final-stdout-marker",
		logs.StreamStderr: "final-stderr-marker",
	})
}

func TestProcessRuntime_Stop_LogSessionDrainsOutputAfterForcefulTermination(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific forceful termination test")
	}

	t.Parallel()

	rt := process.NewProcessRuntime()

	readyFile := filepath.Join(t.TempDir(), "ready")
	spec := helperSpecWithReady("MODE_WRITE_AND_WAIT", readyFile)

	ctx := t.Context()
	std := newStd(t, spec.Name)

	handle, err := rt.Start(ctx, spec, std.session)
	std.session.Commit(err == nil)

	if err != nil {
		t.Fatalf("failed to start process: %v", err)
	}

	waitForHelperReady(t, readyFile)

	if err := handle.Stop(ctx, 5*time.Second); err != nil {
		t.Fatalf("failed to stop process: %v", err)
	}

	select {
	case <-std.session.Drained:
	case <-time.After(2 * time.Second):
		t.Fatal("session was not drained after process termination")
	}

	assertLogRecords(t, std.sink, map[logs.Stream]string{
		logs.StreamStdout: "start-stdout-marker",
		logs.StreamStderr: "start-stderr-marker",
	})
}

func TestProcessRuntime_NaturalExit_LogSessionDrained(t *testing.T) {
	t.Parallel()

	rt := process.NewProcessRuntime()

	readyFile := filepath.Join(t.TempDir(), "ready")
	spec := helperSpecWithReady("MODE_WRITE_AND_EXIT", readyFile)

	ctx := t.Context()

	std := newStd(t, spec.Name)

	handle, err := rt.Start(ctx, spec, std.session)
	std.session.Commit(err == nil)

	if err != nil {
		t.Fatalf("failed to start process: %v", err)
	}

	waitForHelperReady(t, readyFile)

	select {
	case <-std.session.Drained:
	case <-time.After(3 * time.Second):
		t.Fatal("session was not drained after natural process exit")
	}

	exited := waitUntil(
		2*time.Second,
		10*time.Millisecond,
		func() bool {
			status, err := handle.Inspect(ctx)
			if err != nil {
				t.Errorf("Inspect() error = %v", err)
				return false
			}

			return !status.Alive &&
				status.ExitCode != nil &&
				*status.ExitCode == 0
		},
	)

	if !exited {
		status, _ := handle.Inspect(ctx)
		t.Fatalf(
			"expected natural exit with code 0, got %+v",
			status,
		)
	}

	assertLogRecords(t, std.sink, map[logs.Stream]string{
		logs.StreamStdout: "final-stdout-marker",
		logs.StreamStderr: "final-stderr-marker",
	})

	// Stop on an already exited process should remain safe.
	if err := handle.Stop(ctx, 0); err != nil {
		t.Fatalf("Stop on an already exited process failed: %v", err)
	}
}

type blockingSink struct {
	entered chan struct{}
	once    sync.Once
}

func newBlockingSink() *blockingSink {
	return &blockingSink{
		entered: make(chan struct{}),
	}
}

func (s *blockingSink) Publish(
	ctx context.Context,
	rec *logs.LogRecord,
) error {
	if rec == nil {
		return logs.ErrNilRecord
	}

	s.once.Do(func() {
		close(s.entered)
	})

	<-ctx.Done()
	return ctx.Err()
}

func TestProcessRuntime_DrainLogs_TimeoutForceClosesSession(t *testing.T) {
	t.Parallel()

	rt := process.NewProcessRuntime()

	readyFile := filepath.Join(t.TempDir(), "ready")
	spec := helperSpecWithReady("MODE_WRITE_AND_EXIT", readyFile)

	sink := newBlockingSink()

	manager, err := logs.NewManager(sink)
	if err != nil {
		t.Fatalf("failed to create log manager: %v", err)
	}

	session, err := manager.Open(
		t.Context(),
		values.NewWorkspaceId(),
		spec.Name,
	)
	if err != nil {
		t.Fatalf("failed to open log session: %v", err)
	}

	handle, err := rt.Start(t.Context(), spec, session)
	session.Commit(err == nil)

	if err != nil {
		t.Fatalf("failed to start process: %v", err)
	}

	waitForHelperReady(t, readyFile)

	select {
	case <-sink.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("sink.Publish was never called")
	}

	err = handle.DrainLogs()
	if err == nil {
		t.Fatal("expected drain timeout error")
	}

	select {
	case <-session.Drained:
	case <-time.After(time.Second):
		t.Fatal("session was not drained after ForceClose")
	}
}

func TestProcessRuntime_DrainLogs_ConcurrentCalls(t *testing.T) {
	t.Parallel()

	rt := process.NewProcessRuntime()

	readyFile := filepath.Join(t.TempDir(), "ready")
	spec := helperSpecWithReady("MODE_WRITE_AND_EXIT", readyFile)

	sink := newBlockingSink()

	manager, err := logs.NewManager(sink)
	if err != nil {
		t.Fatalf("failed to create log manager: %v", err)
	}

	session, err := manager.Open(
		t.Context(),
		values.NewWorkspaceId(),
		spec.Name,
	)
	if err != nil {
		t.Fatalf("failed to open log session: %v", err)
	}

	handle, err := rt.Start(t.Context(), spec, session)
	session.Commit(err == nil)

	if err != nil {
		t.Fatalf("failed to start process: %v", err)
	}

	waitForHelperReady(t, readyFile)

	select {
	case <-sink.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("sink.Publish was never called")
	}

	const callers = 10

	var wg sync.WaitGroup
	errs := make([]error, callers)

	for i := range callers {
		wg.Add(1)

		go func(i int) {
			defer wg.Done()
			errs[i] = handle.DrainLogs()
		}(i)
	}

	done := make(chan struct{})

	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("concurrent DrainLogs calls did not finish")
	}

	for i, err := range errs {
		if err == nil {
			t.Errorf("caller %d: expected drain timeout error", i)
		}
	}

	select {
	case <-session.Drained:
	default:
		t.Fatal("session was not drained")
	}
}

func TestProcessRuntime_Stop_ConcurrentAfterNaturalExit(t *testing.T) {
	t.Parallel()

	rt := process.NewProcessRuntime()

	readyFile := filepath.Join(t.TempDir(), "ready")
	spec := helperSpecWithReady("MODE_WRITE_AND_EXIT", readyFile)

	std := newStd(t, spec.Name)

	handle, err := rt.Start(t.Context(), spec, std.session)
	std.session.Commit(err == nil)

	if err != nil {
		t.Fatalf("failed to start process: %v", err)
	}

	waitForHelperReady(t, readyFile)

	exited := waitUntil(
		2*time.Second,
		5*time.Millisecond,
		func() bool {
			status, err := handle.Inspect(t.Context())
			if err != nil {
				return false
			}

			return !status.Alive
		},
	)

	if !exited {
		t.Fatal("process did not exit naturally")
	}

	const callers = 10

	var wg sync.WaitGroup
	errs := make([]error, callers)

	for i := range callers {
		wg.Add(1)

		go func(i int) {
			defer wg.Done()
			errs[i] = handle.Stop(t.Context(), time.Second)
		}(i)
	}

	done := make(chan struct{})

	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent Stop calls did not finish")
	}

	for i, err := range errs {
		if err != nil {
			t.Errorf("caller %d: Stop failed: %v", i, err)
		}
	}

	select {
	case <-std.session.Drained:
	case <-time.After(2 * time.Second):
		t.Fatal("session was not drained")
	}

	assertLogRecords(t, std.sink, map[logs.Stream]string{
		logs.StreamStdout: "final-stdout-marker",
		logs.StreamStderr: "final-stderr-marker",
	})
}

func TestProcessRuntime_Stop_IdempotencyAndConcurrency(t *testing.T) {
	t.Parallel()

	rt := process.NewProcessRuntime()
	ctx := context.Background()

	spec := helperSpec("MODE_SLEEP")
	std := newStd(t, spec.Name)
	handle, err := rt.Start(ctx, spec, std.session)
	std.session.Commit(err == nil)
	if err != nil {
		t.Fatalf("failed to start process: %v", err)
	}

	const goroutines = 10
	var wg sync.WaitGroup
	errs := make([]error, goroutines)

	wg.Add(goroutines)
	for i := range goroutines {
		go func(idx int) {
			defer wg.Done()
			errs[idx] = handle.Stop(ctx, 100*time.Millisecond)
		}(i)
	}

	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("goroutine %d returned error on Stop(): %v", i, err)
		}
	}

	if err := handle.Stop(ctx, 0); err != nil {
		t.Errorf("repeated Stop() on stopped process returned error: %v", err)
	}
}

func TestProcessRuntime_Stop_ImmediateForceKill(t *testing.T) {
	t.Parallel()

	rt := process.NewProcessRuntime()
	spec := helperSpec("MODE_SLEEP")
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

	start := time.Now()

	if err := handle.Stop(context.Background(), 0); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}

	elapsed := time.Since(start)

	if elapsed >= process.ForceKillTimeout {
		t.Errorf(
			"immediate force kill took unexpectedly long: %v",
			elapsed,
		)
	}

	status, err := handle.Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect() error = %v", err)
	}

	if status.Alive {
		t.Fatal("expected process to be terminated")
	}

	select {
	case <-std.session.Drained:
	case <-time.After(2 * time.Second):
		t.Fatal("log session was not drained")
	}
}

func TestProcessRuntime_Stop_LogDrainTimeoutDoesNotFail(t *testing.T) {
	t.Parallel()

	rt := process.NewProcessRuntime()

	readyFile := filepath.Join(t.TempDir(), "ready")
	spec := helperSpecWithReady("MODE_WRITE_AND_EXIT", readyFile)

	sink := newBlockingSink()

	manager, err := logs.NewManager(sink)
	if err != nil {
		t.Fatalf("failed to create log manager: %v", err)
	}

	session, err := manager.Open(
		t.Context(),
		values.NewWorkspaceId(),
		spec.Name,
	)
	if err != nil {
		t.Fatalf("failed to open log session: %v", err)
	}

	handle, err := rt.Start(t.Context(), spec, session)
	session.Commit(err == nil)

	if err != nil {
		t.Fatalf("failed to start process: %v", err)
	}

	t.Cleanup(func() {
		session.ForceClose()
	})

	waitForHelperReady(t, readyFile)

	select {
	case <-sink.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("sink.Publish was never called")
	}

	ctx, cancel := context.WithTimeout(
		context.Background(),
		8*time.Second,
	)
	defer cancel()

	start := time.Now()

	if err := handle.Stop(ctx, 0); err != nil {
		t.Fatalf("Stop() returned log drain error: %v", err)
	}

	if elapsed := time.Since(start); elapsed >= 7*time.Second {
		t.Fatalf("Stop() waited unexpectedly long: %v", elapsed)
	}

	status, err := handle.Inspect(ctx)
	if err != nil {
		t.Fatalf("Inspect() error: %v", err)
	}

	if status.Alive {
		t.Fatal("expected process to be terminated")
	}

	// DrainLogs remains responsible for reporting drain failures.
	if err := handle.DrainLogs(); err == nil {
		t.Fatal("expected DrainLogs() to report timeout")
	}

	select {
	case <-session.Drained:
	case <-time.After(time.Second):
		t.Fatal("session was not drained after ForceClose")
	}
}

func TestProcessRuntime_Stop_AfterNaturalExitWithDrainTimeout(t *testing.T) {
	t.Parallel()

	rt := process.NewProcessRuntime()

	readyFile := filepath.Join(t.TempDir(), "ready")
	spec := helperSpecWithReady("MODE_WRITE_AND_EXIT", readyFile)

	sink := newBlockingSink()

	manager, err := logs.NewManager(sink)
	if err != nil {
		t.Fatalf("failed to create log manager: %v", err)
	}

	session, err := manager.Open(
		t.Context(),
		values.NewWorkspaceId(),
		spec.Name,
	)
	if err != nil {
		t.Fatalf("failed to open log session: %v", err)
	}

	handle, err := rt.Start(t.Context(), spec, session)
	session.Commit(err == nil)

	if err != nil {
		t.Fatalf("failed to start process: %v", err)
	}

	t.Cleanup(func() {
		session.ForceClose()
	})

	waitForHelperReady(t, readyFile)

	select {
	case <-sink.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("sink.Publish was never called")
	}

	exited := waitUntil(
		2*time.Second,
		5*time.Millisecond,
		func() bool {
			status, err := handle.Inspect(t.Context())
			return err == nil && !status.Alive
		},
	)

	if !exited {
		t.Fatal("process did not exit naturally")
	}

	ctx, cancel := context.WithTimeout(
		context.Background(),
		8*time.Second,
	)
	defer cancel()

	if err := handle.Stop(ctx, time.Second); err != nil {
		t.Fatalf("Stop() after natural exit returned error: %v", err)
	}

	status, err := handle.Inspect(ctx)
	if err != nil {
		t.Fatalf("Inspect() error: %v", err)
	}

	if status.Alive {
		t.Fatal("expected process to remain exited")
	}

	if err := handle.DrainLogs(); err == nil {
		t.Fatal("expected DrainLogs() to report timeout")
	}

	select {
	case <-session.Drained:
	case <-time.After(time.Second):
		t.Fatal("session was not drained")
	}
}

func TestProcessRuntime_Start_NilLogSession(t *testing.T) {
	t.Parallel()

	rt := process.NewProcessRuntime()

	handle, err := rt.Start(
		context.Background(),
		helperSpec("MODE_SLEEP"),
		nil,
	)

	if !errors.Is(err, process.ErrNilLogSession) {
		t.Fatalf("expected ErrNilLogSession, got %v", err)
	}

	if handle != nil {
		t.Fatal("expected nil handle")
	}
}

func waitUntil(timeout, pollInterval time.Duration, condition func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return true
		}
		time.Sleep(pollInterval)
	}
	return condition()
}

const (
	orphanPIDFileEnv = "KNOT_ORPHAN_PID_FILE"
	// Helpers kill themselves if the test fails to: no process outlives the suite.
	orphanSafetyNet = 2 * time.Minute

	modeLeaderExit = "ORPHAN_LEADER_EXIT" // spawns child, waits for its PID report, exits
	modeLeaderWait = "ORPHAN_LEADER_WAIT" // spawns child, waits for its PID report, then idles
	modeChild      = "ORPHAN_CHILD"       // reports PID, idles
)

// TestOrphanTreeHelperProcess is a re-exec target, not a real test: it is a
// no-op unless invoked with one of the mode arguments (same convention as
// TestHelperProcess). The leader's own children inherit its stdio, so the
// tree holds the service's log pipes exactly like a real service tree does.
func TestOrphanTreeHelperProcess(t *testing.T) {
	var mode string
	for _, arg := range os.Args {
		switch arg {
		case modeLeaderExit, modeLeaderWait, modeChild:
			mode = arg
		}
	}
	if mode == "" {
		return
	}

	pidFile := os.Getenv(orphanPIDFileEnv)
	if pidFile == "" {
		fmt.Fprintf(os.Stderr, "orphan helper: %s is not set\n", orphanPIDFileEnv)
		os.Exit(2)
	}

	if mode == modeChild {
		// Atomic publish: readers never observe a partially written PID.
		tmp := pidFile + ".tmp"
		if err := os.WriteFile(tmp, []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
			os.Exit(3)
		}
		if err := os.Rename(tmp, pidFile); err != nil {
			os.Exit(3)
		}
		time.Sleep(orphanSafetyNet)
		os.Exit(0)
	}

	self, err := os.Executable()
	if err != nil {
		os.Exit(4)
	}
	child := exec.Command(self, "-test.run=TestOrphanTreeHelperProcess", "--", modeChild)
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	if err := child.Start(); err != nil {
		os.Exit(5)
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		if data, err := os.ReadFile(pidFile); err == nil && len(data) > 0 {
			break
		}
		if time.Now().After(deadline) {
			os.Exit(6)
		}
		time.Sleep(10 * time.Millisecond)
	}

	if mode == modeLeaderExit {
		os.Exit(0) // the child is now an orphan
	}
	time.Sleep(orphanSafetyNet)
	os.Exit(0)
}

func orphanSpec(t *testing.T, mode, pidFile string) domain.ServiceSpec {
	t.Helper()

	execPath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return domain.ServiceSpec{
		Name: "orphan-tree",
		// %q matches helperSpecWithArgs; the unanchored -test.run pattern avoids
		// '^' which is cmd.exe's escape character on Windows.
		Command: fmt.Sprintf("%q -test.run=TestOrphanTreeHelperProcess -- %s", execPath, mode),
		Env:     map[string]string{orphanPIDFileEnv: pidFile},
	}
}

func waitForOrphanPID(t *testing.T, pidFile string) int {
	t.Helper()

	var pid int
	ok := waitUntil(15*time.Second, 10*time.Millisecond, func() bool {
		data, err := os.ReadFile(pidFile)
		if err != nil || len(data) == 0 {
			return false
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			return false
		}
		pid = n
		return true
	})
	if !ok {
		t.Fatalf("timed out waiting for the grandchild to report its pid (%s)", pidFile)
	}
	return pid
}

// killLeakedOrphan is a safety net so a failing test never leaks processes.
func killLeakedOrphan(pid int) {
	if !processAlive(pid) {
		return
	}
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}

// Invariant: a service's process tree never outlives its leader. Holds on unix
// (process-group sweep) and on Windows (Job Object).
func TestProcessRuntime_ChildrenDoNotOutliveLeader(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		mode       string
		stopLeader bool
	}{
		{name: "leader exits on its own", mode: modeLeaderExit},
		{name: "leader stopped explicitly", mode: modeLeaderWait, stopLeader: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rt := process.NewProcessRuntime()
			ctx := t.Context()

			pidFile := filepath.Join(t.TempDir(), "child.pid")
			spec := orphanSpec(t, tt.mode, pidFile)
			std := newStd(t, spec.Name)

			handle, err := rt.Start(ctx, spec, std.session)
			std.session.Commit(err == nil)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}

			// Registered first => runs last (LIFO), after the orphan is killed:
			// otherwise a leaked orphan holding the log pipes would stall the drain.
			t.Cleanup(func() {
				sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if err := handle.Stop(sctx, 0); err != nil {
					t.Errorf("cleanup Stop: %v", err)
				}
			})

			childPID := waitForOrphanPID(t, pidFile)
			t.Cleanup(func() { killLeakedOrphan(childPID) })

			if !processAlive(childPID) {
				t.Fatalf("grandchild (pid %d) is not running right after reporting its pid: test would be vacuous", childPID)
			}

			if tt.stopLeader {
				if err := handle.Stop(ctx, time.Second); err != nil {
					t.Fatalf("Stop: %v", err)
				}
			} else {
				leaderGone := waitUntil(10*time.Second, 10*time.Millisecond, func() bool {
					st, err := handle.Inspect(ctx)
					return err == nil && !st.Alive
				})
				if !leaderGone {
					t.Fatal("leader did not exit on its own")
				}
			}

			if !waitUntil(5*time.Second, 20*time.Millisecond, func() bool { return !processAlive(childPID) }) {
				t.Fatalf("grandchild (pid %d) outlived its leader: the process tree was not torn down", childPID)
			}

			// A surviving orphan keeps the write ends of the log pipes open, so a
			// leak shows up here as well as a stalled drain.
			select {
			case <-std.session.Drained:
			case <-time.After(5 * time.Second):
				t.Fatal("log session not drained: the process tree still holds the stdout/stderr pipes")
			}
		})
	}
}
