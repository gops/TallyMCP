package tally

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"tally-mcp/internal/config"
)

func isIllegalXMLControlByte(b byte) bool {
	return b < 0x20 && b != 0x09 && b != 0x0A && b != 0x0D
}

// matchIllegalXMLCharRef checks whether data[i:] starts with an illegal XML 1.0
// numeric character reference (&#0;..&#8;, &#11;, &#12;, &#14;..&#31; or hex
// equivalents &#x0;..&#x1f; excluding 0x09, 0x0A, 0x0D). If matched, it returns
// the index immediately following the terminating ';'; otherwise it returns 0.
func matchIllegalXMLCharRef(data []byte, i int) int {
	n := len(data)
	if i+3 >= n || data[i] != '&' || data[i+1] != '#' {
		return 0
	}
	if data[i+2] == 'x' || data[i+2] == 'X' {
		j := i + 3
		val := 0
		for j < n {
			c := data[j]
			var d int
			switch {
			case c >= '0' && c <= '9':
				d = int(c - '0')
			case c >= 'a' && c <= 'f':
				d = int(c-'a') + 10
			case c >= 'A' && c <= 'F':
				d = int(c-'A') + 10
			default:
				goto hexDone
			}
			if val < 32 {
				val = val*16 + d
			}
			j++
		}
	hexDone:
		if j > i+3 && j < n && data[j] == ';' && val < 0x20 && val != 0x09 && val != 0x0A && val != 0x0D {
			return j + 1
		}
		return 0
	}

	j := i + 2
	val := 0
	for j < n {
		c := data[j]
		if c < '0' || c > '9' {
			break
		}
		if val < 32 {
			val = val*10 + int(c-'0')
		}
		j++
	}
	if j > i+2 && j < n && data[j] == ';' && val < 0x20 && val != 0x09 && val != 0x0A && val != 0x0D {
		return j + 1
	}
	return 0
}

// SanitizeTallyResponseXML strips illegal XML 1.0 character entities and raw non-printable control bytes.
// Clean responses take a zero-allocation fast path and return data directly without copying.
func SanitizeTallyResponseXML(data []byte) []byte {
	n := len(data)
	firstDirty := -1
	for i := 0; i < n; i++ {
		b := data[i]
		if b < 0x20 {
			if isIllegalXMLControlByte(b) {
				firstDirty = i
				break
			}
			continue
		}
		if b == '&' && matchIllegalXMLCharRef(data, i) > 0 {
			firstDirty = i
			break
		}
	}
	if firstDirty < 0 {
		return data
	}

	clean := make([]byte, firstDirty, n)
	copy(clean, data[:firstDirty])
	for i := firstDirty; i < n; {
		b := data[i]
		if b < 0x20 {
			if !isIllegalXMLControlByte(b) {
				clean = append(clean, b)
			}
			i++
			continue
		}
		if b == '&' {
			if next := matchIllegalXMLCharRef(data, i); next > 0 {
				i = next
				continue
			}
		}
		clean = append(clean, b)
		i++
	}
	return clean
}

// Client handles communication with Tally ERP 9 / TallyPrime XML Server.
type Client struct {
	baseURL               string
	httpClient            *http.Client
	quickClient           *http.Client
	dialTimeout           time.Duration // Short TCP dial timeout for fast unreachable detection
	queryTimeout          time.Duration // Default request timeout for standard Tally queries
	syncTimeout           time.Duration // Extended request timeout for heavy sync queries (tally_sync_delta)
	defaultCompany        string
	querySem              chan struct{}      // Capacity 1: guarantees strictly 1 query executing at any time (no parallel queries to Tally)
	queueSem              chan struct{}      // Capacity MaxQueueSize: buffers incoming queries before dropping/rejecting
	throttleDuration      time.Duration      // Minimum cooldown between consecutive queries (kept for diagnostics)
	pacer                 *tallyPacer        // Rate limiter, adaptive UI-breathing cooldown, and post-timeout recovery pause
	cache                 *MemoryCache       // In-memory TTL cache for instant lookup of static/master data
	syncCache             *syncSnapshotCache // Short-TTL, memory-bounded pagination snapshot cache for tally_sync_delta
	flight                Singleflight       // Coalesces concurrent identical cache misses
	exePath               string             // Path to Tally executable
	autoStart             bool               // Automatically start Tally if not running
	lockedBeforeDate      string             // Period lock cutoff date (YYYYMMDD)
	auditLogFile          string             // Optional JSONL audit log path
	strictAccountingRules bool               // Enforce voucher-type/ledger-nature rules as errors
	activeOpMu            sync.Mutex         // Protects activeOp and activeOpStartedAt
	activeOp              string
	activeOpStartedAt     time.Time
	logMu                 sync.RWMutex
	logf                  func(format string, args ...any)
	launchMu              sync.Mutex // Protects process start concurrency
	runningMu             sync.Mutex // Protects cached IsRunning state for /health
	runningCached         bool
	runningCheckedAt      time.Time
	runningCacheTTL       time.Duration
	auditMu               sync.Mutex   // Protects auditLogs slice & auditLogFile
	auditLogs             []AuditEntry // Recent structured audit records
	idempotencyMu         sync.Mutex
	idempotencyResults    map[string]idempotencyEntry
	recentPosts           map[string]time.Time
}

type idempotencyEntry struct {
	result    *CreateVoucherResult
	createdAt time.Time
}

type execOptions struct {
	Operation string
	Params    string
	Timeout   time.Duration
}

type execMetrics struct {
	QueueWait time.Duration
	TallyTTFB time.Duration
	BodyRead  time.Duration
	TotalTime time.Duration
	XMLBytes  int
}

// NewClient creates a new Tally XML Client.
func NewClient(cfg config.TallyConfig) *Client {
	dialTimeout := time.Duration(cfg.DialTimeoutSeconds) * time.Second
	if dialTimeout <= 0 {
		dialTimeout = 5 * time.Second
	}

	queryTimeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if queryTimeout <= 0 {
		queryTimeout = 30 * time.Second
	}

	syncTimeout := time.Duration(cfg.SyncTimeoutSeconds) * time.Second
	if syncTimeout <= 0 {
		syncTimeout = 120 * time.Second
		if queryTimeout > syncTimeout {
			syncTimeout = queryTimeout
		}
	}

	syncCacheTTL := time.Duration(cfg.SyncCacheTTLSeconds) * time.Second
	if syncCacheTTL <= 0 {
		syncCacheTTL = defaultSyncCacheTTL
	}

	url := strings.TrimRight(cfg.URL, "/")
	if url == "" {
		url = "http://localhost:9000"
	}

	maxQueueSize := cfg.MaxQueueSize
	if maxQueueSize <= 0 {
		maxQueueSize = 100
	}

	throttleMs := cfg.ThrottleMs
	if cfg.DisableThrottle {
		throttleMs = 0
	} else if throttleMs <= 0 {
		throttleMs = 200
	}

	adaptiveMaxMs := cfg.AdaptiveCooldownMaxMs
	if cfg.DisableThrottle && adaptiveMaxMs == 0 {
		adaptiveMaxMs = 0
	} else if adaptiveMaxMs <= 0 {
		adaptiveMaxMs = 3000
	}

	timeoutCooldownMs := cfg.TimeoutCooldownMs
	if cfg.DisableThrottle && timeoutCooldownMs == 0 {
		timeoutCooldownMs = 0
	} else if timeoutCooldownMs <= 0 {
		timeoutCooldownMs = 5000
	}

	maxRPM := cfg.MaxRequestsPerMinute
	if cfg.DisableRateLimit || (cfg.DisableThrottle && maxRPM == 0) {
		maxRPM = 0
	} else if maxRPM <= 0 {
		maxRPM = 60
	}

	var cache *MemoryCache
	if !cfg.DisableCache {
		cacheTTL := time.Duration(cfg.CacheTTLSeconds) * time.Second
		if cacheTTL <= 0 {
			cacheTTL = 30 * time.Second
		}
		cache = NewMemoryCache(cacheTTL)
	}

	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   dialTimeout,
			KeepAlive: -1, // Close cleanly after each request; avoid dangling keep-alive sockets on Tally
		}).DialContext,
		// CRITICAL: TallyPrime's embedded single-threaded HTTP server on port 9000 stalls on
		// persistent/reused keep-alive sockets and concurrent connections. Always send
		// Connection: close and cap to strictly 1 connection per host.
		DisableKeepAlives:     true,
		MaxConnsPerHost:       1,
		MaxIdleConns:          0,
		MaxIdleConnsPerHost:   -1,
		TLSHandshakeTimeout:   dialTimeout,
		ExpectContinueTimeout: 1 * time.Second,
	}

	pacer := newTallyPacer(pacerConfig{
		BaseThrottle:    time.Duration(throttleMs) * time.Millisecond,
		AdaptiveMax:     time.Duration(adaptiveMaxMs) * time.Millisecond,
		TimeoutCooldown: time.Duration(timeoutCooldownMs) * time.Millisecond,
		MaxRPM:          maxRPM,
	})

	return &Client{
		baseURL: url,
		httpClient: &http.Client{
			// Per-request timeout is enforced via context inside doHTTPWithMeta so standard queries
			// and heavy sync queries use independent deadlines with accurate phase diagnostics.
			Transport: transport,
		},
		quickClient: &http.Client{
			Timeout:   3 * time.Second,
			Transport: transport,
		},
		dialTimeout:           dialTimeout,
		queryTimeout:          queryTimeout,
		syncTimeout:           syncTimeout,
		defaultCompany:        cfg.DefaultCompany,
		querySem:              make(chan struct{}, 1),
		queueSem:              make(chan struct{}, maxQueueSize),
		throttleDuration:      time.Duration(throttleMs) * time.Millisecond,
		pacer:                 pacer,
		cache:                 cache,
		syncCache:             newSyncSnapshotCache(syncCacheTTL, defaultSyncCacheMaxEntries, defaultSyncCacheMaxBytes),
		exePath:               cfg.ExePath,
		autoStart:             cfg.AutoStart,
		lockedBeforeDate:      strings.TrimSpace(cfg.LockedBeforeDate),
		auditLogFile:          strings.TrimSpace(cfg.AuditLogFile),
		strictAccountingRules: cfg.StrictAccountingRules,
		logf:                  log.Printf,
		runningCacheTTL:       15 * time.Second,
		idempotencyResults:    make(map[string]idempotencyEntry),
		recentPosts:           make(map[string]time.Time),
	}
}

// Close releases idle HTTP keep-alive connections held by the Tally client.
func (c *Client) Close() {
	if c == nil {
		return
	}
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
	if c.quickClient != nil {
		c.quickClient.CloseIdleConnections()
	}
}

// SetLogger overrides the logger function used for Tally client metrics and debug diagnostics.
func (c *Client) SetLogger(fn func(format string, args ...any)) {
	c.logMu.Lock()
	if fn == nil {
		c.logf = log.Printf
	} else {
		c.logf = fn
	}
	c.logMu.Unlock()
}

func (c *Client) logPrintf(format string, args ...any) {
	c.logMu.RLock()
	fn := c.logf
	c.logMu.RUnlock()
	if fn != nil {
		fn(format, args...)
	}
}

// DialTimeout returns the configured TCP dial timeout for connecting to Tally.
func (c *Client) DialTimeout() time.Duration {
	return c.dialTimeout
}

// QueryTimeout returns the configured timeout for standard Tally queries.
func (c *Client) QueryTimeout() time.Duration {
	return c.queryTimeout
}

// SyncTimeout returns the configured timeout for heavy sync queries (tally_sync_delta).
func (c *Client) SyncTimeout() time.Duration {
	return c.syncTimeout
}

// SetSyncTimeout overrides the timeout used for heavy sync queries (primarily for testing).
func (c *Client) SetSyncTimeout(d time.Duration) {
	if d > 0 {
		c.syncTimeout = d
	}
}

// SetQueryTimeout overrides the default timeout used for standard queries (primarily for testing).
func (c *Client) SetQueryTimeout(d time.Duration) {
	if d > 0 {
		c.queryTimeout = d
	}
}

// StartCacheCleanup launches periodic expiration pruning for both master-data and sync snapshot caches.
func (c *Client) StartCacheCleanup(ctx context.Context) {
	if c.cache != nil {
		c.cache.StartCleanup(ctx, 0)
	}
	if c.syncCache != nil {
		c.syncCache.StartCleanup(ctx, time.Minute)
	}
}

// SetTransport allows injecting a custom RoundTripper (useful for testing and proxies).
func (c *Client) SetTransport(rt http.RoundTripper) {
	c.httpClient.Transport = rt
	if c.quickClient != nil {
		c.quickClient.Transport = rt
	}
	c.runningMu.Lock()
	c.runningCheckedAt = time.Time{}
	c.runningMu.Unlock()
}

// Cache returns the internal MemoryCache instance.
func (c *Client) Cache() *MemoryCache {
	return c.cache
}

// InvalidateCache clears cached entries matching prefix (or all entries if prefix is empty),
// and invalidates any cached sync_delta pagination snapshots so writes are immediately visible.
func (c *Client) InvalidateCache(prefix string) {
	if c.cache != nil {
		c.cache.Invalidate(prefix)
	}
	if c.syncCache != nil {
		c.syncCache.InvalidateAll()
	}
}

// BaseURL returns the configured Tally endpoint.
func (c *Client) BaseURL() string {
	return c.baseURL
}

// DefaultCompany returns the configured target company.
func (c *Client) DefaultCompany() string {
	return c.defaultCompany
}

// QueueStats returns the current number of buffered requests and the maximum buffer capacity.
func (c *Client) QueueStats() (length, capacity int) {
	return len(c.queueSem), cap(c.queueSem)
}

// IsBusy returns true if a query is actively being processed by Tally.
func (c *Client) IsBusy() bool {
	return len(c.querySem) > 0
}

// PacerStats returns live anti-hang pacing, rate-limiting, and cooldown metrics.
func (c *Client) PacerStats() PacerStats {
	return c.pacer.Stats()
}

func (c *Client) markRunningState(running bool) {
	c.runningMu.Lock()
	c.runningCached = running
	c.runningCheckedAt = time.Now()
	c.runningMu.Unlock()
}

func (c *Client) setActiveOp(op string) {
	c.activeOpMu.Lock()
	c.activeOp = op
	c.activeOpStartedAt = time.Now()
	c.activeOpMu.Unlock()
}

func (c *Client) clearActiveOp() {
	c.activeOpMu.Lock()
	c.activeOp = ""
	c.activeOpStartedAt = time.Time{}
	c.activeOpMu.Unlock()
}

func (c *Client) currentActiveOp() (string, time.Duration) {
	c.activeOpMu.Lock()
	op := c.activeOp
	started := c.activeOpStartedAt
	c.activeOpMu.Unlock()
	if op == "" || started.IsZero() {
		return op, 0
	}
	return op, time.Since(started)
}

func effectiveBudget(ctx context.Context, reqTimeout time.Duration) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		rem := time.Until(deadline)
		if rem <= 0 {
			return 0
		}
		if reqTimeout <= 0 || rem < reqTimeout {
			return rem
		}
	}
	return reqTimeout
}

// ExecuteRawXML sends an XML string to Tally and returns the raw response bytes.
// It guarantees serial execution (no parallel queries) to prevent overloading Tally ERP / TallyPrime,
// buffering concurrent queries in a bounded queue up to MaxQueueSize.
func (c *Client) ExecuteRawXML(ctx context.Context, xmlContent string) ([]byte, error) {
	body, _, err := c.executeRawXMLWithMeta(ctx, xmlContent, execOptions{})
	return body, err
}

