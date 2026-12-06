package daemon

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain/requests"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain/task"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/hashing"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/lock"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/logs"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/phase"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/registry"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/registry/workspace"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

// failsafe turns a hang into a failure. Never used for synchronization.
const failsafe = 10 * time.Second

// ---------- harness ----------

type env struct {
	t       *testing.T
	j       *journal
	lock    *lock.WorkspaceLock
	wsReg   *fakeWsRegistry
	rtReg   *fakeRtRegistry
	rt      *fakeRuntime
	log     *logs.Manager
	sess    *TaskSession
	sessCtx context.Context
}

func spec(name string, deps ...values.ServiceName) domain.ServiceSpec {
	return domain.ServiceSpec{Name: values.ServiceName(name), Command: "run-" + name, Depends: deps}
}

func newSessEnv(t *testing.T) *env {
	t.Helper()

	s, err := logs.NewMemorySink(100)
	if err != nil {
		t.Fatal(err)
	}

	m, err := logs.NewManager(s)
	if err != nil {
		t.Fatal(err)
	}

	j := &journal{}
	e := &env{
		t: t, j: j, lock: lock.NewWorkspaceLock(),
		wsReg: &fakeWsRegistry{recs: map[values.WorkspaceID]workspace.Record{}},
		rtReg: &fakeRtRegistry{items: map[values.ServiceName]registry.ServiceHandle{}},
		log:   m,
		rt:    &fakeRuntime{j: j},
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	e.sessCtx = ctx
	runner := phase.NewRunner(e.rtReg, e.lock, e.rt, e.log, t.Context())
	e.sess = NewTask(ctx, cancel, values.NewTaskID(), e.wsReg, e.rtReg, e.lock, runner)
	return e
}

// newSession builds an extra one-shot session sharing lock, registries and
// runtime with e.sess — i.e. a second concurrent client of the same daemon.
func (e *env) newSession() *TaskSession {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	e.t.Cleanup(cancel)
	runner := phase.NewRunner(e.rtReg, e.lock, e.rt, e.log, ctx)
	return NewTask(ctx, cancel, values.NewTaskID(), e.wsReg, e.rtReg, e.lock, runner)
}

func countBlocked(evs []task.TaskEvent) int {
	n := 0
	for _, ev := range evs {
		if _, ok := ev.(task.TaskBlocked); ok {
			n++
		}
	}
	return n
}

// commit registers a manifest and returns its id and revision.
func (e *env) commit(specs ...domain.ServiceSpec) (values.WorkspaceID, string) {
	e.t.Helper()
	rec, err := workspace.BuildWorkspaceRecord(domain.NewWorkspaceManifest(specs...))
	if err != nil {
		e.t.Fatalf("BuildWorkspaceRecord: %v", err)
	}
	id := values.WorkspaceID(uuid.New())
	e.wsReg.mu.Lock()
	e.wsReg.recs[id] = rec
	e.wsReg.mu.Unlock()
	return id, rec.Hash.String()
}

// seed marks services as already running in the runtime registry.
func (e *env) seed(names ...values.ServiceName) {
	for i, n := range names {
		var h hashing.Hash
		h[0] = byte(100 + i)
		e.rtReg.items[n] = registry.ServiceHandle{Service: n, Hash: h, Handle: &fakeHandle{name: n, j: e.j}}
	}
}

func (e *env) up(ctx context.Context, id values.WorkspaceID, rev string, prune bool, svcs ...values.ServiceName) (<-chan task.TaskEvent, error) {
	return e.sess.Up(ctx, requests.UpRequest{WorkspaceId: id, ExpectedRevision: rev, Prune: prune, Services: svcs})
}

func (e *env) drain(ch <-chan task.TaskEvent) []task.TaskEvent {
	e.t.Helper()
	var evs []task.TaskEvent
	deadline := time.After(failsafe)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return evs
			}
			evs = append(evs, ev)
		case <-deadline:
			e.t.Fatalf("event channel not closed within %s (%d events)", failsafe, len(evs))
		}
	}
}

func (e *env) assertLockReleased(id values.WorkspaceID) {
	e.t.Helper()
	ok := make(chan struct{})
	go func() { e.lock.Lock(id); e.lock.Unlock(id); close(ok) }()
	select {
	case <-ok:
	case <-time.After(failsafe):
		e.t.Fatal("workspace lock was not released")
	}
}

