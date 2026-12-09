package relay

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
)

// BrowserInfo describes a web browser detected on the host machine.
type BrowserInfo struct {
	ID   string
	Name string
	Path string
}

type knownBrowserDef struct {
	ID       string
	Name     string
	ExeNames []string
}

var knownBrowsers = []knownBrowserDef{
	{ID: "chrome", Name: "Google Chrome", ExeNames: []string{"chrome.exe"}},
	{ID: "edge", Name: "Microsoft Edge", ExeNames: []string{"msedge.exe"}},
	{ID: "firefox", Name: "Mozilla Firefox", ExeNames: []string{"firefox.exe"}},
	{ID: "brave", Name: "Brave", ExeNames: []string{"brave.exe"}},
	{ID: "opera", Name: "Opera", ExeNames: []string{"opera.exe"}},
	{ID: "vivaldi", Name: "Vivaldi", ExeNames: []string{"vivaldi.exe"}},
	{ID: "arc", Name: "Arc", ExeNames: []string{"arc.exe"}},
	{ID: "zen", Name: "Zen Browser", ExeNames: []string{"zen.exe"}},
}

// MatchKnownBrowserExe identifies a known browser from an executable path or filename.
func MatchKnownBrowserExe(exePath string) (BrowserInfo, bool) {
	cleanPath := strings.TrimSpace(exePath)
	if cleanPath == "" {
		return BrowserInfo{}, false
	}
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(cleanPath, `\`, "/")))
	for _, def := range knownBrowsers {
		for _, exe := range def.ExeNames {
			if base == exe {
				return BrowserInfo{
					ID:   def.ID,
					Name: def.Name,
					Path: cleanPath,
				}, true
			}
		}
	}
	return BrowserInfo{}, false
}

// ValidateBrowserURL ensures only http:// or https:// URLs are passed to browsers.
func ValidateBrowserURL(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "https" && scheme != "http") || u.Host == "" {
		return "", fmt.Errorf("unsupported URL scheme or missing host: %q", rawURL)
	}
	return u.String(), nil
}

// MergeBrowsers ensures a detected last-active browser is included in the installed list without duplicates.
func MergeBrowsers(lastActive *BrowserInfo, installed []BrowserInfo) []BrowserInfo {
	seenID := make(map[string]bool, len(installed)+1)
	seenPath := make(map[string]bool, len(installed)+1)
	out := make([]BrowserInfo, 0, len(installed)+1)

	add := func(b BrowserInfo) {
		normPath := strings.ToLower(strings.TrimSpace(b.Path))
		if normPath == "" {
			return
		}
		if seenPath[normPath] {
			return
		}
		if b.ID != "" && seenID[b.ID] {
			return
		}
		seenPath[normPath] = true
		if b.ID != "" {
			seenID[b.ID] = true
		}
		out = append(out, b)
	}

	for _, b := range installed {
		add(b)
	}
	if lastActive != nil {
		add(*lastActive)
	}
	return out
}
