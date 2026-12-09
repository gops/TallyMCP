package relay

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestValidateServerAndWSURL(t *testing.T) {
	validHTTP := []string{
		"https://1erp.work",
		"https://1erp.work/",
		"http://localhost:3000",
		"http://127.0.0.1:8080",
	}
	for _, u := range validHTTP {
		if _, err := ValidateServerURL(u); err != nil {
			t.Errorf("expected valid server URL %q, got error: %v", u, err)
		}
	}

	invalidHTTP := []string{
		"http://1erp.work",
		"ftp://1erp.work",
		"http://example.com/api",
	}
	for _, u := range invalidHTTP {
		if _, err := ValidateServerURL(u); err == nil {
			t.Errorf("expected error for insecure/invalid server URL %q", u)
		}
	}

	if _, err := ValidateWSURL("wss://1erp.work/api/tally-relay/ws"); err != nil {
		t.Errorf("expected valid wss URL, got %v", err)
	}
	if _, err := ValidateWSURL("ws://1erp.work/api/tally-relay/ws"); err == nil {
		t.Errorf("expected error for non-TLS ws:// on remote host")
	}
	if _, err := ValidateWSURL("ws://localhost:3000/ws"); err != nil {
		t.Errorf("expected localhost ws:// to be allowed, got %v", err)
	}
}

func TestCredentialsSaveLoadDelete(t *testing.T) {
	tmpDir := t.TempDir()
	credsPath := filepath.Join(tmpDir, "sub", "1erp-credentials.json")

	want := &Credentials{
		AccessToken:  "tok-secret-123",
		RefreshToken: "ref-secret-456",
		TokenType:    "Bearer",
		ExpiresAt:    time.Now().UTC().Add(1 * time.Hour).Truncate(time.Second),
		TenantID:     "tenant-1",
		UserEmail:    "owner@acme.com",
		DeviceID:     "dev-abc",
		DeviceName:   "OFFICE-PC",
		RelayWSURL:   "wss://1erp.work/api/tally-relay/ws",
		ServerURL:    "https://1erp.work",
	}

	if err := SaveCredentials(credsPath, want); err != nil {
		t.Fatalf("SaveCredentials failed: %v", err)
	}

	if runtime.GOOS != "windows" {
		fi, err := os.Stat(credsPath)
		if err != nil {
			t.Fatalf("stat credentials: %v", err)
		}
		if fi.Mode().Perm() != 0600 {
			t.Errorf("expected 0600 file permissions, got %o", fi.Mode().Perm())
		}
	}

	got, err := LoadCredentials(credsPath)
	if err != nil {
		t.Fatalf("LoadCredentials failed: %v", err)
	}
	if got.AccessToken != want.AccessToken || got.UserEmail != want.UserEmail || got.TenantID != want.TenantID {
		t.Errorf("loaded credentials mismatch: got %+v, want %+v", got, want)
	}

	if err := DeleteCredentials(credsPath); err != nil {
		t.Fatalf("DeleteCredentials failed: %v", err)
	}
	if _, err := LoadCredentials(credsPath); err != ErrNotLoggedIn {
		t.Errorf("expected ErrNotLoggedIn after delete, got %v", err)
	}
}

func TestClientRefusesWhenNotLoggedIn(t *testing.T) {
	tmpDir := t.TempDir()
	credsPath := filepath.Join(tmpDir, "missing.json")
	c := NewClient(credsPath, false, "v1.0.0", nil)

	if err := c.Run(context.Background()); err != nil {
		t.Fatalf("expected nil return when not logged in, got %v", err)
	}
	st := c.Status()
	if st.State != StateAuthRequired || st.LoggedIn {
		t.Errorf("expected StateAuthRequired and LoggedIn=false, got %+v", st)
	}
}

func TestReadSafePDFFileBlocksTraversal(t *testing.T) {
	tmpDir := t.TempDir()
	pdfDir := filepath.Join(tmpDir, "pdfs")
	_ = os.MkdirAll(pdfDir, 0755)
	_ = os.WriteFile(filepath.Join(tmpDir, "secret.pdf"), []byte("secret"), 0600)
	_ = os.WriteFile(filepath.Join(pdfDir, "notes.txt"), []byte("text"), 0600)
	_ = os.WriteFile(filepath.Join(pdfDir, "invoice.pdf"), []byte("%PDF-1.4"), 0600)

	badNames := []string{
		"",
		"../secret.pdf",
		"..\\secret.pdf",
		"sub/invoice.pdf",
		"notes.txt",
		"missing.pdf",
	}
	for _, name := range badNames {
		if _, err := ReadSafePDFFile(pdfDir, name); err == nil {
			t.Errorf("expected ReadSafePDFFile(%q) to fail", name)
		}
	}

	data, err := ReadSafePDFFile(pdfDir, "invoice.pdf")
	if err != nil {
		t.Fatalf("expected invoice.pdf to succeed, got %v", err)
	}
	if string(data) != "%PDF-1.4" {
		t.Errorf("unexpected PDF bytes: %q", string(data))
	}
}

