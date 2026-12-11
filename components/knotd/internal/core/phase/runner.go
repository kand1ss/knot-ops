package phase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain/task"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/lifecycle"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/lock"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/logs"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/registry"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/supervisor/runtime"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

type Stats struct{ started, stopped, skipped, failed atomic.Uint32 }

// emitter selects on the CALLER ctx (consumer liveness), not the merged exec ctx.
// Otherwise a CancelTask (exec ctx done, consumer still listening) would randomly
// drop the very Cancelled events the client is waiting for.
type emitter struct {
	out  chan<- task.TaskEvent
	gone <-chan struct{}
}

func (e emitter) emit(ev task.TaskEvent) {
	select {
	case e.out <- ev:
	case <-e.gone: // consumer is gone: drop instead of leaking goroutine + wsLock
	}
}

type Runner struct {
	rtRegistry registry.RuntimeRegistry
	wsLock     *lock.WorkspaceLock
	starter    *lifecycle.Starter
	logger     *slog.Logger
}

func NewRunner(
	rtRegistry registry.RuntimeRegistry,
	wsLock *lock.WorkspaceLock,
	rt runtime.Runtime,
	logsM *logs.Manager,
	logCtx context.Context,
) Runner {
	return Runner{
		rtRegistry: rtRegistry,
		wsLock:     wsLock,
		starter:    lifecycle.NewStarter(rtRegistry, rt, logsM, logCtx),
		logger:     slog.Default().With("component", "runner"),
	}
}

func (r *Runner) Execute(
	execCtx, callerCtx context.Context,
	cancel context.CancelFunc,
	taskID values.TaskID,
	wsID values.WorkspaceID,
	phases []Phase,
	out chan task.TaskEvent,
	onFinish func(),
) {
	r.logger.Debug("execution started", "workspace", wsID.String())
	defer close(out)
	defer func() {
		if onFinish != nil {
			onFinish()
		}
	}()
	defer func() {
		r.logger.Debug("releasing workspace lock", "workspace", wsID.String())
		r.wsLock.Unlock(wsID)
		r.logger.Debug("workspace lock released", "workspace", wsID.String())
	}()
	defer cancel()

	em := emitter{out: out, gone: callerCtx.Done()}
	var st Stats

	em.emit(r.createExecutionPlan(taskID, phases))

	for _, p := range phases {
		unavailable := make(map[values.ServiceName]struct{})
		kind := p.kind

		for _, w := range p.waves {
			var wg sync.WaitGroup
			failedThisWave := make(chan values.ServiceName, len(w))

			for _, u := range w {
				if kind == phaseKindStart && execCtx.Err() == nil {
					if dependency, blocked := firstUnavailableDependency(u, unavailable); blocked {
						unavailable[u.service] = struct{}{}
						st.skipped.Add(1)
						em.emit(svcEvent(taskID, u, task.SkippedEvent{
							Message: fmt.Sprintf("dependency %q did not start", dependency),
						}))
						continue
					}
				}

				wg.Go(func() {
					if execCtx.Err() != nil {
						em.emit(task.TaskCancelled{TaskID: taskID, Message: "cancelled"})
						return
					}

					switch p.kind {
					case phaseKindStop:
						r.stopUnit(execCtx, taskID, wsID, u, em, &st)
					case phaseKindStart:
						if !r.startUnit(execCtx, taskID, wsID, u, em, &st) {
							failedThisWave <- u.service
						}
					}
				})
			}
			wg.Wait()
			close(failedThisWave)
			if kind == phaseKindStart {
				for service := range failedThisWave {
					unavailable[service] = struct{}{}
				}
			}
		}
	}

	em.emit(task.TaskDone{
		TaskID:  taskID,
		Started: st.started.Load(),
		Stopped: st.stopped.Load(),
		Skipped: st.skipped.Load(),
		Failed:  st.failed.Load(),
	})
}

func (r *Runner) createExecutionPlan(taskID values.TaskID, phases []Phase) task.TaskAccepted {
	names := make([]values.ServiceName, 0, len(phases))
	for _, phase := range phases {
		for _, wave := range phase.waves {
			for _, unit := range wave {
				names = append(names, unit.service)
			}
		}
	}
	return task.TaskAccepted{
		TaskID:   taskID,
		Services: names,
	}
}

func svcEvent(taskID values.TaskID, u PhaseUnit, ev task.Event) task.ServiceEvent {
	return task.ServiceEvent{Service: string(u.service), TaskID: taskID, Event: ev}
}

func failedEvent(taskID values.TaskID, u PhaseUnit, err error, ctxMsg, solution string) task.ServiceEvent {
	return svcEvent(taskID, u, task.FailedEvent{Error: task.ServiceError{
		Issue: err.Error(), Context: ctxMsg, Solution: solution,
	}})
}