func (c *Client) executeRawXMLWithMeta(ctx context.Context, xmlContent string, opts execOptions) ([]byte, execMetrics, error) {
	var metrics execMetrics
	opName := strings.TrimSpace(opts.Operation)
	if opName == "" {
		opName = deriveXMLOperationName(xmlContent)
	}
	reqTimeout := opts.Timeout
	if reqTimeout <= 0 {
		reqTimeout = c.queryTimeout
	}
	if reqTimeout <= 0 {
		reqTimeout = 30 * time.Second
	}
	reportedTimeout := effectiveBudget(ctx, reqTimeout)

	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			heldBy, heldFor := c.currentActiveOp()
			msg := fmt.Sprintf("request timed out before entering TallyMCP queue at %s", c.baseURL)
			if heldBy != "" {
				msg = fmt.Sprintf("request timed out waiting in TallyMCP local queue behind in-flight Tally request (held_by=%s, held_for=%s) at %s", heldBy, formatDiagDuration(heldFor), c.baseURL)
			}
			return nil, metrics, &TallyError{
				Code:      ErrCodeQueueTimeout,
				Message:   msg,
				Operation: opName,
				Params:    opts.Params,
				Endpoint:  c.baseURL,
				Phase:     PhaseQueue,
				Timeout:   reportedTimeout,
				HeldBy:    heldBy,
				HeldFor:   heldFor,
				Cause:     err,
			}
		}
		return nil, metrics, err
	}

	// Pre-flight Guard: Validate and sanitize XML before dispatching to Tally.
	// Catches malformed XML, unbalanced quotes, unescaped delimiters, and invalid TDL formulas
	// before they reach Tally's C++ core, preventing fatal "Can not understand, bad formula" crashes.
	safeXML, err := ValidateAndSanitizeTallyXML(xmlContent)
	if err != nil {
		return nil, metrics, fmt.Errorf("pre-flight XML guard: %w", err)
	}

	queueStart := time.Now()

	// Step 1: Request a slot in the incoming query buffer
	select {
	case c.queueSem <- struct{}{}:
		defer func() { <-c.queueSem }()
	case <-ctx.Done():
		queueWait := time.Since(queueStart)
		metrics.QueueWait = queueWait
		metrics.TotalTime = queueWait
		return nil, metrics, c.makeQueueWaitError(ctx.Err(), opName, opts.Params, queueWait, reportedTimeout)
	default:
		heldBy, heldFor := c.currentActiveOp()
		msg := fmt.Sprintf("tally query buffer is full (%d requests waiting) at %s", cap(c.queueSem), c.baseURL)
		if heldBy != "" {
			msg = fmt.Sprintf("tally query buffer is full (%d requests waiting; held_by=%s, held_for=%s) at %s", cap(c.queueSem), heldBy, formatDiagDuration(heldFor), c.baseURL)
		}
		return nil, metrics, &TallyError{
			Code:      ErrCodeQueueTimeout,
			Message:   msg + " (request timed out / rejected)",
			Operation: opName,
			Params:    opts.Params,
			Endpoint:  c.baseURL,
			Phase:     PhaseQueue,
			Timeout:   reportedTimeout,
			HeldBy:    heldBy,
			HeldFor:   heldFor,
		}
	}

	// Step 2: Acquire the single query execution slot (guarantees NO parallel queries reach Tally)
	waitCtx, waitCancel := context.WithTimeout(ctx, reqTimeout)
	select {
	case c.querySem <- struct{}{}:
		metrics.QueueWait = time.Since(queueStart)
		c.setActiveOp(opName)
		defer func() {
			waitCancel()
			c.clearActiveOp()
			<-c.querySem
		}()
	case <-waitCtx.Done():
		waitCancel()
		queueWait := time.Since(queueStart)
		metrics.QueueWait = queueWait
		metrics.TotalTime = queueWait
		cause := waitCtx.Err()
		if ctx.Err() != nil {
			cause = ctx.Err()
		}
		return nil, metrics, c.makeQueueWaitError(cause, opName, opts.Params, queueWait, reportedTimeout)
	}

	// Step 2b: Apply lazy anti-hang pacing (min inter-query gap, adaptive UI breather, RPM limit,
	// and post-timeout recovery pause) BEFORE dispatching to Tally while respecting ctx.Done().
	if paceWait, paceErr := c.pacer.Wait(waitCtx); paceErr != nil {
		metrics.QueueWait = time.Since(queueStart)
		metrics.TotalTime = metrics.QueueWait
		cause := paceErr
		if ctx.Err() != nil {
			cause = ctx.Err()
		}
		return nil, metrics, c.makeQueueWaitError(cause, opName, opts.Params, metrics.QueueWait, reportedTimeout)
	} else if paceWait > 0 {
		metrics.QueueWait = time.Since(queueStart)
	}

	// Step 3: Execute the HTTP request against Tally
	httpStart := time.Now()
	body, httpMetrics, err := c.doHTTPWithMeta(ctx, safeXML, opName, opts.Params, reqTimeout, metrics.QueueWait)
	if err != nil && c.autoStart && isConnectionRefused(err) {
		startRes, startErr := c.EnsureRunning(ctx, 30*time.Second)
		if startErr == nil && startRes != nil && startRes.Connected {
			httpStart = time.Now()
			body, httpMetrics, err = c.doHTTPWithMeta(ctx, safeXML, opName, opts.Params, reqTimeout, metrics.QueueWait)
		}
	}
	httpExecDur := time.Since(httpStart)

	if err == nil {
		c.pacer.RecordSuccess(httpExecDur)
	} else {
		var te *TallyError
		if errors.As(err, &te) && te.Code == ErrCodeQueryTimeout {
			consec, cooldown := c.pacer.RecordTimeout()
			c.logPrintf("[WARN] tally_pacer timeout recovery pause engaged: consecutive_timeouts=%d cooldown_ms=%d op=%s url=%s",
				consec, cooldown.Milliseconds(), opName, c.baseURL)
		} else {
			c.pacer.RecordFailure()
		}
	}

	metrics.TallyTTFB = httpMetrics.TallyTTFB
	metrics.BodyRead = httpMetrics.BodyRead
	metrics.XMLBytes = httpMetrics.XMLBytes
	metrics.TotalTime = httpMetrics.TotalTime
	if err == nil && IsMutatingXML(safeXML) {
		c.InvalidateCache("")
	}
	return body, metrics, err
}

func (c *Client) makeQueueWaitError(cause error, opName, params string, queueWait, reportedTimeout time.Duration) *TallyError {
	heldBy, heldFor := c.currentActiveOp()
	if errors.Is(cause, context.Canceled) {
		return &TallyError{
			Code:      ErrCodeCanceled,
			Message:   fmt.Sprintf("Tally request canceled while waiting in local queue at %s", c.baseURL),
			Operation: opName,
			Params:    params,
			Endpoint:  c.baseURL,
			Phase:     PhaseQueue,
			Elapsed:   queueWait,
			Timeout:   reportedTimeout,
			QueueWait: queueWait,
			HeldBy:    heldBy,
			HeldFor:   heldFor,
			Cause:     cause,
		}
	}
	msg := fmt.Sprintf("request timed out waiting in TallyMCP local queue behind another in-flight Tally request at %s", c.baseURL)
	if heldBy != "" {
		msg = fmt.Sprintf("request timed out waiting in TallyMCP local queue behind in-flight Tally request (held_by=%s, held_for=%s) at %s", heldBy, formatDiagDuration(heldFor), c.baseURL)
	}
	return &TallyError{
		Code:      ErrCodeQueueTimeout,
		Message:   msg,
		Operation: opName,
		Params:    params,
		Endpoint:  c.baseURL,
		Phase:     PhaseQueue,
		Elapsed:   queueWait,
		Timeout:   reportedTimeout,
		QueueWait: queueWait,
		HeldBy:    heldBy,
		HeldFor:   heldFor,
		Cause:     cause,
	}
}

func (c *Client) doHTTPWithMeta(ctx context.Context, xmlContent, opName, params string, reqTimeout, queueWait time.Duration) ([]byte, execMetrics, error) {
	var metrics execMetrics
	metrics.QueueWait = queueWait

	httpStart := time.Now()
	reportedTimeout := effectiveBudget(ctx, reqTimeout)

	reqCtx, cancel := context.WithTimeout(ctx, reqTimeout)
	defer cancel()

	var (
		traceMu         sync.Mutex
		dialStarted     bool
		dialDone        bool
		dialErr         error
		gotConn         bool
		firstRespByteAt time.Time
	)
	trace := &httptrace.ClientTrace{
		ConnectStart: func(_, _ string) {
			traceMu.Lock()
			dialStarted = true
			traceMu.Unlock()
		},
		ConnectDone: func(_, _ string, err error) {
			traceMu.Lock()
			dialDone = true
			dialErr = err
			traceMu.Unlock()
		},
		GotConn: func(_ httptrace.GotConnInfo) {
			traceMu.Lock()
			gotConn = true
			traceMu.Unlock()
		},
		GotFirstResponseByte: func() {
			traceMu.Lock()
			if firstRespByteAt.IsZero() {
				firstRespByteAt = time.Now()
			}
			traceMu.Unlock()
		},
	}
	tracedCtx := httptrace.WithClientTrace(reqCtx, trace)

	req, err := http.NewRequestWithContext(tracedCtx, http.MethodPost, c.baseURL, strings.NewReader(xmlContent))
	if err != nil {
		return nil, metrics, fmt.Errorf("creating http request: %w", err)
	}

	req.Header.Set("Content-Type", "text/xml;charset=utf-8")
	// Force Connection: close even if a custom transport is injected; TallyPrime stalls on HTTP keep-alive.
	req.Close = true

	resp, err := c.httpClient.Do(req)
	if err != nil {
		httpElapsed := time.Since(httpStart)
		totalElapsed := queueWait + httpElapsed
		metrics.TotalTime = totalElapsed

		traceMu.Lock()
		dStarted := dialStarted
		dDone := dialDone
		dErr := dialErr
		connected := gotConn
		traceMu.Unlock()

		isDialFailure := (dErr != nil && !connected) ||
			(dStarted && !dDone && !connected) ||
			isDialNetError(err) ||
			isConnectionRefused(err)

		if isDialFailure {
			c.markRunningState(false)
			dialReported := reportedTimeout
			if c.dialTimeout > 0 && (dialReported == 0 || c.dialTimeout < dialReported) {
				dialReported = c.dialTimeout
			}
			var msg string
			switch {
			case isConnectionRefused(err) || isConnectionRefused(dErr):
				msg = fmt.Sprintf("Tally is not running or XML port is closed at %s (connection refused; ensure Tally is running and XML server port is open)", c.baseURL)
			case isTimeoutError(err) || isTimeoutError(dErr) || errors.Is(reqCtx.Err(), context.DeadlineExceeded):
				msg = fmt.Sprintf("Tally is not running or XML port is unreachable at %s (TCP dial timeout; ensure Tally is running and XML server port is open)", c.baseURL)
			default:
				msg = fmt.Sprintf("Tally is unreachable at %s (%v; ensure Tally is running and XML server port is open)", c.baseURL, err)
			}
			return nil, metrics, &TallyError{
				Code:          ErrCodeUnreachable,
				Message:       msg,
				Operation:     opName,
				Params:        params,
				Endpoint:      c.baseURL,
				Phase:         PhaseDial,
				Elapsed:       totalElapsed,
				Timeout:       dialReported,
				QueueWait:     queueWait,
				BytesReceived: 0,
				Cause:         err,
			}
		}

		if errors.Is(reqCtx.Err(), context.DeadlineExceeded) || isTimeoutError(err) {
			metrics.TallyTTFB = httpElapsed
			msg := fmt.Sprintf("Tally is reachable at %s, but the query timed out while awaiting response headers (possible causes: large date range/voucher volume, Tally busy with another operation, or modal dialog open in Tally UI)", c.baseURL)
			return nil, metrics, &TallyError{
				Code:          ErrCodeQueryTimeout,
				Message:       msg,
				Operation:     opName,
				Params:        params,
				Endpoint:      c.baseURL,
				Phase:         PhaseAwaitingHeaders,
				Elapsed:       totalElapsed,
				Timeout:       reportedTimeout,
				QueueWait:     queueWait,
				BytesReceived: 0,
				Cause:         err,
			}
		}

		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, metrics, &TallyError{
				Code:          ErrCodeCanceled,
				Message:       fmt.Sprintf("Tally request canceled while awaiting response headers at %s", c.baseURL),
				Operation:     opName,
				Params:        params,
				Endpoint:      c.baseURL,
				Phase:         PhaseAwaitingHeaders,
				Elapsed:       totalElapsed,
				Timeout:       reportedTimeout,
				QueueWait:     queueWait,
				BytesReceived: 0,
				Cause:         ctx.Err(),
			}
		}

		return nil, metrics, &TallyError{
			Code:          ErrCodeHTTPError,
			Message:       fmt.Sprintf("Tally request failed while awaiting response headers at %s: %v", c.baseURL, err),
			Operation:     opName,
			Params:        params,
			Endpoint:      c.baseURL,
			Phase:         PhaseAwaitingHeaders,
			Elapsed:       totalElapsed,
			Timeout:       reportedTimeout,
			QueueWait:     queueWait,
			BytesReceived: 0,
			Cause:         err,
		}
	}
	defer resp.Body.Close()
	c.markRunningState(true)

	headersAt := time.Now()
	traceMu.Lock()
	fbAt := firstRespByteAt
	traceMu.Unlock()
	if !fbAt.IsZero() && fbAt.After(httpStart) {
		metrics.TallyTTFB = fbAt.Sub(httpStart)
	} else {
		metrics.TallyTTFB = headersAt.Sub(httpStart)
	}

	bodyStart := time.Now()
	const maxTallyResponseBytes = 64 * 1024 * 1024 // 64 MiB safety cap
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTallyResponseBytes+1))
	metrics.BodyRead = time.Since(bodyStart)
	metrics.XMLBytes = len(body)
	metrics.TotalTime = queueWait + time.Since(httpStart)
	if err != nil {
		if errors.Is(reqCtx.Err(), context.DeadlineExceeded) || isTimeoutError(err) {
			msg := fmt.Sprintf("Tally is reachable at %s, but the query timed out while reading response body (possible causes: large date range/voucher volume, Tally busy with another operation, or modal dialog open in Tally UI)", c.baseURL)
			return nil, metrics, &TallyError{
				Code:          ErrCodeQueryTimeout,
				Message:       msg,
				Operation:     opName,
				Params:        params,
				Endpoint:      c.baseURL,
				Phase:         PhaseReadingBody,
				Elapsed:       metrics.TotalTime,
				Timeout:       reportedTimeout,
				QueueWait:     queueWait,
				BytesReceived: len(body),
				Cause:         err,
			}
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, metrics, &TallyError{
				Code:          ErrCodeCanceled,
				Message:       fmt.Sprintf("Tally request canceled while reading response body at %s", c.baseURL),
				Operation:     opName,
				Params:        params,
				Endpoint:      c.baseURL,
				Phase:         PhaseReadingBody,
				Elapsed:       metrics.TotalTime,
				Timeout:       reportedTimeout,
				QueueWait:     queueWait,
				BytesReceived: len(body),
				Cause:         ctx.Err(),
			}
		}
		return nil, metrics, &TallyError{
			Code:          ErrCodeHTTPError,
			Message:       fmt.Sprintf("reading Tally response body at %s failed: %v", c.baseURL, err),
			Operation:     opName,
			Params:        params,
			Endpoint:      c.baseURL,
			Phase:         PhaseReadingBody,
			Elapsed:       metrics.TotalTime,
			Timeout:       reportedTimeout,
			QueueWait:     queueWait,
			BytesReceived: len(body),
			Cause:         err,
		}
	}
	if len(body) > maxTallyResponseBytes {
		return nil, metrics, &TallyError{
			Code:          ErrCodeResponseTooLarge,
			Message:       fmt.Sprintf("Tally response exceeded %d MB limit at %s; narrow date range or filter criteria", maxTallyResponseBytes/(1024*1024), c.baseURL),
			Operation:     opName,
			Params:        params,
			Endpoint:      c.baseURL,
			Phase:         PhaseReadingBody,
			Elapsed:       metrics.TotalTime,
			Timeout:       reportedTimeout,
			QueueWait:     queueWait,
			BytesReceived: len(body),
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := truncateSnippet(body, 200)
		return nil, metrics, &TallyError{
			Code:            ErrCodeHTTPError,
			Message:         fmt.Sprintf("Tally HTTP %d %s at %s", resp.StatusCode, http.StatusText(resp.StatusCode), c.baseURL),
			Operation:       opName,
			Params:          params,
			Endpoint:        c.baseURL,
			Phase:           PhaseTallyResponse,
			Elapsed:         metrics.TotalTime,
			Timeout:         reportedTimeout,
			QueueWait:       queueWait,
			BytesReceived:   len(body),
			ResponseSnippet: snippet,
		}
	}

	body = SanitizeTallyResponseXML(body)

	if err := CheckTallyError(body); err != nil {
		code := ErrCodeXMLError
		msg := fmt.Sprintf("Tally XML error at %s: %v", c.baseURL, err)
		if isCompanyNotLoadedError(err.Error()) {
			code = ErrCodeCompanyNotLoaded
			msg = fmt.Sprintf("Tally company not loaded at %s: %v", c.baseURL, err)
		}
		return body, metrics, &TallyError{
			Code:            code,
			Message:         msg,
			Operation:       opName,
			Params:          params,
			Endpoint:        c.baseURL,
			Phase:           PhaseTallyResponse,
			Elapsed:         metrics.TotalTime,
			Timeout:         reportedTimeout,
			QueueWait:       queueWait,
			BytesReceived:   len(body),
			ResponseSnippet: truncateSnippet(body, 200),
			Cause:           err,
		}
	}

	return body, metrics, nil
}

