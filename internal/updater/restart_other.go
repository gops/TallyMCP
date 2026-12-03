//go:build !windows

package updater

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// PrepareRestart is a no-op on Unix platforms because CompleteRestart replaces
// the current process in-place via execve after graceful shutdown releases ports.
func PrepareRestart(_ bool) error {
	return nil
}

// resolveRestartExecutable resolves the newly installed binary path on Unix.
// On Linux, after ApplyUpdate renames <exe> -> <exe>.old, /proc/self/exe tracks
// the renamed inode and returns "<exe>.old"; we prefer the path recorded by
// ApplyUpdate or strip ".old" when the replacement binary is in place.
func resolveRestartExecutable(reportedExe string) string {
	if recorded := getLastUpdatedExePath(); recorded != "" && IsValidBinary(recorded) {
		return recorded
	}
	if strings.HasSuffix(reportedExe, ".old") {
		trimmed := strings.TrimSuffix(reportedExe, ".old")
		if trimmed != "" && IsValidBinary(trimmed) {
			return trimmed
		}
	}
	return reportedExe
}

// CompleteRestart replaces the current process in-place with the newly installed
// executable, preserving arguments and environment.
func CompleteRestart() error {
	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolving executable path: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
		exePath = resolved
	}
	exePath = resolveRestartExecutable(exePath)
	if err := syscall.Exec(exePath, os.Args, os.Environ()); err != nil {
		return fmt.Errorf("exec %s: %w", exePath, err)
	}
	return nil
}
