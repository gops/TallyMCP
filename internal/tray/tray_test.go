package tray

import (
	"strings"
	"testing"
)

func TestFormatRelayMenuStatus(t *testing.T) {
	tests := []struct {
		name            string
		status          RelayStatus
		loginInProgress bool
		want            string
	}{
		{
			name:            "login in progress takes precedence",
			status:          RelayStatus{Enabled: true, State: "auth_required"},
			loginInProgress: true,
			want:            "☁️ 1erp.work: Waiting for browser login...",
		},
		{
			name:   "not connected",
			status: RelayStatus{Enabled: true, State: "auth_required"},
			want:   "☁️ 1erp.work: Not connected",
		},
		{
			name:   "re-login required when auth error recorded",
			status: RelayStatus{Enabled: true, State: "auth_required", LastError: "token revoked"},
			want:   "⚠️ 1erp.work: Re-login required",
		},
		{
			name:   "connected with email",
			status: RelayStatus{Enabled: true, LoggedIn: true, State: "connected", UserEmail: "ops@acme.in"},
			want:   "☁️ 1erp.work: Connected (ops@acme.in)",
		},
		{
			name:   "connected without email",
			status: RelayStatus{Enabled: true, LoggedIn: true, State: "connected"},
			want:   "☁️ 1erp.work: Connected",
		},
		{
			name:   "connecting with email",
			status: RelayStatus{Enabled: true, LoggedIn: true, State: "connecting", UserEmail: "ops@acme.in"},
			want:   "☁️ 1erp.work: Connecting (ops@acme.in)...",
		},
		{
			name:   "reconnecting when logged in and disconnected",
			status: RelayStatus{Enabled: true, LoggedIn: true, State: "disconnected", UserEmail: "ops@acme.in"},
			want:   "☁️ 1erp.work: Reconnecting (ops@acme.in)...",
		},
		{
			name:   "disabled in config not logged in",
			status: RelayStatus{Enabled: false},
			want:   "☁️ 1erp.work: Disabled in config",
		},
		{
			name:   "disabled in config but logged in",
			status: RelayStatus{Enabled: false, LoggedIn: true, UserEmail: "ops@acme.in"},
			want:   "☁️ 1erp.work: Logged in (ops@acme.in, relay disabled)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatRelayMenuStatus(tc.status, tc.loginInProgress); got != tc.want {
				t.Errorf("FormatRelayMenuStatus(%+v, %v) = %q, want %q", tc.status, tc.loginInProgress, got, tc.want)
			}
		})
	}
}

func TestFormatLoginPrimaryLabel(t *testing.T) {
	if got := FormatLoginPrimaryLabel(nil); got != "🔐 Log in to 1erp.work..." {
		t.Errorf("FormatLoginPrimaryLabel(nil) = %q", got)
	}
	if got := FormatLoginPrimaryLabel(&BrowserOption{ID: "chrome", Name: "Google Chrome"}); got != "🔐 Log in to 1erp.work (Google Chrome)..." {
		t.Errorf("FormatLoginPrimaryLabel(chrome) = %q", got)
	}
	if got := FormatLoginPrimaryLabel(&BrowserOption{ID: "edge", Name: "Microsoft Edge"}); got != "🔐 Log in to 1erp.work (Microsoft Edge)..." {
		t.Errorf("FormatLoginPrimaryLabel(edge) = %q", got)
	}
}

func TestFormatUpdateMenuStatusAndTooltip(t *testing.T) {
	errSt := UpdateStatus{
		State:         "error",
		LatestVersion: "v1.0.33",
		LastError:     "staged binary smoke test failed: " + strings.Repeat("x", 100),
	}
	menuLabel := FormatUpdateMenuStatus(errSt)
	if !strings.HasPrefix(menuLabel, "⚠️ Update (v1.0.33): ") || !strings.HasSuffix(menuLabel, "...") {
		t.Errorf("unexpected truncated error menu label: %q", menuLabel)
	}

	if got := FormatUpdateMenuStatus(UpdateStatus{State: "up_to_date"}); got != "✅ Updates: Up to date" {
		t.Errorf("unexpected up_to_date menu label: %q", got)
	}
	if got := FormatUpdateMenuStatus(UpdateStatus{State: "update_available", LatestVersion: "v1.0.34"}); got != "⬆️ Update Available: v1.0.34" {
		t.Errorf("unexpected update_available menu label: %q", got)
	}
	if got := FormatUpdateMenuStatus(UpdateStatus{State: "downloading", LatestVersion: "v1.0.34", DownloadProgress: 42}); got != "⬇️ Updating to v1.0.34 (42%)..." {
		t.Errorf("unexpected downloading menu label: %q", got)
	}

	cfg := Config{Version: "v1.0.31", Port: 8080}
	tip := FormatTrayTooltip(cfg, &errSt)
	if !strings.Contains(tip, "Update v1.0.33 failed") {
		t.Errorf("expected error in tooltip, got %q", tip)
	}
	if len([]rune(tip)) > 120 {
		t.Errorf("tooltip exceeds 120 runes: %d", len([]rune(tip)))
	}
}
