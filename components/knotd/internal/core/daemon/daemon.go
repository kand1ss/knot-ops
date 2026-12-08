package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/diff"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain/requests"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/graph"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/hashing"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/lock"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/logs"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/phase"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/registry"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/registry/workspace"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/supervisor"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/supervisor/runtime"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

var ErrDaemonNotStarted = errors.New("daemon are not started")
var ErrDaemonStopping = errors.New("daemon is stopping")

const stopAllBudget = time.Second * 5

type ErrSessionNotExists values.TaskID

func (e ErrSessionNotExists) Error() string {
	return fmt.Sprintf("session %q are not exists", values.TaskID(e))
}

type Daemon struct {
	rootCtx    context.Context
	rootCancel context.CancelFunc

	stopping     bool
	shutdownDone chan struct{}
	shutdownErr  error

	wsLock     *lock.WorkspaceLock
	wsRegistry registry.WorkspaceRegistry
	rtRegistry registry.RuntimeRegistry
	logM       *logs.Manager

	runtime    runtime.Runtime
	supervisor Supervisor

	ready    chan struct{}
	sessions map[values.TaskID]*TaskSession
	mu       sync.Mutex
	wg       sync.WaitGroup
	sessWG   sync.WaitGroup
	logger   *slog.Logger
}

func NewDaemon(
	wsRegistry registry.WorkspaceRegistry,
	rtRegistry registry.RuntimeRegistry,
	wsLock *lock.WorkspaceLock,
	runtime runtime.Runtime,
	logM *logs.Manager,
	supervisor Supervisor,
) *Daemon {
	return &Daemon{
		shutdownDone: make(chan struct{}),
		wsLock:       wsLock,
		rtRegistry:   rtRegistry,
		wsRegistry:   wsRegistry,
		runtime:      runtime,
		logM:         logM,
		supervisor:   supervisor,
		ready:        make(chan struct{}),
		sessions:     make(map[values.TaskID]*TaskSession),
		logger:       slog.Default().With("component", "daemon"),
	}
}

func (d *Daemon) Start(ctx context.Context) {
	d.logger.DebugContext(ctx, "starting daemon")
	d.mu.Lock()
	if d.rootCtx != nil {
		d.mu.Unlock()
		d.logger.WarnContext(ctx, "daemon already started; reject starting")
		return
	}

	d.rootCtx, d.rootCancel = context.WithCancel(ctx)
	loopReady := make(chan struct{})
	d.wg.Go(func() {
		events := d.supervisor.Events()

		close(loopReady)

		for {
			select {
			case <-d.rootCtx.Done():
				d.logger.Debug("context was cancelled; exiting")
				return

			case ev, ok := <-events:
				if !ok {
					if d.rootCtx.Err() == nil {
						d.logger.Error("supervisor event channel closed unexpectedly; runtime state will go stale, stopping daemon")
						d.rootCancel()
					}
					return
				}
				if ev.Status != supervisor.EventExited {
					continue
				}

				d.logger.Warn("service exited; removing from runtime registry",
					"service", ev.Handle.Service, "workspace", ev.Handle.Workspace.String(), "exitCode", ev.ExitCode)
				d.wg.Go(func() { d.handleSupervisorEvent(ev) })
			}
		}
	})
	<-loopReady
	close(d.ready)

	d.mu.Unlock()

	d.supervisor.Run(d.rootCtx)
}

func (d *Daemon) lockWorkspace(id values.WorkspaceID) (unlock func()) {
	d.logger.Debug("trying to acquire workspace lock", "workspace", id.String())
	d.wsLock.Lock(id)
	d.logger.Debug("workspace lock acquired", "workspace", id.String())
	return func() {
		d.logger.Debug("releasing workspace lock", "workspace", id.String())
		d.wsLock.Unlock(id)
		d.logger.Debug("workspace lock released", "workspace", id.String())
	}
}

func (d *Daemon) readLockWorkspace(id values.WorkspaceID) (unlock func()) {
	d.logger.Debug("trying to acquire workspace read lock", "workspace", id.String())
	d.wsLock.RLock(id)
	d.logger.Debug("workspace read lock acquired", "workspace", id.String())
	return func() {
		d.logger.Debug("releasing workspace read lock", "workspace", id.String())
		d.wsLock.RUnlock(id)
		d.logger.Debug("workspace read lock released", "workspace", id.String())
	}
}

