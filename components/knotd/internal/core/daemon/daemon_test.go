package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain/requests"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/lock"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/registry"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/registry/workspace"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/supervisor"
	dRuntime "github.com/kand1ss/knot-ops/components/knotd/internal/core/supervisor/runtime"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

type (
	manifestT = domain.WorkspaceManifest
	recordT   = workspace.Record
	handleT   = registry.ServiceHandle
)

func newWorkspaceRegistry() registry.WorkspaceRegistry {
	return workspace.NewInMemoryWorkspaceRegistry()
}

func newWorkspaceLock() *lock.WorkspaceLock {
	return lock.NewWorkspaceLock()
}

func newManifest(specs ...domain.ServiceSpec) manifestT {
	return domain.NewWorkspaceManifest(specs...)
}

func newHandle(ws values.WorkspaceID, service string) handleT {
	return handleT{Workspace: ws, Service: values.ServiceName(service)}
}

const (
	// posTimeout bounds every positive wait ("X must eventually happen").
	posTimeout = 2 * time.Second
	// negWindow is the observation window for negative assertions ("X must NOT
	// happen yet"). A too-short window can only cause false PASSES, never false
	// failures, so this suite is not flaky - just slightly weaker on loaded CI.
	negWindow = 50 * time.Millisecond
)

// Daemon captures slog.Default() in NewDaemon; silence it before any test runs.
// Tests that hammer CreateTask would otherwise emit one Info line per call.
func init() { slog.SetDefault(slog.New(slog.DiscardHandler)) }

// ---------------------------------------------------------------------------
// Fakes
// ---------------------------------------------------------------------------

func svc(name string, deps ...string) domain.ServiceSpec {
	depsM := make([]values.ServiceName, 0, len(deps))
	for _, d := range deps {
		depsM = append(depsM, values.ServiceName(d))
	}
	return domain.ServiceSpec{Name: values.ServiceName(name), Command: "run-" + name, Depends: depsM}
}

// failingCommitRegistry injects a Commit failure; everything else delegates.
type failingCommitRegistry struct {
	registry.WorkspaceRegistry
	err error
}

func (f failingCommitRegistry) Commit(values.WorkspaceID, recordT) error { return f.err }

// recordingRuntimeRegistry records Remove calls. The embedded interface is nil on
// purpose: Daemon only calls Remove directly, any other call panics loudly.
type recordingRuntimeRegistry struct {
	registry.RuntimeRegistry

	mu      sync.Mutex
	handles []handleT
	removed []handleT
	err     error
}

func (r *recordingRuntimeRegistry) ListAll() []handleT {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.handles)
}

func (r *recordingRuntimeRegistry) Remove(h handleT) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.removed = append(r.removed, h)
	if r.err != nil {
		return r.err
	}

	i := slices.IndexFunc(r.handles, func(c handleT) bool {
		return c.Workspace == h.Workspace && c.Service == h.Service
	})
	if i < 0 {
		return nil
	}

	if r.handles[i].Handle != h.Handle {
		return registry.ErrHandleNotMatch
	}
	r.handles = slices.Delete(r.handles, i, i+1)
	return nil
}

func (r *recordingRuntimeRegistry) setHandles(handles ...handleT) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.handles = slices.Clone(handles)
}

func (r *recordingRuntimeRegistry) removedCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return len(r.removed)
}

func (r *recordingRuntimeRegistry) snapshot() []handleT {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.removed)
}

func (r *recordingRuntimeRegistry) setErr(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
}

// fakeSupervisor satisfies eventSource (see the seam patch in the analysis).
// The events channel is unbuffered: a completed send proves the Daemon's loop
// has received the event, which several ordering tests rely on.
type fakeSupervisor struct {
	events    chan supervisor.Event
	runCalls  atomic.Int32
	closeOnce sync.Once
}

func newFakeSupervisor() *fakeSupervisor {
	return &fakeSupervisor{events: make(chan supervisor.Event)}
}

func (f *fakeSupervisor) Events() <-chan supervisor.Event { return f.events }

func (f *fakeSupervisor) Run(ctx context.Context) {
	f.runCalls.Add(1)
	<-ctx.Done()
}

func (f *fakeSupervisor) send(t *testing.T, ev supervisor.Event) {
	t.Helper()
	select {
	case f.events <- ev:
	case <-time.After(posTimeout):
		t.Fatal("event loop did not accept the event (head-of-line blocking or loop exited)")
	}
}

// closeEvents simulates the supervisor closing its event stream on its own.
func (f *fakeSupervisor) closeEvents() {
	f.closeOnce.Do(func() { close(f.events) })
}

func exitEvent(ws values.WorkspaceID, service string) supervisor.Event {
	c := int32(137)
	return supervisor.Event{
		Status:   supervisor.EventExited,
		Handle:   newHandle(ws, service),
		ExitCode: &c,
	}
}

// ---------------------------------------------------------------------------
// Environment
// ---------------------------------------------------------------------------

type dEnv struct {
	d    *Daemon
	ws   registry.WorkspaceRegistry
	rt   *recordingRuntimeRegistry
	sup  *fakeSupervisor
	lock *lock.WorkspaceLock
}

func newEnv(t *testing.T) *dEnv { return newEnvWith(t, nil) }

// newEnvWith lets a test decorate the workspace registry (fault injection).
// runtime and logs.Manager are nil: Daemon only forwards them to phase.NewRunner
// and NewTask. ADAPT if either dereferences them at construction time.
func newEnvWith(t *testing.T, wrap func(registry.WorkspaceRegistry) registry.WorkspaceRegistry) *dEnv {
	t.Helper()

	ws := newWorkspaceRegistry()
	if wrap != nil {
		ws = wrap(ws)
	}
	e := &dEnv{
		ws:   ws,
		rt:   &recordingRuntimeRegistry{},
		sup:  newFakeSupervisor(),
		lock: newWorkspaceLock(),
	}
	e.d = NewDaemon(e.ws, e.rt, e.lock, nil, nil, e.sup)
	return e
}

