package updater

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

// AutoUpdateState describes the live phase of the background auto-updater.
type AutoUpdateState string

const (
	StateIdle            AutoUpdateState = "idle"
	StateChecking        AutoUpdateState = "checking"
	StateUpToDate        AutoUpdateState = "up_to_date"
	StateUpdateAvailable AutoUpdateState = "update_available"
	StateDownloading     AutoUpdateState = "downloading"
	StateInstalling      AutoUpdateState = "installing"
	StateRestarting      AutoUpdateState = "restarting"
	StateError           AutoUpdateState = "error"
)

const (
	maxRateLimitPause = time.Hour
	maxApplyBackoff   = time.Hour
)

// AutoConfig configures the background automatic update checker and applier.
type AutoConfig struct {
	CurrentVersion string
	Repo           string
	APIBaseURL     string
	CheckOnStartup bool
	StartupDelay   time.Duration
	Interval       time.Duration
	AutoApply      bool

	ApplyFn       func(ctx context.Context, info *UpdateInfo) error
	OnAvailableFn func(info *UpdateInfo)
	OnUpdatingFn  func(info *UpdateInfo)
	OnRestartFn   func(info *UpdateInfo) error
	OnErrorFn     func(info *UpdateInfo, err error)
	Logf          func(format string, args ...any)
}

// AutoStatus is a thread-safe snapshot of the background auto-updater's state.
type AutoStatus struct {
	State                AutoUpdateState `json:"state,omitempty"`
	CurrentVersion       string          `json:"current_version"`
	Repo                 string          `json:"repo,omitempty"`
	AutoApply            bool            `json:"auto_apply"`
	CheckIntervalSeconds int             `json:"check_interval_seconds"`
	LastCheckedAt        time.Time       `json:"last_checked_at,omitempty"`
	NextCheckAt          time.Time       `json:"next_check_at,omitempty"`
	LatestVersion        string          `json:"latest_version,omitempty"`
	UpdateAvailable      bool            `json:"update_available"`
	DownloadProgress     int             `json:"download_progress,omitempty"`
	PendingRestart       bool            `json:"pending_restart,omitempty"`
	ConsecutiveFailures  int             `json:"consecutive_failures,omitempty"`
	LastError            string          `json:"last_error,omitempty"`
}

// AutoUpdater periodically polls GitHub Releases for new versions using conditional
// ETag requests and, when AutoApply is enabled, downloads, installs, and restarts
// the application automatically.
type AutoUpdater struct {
	cfg                 AutoConfig
	mu                  sync.Mutex
	state               AutoUpdateState
	updating            bool
	lastETag            string
	notifiedTag         string
	lastErrMsg          string
	lastErrLogged       time.Time
	lastCheckedAt       time.Time
	nextCheckAt         time.Time
	latestVersion       string
	updateAvailable     bool
	downloadProgress    int
	pendingRestart      bool
	consecutiveFailures int
	failedTag           string
	applyBackoffUntil   time.Time
	rateLimitUntil      time.Time
}

// Status returns a snapshot of the auto-updater configuration and latest check result.
func (u *AutoUpdater) Status() AutoStatus {
	u.mu.Lock()
	defer u.mu.Unlock()
	return AutoStatus{
		State:                u.state,
		CurrentVersion:       u.cfg.CurrentVersion,
		Repo:                 strings.TrimSpace(u.cfg.Repo),
		AutoApply:            u.cfg.AutoApply,
		CheckIntervalSeconds: int(u.cfg.Interval / time.Second),
		LastCheckedAt:        u.lastCheckedAt,
		NextCheckAt:          u.nextCheckAt,
		LatestVersion:        u.latestVersion,
		UpdateAvailable:      u.updateAvailable,
		DownloadProgress:     u.downloadProgress,
		PendingRestart:       u.pendingRestart,
		ConsecutiveFailures:  u.consecutiveFailures,
		LastError:            u.lastErrMsg,
	}
}

// NewAutoUpdater constructs a new AutoUpdater with sensible defaults.
func NewAutoUpdater(cfg AutoConfig) *AutoUpdater {
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}
	u := &AutoUpdater{
		cfg:   cfg,
		state: StateIdle,
	}
	if u.cfg.ApplyFn == nil {
		u.cfg.ApplyFn = func(ctx context.Context, info *UpdateInfo) error {
			return ApplyUpdate(ctx, info, func(downloaded, total int64) {
				if total > 0 {
					pct := int((downloaded * 100) / total)
					if pct > 100 {
						pct = 100
					}
					u.mu.Lock()
					u.downloadProgress = pct
					if pct >= 100 {
						u.state = StateInstalling
					}
					u.mu.Unlock()
				}
			})
		}
	}
	return u
}

