package relay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// MCPDispatcher handles a single JSON-RPC MCP message on behalf of a relayed 1erp.work request.
// allowWrites indicates whether mutating operations are permitted over the relay.
type MCPDispatcher func(ctx context.Context, jsonRPCBody []byte, allowWrites bool) []byte

// RelayState represents the live connection status of the 1erp.work relay.
type RelayState string

const (
	StateDisconnected RelayState = "disconnected"
	StateAuthRequired RelayState = "auth_required"
	StateConnecting   RelayState = "connecting"
	StateConnected    RelayState = "connected"
)

// StatusSnapshot describes the current 1erp.work relay state for UI/CLI reporting.
type StatusSnapshot struct {
	State       RelayState `json:"state"`
	LoggedIn    bool       `json:"logged_in"`
	UserEmail   string     `json:"user_email,omitempty"`
	TenantID    string     `json:"tenant_id,omitempty"`
	DeviceID    string     `json:"device_id,omitempty"`
	ServerURL   string     `json:"server_url,omitempty"`
	AllowWrites bool       `json:"allow_writes"`
	LastError   string     `json:"last_error,omitempty"`
}

// RelayEnvelope is the JSON frame exchanged between tally-mcp and 1erp.work over WebSocket.
type RelayEnvelope struct {
	Type        string          `json:"type"`
	ID          string          `json:"id,omitempty"`
	Payload     json.RawMessage `json:"payload,omitempty"`
	Filename    string          `json:"filename,omitempty"`
	ContentType string          `json:"content_type,omitempty"`
	DataBase64  string          `json:"data_base64,omitempty"`
	Error       string          `json:"error,omitempty"`
	DeviceID    string          `json:"device_id,omitempty"`
	DeviceName  string          `json:"device_name,omitempty"`
	Version     string          `json:"version,omitempty"`
	ReadOnly    bool            `json:"read_only,omitempty"`
}

// Client maintains an authenticated, outbound-only WebSocket tunnel to 1erp.work.
type Client struct {
	credsPath         string
	allowWrites       bool
	appVersion        string
	pdfDir            string
	dispatch          MCPDispatcher
	initialBackoff    time.Duration
	maxBackoff        time.Duration
	healthyResetAfter time.Duration
	requestTimeout    time.Duration

	mu        sync.RWMutex
	state     RelayState
	userEmail string
	tenantID  string
	deviceID  string
	serverURL string
	lastError string

	runMu     sync.Mutex
	runCancel context.CancelFunc
	runDone   chan struct{}
}

// NewClient creates a new 1erp.work relay client.
func NewClient(credsPath string, allowWrites bool, appVersion string, dispatch MCPDispatcher) *Client {
	return &Client{
		credsPath:         ResolveCredentialsPath(credsPath),
		allowWrites:       allowWrites,
		appVersion:        appVersion,
		pdfDir:            filepath.Join(os.TempDir(), "tally-mcp-pdf"),
		dispatch:          dispatch,
		initialBackoff:    2 * time.Second,
		maxBackoff:        60 * time.Second,
		healthyResetAfter: 15 * time.Second,
		requestTimeout:    180 * time.Second,
		state:             StateDisconnected,
	}
}

// Status returns a thread-safe snapshot of the relay connection and auth state.
func (c *Client) Status() StatusSnapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return StatusSnapshot{
		State:       c.state,
		LoggedIn:    c.state != StateAuthRequired && c.deviceID != "",
		UserEmail:   c.userEmail,
		TenantID:    c.tenantID,
		DeviceID:    c.deviceID,
		ServerURL:   c.serverURL,
		AllowWrites: c.allowWrites,
		LastError:   c.lastError,
	}
}

func (c *Client) setState(state RelayState, creds *Credentials, errMsg string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state = state
	c.lastError = errMsg
	if creds != nil {
		c.userEmail = creds.UserEmail
		c.tenantID = creds.TenantID
		c.deviceID = creds.DeviceID
		c.serverURL = creds.ServerURL
	} else if state == StateAuthRequired {
		c.userEmail = ""
		c.tenantID = ""
		c.deviceID = ""
	}
}

// Start launches the relay loop in a background goroutine bound to parentCtx.
// If a previous background relay session is active, it is cleanly stopped first.
func (c *Client) Start(parentCtx context.Context) {
	c.runMu.Lock()
	defer c.runMu.Unlock()

	c.stopLocked()

	if creds, err := LoadCredentials(c.credsPath); err == nil {
		c.setState(StateConnecting, creds, "")
	} else if errors.Is(err, ErrNotLoggedIn) {
		c.setState(StateAuthRequired, nil, "")
		return
	}

	runCtx, cancel := context.WithCancel(parentCtx)
	done := make(chan struct{})
	c.runCancel = cancel
	c.runDone = done

	go func() {
		defer close(done)
		if err := c.Run(runCtx); err != nil && runCtx.Err() == nil {
			log.Printf("[WARN] 1ERP Relay stopped: %v", err)
		}
	}()
}

