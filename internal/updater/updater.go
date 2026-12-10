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
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxUpdateDownloadBytes = 256 << 20 // 256 MiB safety cap for downloads & archive extraction
	staleLockAge           = 15 * time.Minute
	downloadMaxAttempts    = 3
)

// ErrUpdateInProgress is returned when another update operation is already running.
var ErrUpdateInProgress = errors.New("an update is already in progress")

var (
	lastUpdatedExeMu   sync.Mutex
	lastUpdatedExePath string
	applyInProgress    atomic.Bool

	downloadHTTPClient = &http.Client{
		Timeout: 5 * time.Minute,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       30 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			if len(via) > 0 && req.URL.Host != via[0].URL.Host {
				req.Header.Del("Authorization")
			}
			return nil
		},
	}

	checksumHTTPClient = &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			if len(via) > 0 && req.URL.Host != via[0].URL.Host {
				req.Header.Del("Authorization")
			}
			return nil
		},
	}

	// smokeTestBinaryFn verifies that the staged executable runs cleanly (--version)
	// before swapping out the active binary. Overridable in unit tests.
	smokeTestBinaryFn = smokeTestBinary

	// smokeTestTimeout allows Windows Defender real-time scan on a fresh ~15 MB binary.
	smokeTestTimeout = 15 * time.Second
)

func setLastUpdatedExePath(p string) {
	lastUpdatedExeMu.Lock()
	lastUpdatedExePath = p
	lastUpdatedExeMu.Unlock()
}

func getLastUpdatedExePath() string {
	lastUpdatedExeMu.Lock()
	defer lastUpdatedExeMu.Unlock()
	return lastUpdatedExePath
}

// CheckForUpdate checks if a newer version exists in GitHub Releases.
func CheckForUpdate(ctx context.Context, currentVersion, repo string) (*UpdateInfo, error) {
	rel, err := FetchLatestRelease(ctx, repo)
	if err != nil {
		return nil, err
	}

	asset, err := SelectMatchingAsset(rel.Assets)
	if err != nil {
		return nil, err
	}

	var checksumsURL string
	for _, a := range rel.Assets {
		if strings.EqualFold(a.Name, "checksums.txt") {
			checksumsURL = a.BrowserDownloadURL
			break
		}
	}

	hasUpdate := IsNewerVersion(currentVersion, rel.TagName)

	return &UpdateInfo{
		HasUpdate:      hasUpdate,
		CurrentVersion: currentVersion,
		LatestVersion:  rel.TagName,
		ReleaseName:    rel.Name,
		ReleaseNotes:   rel.Body,
		PublishedAt:    rel.PublishedAt,
		AssetURL:       asset.BrowserDownloadURL,
		AssetName:      asset.Name,
		AssetSize:      asset.Size,
		ChecksumsURL:   checksumsURL,
	}, nil
}

// ApplyUpdate downloads the new release asset, verifies its integrity and architecture,
// smoke-tests the staged binary, atomically swaps it into place, and deletes all
// downloaded and temporary files immediately after install.
// On Windows, this safely renames the running binary to .old and swaps in the new executable.
func ApplyUpdate(ctx context.Context, info *UpdateInfo, progressFn func(downloaded, total int64)) error {
	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolving current executable path: %w", err)
	}
	exePath, err = filepath.EvalSymlinks(exePath)
	if err != nil {
		return fmt.Errorf("evaluating symlinks for executable: %w", err)
	}
	return ApplyUpdateAt(ctx, exePath, info, progressFn)
}

