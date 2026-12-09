package updater

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// GitHubRelease represents release metadata from GitHub API.
type GitHubRelease struct {
	TagName     string        `json:"tag_name"`
	Name        string        `json:"name"`
	Body        string        `json:"body"`
	Draft       bool          `json:"draft"`
	Prerelease  bool          `json:"prerelease"`
	PublishedAt time.Time     `json:"published_at"`
	Assets      []GitHubAsset `json:"assets"`
}

// GitHubAsset represents a downloadable file attached to a release.
type GitHubAsset struct {
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	BrowserDownloadURL string `json:"browser_download_url"`
	ContentType        string `json:"content_type"`
}

// UpdateInfo contains update check results.
type UpdateInfo struct {
	HasUpdate      bool      `json:"has_update"`
	CurrentVersion string    `json:"current_version"`
	LatestVersion  string    `json:"latest_version"`
	ReleaseName    string    `json:"release_name"`
	ReleaseNotes   string    `json:"release_notes"`
	PublishedAt    time.Time `json:"published_at"`
	AssetURL       string    `json:"asset_url"`
	AssetName      string    `json:"asset_name"`
	AssetSize      int64     `json:"asset_size"`
	ChecksumsURL   string    `json:"checksums_url,omitempty"`
}

// RateLimitError indicates the GitHub API rate limit was exceeded.
type RateLimitError struct {
	StatusCode int
	ResetAt    time.Time
}

func (e *RateLimitError) Error() string {
	if !e.ResetAt.IsZero() {
		wait := time.Until(e.ResetAt).Round(time.Second)
		if wait < 0 {
			wait = 0
		}
		return fmt.Sprintf("github API rate limit exceeded (HTTP %d, resets in %s)", e.StatusCode, wait)
	}
	return fmt.Sprintf("github API rate limit exceeded (HTTP %d)", e.StatusCode)
}

const defaultGitHubAPIBaseURL = "https://api.github.com"

var (
	githubAPIClient = &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			// Never leak Authorization header across hosts (e.g. to CDN/S3)
			if len(via) > 0 && req.URL.Host != via[0].URL.Host {
				req.Header.Del("Authorization")
			}
			return nil
		},
	}
)

func githubAuthToken() string {
	if tok := strings.TrimSpace(os.Getenv("TALLY_GITHUB_TOKEN")); tok != "" {
		return tok
	}
	return strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
}

// FetchLatestRelease queries GitHub Releases API for the latest version.
func FetchLatestRelease(ctx context.Context, repo string) (*GitHubRelease, error) {
	rel, _, _, err := fetchLatestReleaseWithETag(ctx, defaultGitHubAPIBaseURL, repo, "")
	return rel, err
}

// FetchLatestReleaseWithETag queries GitHub Releases API using an optional ETag
// for conditional requests (304 Not Modified responses do not count against rate limits).
func FetchLatestReleaseWithETag(ctx context.Context, repo, etag string) (release *GitHubRelease, newETag string, notModified bool, err error) {
	return fetchLatestReleaseWithETag(ctx, defaultGitHubAPIBaseURL, repo, etag)
}