func TestWSConnFrameRoundTrip(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	ws1 := WrapWSConn(c1)
	ws2 := WrapWSConn(c2)

	errCh := make(chan error, 1)
	go func() {
		errCh <- ws1.WriteText([]byte(`{"type":"ping","id":"1"}`))
	}()

	msg, err := ws2.ReadMessage(context.Background())
	if err != nil {
		t.Fatalf("ReadMessage failed: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("WriteText failed: %v", err)
	}
	if !strings.Contains(string(msg), `"type":"ping"`) {
		t.Errorf("unexpected message: %s", string(msg))
	}
}

func TestCredentialsDPAPIEnvelopeHandling(t *testing.T) {
	if runtime.GOOS == "windows" {
		tmpDir := t.TempDir()
		credsPath := filepath.Join(tmpDir, "1erp-credentials.json")
		want := &Credentials{
			AccessToken:  "tok-dpapi-secret",
			RefreshToken: "ref-dpapi-secret",
			DeviceID:     "dev-win-1",
			ServerURL:    "https://1erp.work",
		}
		if err := SaveCredentials(credsPath, want); err != nil {
			t.Fatalf("SaveCredentials failed: %v", err)
		}
		raw, err := os.ReadFile(credsPath)
		if err != nil {
			t.Fatalf("ReadFile failed: %v", err)
		}
		if strings.Contains(string(raw), "tok-dpapi-secret") {
			t.Fatalf("expected credentials on disk to be DPAPI-encrypted, not plaintext")
		}
		if !strings.Contains(string(raw), `"format": "dpapi-v1"`) {
			t.Fatalf("expected dpapi-v1 envelope on disk, got: %s", string(raw))
		}
		got, err := LoadCredentials(credsPath)
		if err != nil {
			t.Fatalf("LoadCredentials failed: %v", err)
		}
		if got.AccessToken != want.AccessToken || got.RefreshToken != want.RefreshToken {
			t.Errorf("decrypted credentials mismatch: got %+v, want %+v", got, want)
		}
		return
	}

	// On non-Windows, a dpapi-v1 envelope should fail cleanly with a descriptive error.
	tmpDir := t.TempDir()
	credsPath := filepath.Join(tmpDir, "1erp-credentials.json")
	if err := os.WriteFile(credsPath, []byte(`{"format":"dpapi-v1","data":"AAAA"}`), 0600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	if _, err := LoadCredentials(credsPath); err == nil || !strings.Contains(err.Error(), "Windows DPAPI") {
		t.Errorf("expected Windows DPAPI error on non-Windows, got: %v", err)
	}
}

func TestClient_TransientRefreshErrorRetriesAndRecovers(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tally-relay/token" {
			n := attempts.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "fresh-tok-2",
				"refresh_token": "fresh-ref-2",
				"expires_in":    3600,
			})
			return
		}
		// Reject WS handshake after refresh succeeds so test can inspect state cleanly
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	credsPath := filepath.Join(tmpDir, "creds.json")
	wsURL := strings.Replace(srv.URL, "http://", "ws://", 1) + "/ws"
	if err := SaveCredentials(credsPath, &Credentials{
		AccessToken:  "expired-tok",
		RefreshToken: "ref-1",
		ExpiresAt:    time.Now().UTC().Add(-1 * time.Minute),
		DeviceID:     "dev-1",
		DeviceName:   "PC",
		ServerURL:    srv.URL,
		RelayWSURL:   wsURL,
	}); err != nil {
		t.Fatal(err)
	}

	c := NewClient(credsPath, false, "v1.0.27", nil)
	c.initialBackoff = 10 * time.Millisecond
	c.maxBackoff = 50 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	err := c.Run(ctx)
	if !errors.Is(err, ErrWSUnauthorized) {
		t.Fatalf("expected relay to retry past 502 refresh and reach WS handshake (401), got: %v", err)
	}
	if attempts.Load() < 2 {
		t.Errorf("expected at least 2 token refresh attempts, got %d", attempts.Load())
	}
	updated, loadErr := LoadCredentials(credsPath)
	if loadErr != nil || updated.AccessToken != "fresh-tok-2" {
		t.Errorf("expected refreshed token saved to disk, got %+v err=%v", updated, loadErr)
	}
}