// ApplyUpdateAt performs the full update lifecycle targeting exePath.
// Exported for deterministic integration testing without replacing the test runner binary.
func ApplyUpdateAt(ctx context.Context, exePath string, info *UpdateInfo, progressFn func(downloaded, total int64)) error {
	if info == nil || strings.TrimSpace(info.AssetURL) == "" {
		return fmt.Errorf("no asset URL provided for update")
	}
	if err := validateDownloadURL(info.AssetURL); err != nil {
		return fmt.Errorf("invalid asset URL: %w", err)
	}
	if info.ChecksumsURL != "" {
		if err := validateDownloadURL(info.ChecksumsURL); err != nil {
			return fmt.Errorf("invalid checksums URL: %w", err)
		}
	}

	if !applyInProgress.CompareAndSwap(false, true) {
		return ErrUpdateInProgress
	}
	defer applyInProgress.Store(false)

	exeDir := filepath.Dir(exePath)
	exeName := filepath.Base(exePath)

	// Acquire cross-process lockfile so two instances cannot collide during swap
	unlock, err := acquireUpdateLock(exePath + ".update.lock")
	if err != nil {
		return err
	}
	defer unlock()

	lowerAsset := strings.ToLower(info.AssetName)
	isArchive := strings.HasSuffix(lowerAsset, ".zip") ||
		strings.HasSuffix(lowerAsset, ".tar.gz") ||
		strings.HasSuffix(lowerAsset, ".tgz")

	// Step 1: Download new asset into a temporary file on the same drive/volume
	// (same volume is required for atomic os.Rename on Windows & Unix).
	// On Windows, direct binary downloads use a .exe suffix so Defender/OS don't reject executing .tmp.
	downloadPattern := "update-*.tmp"
	if !isArchive {
		downloadPattern = stagedBinaryTempPattern("update", runtime.GOOS)
	}
	tempFile, err := os.CreateTemp(exeDir, downloadPattern)
	if err != nil {
		return fmt.Errorf("creating temporary update file in %s: %w", exeDir, err)
	}
	tempPath := tempFile.Name()
	_ = tempFile.Close()

	// Always permanently delete the downloaded file when ApplyUpdateAt exits
	// (on both success after archive extraction and any error path).
	defer func() {
		if _, statErr := os.Lstat(tempPath); statErr == nil {
			if rmErr := removeFileWithRetry(tempPath); rmErr != nil {
				log.Printf("[WARN] Could not delete temporary update file %s: %v", tempPath, rmErr)
			}
		}
	}()

	actualHash, bytesWritten, err := downloadAssetWithRetry(ctx, info.AssetURL, tempPath, info.AssetSize, progressFn)
	if err != nil {
		return err
	}
	if info.AssetSize > 0 && bytesWritten != info.AssetSize {
		return fmt.Errorf("downloaded file size mismatch for %s: expected %d bytes, got %d", info.AssetName, info.AssetSize, bytesWritten)
	}

	// Step 1b: Verify SHA-256 checksum (reusing the streaming hash computed during download)
	checksumVerified := false
	if info.ChecksumsURL != "" {
		if err := verifyHashAgainstChecksumsURL(ctx, actualHash, info.AssetName, info.ChecksumsURL); err != nil {
			return fmt.Errorf("verifying update checksum: %w", err)
		}
		checksumVerified = true
	}

	// Step 2: Extract binary if the asset is an archive (.zip, .tar.gz, .tgz)
	finalNewBinaryPath := tempPath
	var extractedPath string
	switch {
	case strings.HasSuffix(lowerAsset, ".zip"):
		extractedPath, err = extractExecutableFromZip(tempPath, exeDir, exeName)
		if err != nil {
			return fmt.Errorf("extracting binary from zip: %w", err)
		}
	case strings.HasSuffix(lowerAsset, ".tar.gz") || strings.HasSuffix(lowerAsset, ".tgz"):
		extractedPath, err = extractExecutableFromTarGz(tempPath, exeDir, exeName)
		if err != nil {
			return fmt.Errorf("extracting binary from tar.gz: %w", err)
		}
	}

	if extractedPath != "" {
		defer func() {
			if _, statErr := os.Lstat(extractedPath); statErr == nil {
				if rmErr := removeFileWithRetry(extractedPath); rmErr != nil {
					log.Printf("[WARN] Could not delete temporary extracted binary %s: %v", extractedPath, rmErr)
				}
			}
		}()
		finalNewBinaryPath = extractedPath
	}

	// Step 2b: Validate binary format & CPU architecture before swapping
	if err := ValidateBinaryForPlatform(finalNewBinaryPath, runtime.GOOS, runtime.GOARCH); err != nil {
		return fmt.Errorf("downloaded file %s failed binary validation: %w", info.AssetName, err)
	}
	if err := os.Chmod(finalNewBinaryPath, 0755); err != nil {
		return fmt.Errorf("setting executable permissions: %w", err)
	}

	// Step 2c: Smoke-test the staged binary (--version) before touching the live executable
	if smokeTestBinaryFn != nil {
		if err := smokeTestBinaryFn(ctx, finalNewBinaryPath); err != nil {
			if canBypassSmokeTestFailure(runtime.GOOS, checksumVerified, ctx.Err(), err) {
				log.Printf("[WARN] Staged binary smoke test failed due to Windows timeout/AV lock (%v) after SHA-256 checksum and PE architecture validation passed; proceeding with update.", err)
			} else {
				return fmt.Errorf("staged binary smoke test failed: %w", err)
			}
		}
	}

	// Step 3: Safe Atomic Binary Swap with Rollback
	oldExePath := filepath.Join(exeDir, exeName+".old")
	if fi, lerr := os.Lstat(oldExePath); lerr == nil {
		if fi.IsDir() || !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 || !IsValidBinary(oldExePath) {
			return fmt.Errorf("refusing to replace unexpected entry at %s", oldExePath)
		}
		if err := MoveToTrashWithRetry(oldExePath); err != nil {
			log.Printf("[WARN] Moving previous backup binary %s to trash failed (%v); falling back to direct removal", oldExePath, err)
			if rmErr := removeFileWithRetry(oldExePath); rmErr != nil && !os.IsNotExist(rmErr) {
				return fmt.Errorf("removing existing old binary %s after trash failure (%v): %w", oldExePath, err, rmErr)
			}
		}
	}

	if err := renameWithRetry(exePath, oldExePath); err != nil {
		return fmt.Errorf("renaming running executable to %s: %w", oldExePath, err)
	}

	if err := renameWithRetry(finalNewBinaryPath, exePath); err != nil {
		// Rollback immediately if replacement failed
		if rbErr := renameWithRetry(oldExePath, exePath); rbErr != nil {
			return fmt.Errorf("installing new executable to %s failed (%w) AND rollback failed (%v)", exePath, err, rbErr)
		}
		return fmt.Errorf("installing new executable to %s (rolled back): %w", exePath, err)
	}

	// Step 4: Explicitly delete downloaded archive file right after successful install
	if tempPath != finalNewBinaryPath {
		if err := removeFileWithRetry(tempPath); err != nil && !os.IsNotExist(err) {
			log.Printf("[WARN] Could not delete downloaded update archive %s: %v", tempPath, err)
		} else {
			log.Printf("[INFO] Deleted downloaded update archive %s", filepath.Base(tempPath))
		}
	}

	setLastUpdatedExePath(exePath)
	return nil
}

func validateDownloadURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return err
	}
	if u.Scheme == "https" {
		return nil
	}
	if u.Scheme == "http" {
		host := strings.ToLower(u.Hostname())
		if host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return nil
		}
	}
	return fmt.Errorf("refusing non-HTTPS update URL %q", rawURL)
}

func acquireUpdateLock(lockPath string) (func(), error) {
	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			_, _ = fmt.Fprintf(f, "pid=%d\ntime=%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339))
			_ = f.Close()
			return func() {
				_ = os.Remove(lockPath)
			}, nil
		}
		if !os.IsExist(err) {
			return nil, fmt.Errorf("acquiring update lock %s: %w", lockPath, err)
		}
		// Check if lockfile is stale from a crashed process
		if fi, statErr := os.Stat(lockPath); statErr == nil && time.Since(fi.ModTime()) > staleLockAge {
			_ = os.Remove(lockPath)
			continue
		}
		return nil, ErrUpdateInProgress
	}
	return nil, ErrUpdateInProgress
}

func downloadAssetWithRetry(ctx context.Context, assetURL, destPath string, expectedSize int64, progressFn func(downloaded, total int64)) (string, int64, error) {
	var lastErr error
	for attempt := 1; attempt <= downloadMaxAttempts; attempt++ {
		if ctx.Err() != nil {
			return "", 0, ctx.Err()
		}

		hashHex, written, retryable, err := downloadAssetOnce(ctx, assetURL, destPath, expectedSize, progressFn)
		if err == nil {
			return hashHex, written, nil
		}
		lastErr = err
		if !retryable || attempt == downloadMaxAttempts {
			return "", 0, lastErr
		}

		backoff := time.Duration(attempt) * time.Second
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", 0, ctx.Err()
		case <-timer.C:
		}
	}
	return "", 0, lastErr
}

