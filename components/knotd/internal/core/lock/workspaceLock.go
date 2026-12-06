package lock

import (
	"context"
	"sync"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

type WorkspaceLock struct {
	mu    sync.Mutex
	locks map[values.WorkspaceID]*workspaceRWLock
}

func NewWorkspaceLock() *WorkspaceLock {
	return &WorkspaceLock{
		locks: make(map[values.WorkspaceID]*workspaceRWLock),
	}
}

func (l *WorkspaceLock) getOrCreate(
	id values.WorkspaceID,
) *workspaceRWLock {
	l.mu.Lock()
	defer l.mu.Unlock()

	mtx, exists := l.locks[id]
	if !exists {
		mtx = newWorkspaceRWLock()
		l.locks[id] = mtx
	}

	return mtx
}

func (l *WorkspaceLock) LockContext(
	ctx context.Context,
	id values.WorkspaceID,
) error {
	return l.getOrCreate(id).LockContext(ctx)
}

func (l *WorkspaceLock) Lock(id values.WorkspaceID) {
	if err := l.LockContext(context.Background(), id); err != nil {
		panic(err) // Background context is never canceled.
	}
}

func (l *WorkspaceLock) TryLock(id values.WorkspaceID) bool {
	return l.getOrCreate(id).TryLock()
}

func (l *WorkspaceLock) Unlock(id values.WorkspaceID) {
	l.getOrCreate(id).Unlock()
}

func (l *WorkspaceLock) RLockContext(
	ctx context.Context,
	id values.WorkspaceID,
) error {
	return l.getOrCreate(id).RLockContext(ctx)
}

func (l *WorkspaceLock) RLock(id values.WorkspaceID) {
	if err := l.RLockContext(context.Background(), id); err != nil {
		panic(err)
	}
}

func (l *WorkspaceLock) TryRLock(id values.WorkspaceID) bool {
	return l.getOrCreate(id).TryRLock()
}

func (l *WorkspaceLock) RUnlock(id values.WorkspaceID) {
	l.getOrCreate(id).RUnlock()
}
