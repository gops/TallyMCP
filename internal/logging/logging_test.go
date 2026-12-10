package logging

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("invalid handle")
}

func TestRotatingFileWriter_RotatesAndBoundsSize(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "sub", "tally-mcp.log")

	w, err := NewRotatingFileWriter(logPath, 64)
	if err != nil {
		t.Fatalf("NewRotatingFileWriter failed: %v", err)
	}
	defer w.Close()

	line := strings.Repeat("A", 30) + "\n" // 31 bytes
	if _, err := w.Write([]byte(line)); err != nil {
		t.Fatalf("write 1 failed: %v", err)
	}
	if _, err := w.Write([]byte(line)); err != nil {
		t.Fatalf("write 2 failed: %v", err)
	}
	// 3rd write (62 + 31 = 93 > 64) triggers rotation to .1
	line3 := strings.Repeat("B", 30) + "\n"
	if _, err := w.Write([]byte(line3)); err != nil {
		t.Fatalf("write 3 failed: %v", err)
	}

	curData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read active log failed: %v", err)
	}
	if string(curData) != line3 {
		t.Errorf("expected active log to contain %q, got %q", line3, string(curData))
	}

	bakData, err := os.ReadFile(logPath + ".1")
	if err != nil {
		t.Fatalf("read backup log .1 failed: %v", err)
	}
	if string(bakData) != line+line {
		t.Errorf("expected backup log to contain %q, got %q", line+line, string(bakData))
	}
}

func TestTeeWriter_IgnoresSecondaryError(t *testing.T) {
	var primary bytes.Buffer
	tw := &teeWriter{
		primary:   &primary,
		secondary: failingWriter{},
	}

	msg := []byte("[INFO] hello windowsgui\n")
	n, err := tw.Write(msg)
	if err != nil {
		t.Fatalf("expected teeWriter to ignore secondary error, got: %v", err)
	}
	if n != len(msg) {
		t.Fatalf("expected n=%d, got %d", len(msg), n)
	}
	if primary.String() != string(msg) {
		t.Fatalf("expected primary buffer %q, got %q", string(msg), primary.String())
	}
}
