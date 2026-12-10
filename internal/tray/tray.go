package tray

import (
	"context"
	"fmt"
	"strings"
)

// UpdateStatus describes the current auto-updater state for the system tray menu and tooltip.
type UpdateStatus struct {
	State               string
	CurrentVersion      string
	LatestVersion       string
	UpdateAvailable     bool
	DownloadProgress    int
	PendingRestart      bool
	ConsecutiveFailures int
	LastError           string
}

// RelayStatus describes the current 1erp.work cloud relay state for the system tray menu.
type RelayStatus struct {
	Enabled   bool
	LoggedIn  bool
	State     string // "connected", "connecting", "disconnected", "auth_required"
	UserEmail string
	ServerURL string
	LastError string
}

// LoginMode controls how the 1erp.work OAuth authorization URL is opened or shared.
type LoginMode string

const (
	LoginModeLastBrowser     LoginMode = "last_browser"
	LoginModeDefaultBrowser  LoginMode = "default_browser"
	LoginModeSpecificBrowser LoginMode = "specific_browser"
	LoginModeCopyURL         LoginMode = "copy_url"
)

// BrowserOption represents a browser available to open the 1erp.work login URL.
type BrowserOption struct {
	ID   string
	Name string
	Path string
}

// LoginRequest describes how the user initiated 1erp.work login from the system tray.
type LoginRequest struct {
	Mode         LoginMode
	BrowserName  string
	BrowserPath  string
	OnURLReady   func(authURL string)
	OnDispatched func()
}

// FormatLoginPrimaryLabel returns the label for the primary 1erp.work login menu item.
func FormatLoginPrimaryLabel(lastActive *BrowserOption) string {
	if lastActive != nil && strings.TrimSpace(lastActive.Name) != "" {
		return fmt.Sprintf("🔐 Log in to 1erp.work (%s)...", strings.TrimSpace(lastActive.Name))
	}
	return "🔐 Log in to 1erp.work..."
}

// FormatRelayMenuStatus returns the human-readable 1erp.work status line shown in the tray menu.
func FormatRelayMenuStatus(status RelayStatus, loginInProgress bool) string {
	switch {
	case loginInProgress:
		return "☁️ 1erp.work: Waiting for browser login..."
	case !status.Enabled && status.LoggedIn:
		if status.UserEmail != "" {
			return fmt.Sprintf("☁️ 1erp.work: Logged in (%s, relay disabled)", status.UserEmail)
		}
		return "☁️ 1erp.work: Logged in (relay disabled)"
	case !status.Enabled:
		return "☁️ 1erp.work: Disabled in config"
	case status.State == "connected":
		if status.UserEmail != "" {
			return fmt.Sprintf("☁️ 1erp.work: Connected (%s)", status.UserEmail)
		}
		return "☁️ 1erp.work: Connected"
	case status.State == "connecting":
		if status.UserEmail != "" {
			return fmt.Sprintf("☁️ 1erp.work: Connecting (%s)...", status.UserEmail)
		}
		return "☁️ 1erp.work: Connecting..."
	case status.LoggedIn:
		if status.UserEmail != "" {
			return fmt.Sprintf("☁️ 1erp.work: Reconnecting (%s)...", status.UserEmail)
		}
		return "☁️ 1erp.work: Reconnecting..."
	case status.LastError != "":
		return "⚠️ 1erp.work: Re-login required"
	default:
		return "☁️ 1erp.work: Not connected"
	}
}

