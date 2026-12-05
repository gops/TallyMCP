package tray

import (
	"context"
	"fmt"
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
	Version       string
	Port          int
	PortChanged   bool
	OriginalPort  int
	ListenURL     string
	TallyURL      string
	ConfigPath    string
	GitHubRepo    string
	OnStartTally  func(ctx context.Context) (status, msg string, err error)
	Get1ERPStatus func() RelayStatus
	On1ERPLogin   func(ctx context.Context) (userEmail string, relayEnabled bool, err error)
	On1ERPLogout  func(ctx context.Context) error
	OnCheckUpdate func(ctx context.Context) (hasUpdate bool, newVersion string, releaseNotes string, err error)
	OnApplyUpdate func(ctx context.Context, progressFn func(downloaded, total int64)) error
	OnRestart     func() error
	OnQuit        func()
}
