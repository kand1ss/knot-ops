package logs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

type sessionTestSink struct {
	mu         sync.Mutex
	records    []*LogRecord
	publishErr error
}

func (s *sessionTestSink) Publish(
	ctx context.Context,
	rec *LogRecord,
) error {
	s.mu.Lock()
	s.records = append(s.records, rec)
	s.mu.Unlock()

	return s.publishErr
}

func (s *sessionTestSink) snapshot() []*LogRecord {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]*LogRecord(nil), s.records...)
}

func newSessionTest(
	t *testing.T,
	sink Sink,
) (*Session, values.WorkspaceID, values.ServiceName) {
	t.Helper()

	manager, err := NewManager(sink)
	if err != nil {
		t.Fatalf("create log manager: %v", err)
	}

	wsID := values.NewWorkspaceId()
	service := values.ServiceName("session-test")

	session, err := manager.Open(t.Context(), wsID, service)
	if err != nil {
		t.Fatalf("open log session: %v", err)
	}

	t.Cleanup(func() {
		session.ForceClose()
	})

	return session, wsID, service
}

func waitSessionDrained(t *testing.T, session *Session) {
	t.Helper()

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()

	select {
	case <-session.Drained:
	case <-timer.C:
		t.Fatal("timed out waiting for log session to drain")
	}
}

func TestSessionPump_LineFraming(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{
			name:  "empty input",
			input: "",
			want:  nil,
		},
		{
			name:  "single line",
			input: "hello\n",
			want:  []string{"hello"},
		},
		{
			name:  "multiple lines",
			input: "first\nsecond\nthird\n",
			want:  []string{"first", "second", "third"},
		},
		{
			name:  "empty line",
			input: "\n",
			want:  []string{""},
		},
		{
			name:  "consecutive empty lines",
			input: "\n\n\n",
			want:  []string{"", "", ""},
		},
		{
			name:  "CRLF",
			input: "hello\r\nworld\r\n",
			want:  []string{"hello", "world"},
		},
		{
			name:  "unterminated final line",
			input: "first\nlast",
			want:  []string{"first", "last"},
		},
		{
			name:  "preserves whitespace",
			input: "  hello  \n\tworld\t\n",
			want:  []string{"  hello  ", "\tworld\t"},
		},
		{
			name:  "preserves embedded carriage return",
			input: "hello\rworld\n",
			want:  []string{"hello\rworld"},
		},
		{
			name:  "preserves CR in unterminated line",
			input: "hello\r",
			want:  []string{"hello\r"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			sink := &sessionTestSink{}
			session, _, _ := newSessionTest(t, sink)

			err := session.pump(
				t.Context(),
				strings.NewReader(tt.input),
				StreamStdout,
			)
			if err != nil {
				t.Fatalf("pump: %v", err)
			}

			got := sink.snapshot()

			if len(got) != len(tt.want) {
				t.Fatalf(
					"unexpected record count: got %d, want %d; records: %+v",
					len(got),
					len(tt.want),
					got,
				)
			}

			for i, expected := range tt.want {
				if string(got[i].Line) != expected {
					t.Errorf(
						"record %d: got %q, want %q",
						i,
						got[i].Line,
						expected,
					)
				}

				if got[i].Partial {
					t.Errorf("record %d: unexpected Partial=true", i)
				}

				if got[i].Stream != StreamStdout {
					t.Errorf(
						"record %d: got stream %v, want stdout",
						i,
						got[i].Stream,
					)
				}
			}
		})
	}
}

func TestSessionPump_LineExceedsReaderBuffer(t *testing.T) {
	t.Parallel()

	line := strings.Repeat("x", readerBufSize+100)

	sink := &sessionTestSink{}
	session, _, _ := newSessionTest(t, sink)

	err := session.pump(
		t.Context(),
		strings.NewReader(line+"\n"),
		StreamStdout,
	)
	if err != nil {
		t.Fatalf("pump: %v", err)
	}

	got := sink.snapshot()

	if len(got) != 1 {
		t.Fatalf("got %d records, want 1", len(got))
	}

	if string(got[0].Line) != line {
		t.Fatal("line content was corrupted")
	}

	if got[0].Partial {
		t.Fatal("expected a complete line")
	}
}

func TestSessionPump_SplitsOversizedLine(t *testing.T) {
	t.Parallel()

	line := strings.Repeat("a", maxLine*2+37)

	sink := &sessionTestSink{}
	session, _, _ := newSessionTest(t, sink)

	err := session.pump(
		t.Context(),
		strings.NewReader(line+"\n"),
		StreamStdout,
	)
	if err != nil {
		t.Fatalf("pump: %v", err)
	}

	got := sink.snapshot()

	if len(got) != 3 {
		t.Fatalf("got %d records, want 3", len(got))
	}

	expectedLengths := []int{
		maxLine,
		maxLine,
		37,
	}

	for i, rec := range got {
		if len(rec.Line) != expectedLengths[i] {
			t.Errorf(
				"record %d: got length %d, want %d",
				i,
				len(rec.Line),
				expectedLengths[i],
			)
		}

		if len(rec.Line) > maxLine {
			t.Errorf(
				"record %d exceeds maxLine: %d",
				i,
				len(rec.Line),
			)
		}

		if rec.Partial != (i < 2) {
			t.Errorf(
				"record %d: got Partial=%v, want %v",
				i,
				rec.Partial,
				i < 2,
			)
		}
	}

	var reconstructed strings.Builder

	for _, rec := range got {
		reconstructed.Write(rec.Line)
	}

	if reconstructed.String() != line {
		t.Fatal("reconstructed line differs from original")
	}
}