// start runs Daemon.Start in the background, waits for readiness and registers a
// cleanup that shuts the daemon down and asserts Start returned. Contract for
// tests: every session you create must be finished (onDone) before the test
// ends, otherwise cleanup reports a leak.
func (e *dEnv) start(t *testing.T) {
	t.Helper()

	startReturned := make(chan struct{})
	go func() {
		defer close(startReturned)
		e.d.Start(context.Background())
	}()

	select {
	case <-e.d.Ready():
	case <-time.After(posTimeout):
		t.Fatal("daemon did not become ready")
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), posTimeout)
		defer cancel()
		if err := e.d.Shutdown(ctx); err != nil {
			t.Errorf("cleanup Shutdown: %v (test leaked an unfinished session or handler)", err)
		}
		select {
		case <-startReturned:
		case <-time.After(posTimeout):
			t.Error("Start() did not return after Shutdown")
		}
	})
}

func (e *dEnv) commit(t *testing.T, ws values.WorkspaceID, expectedRev string, m manifestT) requests.CommitResponse {
	t.Helper()
	resp, err := e.d.Commit(requests.CommitRequest{
		WorkspaceID:      ws,
		Manifest:         m,
		ExpectedRevision: expectedRev,
	})
	if err != nil {
		t.Fatalf("Commit(%s, rev=%q): %v", ws.String(), expectedRev, err)
	}
	return resp
}

// captureHandler records slog records so tests can assert on log LEVELS.
type captureHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r)
	return nil
}

func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureHandler) errorCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.records {
		if r.Level >= slog.LevelError {
			n++
		}
	}
	return n
}

// captureLogs swaps the daemon's logger. Call BEFORE start(): no goroutine
// reads d.logger yet, so the assignment is race-free.
func (e *dEnv) captureLogs() *captureHandler {
	h := &captureHandler{}
	e.d.logger = slog.New(h)
	return h
}

// ---------------------------------------------------------------------------
// Sync / inspection helpers
// ---------------------------------------------------------------------------

// blockedFor reports true if ch stays open for the whole window.
func blockedFor(ch <-chan struct{}, window time.Duration) bool {
	select {
	case <-ch:
		return false
	case <-time.After(window):
		return true
	}
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(posTimeout):
		t.Fatalf("timeout waiting for: %s", what)
	}
}

func eventually(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(posTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// names renders any slice of service names into a sorted []string, independent
// of the concrete element type (string alias, struct with String(), ...).
func names[T any](in []T) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		out = append(out, fmt.Sprint(v))
	}
	slices.Sort(out)
	return out
}

func sessionIDs(d *Daemon) []values.TaskID {
	d.mu.Lock()
	defer d.mu.Unlock()
	ids := make([]values.TaskID, 0, len(d.sessions))
	for id := range d.sessions {
		ids = append(ids, id)
	}
	return ids
}

func isStopping(d *Daemon) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.rootCtx != nil && d.rootCtx.Err() != nil
}

func handshakeAsync(e *dEnv, ws values.WorkspaceID, m manifestT) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = e.d.Handshake(requests.HandshakeRequest{WorkspaceID: ws, Manifest: m})
	}()
	return done
}

func commitAsync(e *dEnv, ws values.WorkspaceID, rev string, m manifestT) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = e.d.Commit(requests.CommitRequest{WorkspaceID: ws, Manifest: m, ExpectedRevision: rev})
	}()
	return done
}

var (
	wsA = values.NewWorkspaceId()
	wsB = values.NewWorkspaceId()
)

// ===========================================================================
// Handshake
// ===========================================================================

func TestHandshake_UnregisteredWorkspace(t *testing.T) {
	e := newEnv(t)

	resp, err := e.d.Handshake(requests.HandshakeRequest{WorkspaceID: wsA, Manifest: newManifest(svc("api"))})
	if err != nil {
		t.Fatalf("Handshake: %v", err)
	}
	if resp.State != requests.ManifestSyncStateUnregistered {
		t.Errorf("state = %v, want Unregistered", resp.State)
	}
	if resp.Revision != "" {
		t.Errorf("revision = %q, want empty for unregistered workspace", resp.Revision)
	}
}

func TestHandshake_AgainstCommittedWorkspace(t *testing.T) {
	base := func() manifestT { return newManifest(svc("api"), svc("db", "api")) }

	cases := []struct {
		name     string
		incoming manifestT
		want     requests.ManifestSyncState
	}{
		{"identical", base(), requests.ManifestSyncStateInSync},
		// Drift detection must be order-insensitive. If this fails, the bug is in
		// hash canonicalisation (Combine fold), not in the test.
		{"reordered services", newManifest(svc("db", "api"), svc("api")), requests.ManifestSyncStateInSync},
		{"changed command", newManifest(domain.ServiceSpec{Name: "api", Command: "other"}, svc("db", "api")), requests.ManifestSyncStateOutOfSync},
		{"service added", newManifest(svc("api"), svc("db", "api"), svc("cache")), requests.ManifestSyncStateOutOfSync},
		{"service removed", newManifest(svc("api")), requests.ManifestSyncStateOutOfSync},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			committed := e.commit(t, wsA, "", base())

			resp, err := e.d.Handshake(requests.HandshakeRequest{WorkspaceID: wsA, Manifest: tc.incoming})
			if err != nil {
				t.Fatalf("Handshake: %v", err)
			}
			if resp.State != tc.want {
				t.Errorf("state = %v, want %v", resp.State, tc.want)
			}
			// Revision always reflects the COMMITTED record, never the incoming one.
			if resp.Revision != committed.Revision {
				t.Errorf("revision = %q, want committed %q", resp.Revision, committed.Revision)
			}
		})
	}
}