func fetchLatestReleaseWithETag(ctx context.Context, apiBaseURL, repo, etag string) (*GitHubRelease, string, bool, error) {
	repo = strings.TrimSpace(repo)
	if repo == "" || repo == "owner/tally-mcp" {
		return nil, "", false, fmt.Errorf("github repository is not configured (current: %q). Please set updater.github_repo in config.yaml", repo)
	}

	base := strings.TrimRight(strings.TrimSpace(apiBaseURL), "/")
	if base == "" {
		base = defaultGitHubAPIBaseURL
	}
	url := fmt.Sprintf("%s/repos/%s/releases/latest", base, repo)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", false, fmt.Errorf("creating http request: %w", err)
	}

	req.Header.Set("User-Agent", "Tally-MCP-Updater")
	req.Header.Set("Accept", "application/vnd.github.v3+json")
	if tok := githubAuthToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}

	resp, err := githubAPIClient.Do(req)
	if err != nil {
		return nil, "", false, fmt.Errorf("fetching latest release from GitHub: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		return nil, etag, true, nil
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, "", false, fmt.Errorf("no releases found for repository %s", repo)
	}
	if resp.StatusCode == http.StatusTooManyRequests ||
		(resp.StatusCode == http.StatusForbidden && (resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != "")) {
		return nil, "", false, &RateLimitError{
			StatusCode: resp.StatusCode,
			ResetAt:    parseRateLimitReset(resp.Header),
		}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", false, fmt.Errorf("github API returned HTTP status %d", resp.StatusCode)
	}

	var release GitHubRelease
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		return nil, "", false, fmt.Errorf("decoding release JSON: %w", err)
	}

	return &release, resp.Header.Get("ETag"), false, nil
}

func parseRateLimitReset(h http.Header) time.Time {
	if ra := strings.TrimSpace(h.Get("Retry-After")); ra != "" {
		if secs, err := strconv.Atoi(ra); err == nil && secs > 0 {
			return time.Now().Add(time.Duration(secs) * time.Second)
		}
		if t, err := http.ParseTime(ra); err == nil {
			return t
		}
	}
	if resetStr := strings.TrimSpace(h.Get("X-RateLimit-Reset")); resetStr != "" {
		if unixSecs, err := strconv.ParseInt(resetStr, 10, 64); err == nil && unixSecs > 0 {
			return time.Unix(unixSecs, 0)
		}
	}
	return time.Now().Add(5 * time.Minute)
}

// SelectMatchingAsset selects the release asset best matching the current operating system and CPU architecture.
func SelectMatchingAsset(assets []GitHubAsset) (*GitHubAsset, error) {
	return SelectMatchingAssetForPlatform(assets, runtime.GOOS, runtime.GOARCH)
}

func matchesArch(name, goarch string) bool {
	if strings.Contains(name, goarch) {
		return true
	}
	switch goarch {
	case "amd64":
		return strings.Contains(name, "x86_64") || strings.Contains(name, "x64")
	case "arm64":
		return strings.Contains(name, "aarch64")
	}
	return false
}

// SelectMatchingAssetForPlatform selects the release asset best matching the given OS and architecture.
func SelectMatchingAssetForPlatform(assets []GitHubAsset, goos, goarch string) (*GitHubAsset, error) {
	goos = strings.ToLower(strings.TrimSpace(goos))
	goarch = strings.ToLower(strings.TrimSpace(goarch))

	if goos != "windows" {
		// Prefer compressed archives (.tar.gz / .tgz / .zip) matching OS + Arch
		for _, asset := range assets {
			name := strings.ToLower(asset.Name)
			if strings.EqualFold(name, "checksums.txt") || strings.Contains(name, "windows") || strings.HasSuffix(name, ".exe") {
				continue
			}
			if strings.Contains(name, goos) && matchesArch(name, goarch) &&
				(strings.HasSuffix(name, ".tar.gz") || strings.HasSuffix(name, ".tgz") || strings.HasSuffix(name, ".zip")) {
				a := asset
				return &a, nil
			}
		}
		for _, asset := range assets {
			name := strings.ToLower(asset.Name)
			if strings.EqualFold(name, "checksums.txt") || strings.Contains(name, "windows") || strings.HasSuffix(name, ".exe") {
				continue
			}
			if strings.Contains(name, goos) && matchesArch(name, goarch) {
				a := asset
				return &a, nil
			}
		}
		for _, asset := range assets {
			name := strings.ToLower(asset.Name)
			if strings.EqualFold(name, "checksums.txt") || strings.Contains(name, "windows") || strings.HasSuffix(name, ".exe") {
				continue
			}
			if strings.Contains(name, goos) {
				a := asset
				return &a, nil
			}
		}
		return nil, fmt.Errorf("no compatible asset found in release for OS=%s Arch=%s (checked %d assets)", goos, goarch, len(assets))
	}

	// Primary search: prefer compressed Windows .zip asset matching CPU architecture (~60% smaller download).
	for _, asset := range assets {
		name := strings.ToLower(asset.Name)
		if strings.EqualFold(name, "checksums.txt") {
			continue
		}
		if strings.Contains(name, "windows") && matchesArch(name, goarch) && strings.HasSuffix(name, ".zip") {
			a := asset
			return &a, nil
		}
	}

	// Primary fallback: any Windows asset matching CPU architecture (e.g. raw .exe)
	for _, asset := range assets {
		name := strings.ToLower(asset.Name)
		if strings.EqualFold(name, "checksums.txt") {
			continue
		}
		if strings.Contains(name, "windows") && matchesArch(name, goarch) {
			a := asset
			return &a, nil
		}
	}

	// Secondary search: any windows asset or .exe
	for _, asset := range assets {
		name := strings.ToLower(asset.Name)
		if strings.EqualFold(name, "checksums.txt") {
			continue
		}
		if strings.Contains(name, "windows") || strings.HasSuffix(name, ".exe") {
			a := asset
			return &a, nil
		}
	}

	return nil, fmt.Errorf("no compatible asset found in release for OS=%s Arch=%s (checked %d assets)", goos, goarch, len(assets))
}

