package supervisor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/registry"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/supervisor/runtime"
)

var ErrNegativeValue = fmt.Errorf("negative value is provided but not supported")

// Supervisor periodically inspects every handle currently tracked in
// RuntimeRegistry and reacts to processes that have died. It does not
// store handles itself (RuntimeRegistry already is that source of truth)
// and does not start anything (that stays with the Up command handler,
// which is the only place that knows how to route a ServiceSpec to the
// correct Runtime implementation).
type Supervisor struct {
	runtimes registry.RuntimeRegistry

	reconcileInterval time.Duration
	events            chan Event

	logger *slog.Logger
}

func NewSupervisor(
	runtimes registry.RuntimeRegistry,
	reconcileInterval time.Duration,
) (*Supervisor, error) {
	if reconcileInterval <= 0 {
		return nil, ErrNegativeValue
	}

	if runtimes == nil {
		return nil, errors.New("runtime registry must not be nil")
	}

	return &Supervisor{
		runtimes:          runtimes,
		reconcileInterval: reconcileInterval,
		events:            make(chan Event, 64),
		logger:            slog.Default().With("component", "supervisor"),
	}, nil
}

// Events returns the read side of the event stream. Consumers (e.g. the
// daemon's central event bus feeding gRPC streams) subscribe here.
func (s *Supervisor) Events() <-chan Event {
	return s.events
}

// Run drives the poll loop until ctx is cancelled — ctx here is correctly
// the daemon's own lifetime context, not a per-request one, since
// supervision must outlive any single RPC.
func (s *Supervisor) Run(ctx context.Context) {
	ticker := time.NewTicker(s.reconcileInterval)
	defer ticker.Stop()

	// Handle -> watcher cancellation function.
	watchers := make(map[runtime.RunHandle]context.CancelFunc)

	var wg sync.WaitGroup

	// All watcher goroutines must finish before Events is closed.
	defer func() {
		for _, cancel := range watchers {
			cancel()
		}

		wg.Wait()
		close(s.events)
	}()

	reconcile := func() {
		r := s.runtimes.ListAll()
		s.logger.DebugContext(ctx, "reconcile requested", "handles_count", len(r))
		current := make(map[runtime.RunHandle]struct{})

		for _, sh := range r {
			handle := sh.Handle
			current[handle] = struct{}{}

			// Already being watched.
			if _, exists := watchers[handle]; exists {
				continue
			}

			exited := handle.Exited()
			if exited == nil {
				s.logger.ErrorContext(
					ctx,
					"runtime handle returned nil Exited channel",
					"service", sh.Service,
					"workspace", sh.Workspace.String(),
				)
				continue
			}

			watchCtx, cancel := context.WithCancel(ctx)
			watchers[handle] = cancel

			wg.Add(1)

			go func(sh registry.ServiceHandle, exited <-chan struct{}) {
				defer wg.Done()
				s.logger.DebugContext(ctx, "found new service; watching", "service", sh.Service, "workspace", sh.Workspace.String())
				s.watchHandle(watchCtx, sh, exited)
			}(sh, exited)
		}

		// Stop watching handles removed from RuntimeRegistry.
		for handle, cancel := range watchers {
			if _, exists := current[handle]; exists {
				continue
			}

			cancel()
			delete(watchers, handle)
		}
	}

	// Initial reconciliation catches handles registered before Run started.
	reconcile()

	for {
		select {
		case <-ctx.Done():
			return

		case <-s.runtimes.Changes():
			// Immediate reaction to Register/Remove.
			reconcile()

		case <-ticker.C:
			// Defensive reconciliation in case a notification was missed.
			reconcile()
		}
	}
}

func (s *Supervisor) watchHandle(
	ctx context.Context,
	sh registry.ServiceHandle,
	exited <-chan struct{},
) {
	select {
	case <-ctx.Done():
		return

	case <-exited:
		s.logger.WarnContext(ctx, "service exited", "service", sh.Service, "workspace", sh.Workspace.String())
		// The process has terminated.
	}

	if ctx.Err() != nil {
		return
	}

	// Exited is authoritative. Inspect is needed only to retrieve
	// the final exit code, not to determine whether the process is alive.
	status, err := sh.Handle.Inspect(ctx)

	var exitCode *int32

	if err != nil {
		if ctx.Err() != nil {
			return
		}

		s.logger.ErrorContext(
			ctx,
			"inspect failed after process exit",
			"service", sh.Service,
			"workspace", sh.Workspace.String(),
			"error", err,
		)
		// Do not lose the exit event just because exit-code inspection failed.
	} else {
		exitCode = status.ExitCode
	}

	event := Event{
		Handle:   sh,
		Status:   EventExited,
		ExitCode: exitCode,
	}

	select {
	case s.events <- event:
		// Event delivered.

	case <-ctx.Done():
		// Supervisor is shutting down or handle was removed.
	}
}