func downloadAssetOnce(ctx context.Context, assetURL, destPath string, expectedSize int64, progressFn func(downloaded, total int64)) (string, int64, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, assetURL, nil)
	if err != nil {
		return "", 0, false, fmt.Errorf("creating download request: %w", err)
	}
	req.Header.Set("User-Agent", "Tally-MCP-Updater")

	resp, err := downloadHTTPClient.Do(req)
	if err != nil {
		return "", 0, ctx.Err() == nil, fmt.Errorf("downloading update binary: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		retryable := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		return "", 0, retryable, fmt.Errorf("download failed with HTTP status: %d", resp.StatusCode)
	}

	if resp.ContentLength > maxUpdateDownloadBytes {
		return "", 0, false, fmt.Errorf("update asset size %d exceeds maximum allowed size %d", resp.ContentLength, maxUpdateDownloadBytes)
	}

	outFile, err := os.OpenFile(destPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return "", 0, false, fmt.Errorf("opening temp file %s: %w", destPath, err)
	}

	totalSize := resp.ContentLength
	if totalSize <= 0 && expectedSize > 0 {
		totalSize = expectedSize
	}

	hasher := sha256.New()
	var downloaded int64
	writers := []io.Writer{outFile, hasher}
	if progressFn != nil {
		writers = append(writers, &progressWriter{
			total: totalSize,
			onProgress: func(n int64) {
				downloaded += n
				progressFn(downloaded, totalSize)
			},
		})
	}

	limited := io.LimitReader(resp.Body, maxUpdateDownloadBytes+1)
	written, copyErr := io.Copy(io.MultiWriter(writers...), limited)
	if copyErr != nil {
		_ = outFile.Close()
		return "", 0, ctx.Err() == nil, fmt.Errorf("saving downloaded update: %w", copyErr)
	}
	if written > maxUpdateDownloadBytes {
		_ = outFile.Close()
		return "", 0, false, fmt.Errorf("downloaded update exceeds maximum allowed size (%d bytes)", maxUpdateDownloadBytes)
	}
	if err := outFile.Sync(); err != nil {
		_ = outFile.Close()
		return "", 0, false, fmt.Errorf("syncing downloaded update to disk: %w", err)
	}
	if err := outFile.Close(); err != nil {
		return "", 0, false, fmt.Errorf("closing downloaded update file: %w", err)
	}
	if resp.ContentLength > 0 && written != resp.ContentLength {
		return "", 0, true, fmt.Errorf("incomplete download: received %d of %d bytes", written, resp.ContentLength)
	}

	return hex.EncodeToString(hasher.Sum(nil)), written, false, nil
}

// VerifyFileChecksum downloads checksums.txt from checksumsURL and verifies the SHA-256 hash of filePath.
func VerifyFileChecksum(ctx context.Context, filePath, assetName, checksumsURL string) error {
	f, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("opening downloaded file for checksum: %w", err)
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("hashing downloaded file: %w", err)
	}
	actualHash := hex.EncodeToString(h.Sum(nil))
	return verifyHashAgainstChecksumsURL(ctx, actualHash, assetName, checksumsURL)
}

func verifyHashAgainstChecksumsURL(ctx context.Context, actualHash, assetName, checksumsURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, checksumsURL, nil)
	if err != nil {
		return fmt.Errorf("creating checksum request: %w", err)
	}
	req.Header.Set("User-Agent", "Tally-MCP-Updater")

	resp, err := checksumHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("downloading checksums: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("checksums download returned HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("reading checksums: %w", err)
	}

	expectedHash := ""
	wantBase := filepath.Base(assetName)
	for _, line := range strings.Split(string(body), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		// sha256sum in binary mode prefixes filename with '*' (e.g. "<hash> *file.zip")
		fileCol := strings.TrimPrefix(fields[1], "*")
		if filepath.Base(fileCol) == wantBase {
			expectedHash = strings.ToLower(fields[0])
			break
		}
	}
	if expectedHash == "" {
		return fmt.Errorf("no checksum entry found for %s", assetName)
	}
	if strings.ToLower(actualHash) != expectedHash {
		return fmt.Errorf("SHA-256 mismatch for %s: expected %s, got %s", assetName, expectedHash, actualHash)
	}
	return nil
}

type progressWriter struct {
	total      int64
	onProgress func(int64)
}

func (pw *progressWriter) Write(p []byte) (int, error) {
	n := len(p)
	if pw.onProgress != nil {
		pw.onProgress(int64(n))
	}
	return n, nil
}

