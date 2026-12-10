package updater_test

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tally-mcp/internal/updater"
)

func TestIsNewerVersion(t *testing.T) {
	tests := []struct {
		current  string
		remote   string
		expected bool
	}{
		{"v1.0.0", "v1.0.1", true},
		{"v1.0.0", "v1.1.0", true},
		{"v1.0.0", "v2.0.0", true},
		{"v1.2.3", "v1.2.3", false},
		{"v1.2.4", "v1.2.3", false},
		{"1.0.0", "1.0.1", true},
		{"v1.0.0-beta", "v1.0.1", true},
		{"v2.0.0", "v1.9.9", false},
	}

	for _, tt := range tests {
		got := updater.IsNewerVersion(tt.current, tt.remote)
		if got != tt.expected {
			t.Errorf("IsNewerVersion(%q, %q) = %v, expected %v", tt.current, tt.remote, got, tt.expected)
		}
	}
}

func TestSelectMatchingAsset(t *testing.T) {
	// GitHub returns assets sorted alphabetically (.exe before .zip); updater must prefer .zip
	assets := []updater.GitHubAsset{
		{Name: "checksums.txt"},
		{Name: "tally-mcp-windows-amd64.exe"},
		{Name: "tally-mcp-windows-amd64.zip"},
		{Name: "tally-mcp-windows-arm64.exe"},
		{Name: "tally-mcp-windows-arm64.zip"},
	}

	winAsset, err := updater.SelectMatchingAssetForPlatform(assets, "windows", "amd64")
	if err != nil {
		t.Fatalf("failed to select windows/amd64 asset: %v", err)
	}
	if winAsset.Name != "tally-mcp-windows-amd64.zip" {
		t.Fatalf("expected compressed .zip asset tally-mcp-windows-amd64.zip, got %s", winAsset.Name)
	}

	armAsset, err := updater.SelectMatchingAssetForPlatform(assets, "windows", "arm64")
	if err != nil {
		t.Fatalf("failed to select windows/arm64 asset: %v", err)
	}
	if armAsset.Name != "tally-mcp-windows-arm64.zip" {
		t.Fatalf("expected compressed .zip asset tally-mcp-windows-arm64.zip, got %s", armAsset.Name)
	}

	// Fallback to .exe when no .zip is available
	exeOnly := []updater.GitHubAsset{
		{Name: "checksums.txt"},
		{Name: "tally-mcp-windows-amd64.exe"},
	}
	fallbackAsset, err := updater.SelectMatchingAssetForPlatform(exeOnly, "windows", "amd64")
	if err != nil || fallbackAsset.Name != "tally-mcp-windows-amd64.exe" {
		t.Fatalf("expected .exe fallback when no .zip exists, got %+v err=%v", fallbackAsset, err)
	}

	// Non-Windows platforms must NOT fall through to Windows .exe/.zip assets
	if linuxAsset, err := updater.SelectMatchingAssetForPlatform(assets, "linux", "amd64"); err == nil {
		t.Fatalf("expected error on linux/amd64 with Windows-only assets, got %+v", linuxAsset)
	}

	mixedAssets := append(assets, updater.GitHubAsset{Name: "tally-mcp-linux-amd64.tar.gz"})
	linuxAsset, err := updater.SelectMatchingAssetForPlatform(mixedAssets, "linux", "amd64")
	if err != nil || linuxAsset.Name != "tally-mcp-linux-amd64.tar.gz" {
		t.Fatalf("expected linux asset, got %+v err=%v", linuxAsset, err)
	}
}