func done(t *testing.T, evs []task.TaskEvent) task.TaskDone {
	t.Helper()
	if len(evs) == 0 {
		t.Fatal("no events")
	}
	d, ok := evs[len(evs)-1].(task.TaskDone)
	if !ok {
		t.Fatalf("last event is %T, want task.TaskDone", evs[len(evs)-1])
	}
	return d
}

func terminal(evs []task.TaskEvent, name string) task.Event {
	var out task.Event
	for _, ev := range evs {
		if se, ok := ev.(task.ServiceEvent); ok && se.Service == name {
			switch se.Event.(type) {
			case task.RunningEvent, task.StoppedEvent, task.SkippedEvent, task.FailedEvent:
				out = se.Event
			}
		}
	}
	return out
}

// ---------- happy paths ----------

func TestSession_Up_StartsAllInDependencyOrder(t *testing.T) {
	e := newSessEnv(t)
	id, rev := e.commit(spec("db"), spec("api", "db"), spec("web", "api"))

	ch, err := e.up(context.Background(), id, rev, false)
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	evs := e.drain(ch)

	if d := done(t, evs); d.Started != 3 || d.Failed != 0 {
		t.Fatalf("done = %+v, want Started=3", d)
	}
	if e.j.index("start:db") >= e.j.index("start:api") || e.j.index("start:api") >= e.j.index("start:web") {
		t.Fatalf("dependency order violated: %v", e.j.all())
	}
	acc, ok := evs[0].(task.TaskAccepted)
	if !ok || acc.TaskID != e.sess.id || len(acc.Services) != 3 {
		t.Fatalf("first event = %#v, want TaskAccepted with session task id and 3 services", evs[0])
	}
	e.assertLockReleased(id)
}

func TestSession_Up_ServiceSubsetStartsOnlyTargetAndItsDependencies(t *testing.T) {
	e := newSessEnv(t)
	id, rev := e.commit(spec("db"), spec("api", "db"), spec("metrics"))

	ch, err := e.up(context.Background(), id, rev, false, "api")
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	e.drain(ch)

	if e.rtReg.has("metrics") || !e.rtReg.has("api") || !e.rtReg.has("db") {
		t.Fatalf("unexpected runtime state; journal: %v", e.j.all())
	}
}

func TestSession_Up_PruneStopsOrphansBeforeStart(t *testing.T) {
	e := newSessEnv(t)
	id, rev := e.commit(spec("api"))
	e.seed("orphan-a", "orphan-b")

	ch, err := e.up(context.Background(), id, rev, true, "api")
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	evs := e.drain(ch)

	d := done(t, evs)
	if d.Stopped != 2 || d.Started != 1 {
		t.Fatalf("done = %+v, want Stopped=2 Started=1", d)
	}
	lastStop := max(e.j.index("stop:orphan-a"), e.j.index("stop:orphan-b"))
	if lastStop == -1 || lastStop > e.j.index("start:api") {
		t.Fatalf("prune must fully precede start: %v", e.j.all())
	}
	if e.rtReg.has("orphan-a") || e.rtReg.has("orphan-b") {
		t.Error("orphans must be removed from runtime registry")
	}
}

func TestSession_Down_StopsDependentsFirst(t *testing.T) {
	e := newSessEnv(t)
	id, _ := e.commit(spec("db"), spec("api", "db"))
	e.seed("db", "api")

	ch, err := e.sess.Down(context.Background(), requests.DownRequest{WorkspaceID: id})
	if err != nil {
		t.Fatalf("Down: %v", err)
	}
	evs := e.drain(ch)

	if d := done(t, evs); d.Stopped != 2 {
		t.Fatalf("done = %+v, want Stopped=2", d)
	}
	if e.j.index("stop:api") > e.j.index("stop:db") {
		t.Fatalf("dependent must stop first: %v", e.j.all())
	}
	e.assertLockReleased(id)
}

func TestSession_Down_ServiceStopsItsDependentsButNotItsDependencies(t *testing.T) {
	e := newSessEnv(t)
	id, _ := e.commit(spec("db"), spec("api", "db"), spec("web", "api"))
	e.seed("db", "api", "web")

	ch, err := e.sess.Down(context.Background(), requests.DownRequest{WorkspaceID: id, Services: []values.ServiceName{"api"}})
	if err != nil {
		t.Fatalf("Down: %v", err)
	}
	e.drain(ch)

	if !e.rtReg.has("db") || e.rtReg.has("api") || e.rtReg.has("web") {
		t.Fatalf("down -s api must stop api+web and keep db; journal: %v", e.j.all())
	}
}