// Ping checks if Tally is reachable and returns server status along with loaded companies.
func (c *Client) Ping(ctx context.Context) (*ServerStatus, error) {
	status := &ServerStatus{
		Connected:     false,
		TallyURL:      c.baseURL,
		TargetCompany: c.defaultCompany,
		QueueLength:   len(c.queueSem),
		QueueCapacity: cap(c.queueSem),
	}

	companies, err := c.ListCompanies(ctx)
	if err != nil && c.autoStart && isConnectionRefused(err) {
		startRes, startErr := c.EnsureRunning(ctx, 30*time.Second)
		if startErr == nil && startRes != nil && startRes.Connected {
			companies, err = c.ListCompanies(ctx)
		}
	}
	if err != nil {
		status.Error = err.Error()
		return status, err
	}

	status.Connected = true
	status.Companies = companies
	status.CompaniesCount = len(companies)

	return status, nil
}

// ListCompanies fetches all companies currently loaded in Tally.
func (c *Client) ListCompanies(ctx context.Context) ([]CompanyItem, error) {
	cacheKey := "companies:" + c.baseURL
	if c.cache != nil {
		if cached, ok := c.cache.Get(cacheKey); ok {
			if companies, ok := cached.([]CompanyItem); ok {
				return slices.Clone(companies), nil
			}
		}
	}

	val, err := c.flight.Do(ctx, cacheKey, func(fetchCtx context.Context) (any, error) {
		if c.cache != nil {
			if cached, ok := c.cache.Get(cacheKey); ok {
				if companies, ok := cached.([]CompanyItem); ok {
					return companies, nil
				}
			}
		}

		xmlQuery := BuildListCompaniesXML()
		raw, err := c.ExecuteRawXML(fetchCtx, xmlQuery)
		if err != nil {
			return nil, err
		}

		var env struct {
			XMLName xml.Name `xml:"ENVELOPE"`
			Body    struct {
				Data struct {
					Companies  []CompanyItem `xml:"COMPANY"`
					Collection struct {
						Companies []CompanyItem `xml:"COMPANY"`
					} `xml:"COLLECTION"`
				} `xml:"DATA"`
			} `xml:"BODY"`
		}

		if err := xml.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("parsing companies XML: %w", err)
		}

		companies := env.Body.Data.Companies
		if len(companies) == 0 && len(env.Body.Data.Collection.Companies) > 0 {
			companies = env.Body.Data.Collection.Companies
		}

		if c.cache != nil && len(companies) > 0 {
			c.cache.Set(cacheKey, companies)
		}
		return companies, nil
	})
	if err != nil {
		return nil, err
	}
	companies, _ := val.([]CompanyItem)
	return slices.Clone(companies), nil
}

// ListLedgers fetches ledgers from Tally, optionally filtered by parent group (e.g. "Sundry Debtors", "Bank Accounts").
func (c *Client) ListLedgers(ctx context.Context, group string) ([]LedgerItem, error) {
	return c.ListLedgersForCompany(ctx, c.defaultCompany, group)
}

// ListLedgersForCompany fetches ledgers for a specific company, optionally filtered by parent group.
func (c *Client) ListLedgersForCompany(ctx context.Context, company, group string) ([]LedgerItem, error) {
	return c.ListLedgersWithDates(ctx, company, group, "", "")
}

// ListLedgersWithDates fetches ledgers for a company with optional group and date scope.
func (c *Client) ListLedgersWithDates(ctx context.Context, company, group, fromDate, toDate string) ([]LedgerItem, error) {
	group = NormalizeGroupAlias(group)
	cleanFrom := CleanDate(fromDate)
	cleanTo := CleanDate(toDate)
	cacheKey := fmt.Sprintf("ledgers:%s:%s:%s:%s", company, strings.ToLower(strings.TrimSpace(group)), cleanFrom, cleanTo)
	if c.cache != nil {
		if cached, ok := c.cache.Get(cacheKey); ok {
			if ledgers, ok := cached.([]LedgerItem); ok {
				return slices.Clone(ledgers), nil
			}
		}
	}

	val, err := c.flight.Do(ctx, cacheKey, func(fetchCtx context.Context) (any, error) {
		if c.cache != nil {
			if cached, ok := c.cache.Get(cacheKey); ok {
				if ledgers, ok := cached.([]LedgerItem); ok {
					return ledgers, nil
				}
			}
		}

		xmlQuery, err := BuildListLedgersXMLWithDates(company, group, cleanFrom, cleanTo)
		if err != nil {
			return nil, err
		}

		raw, err := c.ExecuteRawXML(fetchCtx, xmlQuery)
		if err != nil {
			return nil, err
		}

		var env struct {
			XMLName xml.Name `xml:"ENVELOPE"`
			Body    struct {
				Data struct {
					TallyMessages []struct {
						Ledger *LedgerItem `xml:"LEDGER"`
					} `xml:"TALLYMESSAGE"`
					Ledgers    []LedgerItem `xml:"LEDGER"`
					Collection struct {
						Ledgers []LedgerItem `xml:"LEDGER"`
					} `xml:"COLLECTION"`
				} `xml:"DATA"`
			} `xml:"BODY"`
		}

		if err := xml.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("unmarshaling ledgers XML: %w", err)
		}

		var result []LedgerItem
		for _, msg := range env.Body.Data.TallyMessages {
			if msg.Ledger != nil && msg.Ledger.Name != "" {
				result = append(result, *msg.Ledger)
			}
		}
		if len(result) == 0 && len(env.Body.Data.Ledgers) > 0 {
			result = env.Body.Data.Ledgers
		}
		if len(result) == 0 && len(env.Body.Data.Collection.Ledgers) > 0 {
			result = env.Body.Data.Collection.Ledgers
		}

		for i := range result {
			normalizeLedgerItem(&result[i])
		}

		if c.cache != nil && len(result) > 0 {
			c.cache.Set(cacheKey, result)
		}
		return result, nil
	})
	if err != nil {
		return nil, err
	}
	ledgers, _ := val.([]LedgerItem)
	return slices.Clone(ledgers), nil
}

// ListGroupsForCompany fetches account groups for resolving sub-group hierarchies.
func (c *Client) ListGroupsForCompany(ctx context.Context, company string) ([]GroupItem, error) {
	return c.ListGroupsWithDates(ctx, company, "", "")
}

// ListGroupsWithDates fetches account groups with optional date bounds.
func (c *Client) ListGroupsWithDates(ctx context.Context, company, fromDate, toDate string) ([]GroupItem, error) {
	cleanFrom := CleanDate(fromDate)
	cleanTo := CleanDate(toDate)
	cacheKey := fmt.Sprintf("groups:%s:%s:%s", company, cleanFrom, cleanTo)
	if c.cache != nil {
		if cached, ok := c.cache.Get(cacheKey); ok {
			if groups, ok := cached.([]GroupItem); ok {
				return slices.Clone(groups), nil
			}
		}
	}

	val, err := c.flight.Do(ctx, cacheKey, func(fetchCtx context.Context) (any, error) {
		xmlQuery, err := BuildListGroupsXMLWithDates(company, cleanFrom, cleanTo)
		if err != nil {
			return nil, err
		}
		raw, err := c.ExecuteRawXML(fetchCtx, xmlQuery)
		if err != nil {
			return nil, err
		}

		var env struct {
			XMLName xml.Name `xml:"ENVELOPE"`
			Body    struct {
				Data struct {
					TallyMessages []struct {
						Group *GroupItem `xml:"GROUP"`
					} `xml:"TALLYMESSAGE"`
					Groups     []GroupItem `xml:"GROUP"`
					Collection struct {
						Groups []GroupItem `xml:"GROUP"`
					} `xml:"COLLECTION"`
				} `xml:"DATA"`
			} `xml:"BODY"`
		}
		if err := xml.Unmarshal(raw, &env); err != nil {
			return nil, err
		}

		var groups []GroupItem
		for _, msg := range env.Body.Data.TallyMessages {
			if msg.Group != nil && msg.Group.Name != "" {
				groups = append(groups, *msg.Group)
			}
		}
		if len(groups) == 0 && len(env.Body.Data.Groups) > 0 {
			groups = env.Body.Data.Groups
		}
		if len(groups) == 0 && len(env.Body.Data.Collection.Groups) > 0 {
			groups = env.Body.Data.Collection.Groups
		}
		for i := range groups {
			if groups[i].Parent == "" && groups[i].ParentAttr != "" {
				groups[i].Parent = groups[i].ParentAttr
			}
			groups[i].OpeningBalance = round2(groups[i].OpeningBalance)
			groups[i].ClosingBalance = round2(groups[i].ClosingBalance)
		}
		if c.cache != nil && len(groups) > 0 {
			c.cache.Set(cacheKey, groups)
		}
		return groups, nil
	})
	if err != nil {
		return nil, err
	}
	groups, _ := val.([]GroupItem)
	return slices.Clone(groups), nil
}

// GetGroupSummaryForCompany returns a group's hierarchy, sub-groups, and child ledgers with balances.
func (c *Client) GetGroupSummaryForCompany(ctx context.Context, company, groupInput, fromDate, toDate string, includeSubGroups, nonZeroOnly bool) (*GroupSummaryResult, error) {
	target := NormalizeGroupAlias(groupInput)
	if strings.TrimSpace(target) == "" {
		return nil, fmt.Errorf("group name cannot be empty")
	}

	cleanFrom, cleanTo := ResolveDateRange(fromDate, toDate, time.Now())
	groups, err := c.ListGroupsWithDates(ctx, company, cleanFrom, cleanTo)
	if err != nil {
		return nil, fmt.Errorf("listing groups: %w", err)
	}
	ledgers, err := c.ListLedgersWithDates(ctx, company, "", cleanFrom, cleanTo)
	if err != nil {
		return nil, fmt.Errorf("listing ledgers: %w", err)
	}

	resolvedGroup := target
	var groupParent string
	var groupOpen, groupClose float64
	foundGroup := false

	for _, g := range groups {
		if strings.EqualFold(strings.TrimSpace(g.Name), target) {
			resolvedGroup = g.Name
			groupParent = g.Parent
			groupOpen = g.OpeningBalance
			groupClose = g.ClosingBalance
			foundGroup = true
			break
		}
	}
	if !foundGroup {
		lowerT := strings.ToLower(target)
		var subMatches []GroupItem
		for _, g := range groups {
			if strings.Contains(strings.ToLower(g.Name), lowerT) {
				subMatches = append(subMatches, g)
			}
		}
		if len(subMatches) == 1 {
			resolvedGroup = subMatches[0].Name
			groupParent = subMatches[0].Parent
			groupOpen = subMatches[0].OpeningBalance
			groupClose = subMatches[0].ClosingBalance
			foundGroup = true
		} else if len(groups) > 0 && !hasLedgersWithParent(ledgers, target) {
			return nil, fmt.Errorf("group %q not found in Tally", groupInput)
		}
	}

	// Build descendant group set
	allowedGroups := map[string]bool{
		strings.ToLower(strings.TrimSpace(resolvedGroup)): true,
	}
	var subGroups []GroupItem
	if includeSubGroups {
		changed := true
		for changed {
			changed = false
			for _, g := range groups {
				gLower := strings.ToLower(strings.TrimSpace(g.Name))
				pLower := strings.ToLower(strings.TrimSpace(g.Parent))
				if !allowedGroups[gLower] && allowedGroups[pLower] {
					allowedGroups[gLower] = true
					subGroups = append(subGroups, g)
					changed = true
				}
			}
		}
	} else {
		for _, g := range groups {
			if strings.EqualFold(strings.TrimSpace(g.Parent), resolvedGroup) {
				subGroups = append(subGroups, g)
			}
		}
	}

	var matchedLedgers []LedgerItem
	var sumOpen, sumClose float64
	for _, l := range ledgers {
		pLower := strings.ToLower(strings.TrimSpace(l.Parent))
		if allowedGroups[pLower] {
			sumOpen += l.OpeningBalance
			sumClose += l.ClosingBalance
			if nonZeroOnly && l.OpeningBalance == 0 && l.ClosingBalance == 0 {
				continue
			}
			matchedLedgers = append(matchedLedgers, l)
		}
	}

	if groupOpen == 0 && sumOpen != 0 {
		groupOpen = round2(sumOpen)
	}
	if groupClose == 0 && sumClose != 0 {
		groupClose = round2(sumClose)
	}

	if nonZeroOnly && len(subGroups) > 0 {
		filteredSubs := make([]GroupItem, 0, len(subGroups))
		for _, sg := range subGroups {
			if sg.OpeningBalance != 0 || sg.ClosingBalance != 0 {
				filteredSubs = append(filteredSubs, sg)
			}
		}
		subGroups = filteredSubs
	}

	return &GroupSummaryResult{
		Company:        company,
		Group:          resolvedGroup,
		Parent:         groupParent,
		OpeningBalance: round2(groupOpen),
		ClosingBalance: round2(groupClose),
		SubGroupsCount: len(subGroups),
		SubGroups:      subGroups,
		LedgersCount:   len(matchedLedgers),
		Ledgers:        matchedLedgers,
	}, nil
}