func TestHandshake_WorkspaceReadLockSemantics(t *testing.T) {
	m := newManifest(svc("api"))

	t.Run("blocked by writer on same workspace", func(t *testing.T) {
		e := newEnv(t)
		e.commit(t, wsA, "", m)

		unlock := e.d.lockWorkspace(wsA)
		done := handshakeAsync(e, wsA, m)
		if !blockedFor(done, negWindow) {
			unlock()
			t.Fatal("Handshake completed while the workspace write lock was held")
		}
		unlock()
		waitClosed(t, done, "Handshake after writer released")
	})

	t.Run("not blocked by other readers", func(t *testing.T) {
		e := newEnv(t)
		e.commit(t, wsA, "", m)

		unlock := e.d.readLockWorkspace(wsA)
		defer unlock()
		waitClosed(t, handshakeAsync(e, wsA, m), "Handshake alongside another reader")
	})

	t.Run("not blocked by writer on another workspace", func(t *testing.T) {
		e := newEnv(t)
		e.commit(t, wsB, "", m)

		unlock := e.d.lockWorkspace(wsA)
		defer unlock()
		waitClosed(t, handshakeAsync(e, wsB, m), "Handshake on an unrelated workspace")
	})
}

// ===========================================================================
// Commit
// ===========================================================================

func TestCommit_NewWorkspace(t *testing.T) {
	e := newEnv(t)

	resp := e.commit(t, wsA, "", newManifest(svc("api"), svc("db", "api")))

	if got := names(resp.ServicesAdded); !equal(got, []string{"api", "db"}) {
		t.Errorf("added = %v, want [api db]", got)
	}
	if len(resp.ServicesRemoved) != 0 || len(resp.ServicesChanged) != 0 {
		t.Errorf("removed=%v changed=%v, want both empty", resp.ServicesRemoved, resp.ServicesChanged)
	}
	rec, ok := e.ws.Get(wsA)
	if !ok {
		t.Fatal("workspace not present in registry after Commit")
	}
	if rec.Hash.String() != resp.Revision {
		t.Errorf("registry revision %q != response revision %q", rec.Hash.String(), resp.Revision)
	}
}

func TestCommit_NewWorkspaceRejectsNonEmptyExpectedRevision(t *testing.T) {
	e := newEnv(t)

	_, err := e.d.Commit(requests.CommitRequest{
		WorkspaceID:      wsA,
		Manifest:         newManifest(svc("api")),
		ExpectedRevision: "bogus",
	})

	var wrong ErrWrongRevision
	if !errors.As(err, &wrong) {
		t.Fatalf("err = %v, want ErrWrongRevision", err)
	}
	if wrong.expected != "" || wrong.provided != "bogus" {
		t.Errorf("ErrWrongRevision = %+v, want expected=\"\" provided=\"bogus\"", wrong)
	}
	if _, ok := e.ws.Get(wsA); ok {
		t.Error("rejected commit must not register the workspace")
	}
}

func TestCommit_StaleRevisionRejectedAndStateUntouched(t *testing.T) {
	e := newEnv(t)
	base := e.commit(t, wsA, "", newManifest(svc("api")))

	_, err := e.d.Commit(requests.CommitRequest{
		WorkspaceID:      wsA,
		Manifest:         newManifest(svc("api"), svc("db")),
		ExpectedRevision: "stale",
	})

	var wrong ErrWrongRevision
	if !errors.As(err, &wrong) {
		t.Fatalf("err = %v, want ErrWrongRevision", err)
	}
	if wrong.expected != base.Revision || wrong.provided != "stale" {
		t.Errorf("ErrWrongRevision = %+v, want expected=%q provided=\"stale\"", wrong, base.Revision)
	}
	rec, _ := e.ws.Get(wsA)
	if rec.Hash.String() != base.Revision {
		t.Errorf("registry mutated by rejected commit: %q != %q", rec.Hash.String(), base.Revision)
	}
}

func TestCommit_DiffAddedRemovedChanged(t *testing.T) {
	e := newEnv(t)
	base := e.commit(t, wsA, "", newManifest(svc("a"), svc("b"), svc("c")))

	next := newManifest(
		domain.ServiceSpec{Name: "b", Command: "changed"}, // changed
		svc("c"), // unchanged
		svc("d"), // added; "a" removed
	)
	resp := e.commit(t, wsA, base.Revision, next)

	if got := names(resp.ServicesAdded); !equal(got, []string{"d"}) {
		t.Errorf("added = %v, want [d]", got)
	}
	if got := names(resp.ServicesRemoved); !equal(got, []string{"a"}) {
		t.Errorf("removed = %v, want [a]", got)
	}
	if got := names(resp.ServicesChanged); !equal(got, []string{"b"}) {
		t.Errorf("changed = %v, want [b]", got)
	}
	if resp.Revision == base.Revision {
		t.Error("revision must advance after a real change")
	}

	// Round-trip: the new manifest must now be reported InSync.
	hs, err := e.d.Handshake(requests.HandshakeRequest{WorkspaceID: wsA, Manifest: next})
	if err != nil || hs.State != requests.ManifestSyncStateInSync || hs.Revision != resp.Revision {
		t.Errorf("post-commit handshake = (%+v, %v), want InSync at %q", hs, err, resp.Revision)
	}
}

func TestCommit_NoOpKeepsRevisionAndEmptyDiff(t *testing.T) {
	e := newEnv(t)
	m := newManifest(svc("api"))
	base := e.commit(t, wsA, "", m)

	resp := e.commit(t, wsA, base.Revision, m)

	if resp.Revision != base.Revision {
		t.Errorf("revision changed on no-op commit: %q -> %q", base.Revision, resp.Revision)
	}
	if len(resp.ServicesAdded)+len(resp.ServicesRemoved)+len(resp.ServicesChanged) != 0 {
		t.Errorf("no-op commit produced a diff: %+v", resp)
	}
}

func TestCommit_CyclicDependencyRejectedBeforeAnyState(t *testing.T) {
	e := newEnv(t)

	_, err := e.d.Commit(requests.CommitRequest{
		WorkspaceID: wsA,
		Manifest:    newManifest(svc("a", "b"), svc("b", "a")),
	})

	if err == nil {
		t.Fatal("cyclic manifest must be rejected")
	}
	if _, ok := e.ws.Get(wsA); ok {
		t.Error("rejected commit must not register the workspace")
	}
}

func TestCommit_RegistryFailurePropagatesWithoutPartialState(t *testing.T) {
	boom := errors.New("disk on fire")
	e := newEnvWith(t, func(r registry.WorkspaceRegistry) registry.WorkspaceRegistry {
		return failingCommitRegistry{WorkspaceRegistry: r, err: boom}
	})

	_, err := e.d.Commit(requests.CommitRequest{WorkspaceID: wsA, Manifest: newManifest(svc("api"))})

	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	if _, ok := e.ws.Get(wsA); ok {
		t.Error("failed commit must not leave a record behind")
	}
}

