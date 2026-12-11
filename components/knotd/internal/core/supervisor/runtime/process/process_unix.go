//go:build unix

package process

import (
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"syscall"
)

type pgroup struct{ pgid int }

func configureCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

func attachToContainer(cmd *exec.Cmd) (processContainer, error) {
	return &pgroup{pgid: cmd.Process.Pid}, nil
}

func resumeProcess(_ int) error {
	return nil
}

// releaseContainer sweeps stragglers once the leader is reaped.
// While any member lives the kernel keeps the pgid reserved, so the signal
// cannot hit an unrelated group; the residual window ("group already empty
// + pid reused") is microseconds. ESRCH == nothing left == success.
func releaseContainer(c processContainer) {
	g, ok := c.(*pgroup)
	if !ok || g == nil {
		return
	}
	if err := syscall.Kill(-g.pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		slog.Warn("process runtime: failed to sweep process group", "pgid", g.pgid, "error", err)
	}
}

// terminateGraceful signals the whole process group, not just the direct
// child. Even with buildCommand's "exec" guaranteeing sh and the payload
// share one PID, a payload that itself spawns children into this group
// (rather than merely being sh-in-place-of) can still leave stragglers
// behind — group-signal is defense in depth, not a workaround for the
// PID-identity issue (that's handled in buildCommand now).
func terminateGraceful(proc *os.Process, _ processContainer) error {
	return syscall.Kill(-proc.Pid, syscall.SIGTERM)
}

func killForceful(proc *os.Process, _ processContainer) error {
	return syscall.Kill(-proc.Pid, syscall.SIGKILL)
}

func isProcessDone(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrProcessDone) {
		return true
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		// ESRCH: No such process (Linux/POSIX)
		return errors.Is(errno, syscall.ESRCH)
	}
	return false
}