// ---------- fail paths ----------

func TestSession_Up_ErrorPaths(t *testing.T) {
	t.Run("workspace does not exist", func(t *testing.T) {
		e := newSessEnv(t)
		ghost := values.WorkspaceID(uuid.New())

		ch, err := e.up(context.Background(), ghost, "rev", false)

		var nf ErrWorkspaceNotExists
		if !errors.As(err, &nf) {
			t.Fatalf("err = %v, want ErrWorkspaceNotExists", err)
		}
		if ch != nil {
			t.Error("channel must be nil on error")
		}
		e.assertLockReleased(ghost)
	})

	t.Run("wrong revision", func(t *testing.T) {
		e := newSessEnv(t)
		id, _ := e.commit(spec("api"))

		ch, err := e.up(context.Background(), id, "stale-revision", false)

		var wr ErrWrongRevision
		if !errors.As(err, &wr) {
			t.Fatalf("err = %v, want ErrWrongRevision", err)
		}
		if ch != nil || e.j.count("start:") != 0 {
			t.Error("nothing may run on revision mismatch")
		}
		e.assertLockReleased(id)
	})

	t.Run("unknown requested service", func(t *testing.T) {
		e := newSessEnv(t)
		id, rev := e.commit(spec("api"))

		ch, err := e.up(context.Background(), id, rev, true, "missing")

		if err == nil || ch != nil {
			t.Fatalf("want error and nil channel, got err=%v ch=%v", err, ch)
		}
		if e.j.count("start:") != 0 || e.j.count("stop:") != 0 {
			t.Error("validation errors must surface before any execution (including prune)")
		}
		e.assertLockReleased(id)
	})

	t.Run("dependency cycle in manifest", func(t *testing.T) {
		e := newSessEnv(t)
		id, rev := e.commit(spec("a", "b"), spec("b", "a"))

		ch, err := e.up(context.Background(), id, rev, false)

		if err == nil || ch != nil {
			t.Fatalf("want error and nil channel, got err=%v ch=%v", err, ch)
		}
		e.assertLockReleased(id)
	})
}

func TestSession_Down_UnknownServiceFailsSynchronously(t *testing.T) {
	e := newSessEnv(t)
	id, _ := e.commit(spec("api"))
	e.seed("api")

	ch, err := e.sess.Down(context.Background(), requests.DownRequest{WorkspaceID: id, Services: []values.ServiceName{"missing"}})

	if err == nil || ch != nil {
		t.Fatalf("want error and nil channel, got err=%v ch=%v", err, ch)
	}
	if e.j.count("stop:") != 0 || !e.rtReg.has("api") {
		t.Error("nothing may be stopped on validation error")
	}
	e.assertLockReleased(id)
}

func TestSession_Up_StartFailureSkipsDependentsAndStillCompletes(t *testing.T) {
	e := newSessEnv(t)
	id, rev := e.commit(spec("db"), spec("api", "db"), spec("metrics"))
	e.rt.onStart = func(_ context.Context, n values.ServiceName) error {
		if n == "db" {
			return errors.New("exec: not found")
		}
		return nil
	}

	ch, err := e.up(context.Background(), id, rev, false)
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	evs := e.drain(ch)

	if _, ok := terminal(evs, "db").(task.FailedEvent); !ok {
		t.Errorf("db terminal = %T, want FailedEvent", terminal(evs, "db"))
	}
	if _, ok := terminal(evs, "api").(task.SkippedEvent); !ok {
		t.Errorf("api terminal = %T, want SkippedEvent (dependency failed)", terminal(evs, "api"))
	}
	if _, ok := terminal(evs, "metrics").(task.RunningEvent); !ok {
		t.Errorf("independent service must still start, got %T", terminal(evs, "metrics"))
	}
	if d := done(t, evs); d.Failed != 1 || d.Skipped != 1 || d.Started != 1 {
		t.Fatalf("done = %+v, want Failed=1 Skipped=1 Started=1", d)
	}
	e.assertLockReleased(id)
}

// ---------- edge cases ----------