// Run starts the periodic update check loop and blocks until ctx is canceled
// or an automatic update triggers a restart.
func (u *AutoUpdater) Run(ctx context.Context) {
	repo := strings.TrimSpace(u.cfg.Repo)
	if repo == "" || repo == "owner/tally-mcp" {
		return
	}

	if u.cfg.CheckOnStartup {
		if u.cfg.StartupDelay > 0 {
			u.updateNextCheckAt(time.Now().UTC().Add(u.cfg.StartupDelay))
			timer := time.NewTimer(u.cfg.StartupDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		if u.CheckOnce(ctx) {
			return
		}
	}

	if u.cfg.Interval <= 0 {
		return
	}

	ticker := time.NewTicker(u.cfg.Interval)
	defer ticker.Stop()

	u.updateNextCheckAt(time.Now().UTC().Add(u.cfg.Interval))

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if u.CheckOnce(ctx) {
				return
			}
			u.updateNextCheckAt(time.Now().UTC().Add(u.cfg.Interval))
		}
	}
}

func (u *AutoUpdater) updateNextCheckAt(candidate time.Time) {
	u.mu.Lock()
	defer u.mu.Unlock()
	next := candidate
	if !u.rateLimitUntil.IsZero() && u.rateLimitUntil.After(next) {
		next = u.rateLimitUntil
	}
	if !u.applyBackoffUntil.IsZero() && u.applyBackoffUntil.After(next) {
		next = u.applyBackoffUntil
	}
	u.nextCheckAt = next
}

// CheckOnce performs a single update check (and auto-apply + restart if configured).
// It returns true if a restart was initiated and polling should stop.
func (u *AutoUpdater) CheckOnce(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}

	now := time.Now().UTC()

	u.mu.Lock()
	if u.updating {
		u.mu.Unlock()
		return false
	}
	if !u.rateLimitUntil.IsZero() && now.Before(u.rateLimitUntil) {
		u.mu.Unlock()
		return false
	}
	u.updating = true
	u.state = StateChecking
	etag := u.lastETag
	u.mu.Unlock()

	defer func() {
		u.mu.Lock()
		u.updating = false
		u.mu.Unlock()
	}()

	checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	rel, newETag, notModified, err := fetchLatestReleaseWithETag(checkCtx, u.cfg.APIBaseURL, u.cfg.Repo, etag)
	cancel()

	checkedAt := time.Now().UTC()
	u.mu.Lock()
	u.lastCheckedAt = checkedAt
	u.mu.Unlock()

	if err != nil {
		var rlErr *RateLimitError
		if errors.As(err, &rlErr) {
			resumeAt := rlErr.ResetAt.UTC()
			maxUntil := checkedAt.Add(maxRateLimitPause)
			if resumeAt.After(maxUntil) {
				resumeAt = maxUntil
			}
			if resumeAt.Before(checkedAt) {
				resumeAt = checkedAt.Add(time.Minute)
			}
			u.mu.Lock()
			u.rateLimitUntil = resumeAt
			u.nextCheckAt = resumeAt
			u.state = StateError
			u.mu.Unlock()
		} else {
			u.setState(StateError)
		}
		u.logThrottledError(fmt.Sprintf("Auto-update check failed: %v", err))
		return false
	}

	if notModified || rel == nil {
		u.clearError()
		u.mu.Lock()
		if u.updateAvailable {
			u.state = StateUpdateAvailable
		} else {
			u.state = StateUpToDate
		}
		u.mu.Unlock()
		return false
	}

	if rel.Draft || rel.Prerelease {
		u.clearError()
		u.mu.Lock()
		u.lastETag = newETag
		u.state = StateUpToDate
		u.mu.Unlock()
		return false
	}

	asset, err := SelectMatchingAsset(rel.Assets)
	if err != nil {
		u.setState(StateError)
		u.logThrottledError(fmt.Sprintf("Auto-update asset selection failed: %v", err))
		return false
	}

	var checksumsURL string
	for _, a := range rel.Assets {
		if strings.EqualFold(a.Name, "checksums.txt") {
			checksumsURL = a.BrowserDownloadURL
			break
		}
	}

	info := &UpdateInfo{
		HasUpdate:      IsNewerVersion(u.cfg.CurrentVersion, rel.TagName),
		CurrentVersion: u.cfg.CurrentVersion,
		LatestVersion:  rel.TagName,
		ReleaseName:    rel.Name,
		ReleaseNotes:   rel.Body,
		PublishedAt:    rel.PublishedAt,
		AssetURL:       asset.BrowserDownloadURL,
		AssetName:      asset.Name,
		AssetSize:      asset.Size,
		ChecksumsURL:   checksumsURL,
	}

	u.mu.Lock()
	u.latestVersion = info.LatestVersion
	u.updateAvailable = info.HasUpdate
	u.rateLimitUntil = time.Time{}
	u.mu.Unlock()

	if !info.HasUpdate {
		u.clearError()
		u.mu.Lock()
		u.lastETag = newETag
		u.state = StateUpToDate
		u.mu.Unlock()
		return false
	}

	if !u.cfg.AutoApply {
		u.clearError()
		u.mu.Lock()
		u.lastETag = newETag
		u.state = StateUpdateAvailable
		alreadyNotified := u.notifiedTag == info.LatestVersion
		if !alreadyNotified {
			u.notifiedTag = info.LatestVersion
		}
		u.mu.Unlock()

		if !alreadyNotified && u.cfg.OnAvailableFn != nil {
			u.cfg.OnAvailableFn(info)
		}
		return false
	}

	// Respect failure backoff for the same release tag, but reset immediately if a newer tag arrived
	u.mu.Lock()
	if u.failedTag != "" && u.failedTag != info.LatestVersion {
		u.failedTag = ""
		u.consecutiveFailures = 0
		u.applyBackoffUntil = time.Time{}
	}
	if !u.applyBackoffUntil.IsZero() && time.Now().UTC().Before(u.applyBackoffUntil) {
		if u.lastErrMsg != "" {
			u.state = StateError
		} else {
			u.state = StateUpdateAvailable
		}
		u.mu.Unlock()
		return false
	}
	u.state = StateDownloading
	u.downloadProgress = 0
	u.mu.Unlock()

	u.cfg.Logf("[INFO] New version %s found (current: %s). Downloading and installing update...", info.LatestVersion, u.cfg.CurrentVersion)
	if u.cfg.OnUpdatingFn != nil {
		u.cfg.OnUpdatingFn(info)
	}

	applyCtx, applyCancel := context.WithTimeout(ctx, 10*time.Minute)
	err = u.cfg.ApplyFn(applyCtx, info)
	applyCancel()

	if err != nil {
		if errors.Is(err, ErrUpdateInProgress) {
			u.setState(StateUpdateAvailable)
			return false
		}
		// Do not advance ETag on failure so the next poll retries cleanly after backoff.
		u.recordApplyFailure(info.LatestVersion)
		if u.logThrottledError(fmt.Sprintf("Auto-update to %s failed: %v", info.LatestVersion, err)) && u.cfg.OnErrorFn != nil {
			u.cfg.OnErrorFn(info, err)
		}
		return false
	}

	u.mu.Lock()
	u.lastETag = newETag
	u.lastErrMsg = ""
	u.consecutiveFailures = 0
	u.failedTag = ""
	u.applyBackoffUntil = time.Time{}
	u.downloadProgress = 100
	u.pendingRestart = true
	u.state = StateRestarting
	u.mu.Unlock()

	u.cfg.Logf("[INFO] Successfully installed update %s. Restarting automatically...", info.LatestVersion)

	if u.cfg.OnRestartFn != nil {
		if err := u.cfg.OnRestartFn(info); err != nil {
			u.setState(StateError)
			u.logThrottledError(fmt.Sprintf("Automatic restart after update to %s failed: %v", info.LatestVersion, err))
			if u.cfg.OnErrorFn != nil {
				u.cfg.OnErrorFn(info, err)
			}
			return false
		}
		return true
	}

	return false
}