func TestClient_RevokedRefreshTokenStopsRelay(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	credsPath := filepath.Join(tmpDir, "creds.json")
	if err := SaveCredentials(credsPath, &Credentials{
		AccessToken:  "expired-tok",
		RefreshToken: "revoked-ref",
		ExpiresAt:    time.Now().UTC().Add(-1 * time.Minute),
		DeviceID:     "dev-1",
		ServerURL:    srv.URL,
	}); err != nil {
		t.Fatal(err)
	}

	c := NewClient(credsPath, false, "v1.0.27", nil)
	err := c.Run(context.Background())
	if !errors.Is(err, ErrAuthRevoked) {
		t.Fatalf("expected ErrAuthRevoked on 401 refresh, got: %v", err)
	}
	if st := c.Status(); st.State != StateAuthRequired {
		t.Errorf("expected StateAuthRequired, got %+v", st)
	}
}

func TestLoginWithTokenAndNextBackoff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer valid-api-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tenant_id":  "t-42",
			"user_email": "ops@acme.in",
		})
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	credsPath := filepath.Join(tmpDir, "creds.json")
	creds, err := LoginWithToken(context.Background(), srv.URL, "valid-api-tok", credsPath)
	if err != nil {
		t.Fatalf("LoginWithToken failed: %v", err)
	}
	if creds.TenantID != "t-42" || creds.UserEmail != "ops@acme.in" {
		t.Errorf("unexpected creds: %+v", creds)
	}
	if _, err := LoginWithToken(context.Background(), srv.URL, "bad-tok", credsPath); err == nil {
		t.Errorf("expected error for invalid token")
	}

	if got := nextBackoff(2*time.Second, 60*time.Second); got != 4*time.Second {
		t.Errorf("nextBackoff(2s) = %v, want 4s", got)
	}
	if got := nextBackoff(40*time.Second, 60*time.Second); got != 60*time.Second {
		t.Errorf("nextBackoff(40s, max 60s) = %v, want 60s", got)
	}
}

func TestClientStartStopAndMarkLoggedOutLifecycle(t *testing.T) {
	var dialed atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dialed.Add(1)
		// Respond 503 so client keeps backing off cleanly until Stop() is called
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	credsPath := filepath.Join(tmpDir, "1erp-credentials.json")

	c := NewClient(credsPath, false, "v1.0.29", nil)
	c.initialBackoff = 20 * time.Millisecond
	c.maxBackoff = 50 * time.Millisecond

	appCtx, appCancel := context.WithCancel(context.Background())
	defer appCancel()

	// 1. Start before login: stays auth_required and makes zero network requests
	c.Start(appCtx)
	if st := c.Status(); st.State != StateAuthRequired || st.LoggedIn {
		t.Fatalf("expected auth_required before login, got %+v", st)
	}
	if dialed.Load() != 0 {
		t.Fatalf("expected zero dial attempts before login, got %d", dialed.Load())
	}

	// 2. Simulate tray login saving credentials, then hot-starting the relay without restart
	wsURL := strings.Replace(srv.URL, "http://", "ws://", 1) + "/ws"
	if err := SaveCredentials(credsPath, &Credentials{
		AccessToken: "tok-live",
		UserEmail:   "owner@acme.in",
		TenantID:    "tenant-99",
		DeviceID:    "dev-99",
		DeviceName:  "TALLY-PC",
		ServerURL:   srv.URL,
		RelayWSURL:  wsURL,
	}); err != nil {
		t.Fatalf("SaveCredentials failed: %v", err)
	}

	c.Start(appCtx)
	// Immediately after Start(), state must already reflect the logged-in user
	if st := c.Status(); !st.LoggedIn || st.UserEmail != "owner@acme.in" {
		t.Fatalf("expected immediate logged-in status after Start(), got %+v", st)
	}

	// Wait for at least one outbound dial attempt
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && dialed.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if dialed.Load() == 0 {
		t.Fatalf("expected relay to dial after hot-start")
	}

	// 3. Logout stops active relay and clears state/identity
	c.MarkLoggedOut()
	if st := c.Status(); st.State != StateAuthRequired || st.LoggedIn || st.UserEmail != "" || st.DeviceID != "" {
		t.Fatalf("expected clean auth_required state after MarkLoggedOut, got %+v", st)
	}
}