func isMatchingArchiveExecutable(entryName, targetName string) bool {
	base := filepath.Base(entryName)
	if base == "" || base == "." || base == ".." {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(base, targetName) || strings.HasSuffix(strings.ToLower(base), ".exe")
	}
	lower := strings.ToLower(base)
	return base == targetName ||
		(strings.HasPrefix(lower, "tally-mcp") &&
			!strings.HasSuffix(lower, ".exe") &&
			!strings.HasSuffix(lower, ".yaml") &&
			!strings.HasSuffix(lower, ".yml") &&
			!strings.HasSuffix(lower, ".md") &&
			!strings.HasSuffix(lower, ".txt"))
}

// extractExecutableFromZip extracts the target executable from a zip archive.
func extractExecutableFromZip(zipPath, targetDir, targetName string) (string, error) {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return "", err
	}
	defer r.Close()

	var targetFile *zip.File
	for _, f := range r.File {
		if f.FileInfo().IsDir() || f.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if isMatchingArchiveExecutable(f.Name, targetName) {
			targetFile = f
			break
		}
	}

	if targetFile == nil {
		return "", fmt.Errorf("no matching executable found inside downloaded zip archive")
	}

	rc, err := targetFile.Open()
	if err != nil {
		return "", err
	}
	defer rc.Close()

	return writeExtractedTempFile(targetDir, rc)
}

// extractExecutableFromTarGz extracts the target executable from a .tar.gz / .tgz archive.
func extractExecutableFromTarGz(tarGzPath, targetDir, targetName string) (string, error) {
	f, err := os.Open(tarGzPath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		return "", fmt.Errorf("opening gzip stream: %w", err)
	}
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("reading tar archive: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if isMatchingArchiveExecutable(hdr.Name, targetName) {
			return writeExtractedTempFile(targetDir, tr)
		}
	}

	return "", fmt.Errorf("no matching executable found inside downloaded tar.gz archive")
}

func stagedBinaryTempPattern(prefix, goos string) string {
	if goos == "windows" {
		return prefix + "-*.exe"
	}
	return prefix + "-*.tmp"
}

func writeExtractedTempFile(targetDir string, src io.Reader) (string, error) {
	outTemp, err := os.CreateTemp(targetDir, stagedBinaryTempPattern("extracted", runtime.GOOS))
	if err != nil {
		return "", err
	}
	outPath := outTemp.Name()

	n, copyErr := io.Copy(outTemp, io.LimitReader(src, maxUpdateDownloadBytes+1))
	if copyErr != nil {
		_ = outTemp.Close()
		_ = os.Remove(outPath)
		return "", copyErr
	}
	if n > maxUpdateDownloadBytes {
		_ = outTemp.Close()
		_ = os.Remove(outPath)
		return "", fmt.Errorf("extracted binary exceeds maximum allowed size (%d bytes)", maxUpdateDownloadBytes)
	}
	if err := outTemp.Sync(); err != nil {
		_ = outTemp.Close()
		_ = os.Remove(outPath)
		return "", err
	}
	if err := outTemp.Close(); err != nil {
		_ = os.Remove(outPath)
		return "", err
	}
	return outPath, nil
}

// smokeTestBinary runs "<binPath> --version" with a timeout to prove the newly
// downloaded binary is launchable on this OS/CPU before swapping out the active binary.
// Transient AV/file-lock errors are retried briefly with backoff.
func smokeTestBinary(ctx context.Context, binPath string) error {
	backoffs := []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond}
	var lastErr error

	for attempt := 0; attempt < 3; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		testCtx, cancel := context.WithTimeout(ctx, smokeTestTimeout)
		cmd := exec.CommandContext(testCtx, binPath, "--version")
		cmd.Stdin = nil
		configureHiddenCmd(cmd)
		out, err := cmd.CombinedOutput()
		cancel()

		if err == nil {
			if strings.TrimSpace(string(out)) == "" {
				return fmt.Errorf("binary --version produced empty output")
			}
			return nil
		}

		if testCtxErr := testCtx.Err(); errors.Is(testCtxErr, context.DeadlineExceeded) && ctx.Err() == nil {
			err = fmt.Errorf("smoke test timed out after %s: %w", smokeTestTimeout, testCtxErr)
		} else if trimmed := strings.TrimSpace(string(out)); trimmed != "" {
			err = fmt.Errorf("%w (output: %s)", err, trimmed)
		}
		lastErr = err

		if attempt < len(backoffs) && isTransientFileLockError(err) && ctx.Err() == nil {
			timer := time.NewTimer(backoffs[attempt])
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			continue
		}
		return lastErr
	}
	return lastErr
}