func TestSession_Up_PruneDisabledLeavesOrphansUntouched(t *testing.T) {
	e := newSessEnv(t)
	id, rev := e.commit(spec("api"))
	e.seed("orphan")

	ch, err := e.up(context.Background(), id, rev, false)
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	e.drain(ch)

	if !e.rtReg.has("orphan") || e.j.count("stop:") != 0 {
		t.Fatalf("orphan must survive without --prune: %v", e.j.all())
	}
}

func TestSession_Up_PruneWithoutOrphansIsNoOp(t *testing.T) {
	e := newSessEnv(t)
	id, rev := e.commit(spec("api"))

	ch, err := e.up(context.Background(), id, rev, true)
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	if d := done(t, e.drain(ch)); d.Stopped != 0 || d.Started != 1 {
		t.Fatalf("done = %+v", d)
	}
}

func TestSession_Up_EmptyManifestCompletesImmediately(t *testing.T) {
	e := newSessEnv(t)
	id, rev := e.commit()

	ch, err := e.up(context.Background(), id, rev, false)
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	if d := done(t, e.drain(ch)); d != (task.TaskDone{TaskID: e.sess.id}) {
		t.Fatalf("done = %+v, want zero stats", d)
	}
	e.assertLockReleased(id)
}

// ---------- cancellation & lifecycle ----------

// blockInStart makes Start signal entry and then wait for ctx cancellation.
func blockInStart(entered chan<- struct{}) func(context.Context, values.ServiceName) error {
	var once sync.Once
	return func(ctx context.Context, _ values.ServiceName) error {
		once.Do(func() { close(entered) })
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(failsafe):
			return errors.New("not cancelled")
		}
	}
}

func TestSession_Cancel_StopsRunAndReleasesLock(t *testing.T) {
	e := newSessEnv(t)
	id, rev := e.commit(spec("slow"))
	entered := make(chan struct{})
	e.rt.onStart = blockInStart(entered)

	ch, err := e.up(context.Background(), id, rev, false)
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	<-entered
	e.sess.Close()

	evs := e.drain(ch)
	if d := done(t, evs); d.Started != 0 {
		t.Fatalf("done = %+v, cancelled service must not count as started", d)
	}
	e.assertLockReleased(id)
}

func TestSession_CallerContextCancel_StopsRunAndReleasesLock(t *testing.T) {
	e := newSessEnv(t)
	id, rev := e.commit(spec("slow"))
	entered := make(chan struct{})
	e.rt.onStart = blockInStart(entered)
	callerCtx, cancelCaller := context.WithCancel(context.Background())
	t.Cleanup(cancelCaller)

	ch, err := e.up(callerCtx, id, rev, false)
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	<-entered
	cancelCaller()

	// Consumer is gone: events may be dropped, but the channel must close.
	e.drain(ch)
	e.assertLockReleased(id)
}

func TestSession_ConsumerNeverReads_DoesNotLeakLock(t *testing.T) {
	e := newSessEnv(t)
	id, rev := e.commit(spec("a"), spec("b", "a"), spec("c", "b"))
	callerCtx, cancelCaller := context.WithCancel(context.Background())
	t.Cleanup(cancelCaller)

	ch, err := e.up(callerCtx, id, rev, false)
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	_ = ch
	cancelCaller() // consumer disappears without ever reading

	e.assertLockReleased(id) // would hang if Execute blocks on emit
}

// ---------- concurrency ----------

// Different workspaces must not block each other. Rendezvous: each Start waits
// until BOTH have entered; a global lock would make this time out and fail.
func TestSession_UpOnDifferentWorkspaces_RunInParallel(t *testing.T) {
	e := newSessEnv(t)
	id1, rev1 := e.commit(spec("one"))
	id2, rev2 := e.commit(spec("two"))

	var entered sync.WaitGroup
	entered.Add(2)
	release := make(chan struct{})
	go func() { entered.Wait(); close(release) }()
	e.rt.onStart = func(context.Context, values.ServiceName) error {
		entered.Done()
		select {
		case <-release:
			return nil
		case <-time.After(3 * time.Second):
			return errors.New("workspaces are serialized")
		}
	}

	ch1, err := e.up(context.Background(), id1, rev1, false)
	if err != nil {
		t.Fatalf("Up ws1: %v", err)
	}
	ch2, err := e.up(context.Background(), id2, rev2, false)
	if err != nil {
		t.Fatalf("Up ws2: %v", err)
	}

	for i, ch := range []<-chan task.TaskEvent{ch1, ch2} {
		if d := done(t, e.drain(ch)); d.Started != 1 || d.Failed != 0 {
			t.Fatalf("ws%d done = %+v, want Started=1", i+1, d)
		}
	}
}

