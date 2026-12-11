package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/hashing"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/logs"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/registry"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/supervisor/runtime"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

const (
	orphanGrace = 300 * time.Millisecond
	// Must exceed orphanGrace + the runtime's force-kill wait
	// (process.ForceKillTimeout = 5s), otherwise Stop returns on the
	// parent deadline before it ever reaches SIGKILL.
	orphanBudget = 10 * time.Second
)

type Stage uint8

const (
	StageHash Stage = iota + 1
	StageLogOpen
	StageStart
	StageRegister
)

func (s Stage) String() string {
	switch s {
	case StageHash:
		return "hash"
	case StageLogOpen:
		return "log-open"
	case StageStart:
		return "start"
	case StageRegister:
		return "register"
	default:
		return fmt.Sprintf("stage(%d)", uint8(s))
	}
}

// StartError reports which stage of Starter.Start failed.
type StartError struct {
	Stage   Stage
	Service values.ServiceName
	Err     error

	// OrphanErr is set only for StageRegister: the process was spawned, could
	// not be registered, AND could not be stopped. It is alive and untracked.
	OrphanErr error
}

func (e *StartError) Error() string {
	msg := fmt.Sprintf("start service %q: %s: %v", e.Service, e.Stage, e.Err)
	if e.OrphanErr != nil {
		msg += fmt.Sprintf(" (orphan cleanup failed: %v)", e.OrphanErr)
	}
	return msg
}

func (e *StartError) Unwrap() []error {
	if e.OrphanErr == nil {
		return []error{e.Err}
	}
	return []error{e.Err, e.OrphanErr}
}

// Starter spawns a service and makes it visible in the runtime registry.
type Starter struct {
	registry registry.RuntimeRegistry
	runtime  runtime.Runtime
	logs     *logs.Manager
	// logCtx bounds log pumps. It MUST outlive any task session
	// (services outlive the `up` that started them) and be cancelled only
	// after every process has been stopped.
	logCtx context.Context
}

func NewStarter(
	reg registry.RuntimeRegistry,
	rt runtime.Runtime,
	logsM *logs.Manager,
	logCtx context.Context,
) *Starter {
	return &Starter{registry: reg, runtime: rt, logs: logsM, logCtx: logCtx}
}

// Start hashes, spawns and registers spec.
//
// Postcondition on nil: the process is running and registered under
// (wsID, spec.Name). On any error nothing is left running, except when
// StartError.OrphanErr != nil.
//
// Callers decide whether an already-running service is a skip or an error;
// Register returns ErrAlreadyRegistered as the last line of defence.
// Locking is the caller's responsibility (workspace write lock).
func (s *Starter) Start(
	ctx context.Context,
	wsID values.WorkspaceID,
	spec domain.ServiceSpec,
) (registry.ServiceHandle, error) {
	fail := func(stage Stage, err error) (registry.ServiceHandle, error) {
		return registry.ServiceHandle{}, &StartError{Stage: stage, Service: spec.Name, Err: err}
	}

	// Hash before Open: a failure here must not allocate OS pipes.
	hash, err := hashing.ServiceHash(spec)
	if err != nil {
		return fail(StageHash, err)
	}

	sess, err := s.logs.Open(s.logCtx, wsID, spec.Name)
	if err != nil {
		return fail(StageLogOpen, err)
	}

	began := time.Now()
	rh, err := s.runtime.Start(ctx, spec, sess)
	took := time.Since(began)

	// Always Commit: closes parent-side write ends, releases pipes on failure.
	sess.Commit(err == nil)
	if err != nil {
		return fail(StageStart, err)
	}

	sh := registry.ServiceHandle{
		Workspace: wsID,
		Service:   spec.Name,
		Hash:      hash,
		Handle:    rh,
		Uptime:    took.Seconds(), // NOTE: Start() latency, not uptime. Separate fix: StartedAt.
	}
	if err := s.registry.Register(sh); err != nil {
		// A second, untracked process now exists: kill it.
		return registry.ServiceHandle{}, &StartError{
			Stage:     StageRegister,
			Service:   spec.Name,
			Err:       err,
			OrphanErr: stopOrphan(ctx, rh),
		}
	}
	return sh, nil
}

func stopOrphan(ctx context.Context, h runtime.RunHandle) error {
	// ctx may already be cancelled (task cancel racing Register). A cancelled
	// ctx makes Stop return immediately and leak the process, so detach it
	// and bound with an explicit deadline.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), orphanBudget)
	defer cancel()
	return h.Stop(sctx, orphanGrace)
}

var _ = errors.Is // keep import if you trim helpers
