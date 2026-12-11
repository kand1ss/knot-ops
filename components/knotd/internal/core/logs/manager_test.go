package logs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

func TestNewManager_NilSink(t *testing.T) {
	t.Parallel()

	manager, err := NewManager(nil)

	if err == nil {
		t.Fatal("expected error, got nil")
	}

	if manager != nil {
		t.Fatal("expected nil manager")
	}
}

func TestNewManager_ValidSink(t *testing.T) {
	t.Parallel()

	sink := &sessionTestSink{}

	manager, err := NewManager(sink)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	if manager == nil {
		t.Fatal("expected non-nil manager")
	}

	if manager.sink != sink {
		t.Fatal("manager does not preserve sink reference")
	}
}

func TestManagerOpen_CreatesSession(t *testing.T) {
	t.Parallel()

	manager := newTestManager(t)

	session, err := manager.Open(
		t.Context(),
		values.NewWorkspaceId(),
		values.ServiceName("api"),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	defer session.ForceClose()

	if session == nil {
		t.Fatal("expected non-nil session")
	}
}

func TestManagerOpen_PreservesIdentifiers(t *testing.T) {
	t.Parallel()

	manager := newTestManager(t)

	wsID := values.NewWorkspaceId()
	service := values.ServiceName("api")

	session, err := manager.Open(t.Context(), wsID, service)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	defer session.ForceClose()

	if session.wsID != wsID {
		t.Errorf("workspace ID = %v, want %v", session.wsID, wsID)
	}

	if session.service != service {
		t.Errorf("service = %v, want %v", session.service, service)
	}
}

func TestManagerOpen_CreatesStdioPipes(t *testing.T) {
	t.Parallel()

	manager := newTestManager(t)

	session, err := manager.Open(
		t.Context(),
		values.NewWorkspaceId(),
		values.ServiceName("api"),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	defer session.ForceClose()

	if session.Stdio == nil {
		t.Fatal("Stdio is nil")
	}

	if session.Stdio.Stdout == nil {
		t.Error("Stdout is nil")
	}

	if session.Stdio.Stderr == nil {
		t.Error("Stderr is nil")
	}
}

func TestManagerOpen_CreatesDrainedChannel(t *testing.T) {
	t.Parallel()

	manager := newTestManager(t)

	session, err := manager.Open(
		t.Context(),
		values.NewWorkspaceId(),
		values.ServiceName("api"),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	defer session.ForceClose()

	if session.Drained == nil {
		t.Fatal("Drained channel is nil")
	}

	select {
	case <-session.Drained:
		t.Fatal("Drained channel is already closed")
	default:
	}
}

func TestManagerOpen_InheritsParentContextCancellation(t *testing.T) {
	t.Parallel()

	manager := newTestManager(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	session, err := manager.Open(
		ctx,
		values.NewWorkspaceId(),
		values.ServiceName("api"),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	defer session.ForceClose()

	cancel()

	select {
	case <-session.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("session context was not canceled")
	}
}

func TestManagerOpen_StdoutAndStderrAreIndependent(t *testing.T) {
	t.Parallel()

	manager := newTestManager(t)

	session, err := manager.Open(
		t.Context(),
		values.NewWorkspaceId(),
		values.ServiceName("api"),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	defer session.ForceClose()

	stdoutMessage := []byte("stdout-message\n")
	stderrMessage := []byte("stderr-message\n")

	if _, err := session.Stdio.Stdout.Write(stdoutMessage); err != nil {
		t.Fatalf("write stdout: %v", err)
	}

	if _, err := session.Stdio.Stderr.Write(stderrMessage); err != nil {
		t.Fatalf("write stderr: %v", err)
	}

	// Commit starts the readers and closes the parent's write handles.
	session.Commit(true)

	select {
	case <-session.Drained:
	case <-time.After(time.Second):
		t.Fatal("session logs were not drained")
	}

	records := manager.sink.(*sessionTestSink).snapshot()

	if len(records) != 2 {
		t.Fatalf("got %d records, want 2: %+v", len(records), records)
	}

	got := map[Stream]string{}

	for _, record := range records {
		got[record.Stream] = string(record.Line)
	}

	if got[StreamStdout] != "stdout-message" {
		t.Errorf("stdout = %q, want %q", got[StreamStdout], "stdout-message")
	}

	if got[StreamStderr] != "stderr-message" {
		t.Errorf("stderr = %q, want %q", got[StreamStderr], "stderr-message")
	}
}

func TestManagerOpen_SessionsHaveIndependentPipes(t *testing.T) {
	t.Parallel()

	manager := newTestManager(t)
	ws1 := values.NewWorkspaceId()
	ws2 := values.NewWorkspaceId()

	session1, err := manager.Open(
		t.Context(),
		ws1,
		values.ServiceName("api"),
	)
	if err != nil {
		t.Fatalf("Open session 1: %v", err)
	}

	defer session1.ForceClose()

	session2, err := manager.Open(
		t.Context(),
		ws2,
		values.ServiceName("worker"),
	)
	if err != nil {
		t.Fatalf("Open session 2: %v", err)
	}

	defer session2.ForceClose()

	if _, err := session1.Stdio.Stdout.Write([]byte("session-1\n")); err != nil {
		t.Fatalf("write session 1: %v", err)
	}

	if _, err := session2.Stdio.Stdout.Write([]byte("session-2\n")); err != nil {
		t.Fatalf("write session 2: %v", err)
	}

	session1.Commit(true)
	session2.Commit(true)

	waitForDrained(t, session1)
	waitForDrained(t, session2)

	records := manager.sink.(*sessionTestSink).snapshot()

	if len(records) != 2 {
		t.Fatalf("got %d records, want 2: %+v", len(records), records)
	}

	got := map[values.WorkspaceID]string{}

	for _, record := range records {
		got[record.Workspace] = string(record.Line)
	}

	if got[ws1] != "session-1" {
		t.Errorf("session 1 output = %q", got[ws1])
	}

	if got[ws2] != "session-2" {
		t.Errorf("session 2 output = %q", got[ws2])
	}
}

func newTestManager(t *testing.T) *Manager {
	t.Helper()

	sink := &sessionTestSink{}

	manager, err := NewManager(sink)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	return manager
}

func waitForDrained(t *testing.T, session *Session) {
	t.Helper()

	select {
	case <-session.Drained:
	case <-time.After(time.Second):
		t.Fatal("session logs were not drained")
	}
}

var _ = errors.Is
