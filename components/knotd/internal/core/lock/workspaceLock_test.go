package lock

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

const lockTestTimeout = 2 * time.Second

func newTestWorkspaceID() values.WorkspaceID {
	return values.NewWorkspaceId()
}

// waitForWaitingWriters synchronizes tests with the actual lock wait state.
// It avoids relying on arbitrary sleeps to assume that a goroutine is blocked.
func waitForWaitingWriters(
	t *testing.T,
	l *WorkspaceLock,
	id values.WorkspaceID,
	want int,
) {
	t.Helper()

	rw := l.getOrCreate(id)
	deadline := time.Now().Add(lockTestTimeout)

	for time.Now().Before(deadline) {
		rw.mu.Lock()
		got := rw.waitingWriters
		rw.mu.Unlock()

		if got == want {
			return
		}

		time.Sleep(time.Millisecond)
	}

	rw.mu.Lock()
	got := rw.waitingWriters
	rw.mu.Unlock()

	t.Fatalf("waitingWriters = %d, want %d", got, want)
}

func TestWorkspaceLock_LockContextAcquiresImmediately(t *testing.T) {
	l := NewWorkspaceLock()
	id := newTestWorkspaceID()

	ctx := context.Background()

	if err := l.LockContext(ctx, id); err != nil {
		t.Fatalf("LockContext() error = %v", err)
	}

	if l.TryLock(id) {
		l.Unlock(id)
		t.Fatal("TryLock() succeeded while exclusive lock was held")
	}

	l.Unlock(id)

	if !l.TryLock(id) {
		t.Fatal("TryLock() failed after Unlock()")
	}

	l.Unlock(id)
}

func TestWorkspaceLock_LockContextWaitsForUnlock(t *testing.T) {
	l := NewWorkspaceLock()
	id := newTestWorkspaceID()

	if !l.TryLock(id) {
		t.Fatal("failed to acquire initial lock")
	}

	acquired := make(chan struct{})
	release := make(chan struct{})
	result := make(chan error, 1)

	var releaseOnce sync.Once
	releaseWorker := func() {
		releaseOnce.Do(func() {
			close(release)
		})
	}
	t.Cleanup(releaseWorker)

	go func() {
		err := l.LockContext(context.Background(), id)
		if err != nil {
			result <- err
			return
		}

		close(acquired)
		<-release

		l.Unlock(id)
		result <- nil
	}()

	waitForWaitingWriters(t, l, id, 1)

	select {
	case <-acquired:
		t.Fatal("waiter acquired lock before the current owner released it")
	default:
	}

	l.Unlock(id)

	select {
	case <-acquired:
	case <-time.After(lockTestTimeout):
		t.Fatal("waiter did not acquire lock after Unlock()")
	}

	// Allow worker to release its acquired lock.
	releaseWorker()

	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("LockContext() error = %v", err)
		}
	case <-time.After(lockTestTimeout):
		t.Fatal("waiter did not finish")
	}
}

func TestWorkspaceLock_LockContextCanceled(t *testing.T) {
	l := NewWorkspaceLock()
	id := newTestWorkspaceID()

	if !l.TryLock(id) {
		t.Fatal("failed to acquire initial lock")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	result := make(chan error, 1)

	go func() {
		result <- l.LockContext(ctx, id)
	}()

	waitForWaitingWriters(t, l, id, 1)

	cancel()

	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("LockContext() error = %v, want %v", err, context.Canceled)
		}
	case <-time.After(lockTestTimeout):
		t.Fatal("LockContext() did not return after cancellation")
	}

	l.Unlock(id)

	// A canceled waiter must not acquire the lock after it becomes available.
	if !l.TryLock(id) {
		t.Fatal("lock remained unavailable after canceled waiter returned")
	}

	l.Unlock(id)
}

func TestWorkspaceLock_LockContextDeadlineExceeded(t *testing.T) {
	l := NewWorkspaceLock()
	id := newTestWorkspaceID()

	if !l.TryLock(id) {
		t.Fatal("failed to acquire initial lock")
	}
	defer l.Unlock(id)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	result := make(chan error, 1)

	go func() {
		result <- l.LockContext(ctx, id)
	}()

	waitForWaitingWriters(t, l, id, 1)

	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf(
				"LockContext() error = %v, want %v",
				err,
				context.DeadlineExceeded,
			)
		}
	case <-time.After(lockTestTimeout):
		t.Fatal("LockContext() did not return after deadline")
	}
}

