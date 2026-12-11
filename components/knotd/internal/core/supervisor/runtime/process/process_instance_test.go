package process

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	shellquote "github.com/kballard/go-shellquote"
)

func TestInstance_MarkExited_Idempotent(t *testing.T) {
	inst := &instance{
		pid:  1234,
		done: make(chan struct{}),
	}

	inst.markExited(errors.New("first exit"))

	exited, code := inst.snapshot()

	if !exited {
		t.Fatal("expected instance to be marked as exited")
	}

	if code != nil {
		t.Fatalf("expected nil exit code for generic error, got %v", *code)
	}

	select {
	case <-inst.done:
	default:
		t.Fatal("expected done channel to be closed")
	}

	// A second call must not overwrite the original exit state
	// or attempt to close done again.
	inst.markExited(errors.New("second exit"))

	exited, code = inst.snapshot()

	if !exited {
		t.Fatal("instance must remain exited")
	}

	if code != nil {
		t.Fatalf("expected original nil exit code, got %v", *code)
	}

	select {
	case <-inst.done:
	default:
		t.Fatal("done channel must remain closed")
	}
}

func TestInstance_Inspect(t *testing.T) {
	startedAt := time.Date(
		2026, 12, 1, 15, 30, 45, 123456789,
		time.FixedZone("UTC+2", 2*60*60),
	)

	inst := &instance{
		pid:       1234,
		startedAt: startedAt,
		done:      make(chan struct{}),
	}

	t.Run("running process", func(t *testing.T) {
		status, err := inst.Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect() error = %v", err)
		}

		if !status.Alive {
			t.Error("expected Alive=true")
		}

		if status.ExitCode != nil {
			t.Errorf("expected nil ExitCode, got %v", *status.ExitCode)
		}

		if status.Metadata["runtime"] != "process" {
			t.Errorf("unexpected runtime metadata: %v", status.Metadata)
		}

		if status.Metadata["pid"] != "1234" {
			t.Errorf("unexpected PID metadata: %v", status.Metadata)
		}

		wantStartedAt := startedAt.UTC().Format(time.RFC3339Nano)

		if got := status.Metadata["started_at"]; got != wantStartedAt {
			t.Errorf("started_at = %q, want %q", got, wantStartedAt)
		}
	})

	t.Run("exited process", func(t *testing.T) {
		inst.markExited(errors.New("process exited"))

		status, err := inst.Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect() error = %v", err)
		}

		if status.Alive {
			t.Error("expected Alive=false")
		}
	})
}

func TestInstance_DrainLogs_NilSession(t *testing.T) {
	inst := &instance{}

	for range 2 {
		if err := inst.DrainLogs(); err != nil {
			t.Fatalf("DrainLogs() error = %v", err)
		}
	}
}

func TestInstance_WaitForLogs_NilSession(t *testing.T) {
	inst := &instance{}

	if err := inst.waitForLogs(); err != nil {
		t.Fatalf("waitForLogs() error = %v", err)
	}
}

func TestInstance_Stop_AlreadyExited(t *testing.T) {
	inst := &instance{
		pid:  1234,
		done: make(chan struct{}),
	}

	inst.markExited(nil)

	err := inst.Stop(context.Background(), time.Second)
	if err != nil {
		t.Fatalf("Stop() on exited process returned error: %v", err)
	}
}

func TestBuildCommand_ArgvParsing(t *testing.T) {
	tests := []struct {
		name string
		cmd  string
		want []string
	}{
		{
			name: "quoted argument",
			cmd:  `server "hello world"`,
			want: []string{"server", "hello world"},
		},
		{
			name: "environment variable is literal",
			cmd:  `server "$HOME"`,
			want: []string{"server", "$HOME"},
		},
		{
			name: "tilde is literal",
			cmd:  `server ~/app`,
			want: []string{"server", "~/app"},
		},
		{
			name: "shell operators are literal",
			cmd:  `server a && server b`,
			want: []string{"server", "a", "&&", "server", "b"},
		},
		{
			name: "redirection is literal",
			cmd:  `server > output.log`,
			want: []string{"server", ">", "output.log"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := shellquote.Split(tt.cmd)
			if err != nil {
				t.Fatalf("Split() error = %v", err)
			}

			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("Split() = %#v, want %#v", got, tt.want)
			}
		})
	}
}