func (r *Runner) startUnit(
	ctx context.Context,
	taskID values.TaskID,
	wsID values.WorkspaceID,
	u PhaseUnit,
	em emitter,
	st *Stats,
) bool {
	for {
		existing, exists := r.rtRegistry.Get(wsID, u.service)
		if !exists {
			break
		}

		status, err := existing.Handle.Inspect(ctx)
		if err != nil {
			st.failed.Add(1)
			em.emit(startFailedEvent(
				taskID,
				u,
				fmt.Errorf("inspect existing service: %w", err),
			))
			return false
		}

		if status.Alive {
			st.skipped.Add(1)
			em.emit(svcEvent(
				taskID,
				u,
				task.SkippedEvent{Message: "already running"},
			))
			return true
		}

		// Remove only if the registry still contains the handle we inspected.
		if err := r.rtRegistry.Remove(existing); err != nil {
			if errors.Is(err, registry.ErrHandleNotMatch) {
				// The handle was replaced while we were inspecting it.
				// Re-evaluate the current registry entry.
				continue
			}

			st.failed.Add(1)
			em.emit(startFailedEvent(
				taskID,
				u,
				fmt.Errorf("remove exited service: %w", err),
			))
			return false
		}

		break
	}

	em.emit(svcEvent(
		taskID,
		u,
		task.StartingEvent{Message: "starting"},
	))

	sh, err := r.starter.Start(ctx, wsID, u.spec)
	if err != nil {
		st.failed.Add(1)
		em.emit(startFailedEvent(taskID, u, err))
		return false
	}

	st.started.Add(1)
	em.emit(svcEvent(
		taskID,
		u,
		task.RunningEvent{
			Message: fmt.Sprintf("pid: %s", sh.Handle.ID()),
		},
	))

	return true
}

func startFailedEvent(taskID values.TaskID, u PhaseUnit, err error) task.ServiceEvent {
	var se *lifecycle.StartError
	if !errors.As(err, &se) { // unreachable unless Start grows an untyped return path
		return failedEvent(taskID, u, err,
			fmt.Sprintf("an error occurred while starting service %q", u.service),
			"run 'knot logs'")
	}

	svc := u.service
	switch se.Stage {
	case lifecycle.StageHash:
		return failedEvent(taskID, u, se.Err,
			fmt.Sprintf("an error occurred while hashing service %q", svc),
			fmt.Sprintf("check the %q service configuration", svc))
	case lifecycle.StageLogOpen:
		return failedEvent(taskID, u, se.Err,
			fmt.Sprintf("an internal error occurred while starting service %q", svc),
			"check the daemon logs")
	case lifecycle.StageStart:
		return failedEvent(taskID, u, se.Err,
			fmt.Sprintf("an error occurred while starting service %q", svc),
			fmt.Sprintf("check the %q service configuration, or run 'knot logs'", svc))
	default: // StageRegister
		ctxMsg := fmt.Sprintf("an error occurred while registering service %q", svc)
		solution := "check for duplicate entries in the configuration, or run 'knot logs'"
		if se.OrphanErr != nil {
			ctxMsg += fmt.Sprintf("; the spawned process could not be stopped (%v) and may still be running untracked", se.OrphanErr)
			solution = "stop the process manually; run 'knot logs'"
		}
		return failedEvent(taskID, u, se.Err, ctxMsg, solution)
	}
}

// firstUnavailableDependency returns a direct dependency that failed or was
// skipped earlier in this start plan. Since waves are topologically ordered,
// checking direct dependencies also propagates the block transitively.
func firstUnavailableDependency(
	u PhaseUnit,
	unavailable map[values.ServiceName]struct{},
) (values.ServiceName, bool) {
	for _, dependency := range u.spec.Depends {
		if dependency == "" {
			continue
		}
		if _, exists := unavailable[dependency]; exists {
			return dependency, true
		}
	}
	return "", false
}

func (r *Runner) stopUnit(
	ctx context.Context,
	taskID values.TaskID,
	wsID values.WorkspaceID,
	u PhaseUnit,
	em emitter,
	st *Stats,
) {
	em.emit(svcEvent(taskID, u, task.StoppingEvent{Message: "stopping"}))

	h, ok := r.rtRegistry.Get(wsID, u.service)
	if !ok { // plan was built from a snapshot; already gone != failure
		st.skipped.Add(1)
		em.emit(svcEvent(taskID, u, task.SkippedEvent{Message: "not running"}))
		return
	}

	err := lifecycle.StopAndDeregister(ctx, r.rtRegistry, h, stopGrace)

	var (
		stopErr  *lifecycle.StopError
		deregErr *lifecycle.DeregisterError
	)
	switch {
	case err == nil:
		st.stopped.Add(1)
		em.emit(svcEvent(taskID, u, task.StoppedEvent{Message: fmt.Sprintf("pid: %s", h.Handle.ID())}))

	case errors.As(err, &stopErr):
		st.failed.Add(1)
		r.logger.Error("stop failed", "workspace", wsID, "service", u.service, "error", err)
		em.emit(failedEvent(taskID, u, stopErr.Err,
			fmt.Sprintf("an error occurred while stopping service %q", u.service),
			"run 'knot logs'; the process may still be running"))

	case errors.As(err, &deregErr):
		st.failed.Add(1)
		em.emit(failedEvent(taskID, u, deregErr.Err,
			fmt.Sprintf("service %q stopped, but removing it from the runtime registry failed", u.service),
			"internal daemon error; run 'knot logs'"))

	default: // unreachable unless the helper grows a new error type
		st.failed.Add(1)
		em.emit(failedEvent(taskID, u, err, "unexpected stop failure", "run 'knot logs'"))
	}
}