// FormatUpdateMenuStatus returns a concise single-line auto-update status for the tray menu.
func FormatUpdateMenuStatus(status UpdateStatus) string {
	switch status.State {
	case "error":
		errMsg := strings.TrimSpace(status.LastError)
		errMsg = strings.ReplaceAll(errMsg, "\r", " ")
		errMsg = strings.ReplaceAll(errMsg, "\n", " ")
		runes := []rune(errMsg)
		if len(runes) > 72 {
			errMsg = string(runes[:69]) + "..."
		}
		ver := strings.TrimSpace(status.LatestVersion)
		switch {
		case ver != "" && errMsg != "":
			return fmt.Sprintf("⚠️ Update (%s): %s", ver, errMsg)
		case errMsg != "":
			return fmt.Sprintf("⚠️ Update Error: %s", errMsg)
		default:
			return "⚠️ Update Error (click for details)"
		}
	case "checking":
		return "🔄 Updates: Checking..."
	case "downloading":
		if status.LatestVersion != "" && status.DownloadProgress > 0 {
			return fmt.Sprintf("⬇️ Updating to %s (%d%%)...", status.LatestVersion, status.DownloadProgress)
		}
		if status.LatestVersion != "" {
			return fmt.Sprintf("⬇️ Downloading %s...", status.LatestVersion)
		}
		return "⬇️ Downloading update..."
	case "installing":
		if status.LatestVersion != "" {
			return fmt.Sprintf("⚙️ Installing %s...", status.LatestVersion)
		}
		return "⚙️ Installing update..."
	case "restarting":
		if status.LatestVersion != "" {
			return fmt.Sprintf("🔁 Restarting into %s...", status.LatestVersion)
		}
		return "🔁 Restarting after update..."
	case "update_available":
		if status.LatestVersion != "" {
			return fmt.Sprintf("⬆️ Update Available: %s", status.LatestVersion)
		}
		return "⬆️ Update Available"
	case "up_to_date":
		return "✅ Updates: Up to date"
	default:
		if status.UpdateAvailable && status.LatestVersion != "" {
			return fmt.Sprintf("⬆️ Update Available: %s", status.LatestVersion)
		}
		return "🔄 Updates: Idle"
	}
}

// FormatTrayTooltip returns a Win32-safe tooltip string (<= 120 runes) reflecting server port and update status.
func FormatTrayTooltip(cfg Config, status *UpdateStatus) string {
	var base string
	if cfg.Port > 0 {
		base = fmt.Sprintf("Tally MCP (%s) :%d", cfg.Version, cfg.Port)
	} else {
		base = fmt.Sprintf("Tally MCP Server (%s)", cfg.Version)
	}
	if status != nil {
		switch status.State {
		case "error":
			if status.LatestVersion != "" {
				base = fmt.Sprintf("%s - Update %s failed", base, status.LatestVersion)
			} else {
				base += " - Update error"
			}
		case "downloading":
			if status.LatestVersion != "" && status.DownloadProgress > 0 {
				base = fmt.Sprintf("Tally MCP (Downloading %s: %d%%)", status.LatestVersion, status.DownloadProgress)
			} else if status.LatestVersion != "" {
				base = fmt.Sprintf("Tally MCP (Downloading %s...)", status.LatestVersion)
			}
		case "installing":
			if status.LatestVersion != "" {
				base = fmt.Sprintf("Tally MCP (Installing %s...)", status.LatestVersion)
			}
		case "restarting":
			if status.LatestVersion != "" {
				base = fmt.Sprintf("Tally MCP (Restarting into %s...)", status.LatestVersion)
			}
		case "update_available":
			if status.LatestVersion != "" {
				base = fmt.Sprintf("%s - Update %s ready", base, status.LatestVersion)
			}
		}
	}
	runes := []rune(base)
	if len(runes) > 120 {
		return string(runes[:117]) + "..."
	}
	return base
}

// Config holds configuration parameters and callbacks for the system tray application.
type Config struct {
	Version         string
	Port            int
	PortChanged     bool
	OriginalPort    int
	ListenURL       string
	TallyURL        string
	ConfigPath      string
	LogPath         string
	GitHubRepo      string
	OnStartTally    func(ctx context.Context) (status, msg string, err error)
	Get1ERPStatus   func() RelayStatus
	On1ERPLogin     func(ctx context.Context, req LoginRequest) (userEmail string, relayEnabled bool, err error)
	On1ERPLogout    func(ctx context.Context) error
	ListBrowsers    func() (lastActive *BrowserOption, installed []BrowserOption)
	CopyToClipboard func(text string) error
	GetUpdateStatus func() UpdateStatus
	OnCheckUpdate   func(ctx context.Context) (hasUpdate bool, newVersion string, releaseNotes string, err error)
	OnApplyUpdate   func(ctx context.Context, progressFn func(downloaded, total int64)) error
	OnRestart       func() error
	OnQuit          func()
}