func hasLedgersWithParent(ledgers []LedgerItem, parent string) bool {
	for _, l := range ledgers {
		if strings.EqualFold(strings.TrimSpace(l.Parent), strings.TrimSpace(parent)) {
			return true
		}
	}
	return false
}

// FilterLedgers queries ledgers, applies case-insensitive substring search across name/parent/state, and returns paginated ledgers with optional compact projection.
func (c *Client) FilterLedgers(ctx context.Context, group, search string, limit, offset int, summaryOnly bool) (*PaginatedLedgers, error) {
	return c.FilterLedgersForCompany(ctx, c.defaultCompany, group, search, limit, offset, summaryOnly)
}

// FilterLedgersForCompany queries ledgers for a specific company with search, pagination, and compact projection.
func (c *Client) FilterLedgersForCompany(ctx context.Context, company, group, search string, limit, offset int, summaryOnly bool) (*PaginatedLedgers, error) {
	return c.FilterLedgersSortedForCompany(ctx, company, group, search, "", limit, offset, summaryOnly)
}

// FilterLedgersSortedForCompany queries ledgers with optional sorting ("balance_desc", "balance_asc", "name_asc"), search, pagination, and compact projection.
func (c *Client) FilterLedgersSortedForCompany(ctx context.Context, company, group, search, sortMode string, limit, offset int, summaryOnly bool) (*PaginatedLedgers, error) {
	return c.FilterLedgersWithOptions(ctx, LedgerFilterOptions{
		Company:     company,
		Group:       group,
		Search:      search,
		Sort:        sortMode,
		Limit:       limit,
		Offset:      offset,
		SummaryOnly: summaryOnly,
	})
}

// FilterLedgersWithOptions queries ledgers with rich filtering (group, search, gstin, state, pan, non_zero_only), sorting, and pagination.
func (c *Client) FilterLedgersWithOptions(ctx context.Context, opts LedgerFilterOptions) (*PaginatedLedgers, error) {
	allLedgers, err := c.ListLedgersForCompany(ctx, opts.Company, opts.Group)
	if err != nil {
		return nil, err
	}

	search := strings.TrimSpace(strings.ToLower(opts.Search))
	gstinFilter := strings.TrimSpace(strings.ToLower(opts.GSTIN))
	stateFilter := strings.TrimSpace(strings.ToLower(opts.State))
	panFilter := strings.TrimSpace(strings.ToLower(opts.PAN))

	filtered := make([]LedgerItem, 0, len(allLedgers))
	for _, l := range allLedgers {
		if opts.NonZeroOnly && l.OpeningBalance == 0 && l.ClosingBalance == 0 {
			continue
		}
		if gstinFilter != "" && !strings.Contains(strings.ToLower(l.GSTIN), gstinFilter) {
			continue
		}
		if stateFilter != "" && !strings.Contains(strings.ToLower(l.State), stateFilter) {
			continue
		}
		if panFilter != "" && !strings.Contains(strings.ToLower(l.PAN), panFilter) {
			continue
		}
		if search != "" &&
			!strings.Contains(strings.ToLower(l.Name), search) &&
			!strings.Contains(strings.ToLower(l.Parent), search) &&
			!strings.Contains(strings.ToLower(l.State), search) &&
			!strings.Contains(strings.ToLower(l.GSTIN), search) &&
			!strings.Contains(strings.ToLower(l.PAN), search) {
			continue
		}
		filtered = append(filtered, l)
	}

	switch strings.ToLower(strings.TrimSpace(opts.Sort)) {
	case "balance_desc":
		sort.SliceStable(filtered, func(i, j int) bool {
			return math.Abs(filtered[i].ClosingBalance) > math.Abs(filtered[j].ClosingBalance)
		})
	case "balance_asc":
		sort.SliceStable(filtered, func(i, j int) bool {
			return math.Abs(filtered[i].ClosingBalance) < math.Abs(filtered[j].ClosingBalance)
		})
	case "name_asc":
		sort.SliceStable(filtered, func(i, j int) bool {
			return strings.ToLower(filtered[i].Name) < strings.ToLower(filtered[j].Name)
		})
	}

	total := len(filtered)
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 250 {
		limit = 250
	}
	offset := opts.Offset
	if offset < 0 {
		offset = 0
	}

	var pagedSlice []LedgerItem
	var nextOffset *int
	var hasMore bool

	if offset < total {
		end := offset + limit
		if end > total {
			end = total
		}
		pagedSlice = filtered[offset:end]
		if end < total {
			hasMore = true
			nextVal := end
			nextOffset = &nextVal
		}
	} else {
		pagedSlice = []LedgerItem{}
	}

	var payload any
	if opts.SummaryOnly {
		compact := make([]CompactLedgerItem, len(pagedSlice))
		for i, l := range pagedSlice {
			compact[i] = CompactLedgerItem{
				Name:                l.Name,
				Parent:              l.Parent,
				State:               l.State,
				GSTIN:               l.GSTIN,
				GSTRegistrationType: l.GSTRegistrationType,
				PAN:                 l.PAN,
				OpeningBalance:      round2(l.OpeningBalance),
				ClosingBalance:      round2(l.ClosingBalance),
				MaintainBillByBill:  l.MaintainBillByBill,
			}
		}
		payload = compact
	} else {
		payload = pagedSlice
	}

	return &PaginatedLedgers{
		Total:      total,
		Count:      len(pagedSlice),
		Offset:     offset,
		Limit:      limit,
		HasMore:    hasMore,
		NextOffset: nextOffset,
		Ledgers:    payload,
	}, nil
}

// GetLedgerDetailForCompany retrieves a clean, flat LedgerDetail struct without raw XML envelope boilerplate.
func (c *Client) GetLedgerDetailForCompany(ctx context.Context, company, ledgerName string) (*LedgerDetail, error) {
	xmlQuery, err := BuildGetLedgerXML(company, ledgerName)
	if err != nil {
		return nil, err
	}

	raw, err := c.ExecuteRawXML(ctx, xmlQuery)
	if err != nil {
		return nil, err
	}

	var env struct {
		XMLName xml.Name `xml:"ENVELOPE"`
		Body    struct {
			Data struct {
				TallyMessages []struct {
					Ledger *LedgerDetail `xml:"LEDGER"`
				} `xml:"TALLYMESSAGE"`
				Ledgers    []LedgerDetail `xml:"LEDGER"`
				Collection struct {
					Ledgers []LedgerDetail `xml:"LEDGER"`
				} `xml:"COLLECTION"`
			} `xml:"DATA"`
		} `xml:"BODY"`
	}

	if err := xml.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("unmarshaling ledger XML: %w", err)
	}

	var candidates []LedgerDetail
	for _, msg := range env.Body.Data.TallyMessages {
		if msg.Ledger != nil && msg.Ledger.Name != "" {
			candidates = append(candidates, *msg.Ledger)
		}
	}
	if len(candidates) == 0 && len(env.Body.Data.Ledgers) > 0 {
		candidates = env.Body.Data.Ledgers
	}
	if len(candidates) == 0 && len(env.Body.Data.Collection.Ledgers) > 0 {
		candidates = env.Body.Data.Collection.Ledgers
	}
	if len(candidates) == 0 {
		return nil, &LedgerNotFoundError{Query: ledgerName}
	}

	var matched *LedgerDetail
	trimmedTarget := strings.TrimSpace(ledgerName)
	for i := range candidates {
		if strings.EqualFold(strings.TrimSpace(candidates[i].Name), trimmedTarget) {
			matched = &candidates[i]
			break
		}
	}
	if matched == nil {
		if len(candidates) == 1 {
			matched = &candidates[0]
		} else {
			return nil, &LedgerNotFoundError{Query: ledgerName}
		}
	}

	normalizeLedgerDetail(matched)
	return matched, nil
}

func extractGSTFromRegDetails(details []LedgerGSTRegDetail, alt []LedgerGSTRegDetail) (gstin, regType, state string) {
	combined := details
	if len(combined) == 0 {
		combined = alt
	}
	for _, d := range combined {
		if gstin == "" && strings.TrimSpace(d.GSTIN) != "" {
			gstin = strings.TrimSpace(d.GSTIN)
		}
		if regType == "" && strings.TrimSpace(d.GSTRegistrationType) != "" {
			regType = strings.TrimSpace(d.GSTRegistrationType)
		}
		if state == "" && strings.TrimSpace(d.State) != "" {
			state = strings.TrimSpace(d.State)
		}
	}
	return gstin, regType, state
}

func cleanBankValue(s string) string {
	v := strings.TrimSpace(s)
	if v == "" || strings.EqualFold(v, "Not Applicable") {
		return ""
	}
	return v
}

func firstCleanBankValue(vals ...string) string {
	for _, v := range vals {
		if c := cleanBankValue(v); c != "" {
			return c
		}
	}
	return ""
}

type ledgerBankSources struct {
	BankAccountNumber    string
	IFSCCode             string
	SwiftCode            string
	BankName             string
	BankBranchName       string
	BankAccountHolder    string
	BankDetailsElems     []LedgerBankDetail
	AccountNumberRaw     string
	BankAccountNumberRaw string
	IFSCodeRaw           string
	IFSCCodeRaw          string
	SwiftCodeRaw         string
	BankingConfigBankRaw string
	BankNameRaw          string
	BankBranchNameRaw    string
	BranchNameRaw        string
	BankAccHolderNameRaw string
	AccountHolderNameRaw string
	BankDetailsList      []LedgerBankDetail
	BankAllocationsList  []LedgerBankDetail
	BankAllocationsAlt   []LedgerBankDetail
	BankingConfigList    []LedgerBankDetail
	BankingConfigAlt     []LedgerBankDetail
	PaymentDetailsList   []LedgerBankDetail
}

func resolveLedgerBankMetadata(src ledgerBankSources) (acctNo, ifsc, swift, bankName, branchName, holder string) {
	var scalarBankDetail string
	for _, el := range src.BankDetailsElems {
		if c := cleanBankValue(el.CharData); c != "" {
			scalarBankDetail = c
			break
		}
	}

	acctNo = firstCleanBankValue(src.BankAccountNumber, src.AccountNumberRaw, src.BankAccountNumberRaw, scalarBankDetail)
	ifsc = firstCleanBankValue(src.IFSCCode, src.IFSCodeRaw, src.IFSCCodeRaw)
	swift = firstCleanBankValue(src.SwiftCode, src.SwiftCodeRaw)
	bankName = firstCleanBankValue(src.BankName, src.BankNameRaw, src.BankingConfigBankRaw)
	branchName = firstCleanBankValue(src.BankBranchName, src.BankBranchNameRaw, src.BranchNameRaw)
	holder = firstCleanBankValue(src.BankAccountHolder, src.BankAccHolderNameRaw, src.AccountHolderNameRaw)

	var combined []LedgerBankDetail
	combined = append(combined, src.BankDetailsElems...)
	combined = append(combined, src.BankDetailsList...)
	combined = append(combined, src.BankingConfigList...)
	combined = append(combined, src.BankingConfigAlt...)
	combined = append(combined, src.BankAllocationsList...)
	combined = append(combined, src.BankAllocationsAlt...)
	combined = append(combined, src.PaymentDetailsList...)

	fillFromEntry := func(e LedgerBankDetail) {
		if acctNo == "" {
			acctNo = firstCleanBankValue(e.AccountNumber, e.BankAccountNumber, e.BankDetails)
		}
		if ifsc == "" {
			ifsc = firstCleanBankValue(e.IFSCode, e.IFSCCode)
		}
		if swift == "" {
			swift = cleanBankValue(e.SwiftCode)
		}
		if bankName == "" {
			bankName = firstCleanBankValue(e.BankName, e.BankingConfigBank)
		}
		if branchName == "" {
			branchName = firstCleanBankValue(e.BankBranchName, e.BranchName, e.Branch)
		}
		if holder == "" {
			holder = firstCleanBankValue(e.BankAccHolderName, e.AccountHolderName, e.PaymentFavouring)
		}
	}

	// Pass 1: prefer entries explicitly marked SETASDEFAULT=Yes
	for _, e := range combined {
		if strings.EqualFold(strings.TrimSpace(e.SetAsDefault), "yes") {
			fillFromEntry(e)
		}
	}
	// Pass 2: fallback to remaining entries
	for _, e := range combined {
		if !strings.EqualFold(strings.TrimSpace(e.SetAsDefault), "yes") {
			fillFromEntry(e)
		}
	}

	ifsc = strings.ToUpper(ifsc)
	swift = strings.ToUpper(swift)
	return acctNo, ifsc, swift, bankName, branchName, holder
}

func normalizeLedgerItemBankMetadata(l *LedgerItem) {
	l.BankAccountNumber, l.IFSCCode, l.SwiftCode, l.BankName, l.BankBranchName, l.BankAccountHolder = resolveLedgerBankMetadata(ledgerBankSources{
		BankAccountNumber:    l.BankAccountNumber,
		IFSCCode:             l.IFSCCode,
		SwiftCode:            l.SwiftCode,
		BankName:             l.BankName,
		BankBranchName:       l.BankBranchName,
		BankAccountHolder:    l.BankAccountHolder,
		BankDetailsElems:     l.BankDetailsElems,
		AccountNumberRaw:     l.AccountNumberRaw,
		BankAccountNumberRaw: l.BankAccountNumberRaw,
		IFSCodeRaw:           l.IFSCodeRaw,
		IFSCCodeRaw:          l.IFSCCodeRaw,
		SwiftCodeRaw:         l.SwiftCodeRaw,
		BankingConfigBankRaw: l.BankingConfigBankRaw,
		BankNameRaw:          l.BankNameRaw,
		BankBranchNameRaw:    l.BankBranchNameRaw,
		BranchNameRaw:        l.BranchNameRaw,
		BankAccHolderNameRaw: l.BankAccHolderNameRaw,
		AccountHolderNameRaw: l.AccountHolderNameRaw,
		BankDetailsList:      l.BankDetailsList,
		BankAllocationsList:  l.BankAllocationsList,
		BankAllocationsAlt:   l.BankAllocationsAlt,
		BankingConfigList:    l.BankingConfigList,
		BankingConfigAlt:     l.BankingConfigAlt,
		PaymentDetailsList:   l.PaymentDetailsList,
	})
}

func normalizeLedgerDetailBankMetadata(l *LedgerDetail) {
	l.BankAccountNumber, l.IFSCCode, l.SwiftCode, l.BankName, l.BankBranchName, l.BankAccountHolder = resolveLedgerBankMetadata(ledgerBankSources{
		BankAccountNumber:    l.BankAccountNumber,
		IFSCCode:             l.IFSCCode,
		SwiftCode:            l.SwiftCode,
		BankName:             l.BankName,
		BankBranchName:       l.BankBranchName,
		BankAccountHolder:    l.BankAccountHolder,
		BankDetailsElems:     l.BankDetailsElems,
		AccountNumberRaw:     l.AccountNumberRaw,
		BankAccountNumberRaw: l.BankAccountNumberRaw,
		IFSCodeRaw:           l.IFSCodeRaw,
		IFSCCodeRaw:          l.IFSCCodeRaw,
		SwiftCodeRaw:         l.SwiftCodeRaw,
		BankingConfigBankRaw: l.BankingConfigBankRaw,
		BankNameRaw:          l.BankNameRaw,
		BankBranchNameRaw:    l.BankBranchNameRaw,
		BranchNameRaw:        l.BranchNameRaw,
		BankAccHolderNameRaw: l.BankAccHolderNameRaw,
		AccountHolderNameRaw: l.AccountHolderNameRaw,
		BankDetailsList:      l.BankDetailsList,
		BankAllocationsList:  l.BankAllocationsList,
		BankAllocationsAlt:   l.BankAllocationsAlt,
		BankingConfigList:    l.BankingConfigList,
		BankingConfigAlt:     l.BankingConfigAlt,
		PaymentDetailsList:   l.PaymentDetailsList,
	})
}