func (d *Daemon) handleSupervisorEvent(ev supervisor.Event) {
	wsID := ev.Handle.Workspace

	unlock := d.lockWorkspace(wsID)
	defer unlock()

	if err := d.rtRegistry.Remove(ev.Handle); err != nil {
		if errors.Is(err, registry.ErrHandleNotMatch) {
			d.logger.DebugContext(d.rootCtx, "stale exit event ignored",
				"service", ev.Handle.Service,
				"workspace", wsID.String(),
			)
		} else {
			d.logger.ErrorContext(d.rootCtx,
				"failed to remove dead service",
				"error", err,
				"service", ev.Handle.Service,
				"workspace", wsID.String(),
			)
		}
	}
}

func (d *Daemon) Shutdown(ctx context.Context) error {
	d.mu.Lock()

	if d.rootCancel == nil {
		d.mu.Unlock()
		return nil
	}

	if d.stopping {
		done := d.shutdownDone
		d.mu.Unlock()

		select {
		case <-done:
			d.mu.Lock()
			err := d.shutdownErr
			d.mu.Unlock()
			return err

		case <-ctx.Done():
			return ctx.Err()
		}
	}

	d.stopping = true

	// Linearization point: no new sessions can be created after this.
	d.rootCancel()

	stopCtx, stopCancel := context.WithTimeout(
		context.WithoutCancel(d.rootCtx),
		stopAllBudget,
	)
	defer stopCancel()

	done := d.shutdownDone
	d.mu.Unlock()

	go func() {
		d.wg.Wait()
		d.sessWG.Wait()

		d.mu.Lock()
		d.shutdownErr = nil
		close(done)
		d.mu.Unlock()
	}()

	select {
	case <-done:
		d.logger.Info("daemon was stopped")

		d.mu.Lock()
		err := d.shutdownErr
		d.mu.Unlock()

		return err

	case <-ctx.Done():
		return ctx.Err()

	case <-stopCtx.Done():
		d.logger.Error(
			"shutdown deadline exceeded; goroutines still running",
		)
		return stopCtx.Err()
	}
}

func (d *Daemon) Ready() <-chan struct{} {
	return d.ready
}

func (d *Daemon) Handshake(req requests.HandshakeRequest) (requests.HandshakeResponse, error) {
	d.logger.Info("handle handshake request", "workspace", req.WorkspaceID.String())

	unlock := d.readLockWorkspace(req.WorkspaceID)
	defer unlock()

	workspaceState := requests.ManifestSyncStateUnregistered
	committedRecord, exists := d.wsRegistry.Get(req.WorkspaceID)
	if !exists {
		d.logger.Debug("workspace not found in registry during handshake", "workspace", req.WorkspaceID.String())
		return requests.HandshakeResponse{
			State:    requests.ManifestSyncState(workspaceState),
			Revision: "",
		}, nil
	}

	providedRecord, err := workspace.BuildWorkspaceRecord(req.Manifest)
	if err != nil {
		d.logger.Error("failed to build workspace record for handshake", "workspace", req.WorkspaceID.String(), "error", err)
		return requests.HandshakeResponse{}, err
	}

	if providedRecord.Equals(committedRecord) {
		workspaceState = requests.ManifestSyncStateInSync
	} else {
		workspaceState = requests.ManifestSyncStateOutOfSync
	}

	d.logger.Debug("handshake completed successfully",
		"workspace", req.WorkspaceID.String(),
		"state", workspaceState,
		"revision", committedRecord.Hash.String(),
	)

	return requests.HandshakeResponse{
		State:    requests.ManifestSyncState(workspaceState),
		Revision: committedRecord.Hash.String(),
	}, nil
}

