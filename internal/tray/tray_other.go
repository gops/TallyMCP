//go:build !windows

package tray

import (
	"context"
)

// AttachParentConsole is a no-op on non-Windows platforms.
func AttachParentConsole() {}

// Notify is a no-op on non-Windows platforms without a system tray.
func Notify(_, _ string) {}

// NotifyError is a no-op on non-Windows platforms without a system tray.
func NotifyError(_, _ string) {}

// UpdateTooltip is a no-op on non-Windows platforms without a system tray.
func UpdateTooltip(_ string) {}

// Run waits for context cancellation on non-Windows platforms.
func Run(ctx context.Context, cfg Config) error {
	<-ctx.Done()
	if cfg.OnQuit != nil {
		cfg.OnQuit()
	}
	return nil
}
