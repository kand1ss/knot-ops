package supervisor_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/logs"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/registry"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/registry/runstate"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/supervisor"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/supervisor/runtime"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

type realOSProcessHandle struct {
	mu       sync.Mutex
	stopMu   sync.Mutex
	cmd      *exec.Cmd
	session  *logs.Session
	id       string
	exited   bool
	exitCode *int32
	done     chan struct{}
}

func startRealProcess(
	std *logs.Session,
	command string,
	args ...string,
) (*realOSProcessHandle, error) {
	cmd := exec.Command(command, args...)

	if std != nil {
		cmd.Stdout = std.Stdio.Stdout
		cmd.Stderr = std.Stdio.Stderr
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start process: %w", err)
	}

	h := &realOSProcessHandle{
		cmd:     cmd,
		session: std,
		id:      strconv.Itoa(cmd.Process.Pid),
		done:    make(chan struct{}),
	}

	go func() {
		_ = cmd.Wait()

		var code int32
		if cmd.ProcessState != nil {
			code = int32(cmd.ProcessState.ExitCode())
		}

		h.mu.Lock()
		h.exited = true
		h.exitCode = &code
		h.mu.Unlock()

		close(h.done)
	}()

	return h, nil
}

func wrapStartRealProcess(
	t *testing.T,
	std *logs.Session,
	command string,
	args ...string,
) *realOSProcessHandle {
	t.Helper()

	h, err := startRealProcess(std, command, args...)
	if err != nil {
		t.Fatal(err)
	}

	return h
}

func (h *realOSProcessHandle) ID() string { return h.id }

const testForceKillTimeout = 5 * time.Second

func (h *realOSProcessHandle) Stop(
	ctx context.Context,
	grace time.Duration,
) error {
	h.stopMu.Lock()
	defer h.stopMu.Unlock()

	// Already exited.
	select {
	case <-h.done:
		return nil
	default:
	}

	if grace > 0 {
		if err := h.cmd.Process.Signal(os.Interrupt); err != nil &&
			!errors.Is(err, os.ErrProcessDone) {
			return fmt.Errorf("send interrupt: %w", err)
		}

		gctx, cancel := context.WithTimeout(ctx, grace)

		select {
		case <-h.done:
			cancel()
			return nil

		case <-gctx.Done():
			cancel()

			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Grace expired. Escalate to Kill().
		}
	}

	if err := h.cmd.Process.Kill(); err != nil &&
		!errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("kill process: %w", err)
	}

	fctx, cancel := context.WithTimeout(ctx, testForceKillTimeout)
	defer cancel()

	select {
	case <-h.done:
		return nil

	case <-fctx.Done():
		if errors.Is(fctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf(
				"process %d did not exit after force kill",
				h.cmd.Process.Pid,
			)
		}

		return ctx.Err()
	}
}

func (h *realOSProcessHandle) Inspect(_ context.Context) (runtime.Status, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	return runtime.Status{
		Alive:    !h.exited,
		ExitCode: h.exitCode,
	}, nil
}

const logDrainTimeout = 5 * time.Second

func (h *realOSProcessHandle) DrainLogs() error {
	ctx, cancel := context.WithTimeout(
		context.Background(),
		logDrainTimeout,
	)
	defer cancel()

	select {
	case <-h.session.Drained:
		return h.session.Err()

	case <-ctx.Done():
		h.session.ForceClose()
		<-h.session.Drained

		return errors.Join(
			h.session.Err(),
		)
	}
}