func TestSessionPump_LineAtMaxLineBoundary(t *testing.T) {
	t.Parallel()

	line := strings.Repeat("x", maxLine-1)

	sink := &sessionTestSink{}
	session, _, _ := newSessionTest(t, sink)

	err := session.pump(
		t.Context(),
		strings.NewReader(line+"\n"),
		StreamStdout,
	)
	if err != nil {
		t.Fatalf("pump: %v", err)
	}

	got := sink.snapshot()

	if len(got) != 1 {
		t.Fatalf("got %d records, want 1: %+v", len(got), got)
	}

	if string(got[0].Line) != line {
		t.Fatal("line content differs from original")
	}

	if got[0].Partial {
		t.Fatal("expected complete line, got Partial=true")
	}
}

type sessionTestErrorReader struct {
	err error
}

func (r sessionTestErrorReader) Read([]byte) (int, error) {
	return 0, r.err
}

func TestSessionPump_ReadError(t *testing.T) {
	t.Parallel()

	readErr := errors.New("simulated read failure")

	sink := &sessionTestSink{}
	session, _, _ := newSessionTest(t, sink)

	err := session.pump(
		t.Context(),
		sessionTestErrorReader{err: readErr},
		StreamStdout,
	)

	if !errors.Is(err, readErr) {
		t.Fatalf("expected read error, got: %v", err)
	}
}

func TestSessionPump_PublishErrorDoesNotStopReading(t *testing.T) {
	t.Parallel()

	publishErr := errors.New("simulated publish failure")

	sink := &sessionTestSink{
		publishErr: publishErr,
	}

	session, _, _ := newSessionTest(t, sink)

	err := session.pump(
		t.Context(),
		strings.NewReader("first\nsecond\nthird\n"),
		StreamStdout,
	)

	if !errors.Is(err, publishErr) {
		t.Fatalf("expected publish error, got: %v", err)
	}

	got := sink.snapshot()

	if len(got) != 3 {
		t.Fatalf("got %d publish attempts, want 3", len(got))
	}
}

const (
	sessionHelperEnv  = "KNOT_LOG_SESSION_HELPER"
	sessionHelperMode = "KNOT_LOG_SESSION_MODE"
)

func TestSessionChildProcess(t *testing.T) {
	if os.Getenv(sessionHelperEnv) != "1" {
		return
	}

	writeMarkers := func() {
		if _, err := fmt.Fprintln(os.Stdout, "child-stdout-marker"); err != nil {
			os.Exit(3)
		}

		if _, err := fmt.Fprintln(os.Stderr, "child-stderr-marker"); err != nil {
			os.Exit(4)
		}
	}

	switch os.Getenv(sessionHelperMode) {
	case "write-exit":
		writeMarkers()
		os.Exit(0)

	case "write-wait":
		writeMarkers()
		select {}

	default:
		os.Exit(2)
	}
}

func startSessionChild(
	t *testing.T,
	session *Session,
	mode string,
) *exec.Cmd {
	t.Helper()

	cmd := exec.Command(
		os.Args[0],
		"-test.run=^TestSessionChildProcess$",
	)

	cmd.Env = append(
		os.Environ(),
		sessionHelperEnv+"=1",
		sessionHelperMode+"="+mode,
	)

	// Pass the actual OS file descriptors to the child process.
	// Do not pass an arbitrary io.Writer: os/exec would create
	// intermediary pipes and the Session could close its writer
	// before the copying goroutine finishes.
	cmd.Stdout = session.outW
	cmd.Stderr = session.errW

	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper process: %v", err)
	}

	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})

	return cmd
}

