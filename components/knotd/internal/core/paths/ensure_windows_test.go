//go:build windows

package paths

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureRuntimeDir_CreatesDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runtime", "nested")

	if err := EnsureRuntimeDir(dir); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	st, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("failed to stat directory: %v", err)
	}

	if !st.IsDir() {
		t.Fatal("expected directory")
	}
}

func TestEnsureRuntimeDir_ExistingDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runtime")

	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("failed to create directory: %v", err)
	}

	if err := EnsureRuntimeDir(dir); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	st, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("failed to stat directory: %v", err)
	}

	if !st.IsDir() {
		t.Fatal("expected directory")
	}
}

func TestEnsureRuntimeDir_Idempotent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runtime")

	for i := 0; i < 3; i++ {
		if err := EnsureRuntimeDir(dir); err != nil {
			t.Fatalf("call %d: unexpected error: %v", i+1, err)
		}
	}

	st, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("failed to stat directory: %v", err)
	}

	if !st.IsDir() {
		t.Fatal("expected directory")
	}
}

func TestEnsureRuntimeDir_RejectsRegularFile(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "runtime")

	if err := os.WriteFile(dir, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("failed to create file: %v", err)
	}

	err := EnsureRuntimeDir(dir)

	if err == nil {
		t.Fatal("expected error for regular file")
	}

	if !strings.Contains(err.Error(), "create runtime dir") {
		t.Fatalf("expected create runtime dir error, got %v", err)
	}
}

func TestEnsureRuntimeDir_RejectsInvalidParent(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "file")

	if err := os.WriteFile(file, []byte("content"), 0o600); err != nil {
		t.Fatalf("failed to create file: %v", err)
	}

	dir := filepath.Join(file, "runtime")

	err := EnsureRuntimeDir(dir)

	if err == nil {
		t.Fatal("expected error")
	}

	if !strings.Contains(err.Error(), "create runtime dir") {
		t.Fatalf("expected create runtime dir error, got %v", err)
	}
}