func isTransientFileLockError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "being used by another process") ||
		strings.Contains(lower, "sharing violation") ||
		strings.Contains(lower, "access is denied") ||
		strings.Contains(lower, "text file busy")
}

func isWindowsSmokeTestAVOrTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "context deadline exceeded") ||
		strings.Contains(lower, "timed out") ||
		isTransientFileLockError(err)
}

func canBypassSmokeTestFailure(goos string, checksumVerified bool, parentCtxErr, smokeErr error) bool {
	return goos == "windows" && checksumVerified && parentCtxErr == nil && isWindowsSmokeTestAVOrTimeout(smokeErr)
}

// IsValidBinary performs a quick sanity check to ensure the file is an executable binary
// for the current operating system.
func IsValidBinary(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	header := make([]byte, 4)
	if _, err := io.ReadFull(f, header); err != nil {
		return false
	}

	// Windows PE header starts with "MZ" (0x4D, 0x5A)
	if runtime.GOOS == "windows" {
		return bytes.HasPrefix(header, []byte{0x4D, 0x5A})
	}
	// Linux ELF header starts with 0x7F, 'E', 'L', 'F'
	if runtime.GOOS == "linux" {
		return bytes.HasPrefix(header, []byte{0x7F, 'E', 'L', 'F'})
	}
	// macOS Mach-O / Universal binary headers
	if runtime.GOOS == "darwin" {
		return bytes.HasPrefix(header, []byte{0xCF, 0xFA, 0xED, 0xFE}) ||
			bytes.HasPrefix(header, []byte{0xFE, 0xED, 0xFA, 0xCF}) ||
			bytes.HasPrefix(header, []byte{0xCA, 0xFE, 0xBA, 0xBE})
	}

	return true
}

// ValidateBinaryForPlatform checks that path is a valid executable binary matching both
// the target OS and CPU architecture (preventing e.g. arm64 overwriting amd64).
func ValidateBinaryForPlatform(path, goos, goarch string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("opening binary: %w", err)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if fi.Size() < 4 {
		return fmt.Errorf("file too small (%d bytes)", fi.Size())
	}

	switch goos {
	case "windows":
		var dosHdr [64]byte
		if _, err := io.ReadFull(f, dosHdr[:]); err != nil {
			return fmt.Errorf("truncated Windows PE header: %w", err)
		}
		if dosHdr[0] != 0x4D || dosHdr[1] != 0x5A {
			return fmt.Errorf("missing Windows PE MZ magic header")
		}
		peOffset := int64(binary.LittleEndian.Uint32(dosHdr[60:64]))
		if peOffset <= 0 || peOffset+6 > fi.Size() {
			return fmt.Errorf("invalid PE header offset %d", peOffset)
		}
		var peSigAndMachine [6]byte
		if _, err := f.ReadAt(peSigAndMachine[:], peOffset); err != nil {
			return fmt.Errorf("reading PE signature: %w", err)
		}
		if !bytes.Equal(peSigAndMachine[:4], []byte{'P', 'E', 0, 0}) {
			return fmt.Errorf("missing PE\\0\\0 signature")
		}
		machine := binary.LittleEndian.Uint16(peSigAndMachine[4:6])
		if err := matchPEMachine(machine, goarch); err != nil {
			return err
		}
		return nil

	case "linux":
		var elfHdr [20]byte
		if _, err := io.ReadFull(f, elfHdr[:]); err != nil {
			return fmt.Errorf("truncated ELF header: %w", err)
		}
		if !bytes.Equal(elfHdr[:4], []byte{0x7F, 'E', 'L', 'F'}) {
			return fmt.Errorf("missing ELF magic header")
		}
		var machine uint16
		switch elfHdr[5] { // EI_DATA: 1=little endian, 2=big endian
		case 1:
			machine = binary.LittleEndian.Uint16(elfHdr[18:20])
		case 2:
			machine = binary.BigEndian.Uint16(elfHdr[18:20])
		default:
			return fmt.Errorf("unsupported ELF endianness %d", elfHdr[5])
		}
		if err := matchELFMachine(machine, goarch); err != nil {
			return err
		}
		return nil

	case "darwin":
		var hdr [8]byte
		if _, err := io.ReadFull(f, hdr[:]); err != nil {
			return fmt.Errorf("truncated Mach-O header: %w", err)
		}
		magic := binary.BigEndian.Uint32(hdr[:4])
		switch magic {
		case 0xCAFEBABE, 0xBEBAFECA: // Universal Mach-O fat binary
			return nil
		case 0xCFFAEDFE: // 64-bit little-endian Mach-O
			cpuType := binary.LittleEndian.Uint32(hdr[4:8])
			return matchMachOCPU(cpuType, goarch)
		case 0xFEEDFACF: // 64-bit big-endian Mach-O
			cpuType := binary.BigEndian.Uint32(hdr[4:8])
			return matchMachOCPU(cpuType, goarch)
		default:
			return fmt.Errorf("unrecognized Mach-O magic 0x%x", magic)
		}
	default:
		return nil
	}
}