func TestCommit_TakesWorkspaceWriteLock(t *testing.T) {
	e := newEnv(t)
	base := e.commit(t, wsA, "", newManifest(svc("api")))

	unlock := e.d.readLockWorkspace(wsA)
	done := commitAsync(e, wsA, base.Revision, newManifest(svc("api"), svc("db")))
	if !blockedFor(done, negWindow) {
		unlock()
		t.Fatal("Commit completed while a reader held the workspace lock")
	}
	unlock()
	waitClosed(t, done, "Commit after reader released")
}

// The revision check + registry write must be one atomic step per workspace:
// N writers racing on the same ExpectedRevision -> exactly one winner.
func TestCommit_ConcurrentSameRevisionExactlyOneWins(t *testing.T) {
	e := newEnv(t)
	base := e.commit(t, wsA, "", newManifest(svc("api")))

	const writers = 32
	var won, lost atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup

	for i := range writers {
		wg.Go(func() {
			<-start
			_, err := e.d.Commit(requests.CommitRequest{
				WorkspaceID:      wsA,
				Manifest:         newManifest(domain.ServiceSpec{Name: "api", Command: fmt.Sprintf("run-%d", i)}),
				ExpectedRevision: base.Revision,
			})
			var wrong ErrWrongRevision
			switch {
			case err == nil:
				won.Add(1)
			case errors.As(err, &wrong):
				lost.Add(1)
			default:
				t.Errorf("writer %d: unexpected error: %v", i, err)
			}
		})
	}
	close(start)
	wg.Wait()

	if won.Load() != 1 || lost.Load() != writers-1 {
		t.Errorf("won=%d lost=%d, want 1/%d", won.Load(), lost.Load(), writers-1)
	}
}

func TestCommit_DifferentWorkspacesDoNotInterfere(t *testing.T) {
	e := newEnv(t)

	const workspaces = 16
	var wg sync.WaitGroup
	for i := range workspaces {
		wg.Go(func() {
			ws := values.NewWorkspaceId()
			if _, err := e.d.Commit(requests.CommitRequest{WorkspaceID: ws, Manifest: newManifest(svc("api"))}); err != nil {
				t.Errorf("workspace %d: %v", i, err)
			}
		})
	}
	wg.Wait()
}

func TestCommit_NonExistentDependencyRejectedBeforeAnyState(t *testing.T) {
	e := newEnv(t)

	_, err := e.d.Commit(requests.CommitRequest{
		WorkspaceID: wsA,
		Manifest:    newManifest(svc("api", "postgres")),
	})

	if err == nil {
		t.Fatal("manifest with non-existent dependency must be rejected")
	}

	if _, ok := e.ws.Get(wsA); ok {
		t.Error("rejected commit must not register the workspace")
	}
}

func TestCommit_AllowsDependenciesDeclaredAfterDependent(t *testing.T) {
	e := newEnv(t)

	_, err := e.d.Commit(requests.CommitRequest{
		WorkspaceID: wsA,
		Manifest: newManifest(
			svc("api", "postgres"),
			svc("postgres"),
		),
	})

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, ok := e.ws.Get(wsA); !ok {
		t.Fatal("workspace was not registered")
	}
}

// ===========================================================================
// Task sessions
// ===========================================================================

func TestCreateTask_BeforeStartFails(t *testing.T) {
	e := newEnv(t)

	s, err := e.d.CreateTask()

	if !errors.Is(err, ErrDaemonNotStarted) || s != nil {
		t.Fatalf("CreateTask = (%v, %v), want (nil, ErrDaemonNotStarted)", s, err)
	}
}

func TestCreateTask_DuringShutdownFails(t *testing.T) {
	e := newEnv(t)
	e.start(t)

	// Keep Shutdown in progress until the assertion is completed.
	release := make(chan struct{})

	e.d.wg.Add(1)
	go func() {
		defer e.d.wg.Done()
		<-release
	}()

	rootDone := e.d.rootCtx.Done()

	shutdownCtx, cancel := context.WithTimeout(
		context.Background(),
		posTimeout*2,
	)
	defer cancel()

	shutdownResult := make(chan error, 1)

	go func() {
		shutdownResult <- e.d.Shutdown(shutdownCtx)
	}()

	// Cancellation happens under d.mu and marks the shutdown
	// linearization point.
	select {
	case <-rootDone:
	case <-time.After(posTimeout):
		close(release)
		t.Fatal("Shutdown did not cancel root context")
	}

	// Shutdown is still blocked by the test goroutine in d.wg.
	session, err := e.d.CreateTask()

	if session != nil || !errors.Is(err, ErrDaemonStopping) {
		close(release)
		t.Fatalf(
			"CreateTask during Shutdown = (%v, %v), want (nil, ErrDaemonStopping)",
			session,
			err,
		)
	}

	close(release)

	select {
	case err := <-shutdownResult:
		if err != nil {
			t.Fatalf("Shutdown() = %v, want nil", err)
		}

	case <-time.After(posTimeout):
		t.Fatal("Shutdown did not finish after releasing blocked goroutine")
	}
}

