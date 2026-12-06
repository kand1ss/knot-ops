package lock

import (
	"context"
	"sync"
)

type workspaceRWLock struct {
	mu sync.Mutex

	readers        int
	writer         bool
	waitingWriters int

	changed chan struct{}
}

func newWorkspaceRWLock() *workspaceRWLock {
	return &workspaceRWLock{
		changed: make(chan struct{}),
	}
}

// notifyLocked broadcasts a state change to all waiters.
// Caller must hold mu.
func (l *workspaceRWLock) notifyLocked() {
	close(l.changed)
	l.changed = make(chan struct{})
}

func (l *workspaceRWLock) LockContext(ctx context.Context) error {
	l.mu.Lock()
	l.waitingWriters++
	l.mu.Unlock()

	for {
		l.mu.Lock()

		if err := ctx.Err(); err != nil {
			l.waitingWriters--
			l.notifyLocked()
			l.mu.Unlock()
			return context.Cause(ctx)
		}

		if !l.writer && l.readers == 0 {
			l.waitingWriters--
			l.writer = true
			l.mu.Unlock()
			return nil
		}

		changed := l.changed
		l.mu.Unlock()

		select {
		case <-ctx.Done():
		case <-changed:
		}
	}
}

func (l *workspaceRWLock) TryLock() bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.writer || l.readers > 0 || l.waitingWriters > 0 {
		return false
	}

	l.writer = true
	return true
}

func (l *workspaceRWLock) Unlock() {
	l.mu.Lock()
	defer l.mu.Unlock()

	if !l.writer {
		panic("workspace lock: unlock of unlocked lock")
	}

	l.writer = false
	l.notifyLocked()
}

func (l *workspaceRWLock) RLockContext(ctx context.Context) error {
	for {
		l.mu.Lock()

		if err := ctx.Err(); err != nil {
			l.mu.Unlock()
			return context.Cause(ctx)
		}

		// Writer preference: don't allow new readers to starve writers.
		if !l.writer && l.waitingWriters == 0 {
			l.readers++
			l.mu.Unlock()
			return nil
		}

		changed := l.changed
		l.mu.Unlock()

		select {
		case <-ctx.Done():
		case <-changed:
		}
	}
}

func (l *workspaceRWLock) TryRLock() bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.writer || l.waitingWriters > 0 {
		return false
	}

	l.readers++
	return true
}

func (l *workspaceRWLock) RUnlock() {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.readers <= 0 {
		panic("workspace lock: runlock of unlocked lock")
	}

	l.readers--
	if l.readers == 0 {
		l.notifyLocked()
	}
}