func matchPEMachine(machine uint16, goarch string) error {
	switch goarch {
	case "amd64":
		if machine != 0x8664 {
			return fmt.Errorf("PE architecture mismatch: expected amd64 (0x8664), got 0x%04x", machine)
		}
	case "arm64":
		if machine != 0xAA64 {
			return fmt.Errorf("PE architecture mismatch: expected arm64 (0xAA64), got 0x%04x", machine)
		}
	case "386":
		if machine != 0x014C {
			return fmt.Errorf("PE architecture mismatch: expected 386 (0x014C), got 0x%04x", machine)
		}
	}
	return nil
}

func matchELFMachine(machine uint16, goarch string) error {
	switch goarch {
	case "amd64":
		if machine != 62 { // EM_X86_64
			return fmt.Errorf("ELF architecture mismatch: expected amd64 (62), got %d", machine)
		}
	case "arm64":
		if machine != 183 { // EM_AARCH64
			return fmt.Errorf("ELF architecture mismatch: expected arm64 (183), got %d", machine)
		}
	case "386":
		if machine != 3 { // EM_386
			return fmt.Errorf("ELF architecture mismatch: expected 386 (3), got %d", machine)
		}
	}
	return nil
}

func matchMachOCPU(cpuType uint32, goarch string) error {
	switch goarch {
	case "amd64":
		if cpuType != 0x01000007 { // CPU_TYPE_X86_64
			return fmt.Errorf("Mach-O architecture mismatch: expected amd64 (0x01000007), got 0x%08x", cpuType)
		}
	case "arm64":
		if cpuType != 0x0100000C { // CPU_TYPE_ARM64
			return fmt.Errorf("Mach-O architecture mismatch: expected arm64 (0x0100000C), got 0x%08x", cpuType)
		}
	}
	return nil
}

// removeFileWithRetry deletes a file with brief retries to tolerate transient
// Windows Defender / antivirus or OS handle-release delays.
func removeFileWithRetry(path string) error {
	var lastErr error
	delay := 100 * time.Millisecond
	for attempt := 0; attempt < 6; attempt++ {
		err := os.Remove(path)
		if err == nil || os.IsNotExist(err) {
			return nil
		}
		lastErr = err
		if attempt < 5 {
			time.Sleep(delay)
			if delay < time.Second {
				delay *= 2
			}
		}
	}
	return lastErr
}

// renameWithRetry renames src -> dst with brief retries for transient Windows AV locks.
func renameWithRetry(src, dst string) error {
	var lastErr error
	delay := 100 * time.Millisecond
	for attempt := 0; attempt < 5; attempt++ {
		err := os.Rename(src, dst)
		if err == nil {
			return nil
		}
		lastErr = err
		if attempt < 4 {
			time.Sleep(delay)
			if delay < time.Second {
				delay *= 2
			}
		}
	}
	return lastErr
}

// RestartedEnvVar is set by the restart helper so the newly launched process knows
// it just restarted from an update and should briefly retry binding its primary port.
const RestartedEnvVar = "TALLY_MCP_RESTARTED"

// WasJustRestarted reports whether this process was launched by the self-updater restart flow.
func WasJustRestarted() bool {
	v := strings.TrimSpace(os.Getenv(RestartedEnvVar))
	if v == "" {
		return false
	}
	if b, err := strconv.ParseBool(v); err == nil {
		return b
	}
	return v == "1"
}