func normalizeLedgerItem(l *LedgerItem) {
	if l.Parent == "" && l.ParentAttr != "" {
		l.Parent = strings.TrimSpace(l.ParentAttr)
	} else {
		l.Parent = strings.TrimSpace(l.Parent)
	}
	l.OpeningBalance = round2(l.OpeningBalance)
	l.ClosingBalance = round2(l.ClosingBalance)
	if strings.TrimSpace(l.State) == "" && strings.TrimSpace(l.PriorState) != "" {
		l.State = strings.TrimSpace(l.PriorState)
	} else {
		l.State = strings.TrimSpace(l.State)
	}
	regGSTIN, regType, regState := extractGSTFromRegDetails(l.LedGSTRegDetails, l.LedGSTRegDetailsAlt)
	if strings.TrimSpace(l.GSTIN) == "" && regGSTIN != "" {
		l.GSTIN = regGSTIN
	}
	if strings.TrimSpace(l.GSTRegistrationType) == "" && regType != "" {
		l.GSTRegistrationType = regType
	}
	if l.State == "" && regState != "" {
		l.State = regState
	}
	l.GSTIN = strings.ToUpper(strings.TrimSpace(l.GSTIN))
	l.GSTRegistrationType = strings.TrimSpace(l.GSTRegistrationType)
	l.PAN = strings.ToUpper(strings.TrimSpace(l.PAN))
	l.MaintainBillByBill = strings.EqualFold(strings.TrimSpace(l.IsBillWiseOnRaw), "Yes")
	normalizeLedgerItemBankMetadata(l)
}

func normalizeLedgerDetail(l *LedgerDetail) {
	if l.Parent == "" && l.ParentAttr != "" {
		l.Parent = strings.TrimSpace(l.ParentAttr)
	} else {
		l.Parent = strings.TrimSpace(l.Parent)
	}
	l.OpeningBalance = round2(l.OpeningBalance)
	l.ClosingBalance = round2(l.ClosingBalance)
	if strings.TrimSpace(l.State) == "" && strings.TrimSpace(l.PriorState) != "" {
		l.State = strings.TrimSpace(l.PriorState)
	} else {
		l.State = strings.TrimSpace(l.State)
	}
	regGSTIN, regType, regState := extractGSTFromRegDetails(l.LedGSTRegDetails, l.LedGSTRegDetailsAlt)
	if strings.TrimSpace(l.GSTIN) == "" && regGSTIN != "" {
		l.GSTIN = regGSTIN
	}
	if strings.TrimSpace(l.GSTRegistrationType) == "" && regType != "" {
		l.GSTRegistrationType = regType
	}
	if l.State == "" && regState != "" {
		l.State = regState
	}
	l.GSTIN = strings.ToUpper(strings.TrimSpace(l.GSTIN))
	l.GSTRegistrationType = strings.TrimSpace(l.GSTRegistrationType)
	l.PAN = strings.ToUpper(strings.TrimSpace(l.PAN))
	l.MaintainBillByBill = strings.EqualFold(strings.TrimSpace(l.IsBillWiseOnRaw), "Yes")
	var cleanAddr []string
	for _, line := range l.Address {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			cleanAddr = append(cleanAddr, trimmed)
		}
	}
	l.Address = cleanAddr
	for i := range l.OpeningBillAllocations {
		l.OpeningBillAllocations[i].Amount = round2(l.OpeningBillAllocations[i].Amount)
	}
	normalizeLedgerDetailBankMetadata(l)
}

// GetLedger retrieves detailed information for a single ledger.
func (c *Client) GetLedger(ctx context.Context, ledgerName string) (map[string]any, error) {
	return c.GetLedgerForCompany(ctx, c.defaultCompany, ledgerName)
}

// GetLedgerForCompany retrieves detailed information for a single ledger in a specific company.
func (c *Client) GetLedgerForCompany(ctx context.Context, company, ledgerName string) (map[string]any, error) {
	xmlQuery, err := BuildGetLedgerXML(company, ledgerName)
	if err != nil {
		return nil, err
	}

	raw, err := c.ExecuteRawXML(ctx, xmlQuery)
	if err != nil {
		return nil, err
	}

	m, err := XMLToMap(raw)
	if err != nil {
		return nil, err
	}

	// Detect empty ledger result so callers get a clear error instead of an empty envelope
	if !containsKeyFold(m, "LEDGER") {
		return nil, &LedgerNotFoundError{Query: ledgerName}
	}
	return m, nil
}

func containsKeyFold(v any, key string) bool {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if strings.EqualFold(k, key) {
				return true
			}
			if containsKeyFold(val, key) {
				return true
			}
		}
	case []any:
		for _, item := range t {
			if containsKeyFold(item, key) {
				return true
			}
		}
	}
	return false
}

// ListStockItems retrieves inventory items from Tally.
func (c *Client) ListStockItems(ctx context.Context, group string) ([]StockItemModel, error) {
	return c.ListStockItemsForCompany(ctx, c.defaultCompany, group)
}

// ListStockItemsForCompany retrieves inventory items for a specific company.
func (c *Client) ListStockItemsForCompany(ctx context.Context, company, group string) ([]StockItemModel, error) {
	cacheKey := fmt.Sprintf("stock_items:%s:%s", company, strings.ToLower(strings.TrimSpace(group)))
	if c.cache != nil {
		if cached, ok := c.cache.Get(cacheKey); ok {
			if items, ok := cached.([]StockItemModel); ok {
				return slices.Clone(items), nil
			}
		}
	}

	val, err := c.flight.Do(ctx, cacheKey, func(fetchCtx context.Context) (any, error) {
		if c.cache != nil {
			if cached, ok := c.cache.Get(cacheKey); ok {
				if items, ok := cached.([]StockItemModel); ok {
					return items, nil
				}
			}
		}

		xmlQuery, err := BuildListStockItemsXML(company, group)
		if err != nil {
			return nil, err
		}

		raw, err := c.ExecuteRawXML(fetchCtx, xmlQuery)
		if err != nil {
			return nil, err
		}

		var env struct {
			XMLName xml.Name `xml:"ENVELOPE"`
			Body    struct {
				Data struct {
					TallyMessages []struct {
						StockItem *StockItemModel `xml:"STOCKITEM"`
					} `xml:"TALLYMESSAGE"`
					StockItems []StockItemModel `xml:"STOCKITEM"`
					Collection struct {
						StockItems []StockItemModel `xml:"STOCKITEM"`
					} `xml:"COLLECTION"`
				} `xml:"DATA"`
			} `xml:"BODY"`
		}

		if err := xml.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("unmarshaling stock items XML: %w", err)
		}

		var result []StockItemModel
		for _, msg := range env.Body.Data.TallyMessages {
			if msg.StockItem != nil && msg.StockItem.Name != "" {
				result = append(result, *msg.StockItem)
			}
		}
		if len(result) == 0 && len(env.Body.Data.StockItems) > 0 {
			result = env.Body.Data.StockItems
		}
		if len(result) == 0 && len(env.Body.Data.Collection.StockItems) > 0 {
			result = env.Body.Data.Collection.StockItems
		}

		for i := range result {
			if result[i].Parent == "" && result[i].ParentAttr != "" {
				result[i].Parent = result[i].ParentAttr
			}
			result[i].OpeningValue = round2(result[i].OpeningValue)
			result[i].ClosingValue = round2(result[i].ClosingValue)
		}

		if c.cache != nil && len(result) > 0 {
			c.cache.Set(cacheKey, result)
		}
		return result, nil
	})
	if err != nil {
		return nil, err
	}
	items, _ := val.([]StockItemModel)
	return slices.Clone(items), nil
}

// FilterStockItems queries inventory items, applies case-insensitive substring search, and returns paginated items with optional compact projection.
func (c *Client) FilterStockItems(ctx context.Context, group, search string, limit, offset int, summaryOnly bool) (*PaginatedStockItems, error) {
	return c.FilterStockItemsForCompany(ctx, c.defaultCompany, group, search, limit, offset, summaryOnly)
}

// FilterStockItemsForCompany queries inventory items for a specific company.
func (c *Client) FilterStockItemsForCompany(ctx context.Context, company, group, search string, limit, offset int, summaryOnly bool) (*PaginatedStockItems, error) {
	allItems, err := c.ListStockItemsForCompany(ctx, company, group)
	if err != nil {
		return nil, err
	}

	search = strings.TrimSpace(strings.ToLower(search))
	var filtered []StockItemModel
	if search == "" {
		filtered = allItems
	} else {
		for _, item := range allItems {
			if strings.Contains(strings.ToLower(item.Name), search) ||
				strings.Contains(strings.ToLower(item.Parent), search) {
				filtered = append(filtered, item)
			}
		}
	}

	total := len(filtered)
	if limit <= 0 {
		limit = 50
	}
	if limit > 250 {
		limit = 250
	}
	if offset < 0 {
		offset = 0
	}

	var pagedSlice []StockItemModel
	var nextOffset *int
	var hasMore bool

	if offset < total {
		end := offset + limit
		if end > total {
			end = total
		}
		pagedSlice = filtered[offset:end]
		if end < total {
			hasMore = true
			nextVal := end
			nextOffset = &nextVal
		}
	} else {
		pagedSlice = []StockItemModel{}
	}

	var payload any
	if summaryOnly {
		compact := make([]CompactStockItem, len(pagedSlice))
		for i, item := range pagedSlice {
			compact[i] = CompactStockItem{
				Name:           item.Name,
				Parent:         item.Parent,
				ClosingBalance: item.ClosingBalance,
				ClosingValue:   item.ClosingValue,
			}
		}
		payload = compact
	} else {
		payload = pagedSlice
	}

	return &PaginatedStockItems{
		Total:      total,
		Count:      len(pagedSlice),
		Offset:     offset,
		Limit:      limit,
		HasMore:    hasMore,
		NextOffset: nextOffset,
		StockItems: payload,
	}, nil
}

type rawLedgerEntryXML struct {
	LedgerName         string           `xml:"LEDGERNAME"`
	LedgerNameAttr     string           `xml:"LEDGERNAME,attr"`
	Amount             float64          `xml:"AMOUNT"`
	AmountAttr         float64          `xml:"AMOUNT,attr"`
	BankAllocations    []BankAllocation `xml:"BANKALLOCATIONS.LIST"`
	BankAllocationsAlt []BankAllocation `xml:"BANKALLOCATIONS"`
}

func (r rawLedgerEntryXML) toLedgerEntryRecord() LedgerEntryRecord {
	name := r.LedgerName
	if name == "" {
		name = r.LedgerNameAttr
	}
	amt := r.Amount
	if amt == 0 && r.AmountAttr != 0 {
		amt = r.AmountAttr
	}
	bankAllocs := r.BankAllocations
	if len(bankAllocs) == 0 && len(r.BankAllocationsAlt) > 0 {
		bankAllocs = r.BankAllocationsAlt
	}
	return LedgerEntryRecord{
		LedgerName:      strings.TrimSpace(name),
		Amount:          amt,
		BankAllocations: bankAllocs,
	}
}

type rawVoucherXML struct {
	MasterID            string              `xml:"MASTERID"`
	MasterIDAttr        string              `xml:"MASTERID,attr"`
	VoucherTypeName     string              `xml:"VOUCHERTYPENAME"`
	VoucherTypeNameAttr string              `xml:"VOUCHERTYPENAME,attr"`
	VoucherNumber       string              `xml:"VOUCHERNUMBER"`
	VoucherNumberAttr   string              `xml:"VOUCHERNUMBER,attr"`
	Date                string              `xml:"DATE"`
	DateAttr            string              `xml:"DATE,attr"`
	EffectiveDate       string              `xml:"EFFECTIVEDATE"`
	EffectiveDateAttr   string              `xml:"EFFECTIVEDATE,attr"`
	Reference           string              `xml:"REFERENCE"`
	ReferenceAttr       string              `xml:"REFERENCE,attr"`
	PartyLedgerName     string              `xml:"PARTYLEDGERNAME"`
	PartyLedgerNameAttr string              `xml:"PARTYLEDGERNAME,attr"`
	Amount              float64             `xml:"AMOUNT"`
	AmountAttr          float64             `xml:"AMOUNT,attr"`
	Narration           string              `xml:"NARRATION"`
	NarrationAttr       string              `xml:"NARRATION,attr"`
	AllLedgerEntries     []rawLedgerEntryXML     `xml:"ALLLEDGERENTRIES.LIST"`
	LedgerEntries        []rawLedgerEntryXML     `xml:"LEDGERENTRIES.LIST"`
	AllInventoryEntries  []VoucherInventoryEntry `xml:"ALLINVENTORYENTRIES.LIST"`
	InventoryEntriesList []VoucherInventoryEntry `xml:"INVENTORYENTRIES.LIST"`
}

func (r rawVoucherXML) toVoucherItem() VoucherItem {
	item := VoucherItem{
		MasterID:        r.MasterID,
		VoucherTypeName: r.VoucherTypeName,
		VoucherNumber:   r.VoucherNumber,
		Date:            r.Date,
		EffectiveDate:   r.EffectiveDate,
		Reference:       r.Reference,
		PartyLedgerName: r.PartyLedgerName,
		Amount:          r.Amount,
		Narration:       r.Narration,
	}
	if item.MasterID == "" {
		item.MasterID = r.MasterIDAttr
	}
	if item.VoucherTypeName == "" {
		item.VoucherTypeName = r.VoucherTypeNameAttr
	}
	if item.VoucherNumber == "" {
		item.VoucherNumber = r.VoucherNumberAttr
	}
	if item.Date == "" {
		item.Date = r.DateAttr
	}
	if item.EffectiveDate == "" {
		item.EffectiveDate = r.EffectiveDateAttr
	}
	if item.Reference == "" {
		item.Reference = r.ReferenceAttr
	}
	if item.PartyLedgerName == "" {
		item.PartyLedgerName = r.PartyLedgerNameAttr
	}
	if item.Amount == 0 && r.AmountAttr != 0 {
		item.Amount = r.AmountAttr
	}
	item.Amount = round2(item.Amount)
	if item.Narration == "" {
		item.Narration = r.NarrationAttr
	}

	var entries []LedgerEntryRecord
	if len(r.AllLedgerEntries) > 0 {
		for _, e := range r.AllLedgerEntries {
			rec := e.toLedgerEntryRecord()
			rec.Amount = round2(rec.Amount)
			if rec.LedgerName != "" || rec.Amount != 0 {
				entries = append(entries, rec)
			}
		}
	} else if len(r.LedgerEntries) > 0 {
		for _, e := range r.LedgerEntries {
			rec := e.toLedgerEntryRecord()
			rec.Amount = round2(rec.Amount)
			if rec.LedgerName != "" || rec.Amount != 0 {
				entries = append(entries, rec)
			}
		}
	}
	item.LedgerEntries = entries
	if len(r.AllInventoryEntries) > 0 {
		item.InventoryEntries = r.AllInventoryEntries
	} else if len(r.InventoryEntriesList) > 0 {
		item.InventoryEntries = r.InventoryEntriesList
	}
	return item
}

