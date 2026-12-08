//go:build unix

package process

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/logs"
	shellquote "github.com/kballard/go-shellquote"
)

type pgroup struct{ pgid int }

// buildCommand prepares an *exec.Cmd to run a service on Unix systems.
//
// It parses service.Command via shellquote.Split to execute the binary directly,
// bypassing `sh -c` to ensure exact PID tracking, eliminate shell-wrapper orphan
// processes, and prevent shell injection risks.
//
// It also sets SysProcAttr.Setpgid = true to isolate the service in its own process
// group, protecting it from terminal signals (SIGINT/SIGTERM) sent to the parent daemon.
func buildCommand(service domain.ServiceSpec, std *logs.Stdio) (*exec.Cmd, error) {
	if strings.TrimSpace(service.Command) == "" {
		return nil, fmt.Errorf("command cannot be empty or whitespace-only")
	}

	args, err := shellquote.Split(service.Command)
	if err != nil {
		return nil, fmt.Errorf("invalid command line: %w", err)
	}

	if len(args) == 0 {
		return nil, fmt.Errorf("command line resolved to empty arguments")
	}

	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = service.Directory
	if std != nil {
		cmd.Stdout = std.Stdout
		cmd.Stderr = std.Stderr
	}
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = mergeEnv(os.Environ(), service.Env)

	// New process group: isolates the child from the daemon's own
	// terminal signal delivery (SIGINT/SIGTERM to the daemon's foreground
	// group must not reach services it manages — Stop() is the only
	// sanctioned termination path).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin = nil

	return cmd, nil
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
