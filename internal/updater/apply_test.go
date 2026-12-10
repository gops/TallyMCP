package updater

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func buildValidBinaryFor(goos, goarch string, marker string) []byte {
	var buf []byte
	switch goos {
	case "windows":
		buf = make([]byte, 128)
		buf[0] = 'M'
		buf[1] = 'Z'
		binary.LittleEndian.PutUint32(buf[60:64], 64)
		copy(buf[64:68], []byte{'P', 'E', 0, 0})
		var machine uint16 = 0x8664
		if goarch == "arm64" {
			machine = 0xAA64
		} else if goarch == "386" {
			machine = 0x014C
		}
		binary.LittleEndian.PutUint16(buf[68:70], machine)
	case "darwin":
		buf = make([]byte, 64)
		binary.BigEndian.PutUint32(buf[0:4], 0xCFFAEDFE)
		var cpu uint32 = 0x01000007
		if goarch == "arm64" {
			cpu = 0x0100000C
		}
		binary.LittleEndian.PutUint32(buf[4:8], cpu)
	default: // linux
		buf = make([]byte, 64)
		copy(buf[0:4], []byte{0x7F, 'E', 'L', 'F'})
		buf[4] = 2 // 64-bit
		buf[5] = 1 // little-endian
		var machine uint16 = 62
		if goarch == "arm64" {
			machine = 183
		} else if goarch == "386" {
			machine = 3
		}
		binary.LittleEndian.PutUint16(buf[18:20], machine)
	}
	return append(buf, []byte(marker)...)
}

func makeZipArchive(t *testing.T, entryName string, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(entryName)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeTarGzArchive(t *testing.T, entryName string, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	if err := tw.WriteHeader(&tar.Header{
		Name: entryName,
		Mode: 0755,
		Size: int64(len(payload)),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func withStubSmokeTest(t *testing.T, fn func(context.Context, string) error) {
	t.Helper()
	orig := smokeTestBinaryFn
	smokeTestBinaryFn = fn
	t.Cleanup(func() {
		smokeTestBinaryFn = orig
		setLastUpdatedExePath("")
	})
}

func assertNoTempOrTrashFiles(t *testing.T, exeDir, trashHome string) {
	t.Helper()
	entries, err := os.ReadDir(exeDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "update-") || strings.HasPrefix(name, "extracted-") || strings.HasSuffix(name, ".update.lock") {
			t.Errorf("leftover temporary/lock file found in %s: %s", exeDir, name)
		}
	}
	if trashHome != "" {
		trashFilesDir := filepath.Join(trashHome, "Trash", "files")
		if trashed, err := os.ReadDir(trashFilesDir); err == nil && len(trashed) > 0 {
			t.Errorf("downloaded temp files should be permanently deleted, not moved to Trash; found %d entries in %s", len(trashed), trashFilesDir)
		}
	}
}

func TestApplyUpdateAt_ZipDeletesDownloadedArchiveAndSwaps(t *testing.T) {
	tmpDir := t.TempDir()
	trashHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", trashHome)

	exeName := "tally-mcp"
	if runtime.GOOS == "windows" {
		exeName = "tally-mcp.exe"
	}
	exePath := filepath.Join(tmpDir, exeName)
	oldBytes := buildValidBinaryFor(runtime.GOOS, runtime.GOARCH, "OLD-VERSION-1.0.0")
	newBytes := buildValidBinaryFor(runtime.GOOS, runtime.GOARCH, "NEW-VERSION-1.1.0")
	if err := os.WriteFile(exePath, oldBytes, 0755); err != nil {
		t.Fatal(err)
	}

	zipBytes := makeZipArchive(t, exeName, newBytes)
	sum := sha256.Sum256(zipBytes)
	assetName := "tally-mcp-" + runtime.GOOS + "-" + runtime.GOARCH + ".zip"
	checksumsTxt := fmt.Sprintf("%s *%s\n", hex.EncodeToString(sum[:]), assetName)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/asset":
			_, _ = w.Write(zipBytes)
		case "/checksums.txt":
			_, _ = w.Write([]byte(checksumsTxt))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var smokeCalled atomic.Bool
	withStubSmokeTest(t, func(ctx context.Context, binPath string) error {
		smokeCalled.Store(true)
		return nil
	})

	info := &UpdateInfo{
		HasUpdate:     true,
		LatestVersion: "v1.1.0",
		AssetURL:      srv.URL + "/asset",
		AssetName:     assetName,
		AssetSize:     int64(len(zipBytes)),
		ChecksumsURL:  srv.URL + "/checksums.txt",
	}

	if err := ApplyUpdateAt(context.Background(), exePath, info, nil); err != nil {
		t.Fatalf("ApplyUpdateAt failed: %v", err)
	}

	if !smokeCalled.Load() {
		t.Errorf("expected smoke test to run before swapping binary")
	}
	gotNew, err := os.ReadFile(exePath)
	if err != nil || !bytes.Equal(gotNew, newBytes) {
		t.Fatalf("expected updated binary at %s", exePath)
	}
	gotOld, err := os.ReadFile(exePath + ".old")
	if err != nil || !bytes.Equal(gotOld, oldBytes) {
		t.Fatalf("expected backup old binary at %s.old", exePath)
	}
	assertNoTempOrTrashFiles(t, tmpDir, trashHome)
}

func TestApplyUpdateAt_TarGzDeletesDownloadedArchiveAndSwaps(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tar.gz archive test targets Unix binaries")
	}
	tmpDir := t.TempDir()
	trashHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", trashHome)

	exePath := filepath.Join(tmpDir, "tally-mcp")
	oldBytes := buildValidBinaryFor(runtime.GOOS, runtime.GOARCH, "OLD-1.0.0")
	newBytes := buildValidBinaryFor(runtime.GOOS, runtime.GOARCH, "NEW-1.2.0")
	if err := os.WriteFile(exePath, oldBytes, 0755); err != nil {
		t.Fatal(err)
	}

	tgzBytes := makeTarGzArchive(t, "tally-mcp", newBytes)
	sum := sha256.Sum256(tgzBytes)
	assetName := "tally-mcp-" + runtime.GOOS + "-" + runtime.GOARCH + ".tar.gz"
	checksumsTxt := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), assetName)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/asset":
			_, _ = w.Write(tgzBytes)
		case "/checksums.txt":
			_, _ = w.Write([]byte(checksumsTxt))
		}
	}))
	defer srv.Close()

	withStubSmokeTest(t, func(ctx context.Context, binPath string) error { return nil })

	info := &UpdateInfo{
		HasUpdate:     true,
		LatestVersion: "v1.2.0",
		AssetURL:      srv.URL + "/asset",
		AssetName:     assetName,
		AssetSize:     int64(len(tgzBytes)),
		ChecksumsURL:  srv.URL + "/checksums.txt",
	}

	if err := ApplyUpdateAt(context.Background(), exePath, info, nil); err != nil {
		t.Fatalf("ApplyUpdateAt tar.gz failed: %v", err)
	}
	gotNew, _ := os.ReadFile(exePath)
	if !bytes.Equal(gotNew, newBytes) {
		t.Fatalf("expected updated binary from tar.gz")
	}
	assertNoTempOrTrashFiles(t, tmpDir, trashHome)
}