func TestCreateTask_RacingWithShutdown(t *testing.T) {
	e := newEnv(t)
	e.start(t)

	start := make(chan struct{})

	type createResult struct {
		session *TaskSession
		err     error
	}

	createResultCh := make(chan createResult, 1)
	shutdownResultCh := make(chan error, 1)

	go func() {
		<-start

		session, err := e.d.CreateTask()
		createResultCh <- createResult{
			session: session,
			err:     err,
		}
	}()

	go func() {
		<-start

		ctx, cancel := context.WithTimeout(
			context.Background(),
			posTimeout,
		)
		defer cancel()

		shutdownResultCh <- e.d.Shutdown(ctx)
	}()

	close(start)

	var result createResult

	select {
	case result = <-createResultCh:
	case <-time.After(posTimeout):
		t.Fatal("CreateTask did not return")
	}

	// CreateTask has only two valid outcomes:
	// 1. It acquired d.mu before Shutdown and created a session.
	// 2. Shutdown acquired d.mu first and rejected creation.
	switch {
	case result.err == nil:
		if result.session == nil {
			t.Fatal("CreateTask returned nil session without error")
		}

		// If creation won the race, the session must be closed
		// so Shutdown can finish.
		result.session.Close()

	case errors.Is(result.err, ErrDaemonStopping):
		if result.session != nil {
			t.Fatalf(
				"CreateTask returned session with ErrDaemonStopping: %v",
				result.session,
			)
		}

	default:
		t.Fatalf(
			"CreateTask returned unexpected result: session=%v, err=%v",
			result.session,
			result.err,
		)
	}

	select {
	case err := <-shutdownResultCh:
		if err != nil {
			t.Fatalf("Shutdown() = %v, want nil", err)
		}

	case <-time.After(posTimeout):
		t.Fatal("Shutdown did not finish after CreateTask race")
	}
}

func TestCreateTask_AfterShutdownFails(t *testing.T) {
	e := newEnv(t)
	e.start(t)

	ctx, cancel := context.WithTimeout(context.Background(), posTimeout)
	defer cancel()
	if err := e.d.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	if _, err := e.d.CreateTask(); !errors.Is(err, ErrDaemonStopping) {
		t.Fatalf("err = %v, want ErrDaemonStopping", err)
	}
}

func TestSession_RegisteredThenDeregisteredOnDone(t *testing.T) {
	e := newEnv(t)
	e.start(t)

	s, err := e.d.CreateTask()
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	ids := sessionIDs(e.d)
	if len(ids) != 1 {
		t.Fatalf("sessions = %d, want 1", len(ids))
	}
	if got, err := e.d.GetTask(ids[0]); err != nil || got != s {
		t.Errorf("GetTask = (%p, %v), want (%p, nil)", got, err, s)
	}
	if list := e.d.ListTasks(); len(list) != 1 || list[0] != s {
		t.Errorf("ListTasks = %v, want [%p]", list, s)
	}

	s.onDone()

	_, err = e.d.GetTask(ids[0])
	var missing ErrSessionNotExists
	if !errors.As(err, &missing) || values.TaskID(missing) != ids[0] {
		t.Errorf("GetTask after onDone = %v, want ErrSessionNotExists(%v)", err, ids[0])
	}
	if n := len(e.d.ListTasks()); n != 0 {
		t.Errorf("ListTasks after onDone = %d, want 0", n)
	}
}

func TestSession_IDsAreUnique(t *testing.T) {
	e := newEnv(t)
	e.start(t)

	seen := map[values.TaskID]struct{}{}
	var sessions []*TaskSession
	for range 16 {
		s, err := e.d.CreateTask()
		if err != nil {
			t.Fatalf("CreateTask: %v", err)
		}
		sessions = append(sessions, s)
	}
	for _, id := range sessionIDs(e.d) {
		seen[id] = struct{}{}
	}
	if len(seen) != len(sessions) {
		t.Errorf("unique ids = %d, want %d", len(seen), len(sessions))
	}
	for _, s := range sessions {
		s.onDone()
	}
}

func TestGetTask_UnknownID(t *testing.T) {
	e := newEnv(t)

	id := values.NewTaskID()
	_, err := e.d.GetTask(id)

	var missing ErrSessionNotExists
	if !errors.As(err, &missing) || values.TaskID(missing) != id {
		t.Fatalf("err = %v, want ErrSessionNotExists(%v)", err, id)
	}
}

// KNOWN-FAILING against the current daemon.go: onDone is not idempotent, the
// second call drives sessWG negative and panics (and a negative counter makes
// every later Shutdown hang). Passes once the closure is wrapped in sync.Once
// (patch in the analysis). The invariant must be enforced by the closure's
// OWNER, not by every caller of TaskSession.
func TestSession_OnDoneIsIdempotent(t *testing.T) {
	e := newEnv(t)
	e.start(t)

	s, err := e.d.CreateTask()
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	s.onDone()

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("second onDone panicked: %v", r)
		}
	}()
	s.onDone()
}

func TestSession_CancelIsIdempotent(t *testing.T) {
	e := newEnv(t)
	e.start(t)

	s, err := e.d.CreateTask()
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	s.Close()
	s.Close()

	if got := len(e.d.ListTasks()); got != 0 {
		t.Errorf("sessions after Cancel = %d, want 0", got)
	}
}

// ===========================================================================
// Lifecycle: Start / Ready / Shutdown
// ===========================================================================

func TestReady_ClosedOnlyAfterStart(t *testing.T) {
	e := newEnv(t)

	select {
	case <-e.d.Ready():
		t.Fatal("Ready closed before Start")
	default:
	}

	e.start(t)

	select {
	case <-e.d.Ready():
	default:
		t.Fatal("Ready not closed after Start")
	}
}

func TestStart_SecondCallIsRejected(t *testing.T) {
	e := newEnv(t)
	e.start(t)
	eventually(t, func() bool { return e.sup.runCalls.Load() == 1 }, "supervisor.Run entered")

	e.d.mu.Lock()
	ctxBefore := e.d.rootCtx
	e.d.mu.Unlock()

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		e.d.Start(context.Background())
	}()
	waitClosed(t, returned, "second Start must return immediately")

	e.d.mu.Lock()
	ctxAfter := e.d.rootCtx
	e.d.mu.Unlock()
	if ctxBefore != ctxAfter {
		t.Error("second Start replaced rootCtx")
	}
	if n := e.sup.runCalls.Load(); n != 1 {
		t.Errorf("supervisor.Run calls = %d, want 1", n)
	}
}

func TestShutdown_NeverStartedIsNoop(t *testing.T) {
	e := newEnv(t)

	if err := e.d.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown on never-started daemon: %v", err)
	}
}

func TestShutdown_Idempotent(t *testing.T) {
	e := newEnv(t)
	e.start(t)

	for i := range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), posTimeout)
		err := e.d.Shutdown(ctx)
		cancel()
		if err != nil {
			t.Fatalf("Shutdown #%d: %v", i, err)
		}
	}
}