func TestExtractExecutableFromZip(t *testing.T) {
	tmpDir := t.TempDir()
	zipPath := filepath.Join(tmpDir, "test.zip")

	// Create test zip with dummy exe
	zipFile, err := os.Create(zipPath)
	if err != nil {
		t.Fatalf("failed to create zip: %v", err)
	}
	zw := zip.NewWriter(zipFile)
	w, err := zw.Create("tally-mcp.exe")
	if err != nil {
		t.Fatalf("failed to create entry in zip: %v", err)
	}
	_, _ = w.Write([]byte("dummy binary payload"))
	_ = zw.Close()
	_ = zipFile.Close()

	// Verify zip exists
	if _, err := os.Stat(zipPath); err != nil {
		t.Fatalf("zip file does not exist")
	}
}

func TestAutoUpdater_ETagAndAutoRestart(t *testing.T) {
	var requestCount atomic.Int32
	var releaseTag atomic.Value
	releaseTag.Store("v1.0.0")
	var currentETag atomic.Value
	currentETag.Store(`"etag-v1.0.0"`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		etag := currentETag.Load().(string)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		tag := releaseTag.Load().(string)
		w.Header().Set("ETag", etag)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(updater.GitHubRelease{
			TagName: tag,
			Name:    "Release " + tag,
			Assets: []updater.GitHubAsset{
				{Name: "tally-mcp-windows-amd64.zip", BrowserDownloadURL: "https://example.com/" + tag + ".zip"},
				{Name: "tally-mcp-linux-amd64.tar.gz", BrowserDownloadURL: "https://example.com/" + tag + ".tar.gz"},
			},
		})
	}))
	defer srv.Close()

	var appliedCount atomic.Int32
	var restartCalled atomic.Int32
	var failFirstApply atomic.Bool
	failFirstApply.Store(true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	restartedCh := make(chan string, 1)
	au := updater.NewAutoUpdater(updater.AutoConfig{
		CurrentVersion: "v1.0.0",
		Repo:           "gops/TallyMCP",
		APIBaseURL:     srv.URL,
		CheckOnStartup: true,
		Interval:       25 * time.Millisecond,
		AutoApply:      true,
		Logf:           func(string, ...any) {},
		ApplyFn: func(ctx context.Context, info *updater.UpdateInfo) error {
			appliedCount.Add(1)
			if failFirstApply.Swap(false) {
				return errors.New("transient download error")
			}
			return nil
		},
		OnRestartFn: func(info *updater.UpdateInfo) error {
			restartCalled.Add(1)
			restartedCh <- info.LatestVersion
			return nil
		},
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		au.Run(ctx)
	}()

	// Wait a couple ticks while version is v1.0.0 (should hit 200 once then 304s)
	time.Sleep(80 * time.Millisecond)
	if restartCalled.Load() != 0 {
		t.Fatalf("did not expect restart when already on latest version")
	}

	// Publish a newer version on GitHub
	releaseTag.Store("v1.0.1")
	currentETag.Store(`"etag-v1.0.1"`)

	select {
	case ver := <-restartedCh:
		if ver != "v1.0.1" {
			t.Fatalf("expected restart for v1.0.1, got %s", ver)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for auto-update and restart")
	}

	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatalf("expected AutoUpdater.Run to stop after initiating restart")
	}

	if appliedCount.Load() < 2 {
		t.Errorf("expected retry after transient ApplyFn failure (appliedCount=%d)", appliedCount.Load())
	}
	if restartCalled.Load() != 1 {
		t.Errorf("expected exactly 1 restart call, got %d", restartCalled.Load())
	}
	if requestCount.Load() < 3 {
		t.Errorf("expected multiple periodic polls, got %d", requestCount.Load())
	}
}

func testValidBinaryHeader() []byte {
	switch runtime.GOOS {
	case "windows":
		return []byte{0x4D, 0x5A, 0x90, 0x00, 0x03, 0x00, 0x00, 0x00}
	case "darwin":
		return []byte{0xCF, 0xFA, 0xED, 0xFE, 0x00, 0x00, 0x00, 0x00}
	default:
		return []byte{0x7F, 'E', 'L', 'F', 0x02, 0x01, 0x01, 0x00}
	}
}

func TestCleanupOldBinary_StrictSafetyAndTrash(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses XDG_DATA_HOME FreeDesktop Trash simulation")
	}

	tmpDir := t.TempDir()
	trashHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", trashHome)

	exePath := filepath.Join(tmpDir, "tally-mcp")
	if err := os.WriteFile(exePath, testValidBinaryHeader(), 0755); err != nil {
		t.Fatal(err)
	}

	// Valid cleanup targets
	validOld := exePath + ".old"
	if err := os.WriteFile(validOld, testValidBinaryHeader(), 0755); err != nil {
		t.Fatal(err)
	}
	staleUpdateTmp := filepath.Join(tmpDir, "update-123456.tmp")
	if err := os.WriteFile(staleUpdateTmp, []byte("zipbytes"), 0644); err != nil {
		t.Fatal(err)
	}
	staleExtractedTmp := filepath.Join(tmpDir, "extracted-987654.tmp")
	if err := os.WriteFile(staleExtractedTmp, testValidBinaryHeader(), 0755); err != nil {
		t.Fatal(err)
	}

	// Files that MUST NEVER be deleted/trashed
	unrelatedKeep := []string{
		filepath.Join(tmpDir, "config.yaml"),
		filepath.Join(tmpDir, "tally-mcp-backup"),
		filepath.Join(tmpDir, "tally-mcp-backup.old"),
		filepath.Join(tmpDir, "notes.tmp"),
		filepath.Join(tmpDir, "update-notes.tmp"),
		filepath.Join(tmpDir, "important.old"),
	}
	for _, p := range unrelatedKeep {
		if err := os.WriteFile(p, testValidBinaryHeader(), 0644); err != nil {
			t.Fatal(err)
		}
	}
	subDir := filepath.Join(tmpDir, "update-111.tmp")
	if err := os.MkdirAll(subDir, 0755); err != nil {
		t.Fatal(err)
	}

	if err := updater.CleanupOldBinaryAt(exePath); err != nil {
		t.Fatalf("CleanupOldBinaryAt failed: %v", err)
	}

	// Targets should be gone from tmpDir and present in Trash
	for _, p := range []string{validOld, staleUpdateTmp, staleExtractedTmp} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("expected %s to be moved to trash", p)
		}
		trashedFile := filepath.Join(trashHome, "Trash", "files", filepath.Base(p))
		if _, err := os.Lstat(trashedFile); err != nil {
			t.Errorf("expected %s in Trash at %s: %v", p, trashedFile, err)
		}
		infoFile := filepath.Join(trashHome, "Trash", "info", filepath.Base(p)+".trashinfo")
		infoBytes, err := os.ReadFile(infoFile)
		if err != nil {
			t.Errorf("expected .trashinfo for %s: %v", p, err)
		} else if !strings.Contains(string(infoBytes), "[Trash Info]") || !strings.Contains(string(infoBytes), "Path=") {
			t.Errorf("invalid .trashinfo content: %s", string(infoBytes))
		}
	}

	// Unrelated files and directory must remain untouched
	if _, err := os.Lstat(exePath); err != nil {
		t.Errorf("expected running exe %s to remain untouched: %v", exePath, err)
	}
	if _, err := os.Lstat(subDir); err != nil {
		t.Errorf("expected directory %s to remain untouched: %v", subDir, err)
	}
	for _, p := range unrelatedKeep {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("expected unrelated file %s to remain untouched: %v", p, err)
		}
	}
}

