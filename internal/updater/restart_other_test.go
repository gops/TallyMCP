//go:build !windows

package updater

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestResolveRestartExecutable_StripsOldSuffixAndPrefersRecorded(t *testing.T) {
	tmpDir := t.TempDir()
	newBin := filepath.Join(tmpDir, "tally-mcp")
	oldBin := newBin + ".old"

	header := []byte{0x7F, 'E', 'L', 'F', 0x02, 0x01, 0x01, 0x00}
	if runtime.GOOS == "darwin" {
		header = []byte{0xCF, 0xFA, 0xED, 0xFE, 0x00, 0x00, 0x00, 0x00}
	}
	if err := os.WriteFile(newBin, header, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldBin, header, 0755); err != nil {
		t.Fatal(err)
	}

	setLastUpdatedExePath("")
	if got := resolveRestartExecutable(oldBin); got != newBin {
		t.Errorf("resolveRestartExecutable(%q) = %q, want %q", oldBin, got, newBin)
	}

	setLastUpdatedExePath(newBin)
	defer setLastUpdatedExePath("")
	if got := resolveRestartExecutable(oldBin); got != newBin {
		t.Errorf("with recorded path: resolveRestartExecutable(%q) = %q, want %q", oldBin, got, newBin)
	}
}