func TestShutdown_WaitsForActiveSessions(t *testing.T) {
	e := newEnv(t)
	e.start(t)

	s, err := e.d.CreateTask()
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	if err := s.beginWork(); err != nil {
		t.Fatalf("beginWork: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(
			context.Background(),
			10*time.Second,
		)
		defer cancel()

		done <- e.d.Shutdown(ctx)
	}()

	eventually(t, func() bool {
		return isStopping(e.d)
	}, "daemon to enter stopping state")

	select {
	case err := <-done:
		t.Fatalf("Shutdown returned (%v) while work was still active", err)
	case <-time.After(negWindow):
	}

	s.finishWork()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	case <-time.After(posTimeout):
		t.Fatal("Shutdown did not return after the last operation finished")
	}
}

func TestShutdown_DeadlineExceededWhenSessionNeverFinishes(t *testing.T) {
	e := newEnv(t)
	e.start(t)

	s, err := e.d.CreateTask()
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	if err := s.beginWork(); err != nil {
		t.Fatalf("beginWork: %v", err)
	}

	ctx, cancel := context.WithTimeout(
		context.Background(),
		50*time.Millisecond,
	)
	defer cancel()

	err = e.d.Shutdown(ctx)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Shutdown error = %v, want context.DeadlineExceeded", err)
	}

	// Завершаем искусственно удерживаемую операцию,
	// чтобы не оставить сессию незавершённой для cleanup.
	s.finishWork()
}

func TestShutdown_RetiresIdleSessions(t *testing.T) {
	e := newEnv(t)
	e.start(t)

	s, err := e.d.CreateTask()
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	if got := len(e.d.ListTasks()); got != 1 {
		t.Fatalf("sessions before shutdown = %d, want 1", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), posTimeout)
	defer cancel()

	if err := e.d.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown with idle session: %v", err)
	}

	if got := len(e.d.ListTasks()); got != 0 {
		t.Errorf("sessions after shutdown = %d, want 0", got)
	}

	if err := e.d.Shutdown(ctx); err != nil {
		t.Errorf("second Shutdown: %v", err)
	}

	_ = s
}

type recordingRunHandle struct {
	mu sync.Mutex

	id        string
	exited    chan struct{}
	exitOnce  sync.Once
	stopCalls int
	stopErr   error
	onStop    func()
}

func newRecordingRunHandle(id string) *recordingRunHandle {
	return &recordingRunHandle{
		id:     id,
		exited: make(chan struct{}),
	}
}

func (h *recordingRunHandle) ID() string {
	return h.id
}

func (h *recordingRunHandle) Exited() <-chan struct{} {
	return h.exited
}

func (h *recordingRunHandle) Stop(
	ctx context.Context,
	grace time.Duration,
) error {
	h.mu.Lock()
	h.stopCalls++
	err := h.stopErr
	onStop := h.onStop
	h.mu.Unlock()

	h.exitOnce.Do(func() {
		close(h.exited)
	})

	if onStop != nil {
		onStop()
	}

	return err
}

func (h *recordingRunHandle) Inspect(
	ctx context.Context,
) (dRuntime.Status, error) {
	return dRuntime.Status{}, nil
}

func (h *recordingRunHandle) DrainLogs() error {
	return nil
}

func (h *recordingRunHandle) calls() int {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.stopCalls
}

func TestShutdown_StopsRunningServices(t *testing.T) {
	e := newEnv(t)

	wsID := values.NewWorkspaceId()

	services := []string{
		"backend",
		"database",
		"frontend",
	}

	handles := make([]handleT, 0, len(services))
	runHandles := make([]*recordingRunHandle, 0, len(services))

	for _, service := range services {
		service := service

		h := newHandle(wsID, service)
		rh := newRecordingRunHandle(service)

		h.Handle = rh

		// Every successful Stop causes Supervisor to observe Exited.
		rh.onStop = func() {
			code := int32(0)
			e.sup.send(t, supervisor.Event{
				Status:   supervisor.EventExited,
				Handle:   h,
				ExitCode: &code,
			})
		}

		handles = append(handles, h)
		runHandles = append(runHandles, rh)
	}

	e.rt.setHandles(handles...)

	e.start(t)

	ctx, cancel := context.WithTimeout(
		context.Background(),
		posTimeout,
	)
	defer cancel()

	if err := e.d.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown() error = %v, want nil", err)
	}

	// Every process must have received exactly one Stop call
	// and must have exited.
	for i, rh := range runHandles {
		if got := rh.calls(); got != 1 {
			t.Errorf(
				"service %q Stop calls = %d, want 1",
				services[i],
				got,
			)
		}

		select {
		case <-rh.Exited():
		default:
			t.Errorf(
				"service %q has not exited after Shutdown",
				services[i],
			)
		}
	}

	if got := len(e.rt.ListAll()); got != 0 {
		t.Errorf(
			"active handles after shutdown = %d, want 0",
			got,
		)
	}
}

func TestShutdown_ConcurrentCallersWaitForSameShutdown(t *testing.T) {
	e := newEnv(t)
	e.start(t)

	// Keep shutdown in progress until all callers have joined.
	release := make(chan struct{})

	e.d.wg.Add(1)
	go func() {
		defer e.d.wg.Done()
		<-release
	}()

	const callers = 5

	type result struct {
		id  int
		err error
	}

	started := make(chan struct{}, callers)
	results := make(chan result, callers)

	ctx, cancel := context.WithTimeout(
		context.Background(),
		posTimeout*3,
	)
	defer cancel()

	rootDone := e.d.rootCtx.Done()

	for i := 0; i < callers; i++ {
		go func(id int) {
			started <- struct{}{}

			results <- result{
				id:  id,
				err: e.d.Shutdown(ctx),
			}
		}(i)
	}

	// Wait until shutdown reaches its linearization point.
	select {
	case <-rootDone:
	case <-time.After(posTimeout):
		close(release)
		t.Fatal("Shutdown did not cancel root context")
	}

	// Ensure every caller has started its Shutdown invocation.
	for i := 0; i < callers; i++ {
		select {
		case <-started:
		case <-time.After(posTimeout):
			close(release)
			t.Fatal("not all Shutdown callers started")
		}
	}

	// Shutdown must not complete while the blocker is active.
	select {
	case got := <-results:
		close(release)
		t.Fatalf(
			"Shutdown caller %d returned before shutdown completed: %v",
			got.id,
			got.err,
		)
	default:
	}

	close(release)

	// Every caller must observe the same successful shutdown.
	for i := 0; i < callers; i++ {
		select {
		case got := <-results:
			if got.err != nil {
				t.Errorf(
					"Shutdown caller %d returned error: %v",
					got.id,
					got.err,
				)
			}

		case <-time.After(posTimeout):
			t.Fatal("not all Shutdown callers returned")
		}
	}
}

