package process

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/logs"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/supervisor/runtime"
)

var (
	ErrEmptyCommand    = errors.New("process runtime: service command is empty")
	ErrDirectoryIsFile = errors.New("process runtime: working directory is not a directory")
	ErrNilLogSession   = errors.New("process runtime: log session is nil")
)

const ForceKillTimeout = 5 * time.Second

// processContainer is an opaque, platform-specific handle for whatever
// mechanism a platform uses to bound a service's whole process tree, not
// just the single PID exec.Cmd tracks. On unix it's unused (process-group
// signaling needs no extra state). On Windows it wraps a Job Object handle
// (see process_windows.go) — TerminateJobObject kills the entire tree in
// one call regardless of how deep "cmd /C" spawned it.
type processContainer any

// instance is both the RunHandle and the sole owner of *exec.Cmd. It reaps
// the child exactly once via a background goroutine started in Start — the
// moment of death is observed directly through Wait(), never inferred by
// re-polling the OS process table (which would reopen the PID-reuse race
// that knot-sys's fingerprint mechanism exists to close on the Rust side).
type instance struct {
	pid       int
	startedAt time.Time
	proc      *os.Process
	logS      *logs.Session
	container processContainer

	mu       sync.Mutex
	exited   bool
	exitCode *int32

	logDrainOnce sync.Once
	logDrainErr  error

	stopGateOnce sync.Once
	stopGate     chan struct{}

	done chan struct{}
}

func (i *instance) ID() string {
	return strconv.Itoa(i.pid)
}

func (i *instance) markExited(err error) {
	i.mu.Lock()
	defer i.mu.Unlock()

	if i.exited {
		return
	}
	i.exited = true
	i.exitCode = extractExitCode(err)
	close(i.done)
}

func (i *instance) snapshot() (exited bool, code *int32) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.exited, i.exitCode
}

const logDrainTimeout = 5 * time.Second

func (i *instance) waitForLogs() error {
	if i.logS == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(
		context.Background(),
		logDrainTimeout,
	)
	defer cancel()

	select {
	case <-i.logS.Drained:
		return i.logS.Err()

	case <-ctx.Done():
		i.logS.ForceClose()

		// ForceClose must unblock both pump goroutines.
		<-i.logS.Drained

		return errors.Join(
			fmt.Errorf("process runtime: log drain timeout for pid %d", i.pid),
			i.logS.Err(),
		)
	}
}

func (i *instance) acquireStop(ctx context.Context) error {
	i.stopGateOnce.Do(func() {
		i.stopGate = make(chan struct{}, 1)
	})

	select {
	case i.stopGate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-i.stopGate
			return err
		}
		return nil

	case <-ctx.Done():
		return ctx.Err()
	}
}

func (i *instance) releaseStop() {
	<-i.stopGate
}