func TestApplyUpdateAt_FailuresKeepOriginalAndDeleteTempFiles(t *testing.T) {
	tmpDir := t.TempDir()
	trashHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", trashHome)

	exeName := "tally-mcp"
	if runtime.GOOS == "windows" {
		exeName = "tally-mcp.exe"
	}
	exePath := filepath.Join(tmpDir, exeName)
	oldBytes := buildValidBinaryFor(runtime.GOOS, runtime.GOARCH, "ORIG")
	if err := os.WriteFile(exePath, oldBytes, 0755); err != nil {
		t.Fatal(err)
	}

	goodNew := buildValidBinaryFor(runtime.GOOS, runtime.GOARCH, "NEW")
	wrongArch := "arm64"
	if runtime.GOARCH == "arm64" {
		wrongArch = "amd64"
	}
	badArchNew := buildValidBinaryFor(runtime.GOOS, wrongArch, "WRONG-ARCH")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/good":
			_, _ = w.Write(goodNew)
		case "/wrong-arch":
			_, _ = w.Write(badArchNew)
		case "/bad-checksums":
			_, _ = w.Write([]byte("0000000000000000000000000000000000000000000000000000000000000000  " + exeName + "\n"))
		}
	}))
	defer srv.Close()

	// Case 1: Checksum mismatch
	withStubSmokeTest(t, func(ctx context.Context, binPath string) error { return nil })
	err := ApplyUpdateAt(context.Background(), exePath, &UpdateInfo{
		AssetURL:     srv.URL + "/good",
		AssetName:    exeName,
		ChecksumsURL: srv.URL + "/bad-checksums",
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("expected checksum error, got %v", err)
	}
	assertNoTempOrTrashFiles(t, tmpDir, trashHome)

	// Case 2: Wrong CPU architecture
	err = ApplyUpdateAt(context.Background(), exePath, &UpdateInfo{
		AssetURL:  srv.URL + "/wrong-arch",
		AssetName: exeName,
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "architecture mismatch") {
		t.Fatalf("expected architecture mismatch error, got %v", err)
	}
	assertNoTempOrTrashFiles(t, tmpDir, trashHome)

	// Case 3: Asset size mismatch (truncated download)
	err = ApplyUpdateAt(context.Background(), exePath, &UpdateInfo{
		AssetURL:  srv.URL + "/good",
		AssetName: exeName,
		AssetSize: int64(len(goodNew)) + 100,
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "size mismatch") {
		t.Fatalf("expected size mismatch error, got %v", err)
	}
	assertNoTempOrTrashFiles(t, tmpDir, trashHome)

	// Case 4: Smoke test failure prevents swap
	withStubSmokeTest(t, func(ctx context.Context, binPath string) error {
		return errors.New("binary crashed on --version")
	})
	err = ApplyUpdateAt(context.Background(), exePath, &UpdateInfo{
		AssetURL:  srv.URL + "/good",
		AssetName: exeName,
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "smoke test failed") {
		t.Fatalf("expected smoke test error, got %v", err)
	}
	assertNoTempOrTrashFiles(t, tmpDir, trashHome)

	// Case 5: Non-HTTPS remote URL rejected
	err = ApplyUpdateAt(context.Background(), exePath, &UpdateInfo{
		AssetURL:  "http://example.com/tally-mcp.exe",
		AssetName: exeName,
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "non-HTTPS") {
		t.Fatalf("expected non-HTTPS rejection error, got %v", err)
	}

	// Original binary must remain completely untouched after all failed attempts
	gotOrig, _ := os.ReadFile(exePath)
	if !bytes.Equal(gotOrig, oldBytes) {
		t.Fatalf("expected original binary to remain intact after failed update attempts")
	}
}

func TestApplyUpdateAt_RetriesTransientDownloadError(t *testing.T) {
	tmpDir := t.TempDir()
	exeName := "tally-mcp"
	if runtime.GOOS == "windows" {
		exeName = "tally-mcp.exe"
	}
	exePath := filepath.Join(tmpDir, exeName)
	_ = os.WriteFile(exePath, buildValidBinaryFor(runtime.GOOS, runtime.GOARCH, "OLD"), 0755)
	newBytes := buildValidBinaryFor(runtime.GOOS, runtime.GOARCH, "NEW-AFTER-RETRY")

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(newBytes)
	}))
	defer srv.Close()

	withStubSmokeTest(t, func(ctx context.Context, binPath string) error { return nil })

	if err := ApplyUpdateAt(context.Background(), exePath, &UpdateInfo{
		AssetURL:  srv.URL,
		AssetName: exeName,
	}, nil); err != nil {
		t.Fatalf("expected download retry to succeed, got: %v", err)
	}
	if attempts.Load() != 2 {
		t.Errorf("expected 2 download attempts, got %d", attempts.Load())
	}
	got, _ := os.ReadFile(exePath)
	if !bytes.Equal(got, newBytes) {
		t.Errorf("expected new binary after retry")
	}
}

func TestValidateBinaryForPlatform_AllOSAndArch(t *testing.T) {
	tmpDir := t.TempDir()
	cases := []struct {
		goos, goarch string
	}{
		{"windows", "amd64"},
		{"windows", "arm64"},
		{"linux", "amd64"},
		{"linux", "arm64"},
		{"darwin", "amd64"},
		{"darwin", "arm64"},
	}

	for _, tc := range cases {
		p := filepath.Join(tmpDir, tc.goos+"-"+tc.goarch)
		if err := os.WriteFile(p, buildValidBinaryFor(tc.goos, tc.goarch, "payload"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := ValidateBinaryForPlatform(p, tc.goos, tc.goarch); err != nil {
			t.Errorf("expected valid binary for %s/%s, got %v", tc.goos, tc.goarch, err)
		}
		otherArch := "arm64"
		if tc.goarch == "arm64" {
			otherArch = "amd64"
		}
		if err := ValidateBinaryForPlatform(p, tc.goos, otherArch); err == nil {
			t.Errorf("expected architecture mismatch for %s/%s tested as %s", tc.goos, tc.goarch, otherArch)
		}
	}
}

func TestIsNewerVersion_PrereleasePrecedence(t *testing.T) {
	tests := []struct {
		curr, rem string
		want      bool
	}{
		{"v1.0.0-beta", "v1.0.0", true},
		{"v1.0.0", "v1.0.0-beta", false},
		{"v1.0.0-alpha.1", "v1.0.0-alpha.2", true},
		{"v1.0.0-alpha.2", "v1.0.0-beta.1", true},
		{"v1.0.0-rc.1", "v1.0.0", true},
		{"v1.0.0+build1", "v1.0.0+build2", false},
		{"V1.0.0", "v1.0.1", true},
	}
	for _, tc := range tests {
		if got := IsNewerVersion(tc.curr, tc.rem); got != tc.want {
			t.Errorf("IsNewerVersion(%q, %q) = %v, want %v", tc.curr, tc.rem, got, tc.want)
		}
	}
}

func TestAutoUpdater_RateLimitHonored(t *testing.T) {
	var hits atomic.Int32
	resetUnix := time.Now().Add(2 * time.Minute).Unix()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(resetUnix, 10))
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	au := NewAutoUpdater(AutoConfig{
		CurrentVersion: "v1.0.0",
		Repo:           "gops/TallyMCP",
		APIBaseURL:     srv.URL,
		Interval:       time.Minute,
		AutoApply:      true,
		Logf:           func(string, ...any) {},
	})

	au.CheckOnce(context.Background())
	au.CheckOnce(context.Background()) // must be skipped while rate-limited

	if hits.Load() != 1 {
		t.Fatalf("expected 1 GitHub API call while rate-limited, got %d", hits.Load())
	}
	st := au.Status()
	if st.State != StateError || st.NextCheckAt.IsZero() {
		t.Errorf("expected StateError with NextCheckAt set, got %+v", st)
	}
}

func TestAutoUpdater_FailureBackoffResetsOnNewTag(t *testing.T) {
	var tagVal atomic.Value
	tagVal.Store("v1.1.0")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tag := tagVal.Load().(string)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(GitHubRelease{
			TagName: tag,
			Assets: []GitHubAsset{
				{Name: "tally-mcp-" + runtime.GOOS + "-" + runtime.GOARCH + ".zip", BrowserDownloadURL: "https://example.com/" + tag + ".zip"},
			},
		})
	}))
	defer srv.Close()

	var applyCalls atomic.Int32
	au := NewAutoUpdater(AutoConfig{
		CurrentVersion: "v1.0.0",
		Repo:           "gops/TallyMCP",
		APIBaseURL:     srv.URL,
		Interval:       5 * time.Minute,
		AutoApply:      true,
		Logf:           func(string, ...any) {},
		ApplyFn: func(ctx context.Context, info *UpdateInfo) error {
			applyCalls.Add(1)
			if info.LatestVersion == "v1.1.0" {
				return errors.New("broken release v1.1.0")
			}
			return nil
		},
		OnRestartFn: func(info *UpdateInfo) error { return nil },
	})

	// 1st failure: no backoff yet
	au.CheckOnce(context.Background())
	// 2nd failure: engages exponential backoff (2 * 5m = 10m)
	au.CheckOnce(context.Background())
	// 3rd poll for same tag v1.1.0: skipped due to backoff
	au.CheckOnce(context.Background())

	if applyCalls.Load() != 2 {
		t.Fatalf("expected 2 apply attempts before backoff kicked in, got %d", applyCalls.Load())
	}

	// Publish hotfix tag v1.1.1 -> backoff must reset immediately!
	tagVal.Store("v1.1.1")
	if !au.CheckOnce(context.Background()) {
		t.Fatalf("expected hotfix v1.1.1 to bypass old tag backoff and trigger restart")
	}
	if applyCalls.Load() != 3 {
		t.Fatalf("expected 3rd apply call for v1.1.1, got %d", applyCalls.Load())
	}
}

