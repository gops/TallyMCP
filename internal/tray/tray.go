package tray

import (
	"context"
	"fmt"
	"strings"
)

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

// Config holds configuration parameters and callbacks for the system tray application.
type Config struct {
	Version         string
	Port            int
	PortChanged     bool
	OriginalPort    int
	ListenURL       string
	TallyURL        string
	ConfigPath      string
	GitHubRepo      string
	OnStartTally    func(ctx context.Context) (status, msg string, err error)
	Get1ERPStatus   func() RelayStatus
	On1ERPLogin     func(ctx context.Context, req LoginRequest) (userEmail string, relayEnabled bool, err error)
	On1ERPLogout    func(ctx context.Context) error
	ListBrowsers    func() (lastActive *BrowserOption, installed []BrowserOption)
	CopyToClipboard func(text string) error
	OnCheckUpdate   func(ctx context.Context) (hasUpdate bool, newVersion string, releaseNotes string, err error)
	OnApplyUpdate   func(ctx context.Context, progressFn func(downloaded, total int64)) error
	OnRestart       func() error
	OnQuit          func()
}
