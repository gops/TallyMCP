package tally

import (
	"context"
	"sync"
	"time"
)

// PacerStats reports live rate-limiting and anti-hang cooldown metrics for /health and diagnostics.
type PacerStats struct {
	ThrottleMs          int64 `json:"throttle_ms"`
	MaxRPM              int   `json:"max_rpm"`
	RequestsLastMinute  int   `json:"requests_last_minute"`
	ConsecutiveTimeouts int   `json:"consecutive_timeouts"`
	CooldownRemainingMs int64 `json:"cooldown_remaining_ms"`
}

// tallyPacer coordinates anti-hang pacing for TallyPrime's single-threaded XML/UI engine:
//  1. Minimum inter-query spacing (baseThrottle) applied lazily before the next request
//  2. Adaptive proportional cooldown after slow queries (25% of execution time, capped at adaptiveMax)
//  3. Sustained sliding-window rate limit (maxRPM per window)
//  4. Escalating post-timeout recovery pause (timeoutCooldown * min(consecutiveTimeouts, 3))
//     so TallyPrime finishes unwinding an aborted C++ TDL evaluation before the next query arrives.
type tallyPacer struct {
	mu                  sync.Mutex
	baseThrottle        time.Duration
	adaptiveMax         time.Duration
	timeoutCooldown     time.Duration
	maxRPM              int
	window              time.Duration
	nextAllowedAt       time.Time
	consecutiveTimeouts int
	recentDispatches    []time.Time
}

type pacerConfig struct {
	BaseThrottle    time.Duration
	AdaptiveMax     time.Duration
	TimeoutCooldown time.Duration
	MaxRPM          int
	Window          time.Duration
}

func newTallyPacer(cfg pacerConfig) *tallyPacer {
	win := cfg.Window
	if win <= 0 {
		win = time.Minute
	}
	return &tallyPacer{
		baseThrottle:    cfg.BaseThrottle,
		adaptiveMax:     cfg.AdaptiveMax,
		timeoutCooldown: cfg.TimeoutCooldown,
		maxRPM:          cfg.MaxRPM,
		window:          win,
	}
}

// Wait blocks until pacing cooldowns and the sliding-window RPM budget allow the next Tally dispatch,
// or until ctx is canceled/exceeds its deadline. Returns how long it waited.
func (p *tallyPacer) Wait(ctx context.Context) (time.Duration, error) {
	if p == nil {
		return 0, nil
	}
	start := time.Now()
	for {
		now := time.Now()
		p.mu.Lock()
		p.pruneDispatchesLocked(now)

		target := p.nextAllowedAt
		if p.maxRPM > 0 && len(p.recentDispatches) >= p.maxRPM {
			rpmReady := p.recentDispatches[0].Add(p.window)
			if rpmReady.After(target) {
				target = rpmReady
			}
		}

		if !target.After(now) {
			if p.maxRPM > 0 {
				p.recentDispatches = append(p.recentDispatches, now)
			}
			p.mu.Unlock()
			return time.Since(start), nil
		}
		waitDur := target.Sub(now)
		p.mu.Unlock()

		timer := time.NewTimer(waitDur)
		select {
		case <-timer.C:
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return time.Since(start), ctx.Err()
		}
	}
}

// RecordSuccess resets consecutive timeout backoff and schedules a UI-breathing cooldown
// proportional to the completed query's execution duration.
func (p *tallyPacer) RecordSuccess(execDur time.Duration) time.Duration {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	p.consecutiveTimeouts = 0
	cooldown := p.baseThrottle
	if p.adaptiveMax > 0 && execDur > 0 {
		adaptive := execDur / 4
		if adaptive > p.adaptiveMax {
			adaptive = p.adaptiveMax
		}
		if adaptive > cooldown {
			cooldown = adaptive
		}
	}
	if cooldown > 0 {
		next := time.Now().Add(cooldown)
		if next.After(p.nextAllowedAt) {
			p.nextAllowedAt = next
		}
	}
	return cooldown
}

// RecordTimeout increments consecutive timeout tracking and schedules an escalating recovery pause
// (1x, 2x, 3x timeoutCooldown) so TallyPrime finishes unwinding its aborted TDL evaluation.
func (p *tallyPacer) RecordTimeout() (consecutive int, cooldown time.Duration) {
	if p == nil {
		return 0, 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	p.consecutiveTimeouts++
	mult := p.consecutiveTimeouts
	if mult > 3 {
		mult = 3
	}
	cooldown = p.timeoutCooldown * time.Duration(mult)
	if cooldown < p.baseThrottle {
		cooldown = p.baseThrottle
	}
	if cooldown > 0 {
		next := time.Now().Add(cooldown)
		if next.After(p.nextAllowedAt) {
			p.nextAllowedAt = next
		}
	}
	return p.consecutiveTimeouts, cooldown
}

// RecordFailure schedules the base inter-query cooldown after a non-timeout error so retry loops
// cannot hammer Tally.
func (p *tallyPacer) RecordFailure() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.baseThrottle > 0 {
		next := time.Now().Add(p.baseThrottle)
		if next.After(p.nextAllowedAt) {
			p.nextAllowedAt = next
		}
	}
}

// Stats returns a thread-safe snapshot of current pacing and cooldown state.
func (p *tallyPacer) Stats() PacerStats {
	if p == nil {
		return PacerStats{}
	}
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()

	p.pruneDispatchesLocked(now)
	var remainingMs int64
	if p.nextAllowedAt.After(now) {
		remainingMs = p.nextAllowedAt.Sub(now).Milliseconds()
		if remainingMs == 0 {
			remainingMs = 1
		}
	}
	return PacerStats{
		ThrottleMs:          p.baseThrottle.Milliseconds(),
		MaxRPM:              p.maxRPM,
		RequestsLastMinute:  len(p.recentDispatches),
		ConsecutiveTimeouts: p.consecutiveTimeouts,
		CooldownRemainingMs: remainingMs,
	}
}

func (p *tallyPacer) pruneDispatchesLocked(now time.Time) {
	if len(p.recentDispatches) == 0 {
		return
	}
	cutoff := now.Add(-p.window)
	keep := 0
	for keep < len(p.recentDispatches) && !p.recentDispatches[keep].After(cutoff) {
		keep++
	}
	if keep > 0 {
		remaining := len(p.recentDispatches) - keep
		copy(p.recentDispatches, p.recentDispatches[keep:])
		p.recentDispatches = p.recentDispatches[:remaining]
	}
}
