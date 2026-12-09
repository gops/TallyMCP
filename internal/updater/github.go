package updater

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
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

const defaultGitHubAPIBaseURL = "https://api.github.com"

var (
	githubAPIClient = &http.Client{Timeout: 15 * time.Second}
)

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
	if resp.StatusCode != http.StatusOK {
		return nil, "", false, fmt.Errorf("github API returned HTTP status %d", resp.StatusCode)
	}

	var release GitHubRelease
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		return nil, "", false, fmt.Errorf("decoding release JSON: %w", err)
	}

	return &release, resp.Header.Get("ETag"), false, nil
}

// SelectMatchingAsset selects the release asset best matching the current operating system and CPU architecture.
func SelectMatchingAsset(assets []GitHubAsset) (*GitHubAsset, error) {
	return SelectMatchingAssetForPlatform(assets, runtime.GOOS, runtime.GOARCH)
}

// SelectMatchingAssetForPlatform selects the release asset best matching the given OS and architecture.
func SelectMatchingAssetForPlatform(assets []GitHubAsset, goos, goarch string) (*GitHubAsset, error) {
	goos = strings.ToLower(strings.TrimSpace(goos))
	goarch = strings.ToLower(strings.TrimSpace(goarch))

	if goos != "windows" {
		for _, asset := range assets {
			name := strings.ToLower(asset.Name)
			if strings.EqualFold(name, "checksums.txt") || strings.Contains(name, "windows") || strings.HasSuffix(name, ".exe") {
				continue
			}
			if strings.Contains(name, goos) && strings.Contains(name, goarch) {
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
		if strings.Contains(name, "windows") && strings.Contains(name, goarch) && strings.HasSuffix(name, ".zip") {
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
		if strings.Contains(name, "windows") && strings.Contains(name, goarch) {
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

// IsNewerVersion returns true if remoteVersion is strictly newer than currentVersion.
func IsNewerVersion(currentVersion, remoteVersion string) bool {
	curr := parseSemVer(currentVersion)
	rem := parseSemVer(remoteVersion)

	for i := 0; i < 3; i++ {
		if rem[i] > curr[i] {
			return true
		}
		if rem[i] < curr[i] {
			return false
		}
	}
	return false
}

// parseSemVer parses "v1.2.3" or "1.2.3" into [1, 2, 3].
func parseSemVer(v string) [3]int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	parts := strings.Split(v, ".")
	var res [3]int
	for i := 0; i < len(parts) && i < 3; i++ {
		// Clean off pre-release tags like 1.2.3-beta
		numStr := strings.Split(parts[i], "-")[0]
		n, _ := strconv.Atoi(numStr)
		res[i] = n
	}
	return res
}