func (h *realOSProcessHandle) Exited() <-chan struct{} {
	return h.done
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

func TestIntegration_Supervisor_DetectsRealProcessExit(t *testing.T) {
	t.Parallel()

	wsID := values.NewWorkspaceId()
	reg := runstate.NewInMemoryRuntimeRegistry()
	sess := newStd(t, values.ServiceName("test"))
	handle, err := startRealProcess(sess.session, "sh", "-c", "exit 42")
	sess.session.Commit(err == nil)

	if err != nil {
		t.Skipf("skipping test: system cannot execute shell command: %v", err)
	}

	sh := registry.ServiceHandle{
		Workspace: wsID,
		Service:   "short-lived-worker",
		Handle:    handle,
	}
	_ = reg.Register(sh)

	time.Sleep(50 * time.Millisecond)

	sup, err := supervisor.NewSupervisor(reg, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("Error when creating supervisor: %s", err)
	}
	ctx := t.Context()

	go sup.Run(ctx)

	select {
	case ev, ok := <-sup.Events():
		if !ok {
			t.Fatal("events channel closed unexpectedly")
		}
		if ev.Handle.Service != "short-lived-worker" {
			t.Errorf("expected service 'short-lived-worker', got %s", ev.Handle.Service)
		}
		if ev.Status != supervisor.EventExited {
			t.Errorf("expected status EventExited, got %v", ev.Status)
		}
		if ev.ExitCode == nil || *ev.ExitCode != 42 {
			t.Errorf("expected exit code 42, got %v", ev.ExitCode)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timeout waiting for Supervisor to detect exited process")
	}
}

func TestIntegration_Supervisor_KeepsRunningProcessUntilKilled(t *testing.T) {
	t.Parallel()

	wsID := values.NewWorkspaceId()
	reg := runstate.NewInMemoryRuntimeRegistry()

	sess := newStd(t, values.ServiceName("test"))
	handle, err := startRealProcess(sess.session, "sleep", "10")
	sess.session.Commit(err == nil)

	if err != nil {
		t.Skipf("skipping test: sleep command failed: %v", err)
	}
	defer func() { _ = handle.Stop(context.Background(), 0) }()

	sh := registry.ServiceHandle{
		Workspace: wsID,
		Service:   "long-running-app",
		Handle:    handle,
	}
	_ = reg.Register(sh)

	sup, err := supervisor.NewSupervisor(reg, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("Error when creating supervisor: %s", err)
	}
	ctx := t.Context()

	go sup.Run(ctx)

	select {
	case ev := <-sup.Events():
		t.Fatalf("unexpected event for alive process: %+v", ev)
	case <-time.After(100 * time.Millisecond):
		if _, exists := reg.Get(wsID, "long-running-app"); !exists {
			t.Fatal("alive process was prematurely removed from registry")
		}
	}

	if err := handle.Stop(context.Background(), 0); err != nil {
		t.Fatalf("failed to kill process: %v", err)
	}

	select {
	case ev := <-sup.Events():
		if ev.Handle.Service != "long-running-app" {
			t.Errorf("expected service 'long-running-app', got %s", ev.Handle.Service)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timeout waiting for Supervisor to handle killed process")
	}
}

func TestIntegration_Supervisor_MultipleParallelProcesses(t *testing.T) {
	t.Parallel()

	sess := newStd(t, values.ServiceName("test"))
	wsID := values.NewWorkspaceId()
	reg := runstate.NewInMemoryRuntimeRegistry()

	h1 := wrapStartRealProcess(t, sess.session, "sh", "-c", "exit 1")
	h2 := wrapStartRealProcess(t, sess.session, "sleep", "10")
	defer func() { _ = h2.Stop(context.Background(), 0) }()
	h3 := wrapStartRealProcess(t, sess.session, "sh", "-c", "exit 0")

	_ = reg.Register(registry.ServiceHandle{Workspace: wsID, Service: "p1-fail", Handle: h1})
	_ = reg.Register(registry.ServiceHandle{Workspace: wsID, Service: "p2-alive", Handle: h2})
	_ = reg.Register(registry.ServiceHandle{Workspace: wsID, Service: "p3-success", Handle: h3})

	time.Sleep(50 * time.Millisecond)

	sup, err := supervisor.NewSupervisor(reg, 15*time.Millisecond)
	sess.session.Commit(err == nil)
	if err != nil {
		t.Fatalf("Error when creating supervisor: %s", err)
	}
	ctx := t.Context()

	go sup.Run(ctx)

	exitedServices := make(map[values.ServiceName]int32)

	for i := range 2 {
		select {
		case ev := <-sup.Events():
			if ev.ExitCode != nil {
				exitedServices[ev.Handle.Service] = *ev.ExitCode
			}
		case <-time.After(1 * time.Second):
			t.Fatalf("timed out waiting for process exit events (received %d/2)", i)
		}
	}

	if code, ok := exitedServices["p1-fail"]; !ok || code != 1 {
		t.Errorf("expected p1-fail to exit with 1, got %v", code)
	}
	if code, ok := exitedServices["p3-success"]; !ok || code != 0 {
		t.Errorf("expected p3-success to exit with 0, got %v", code)
	}
}

func TestIntegration_Supervisor_DynamicProcessAddition_DetectsExit(t *testing.T) {
	t.Parallel()

	wsID := values.NewWorkspaceId()
	reg := runstate.NewInMemoryRuntimeRegistry()

	sup, err := supervisor.NewSupervisor(reg, 15*time.Millisecond)
	if err != nil {
		t.Fatalf("Error when creating supervisor: %s", err)
	}
	ctx := t.Context()

	go sup.Run(ctx)

	time.Sleep(30 * time.Millisecond)

	sess := newStd(t, values.ServiceName("test"))
	proc, err := startRealProcess(sess.session, "sh", "-c", "exit 77")
	sess.session.Commit(err == nil)
	if err != nil {
		t.Skipf("skipping test: system unable to exec process: %v", err)
	}

	sh := registry.ServiceHandle{
		Workspace: wsID,
		Service:   "dynamic-late-worker",
		Handle:    proc,
	}

	if err := reg.Register(sh); err != nil {
		t.Fatalf("failed to register handle: %v", err)
	}

	select {
	case ev, ok := <-sup.Events():
		if !ok {
			t.Fatal("events channel closed unexpectedly")
		}
		if ev.Handle.Service != "dynamic-late-worker" {
			t.Errorf("expected service 'dynamic-late-worker', got %s", ev.Handle.Service)
		}
		if ev.ExitCode == nil || *ev.ExitCode != 77 {
			t.Errorf("expected exit code 77, got %v", ev.ExitCode)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timeout waiting for Supervisor to detect dynamically registered process exit")
	}
}

func TestIntegration_Supervisor_DynamicProcessAddition_MonitorsAndReactsToTermination(t *testing.T) {
	t.Parallel()

	wsID := values.NewWorkspaceId()
	reg := runstate.NewInMemoryRuntimeRegistry()

	sup, err := supervisor.NewSupervisor(reg, 15*time.Millisecond)
	if err != nil {
		t.Fatalf("Error when creating supervisor: %s", err)
	}
	ctx := t.Context()

	go sup.Run(ctx)

	sess := newStd(t, values.ServiceName("test"))
	proc, err := startRealProcess(sess.session, "sleep", "10")
	sess.session.Commit(err == nil)
	if err != nil {
		t.Skipf("skipping test: sleep command failed: %v", err)
	}
	defer func() { _ = proc.Stop(context.Background(), 0) }()

	_ = reg.Register(registry.ServiceHandle{
		Workspace: wsID,
		Service:   "dynamic-long-running",
		Handle:    proc,
	})

	select {
	case ev := <-sup.Events():
		t.Fatalf("unexpected exit event for running dynamic process: %+v", ev)
	case <-time.After(60 * time.Millisecond):
		if _, exists := reg.Get(wsID, "dynamic-long-running"); !exists {
			t.Fatal("dynamically added running process was prematurely removed from registry")
		}
	}

	if err := proc.Stop(context.Background(), 0); err != nil {
		t.Fatalf("failed to kill process: %v", err)
	}

	select {
	case ev := <-sup.Events():
		if ev.Handle.Service != "dynamic-long-running" {
			t.Errorf("expected event for 'dynamic-long-running', got %s", ev.Handle.Service)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timeout waiting for Supervisor to process dynamic process termination")
	}
}

func TestIntegration_Supervisor_ConcurrentDynamicRegistrations(t *testing.T) {
	t.Parallel()

	wsID := values.NewWorkspaceId()
	reg := runstate.NewInMemoryRuntimeRegistry()

	sup, err := supervisor.NewSupervisor(reg, 10*time.Millisecond)
	if err != nil {
		t.Fatalf("Error when creating supervisor: %s", err)
	}
	ctx := t.Context()

	go sup.Run(ctx)

	const workerCount = 10
	var wg sync.WaitGroup
	wg.Add(workerCount)

	for i := 0; i < workerCount; i++ {
		go func(id int) {
			defer wg.Done()

			sess := newStd(t, values.ServiceName("test"))
			p, err := startRealProcess(sess.session, "sh", "-c", "exit 0")
			sess.session.Commit(err == nil)
			if err != nil {
				return
			}

			svcName := values.ServiceName(fmt.Sprintf("concurrent-svc-%d", id))
			_ = reg.Register(registry.ServiceHandle{
				Workspace: wsID,
				Service:   svcName,
				Handle:    p,
			})
		}(i)
	}

	wg.Wait()

	receivedEvents := make(map[values.ServiceName]bool)
	for i := 0; i < workerCount; i++ {
		select {
		case ev := <-sup.Events():
			receivedEvents[ev.Handle.Service] = true
		case <-time.After(1 * time.Second):
			t.Fatalf("timeout: received only %d/%d events", len(receivedEvents), workerCount)
		}
	}

	if len(receivedEvents) != workerCount {
		t.Errorf("expected %d unique events, got %d", workerCount, len(receivedEvents))
	}
}