// Stop is idempotent and safe to call concurrently with the reaper
// goroutine and with itself. ctx is expected to be the daemon's own
// lifetime context: if the daemon is force-shutting-down, ctx cancellation
// must be able to interrupt an in-progress graceful wait — hence deriving
// the grace timeout from ctx via context.WithTimeout rather than racing
// ctx.Done() against an independent time.After, which was the previous
// (wrong) approach.
func (i *instance) Stop(
	ctx context.Context,
	grace time.Duration,
) error {
	if exited, _ := i.snapshot(); exited {
		return i.DrainLogs()
	}

	if err := i.acquireStop(ctx); err != nil {
		return err
	}
	defer i.releaseStop()

	// Another Stop may have completed while we were waiting.
	if exited, _ := i.snapshot(); exited {
		return i.DrainLogs()
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if grace > 0 {
		if err := terminateGraceful(i.proc, i.container); err != nil &&
			!isProcessDone(err) {
			return fmt.Errorf(
				"process runtime: graceful terminate failed for pid %d: %w",
				i.pid,
				err,
			)
		}

		gctx, cancel := context.WithTimeout(ctx, grace)
		defer cancel()

		select {
		case <-i.done:
			return i.DrainLogs()

		case <-gctx.Done():
			if err := ctx.Err(); err != nil {
				// Daemon shutdown interrupted graceful termination.
				return err
			}
			// Grace period elapsed. Escalate to force kill.
		}
	}

	if err := killForceful(i.proc, i.container); err != nil &&
		!isProcessDone(err) {
		return fmt.Errorf(
			"process runtime: force kill failed for pid %d: %w",
			i.pid,
			err,
		)
	}

	fctx, cancel := context.WithTimeout(ctx, ForceKillTimeout)
	defer cancel()

	select {
	case <-i.done:
		return i.DrainLogs()

	case <-fctx.Done():
		if err := ctx.Err(); err != nil {
			return err
		}

		return fmt.Errorf(
			"process runtime: pid %d did not exit after SIGKILL",
			i.pid,
		)
	}
}

func (i *instance) Inspect(_ context.Context) (runtime.Status, error) {
	exited, code := i.snapshot()

	return runtime.Status{
		Alive:    !exited,
		ExitCode: code,
		Metadata: map[string]string{
			"runtime":    "process",
			"pid":        i.ID(),
			"started_at": i.startedAt.UTC().Format(time.RFC3339Nano),
		},
	}, nil
}

func (h *instance) DrainLogs() error {
	h.logDrainOnce.Do(func() {
		h.logDrainErr = h.waitForLogs()
	})

	return h.logDrainErr
}

func (h *instance) Exited() <-chan struct{} {
	return h.done
}

// Runtime is stateless: it holds no per-service state, it only
// knows how to construct instances. All lifecycle state lives in instance.
type Runtime struct{}

func NewProcessRuntime() *Runtime {
	return &Runtime{}
}

func (r *Runtime) Start(ctx context.Context, service domain.ServiceSpec, std *logs.Session) (runtime.RunHandle, error) {
	if std == nil {
		return nil, ErrNilLogSession
	}

	if strings.TrimSpace(service.Command) == "" {
		return nil, fmt.Errorf("%w: service %q", ErrEmptyCommand, service.Name)
	}

	if service.Directory != "" {
		if fi, err := os.Stat(service.Directory); err != nil {
			return nil, fmt.Errorf("working directory %q: %w", service.Directory, err)
		} else if !fi.IsDir() {
			return nil, fmt.Errorf("%w: directory %q", ErrDirectoryIsFile, service.Directory)
		}
	}

	// Only pre-start cancellation is honored here — ctx is the daemon's
	// lifetime context, not scoped to this call, so we don't wire it into
	// cmd.Start() itself (no exec.CommandContext), which would otherwise
	// kill the service the instant *any* daemon-wide cancellation fires,
	// indistinguishable from a deliberate Stop().
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("process runtime: start aborted for service %q: %w", service.Name, err)
	}

	cmd, err := buildCommand(service, std.Stdio)
	if err != nil {
		return nil, fmt.Errorf("process runtime: failed to build command for service %q: %w", service.Name, err)
	}
	configureCommand(cmd)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("process runtime: failed to start service %q: %w", service.Name, err)
	}

	cleanup := func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}

	// Bind the process to whatever tree-scoped containment the platform
	// offers (Job Object on Windows; a no-op on unix, where process-group
	// signaling already covers the whole tree). If this fails, Stop() would
	// silently degrade to "kill only the tracked PID" for this instance —
	// the exact defect this mechanism exists to close — so treat it as a
	// start failure rather than limping on with a service we can't
	// guarantee we can fully tear down later.
	container, err := attachToContainer(cmd)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("process runtime: failed to contain service %q: %w", service.Name, err)
	}

	if err := resumeProcess(cmd.Process.Pid); err != nil {
		releaseContainer(container)
		cleanup()
		return nil, fmt.Errorf("process runtime: failed to resume service %q: %w", service.Name, err)
	}

	inst := &instance{
		pid:       cmd.Process.Pid,
		startedAt: time.Now(),
		proc:      cmd.Process,
		logS:      std,
		container: container,
		done:      make(chan struct{}),
	}

	go func() {
		err := cmd.Wait()
		// Publish the exited state immediately after Wait returns.
		// Stop must not attempt further process termination.
		inst.markExited(err)
		releaseContainer(inst.container)
	}()

	return inst, nil
}
