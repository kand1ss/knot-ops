//go:build unix

package process

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/domain"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/logs"
	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
	shellquote "github.com/kballard/go-shellquote"
)

type testStdio struct {
	stdio   *logs.Stdio
	session *logs.Session
	sink    *logs.MemorySink
}

func newStd(
	t *testing.T,
	service values.ServiceName,
) *testStdio {
	t.Helper()

	sink, err := logs.NewMemorySink(100)
	if err != nil {
		t.Fatal(err)
		return nil
	}

	manager, err := logs.NewManager(sink)
	if err != nil {
		t.Fatal(err)
		return nil
	}

	session, err := manager.Open(
		t.Context(),
		values.NewWorkspaceId(),
		service,
	)
	if err != nil {
		t.Fatal(err)
		return nil
	}

	return &testStdio{
		stdio:   session.Stdio,
		session: session,
		sink:    sink,
	}
}

func TestBuildCommand_Unix_EmptyCommand(t *testing.T) {
	tests := []struct {
		name    string
		command string
	}{
		{
			name:    "empty command string",
			command: "",
		},
		{
			name:    "whitespace only command",
			command: "   ",
		},
		{
			name:    "tabs and newlines only",
			command: "\t\n  \r",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := domain.ServiceSpec{
				Name:    "test-service",
				Command: tt.command,
			}
			std := newStd(t, svc.Name)

			cmd, err := buildCommand(svc, std.stdio)
			std.session.Commit(err == nil)
			if err == nil {
				t.Fatalf("expected error when len(args) == 0 for command %q, got nil (cmd: %v)", tt.command, cmd)
			}

			if cmd != nil {
				t.Errorf("expected cmd to be nil on error, got: %v", cmd)
			}
		})
	}
}

func TestBuildCommand_Unix_Configuration(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() error = %v", err)
	}

	dir := t.TempDir()

	const (
		inheritedKey = "KNOT_TEST_INHERITED"
		overrideKey  = "KNOT_TEST_OVERRIDE"
		addedKey     = "KNOT_TEST_ADDED"
	)

	t.Setenv(inheritedKey, "parent-value")
	t.Setenv(overrideKey, "parent-value")

	literal := `$(touch /tmp/should-not-exist); $HOME`

	expectedArgs := []string{
		executable,
		"--payload",
		literal,
		"",
	}

	svc := domain.ServiceSpec{
		Name:      "test-service",
		Command:   shellquote.Join(expectedArgs...),
		Directory: dir,
		Env: map[string]string{
			overrideKey: "service-value",
			addedKey:    "new-value",
		},
	}

	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}

	std := &logs.Stdio{
		Stdout: stdout,
		Stderr: stderr,
	}

	cmd, err := buildCommand(svc, std)
	if err != nil {
		t.Fatalf("buildCommand() error = %v", err)
	}
	configureCommand(cmd)

	t.Run("executable", func(t *testing.T) {
		if cmd.Path != executable {
			t.Errorf("Path = %q, want %q", cmd.Path, executable)
		}

		if len(cmd.Args) == 0 || cmd.Args[0] != executable {
			t.Errorf("unexpected executable argument: %v", cmd.Args)
		}
	})

	t.Run("arguments", func(t *testing.T) {
		if len(cmd.Args) != len(expectedArgs) {
			t.Fatalf(
				"args length = %d, want %d: %q",
				len(cmd.Args),
				len(expectedArgs),
				cmd.Args,
			)
		}

		for i, want := range expectedArgs {
			if cmd.Args[i] != want {
				t.Errorf(
					"args[%d] = %q, want %q",
					i,
					cmd.Args[i],
					want,
				)
			}
		}
	})

	t.Run("working directory", func(t *testing.T) {
		if cmd.Dir != dir {
			t.Errorf("Dir = %q, want %q", cmd.Dir, dir)
		}
	})

	t.Run("stdio", func(t *testing.T) {
		gotStdout, ok := cmd.Stdout.(*bytes.Buffer)
		if !ok || gotStdout != stdout {
			t.Error("stdout writer was not forwarded correctly")
		}

		gotStderr, ok := cmd.Stderr.(*bytes.Buffer)
		if !ok || gotStderr != stderr {
			t.Error("stderr writer was not forwarded correctly")
		}
	})

	t.Run("process isolation", func(t *testing.T) {
		if cmd.SysProcAttr == nil {
			t.Fatal("SysProcAttr is nil")
		}

		if !cmd.SysProcAttr.Setpgid {
			t.Error("expected Setpgid=true")
		}
	})

	t.Run("stdin", func(t *testing.T) {
		if cmd.Stdin != nil {
			t.Errorf("expected nil stdin, got %v", cmd.Stdin)
		}
	})

	t.Run("wait delay", func(t *testing.T) {
		const want = 5 * time.Second

		if cmd.WaitDelay != want {
			t.Errorf("WaitDelay = %v, want %v", cmd.WaitDelay, want)
		}
	})

	t.Run("environment", func(t *testing.T) {
		env := make(map[string]string)

		for _, entry := range cmd.Env {
			key, value, ok := strings.Cut(entry, "=")
			if ok {
				env[key] = value
			}
		}

		tests := []struct {
			key  string
			want string
		}{
			{inheritedKey, "parent-value"},
			{overrideKey, "service-value"},
			{addedKey, "new-value"},
		}

		for _, tt := range tests {
			if got := env[tt.key]; got != tt.want {
				t.Errorf(
					"%s = %q, want %q",
					tt.key,
					got,
					tt.want,
				)
			}
		}
	})
}

