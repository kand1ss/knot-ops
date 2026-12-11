package paths

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func shortTestDir(t *testing.T) string {
	t.Helper()

	if runtime.GOOS == "windows" {
		return t.TempDir()
	}

	dir, err := os.MkdirTemp("/tmp", "knot-")
	if err != nil {
		t.Fatalf("failed to create test directory: %v", err)
	}

	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("failed to remove test directory: %v", err)
		}
	})

	return dir
}

func TestRuntimeDir_EnvOverride(t *testing.T) {
	t.Run("uses absolute environment path", func(t *testing.T) {
		dir := filepath.Join(shortTestDir(t), "custom", "..", "runtime")
		t.Setenv(envRuntimeDir, dir)

		got, err := RuntimeDir()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		expected := filepath.Clean(dir)
		if got != expected {
			t.Fatalf("expected %q, got %q", expected, got)
		}
	})

	t.Run("rejects relative environment path", func(t *testing.T) {
		t.Setenv(envRuntimeDir, "relative/runtime")

		got, err := RuntimeDir()

		if err == nil {
			t.Fatal("expected error")
		}
		if got != "" {
			t.Fatalf("expected empty path, got %q", got)
		}
		if !errors.Is(err, ErrRuntimeDir) {
			t.Fatalf("expected ErrRuntimeDir, got %v", err)
		}
	})

	t.Run("does not create runtime directory", func(t *testing.T) {
		dir := filepath.Join(shortTestDir(t), "nonexistent")
		t.Setenv(envRuntimeDir, dir)

		got, err := RuntimeDir()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != dir {
			t.Fatalf("expected %q, got %q", dir, got)
		}

		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected directory to remain nonexistent, got %v", err)
		}
	})
}

func TestRuntimeDir_SocketPathLength(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("socket path length restriction does not apply on Windows")
	}

	// Calculate a directory path whose socket path has exactly maxSocketPath bytes.
	dirLength := maxSocketPath - 1 - len(socketFile)
	dir := string(os.PathSeparator) + strings.Repeat("a", dirLength-1)

	t.Run("accepts path at maximum length", func(t *testing.T) {
		t.Setenv(envRuntimeDir, dir)

		got, err := RuntimeDir()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if got != dir {
			t.Fatalf("expected %q, got %q", dir, got)
		}

		socketPath := filepath.Join(got, socketFile)
		if len(socketPath) != maxSocketPath {
			t.Fatalf("expected socket path length %d, got %d",
				maxSocketPath, len(socketPath))
		}
	})

	t.Run("rejects path exceeding maximum length", func(t *testing.T) {
		longDir := dir + "a"
		t.Setenv(envRuntimeDir, longDir)

		got, err := RuntimeDir()

		if err == nil {
			t.Fatal("expected error")
		}
		if got != "" {
			t.Fatalf("expected empty path, got %q", got)
		}
		if !errors.Is(err, ErrRuntimeDir) {
			t.Fatalf("expected ErrRuntimeDir, got %v", err)
		}
		if !strings.Contains(err.Error(), "socket path too long") {
			t.Fatalf("expected socket path length error, got %v", err)
		}
	})
}

func TestResolveRuntimeDir_EnvOverride(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runtime", "..", "custom")
	t.Setenv(envRuntimeDir, dir)

	got, err := resolveRuntimeDir()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expected := filepath.Clean(dir)
	if got != expected {
		t.Fatalf("expected %q, got %q", expected, got)
	}
}

func TestResolveRuntimeDir_RejectsRelativeEnv(t *testing.T) {
	t.Setenv(envRuntimeDir, "relative/path")

	got, err := resolveRuntimeDir()

	if err == nil {
		t.Fatal("expected error")
	}
	if got != "" {
		t.Fatalf("expected empty path, got %q", got)
	}
	if !errors.Is(err, ErrRuntimeDir) {
		t.Fatalf("expected ErrRuntimeDir, got %v", err)
	}
}

func TestResolveRuntimeDir_PlatformDefault(t *testing.T) {
	t.Setenv(envRuntimeDir, "")

	switch runtime.GOOS {
	case "windows":
		t.Run("uses LOCALAPPDATA", func(t *testing.T) {
			base := filepath.Join(t.TempDir(), "local")
			t.Setenv("LOCALAPPDATA", base)

			got, err := resolveRuntimeDir()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			expected := filepath.Join(base, appDirName, "run")
			if got != expected {
				t.Fatalf("expected %q, got %q", expected, got)
			}
		})

		t.Run("rejects missing LOCALAPPDATA", func(t *testing.T) {
			t.Setenv("LOCALAPPDATA", "")

			got, err := resolveRuntimeDir()

			if err == nil {
				t.Fatal("expected error")
			}
			if got != "" {
				t.Fatalf("expected empty path, got %q", got)
			}
			if !errors.Is(err, ErrRuntimeDir) {
				t.Fatalf("expected ErrRuntimeDir, got %v", err)
			}
		})

	case "darwin":
		t.Run("uses temporary fallback", func(t *testing.T) {
			got, err := resolveRuntimeDir()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			expected := tempFallback()
			if got != expected {
				t.Fatalf("expected %q, got %q", expected, got)
			}
		})

	default:
		t.Run("uses XDG_RUNTIME_DIR when absolute", func(t *testing.T) {
			base := t.TempDir()
			t.Setenv("XDG_RUNTIME_DIR", base)

			got, err := resolveRuntimeDir()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			expected := filepath.Join(base, appDirName)
			if got != expected {
				t.Fatalf("expected %q, got %q", expected, got)
			}
		})

		t.Run("ignores relative XDG_RUNTIME_DIR", func(t *testing.T) {
			t.Setenv("XDG_RUNTIME_DIR", "relative/path")

			run := filepath.Join("/run/user", strconv.Itoa(os.Getuid()))

			expected := tempFallback()
			if st, err := os.Stat(run); err == nil && st.IsDir() {
				expected = filepath.Join(run, appDirName)
			}

			got, err := resolveRuntimeDir()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if got != expected {
				t.Fatalf("expected %q, got %q", expected, got)
			}
		})

		t.Run("uses temporary fallback when XDG_RUNTIME_DIR is empty", func(t *testing.T) {
			t.Setenv("XDG_RUNTIME_DIR", "")

			run := filepath.Join("/run/user", strconv.Itoa(os.Getuid()))

			expected := tempFallback()
			if st, err := os.Stat(run); err == nil && st.IsDir() {
				expected = filepath.Join(run, appDirName)
			}

			got, err := resolveRuntimeDir()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if got != expected {
				t.Fatalf("expected %q, got %q", expected, got)
			}
		})
	}
}

func TestTempFallback(t *testing.T) {
	got := tempFallback()

	expected := filepath.Join(
		os.TempDir(),
		appDirName+"-"+strconv.Itoa(os.Getuid()),
	)

	if got != expected {
		t.Fatalf("expected %q, got %q", expected, got)
	}

	if !filepath.IsAbs(got) {
		t.Fatalf("expected absolute path, got %q", got)
	}
}