func TestShutdown_CallerDeadlineDoesNotCancelShutdown(t *testing.T) {
	e := newEnv(t)
	e.start(t)

	release := make(chan struct{})

	e.d.wg.Add(1)
	go func() {
		defer e.d.wg.Done()
		<-release
	}()

	shortCtx, cancel := context.WithTimeout(
		context.Background(),
		posTimeout,
	)
	defer cancel()

	// This caller must time out while shutdown is still running.
	err := e.d.Shutdown(shortCtx)

	if !errors.Is(err, context.DeadlineExceeded) {
		close(release)
		t.Fatalf(
			"Shutdown() error = %v, want context.DeadlineExceeded",
			err,
		)
	}

	// The shutdown itself must still be in progress.
	select {
	case <-e.d.shutdownDone:
		close(release)
		t.Fatal("shutdown completed despite the active blocker")
	default:
	}

	// A subsequent caller must be able to wait for the same shutdown.
	close(release)

	ctx, cancelWait := context.WithTimeout(
		context.Background(),
		posTimeout,
	)
	defer cancelWait()

	if err := e.d.Shutdown(ctx); err != nil {
		t.Fatalf("second Shutdown() error = %v, want nil", err)
	}

	select {
	case <-e.d.shutdownDone:
	default:
		t.Fatal("shutdownDone is not closed after successful shutdown")
	}
}

func TestShutdown_AfterCompletionIsIdempotent(t *testing.T) {
	e := newEnv(t)

	wsID := values.NewWorkspaceId()
	h := newHandle(wsID, "backend")
	rh := newRecordingRunHandle("backend")

	h.Handle = rh

	rh.onStop = func() {
		code := int32(0)
		e.sup.send(t, supervisor.Event{
			Status:   supervisor.EventExited,
			Handle:   h,
			ExitCode: &code,
		})
	}

	e.rt.setHandles(h)
	e.start(t)

	ctx, cancel := context.WithTimeout(
		context.Background(),
		posTimeout,
	)
	defer cancel()

	if err := e.d.Shutdown(ctx); err != nil {
		t.Fatalf("first Shutdown() error = %v", err)
	}

	if err := e.d.Shutdown(ctx); err != nil {
		t.Fatalf("second Shutdown() error = %v, want nil", err)
	}

	if got := rh.calls(); got != 1 {
		t.Errorf("Stop calls = %d, want 1", got)
	}
}

func TestShutdown_BeforeStartIsNoop(t *testing.T) {
	e := newEnv(t)

	ctx, cancel := context.WithTimeout(
		context.Background(),
		posTimeout,
	)
	defer cancel()

	if err := e.d.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown() before Start() error = %v, want nil", err)
	}
}

func TestShutdown_AfterUnexpectedSupervisorClosure(t *testing.T) {
	e := newEnv(t)
	logs := e.captureLogs()

	e.start(t)

	e.sup.closeEvents()

	select {
	case <-e.d.rootCtx.Done():
	case <-time.After(posTimeout):
		t.Fatal("unexpected events closure did not cancel root context")
	}

	ctx, cancel := context.WithTimeout(
		context.Background(),
		posTimeout,
	)
	defer cancel()

	if err := e.d.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown() error = %v, want nil", err)
	}

	if got := logs.errorCount(); got != 1 {
		t.Errorf(
			"error log count = %d, want 1",
			got,
		)
	}
}

func TestSession_CanceledDownRemainsRegisteredUntilRunnerExits(t *testing.T) {
	e := newEnv(t)
	e.start(t)

	s, err := e.d.CreateTask()
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	// Simulate an accepted Down operation whose Runner has not exited yet.
	if err := s.beginWork(); err != nil {
		t.Fatalf("beginWork: %v", err)
	}

	if got := len(e.d.ListTasks()); got != 1 {
		t.Fatalf("registered sessions = %d, want 1", got)
	}

	// Client cancels the session while Down is still executing.
	s.Close()

	// Cancellation must not remove the session prematurely.
	if got := len(e.d.ListTasks()); got != 1 {
		t.Fatalf("registered sessions after Close = %d, want 1", got)
	}

	// Shutdown must still wait for the active Runner.
	shutdownDone := make(chan error, 1)

	go func() {
		ctx, cancel := context.WithTimeout(
			context.Background(),
			10*time.Second,
		)
		defer cancel()

		shutdownDone <- e.d.Shutdown(ctx)
	}()

	eventually(t, func() bool {
		return isStopping(e.d)
	}, "daemon to enter stopping state")

	select {
	case err := <-shutdownDone:
		t.Fatalf("Shutdown returned before Runner exited: %v", err)
	case <-time.After(negWindow):
	}

	// Simulate Runner exit after it has released WorkspaceLock.
	s.finishWork()

	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(posTimeout):
		t.Fatal("Shutdown did not return after Runner exited")
	}

	if got := len(e.d.ListTasks()); got != 0 {
		t.Fatalf("registered sessions after Shutdown = %d, want 0", got)
	}
}

