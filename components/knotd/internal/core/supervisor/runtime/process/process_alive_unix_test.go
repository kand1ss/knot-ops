//go:build unix

package process_test

import (
	"errors"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// processAlive reports whether pid refers to a live (non-zombie) process.
// Windows counterpart lives in runtime_windows_test.go.
func processAlive(pid int) bool {
	if alive, determined := linuxProcAlive(pid); determined {
		return alive
	}
	// Non-Linux unix (or unusable /proc): signal-0 probe. EPERM means "exists,
	// not ours" => alive (fail-safe: never report a false "dead" -> false green).
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// linuxProcAlive treats zombies ('Z') and dead ('X') as not alive: an orphan
// reparented to a non-reaping PID 1 (e.g. container without --init) stays a
// zombie forever, and kill(pid, 0) succeeds on zombies.
func linuxProcAlive(pid int) (alive, determined bool) {
	if runtime.GOOS != "linux" {
		return false, false
	}
	// Guard against a missing /proc mount: ENOENT would otherwise read as "dead".
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		return false, false
	}
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, true
		}
		return false, false // hidepid / EACCES: fall back to the signal probe
	}
	// Format: "pid (comm) S ..." where comm may contain spaces and parens,
	// so the state field follows the LAST ')'.
	s := string(data)
	i := strings.LastIndexByte(s, ')')
	if i < 0 || i+2 >= len(s) {
		return true, true // unparseable: fail-safe alive
	}
	state := s[i+2]
	return state != 'Z' && state != 'X', true
}