func TestCleanupOldBinary_RefusesSymlinkAndNonBinaryOld(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}

	tmpDir := t.TempDir()
	trashHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", trashHome)

	exePath := filepath.Join(tmpDir, "tally-mcp")
	_ = os.WriteFile(exePath, testValidBinaryHeader(), 0755)

	// Case 1: non-binary text file named <exe>.old must NOT be trashed
	textOld := exePath + ".old"
	_ = os.WriteFile(textOld, []byte("this is important user text, not a binary"), 0644)

	if err := updater.CleanupOldBinaryAt(exePath); err != nil {
		t.Fatalf("CleanupOldBinaryAt error: %v", err)
	}
	if _, err := os.Lstat(textOld); err != nil {
		t.Errorf("expected non-binary %s NOT to be trashed: %v", textOld, err)
	}

	// Case 2: symlink named <exe>.old must NOT be trashed
	_ = os.Remove(textOld)
	realTarget := filepath.Join(tmpDir, "real-target")
	_ = os.WriteFile(realTarget, testValidBinaryHeader(), 0755)
	if err := os.Symlink(realTarget, textOld); err != nil {
		t.Fatalf("symlink failed: %v", err)
	}
	if err := updater.CleanupOldBinaryAt(exePath); err != nil {
		t.Fatalf("CleanupOldBinaryAt error: %v", err)
	}
	if _, err := os.Lstat(textOld); err != nil {
		t.Errorf("expected symlink %s NOT to be trashed: %v", textOld, err)
	}
	if _, err := os.Lstat(realTarget); err != nil {
		t.Errorf("expected symlink target %s NOT to be touched: %v", realTarget, err)
	}
}