// Linearisation-point test for the comment in Shutdown: a CreateTask racing
// Shutdown must either fail with ErrDaemonStopping or be fully tracked by
// sessWG - never trigger "WaitGroup misuse: Add called concurrently with Wait".
func TestCreateTask_ConcurrentWithShutdown(t *testing.T) {
	const iterations, workers = 100, 8

	for i := range iterations {
		t.Run(fmt.Sprintf("iter-%d", i), func(t *testing.T) {
			e := newEnv(t)
			e.start(t)

			var created atomic.Int64
			var wg sync.WaitGroup
			for range workers {
				wg.Go(func() {
					var held []*TaskSession
					defer func() {
						for _, s := range held {
							s.onDone()
						}
					}()
					for {
						s, err := e.d.CreateTask()
						if err != nil {
							if !errors.Is(err, ErrDaemonStopping) {
								t.Errorf("CreateTask: %v, want ErrDaemonStopping", err)
							}
							return
						}
						created.Add(1)
						held = append(held, s)
					}
				})
			}

			for created.Load() == 0 {
				runtime.Gosched()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*posTimeout)
			defer cancel()
			if err := e.d.Shutdown(ctx); err != nil {
				t.Errorf("Shutdown: %v", err)
			}
			wg.Wait()

			if n := len(e.d.ListTasks()); n != 0 {
				t.Errorf("sessions left after Shutdown: %d", n)
			}
		})
	}
}

// ===========================================================================
// Supervisor event loop
// ===========================================================================

func TestSupervisorEvent_ExitedRemovesHandle(t *testing.T) {
	e := newEnv(t)
	e.start(t)

	e.sup.send(t, exitEvent(wsA, "api"))

	eventually(t, func() bool { return e.rt.removedCount() == 1 }, "Remove called")
	got := e.rt.snapshot()[0]
	if got.Workspace.String() != wsA.String() || fmt.Sprint(got.Service) != "api" {
		t.Errorf("removed handle = %+v, want (ws-a, api)", got)
	}
}

// Removal is serialised with the workspace lock AND must not head-of-line block
// the loop: while workspace A is locked, an event for B is still processed.
func TestSupervisorEvent_RemoveHonoursWorkspaceLockWithoutBlockingLoop(t *testing.T) {
	e := newEnv(t)
	e.start(t)

	unlock := e.d.lockWorkspace(wsA)
	released := false
	defer func() {
		if !released {
			unlock()
		}
	}()

	e.sup.send(t, exitEvent(wsA, "api"))
	e.sup.send(t, exitEvent(wsB, "db")) // fatal here == loop is blocked behind A

	eventually(t, func() bool { return e.rt.removedCount() == 1 }, "workspace B handled while A is locked")
	if got := e.rt.snapshot()[0]; got.Workspace.String() != wsB.String() {
		t.Fatalf("first removal = %s, want %s", got.Workspace.String(), wsB.String())
	}
	time.Sleep(negWindow)
	if n := e.rt.removedCount(); n != 1 {
		t.Fatalf("workspace A removed while its lock was held (removals=%d)", n)
	}

	unlock()
	released = true
	eventually(t, func() bool { return e.rt.removedCount() == 2 }, "workspace A handled after unlock")
}

func TestSupervisorEvent_RemoveErrorsDoNotKillLoop(t *testing.T) {
	cases := map[string]error{
		"stale handle": fmt.Errorf("wrapped: %w", registry.ErrHandleNotMatch),
		"hard failure": errors.New("boom"),
	}

	for name, rmErr := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.start(t)
			e.rt.setErr(rmErr)

			e.sup.send(t, exitEvent(wsA, "one"))
			eventually(t, func() bool { return e.rt.removedCount() == 1 }, "first removal attempted")

			// Loop must still be alive after the error path.
			e.sup.send(t, exitEvent(wsA, "two"))
			eventually(t, func() bool { return e.rt.removedCount() == 2 }, "second removal attempted")
		})
	}
}

func TestShutdown_WaitsForInflightEventHandlers(t *testing.T) {
	e := newEnv(t)
	e.start(t)

	unlock := e.d.lockWorkspace(wsA)
	released := false
	defer func() {
		if !released {
			unlock()
		}
	}()

	// Handler goroutine is now parked on the workspace lock.
	e.sup.send(t, exitEvent(wsA, "api"))

	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		done <- e.d.Shutdown(ctx)
	}()

	select {
	case err := <-done:
		t.Fatalf("Shutdown returned (%v) while an event handler was still in flight", err)
	case <-time.After(negWindow):
	}

	unlock()
	released = true

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	case <-time.After(posTimeout):
		t.Fatal("Shutdown did not return after the handler was released")
	}
	if n := e.rt.removedCount(); n != 1 {
		t.Errorf("removals = %d, want 1 (handler must complete before Shutdown returns)", n)
	}
}

// Contract: the supervisor closing its event stream while the daemon is still
// live means exit events will never be processed again and the runtime registry
// goes stale silently. The daemon must treat it as fatal: log at Error, begin
// stopping, and refuse new work. FAILS against the current daemon.go until the
// `!ok` branch cancels rootCtx (see patch in the reply).
func TestSupervisorEventsClosedUnexpectedly_StopsDaemon(t *testing.T) {
	e := newEnv(t)
	logs := e.captureLogs()
	e.start(t)

	e.sup.closeEvents()

	eventually(t, func() bool { return isStopping(e.d) }, "daemon to begin stopping after the event stream closed")
	if _, err := e.d.CreateTask(); !errors.Is(err, ErrDaemonStopping) {
		t.Errorf("CreateTask after stream loss = %v, want ErrDaemonStopping", err)
	}
	eventually(t, func() bool { return logs.errorCount() == 1 }, "exactly one Error log for the stream loss")
}

// The same closure observed during a graceful shutdown is NOT an incident:
// no Error log. The cancel and the close race on purpose so that, over many runs
// (-count=20), the loop's select exercises the `!ok` branch with a cancelled
// context; the assertion holds whichever branch wins.
func TestSupervisorEventsClosedDuringShutdown_IsNotAnError(t *testing.T) {
	e := newEnv(t)
	logs := e.captureLogs()
	e.start(t)

	e.d.mu.Lock()
	cancelRoot := e.d.rootCancel
	e.d.mu.Unlock()
	cancelRoot()
	e.sup.closeEvents()

	ctx, cancel := context.WithTimeout(context.Background(), posTimeout)
	defer cancel()
	if err := e.d.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if n := logs.errorCount(); n != 0 {
		t.Errorf("graceful shutdown logged %d error(s); stream closure under a cancelled context must not be an incident", n)
	}
}

// ---------------------------------------------------------------------------

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