func TestWorkspaceLock_CanceledWaiterDoesNotAcquireLater(t *testing.T) {
	l := NewWorkspaceLock()
	id := newTestWorkspaceID()

	if !l.TryLock(id) {
		t.Fatal("failed to acquire initial lock")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	result := make(chan error, 1)

	go func() {
		result <- l.LockContext(ctx, id)
	}()

	waitForWaitingWriters(t, l, id, 1)

	cancel()

	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("LockContext() error = %v, want %v", err, context.Canceled)
		}
	case <-time.After(lockTestTimeout):
		t.Fatal("canceled waiter did not return")
	}

	l.Unlock(id)

	if !l.TryLock(id) {
		t.Fatal("canceled waiter acquired or retained the lock")
	}

	l.Unlock(id)
}

func TestWorkspaceLock_ReadLocksAreCompatible(t *testing.T) {
	l := NewWorkspaceLock()
	id := newTestWorkspaceID()

	l.RLock(id)
	l.RLock(id)

	if l.TryLock(id) {
		l.Unlock(id)
		t.Fatal("TryLock() succeeded while read locks were held")
	}

	l.RUnlock(id)
	l.RUnlock(id)

	if !l.TryLock(id) {
		t.Fatal("TryLock() failed after all read locks were released")
	}

	l.Unlock(id)
}

func TestWorkspaceLock_TryRLockFailsWhileWriterIsHeld(t *testing.T) {
	l := NewWorkspaceLock()
	id := newTestWorkspaceID()

	if !l.TryLock(id) {
		t.Fatal("failed to acquire exclusive lock")
	}
	defer l.Unlock(id)

	if l.TryRLock(id) {
		l.RUnlock(id)
		t.Fatal("TryRLock() succeeded while exclusive lock was held")
	}
}

func TestWorkspaceLock_WriterBlocksNewReaders(t *testing.T) {
	l := NewWorkspaceLock()
	id := newTestWorkspaceID()

	l.RLock(id)

	writerAcquired := make(chan struct{})
	releaseWriter := make(chan struct{})
	writerResult := make(chan error, 1)

	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(releaseWriter)
		})
	}
	t.Cleanup(release)

	go func() {
		err := l.LockContext(context.Background(), id)
		if err != nil {
			writerResult <- err
			return
		}

		close(writerAcquired)
		<-releaseWriter

		l.Unlock(id)
		writerResult <- nil
	}()

	waitForWaitingWriters(t, l, id, 1)

	// Writer preference: new readers must not bypass a waiting writer.
	if l.TryRLock(id) {
		l.RUnlock(id)
		t.Fatal("TryRLock() succeeded while a writer was waiting")
	}

	l.RUnlock(id)

	select {
	case <-writerAcquired:
	case <-time.After(lockTestTimeout):
		t.Fatal("writer did not acquire lock after readers released it")
	}

	// Allow writer to release its lock.
	release()

	select {
	case err := <-writerResult:
		if err != nil {
			t.Fatalf("writer LockContext() error = %v", err)
		}
	case <-time.After(lockTestTimeout):
		t.Fatal("writer did not finish")
	}
}

func TestWorkspaceLock_DifferentWorkspacesAreIndependent(t *testing.T) {
	l := NewWorkspaceLock()

	firstID := newTestWorkspaceID()
	secondID := newTestWorkspaceID()

	if firstID == secondID {
		t.Fatal("test workspace IDs unexpectedly match")
	}

	if !l.TryLock(firstID) {
		t.Fatal("failed to acquire first workspace lock")
	}
	defer l.Unlock(firstID)

	if !l.TryLock(secondID) {
		t.Fatal("second workspace lock was blocked by the first workspace")
	}
	l.Unlock(secondID)
}

func TestWorkspaceLock_LockContextRejectsAlreadyCanceledContext(t *testing.T) {
	l := NewWorkspaceLock()
	id := newTestWorkspaceID()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := l.LockContext(ctx, id)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("LockContext() error = %v, want %v", err, context.Canceled)
	}

	// Failed acquisition must not leave the lock held.
	if !l.TryLock(id) {
		t.Fatal("lock was acquired despite canceled context")
	}

	l.Unlock(id)
}