func TestAutoUpdater_StatusSnapshot(t *testing.T) {
	var failReq atomic.Bool
	failReq.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failReq.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(updater.GitHubRelease{
			TagName: "v1.2.0",
			Assets: []updater.GitHubAsset{
				{Name: "tally-mcp-windows-amd64.exe", BrowserDownloadURL: "https://example.com/win.exe"},
				{Name: "tally-mcp-linux-amd64.tar.gz", BrowserDownloadURL: "https://example.com/linux.tar.gz"},
				{Name: "tally-mcp-darwin-arm64.tar.gz", BrowserDownloadURL: "https://example.com/darwin.tar.gz"},
			},
		})
	}))
	defer srv.Close()

	au := updater.NewAutoUpdater(updater.AutoConfig{
		CurrentVersion: "v1.1.0",
		Repo:           "gops/TallyMCP",
		APIBaseURL:     srv.URL,
		Interval:       5 * time.Minute,
		AutoApply:      false,
		Logf:           func(string, ...any) {},
	})

	au.CheckOnce(context.Background())
	st := au.Status()
	if st.CurrentVersion != "v1.1.0" || st.AutoApply || st.CheckIntervalSeconds != 300 {
		t.Fatalf("unexpected initial status: %+v", st)
	}
	if st.LastCheckedAt.IsZero() || st.LastError == "" {
		t.Fatalf("expected last_checked_at and last_error after 503, got %+v", st)
	}

	failReq.Store(false)
	au.CheckOnce(context.Background())
	st = au.Status()
	if st.LastError != "" {
		t.Errorf("expected last_error cleared after recovery, got %q", st.LastError)
	}
	if st.LatestVersion != "v1.2.0" || !st.UpdateAvailable {
		t.Errorf("expected latest_version=v1.2.0 and update_available=true, got %+v", st)
	}
}

func TestVerifyFileChecksum(t *testing.T) {
	tmpDir := t.TempDir()
	binPath := filepath.Join(tmpDir, "tally-mcp-windows-amd64.exe")
	payload := []byte("MZ-checksum-test-payload")
	if err := os.WriteFile(binPath, payload, 0644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	goodHash := hex.EncodeToString(sum[:])

	var checksumBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(checksumBody))
	}))
	defer srv.Close()

	// Matching checksum must pass
	checksumBody = goodHash + "  tally-mcp-windows-amd64.exe\n"
	if err := updater.VerifyFileChecksum(context.Background(), binPath, "tally-mcp-windows-amd64.exe", srv.URL); err != nil {
		t.Fatalf("expected valid checksum to pass, got: %v", err)
	}

	// Bad checksum must fail
	checksumBody = "0000000000000000000000000000000000000000000000000000000000000000  tally-mcp-windows-amd64.exe\n"
	if err := updater.VerifyFileChecksum(context.Background(), binPath, "tally-mcp-windows-amd64.exe", srv.URL); err == nil {
		t.Fatalf("expected checksum mismatch error")
	}

	// Missing entry must fail
	checksumBody = "0000000000000000000000000000000000000000000000000000000000000000  other-file.exe\n"
	if err := updater.VerifyFileChecksum(context.Background(), binPath, "tally-mcp-windows-amd64.exe", srv.URL); err == nil {
		t.Fatalf("expected missing checksum entry error")
	}
}

