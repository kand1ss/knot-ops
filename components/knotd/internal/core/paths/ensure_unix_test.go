//go:build unix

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

	st, err := os.Lstat(dir)
	if err != nil {
		t.Fatalf("failed to stat directory: %v", err)
	}

	if !st.IsDir() {
		t.Fatal("expected directory")
	}

	if st.Mode().Perm() != 0o700 {
		t.Fatalf("expected permissions 0700, got %04o", st.Mode().Perm())
	}
}

func TestEnsureRuntimeDir_ExistingDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runtime")

	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("failed to create directory: %v", err)
	}

	t.Run("preserves correct permissions", func(t *testing.T) {
		if err := EnsureRuntimeDir(dir); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		st, err := os.Lstat(dir)
		if err != nil {
			t.Fatalf("failed to stat directory: %v", err)
		}

		if st.Mode().Perm() != 0o700 {
			t.Fatalf("expected permissions 0700, got %04o", st.Mode().Perm())
		}
	})

	t.Run("fixes incorrect permissions", func(t *testing.T) {
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatalf("failed to change permissions: %v", err)
		}

		if err := EnsureRuntimeDir(dir); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		st, err := os.Lstat(dir)
		if err != nil {
			t.Fatalf("failed to stat directory: %v", err)
		}

		if st.Mode().Perm() != 0o700 {
			t.Fatalf("expected permissions 0700, got %04o", st.Mode().Perm())
		}
	})
}

func TestEnsureRuntimeDir_Idempotent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runtime")

	for i := 0; i < 3; i++ {
		if err := EnsureRuntimeDir(dir); err != nil {
			t.Fatalf("call %d: unexpected error: %v", i+1, err)
		}
	}

	st, err := os.Lstat(dir)
	if err != nil {
		t.Fatalf("failed to stat directory: %v", err)
	}

	if !st.IsDir() {
		t.Fatal("expected directory")
	}

	if st.Mode().Perm() != 0o700 {
		t.Fatalf("expected permissions 0700, got %04o", st.Mode().Perm())
	}
}

func TestEnsureRuntimeDir_RejectsSymlink(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	link := filepath.Join(root, "runtime")

	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatalf("failed to create target: %v", err)
	}

	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}

	err := EnsureRuntimeDir(link)

	if err == nil {
		t.Fatal("expected error for symlink")
	}

	if !strings.Contains(err.Error(), "is not a directory") {
		t.Fatalf("expected symlink rejection error, got %v", err)
	}

	// Ensure the target was not modified.
	st, err := os.Stat(target)
	if err != nil {
		t.Fatalf("failed to stat target: %v", err)
	}

	if st.Mode().Perm() != 0o700 {
		t.Fatalf("expected target permissions 0700, got %04o", st.Mode().Perm())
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