func TestSessionCommit_CapturesBothStreams(t *testing.T) {
	t.Parallel()

	sink := &sessionTestSink{}
	session, wsID, service := newSessionTest(t, sink)

	cmd := startSessionChild(t, session, "write-exit")

	session.Commit(true)

	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait for helper process: %v", err)
	}

	waitSessionDrained(t, session)

	got := sink.snapshot()

	if len(got) != 2 {
		t.Fatalf("got %d records, want 2: %+v", len(got), got)
	}

	expected := map[Stream]string{
		StreamStdout: "child-stdout-marker",
		StreamStderr: "child-stderr-marker",
	}

	for _, rec := range got {
		want, ok := expected[rec.Stream]
		if !ok {
			t.Fatalf("unexpected stream: %v", rec.Stream)
		}

		if string(rec.Line) != want {
			t.Errorf(
				"stream %v: got %q, want %q",
				rec.Stream,
				rec.Line,
				want,
			)
		}

		if rec.Workspace != wsID {
			t.Errorf("incorrect workspace ID: got %v, want %v", rec.Workspace, wsID)
		}

		if rec.Service != service {
			t.Errorf("incorrect service: got %v, want %v", rec.Service, service)
		}

		if rec.Timestamp.IsZero() {
			t.Error("record timestamp is zero")
		}

		if rec.Partial {
			t.Error("unexpected partial record")
		}

		delete(expected, rec.Stream)
	}

	if len(expected) != 0 {
		t.Errorf("missing stream records: %v", expected)
	}

	if err := session.Err(); err != nil {
		t.Fatalf("unexpected session error: %v", err)
	}
}

func TestSessionCommit_NotStarted(t *testing.T) {
	t.Parallel()

	sink := &sessionTestSink{}
	session, _, _ := newSessionTest(t, sink)

	session.Commit(false)

	waitSessionDrained(t, session)

	if got := sink.snapshot(); len(got) != 0 {
		t.Fatalf("got %d records, want 0", len(got))
	}

	if err := session.Err(); err != nil {
		t.Fatalf("unexpected session error: %v", err)
	}
}

func TestSession_CommitCancelsContextAfterDrain(t *testing.T) {
	tests := []struct {
		name    string
		started bool
	}{
		{
			name:    "started",
			started: true,
		},
		{
			name:    "not started",
			started: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parent := context.Background()
			ctx, cancel := context.WithCancel(parent)

			outR, outW, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}

			errR, errW, err := os.Pipe()
			if err != nil {
				_ = outR.Close()
				_ = outW.Close()
				t.Fatal(err)
			}

			s := &Session{
				ctx:    ctx,
				cancel: cancel,

				outR: outR,
				outW: outW,
				errR: errR,
				errW: errW,

				drained: make(chan struct{}),
			}
			s.Drained = s.drained

			t.Cleanup(func() {
				s.ForceClose()
			})

			// Context must remain active before Commit.
			select {
			case <-ctx.Done():
				t.Fatal("session context canceled before Commit")
			default:
			}

			s.Commit(tt.started)

			// Commit must eventually finish draining.
			select {
			case <-s.Drained:
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for log drain")
			}

			// Session context must be canceled after draining.
			select {
			case <-ctx.Done():
			default:
				t.Fatal("session context is not canceled after drain")
			}

			// Canceling the child context must not cancel its parent.
			select {
			case <-parent.Done():
				t.Fatal("parent context unexpectedly canceled")
			default:
			}
		})
	}
}

func TestSessionCommit_Idempotent(t *testing.T) {
	t.Parallel()

	sink := &sessionTestSink{}
	session, _, _ := newSessionTest(t, sink)

	cmd := startSessionChild(t, session, "write-exit")

	session.Commit(true)
	session.Commit(true)
	session.Commit(false)

	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait for helper process: %v", err)
	}

	waitSessionDrained(t, session)

	got := sink.snapshot()

	if len(got) != 2 {
		t.Fatalf("got %d records, want exactly 2: %+v", len(got), got)
	}
}

type sessionBlockingSink struct {
	entered chan struct{}
	once    sync.Once
}

func newSessionBlockingSink() *sessionBlockingSink {
	return &sessionBlockingSink{
		entered: make(chan struct{}),
	}
}

func (s *sessionBlockingSink) Publish(
	ctx context.Context,
	_ *LogRecord,
) error {
	s.once.Do(func() {
		close(s.entered)
	})

	<-ctx.Done()

	return ctx.Err()
}

func TestSessionForceClose_UnblocksPublish(t *testing.T) {
	t.Parallel()

	sink := newSessionBlockingSink()

	session, _, _ := newSessionTest(t, sink)

	_ = startSessionChild(t, session, "write-wait")

	session.Commit(true)

	select {
	case <-sink.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("pump never entered Sink.Publish")
	}

	session.ForceClose()
	session.ForceClose()

	waitSessionDrained(t, session)

	if err := session.Err(); err != nil {
		t.Fatalf("unexpected session error after forced close: %v", err)
	}
}

func TestSession_ConcurrentCommitAndForceClose(t *testing.T) {
	t.Parallel()

	sink := &sessionTestSink{}
	session, _, _ := newSessionTest(t, sink)

	var wg sync.WaitGroup

	for i := 0; i < 10; i++ {
		wg.Add(3)

		go func() {
			defer wg.Done()
			session.Commit(true)
		}()

		go func() {
			defer wg.Done()
			session.Commit(false)
		}()

		go func() {
			defer wg.Done()
			session.ForceClose()
		}()
	}

	wg.Wait()

	waitSessionDrained(t, session)
}
