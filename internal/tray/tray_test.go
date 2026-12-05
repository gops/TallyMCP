package tray

import "testing"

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
