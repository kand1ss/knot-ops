package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/diff"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain/requests"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain/task"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/lock"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/phase"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/registry"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/registry/workspace"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

type ErrWorkspaceNotExists values.WorkspaceID

func (e ErrWorkspaceNotExists) Error() string {
	return fmt.Sprintf("workspace %q not exists", values.WorkspaceID(e))
}

type ErrWrongRevision struct {
	expected string
	provided string
}

func (e ErrWrongRevision) Error() string {
	return fmt.Sprintf("a provided revision %q doesn't match with the expected %q", e.provided, e.expected)
}

var ErrSessionClosed = errors.New("failed executing: session already closed")

type TaskSession struct {
	id values.TaskID

	ctx       context.Context
	cancelCtx context.CancelFunc

	runner     phase.Runner
	wsRegistry registry.WorkspaceRegistry
	rtRegistry registry.RuntimeRegistry
	wsLock     *lock.WorkspaceLock

	lifecycleMu sync.Mutex
	activeRuns  uint
	closing     bool
	onDone      func()
	doneOnce    sync.Once

	logger *slog.Logger
}

func NewTask(
	ctx context.Context,
	cancel context.CancelFunc,
	id values.TaskID,
	wsRegistry registry.WorkspaceRegistry,
	rtRegistry registry.RuntimeRegistry,
	wsLock *lock.WorkspaceLock,
	runner phase.Runner,
) *TaskSession {
	return &TaskSession{
		ctx:        ctx,
		cancelCtx:  cancel,
		id:         id,
		wsRegistry: wsRegistry,
		rtRegistry: rtRegistry,
		wsLock:     wsLock,
		runner:     runner,
		logger:     slog.Default().With("component", "session", "session_id", id.String()),
	}
}

func (s *TaskSession) beginWork() error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	if s.closing || s.ctx.Err() != nil {
		return ErrSessionClosed
	}

	s.activeRuns++
	return nil
}

func (s *TaskSession) finishWork() {
	s.lifecycleMu.Lock()

	if s.activeRuns <= 0 {
		s.lifecycleMu.Unlock()
		panic("task session: activeRuns underflow")
	}

	s.activeRuns--
	shouldFinalize := s.closing && s.activeRuns == 0

	s.lifecycleMu.Unlock()

	if shouldFinalize {
		s.finalize()
	}
}

func (s *TaskSession) retire() {
	s.lifecycleMu.Lock()
	s.closing = true
	shouldFinalize := s.activeRuns == 0
	s.lifecycleMu.Unlock()

	s.cancelCtx()

	if shouldFinalize {
		s.finalize()
	}
}

func (s *TaskSession) finalize() {
	s.doneOnce.Do(func() {
		if s.onDone != nil {
			s.onDone()
		}
	})
}

func (s *TaskSession) Close() {
	s.retire()
}

func (s *TaskSession) withWorkspaceLock(
	ctx context.Context,
	id values.WorkspaceID,
	ev chan<- task.TaskEvent,
	fn func(ws workspace.Record) (handoff bool, err error),
) error {
	s.logger.Debug(
		"trying to acquire workspace lock",
		"workspace", id.String(),
	)

	if err := ctx.Err(); err != nil {
		return err
	}

	if !s.wsLock.TryLock(id) {
		s.logger.Debug(
			"workspace lock is busy; waiting for lock",
			"workspace", id.String(),
		)

		select {
		case ev <- task.TaskBlocked{
			TaskID: s.id,
			Reason: task.TaskBlockedReasonWorkspaceBusy,
		}:
		case <-ctx.Done():
			return ctx.Err()
		}

		if err := s.wsLock.LockContext(ctx, id); err != nil {
			return err
		}
	}

	s.logger.Debug(
		"workspace lock acquired",
		"workspace", id.String(),
	)

	handedOff := false
	defer func() {
		if !handedOff {
			s.logger.Debug(
				"releasing workspace lock",
				"workspace", id.String(),
			)
			s.wsLock.Unlock(id)
			s.logger.Debug(
				"workspace lock released",
				"workspace", id.String(),
			)
		}
	}()

	// Cancellation may race with successful acquisition.
	if err := ctx.Err(); err != nil {
		return err
	}

	ws, exists := s.wsRegistry.Get(id)
	if !exists {
		return ErrWorkspaceNotExists(id)
	}

	handedOff, err := fn(ws)
	return err
}

// launch owns lock + ctx handoff; plan is built synchronously.
func (s *TaskSession) launch(
	callerCtx context.Context,
	wsID values.WorkspaceID,
	build func(workspace.Record) ([]phase.Phase, error),
) (<-chan task.TaskEvent, error) {
	if err := callerCtx.Err(); err != nil {
		return nil, err
	}

	if err := s.beginWork(); err != nil {
		return nil, err
	}

	execCtx, cancel := mergeContexts(s.ctx, callerCtx)
	handedOff := false
	defer func() {
		if !handedOff {
			cancel()
			s.finishWork()
		}
	}()

	events := make(chan task.TaskEvent, 10)
	err := s.withWorkspaceLock(execCtx, wsID, events, func(ws workspace.Record) (bool, error) {
		phases, err := build(ws)
		if err != nil {
			return false, err
		}
		handedOff = true
		go s.runner.Execute(execCtx, callerCtx, cancel, s.id, wsID, phases, events, s.finishWork)
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return events, nil
}

func mergeContexts(
	parentCtx context.Context,
	secondaryCtx context.Context,
) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(parentCtx)

	stop := context.AfterFunc(secondaryCtx, func() {
		cancel(context.Cause(secondaryCtx))
	})

	return ctx, func() {
		stop()
		cancel(context.Canceled)
	}
}

// Up validates the request, builds the launch plan, and hands off execution
// to a background goroutine. The returned channel is receive-only from the
// caller's perspective and is guaranteed to be closed once the run completes
// (successfully, on error, or on ctx cancellation).
func (s *TaskSession) Up(ctx context.Context, req requests.UpRequest) (<-chan task.TaskEvent, error) {
	s.logger.InfoContext(ctx, "handle up request",
		"workspace", req.WorkspaceId.String(),
		"services", req.Services,
		"prune", req.Prune,
	)
	return s.launch(ctx, req.WorkspaceId,
		func(ws workspace.Record) ([]phase.Phase, error) {
			if req.ExpectedRevision != ws.Hash.String() {
				return nil, ErrWrongRevision{expected: ws.Hash.String(), provided: req.ExpectedRevision}
			}

			runtimeHashes := s.rtRegistry.ListHashes(req.WorkspaceId)
			orphans := diff.ComputeDiff(runtimeHashes, ws.ServiceHashes).Removed

			running := make(map[values.ServiceName]struct{}, len(runtimeHashes))
			for name := range runtimeHashes {
				running[name] = struct{}{}
			}

			tg, err := phase.ResolveUpTargets(ws, orphans, running, req)
			if err != nil {
				return nil, err
			}
			return phase.BuildUpPhases(req.WorkspaceId, ws, tg)
		})
}

func (s *TaskSession) Down(ctx context.Context, req requests.DownRequest) (<-chan task.TaskEvent, error) {
	s.logger.InfoContext(ctx, "handle down request",
		"workspace", req.WorkspaceID.String(),
		"services", req.Services,
	)
	return s.launch(ctx, req.WorkspaceID,
		func(ws workspace.Record) ([]phase.Phase, error) {
			orphans := diff.ComputeDiff(s.rtRegistry.ListHashes(req.WorkspaceID), ws.ServiceHashes).Removed
			return phase.BuildDownPhase(req.WorkspaceID, ws, req.Services, orphans)
		})
}