func (u *AutoUpdater) recordApplyFailure(tag string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.state = StateError
	u.downloadProgress = 0
	if u.failedTag != tag {
		u.failedTag = tag
		u.consecutiveFailures = 1
	} else {
		u.consecutiveFailures++
	}

	// First failure retries on the very next poll interval; subsequent consecutive
	// failures for the same tag back off exponentially (2x, 4x, ...) up to 1 hour.
	if u.consecutiveFailures > 1 && u.cfg.Interval > 0 {
		shift := u.consecutiveFailures - 1
		if shift > 6 {
			shift = 6
		}
		delay := u.cfg.Interval * time.Duration(1<<shift)
		if delay > maxApplyBackoff {
			delay = maxApplyBackoff
		}
		u.applyBackoffUntil = time.Now().UTC().Add(delay)
		u.nextCheckAt = u.applyBackoffUntil
	} else {
		u.applyBackoffUntil = time.Time{}
	}
}

func (u *AutoUpdater) setState(s AutoUpdateState) {
	u.mu.Lock()
	u.state = s
	u.mu.Unlock()
}

func (u *AutoUpdater) logThrottledError(msg string) bool {
	u.mu.Lock()
	shouldLog := msg != u.lastErrMsg || time.Since(u.lastErrLogged) >= 5*time.Minute
	if shouldLog {
		u.lastErrMsg = msg
		u.lastErrLogged = time.Now()
	}
	u.mu.Unlock()

	if shouldLog {
		u.cfg.Logf("[WARN] %s", msg)
	}
	return shouldLog
}

func (u *AutoUpdater) clearError() {
	u.mu.Lock()
	u.lastErrMsg = ""
	u.mu.Unlock()
}