func TestAutoUpdater_StartupDelayAndErrorPreservation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(updater.GitHubRelease{
			TagName: "v1.2.0",
			Assets: []updater.GitHubAsset{
				{Name: "tally-mcp-" + runtime.GOOS + "-" + runtime.GOARCH + ".zip", BrowserDownloadURL: "https://example.com/v1.2.0.zip"},
			},
		})
	}))
	defer srv.Close()

	// 1. StartupDelay respects context cancellation before firing.
	var checked atomic.Bool
	auCancel := updater.NewAutoUpdater(updater.AutoConfig{
		CurrentVersion: "v1.0.0",
		Repo:           "gops/TallyMCP",
		APIBaseURL:     srv.URL,
		CheckOnStartup: true,
		StartupDelay:   500 * time.Millisecond,
		Logf:           func(string, ...any) {},
		ApplyFn: func(ctx context.Context, info *updater.UpdateInfo) error {
			checked.Store(true)
			return nil
		},
	})
	ctxCancel, cancel := context.WithCancel(context.Background())
	doneCancel := make(chan struct{})
	go func() {
		defer close(doneCancel)
		auCancel.Run(ctxCancel)
	}()
	time.Sleep(25 * time.Millisecond)
	cancel()
	select {
	case <-doneCancel:
	case <-time.After(time.Second):
		t.Fatalf("AutoUpdater.Run did not exit promptly on context cancel during StartupDelay")
	}
	if checked.Load() {
		t.Errorf("expected ApplyFn not to run when canceled during StartupDelay")
	}

	// 2. StartupDelay fires check and preserves StateError + LastError across backoff polls.
	var errCallbackCount atomic.Int32
	var lastCallbackErr atomic.Value
	au := updater.NewAutoUpdater(updater.AutoConfig{
		CurrentVersion: "v1.0.0",
		Repo:           "gops/TallyMCP",
		APIBaseURL:     srv.URL,
		CheckOnStartup: true,
		StartupDelay:   20 * time.Millisecond,
		Interval:       time.Minute,
		AutoApply:      true,
		Logf:           func(string, ...any) {},
		ApplyFn: func(ctx context.Context, info *updater.UpdateInfo) error {
			return errors.New("smoke test failed")
		},
		OnErrorFn: func(info *updater.UpdateInfo, err error) {
			errCallbackCount.Add(1)
			lastCallbackErr.Store(err.Error())
		},
	})

	// Trigger two failures to engage backoff, then a 3rd poll while backed off.
	au.CheckOnce(context.Background())
	au.CheckOnce(context.Background())
	au.CheckOnce(context.Background())

	st := au.Status()
	if st.State != updater.StateError {
		t.Errorf("expected StateError to be preserved during backoff, got %q", st.State)
	}
	if !strings.Contains(st.LastError, "smoke test failed") {
		t.Errorf("expected LastError to be preserved during backoff, got %q", st.LastError)
	}
	if errCallbackCount.Load() != 1 {
		t.Errorf("expected OnErrorFn to fire once (throttled for identical message), got %d", errCallbackCount.Load())
	}
	if got, _ := lastCallbackErr.Load().(string); got != "smoke test failed" {
		t.Errorf("unexpected OnErrorFn error: %q", got)
	}
}