// Stop cancels any active background relay session started via Start and waits briefly for exit.
func (c *Client) Stop() {
	c.runMu.Lock()
	defer c.runMu.Unlock()
	c.stopLocked()
}

func (c *Client) stopLocked() {
	if c.runCancel == nil {
		return
	}
	c.runCancel()
	done := c.runDone
	c.runCancel = nil
	c.runDone = nil
	if done != nil {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}
}

// MarkLoggedOut stops any active relay session and resets local state to auth_required.
func (c *Client) MarkLoggedOut() {
	c.Stop()
	c.setState(StateAuthRequired, nil, "")
}

// Run connects to the 1erp.work relay if logged in and maintains the tunnel until ctx is cancelled.
// If the user is not logged in, it does NOT connect and returns nil.
func (c *Client) Run(ctx context.Context) error {
	creds, err := LoadCredentials(c.credsPath)
	if err != nil {
		if errors.Is(err, ErrNotLoggedIn) {
			c.setState(StateAuthRequired, nil, "")
			return nil
		}
		c.setState(StateAuthRequired, nil, err.Error())
		return err
	}

	initialBackoff := c.initialBackoff
	if initialBackoff <= 0 {
		initialBackoff = 2 * time.Second
	}
	maxBackoff := c.maxBackoff
	if maxBackoff < initialBackoff {
		maxBackoff = 60 * time.Second
	}
	healthyReset := c.healthyResetAfter
	if healthyReset <= 0 {
		healthyReset = 15 * time.Second
	}
	backoff := initialBackoff

	for {
		if ctx.Err() != nil {
			c.setState(StateDisconnected, creds, "")
			return nil
		}

		// Reload & refresh token before each connect attempt
		creds, err = LoadCredentials(c.credsPath)
		if err != nil {
			c.setState(StateAuthRequired, nil, err.Error())
			return nil
		}
		creds, err = RefreshIfNeeded(ctx, creds, c.credsPath)
		if err != nil {
			if ctx.Err() != nil {
				c.setState(StateDisconnected, creds, "")
				return nil
			}
			if errors.Is(err, ErrAuthRevoked) {
				c.setState(StateAuthRequired, creds, err.Error())
				log.Printf("[WARN] 1ERP Relay auth permanently revoked: %v (run --1erp-login to re-authenticate)", err)
				return err
			}
			// Transient network / 5xx error during refresh: back off and retry instead of exiting.
			c.setState(StateDisconnected, creds, err.Error())
			log.Printf("[WARN] 1ERP Relay token refresh failed transiently: %v. Retrying in %s...", err, backoff)
			if !sleepBackoff(ctx, backoff) {
				c.setState(StateDisconnected, creds, "")
				return nil
			}
			backoff = nextBackoff(backoff, maxBackoff)
			continue
		}

		c.setState(StateConnecting, creds, "")
		connStart := time.Now()
		wasConnected, connErr := c.connectAndServe(ctx, creds)
		if ctx.Err() != nil {
			c.setState(StateDisconnected, creds, "")
			return nil
		}
		if errors.Is(connErr, ErrWSUnauthorized) {
			c.setState(StateAuthRequired, creds, "1erp.work rejected credentials; please log in again")
			log.Printf("[WARN] 1ERP Relay rejected credentials (401/403). Stopping relay until --1erp-login.")
			return connErr
		}

		if wasConnected && time.Since(connStart) >= healthyReset {
			backoff = initialBackoff
		}

		if connErr != nil {
			c.setState(StateDisconnected, creds, connErr.Error())
			log.Printf("[WARN] 1ERP Relay disconnected: %v. Reconnecting in %s...", connErr, backoff)
		}

		if !sleepBackoff(ctx, backoff) {
			c.setState(StateDisconnected, creds, "")
			return nil
		}
		backoff = nextBackoff(backoff, maxBackoff)
	}
}