func TestSession_Up_DoesNotReturnBeforePlanIsBuilt_NoPartialEventsOnError(t *testing.T) {
	// A validation error must never be preceded by a TaskAccepted event:
	// the plan is built synchronously under the lock, before the goroutine exists.
	e := newSessEnv(t)
	id, rev := e.commit(spec("api"))

	ch, err := e.up(context.Background(), id, rev, false, "nope")

	if err == nil {
		t.Fatal("expected error")
	}
	if ch != nil {
		t.Fatal("no channel (hence no TaskAccepted) may exist on validation error")
	}
}

func TestSession_CloseDoesNotRetireActiveRun(t *testing.T) {
	e := newSessEnv(t)

	done := make(chan struct{})
	e.sess.onDone = func() {
		close(done)
	}

	if err := e.sess.beginWork(); err != nil {
		t.Fatalf("beginWork: %v", err)
	}

	e.sess.Close()

	// Close must cancel the session context immediately.
	if e.sess.ctx.Err() == nil {
		t.Fatal("session context was not canceled")
	}

	// But the session must remain alive while a run is active.
	select {
	case <-done:
		t.Fatal("onDone called while a run was still active")
	default:
	}

	// New work must be rejected after Close.
	if err := e.sess.beginWork(); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("beginWork after Close = %v, want ErrSessionClosed", err)
	}

	// Finishing the last run must trigger finalization.
	e.sess.finishWork()

	select {
	case <-done:
	case <-time.After(posTimeout):
		t.Fatal("onDone was not called after the last run finished")
	}
}

func TestSession_AllowsSequentialRuns(t *testing.T) {
	e := newSessEnv(t)
	id, rev := e.commit(spec("api"))

	ch, err := e.up(context.Background(), id, rev, false)
	if err != nil {
		t.Fatalf("first Up: %v", err)
	}
	if d := done(t, e.drain(ch)); d.Started != 1 || d.Failed != 0 {
		t.Fatalf("first Up done = %+v", d)
	}

	ch, err = e.up(context.Background(), id, rev, false)
	if err != nil {
		t.Fatalf("second Up: %v", err)
	}
	if d := done(t, e.drain(ch)); d.Skipped != 1 || d.Failed != 0 {
		t.Fatalf("second Up done = %+v", d)
	}
}

func TestSession_Up_EmitsTaskBlockedWhenWorkspaceBusy(t *testing.T) {
	e := newSessEnv(t)
	id, rev := e.commit(spec("slow"))

	// The first Start parks until released; later Starts (session B) pass through.
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	e.rt.onStart = func(ctx context.Context, _ values.ServiceName) error {
		first := false
		once.Do(func() { first = true; close(entered) })
		if !first {
			return nil
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(failsafe):
			return errors.New("holder was never released")
		}
	}

	// Session A takes the workspace lock and keeps it (lock is handed off to Execute).
	chA, err := e.up(context.Background(), id, rev, false)
	if err != nil {
		t.Fatalf("Up A: %v", err)
	}
	<-entered // A is provably inside Start, so the lock is held

	// Session B targets the same workspace; Up must block on the lock.
	sessB := e.newSession()
	type upResult struct {
		ch  <-chan task.TaskEvent
		err error
	}
	resB := make(chan upResult, 1)
	go func() {
		ch, err := sessB.Up(context.Background(), requests.UpRequest{WorkspaceId: id, ExpectedRevision: rev})
		resB <- upResult{ch, err}
	}()

	// Negative window: can only mask a bug (false green), never cause a false red.
	select {
	case r := <-resB:
		t.Fatalf("Up B returned while workspace was held by A (err=%v)", r.err)
	case <-time.After(150 * time.Millisecond):
	}

	close(release)
	evsA := e.drain(chA)
	if d := done(t, evsA); d.Started != 1 {
		t.Fatalf("A done = %+v, want Started=1", d)
	}
	if n := countBlocked(evsA); n != 0 {
		t.Errorf("A acquired a free lock but emitted %d TaskBlocked", n)
	}

	var r upResult
	select {
	case r = <-resB:
	case <-time.After(failsafe):
		t.Fatal("Up B never returned after A released the lock (nil-channel send in launch?)")
	}
	if r.err != nil {
		t.Fatalf("Up B: %v", r.err)
	}
	evsB := e.drain(r.ch)

	if len(evsB) == 0 {
		t.Fatal("B produced no events")
	}
	blocked, ok := evsB[0].(task.TaskBlocked)
	if !ok {
		t.Fatalf("first event of B = %T, want task.TaskBlocked", evsB[0])
	}
	if blocked.TaskID != sessB.id {
		t.Errorf("TaskBlocked.TaskID = %v, want %v", blocked.TaskID, sessB.id)
	}
	if blocked.Reason != task.TaskBlockedReasonWorkspaceBusy {
		t.Errorf("TaskBlocked.Reason = %v, want WorkspaceBusy", blocked.Reason)
	}
	if n := countBlocked(evsB); n != 1 {
		t.Errorf("TaskBlocked emitted %d times, want exactly 1", n)
	}
	done(t, evsB) // B must still run to completion after being unblocked
	e.assertLockReleased(id)
}

