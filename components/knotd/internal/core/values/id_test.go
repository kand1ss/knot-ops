package values

import (
	"testing"

	"github.com/google/uuid"
)

func TestNewWorkspaceID(t *testing.T) {
	id := NewWorkspaceId()

	if id == WorkspaceID(uuid.Nil) {
		t.Fatal("expected non-zero UUID")
	}

	if _, err := uuid.Parse(id.String()); err != nil {
		t.Fatalf("expected valid UUID, got %q: %v", id.String(), err)
	}
}

func TestWorkspaceID_String(t *testing.T) {
	expected := uuid.MustParse("550e8400-e29b-41d4-a716-446655440000")
	id := WorkspaceID(expected)

	got := id.String()

	if got != expected.String() {
		t.Fatalf("expected %q, got %q", expected.String(), got)
	}
}

func TestNewTaskID(t *testing.T) {
	id := NewTaskID()

	if id == TaskID(uuid.Nil) {
		t.Fatal("expected non-zero UUID")
	}

	if _, err := uuid.Parse(id.String()); err != nil {
		t.Fatalf("expected valid UUID, got %q: %v", id.String(), err)
	}
}

func TestTaskID_String(t *testing.T) {
	expected := uuid.MustParse("550e8400-e29b-41d4-a716-446655440000")
	id := TaskID(expected)

	got := id.String()

	if got != expected.String() {
		t.Fatalf("expected %q, got %q", expected.String(), got)
	}
}
