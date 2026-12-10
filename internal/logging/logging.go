package logging

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

const defaultMaxLogBytes int64 = 5 * 1024 * 1024 // 5 MiB

// DefaultLogPath returns the platform-appropriate persistent log file path.
// On Windows, this resolves to %LOCALAPPDATA%\TallyMCP\tally-mcp.log.
func DefaultLogPath() string {
	if runtime.GOOS == "windows" {
		if localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localAppData != "" {
			return filepath.Join(localAppData, "TallyMCP", "tally-mcp.log")
		}
		if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
			return filepath.Join(cfgDir, "TallyMCP", "tally-mcp.log")
		}
		return filepath.Join(os.TempDir(), "TallyMCP", "tally-mcp.log")
	}

	if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
		return filepath.Join(cfgDir, "tally-mcp", "tally-mcp.log")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".tally-mcp", "tally-mcp.log")
	}
	return filepath.Join(os.TempDir(), "tally-mcp.log")
}

// ResolveLogPath returns customPath if non-empty, otherwise DefaultLogPath().
func ResolveLogPath(customPath string) string {
	if p := strings.TrimSpace(customPath); p != "" {
		return p
	}
	return DefaultLogPath()
}

// RotatingFileWriter is a thread-safe, size-bounded file writer that rotates
// the active log file to "<path>.1" when it exceeds maxBytes.
type RotatingFileWriter struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
	file     *os.File
	size     int64
}

// NewRotatingFileWriter opens or creates path for appending and rotates at maxBytes.
func NewRotatingFileWriter(path string, maxBytes int64) (*RotatingFileWriter, error) {
	if maxBytes <= 0 {
		maxBytes = defaultMaxLogBytes
	}
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	var curSize int64
	if fi, statErr := f.Stat(); statErr == nil {
		curSize = fi.Size()
	}
	return &RotatingFileWriter{
		path:     path,
		maxBytes: maxBytes,
		file:     f,
		size:     curSize,
	}, nil
}

// Write appends p to the log file, rotating to "<path>.1" first if needed.
func (w *RotatingFileWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.file == nil {
		return 0, os.ErrClosed
	}
	if w.size > 0 && w.size+int64(len(p)) > w.maxBytes {
		if err := w.rotateLocked(); err != nil {
			return 0, err
		}
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

func (w *RotatingFileWriter) rotateLocked() error {
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}
	backup := w.path + ".1"
	_ = os.Remove(backup) // Required on Windows before os.Rename
	if err := os.Rename(w.path, backup); err != nil && !os.IsNotExist(err) {
		// If rename fails (e.g. transient lock), truncate in place so logging continues.
		f, openErr := os.OpenFile(w.path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if openErr != nil {
			return openErr
		}
		w.file = f
		w.size = 0
		return nil
	}
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	w.file = f
	w.size = 0
	return nil
}

// Close closes the underlying log file.
func (w *RotatingFileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

// teeWriter writes to secondary best-effort (ignoring errors such as invalid stderr
// handle in -H=windowsgui builds) and always writes to primary.
type teeWriter struct {
	primary   io.Writer
	secondary io.Writer
}

func (t *teeWriter) Write(p []byte) (int, error) {
	if t.secondary != nil {
		_, _ = t.secondary.Write(p)
	}
	return t.primary.Write(p)
}

// Setup configures the standard library logger to tee output to both os.Stderr
// (best-effort) and a size-bounded rotating log file at path (or DefaultLogPath()).
func Setup(path string, maxBytes int64) (string, io.Closer, error) {
	resolved := ResolveLogPath(path)
	rw, err := NewRotatingFileWriter(resolved, maxBytes)
	if err != nil {
		return "", nil, err
	}
	log.SetOutput(&teeWriter{
		primary:   rw,
		secondary: os.Stderr,
	})
	return resolved, rw, nil
}
