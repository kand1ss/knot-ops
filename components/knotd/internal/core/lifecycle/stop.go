package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/registry"
)

// StopError: Handle.Stop failed. The process may still be alive;
// the registry entry is intentionally left untouched.
type StopError struct {
	Handle registry.ServiceHandle
	Err    error
}

func (e *StopError) Error() string {
	return fmt.Sprintf("stop service %q in workspace %s: %v", e.Handle.Service, e.Handle.Workspace, e.Err)
}
func (e *StopError) Unwrap() error { return e.Err }

// DeregisterError: the process is dead, but the registry could not drop it.
type DeregisterError struct {
	Handle registry.ServiceHandle
	Err    error
}

func (e *DeregisterError) Error() string {
	return fmt.Sprintf("deregister service %q in workspace %s: %v", e.Handle.Service, e.Handle.Workspace, e.Err)
}
func (e *DeregisterError) Unwrap() error { return e.Err }

// StopAndDeregister stops h and removes it from reg.
//
// Postcondition on nil: the process is not running AND h is not registered.
// Remove is idempotent; ErrHandleNotMatch also satisfies the postcondition
// (a different instance owns the key, ours is already gone).
//
// Locking is the caller's responsibility: Runner holds the workspace lock,
// Daemon.Shutdown guarantees no live sessions (sessWG) and no new ones.
// Never re-Stop after a *DeregisterError: the process is already dead.
func StopAndDeregister(
	ctx context.Context,
	reg registry.RuntimeRegistry,
	h registry.ServiceHandle,
	grace time.Duration,
) error {
	if err := h.Handle.Stop(ctx, grace); err != nil {
		return &StopError{Handle: h, Err: err}
	}

	if err := reg.Remove(h); err != nil && !errors.Is(err, registry.ErrHandleNotMatch) {
		return &DeregisterError{Handle: h, Err: err}
	}

	_ = h.Handle.DrainLogs()
	return nil
}