func sleepBackoff(ctx context.Context, backoff time.Duration) bool {
	var jitter time.Duration
	if maxJitter := int64(backoff / 4); maxJitter > 0 {
		jitter = time.Duration(rand.Int63n(maxJitter))
	}
	timer := time.NewTimer(backoff + jitter)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func nextBackoff(current, maxBackoff time.Duration) time.Duration {
	next := current * 2
	if next > maxBackoff {
		return maxBackoff
	}
	return next
}

func (c *Client) connectAndServe(ctx context.Context, creds *Credentials) (bool, error) {
	wsURL := creds.RelayWSURL
	if wsURL == "" {
		var err error
		wsURL, err = DeriveRelayWSURL(creds.ServerURL)
		if err != nil {
			return false, err
		}
	}
	if _, err := ValidateWSURL(wsURL); err != nil {
		return false, err
	}

	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+creds.AccessToken)
	headers.Set("X-Device-ID", creds.DeviceID)
	headers.Set("User-Agent", "TallyMCP-Relay/"+c.appVersion)

	ws, err := DialWS(ctx, wsURL, headers)
	if err != nil {
		return false, err
	}

	reqCtx, cancelReqs := context.WithCancel(context.Background())
	var inflight sync.WaitGroup
	defer func() {
		if ctx.Err() != nil {
			// Graceful shutdown: allow in-flight requests a short window to finish writing
			// their responses over the still-open socket, then send 1001 Going Away.
			done := make(chan struct{})
			go func() {
				inflight.Wait()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
			}
			cancelReqs()
			_ = ws.CloseWithCode(WSCloseGoingAway, "server shutting down")
		} else {
			cancelReqs()
			_ = ws.Close()
		}
	}()

	// Send initial registration frame
	reg := RelayEnvelope{
		Type:       "register",
		DeviceID:   creds.DeviceID,
		DeviceName: creds.DeviceName,
		Version:    c.appVersion,
		ReadOnly:   !c.allowWrites,
	}
	regBytes, _ := json.Marshal(reg)
	if err := ws.WriteText(regBytes); err != nil {
		return false, fmt.Errorf("sending registration frame: %w", err)
	}

	c.setState(StateConnected, creds, "")
	log.Printf("[INFO] Connected to 1erp.work relay (%s, read_only=%v)", creds.UserEmail, !c.allowWrites)

	// Keepalive ping goroutine
	pingCtx, stopPing := context.WithCancel(ctx)
	defer stopPing()
	go func() {
		ticker := time.NewTicker(25 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if err := ws.WritePing(); err != nil {
					return
				}
			case <-pingCtx.Done():
				return
			}
		}
	}()

	// Interrupt ReadMessage on context cancellation without closing the write side,
	// so in-flight responses can flush cleanly before the Going Away close frame is sent.
	go func() {
		<-pingCtx.Done()
		ws.InterruptRead()
	}()

	for {
		raw, err := ws.ReadMessage(ctx)
		if err != nil {
			return true, err
		}

		var env RelayEnvelope
		if err := json.Unmarshal(raw, &env); err != nil {
			continue
		}

		switch env.Type {
		case "ping":
			pong, _ := json.Marshal(RelayEnvelope{Type: "pong", ID: env.ID})
			_ = ws.WriteText(pong)
		case "mcp_request":
			inflight.Add(1)
			go func(e RelayEnvelope) {
				defer inflight.Done()
				c.handleMCPRequest(reqCtx, ws, e)
			}(env)
		case "file_request":
			inflight.Add(1)
			go func(e RelayEnvelope) {
				defer inflight.Done()
				c.handleFileRequest(ws, e)
			}(env)
		}
	}
}

func (c *Client) handleMCPRequest(ctx context.Context, ws *WSConn, env RelayEnvelope) {
	if c.dispatch == nil {
		respBytes, _ := json.Marshal(RelayEnvelope{
			Type:  "mcp_response",
			ID:    env.ID,
			Error: "MCP dispatcher not configured",
		})
		_ = ws.WriteText(respBytes)
		return
	}

	timeout := c.requestTimeout
	if timeout <= 0 {
		timeout = 180 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	out := c.dispatch(reqCtx, env.Payload, c.allowWrites)
	respBytes, _ := json.Marshal(RelayEnvelope{
		Type:    "mcp_response",
		ID:      env.ID,
		Payload: json.RawMessage(out),
	})
	_ = ws.WriteText(respBytes)
}

func (c *Client) handleFileRequest(ws *WSConn, env RelayEnvelope) {
	data, err := ReadSafePDFFile(c.pdfDir, env.Filename)
	if err != nil {
		respBytes, _ := json.Marshal(RelayEnvelope{
			Type:  "file_response",
			ID:    env.ID,
			Error: err.Error(),
		})
		_ = ws.WriteText(respBytes)
		return
	}

	respBytes, _ := json.Marshal(RelayEnvelope{
		Type:        "file_response",
		ID:          env.ID,
		Filename:    filepath.Base(env.Filename),
		ContentType: "application/pdf",
		DataBase64:  base64.StdEncoding.EncodeToString(data),
	})
	_ = ws.WriteText(respBytes)
}

// ReadSafePDFFile reads a generated PDF from pdfDir while strictly preventing path traversal.
func ReadSafePDFFile(pdfDir, filename string) ([]byte, error) {
	filename = strings.TrimSpace(filename)
	if filename == "" || strings.ContainsAny(filename, `/\`) || strings.Contains(filename, "..") {
		return nil, errors.New("invalid filename")
	}
	if !strings.HasSuffix(strings.ToLower(filename), ".pdf") {
		return nil, errors.New("only .pdf files are accessible via relay")
	}
	cleanBase := filepath.Base(filename)
	fullPath := filepath.Join(pdfDir, cleanBase)

	absDir, err := filepath.Abs(pdfDir)
	if err != nil {
		return nil, err
	}
	absFile, err := filepath.Abs(fullPath)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(absFile, absDir+string(os.PathSeparator)) {
		return nil, errors.New("access denied outside PDF directory")
	}

	info, err := os.Stat(absFile)
	if err != nil || info.IsDir() {
		return nil, errors.New("PDF file not found")
	}
	if info.Size() > 10*1024*1024 {
		return nil, errors.New("PDF file exceeds 10MB relay limit")
	}
	return os.ReadFile(absFile)
}