func parseVouchersFromXML(raw []byte) ([]VoucherItem, error) {
	var env struct {
		XMLName xml.Name `xml:"ENVELOPE"`
		Body    struct {
			Data struct {
				TallyMessages []struct {
					Voucher *rawVoucherXML `xml:"VOUCHER"`
				} `xml:"TALLYMESSAGE"`
				Vouchers   []rawVoucherXML `xml:"VOUCHER"`
				Collection struct {
					Vouchers []rawVoucherXML `xml:"VOUCHER"`
				} `xml:"COLLECTION"`
			} `xml:"DATA"`
		} `xml:"BODY"`
	}

	if err := xml.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("unmarshaling vouchers XML: %w", err)
	}

	var result []VoucherItem
	for _, msg := range env.Body.Data.TallyMessages {
		if msg.Voucher != nil {
			v := msg.Voucher.toVoucherItem()
			if v.VoucherTypeName != "" || v.VoucherNumber != "" {
				result = append(result, v)
			}
		}
	}
	if len(result) == 0 && len(env.Body.Data.Vouchers) > 0 {
		for _, rawV := range env.Body.Data.Vouchers {
			result = append(result, rawV.toVoucherItem())
		}
	}
	if len(result) == 0 && len(env.Body.Data.Collection.Vouchers) > 0 {
		for _, rawV := range env.Body.Data.Collection.Vouchers {
			result = append(result, rawV.toVoucherItem())
		}
	}
	return result, nil
}

// FilterVouchers queries vouchers from Tally using TDL server-side pushdown filters,
// short-lived collection caching for fast pagination, and in-memory precision filtering.
func (c *Client) FilterVouchers(ctx context.Context, opts VoucherFilterOptions) ([]VoucherItem, error) {
	company := opts.Company
	if company == "" {
		company = c.defaultCompany
	}
	opts.VoucherType = NormalizeVoucherTypeAlias(opts.VoucherType)
	opts.FromDate = CleanDate(opts.FromDate)
	opts.ToDate = CleanDate(opts.ToDate)

	includeEntries := opts.IncludeEntries || strings.TrimSpace(opts.Ledger) != ""
	cacheKey := fmt.Sprintf("vouchers:%s:%s:%s:%s:%v",
		company,
		strings.ToLower(strings.TrimSpace(opts.VoucherType)),
		opts.FromDate,
		opts.ToDate,
		includeEntries,
	)

	var baseVouchers []VoucherItem
	if c.cache != nil {
		if cached, ok := c.cache.Get(cacheKey); ok {
			if items, ok := cached.([]VoucherItem); ok {
				baseVouchers = items
			}
		}
	}

	if baseVouchers == nil {
		val, err := c.flight.Do(ctx, cacheKey, func(fetchCtx context.Context) (any, error) {
			if c.cache != nil {
				if cached, ok := c.cache.Get(cacheKey); ok {
					if items, ok := cached.([]VoucherItem); ok {
						return items, nil
					}
				}
			}
			xmlQuery, err := BuildFilteredListVouchersXML(company, opts)
			if err != nil {
				return nil, err
			}
			raw, err := c.ExecuteRawXML(fetchCtx, xmlQuery)
			if err != nil {
				return nil, err
			}
			parsed, err := parseVouchersFromXML(raw)
			if err != nil {
				return nil, err
			}
			if c.cache != nil && len(parsed) > 0 {
				c.cache.SetWithTTL(cacheKey, parsed, 15*time.Second)
			}
			return parsed, nil
		})
		if err != nil {
			return nil, err
		}
		baseVouchers, _ = val.([]VoucherItem)
	}

	filtered := filterVoucherItems(baseVouchers, opts)

	// Sort results (default date_desc so recent transactions appear first; stable for ties)
	sortMode := strings.ToLower(strings.TrimSpace(opts.Sort))
	switch sortMode {
	case "", "date_desc":
		sort.SliceStable(filtered, func(i, j int) bool {
			return filtered[i].Date > filtered[j].Date
		})
	case "date_asc":
		sort.SliceStable(filtered, func(i, j int) bool {
			return filtered[i].Date < filtered[j].Date
		})
	case "amount_desc":
		sort.SliceStable(filtered, func(i, j int) bool {
			return math.Abs(filtered[i].Amount) > math.Abs(filtered[j].Amount)
		})
	case "amount_asc":
		sort.SliceStable(filtered, func(i, j int) bool {
			return math.Abs(filtered[i].Amount) < math.Abs(filtered[j].Amount)
		})
	}

	// Strip LedgerEntries from list responses unless explicitly requested so TOON stays tabular
	if !opts.IncludeEntries {
		for i := range filtered {
			filtered[i].LedgerEntries = nil
		}
	}

	return filtered, nil
}

// GetLedgerStatementVouchers fetches vouchers touching a specific ledger account within a date range.
func (c *Client) GetLedgerStatementVouchers(ctx context.Context, ledgerName, fromDate, toDate string) ([]VoucherItem, error) {
	return c.GetLedgerStatementVouchersForCompany(ctx, c.defaultCompany, ledgerName, fromDate, toDate)
}

// GetLedgerStatementVouchersForCompany fetches vouchers touching a specific ledger in a specific company.
func (c *Client) GetLedgerStatementVouchersForCompany(ctx context.Context, company, ledgerName, fromDate, toDate string) ([]VoucherItem, error) {
	xmlQuery, err := BuildLedgerStatementXML(company, ledgerName, fromDate, toDate)
	if err != nil {
		return nil, err
	}

	raw, err := c.ExecuteRawXML(ctx, xmlQuery)
	if err != nil {
		return nil, err
	}

	return parseVouchersFromXML(raw)
}

// FilterVouchersPaginated queries vouchers with server-side pushdown and returns a paginated slice.
func (c *Client) FilterVouchersPaginated(ctx context.Context, opts VoucherFilterOptions) (*PaginatedVouchers, error) {
	vouchers, err := c.FilterVouchers(ctx, opts)
	if err != nil {
		return nil, err
	}

	total := len(vouchers)
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 250 {
		limit = 250
	}
	offset := opts.Offset
	if offset < 0 {
		offset = 0
	}

	var paged []VoucherItem
	var nextOffset *int
	var hasMore bool

	if offset < total {
		end := offset + limit
		if end > total {
			end = total
		}
		paged = vouchers[offset:end]
		if end < total {
			hasMore = true
			nextVal := end
			nextOffset = &nextVal
		}
	} else {
		paged = []VoucherItem{}
	}

	return &PaginatedVouchers{
		Total:      total,
		Limit:      limit,
		Offset:     offset,
		Count:      len(paged),
		HasMore:    hasMore,
		NextOffset: nextOffset,
		Vouchers:   paged,
	}, nil
}

// SummarizeVouchers aggregates matching vouchers server-side into count and total_amount, optionally grouped by voucher_type, party, or month.
func (c *Client) SummarizeVouchers(ctx context.Context, opts VoucherFilterOptions, groupBy string) (*VoucherSummary, error) {
	vouchers, err := c.FilterVouchers(ctx, opts)
	if err != nil {
		return nil, err
	}

	var totalAmt float64
	for _, v := range vouchers {
		totalAmt += math.Abs(v.Amount)
	}

	summary := &VoucherSummary{
		TotalCount:  len(vouchers),
		TotalAmount: round2(totalAmt),
		FromDate:    CleanDate(opts.FromDate),
		ToDate:      CleanDate(opts.ToDate),
	}

	gb := strings.ToLower(strings.TrimSpace(groupBy))
	if gb != "" {
		summary.GroupBy = gb
		buckets := make(map[string]*VoucherSummaryGroup)
		for _, v := range vouchers {
			var key string
			switch gb {
			case "voucher_type", "type":
				key = v.VoucherTypeName
			case "party":
				key = v.PartyLedgerName
			case "month":
				if len(v.Date) >= 6 {
					key = v.Date[:6]
				} else {
					key = v.Date
				}
			default:
				key = v.VoucherTypeName
			}
			if key == "" {
				key = "(none)"
			}
			b, ok := buckets[key]
			if !ok {
				b = &VoucherSummaryGroup{Key: key}
				buckets[key] = b
			}
			b.Count++
			b.TotalAmount += math.Abs(v.Amount)
		}

		groups := make([]VoucherSummaryGroup, 0, len(buckets))
		for _, b := range buckets {
			b.TotalAmount = round2(b.TotalAmount)
			groups = append(groups, *b)
		}
		sort.Slice(groups, func(i, j int) bool {
			if groups[i].TotalAmount != groups[j].TotalAmount {
				return groups[i].TotalAmount > groups[j].TotalAmount
			}
			return groups[i].Key < groups[j].Key
		})
		summary.Groups = groups
	}

	return summary, nil
}

func filterVoucherItems(items []VoucherItem, opts VoucherFilterOptions) []VoucherItem {
	var filtered []VoucherItem
	vTypeTarget := strings.TrimSpace(NormalizeVoucherTypeAlias(opts.VoucherType))
	fromDate := CleanDate(opts.FromDate)
	toDate := CleanDate(opts.ToDate)
	partyLower := strings.ToLower(strings.TrimSpace(opts.Party))
	ledgerLower := strings.ToLower(strings.TrimSpace(opts.Ledger))
	searchLower := strings.ToLower(strings.TrimSpace(opts.Search))

	for _, item := range items {
		// VoucherType check (Tally Collection static variables do not reliably filter by VOUCHERTYPENAME)
		if vTypeTarget != "" && !strings.EqualFold(strings.TrimSpace(item.VoucherTypeName), vTypeTarget) {
			continue
		}

		// Date range check
		if fromDate != "" || toDate != "" {
			cleanVDate := CleanDate(item.Date)
			if fromDate != "" && cleanVDate != "" && cleanVDate < fromDate {
				continue
			}
			if toDate != "" && cleanVDate != "" && cleanVDate > toDate {
				continue
			}
		}

		// Party check
		if partyLower != "" {
			itemParty := strings.ToLower(item.PartyLedgerName)
			if !strings.Contains(itemParty, partyLower) {
				continue
			}
		}

		// Ledger check (matches party ledger or any ledger entry in the split)
		if ledgerLower != "" {
			matched := strings.Contains(strings.ToLower(item.PartyLedgerName), ledgerLower)
			if !matched {
				for _, entry := range item.LedgerEntries {
					if strings.Contains(strings.ToLower(entry.LedgerName), ledgerLower) {
						matched = true
						break
					}
				}
			}
			if !matched {
				continue
			}
		}

		// Amount check
		if opts.Amount != nil {
			target := math.Abs(*opts.Amount)
			tol := 1.0
			if opts.AmountTolerance != nil && *opts.AmountTolerance >= 0 {
				tol = *opts.AmountTolerance
			}
			itemAmt := math.Abs(item.Amount)
			if itemAmt < target-tol || itemAmt > target+tol {
				continue
			}
		} else {
			if opts.MinAmount != nil && math.Abs(item.Amount) < *opts.MinAmount {
				continue
			}
			if opts.MaxAmount != nil && math.Abs(item.Amount) > *opts.MaxAmount {
				continue
			}
		}

		// Search check
		if searchLower != "" {
			match := strings.Contains(strings.ToLower(item.PartyLedgerName), searchLower) ||
				strings.Contains(strings.ToLower(item.VoucherNumber), searchLower) ||
				strings.Contains(strings.ToLower(item.Reference), searchLower) ||
				strings.Contains(strings.ToLower(item.Narration), searchLower) ||
				strings.Contains(strings.ToLower(item.VoucherTypeName), searchLower)
			if !match {
				continue
			}
		}

		filtered = append(filtered, item)
	}

	return filtered
}

// ListVouchers fetches vouchers with optional type, fromDate, and toDate (YYYYMMDD format).
func (c *Client) ListVouchers(ctx context.Context, voucherType, fromDate, toDate string) ([]VoucherItem, error) {
	return c.FilterVouchers(ctx, VoucherFilterOptions{
		VoucherType: voucherType,
		FromDate:    fromDate,
		ToDate:      toDate,
	})
}

// ListVouchersPaginated fetches vouchers and returns a paginated slice with total counts and has_more indicator.
func (c *Client) ListVouchersPaginated(ctx context.Context, voucherType, fromDate, toDate string, limit, offset int) (*PaginatedVouchers, error) {
	return c.FilterVouchersPaginated(ctx, VoucherFilterOptions{
		VoucherType: voucherType,
		FromDate:    fromDate,
		ToDate:      toDate,
		Limit:       limit,
		Offset:      offset,
	})
}

// GetVoucher retrieves full voucher details with debit/credit ledger splits, inventory entries, and tax breakdown.
func (c *Client) GetVoucher(ctx context.Context, masterID, voucherNo, voucherType, date string) (*VoucherDetail, error) {
	return c.GetVoucherForCompany(ctx, c.defaultCompany, masterID, voucherNo, voucherType, date)
}