func TestJoinWindowsArgsAndBuildRestartEnv(t *testing.T) {
	args := []string{"--config", `C:\Program Files\Tally MCP\config.yaml`, "--note", `hello "world"`, `C:\dir\`}
	joined := joinWindowsArgs(args)
	want := `--config "C:\Program Files\Tally MCP\config.yaml" --note "hello \"world\"" C:\dir\`
	if joined != want {
		t.Errorf("joinWindowsArgs = %q, want %q", joined, want)
	}

	env := buildRestartEnv([]string{
		"PATH=/usr/bin",
		"TALLY_MCP_RESTART_EXE=old.exe",
		"TALLY_MCP_RESTART_DIR=/tmp",
		"TALLY_MCP_RESTARTED=0",
	})
	var foundRestarted bool
	for _, kv := range env {
		if strings.HasPrefix(kv, "TALLY_MCP_RESTART_") {
			t.Errorf("internal restart env var leaked: %s", kv)
		}
		if kv == RestartedEnvVar+"=1" {
			foundRestarted = true
		}
	}
	if !foundRestarted {
		t.Errorf("expected %s=1 in restart env: %v", RestartedEnvVar, env)
	}
}

func TestCleanupOldBinary_FallbackDirectRemoveWhenTrashFails(t *testing.T) {
	tmpDir := t.TempDir()
	exePath := filepath.Join(tmpDir, "tally-mcp")
	_ = os.WriteFile(exePath, buildValidBinaryFor(runtime.GOOS, runtime.GOARCH, "CUR"), 0755)
	oldPath := exePath + ".old"
	_ = os.WriteFile(oldPath, buildValidBinaryFor(runtime.GOOS, runtime.GOARCH, "OLD"), 0755)
	staleTmp := filepath.Join(tmpDir, "update-99999.tmp")
	_ = os.WriteFile(staleTmp, []byte("partial"), 0644)

	err := cleanupOldBinaryInDir(exePath,
		func(string) error { return errors.New("recycle bin unavailable") },
		removeFileWithRetry,
	)
	if err != nil {
		t.Fatalf("expected fallback removal to succeed, got %v", err)
	}
	if _, statErr := os.Lstat(oldPath); !os.IsNotExist(statErr) {
		t.Errorf("expected %s to be removed via fallback", oldPath)
	}
	if _, statErr := os.Lstat(staleTmp); !os.IsNotExist(statErr) {
		t.Errorf("expected %s to be removed via fallback", staleTmp)
	}
}

func TestStagedBinaryTempPatternAndStaleCleanupRegex(t *testing.T) {
	if got := stagedBinaryTempPattern("extracted", "windows"); got != "extracted-*.exe" {
		t.Errorf("expected extracted-*.exe on windows, got %q", got)
	}
	if got := stagedBinaryTempPattern("update", "windows"); got != "update-*.exe" {
		t.Errorf("expected update-*.exe on windows, got %q", got)
	}
	if got := stagedBinaryTempPattern("extracted", "linux"); got != "extracted-*.tmp" {
		t.Errorf("expected extracted-*.tmp on linux, got %q", got)
	}

	for _, match := range []string{"update-12345.tmp", "update-12345.exe", "extracted-98765.tmp", "extracted-98765.exe"} {
		if !staleUpdateTempRegex.MatchString(match) {
			t.Errorf("expected staleUpdateTempRegex to match %q", match)
		}
	}
	for _, skip := range []string{"tally-mcp.exe", "update-notes.exe", "extracted-dir"} {
		if staleUpdateTempRegex.MatchString(skip) {
			t.Errorf("expected staleUpdateTempRegex NOT to match %q", skip)
		}
	}
}

func TestCanBypassSmokeTestFailure(t *testing.T) {
	timeoutErr := fmt.Errorf("smoke test timed out after 15s: %w", context.DeadlineExceeded)
	avLockErr := errors.New("fork/exec extracted-1.exe: The process cannot access the file because it is being used by another process.")
	crashErr := errors.New("exit status 2 (output: panic)")

	cases := []struct {
		name             string
		goos             string
		checksumVerified bool
		parentCtxErr     error
		smokeErr         error
		want             bool
	}{
		{"windows_checksum_timeout", "windows", true, nil, timeoutErr, true},
		{"windows_checksum_av_lock", "windows", true, nil, avLockErr, true},
		{"windows_no_checksum_timeout", "windows", false, nil, timeoutErr, false},
		{"windows_checksum_crash", "windows", true, nil, crashErr, false},
		{"windows_parent_canceled", "windows", true, context.Canceled, timeoutErr, false},
		{"linux_checksum_timeout", "linux", true, nil, timeoutErr, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := canBypassSmokeTestFailure(tc.goos, tc.checksumVerified, tc.parentCtxErr, tc.smokeErr); got != tc.want {
				t.Errorf("canBypassSmokeTestFailure(%q, %v, %v, %v) = %v, want %v",
					tc.goos, tc.checksumVerified, tc.parentCtxErr, tc.smokeErr, got, tc.want)
			}
		})
	}
}