func TestSession_Up_CanceledWhileWaitingForWorkspaceLock(t *testing.T) {
	e := newSessEnv(t)
	id, rev := e.commit(spec("slow"))

	entered := make(chan struct{})
	release := make(chan struct{})

	var startCount atomic.Int32
	var once sync.Once

	e.rt.onStart = func(
		ctx context.Context,
		_ values.ServiceName,
	) error {
		count := startCount.Add(1)

		if count == 1 {
			once.Do(func() {
				close(entered)
			})

			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(failsafe):
				return errors.New("holder was never released")
			}
		}

		return nil
	}

	// Session A acquires the workspace lock and holds it in Runtime.Start.
	chA, err := e.up(context.Background(), id, rev, false)
	if err != nil {
		t.Fatalf("Up A: %v", err)
	}

	select {
	case <-entered:
	case <-time.After(failsafe):
		t.Fatal("A never entered Runtime.Start")
	}

	// Session B targets the same workspace with a short deadline.
	sessB := e.newSession()

	ctxB, cancelB := context.WithTimeout(
		context.Background(),
		150*time.Millisecond,
	)
	defer cancelB()

	type upResult struct {
		ch  <-chan task.TaskEvent
		err error
	}

	resB := make(chan upResult, 1)

	go func() {
		ch, err := sessB.Up(
			ctxB,
			requests.UpRequest{
				WorkspaceId:      id,
				ExpectedRevision: rev,
			},
		)
		resB <- upResult{ch: ch, err: err}
	}()

	// B must return because its context expires, even though A
	// continues holding the workspace lock.
	select {
	case r := <-resB:
		if !errors.Is(r.err, context.DeadlineExceeded) {
			t.Fatalf(
				"Up B error = %v, want context.DeadlineExceeded",
				r.err,
			)
		}

		if r.ch != nil {
			t.Fatal("Up B returned a non-nil event channel after cancellation")
		}

	case <-time.After(failsafe):
		t.Fatal("Up B did not return after its context expired")
	}

	// B must not have reached Runtime.Start.
	if got := startCount.Load(); got != 1 {
		t.Fatalf("Runtime.Start called %d times, want exactly 1", got)
	}

	// A is still holding the lock until explicitly released.
	close(release)

	evsA := e.drain(chA)
	if d := done(t, evsA); d.Started != 1 {
		t.Fatalf("A done = %+v, want Started=1", d)
	}

	// Releasing A must not cause the canceled B to start later.
	if got := startCount.Load(); got != 1 {
		t.Fatalf(
			"Runtime.Start called %d times after A completed, want exactly 1",
			got,
		)
	}

	e.assertLockReleased(id)
}

func TestSession_Up_NoTaskBlockedWhenWorkspaceFree(t *testing.T) {
	e := newSessEnv(t)
	id, rev := e.commit(spec("api"))

	ch, err := e.up(context.Background(), id, rev, false)
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	evs := e.drain(ch)

	if n := countBlocked(evs); n != 0 {
		t.Fatalf("uncontended Up emitted %d TaskBlocked, want 0", n)
	}
	if _, ok := evs[0].(task.TaskAccepted); !ok {
		t.Fatalf("first event = %T, want TaskAccepted", evs[0])
	}
}