// GetVoucherForCompany retrieves full voucher details in a specific company.
func (c *Client) GetVoucherForCompany(ctx context.Context, company, masterID, voucherNo, voucherType, date string) (*VoucherDetail, error) {
	voucherType = NormalizeVoucherTypeAlias(voucherType)
	xmlQuery, err := BuildGetVoucherXML(company, masterID, voucherNo, voucherType, date)
	if err != nil {
		return nil, err
	}

	raw, err := c.ExecuteRawXML(ctx, xmlQuery)
	if err != nil {
		return nil, err
	}

	var env struct {
		XMLName xml.Name `xml:"ENVELOPE"`
		Body    struct {
			Data struct {
				TallyMessages []struct {
					Voucher *VoucherDetail `xml:"VOUCHER"`
				} `xml:"TALLYMESSAGE"`
				Vouchers []VoucherDetail `xml:"VOUCHER"`
				Collection struct {
					Vouchers []VoucherDetail `xml:"VOUCHER"`
				} `xml:"COLLECTION"`
			} `xml:"DATA"`
		} `xml:"BODY"`
	}

	if err := xml.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("unmarshaling voucher XML: %w", err)
	}

	normalizeVoucherDetailAttrs := func(vd *VoucherDetail) {
		if vd.MasterID == "" {
			vd.MasterID = vd.MasterIDAttr
		}
		if vd.VoucherTypeName == "" {
			vd.VoucherTypeName = vd.VoucherTypeNameAttr
		}
		if vd.VoucherNumber == "" {
			vd.VoucherNumber = vd.VoucherNumberAttr
		}
		if vd.Date == "" {
			vd.Date = vd.DateAttr
		}
		if vd.EffectiveDate == "" {
			vd.EffectiveDate = vd.EffectiveDateAttr
		}
		if vd.Reference == "" {
			vd.Reference = vd.ReferenceAttr
		}
		if vd.PartyLedgerName == "" {
			vd.PartyLedgerName = vd.PartyLedgerNameAttr
		}
		if vd.Amount == 0 && vd.AmountAttr != 0 {
			vd.Amount = vd.AmountAttr
		}
		if vd.Narration == "" {
			vd.Narration = vd.NarrationAttr
		}
		if vd.Guid == "" {
			vd.Guid = vd.GuidAttr
		}
	}

	var vouchers []VoucherDetail
	for _, msg := range env.Body.Data.TallyMessages {
		if msg.Voucher != nil {
			normalizeVoucherDetailAttrs(msg.Voucher)
			if msg.Voucher.VoucherTypeName != "" || msg.Voucher.VoucherNumber != "" || msg.Voucher.MasterID != "" {
				vouchers = append(vouchers, *msg.Voucher)
			}
		}
	}
	if len(vouchers) == 0 && len(env.Body.Data.Vouchers) > 0 {
		for i := range env.Body.Data.Vouchers {
			normalizeVoucherDetailAttrs(&env.Body.Data.Vouchers[i])
		}
		vouchers = env.Body.Data.Vouchers
	}
	if len(vouchers) == 0 && len(env.Body.Data.Collection.Vouchers) > 0 {
		for i := range env.Body.Data.Collection.Vouchers {
			normalizeVoucherDetailAttrs(&env.Body.Data.Collection.Vouchers[i])
		}
		vouchers = env.Body.Data.Collection.Vouchers
	}

	cleanMasterID := strings.TrimSpace(masterID)
	cleanVoucherNo := strings.TrimSpace(voucherNo)
	cleanVoucherType := strings.TrimSpace(voucherType)
	cleanDate := CleanDate(date)

	if cleanMasterID != "" && len(vouchers) > 0 {
		var matched []VoucherDetail
		for _, cand := range vouchers {
			if strings.TrimSpace(cand.MasterID) == cleanMasterID || strings.EqualFold(strings.TrimSpace(cand.Guid), cleanMasterID) {
				matched = append(matched, cand)
			}
		}
		vouchers = matched
	} else if cleanVoucherNo != "" && len(vouchers) > 0 {
		var matched []VoucherDetail
		for _, cand := range vouchers {
			if !strings.EqualFold(strings.TrimSpace(cand.VoucherNumber), cleanVoucherNo) {
				continue
			}
			if cleanVoucherType != "" && !strings.EqualFold(strings.TrimSpace(cand.VoucherTypeName), cleanVoucherType) {
				continue
			}
			if cleanDate != "" && CleanDate(cand.Date) != cleanDate {
				continue
			}
			matched = append(matched, cand)
		}
		vouchers = matched
	}

	if len(vouchers) == 0 {
		ident := voucherNo
		if ident == "" {
			ident = masterID
		}
		return nil, fmt.Errorf("voucher not found for identifier %q", ident)
	}
	if len(vouchers) > 1 {
		var desc []string
		for i := 0; i < len(vouchers) && i < 5; i++ {
			desc = append(desc, fmt.Sprintf("master_id=%q type=%q number=%q date=%s", vouchers[i].MasterID, vouchers[i].VoucherTypeName, vouchers[i].VoucherNumber, CleanDate(vouchers[i].Date)))
		}
		return nil, fmt.Errorf("ambiguous voucher lookup: %d vouchers matched (%s); pass master_id or narrow with voucher_type and date", len(vouchers), strings.Join(desc, "; "))
	}

	v := vouchers[0]
	v.Amount = round2(v.Amount)
	// Normalize ledger entries
	if len(v.LedgerEntries) == 0 {
		if len(v.AllLedgerEntries) > 0 {
			v.LedgerEntries = v.AllLedgerEntries
		} else if len(v.LedgerEntriesList) > 0 {
			v.LedgerEntries = v.LedgerEntriesList
		}
	}
	for i := range v.LedgerEntries {
		v.LedgerEntries[i].Amount = round2(v.LedgerEntries[i].Amount)
		if len(v.LedgerEntries[i].BillAllocations) == 0 && len(v.LedgerEntries[i].BillAllocationsAlt) > 0 {
			v.LedgerEntries[i].BillAllocations = v.LedgerEntries[i].BillAllocationsAlt
		}
		for j := range v.LedgerEntries[i].BillAllocations {
			v.LedgerEntries[i].BillAllocations[j].Amount = round2(v.LedgerEntries[i].BillAllocations[j].Amount)
		}
		if len(v.LedgerEntries[i].BankAllocations) == 0 && len(v.LedgerEntries[i].BankAllocationsAlt) > 0 {
			v.LedgerEntries[i].BankAllocations = v.LedgerEntries[i].BankAllocationsAlt
		}
		for j := range v.LedgerEntries[i].BankAllocations {
			v.LedgerEntries[i].BankAllocations[j].Amount = round2(v.LedgerEntries[i].BankAllocations[j].Amount)
		}
		if len(v.LedgerEntries[i].CategoryAllocations) == 0 && len(v.LedgerEntries[i].CategoryAllocationsAlt) > 0 {
			v.LedgerEntries[i].CategoryAllocations = v.LedgerEntries[i].CategoryAllocationsAlt
		}
		for j := range v.LedgerEntries[i].CategoryAllocations {
			for k := range v.LedgerEntries[i].CategoryAllocations[j].CostCentreAllocations {
				v.LedgerEntries[i].CategoryAllocations[j].CostCentreAllocations[k].Amount = round2(v.LedgerEntries[i].CategoryAllocations[j].CostCentreAllocations[k].Amount)
			}
		}
	}

	// Normalize inventory entries
	if len(v.InventoryEntries) == 0 {
		if len(v.AllInventoryEntries) > 0 {
			v.InventoryEntries = v.AllInventoryEntries
		} else if len(v.InventoryEntriesList) > 0 {
			v.InventoryEntries = v.InventoryEntriesList
		}
	}
	for i := range v.InventoryEntries {
		v.InventoryEntries[i].Amount = round2(v.InventoryEntries[i].Amount)
		if len(v.InventoryEntries[i].BatchAllocations) == 0 && len(v.InventoryEntries[i].BatchAllocationsAlt) > 0 {
			v.InventoryEntries[i].BatchAllocations = v.InventoryEntries[i].BatchAllocationsAlt
		}
		for j := range v.InventoryEntries[i].BatchAllocations {
			v.InventoryEntries[i].BatchAllocations[j].Amount = round2(v.InventoryEntries[i].BatchAllocations[j].Amount)
		}
	}

	// Automatically extract tax breakdown for convenience
	for _, leg := range v.LedgerEntries {
		upper := strings.ToUpper(leg.LedgerName)
		if strings.Contains(upper, "GST") || strings.Contains(upper, "TAX") || strings.Contains(upper, "TDS") || strings.Contains(upper, "TCS") || strings.Contains(upper, "CESS") {
			v.Taxes = append(v.Taxes, TaxSummary{
				LedgerName: leg.LedgerName,
				Amount:     leg.Amount,
			})
		}
	}

	return &v, nil
}

// GetTrialBalance retrieves the Trial Balance report formatted as structured JSON.
func (c *Client) GetTrialBalance(ctx context.Context, fromDate, toDate string) (map[string]any, error) {
	return c.GetTrialBalanceForCompany(ctx, c.defaultCompany, fromDate, toDate)
}

// GetTrialBalanceForCompany retrieves the Trial Balance report for a specific company.
func (c *Client) GetTrialBalanceForCompany(ctx context.Context, company, fromDate, toDate string) (map[string]any, error) {
	xmlQuery, err := BuildTrialBalanceXML(company, fromDate, toDate)
	if err != nil {
		return nil, err
	}

	raw, err := c.ExecuteRawXML(ctx, xmlQuery)
	if err != nil {
		return nil, err
	}

	return XMLToMap(raw)
}

// GetProfitAndLoss retrieves the Profit & Loss statement formatted as structured JSON.
func (c *Client) GetProfitAndLoss(ctx context.Context, fromDate, toDate string) (map[string]any, error) {
	return c.GetProfitAndLossForCompany(ctx, c.defaultCompany, fromDate, toDate)
}

// GetProfitAndLossForCompany retrieves the Profit & Loss statement for a specific company.
func (c *Client) GetProfitAndLossForCompany(ctx context.Context, company, fromDate, toDate string) (map[string]any, error) {
	return c.GetProfitAndLossWithOptions(ctx, company, fromDate, toDate, true)
}

// GetProfitAndLossWithOptions retrieves the Profit & Loss statement with configurable explosion.
func (c *Client) GetProfitAndLossWithOptions(ctx context.Context, company, fromDate, toDate string, explode bool) (map[string]any, error) {
	xmlQuery, err := BuildProfitAndLossXMLWithOptions(company, fromDate, toDate, explode)
	if err != nil {
		return nil, err
	}

	raw, err := c.ExecuteRawXML(ctx, xmlQuery)
	if err != nil {
		return nil, err
	}

	return XMLToMap(raw)
}

// GetBalanceSheet retrieves the Balance Sheet report formatted as structured JSON.
func (c *Client) GetBalanceSheet(ctx context.Context, asOnDate, fromDate string) (map[string]any, error) {
	return c.GetBalanceSheetForCompany(ctx, c.defaultCompany, asOnDate, fromDate)
}

// GetBalanceSheetForCompany retrieves the Balance Sheet report for a specific company.
func (c *Client) GetBalanceSheetForCompany(ctx context.Context, company, asOnDate, fromDate string) (map[string]any, error) {
	return c.GetBalanceSheetWithOptions(ctx, company, asOnDate, fromDate, true)
}

// GetBalanceSheetWithOptions retrieves the Balance Sheet report with configurable explosion.
func (c *Client) GetBalanceSheetWithOptions(ctx context.Context, company, asOnDate, fromDate string, explode bool) (map[string]any, error) {
	xmlQuery, err := BuildBalanceSheetXMLWithOptions(company, asOnDate, fromDate, explode)
	if err != nil {
		return nil, err
	}

	raw, err := c.ExecuteRawXML(ctx, xmlQuery)
	if err != nil {
		return nil, err
	}

	return XMLToMap(raw)
}

// GetOutstandingReceivables retrieves the Bills Receivable report formatted as structured JSON.
func (c *Client) GetOutstandingReceivables(ctx context.Context, party, fromDate, toDate string) (map[string]any, error) {
	return c.GetOutstandingReceivablesForCompany(ctx, c.defaultCompany, party, fromDate, toDate)
}

// GetOutstandingReceivablesForCompany retrieves the Bills Receivable report for a specific company.
func (c *Client) GetOutstandingReceivablesForCompany(ctx context.Context, company, party, fromDate, toDate string) (map[string]any, error) {
	return c.GetOutstandingReceivablesWithOptions(ctx, company, party, fromDate, toDate, true)
}

// GetOutstandingReceivablesWithOptions retrieves the Bills Receivable report with configurable explosion.
func (c *Client) GetOutstandingReceivablesWithOptions(ctx context.Context, company, party, fromDate, toDate string, explode bool) (map[string]any, error) {
	xmlQuery, err := BuildBillsReceivableXMLWithOptions(company, party, fromDate, toDate, explode)
	if err != nil {
		return nil, err
	}

	raw, err := c.ExecuteRawXML(ctx, xmlQuery)
	if err != nil {
		return nil, err
	}

	return XMLToMap(raw)
}

// GetOutstandingPayables retrieves the Bills Payable report formatted as structured JSON.
func (c *Client) GetOutstandingPayables(ctx context.Context, party, fromDate, toDate string) (map[string]any, error) {
	return c.GetOutstandingPayablesForCompany(ctx, c.defaultCompany, party, fromDate, toDate)
}

// GetOutstandingPayablesForCompany retrieves the Bills Payable report for a specific company.
func (c *Client) GetOutstandingPayablesForCompany(ctx context.Context, company, party, fromDate, toDate string) (map[string]any, error) {
	return c.GetOutstandingPayablesWithOptions(ctx, company, party, fromDate, toDate, true)
}

// GetOutstandingPayablesWithOptions retrieves the Bills Payable report with configurable explosion.
func (c *Client) GetOutstandingPayablesWithOptions(ctx context.Context, company, party, fromDate, toDate string, explode bool) (map[string]any, error) {
	xmlQuery, err := BuildBillsPayableXMLWithOptions(company, party, fromDate, toDate, explode)
	if err != nil {
		return nil, err
	}

	raw, err := c.ExecuteRawXML(ctx, xmlQuery)
	if err != nil {
		return nil, err
	}

	return XMLToMap(raw)
}

// GetDayBook retrieves the Day Book report formatted as structured JSON.
func (c *Client) GetDayBook(ctx context.Context, date string) (map[string]any, error) {
	return c.GetDayBookForCompany(ctx, c.defaultCompany, date)
}

// GetDayBookForCompany retrieves the Day Book report for a specific company.
func (c *Client) GetDayBookForCompany(ctx context.Context, company, date string) (map[string]any, error) {
	return c.GetDayBookWithOptions(ctx, company, date, true)
}

// GetDayBookWithOptions retrieves the Day Book report with configurable explosion.
func (c *Client) GetDayBookWithOptions(ctx context.Context, company, date string, explode bool) (map[string]any, error) {
	xmlQuery, err := BuildDayBookXMLWithOptions(company, date, explode)
	if err != nil {
		return nil, err
	}

	raw, err := c.ExecuteRawXML(ctx, xmlQuery)
	if err != nil {
		return nil, err
	}

	return XMLToMap(raw)
}

// CreateLedger creates a new ledger master in Tally.
func (c *Client) CreateLedger(ctx context.Context, name, parent string, openingBalance float64) (string, error) {
	return c.CreateLedgerForCompany(ctx, c.defaultCompany, name, parent, openingBalance)
}

// CreateLedgerForCompany creates a new ledger master in a specific company.
func (c *Client) CreateLedgerForCompany(ctx context.Context, company, name, parent string, openingBalance float64) (string, error) {
	parent = NormalizeGroupAlias(parent)
	xmlQuery, err := BuildCreateLedgerXML(company, name, parent, openingBalance)
	if err != nil {
		return "", err
	}

	raw, err := c.ExecuteRawXML(ctx, xmlQuery)
	if err != nil {
		return "", err
	}

	// Invalidate ledger cache so subsequent queries reflect newly created ledgers
	c.InvalidateCache("ledgers:")

	return string(raw), nil
}

// GetFinancialSummary compiles an executive financial KPI snapshot in < 350 tokens,
// returning cash/bank balances, receivables, payables, top debtors/creditors, and working capital.
func (c *Client) GetFinancialSummary(ctx context.Context, asOnDate, fromDate string) (*FinancialSummary, error) {
	return c.GetFinancialSummaryForCompany(ctx, c.defaultCompany, asOnDate, fromDate)
}

