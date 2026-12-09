//go:build !windows

package tray

// IsFirewallRuleConfigured returns false on non-Windows platforms.
func IsFirewallRuleConfigured() bool {
	return false
}

// RefreshFirewallStatusAsync is a no-op on non-Windows platforms.
func RefreshFirewallStatusAsync() {}

// FirewallRuleStatusCached returns (true, false) on non-Windows platforms.
func FirewallRuleStatusCached() (known bool, allowed bool) {
	return true, false
}

// IsFirewallRuleConfiguredCached returns false on non-Windows platforms.
func IsFirewallRuleConfiguredCached() bool {
	return false
}

// ConfigureFirewallRule is a no-op on non-Windows platforms.
func ConfigureFirewallRule(hwnd uintptr, port int) error {
	return nil
}

// RemoveFirewallRule is a no-op on non-Windows platforms.
func RemoveFirewallRule(hwnd uintptr) error {
	return nil
}