func (d *Daemon) validateManifest(m domain.WorkspaceManifest) error {
	// Cyclic dependency check
	g := graph.NewDependencyGraphFromServices(m.Services())
	if err := g.ValidateAcyclic(); err != nil {
		return fmt.Errorf("invalid service dependency graph: %w", err)
	}

	// Build a set of declared service names.
	services := m.Services()
	known := make(map[values.ServiceName]struct{}, len(services))

	for _, service := range services {
		known[service.Name] = struct{}{}
	}

	// Validate all dependency references.
	for _, service := range services {
		for _, dep := range service.Depends {
			if _, exists := known[dep]; !exists {
				return fmt.Errorf(
					"service %q depends on non-existent service %q",
					service.Name,
					dep,
				)
			}
		}
	}

	return nil
}

func (d *Daemon) Commit(req requests.CommitRequest) (requests.CommitResponse, error) {
	d.logger.Info("handle commit request", "workspace", req.WorkspaceID.String())
	if err := d.validateManifest(req.Manifest); err != nil {
		return requests.CommitResponse{}, fmt.Errorf("invalid manifest: %w", err)
	}

	incoming, err := workspace.BuildWorkspaceRecord(req.Manifest)
	if err != nil {
		return requests.CommitResponse{}, err
	}

	unlock := d.lockWorkspace(req.WorkspaceID)
	defer unlock()

	committed, exists := d.wsRegistry.Get(req.WorkspaceID)
	var committedHashes map[values.ServiceName]hashing.Hash

	if exists {
		if cur := committed.Hash.String(); req.ExpectedRevision != cur {
			d.logger.Warn("commit rejected due to revision mismatch",
				"workspace", req.WorkspaceID.String(),
				"expected", cur,
				"provided", req.ExpectedRevision,
			)
			return requests.CommitResponse{}, ErrWrongRevision{
				expected: cur,
				provided: req.ExpectedRevision,
			}
		}

		committedHashes = committed.ServiceHashes
	} else if req.ExpectedRevision != "" {
		return requests.CommitResponse{}, ErrWrongRevision{expected: "", provided: req.ExpectedRevision}
	}

	diff := diff.ComputeDiff(committedHashes, incoming.ServiceHashes)
	err = d.wsRegistry.Commit(req.WorkspaceID, incoming)
	if err != nil {
		d.logger.Error("failed to save workspace commit to registry", "workspace", req.WorkspaceID.String(), "error", err)
		return requests.CommitResponse{}, err
	}

	d.logger.Info("workspace committed successfully",
		"workspace", req.WorkspaceID.String(),
		"revision", incoming.Hash.String(),
		"added", len(diff.Added),
		"removed", len(diff.Removed),
		"changed", len(diff.Updated),
	)

	return requests.CommitResponse{
		ServicesAdded:   diff.Added,
		ServicesRemoved: diff.Removed,
		ServicesChanged: diff.Updated,
		Revision:        incoming.Hash.String(),
	}, nil
}

func (d *Daemon) CreateTask() (*TaskSession, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.rootCtx == nil {
		return nil, ErrDaemonNotStarted
	}
	if d.stopping || d.rootCtx.Err() != nil {
		return nil, ErrDaemonStopping
	}

	sCtx, sCancel := context.WithCancel(d.rootCtx)
	sID := values.NewTaskID()

	d.logger.Info("creating new task session", "session_id", sID.String())

	runner := phase.NewRunner(d.rtRegistry, d.wsLock, d.runtime, d.logM, sCtx)
	session := NewTask(sCtx, sCancel, sID, d.wsRegistry, d.rtRegistry, d.wsLock, runner)
	stop := context.AfterFunc(sCtx, session.Close)

	d.sessWG.Add(1)
	var once sync.Once
	session.onDone = func() {
		once.Do(func() {
			stop()
			sCancel()
			d.mu.Lock()
			delete(d.sessions, sID)
			d.mu.Unlock()
			d.sessWG.Done()
			d.logger.Info("task done; remove")
		})
	}
	d.sessions[sID] = session
	return session, nil
}

func (d *Daemon) ListTasks() []*TaskSession {
	d.mu.Lock()
	defer d.mu.Unlock()

	sessions := make([]*TaskSession, 0, len(d.sessions))
	for _, s := range d.sessions {
		sessions = append(sessions, s)
	}
	return sessions
}

func (d *Daemon) GetTask(id values.TaskID) (*TaskSession, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	s, exists := d.sessions[id]
	if !exists {
		return nil, ErrSessionNotExists(id)
	}

	return s, nil
}