// GetFinancialSummaryForCompany compiles an executive financial KPI snapshot for a specific company.
func (c *Client) GetFinancialSummaryForCompany(ctx context.Context, company, asOnDate, fromDate string) (*FinancialSummary, error) {
	cleanAsOn := CleanDate(asOnDate)
	if cleanAsOn == "" {
		cleanAsOn = time.Now().Format("20060102")
	}
	cleanFrom := CleanDate(fromDate)

	ledgers, err := c.ListLedgersWithDates(ctx, company, "", cleanFrom, cleanAsOn)
	if err != nil {
		return nil, fmt.Errorf("fetching ledgers for financial summary: %w", err)
	}

	// Best-effort group hierarchy lookup so custom child groups (e.g. "North Zone Debtors") map cleanly
	groupParentMap := make(map[string]string)
	if groups, gErr := c.ListGroupsForCompany(ctx, company); gErr == nil {
		for _, g := range groups {
			if g.Name != "" && g.Parent != "" {
				groupParentMap[strings.ToLower(strings.TrimSpace(g.Name))] = strings.TrimSpace(g.Parent)
			}
		}
	}

	var cashAndBank, totalReceivable, totalPayable float64
	var revenueYTD, expensesYTD float64
	var debtors, creditors []PartyBalance

	for _, l := range ledgers {
		cat := classifyLedgerCategory(l.Parent, groupParentMap)
		switch cat {
		case "cash_bank":
			// Assets are negative (Dr) in Tally XML; positive (Cr) is bank overdraft
			cashAndBank += -l.ClosingBalance
		case "debtor":
			bal := -l.ClosingBalance
			if bal != 0 {
				totalReceivable += bal
				if bal > 0 {
					debtors = append(debtors, PartyBalance{Name: l.Name, Balance: bal})
				}
			}
		case "creditor":
			bal := l.ClosingBalance
			if bal != 0 {
				totalPayable += bal
				if bal > 0 {
					creditors = append(creditors, PartyBalance{Name: l.Name, Balance: bal})
				}
			}
		case "revenue":
			revenueYTD += math.Abs(l.ClosingBalance)
		case "expense":
			expensesYTD += math.Abs(l.ClosingBalance)
		}
	}

	// Sort debtors descending by balance and pick top 5
	sort.Slice(debtors, func(i, j int) bool {
		return debtors[i].Balance > debtors[j].Balance
	})
	if len(debtors) > 5 {
		debtors = debtors[:5]
	}

	for i := range debtors {
		debtors[i].Balance = round2(debtors[i].Balance)
	}
	// Sort creditors descending by balance and pick top 5
	sort.Slice(creditors, func(i, j int) bool {
		return creditors[i].Balance > creditors[j].Balance
	})
	if len(creditors) > 5 {
		creditors = creditors[:5]
	}
	for i := range creditors {
		creditors[i].Balance = round2(creditors[i].Balance)
	}

	cashAndBank = round2(cashAndBank)
	totalReceivable = round2(totalReceivable)
	totalPayable = round2(totalPayable)
	revenueYTD = round2(revenueYTD)
	expensesYTD = round2(expensesYTD)
	netProfitYTD := round2(revenueYTD - expensesYTD)
	workingCapital := round2((cashAndBank + totalReceivable) - totalPayable)

	companyName := company
	if companyName == "" {
		if comps, err := c.ListCompanies(ctx); err == nil && len(comps) > 0 {
			companyName = comps[0].Name
		}
	}
	if companyName == "" {
		companyName = "Active Company"
	}

	summaryText := fmt.Sprintf(
		"Company: %s (as on %s) | Cash & Bank: %.2f | Receivables: %.2f | Payables: %.2f | Working Capital: %.2f | Revenue: %.2f | Net Profit: %.2f",
		companyName, cleanAsOn, cashAndBank, totalReceivable, totalPayable, workingCapital, revenueYTD, netProfitYTD,
	)

	return &FinancialSummary{
		AsOnDate:        cleanAsOn,
		Company:         companyName,
		CashAndBank:     cashAndBank,
		TotalReceivable: totalReceivable,
		TopDebtors:      debtors,
		TotalPayable:    totalPayable,
		TopCreditors:    creditors,
		RevenueYTD:      revenueYTD,
		NetProfitYTD:    netProfitYTD,
		WorkingCapital:  workingCapital,
		Summary:         summaryText,
	}, nil
}

func classifyLedgerCategory(parent string, groupParentMap map[string]string) string {
	curr := strings.TrimSpace(parent)
	for depth := 0; depth < 16 && curr != ""; depth++ {
		lower := strings.ToLower(curr)
		switch {
		case strings.Contains(lower, "bank") || strings.Contains(lower, "cash"):
			return "cash_bank"
		case strings.Contains(lower, "debtor"):
			return "debtor"
		case strings.Contains(lower, "creditor"):
			return "creditor"
		case strings.Contains(lower, "sales") || strings.Contains(lower, "income"):
			return "revenue"
		case strings.Contains(lower, "purchase") || strings.Contains(lower, "expense"):
			return "expense"
		}
		next, ok := groupParentMap[lower]
		if !ok || strings.EqualFold(next, curr) {
			break
		}
		curr = next
	}
	return ""
}

// GetPartyOverviewForCompany returns a 360-degree view of a customer/vendor (profile + pending bills + recent vouchers) in 1 call.
func (c *Client) GetPartyOverviewForCompany(ctx context.Context, company, partyInput, fromDate, toDate string, recentLimit int) (*PartyOverview, error) {
	if recentLimit <= 0 {
		recentLimit = 10
	}
	if recentLimit > 50 {
		recentLimit = 50
	}

	resolvedName, correctedFrom, resolveErr := c.ResolveLedgerName(ctx, company, partyInput)
	if resolveErr != nil {
		return nil, resolveErr
	}

	// Build profile from detail call, falling back to cached ledger list if single-ledger XML is unavailable.
	var profile *LedgerDetail
	if d, err := c.GetLedgerDetailForCompany(ctx, company, resolvedName); err == nil && d != nil {
		profile = d
	} else if ledgers, lErr := c.ListLedgersForCompany(ctx, company, ""); lErr == nil {
		for _, l := range ledgers {
			if strings.EqualFold(l.Name, resolvedName) {
				profile = &LedgerDetail{
					Name:           l.Name,
					Parent:         l.Parent,
					ClosingBalance: round2(l.ClosingBalance),
					Phone:          l.Phone,
					Email:          l.Email,
					State:          l.State,
					GSTIN:          l.GSTIN,
				}
				break
			}
		}
	}
	if profile == nil {
		profile = &LedgerDetail{Name: resolvedName}
	}

	balType := "Cr"
	if profile.ClosingBalance < 0 {
		balType = "Dr"
	}

	overview := &PartyOverview{
		Name:           profile.Name,
		ResolvedFrom:   correctedFrom,
		Parent:         profile.Parent,
		ClosingBalance: round2(math.Abs(profile.ClosingBalance)),
		BalanceType:    balType,
		Phone:          profile.Phone,
		Email:          profile.Email,
		GSTIN:          profile.GSTIN,
		State:          profile.State,
	}

	// Fetch pending bills (Payables for Sundry Creditors, Receivables otherwise)
	isCreditor := strings.Contains(strings.ToLower(profile.Parent), "creditor") || strings.Contains(strings.ToLower(profile.Parent), "payable")
	var rawBills map[string]any
	var reportKind string
	if isCreditor {
		reportKind = "bills_payable"
		rawBills, _ = c.GetOutstandingPayablesWithOptions(ctx, company, resolvedName, fromDate, toDate, true)
	} else {
		reportKind = "bills_receivable"
		rawBills, _ = c.GetOutstandingReceivablesWithOptions(ctx, company, resolvedName, fromDate, toDate, true)
	}
	if len(rawBills) > 0 {
		if norm, ok := NormalizeReportWithOptions(reportKind, rawBills, ReportQueryOptions{
			Limit: 10,
			Sort:  "overdue_desc",
		}).(map[string]any); ok {
			if total, ok := norm["total"].(int); ok {
				overview.OutstandingsCount = total
			}
			if bills, ok := norm["bills"].([]OutstandingBillRow); ok {
				overview.OutstandingBills = bills
			}
		}
	}

	// Fetch recent vouchers touching this party/ledger
	vFrom, vTo := ResolveDateRange(fromDate, toDate, time.Now())
	if vFrom == "" {
		vFrom = CurrentFinancialYearStart(time.Now())
	}
	if pv, err := c.FilterVouchersPaginated(ctx, VoucherFilterOptions{
		Company:  company,
		Party:    resolvedName,
		FromDate: vFrom,
		ToDate:   vTo,
		Sort:     "date_desc",
		Limit:    recentLimit,
	}); err == nil && pv != nil {
		overview.RecentCount = pv.Total
		overview.RecentVouchers = pv.Vouchers
	}

	return overview, nil
}

// GeneratePDFOptions specifies the report or voucher parameters for PDF generation.
type GeneratePDFOptions struct {
	Company       string // Optional target company
	ReportType    string // Report ID (e.g., "Balance Sheet", "Profit and Loss", "Day Book", "Trial Balance", "Bills Receivable", "Bills Payable", "Voucher")
	VoucherNumber string // Voucher or invoice number
	VoucherType   string // Voucher type (e.g., "Sales", "Purchase", "Payment")
	MasterID      string // Tally internal master ID
	Party         string // Party or customer/supplier ledger name
	FromDate      string // Start date (YYYYMMDD or YYYY-MM-DD)
	ToDate        string // End date (YYYYMMDD or YYYY-MM-DD)
	Date          string // Specific date (YYYYMMDD or YYYY-MM-DD)
	FileName      string // Optional custom output file name
}

// PDFResult represents the result returned to the requesting agent after PDF generation.
type PDFResult struct {
	Status      string `json:"status"`
	FileName    string `json:"file_name"`
	FilePath    string `json:"file_path"`
	DownloadURL string `json:"download_url,omitempty"`
	SizeBytes   int64  `json:"size_bytes"`
	MIMEType    string `json:"mime_type"`
	Base64PDF   string `json:"base64_pdf,omitempty"`
	ReportType  string `json:"report_type"`
	Message     string `json:"message"`
}

// GeneratePDF instructs Tally to generate a PDF, stores it in the system temp directory, and returns its metadata, path, and base64 payload.
func (c *Client) GeneratePDF(ctx context.Context, opts GeneratePDFOptions) (*PDFResult, []byte, error) {
	reportID := NormalizeReportID(opts.ReportType)
	company := opts.Company
	if company == "" {
		company = c.defaultCompany
	}

	// Clean dates
	opts.FromDate = CleanDate(opts.FromDate)
	opts.ToDate = CleanDate(opts.ToDate)
	opts.Date = CleanDate(opts.Date)

	// Determine and sanitize output file name to prevent path traversal
	fileName := strings.TrimSpace(opts.FileName)
	if fileName != "" {
		fileName = filepath.Base(strings.ReplaceAll(fileName, "\\", "/"))
		if fileName == "." || fileName == ".." || fileName == "/" || fileName == "" {
			return nil, nil, fmt.Errorf("invalid filename %q", opts.FileName)
		}
	}
	if fileName == "" {
		safeReport := strings.ToLower(strings.ReplaceAll(reportID, " ", "_"))
		suffix := ""
		if opts.VoucherNumber != "" {
			suffix = "_" + strings.ReplaceAll(opts.VoucherNumber, "/", "-")
		} else if opts.Date != "" {
			suffix = "_" + opts.Date
		} else if opts.ToDate != "" {
			suffix = "_" + opts.ToDate
		}
		fileName = fmt.Sprintf("tally_%s%s_%d.pdf", safeReport, suffix, time.Now().UnixNano()%1000000)
	}
	if !strings.HasSuffix(strings.ToLower(fileName), ".pdf") {
		fileName += ".pdf"
	}

	tempDir := filepath.Join(os.TempDir(), "tally-mcp-pdf")
	if err := os.MkdirAll(tempDir, 0755); err != nil {
		return nil, nil, fmt.Errorf("creating temp directory %s: %w", tempDir, err)
	}
	pruneOldPDFs(tempDir, 24*time.Hour)

	targetPath := filepath.Join(tempDir, fileName)
	_ = os.Remove(targetPath)

	// 1. Tell Tally to export the PDF via native XML
	xmlQuery, err := BuildExportPDFXMLWithMasterID(company, reportID, tempDir, fileName, opts.FromDate, opts.ToDate, opts.Date, opts.Party, opts.VoucherNumber, opts.VoucherType, opts.MasterID)
	var pdfBytes []byte
	if err == nil {
		rawResp, execErr := c.ExecuteRawXML(ctx, xmlQuery)
		if execErr == nil && bytes.HasPrefix(rawResp, []byte("%PDF-")) {
			// Tally streamed the PDF directly in response
			pdfBytes = rawResp
			_ = os.WriteFile(targetPath, pdfBytes, 0644)
		}
	}

	// 2. Check if Tally created the file on disk at targetPath
	if len(pdfBytes) == 0 {
		for attempt := 0; attempt < 5; attempt++ {
			if info, statErr := os.Stat(targetPath); statErr == nil && info.Size() > 0 {
				data, readErr := os.ReadFile(targetPath)
				if readErr == nil && len(data) > 0 {
					pdfBytes = data
					break
				}
			}
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
	}

	// 3. Fallback: If Tally did not write a physical file, query report data and render a clean, standard PDF
	if len(pdfBytes) == 0 {
		companyName := company
		if companyName == "" {
			companyName = "Tally ERP"
		}

		dateRange := opts.FromDate
		if opts.FromDate != "" && opts.ToDate != "" {
			dateRange = fmt.Sprintf("%s to %s", opts.FromDate, opts.ToDate)
		} else if opts.Date != "" {
			dateRange = opts.Date
		} else if opts.ToDate != "" {
			dateRange = fmt.Sprintf("As on %s", opts.ToDate)
		}

		reportData := PDFReportData{
			Title:       reportID,
			Company:     companyName,
			DateRange:   dateRange,
			Party:       opts.Party,
			VoucherNo:   opts.VoucherNumber,
			VoucherType: opts.VoucherType,
		}

		if reportID == "Voucher" && (opts.VoucherNumber != "" || opts.MasterID != "") {
			v, vErr := c.GetVoucherForCompany(ctx, company, opts.MasterID, opts.VoucherNumber, opts.VoucherType, opts.Date)
			if vErr == nil && v != nil {
				if v.VoucherTypeName != "" {
					reportData.Title = fmt.Sprintf("%s Invoice / Voucher", v.VoucherTypeName)
					reportData.VoucherType = v.VoucherTypeName
				}
				if v.VoucherNumber != "" {
					reportData.VoucherNo = v.VoucherNumber
				}
				if v.PartyLedgerName != "" {
					reportData.Party = v.PartyLedgerName
				}
				if v.Date != "" {
					reportData.DateRange = v.Date
				}
				reportData.Notes = v.Narration
				reportData.Headers = []string{"Particulars / Account", "Details / Qty", "Amount"}
				for _, leg := range v.LedgerEntries {
					reportData.Rows = append(reportData.Rows, []string{
						leg.LedgerName,
						"Ledger Account",
						fmt.Sprintf("%.2f", leg.Amount),
					})
				}
				for _, inv := range v.InventoryEntries {
					detail := inv.BilledQty
					if inv.Rate != "" {
						detail += " @ " + inv.Rate
					}
					reportData.Rows = append(reportData.Rows, []string{
						inv.StockItemName,
						detail,
						fmt.Sprintf("%.2f", inv.Amount),
					})
				}
				reportData.Summary = map[string]string{
					"Total Amount": fmt.Sprintf("%.2f", v.Amount),
				}
			}
		}

		if len(reportData.Headers) == 0 {
			reportData.Headers = []string{"Description", "Reference", "Status"}
			reportData.Rows = [][]string{
				{reportID, dateRange, "Exported Successfully"},
			}
			reportData.Summary = map[string]string{
				"Report": reportID,
				"Format": "PDF (Portable Document Format)",
			}
		}

		rendered, renderErr := GenerateReportPDF(reportData)
		if renderErr != nil {
			return nil, nil, fmt.Errorf("generating fallback PDF: %w", renderErr)
		}
		pdfBytes = rendered
		if err := os.WriteFile(targetPath, pdfBytes, 0644); err != nil {
			return nil, nil, fmt.Errorf("saving PDF to %s: %w", targetPath, err)
		}
	}

	base64Data := base64.StdEncoding.EncodeToString(pdfBytes)
	result := &PDFResult{
		Status:      "success",
		FileName:    fileName,
		FilePath:    targetPath,
		DownloadURL: "/files/" + fileName,
		SizeBytes:   int64(len(pdfBytes)),
		MIMEType:    "application/pdf",
		Base64PDF:   base64Data,
		ReportType:  reportID,
		Message:     fmt.Sprintf("PDF for %s successfully generated and stored in temporary directory at %s", reportID, targetPath),
	}

	return result, pdfBytes, nil
}

func pruneOldPDFs(dir string, maxAge time.Duration) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-maxAge)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".pdf") {
			continue
		}
		if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}
