package updater

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

var staleUpdateTempRegex = regexp.MustCompile(`^(update|extracted)-[0-9]+\.(tmp|exe)$`)

// CleanupOldBinary safely cleans up leftover files from a previous update (such as
// <exe>.old and stale update-*.tmp / extracted-*.tmp files). It tries moving them to
// the OS Trash / Recycle Bin first and falls back to direct deletion if Trash is
// unavailable. On Windows, if <exe>.old is momentarily locked while the previous
// process finishes exiting, a brief background retry completes the cleanup.
func CleanupOldBinary() {
	exePath, err := os.Executable()
	if err != nil {
		return
	}
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
		exePath = resolved
	}
	if err := CleanupOldBinaryAt(exePath); err != nil {
		// Retry briefly in background (e.g. if the previous process on Windows took
		// slightly longer to release its executable image lock during restart).
		go func(target string) {
			for attempt := 0; attempt < 15; attempt++ {
				time.Sleep(time.Second)
				if retryErr := CleanupOldBinaryAt(target); retryErr == nil {
					return
				}
			}
		}(exePath)
	}
}

// CleanupOldBinaryAt safely cleans up leftover update files associated with exePath.
func CleanupOldBinaryAt(exePath string) error {
	return cleanupOldBinaryInDir(exePath, MoveToTrashWithRetry, removeFileWithRetry)
}

// MoveToTrashWithRetry attempts MoveToTrash with brief retries on transient lock errors
// (e.g. right after a previous process exits on Windows during auto-restart).
func MoveToTrashWithRetry(path string) error {
	var err error
	for attempt := 0; attempt < 4; attempt++ {
		if _, statErr := os.Lstat(path); os.IsNotExist(statErr) {
			return nil
		}
		err = MoveToTrash(path)
		if err == nil {
			return nil
		}
		if attempt < 3 {
			time.Sleep(250 * time.Millisecond)
		}
	}
	return err
}

func cleanupOldBinaryInDir(exePath string, trashFn func(string) error, fallbackRemoveFn func(string) error) error {
	if exePath == "" || trashFn == nil {
		return nil
	}
	exeDir := filepath.Dir(exePath)
	exeName := filepath.Base(exePath)
	if exeDir == "" || exeName == "" || exeName == "." {
		return nil
	}

	entries, err := os.ReadDir(exeDir)
	if err != nil {
		return err
	}

	expectedOldName := exeName + ".old"
	expectedLockName := exeName + ".update.lock"
	var firstErr error

	for _, entry := range entries {
		name := entry.Name()
		candidate := filepath.Join(exeDir, name)

		// Reject symlinks and directories immediately via Lstat
		fi, lerr := os.Lstat(candidate)
		if lerr != nil || fi.IsDir() || !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 {
			continue
		}

		// Clean up stale update lockfiles left by a hard crash
		if namesMatch(name, expectedLockName) {
			if time.Since(fi.ModTime()) > staleLockAge {
				_ = os.Remove(candidate)
			}
			continue
		}

		isOldExe := namesMatch(name, expectedOldName)
		isStaleTemp := staleUpdateTempRegex.MatchString(name)

		if !isOldExe && !isStaleTemp {
			continue
		}

		// Extra safety: ensure <exe>.old is actually an executable binary for this OS
		if isOldExe && !IsValidBinary(candidate) {
			log.Printf("[WARN] Skipping cleanup of %s: file is not a valid executable binary", candidate)
			continue
		}

		if err := trashFn(candidate); err != nil {
			// Fall back to direct removal when OS Trash / Recycle Bin is unavailable
			if fallbackRemoveFn != nil {
				if rmErr := fallbackRemoveFn(candidate); rmErr == nil {
					if isOldExe {
						log.Printf("[INFO] Removed previous executable %s (trash unavailable: %v)", candidate, err)
					} else {
						log.Printf("[INFO] Deleted stale update temp file %s", candidate)
					}
					continue
				} else {
					err = fmt.Errorf("trash failed (%v) and direct removal failed: %w", err, rmErr)
				}
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("cleaning up %s: %w", candidate, err)
			}
			log.Printf("[WARN] Could not clean up old update file %s: %v", candidate, err)
		} else if isOldExe {
			log.Printf("[INFO] Moved previous executable %s to trash", candidate)
		}
	}

	return firstErr
}

func namesMatch(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}