func TestMatchKnownBrowserExeAndValidateBrowserURL(t *testing.T) {
	cases := []struct {
		path   string
		wantID string
		wantOK bool
	}{
		{`C:\Program Files\Google\Chrome\Application\chrome.exe`, "chrome", true},
		{`C:\Program Files (x86)\Microsoft\Edge\Application\MSEDGE.EXE`, "edge", true},
		{`C:\Program Files\Mozilla Firefox\firefox.exe`, "firefox", true},
		{`C:\Program Files\BraveSoftware\Brave-Browser\Application\brave.exe`, "brave", true},
		{`C:\Users\me\AppData\Local\Programs\Opera\opera.exe`, "opera", true},
		{`C:\Program Files\Microsoft\EdgeWebView\Application\msedgewebview2.exe`, "", false},
		{`C:\Windows\explorer.exe`, "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, ok := MatchKnownBrowserExe(tc.path)
		if ok != tc.wantOK || got.ID != tc.wantID {
			t.Errorf("MatchKnownBrowserExe(%q) = (%+v, %v), want id=%q ok=%v", tc.path, got, ok, tc.wantID, tc.wantOK)
		}
	}

	if _, err := ValidateBrowserURL("https://1erp.work/tally-relay/authorize?state=abc"); err != nil {
		t.Errorf("expected valid https URL, got %v", err)
	}
	for _, bad := range []string{"javascript:alert(1)", "file:///C:/Windows/calc.exe", "cmd.exe /c dir", "ftp://1erp.work"} {
		if _, err := ValidateBrowserURL(bad); err == nil {
			t.Errorf("expected error for unsafe URL %q", bad)
		}
	}

	merged := MergeBrowsers(
		&BrowserInfo{ID: "chrome", Name: "Google Chrome", Path: `D:\Portable\chrome.exe`},
		[]BrowserInfo{
			{ID: "chrome", Name: "Google Chrome", Path: `C:\Program Files\Google\Chrome\Application\chrome.exe`},
			{ID: "edge", Name: "Microsoft Edge", Path: `C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`},
		},
	)
	if len(merged) != 2 {
		t.Fatalf("expected 2 deduplicated browsers, got %+v", merged)
	}
	mergedWithExtra := MergeBrowsers(
		&BrowserInfo{ID: "brave", Name: "Brave", Path: `D:\Portable\brave.exe`},
		merged,
	)
	if len(mergedWithExtra) != 3 || mergedWithExtra[2].ID != "brave" {
		t.Fatalf("expected lastActive browser appended when missing from installed list, got %+v", mergedWithExtra)
	}
}

func TestLoginWithBrowserOptions_CustomOpenURLAndAbortOnError(t *testing.T) {
	// Mock 1erp.work OAuth token exchange endpoint
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/tally-relay/token" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req map[string]string
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["code"] != "test-auth-code" || req["code_verifier"] == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "oauth-access-123",
			"refresh_token": "oauth-refresh-456",
			"token_type":    "Bearer",
			"expires_in":    3600,
			"tenant_id":     "tenant-7",
			"user_email":    "alice@acme.in",
		})
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	credsPath := filepath.Join(tmpDir, "creds.json")

	// 1. OpenURL failure aborts immediately without waiting for timeout
	wantErr := errors.New("clipboard unavailable")
	_, err := LoginWithBrowserOptions(context.Background(), srv.URL, credsPath, BrowserLoginOptions{
		OpenURL: func(authURL string) error {
			return wantErr
		},
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected %v, got %v", wantErr, err)
	}

	// 2. Successful manual/copy-URL flow: OnAuthURLReady receives URL and OpenURL triggers callback
	var capturedReadyURL string
	creds, err := LoginWithBrowserOptions(context.Background(), srv.URL, credsPath, BrowserLoginOptions{
		OnAuthURLReady: func(authURL string) {
			capturedReadyURL = authURL
		},
		OpenURL: func(authURL string) error {
			parsed, parseErr := url.Parse(authURL)
			if parseErr != nil {
				return parseErr
			}
			q := parsed.Query()
			redirectURI := q.Get("redirect_uri")
			state := q.Get("state")
			go func() {
				cbURL := redirectURI + "?code=test-auth-code&state=" + url.QueryEscape(state)
				resp, getErr := http.Get(cbURL)
				if getErr == nil {
					_ = resp.Body.Close()
				}
			}()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("LoginWithBrowserOptions failed: %v", err)
	}
	if capturedReadyURL == "" || !strings.Contains(capturedReadyURL, "/tally-relay/authorize?") {
		t.Fatalf("unexpected OnAuthURLReady URL: %q", capturedReadyURL)
	}
	if creds.UserEmail != "alice@acme.in" || creds.AccessToken != "oauth-access-123" {
		t.Fatalf("unexpected credentials: %+v", creds)
	}
}

func TestClient_GracefulShutdownDrainsInflightAndSendsGoingAway(t *testing.T) {
	gotRespCh := make(chan RelayEnvelope, 1)
	gotCloseCodeCh := make(chan uint16, 1)
	reqStarted := make(chan struct{})

	// Minimal RFC 6455 WebSocket server using httptest + Hijacker
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secKey := r.Header.Get("Sec-WebSocket-Key")
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()

		accept := computeAcceptKey(secKey)
		_, _ = io.WriteString(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+accept+"\r\n\r\n")
		_ = rw.Flush()

		serverWS := &WSConn{conn: conn, reader: bufio.NewReader(rw)}

		// 1. Read initial registration frame
		if _, _, _, err := serverWS.readFrame(); err != nil {
			return
		}

		// 2. Send an unmasked server->client mcp_request text frame
		reqPayload, _ := json.Marshal(RelayEnvelope{
			Type:    "mcp_request",
			ID:      "req-drain-1",
			Payload: json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"ping"}`),
		})
		var hdr []byte
		hdr = append(hdr, 0x80|wsOpText)
		if len(reqPayload) < 126 {
			hdr = append(hdr, byte(len(reqPayload)))
		} else {
			hdr = append(hdr, 126, byte(len(reqPayload)>>8), byte(len(reqPayload)))
		}
		_, _ = conn.Write(append(hdr, reqPayload...))

		// 3. Read subsequent frames: expect mcp_response followed by Close(1001)
		for {
			_, op, payload, err := serverWS.readFrame()
			if err != nil {
				return
			}
			switch op {
			case wsOpText:
				var env RelayEnvelope
				if json.Unmarshal(payload, &env) == nil && env.Type == "mcp_response" {
					gotRespCh <- env
				}
			case wsOpClose:
				if len(payload) >= 2 {
					gotCloseCodeCh <- binary.BigEndian.Uint16(payload[:2])
				} else {
					gotCloseCodeCh <- 0
				}
				return
			}
		}
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	credsPath := filepath.Join(tmpDir, "creds.json")
	wsURL := strings.Replace(srv.URL, "http://", "ws://", 1) + "/ws"
	if err := SaveCredentials(credsPath, &Credentials{
		AccessToken:  "valid-tok",
		RefreshToken: "ref-tok",
		ExpiresAt:    time.Now().UTC().Add(1 * time.Hour),
		DeviceID:     "dev-drain",
		DeviceName:   "PC",
		UserEmail:    "ops@acme.in",
		ServerURL:    srv.URL,
		RelayWSURL:   wsURL,
	}); err != nil {
		t.Fatal(err)
	}

	dispatch := func(ctx context.Context, body []byte, allowWrites bool) []byte {
		close(reqStarted)
		time.Sleep(150 * time.Millisecond)
		return []byte(`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`)
	}

	client := NewClient(credsPath, false, "v1.0.31", dispatch)
	ctx, cancel := context.WithCancel(context.Background())

	runDone := make(chan error, 1)
	go func() {
		runDone <- client.Run(ctx)
	}()

	// Wait until the in-flight MCP request has begun executing, then trigger shutdown
	select {
	case <-reqStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for relayed mcp_request to start")
	}

	cancel()

	select {
	case resp := <-gotRespCh:
		if resp.ID != "req-drain-1" {
			t.Errorf("unexpected mcp_response ID: %q", resp.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("expected in-flight mcp_response to drain before socket close")
	}

	select {
	case code := <-gotCloseCodeCh:
		if code != WSCloseGoingAway {
			t.Errorf("expected WebSocket close code %d (Going Away), got %d", WSCloseGoingAway, code)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("expected RFC 6455 Close(1001) frame on shutdown")
	}

	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Client.Run returned unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Client.Run did not exit promptly after shutdown")
	}
}