func TestBuildCommand_Unix_NilStdio(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	svc := domain.ServiceSpec{
		Name:    "test-service",
		Command: fmt.Sprintf("%q", executable),
	}

	cmd, err := buildCommand(svc, nil)
	if err != nil {
		t.Fatalf("buildCommand() error = %v", err)
	}
	configureCommand(cmd)

	if cmd.Stdout != nil {
		t.Error("expected nil stdout")
	}

	if cmd.Stderr != nil {
		t.Error("expected nil stderr")
	}
}

func TestBuildCommand_Unix_InvalidSyntax(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		command string
	}{
		{
			name:    "unclosed single quote",
			command: executable + ` 'unterminated`,
		},
		{
			name:    "unclosed double quote",
			command: executable + ` "unterminated`,
		},
		{
			name:    "trailing escape",
			command: executable + " trailing\\",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := domain.ServiceSpec{
				Name:    "test-service",
				Command: tt.command,
			}

			cmd, err := buildCommand(svc, nil)

			if err == nil {
				t.Fatal("expected parsing error")
			}

			if !strings.Contains(err.Error(), "invalid command line") {
				t.Errorf("unexpected error: %v", err)
			}

			if cmd != nil {
				t.Errorf("expected nil command, got %+v", cmd)
			}
		})
	}
}

func TestIsProcessDone(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
		{
			name: "process already done",
			err:  os.ErrProcessDone,
			want: true,
		},
		{
			name: "wrapped process done",
			err:  fmt.Errorf("wait: %w", os.ErrProcessDone),
			want: true,
		},
		{
			name: "no such process",
			err:  syscall.ESRCH,
			want: true,
		},
		{
			name: "wrapped ESRCH",
			err:  fmt.Errorf("kill: %w", syscall.ESRCH),
			want: true,
		},
		{
			name: "permission denied",
			err:  syscall.EPERM,
			want: false,
		},
		{
			name: "invalid argument",
			err:  syscall.EINVAL,
			want: false,
		},
		{
			name: "generic error",
			err:  errors.New("unexpected failure"),
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isProcessDone(tt.err)

			if got != tt.want {
				t.Errorf(
					"isProcessDone(%v) = %v, want %v",
					tt.err,
					got,
					tt.want,
				)
			}
		})
	}
}

const unixSignalHelperEnv = "KNOT_UNIX_SIGNAL_HELPER"

func TestUnixSignalHelperProcess(t *testing.T) {
	if os.Getenv(unixSignalHelperEnv) != "1" {
		return
	}

	for {
		time.Sleep(time.Hour)
	}
}

func TestUnixProcessGroupSignals(t *testing.T) {
	tests := []struct {
		name   string
		signal syscall.Signal
		send   func(*os.Process) error
	}{
		{
			name:   "graceful SIGTERM",
			signal: syscall.SIGTERM,
			send: func(proc *os.Process) error {
				return terminateGraceful(proc, nil)
			},
		},
		{
			name:   "forceful SIGKILL",
			signal: syscall.SIGKILL,
			send: func(proc *os.Process) error {
				return killForceful(proc, nil)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.Command(
				os.Args[0],
				"-test.run=^TestUnixSignalHelperProcess$",
			)

			cmd.Env = append(
				os.Environ(),
				unixSignalHelperEnv+"=1",
			)

			cmd.SysProcAttr = &syscall.SysProcAttr{
				Setpgid: true,
			}

			if err := cmd.Start(); err != nil {
				t.Fatalf("start helper process: %v", err)
			}

			waitCh := make(chan error, 1)

			go func() {
				waitCh <- cmd.Wait()
			}()

			waited := false

			t.Cleanup(func() {
				if waited {
					return
				}

				_ = killForceful(cmd.Process, nil)

				select {
				case <-waitCh:
				case <-time.After(3 * time.Second):
					t.Error("helper process did not terminate during cleanup")
				}
			})

			if err := tt.send(cmd.Process); err != nil {
				t.Fatalf("send signal: %v", err)
			}

			select {
			case waitErr := <-waitCh:
				waited = true

				if waitErr == nil {
					t.Fatal("expected helper to terminate from signal")
				}

				status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
				if !ok {
					t.Fatalf(
						"unexpected process status type: %T",
						cmd.ProcessState.Sys(),
					)
				}

				if !status.Signaled() {
					t.Fatalf("expected signal termination, got %v", status)
				}

				if got := status.Signal(); got != tt.signal {
					t.Errorf(
						"termination signal = %v, want %v",
						got,
						tt.signal,
					)
				}

			case <-time.After(3 * time.Second):
				t.Fatal("helper process did not terminate after signal")
			}
		})
	}
}

func TestBuildCommand_Unix_Success(t *testing.T) {
	svc := domain.ServiceSpec{
		Name:      "test-service",
		Command:   `sh -c "echo hello"`,
		Directory: "/tmp",
		Env:       map[string]string{"FOO": "BAR"},
	}
	std := newStd(t, svc.Name)

	cmd, err := buildCommand(svc, std.stdio)
	std.session.Commit(err == nil)
	if err != nil {
		t.Fatalf("unexpected error building command: %v", err)
	}
	configureCommand(cmd)

	expectedArgs := []string{"sh", "-c", "echo hello"}
	if len(cmd.Args) != len(expectedArgs) {
		t.Fatalf("args length mismatch: got %d, want %d", len(cmd.Args), len(expectedArgs))
	}
	for i := range expectedArgs {
		if cmd.Args[i] != expectedArgs[i] {
			t.Errorf("arg[%d] mismatch: got %q, want %q", i, cmd.Args[i], expectedArgs[i])
		}
	}

	if cmd.Dir != "/tmp" {
		t.Errorf("unexpected directory: got %q, want %q", cmd.Dir, "/tmp")
	}

	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Errorf("expected SysProcAttr.Setpgid to be true for process group isolation")
	}
}