// IsNewerVersion returns true if remoteVersion is strictly newer than currentVersion
// according to Semantic Versioning (including pre-release precedence).
func IsNewerVersion(currentVersion, remoteVersion string) bool {
	currNums, currPre := parseSemVer(currentVersion)
	remNums, remPre := parseSemVer(remoteVersion)

	for i := 0; i < 3; i++ {
		if remNums[i] > currNums[i] {
			return true
		}
		if remNums[i] < currNums[i] {
			return false
		}
	}

	// Same major.minor.patch: a stable release (no prerelease) is newer than a prerelease.
	if currPre != "" && remPre == "" {
		return true
	}
	if currPre == "" && remPre != "" {
		return false
	}
	if currPre != "" && remPre != "" {
		return comparePrerelease(currPre, remPre) < 0
	}
	return false
}

// parseSemVer parses "v1.2.3-beta.1+meta" into ([1, 2, 3], "beta.1").
func parseSemVer(v string) ([3]int, string) {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	v = strings.TrimPrefix(v, "V")

	// Strip build metadata (+...)
	if plusIdx := strings.IndexByte(v, '+'); plusIdx >= 0 {
		v = v[:plusIdx]
	}

	// Split optional prerelease tag (-...)
	var pre string
	if dashIdx := strings.IndexByte(v, '-'); dashIdx >= 0 {
		pre = v[dashIdx+1:]
		v = v[:dashIdx]
	}

	parts := strings.Split(v, ".")
	var res [3]int
	for i := 0; i < len(parts) && i < 3; i++ {
		n, _ := strconv.Atoi(parts[i])
		res[i] = n
	}
	return res, pre
}

func comparePrerelease(a, b string) int {
	aParts := strings.Split(a, ".")
	bParts := strings.Split(b, ".")
	n := len(aParts)
	if len(bParts) < n {
		n = len(bParts)
	}
	for i := 0; i < n; i++ {
		if aParts[i] == bParts[i] {
			continue
		}
		ai, aErr := strconv.Atoi(aParts[i])
		bi, bErr := strconv.Atoi(bParts[i])
		switch {
		case aErr == nil && bErr == nil:
			if ai < bi {
				return -1
			}
			return 1
		case aErr == nil && bErr != nil:
			return -1 // numeric identifiers have lower precedence than non-numeric
		case aErr != nil && bErr == nil:
			return 1
		default:
			if aParts[i] < bParts[i] {
				return -1
			}
			return 1
		}
	}
	if len(aParts) < len(bParts) {
		return -1
	}
	if len(aParts) > len(bParts) {
		return 1
	}
	return 0
}
