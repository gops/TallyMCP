package tally

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tally-mcp/internal/config"
)

func TestClientTransportAntiHangSettings(t *testing.T) {
	client := NewClient(config.TallyConfig{URL: "http://localhost:9000"})
	tr, ok := client.httpClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", client.httpClient.Transport)
	}
	if !tr.DisableKeepAlives {
		t.Errorf("expected DisableKeepAlives=true to prevent TallyPrime keep-alive stalls")
	}
	if tr.MaxConnsPerHost != 1 {
		t.Errorf("expected MaxConnsPerHost=1, got %d", tr.MaxConnsPerHost)
	}
	if tr.MaxIdleConns != 0 || tr.MaxIdleConnsPerHost >= 0 {
		t.Errorf("expected idle connection pooling disabled, got MaxIdleConns=%d MaxIdleConnsPerHost=%d", tr.MaxIdleConns, tr.MaxIdleConnsPerHost)
	}

	// Verify live HTTP request sends Connection: close.
	var sawClose atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Connection"), "close") || r.Close {
			sawClose.Store(true)
		}
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<ENVELOPE><BODY><DATA></DATA></BODY></ENVELOPE>`))
	}))
	defer srv.Close()

	liveClient := NewClient(config.TallyConfig{URL: srv.URL, DisableThrottle: true})
	if _, err := liveClient.ExecuteRawXML(context.Background(), `<ENVELOPE></ENVELOPE>`); err != nil {
		t.Fatalf("ExecuteRawXML failed: %v", err)
	}
	if !sawClose.Load() {
		t.Errorf("expected outbound Tally request to use Connection: close")
	}
}

func TestIsRunning_NeverBypassesQuerySemWhenBusy(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var hits atomic.Int32
	var maxConcurrent atomic.Int32
	var active atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		cur := active.Add(1)
		defer active.Add(-1)
		for {
			prev := maxConcurrent.Load()
			if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
				break
			}
		}
		_, _ = io.ReadAll(r.Body)
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<ENVELOPE><BODY><DATA></DATA></BODY></ENVELOPE>`))
	}))
	defer srv.Close()

	client := NewClient(config.TallyConfig{
		URL:             srv.URL,
		DisableThrottle: true,
	})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = client.ExecuteRawXML(context.Background(), `<ENVELOPE></ENVELOPE>`)
	}()
	<-started

	// Call IsRunning multiple times while ExecuteRawXML holds querySem; must NOT fire parallel probes.
	for i := 0; i < 5; i++ {
		if !client.IsRunning(context.Background()) {
			t.Errorf("expected IsRunning=true while query is in flight")
		}
	}

	close(release)
	wg.Wait()

	if maxConcurrent.Load() > 1 {
		t.Fatalf("IsRunning fired a concurrent probe into Tally (maxConcurrent=%d)", maxConcurrent.Load())
	}
	if hits.Load() != 1 {
		t.Fatalf("expected only 1 HTTP hit (the active query), got %d", hits.Load())
	}
}

func TestTallyPacer_ThrottleAdaptiveRPMAndTimeoutBackoff(t *testing.T) {
	t.Run("LazyBaseThrottleAndAdaptiveCooldown", func(t *testing.T) {
		p := newTallyPacer(pacerConfig{
			BaseThrottle:    30 * time.Millisecond,
			AdaptiveMax:     100 * time.Millisecond,
			TimeoutCooldown: 80 * time.Millisecond,
		})

		// First dispatch has 0 wait.
		w1, err := p.Wait(context.Background())
		if err != nil || w1 > 10*time.Millisecond {
			t.Fatalf("expected first Wait immediate, got wait=%v err=%v", w1, err)
		}

		// Record a fast query -> schedules baseThrottle (30ms).
		cd := p.RecordSuccess(10 * time.Millisecond)
		if cd != 30*time.Millisecond {
			t.Fatalf("expected baseThrottle 30ms, got %v", cd)
		}
		w2, err := p.Wait(context.Background())
		if err != nil || w2 < 20*time.Millisecond {
			t.Fatalf("expected second Wait >= 20ms, got wait=%v err=%v", w2, err)
		}

		// Record a slow 300ms query -> adaptive cooldown 300/4 = 75ms (< 100ms cap).
		cd = p.RecordSuccess(300 * time.Millisecond)
		if cd != 75*time.Millisecond {
			t.Fatalf("expected adaptive cooldown 75ms, got %v", cd)
		}

		// Record a very slow 1s query -> capped at AdaptiveMax (100ms).
		cd = p.RecordSuccess(1 * time.Second)
		if cd != 100*time.Millisecond {
			t.Fatalf("expected adaptive cooldown capped at 100ms, got %v", cd)
		}

		// Context cancellation during cooldown must unblock promptly.
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if _, err := p.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded during cooldown wait, got %v", err)
		}
	})

	t.Run("EscalatingTimeoutRecoveryBackoff", func(t *testing.T) {
		p := newTallyPacer(pacerConfig{
			BaseThrottle:    10 * time.Millisecond,
			TimeoutCooldown: 40 * time.Millisecond,
		})

		c1, d1 := p.RecordTimeout()
		if c1 != 1 || d1 != 40*time.Millisecond {
			t.Fatalf("expected 1st timeout -> 40ms, got c=%d d=%v", c1, d1)
		}
		c2, d2 := p.RecordTimeout()
		if c2 != 2 || d2 != 80*time.Millisecond {
			t.Fatalf("expected 2nd timeout -> 80ms, got c=%d d=%v", c2, d2)
		}
		c3, d3 := p.RecordTimeout()
		if c3 != 3 || d3 != 120*time.Millisecond {
			t.Fatalf("expected 3rd timeout -> 120ms, got c=%d d=%v", c3, d3)
		}
		// 4th timeout stays capped at 3x (120ms).
		c4, d4 := p.RecordTimeout()
		if c4 != 4 || d4 != 120*time.Millisecond {
			t.Fatalf("expected 4th timeout capped at 120ms, got c=%d d=%v", c4, d4)
		}

		// Success resets consecutive timeouts.
		p.RecordSuccess(5 * time.Millisecond)
		if st := p.Stats(); st.ConsecutiveTimeouts != 0 {
			t.Fatalf("expected ConsecutiveTimeouts reset to 0 after success, got %d", st.ConsecutiveTimeouts)
		}
	})

	t.Run("SlidingWindowRPM", func(t *testing.T) {
		p := newTallyPacer(pacerConfig{
			MaxRPM: 3,
			Window: 90 * time.Millisecond,
		})

		for i := 0; i < 3; i++ {
			if _, err := p.Wait(context.Background()); err != nil {
				t.Fatalf("dispatch %d failed: %v", i, err)
			}
		}
		// 4th call must wait for the 90ms window to roll over.
		start := time.Now()
		if _, err := p.Wait(context.Background()); err != nil {
			t.Fatalf("4th dispatch failed: %v", err)
		}
		elapsed := time.Since(start)
		if elapsed < 60*time.Millisecond {
			t.Fatalf("expected 4th dispatch to wait for RPM window (~90ms), elapsed=%v", elapsed)
		}
	})
}

func TestClientTimeoutRecoveryCooldownEndToEnd(t *testing.T) {
	var callNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		if callNum.Add(1) == 1 {
			// First call hangs until client times out.
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<ENVELOPE><BODY><DATA></DATA></BODY></ENVELOPE>`))
	}))
	defer srv.Close()

	client := NewClient(config.TallyConfig{
		URL:               srv.URL,
		DisableThrottle:   true,
		TimeoutCooldownMs: 120,
	})
	client.SetLogger(func(string, ...any) {})
	client.SetQueryTimeout(60 * time.Millisecond)

	// 1. Trigger a query timeout.
	_, err := client.ExecuteRawXML(context.Background(), `<ENVELOPE></ENVELOPE>`)
	var te *TallyError
	if !errors.As(err, &te) || te.Code != ErrCodeQueryTimeout {
		t.Fatalf("expected TALLY_QUERY_TIMEOUT on call 1, got %v", err)
	}
	st := client.PacerStats()
	if st.ConsecutiveTimeouts != 1 || st.CooldownRemainingMs <= 0 {
		t.Fatalf("expected active post-timeout recovery cooldown, got %+v", st)
	}

	// 2. Increase timeout and dispatch call 2; must pause for recovery cooldown before hitting Tally.
	client.SetQueryTimeout(2 * time.Second)
	start := time.Now()
	if _, err := client.ExecuteRawXML(context.Background(), `<ENVELOPE></ENVELOPE>`); err != nil {
		t.Fatalf("call 2 failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 90*time.Millisecond {
		t.Fatalf("expected call 2 to wait for ~120ms recovery cooldown, elapsed=%v", elapsed)
	}
	if st2 := client.PacerStats(); st2.ConsecutiveTimeouts != 0 {
		t.Fatalf("expected ConsecutiveTimeouts reset after recovery success, got %d", st2.ConsecutiveTimeouts)
	}
}

func TestBuildSyncDeltaXML_LedgersLeanProjection(t *testing.T) {
	xmlStr, err := BuildSyncDeltaXML(SyncDeltaOptions{
		Company:      "Acme Corp",
		EntityType:   "ledgers",
		SinceAlterID: 25,
	})
	if err != nil {
		t.Fatalf("BuildSyncDeltaXML(ledgers) failed: %v", err)
	}
	if _, err := ValidateAndSanitizeTallyXML(xmlStr); err != nil {
		t.Fatalf("generated ledger sync XML failed pre-flight validation: %v", err)
	}
	for _, forbidden := range []string{"LedGSTRegDetails.*", "BillAllocations.*"} {
		if strings.Contains(xmlStr, forbidden) {
			t.Errorf("expected lean ledger projection without wildcard %q", forbidden)
		}
	}
	for _, want := range []string{
		"LedGSTRegDetails.GSTIN",
		"BillAllocations.Name",
		"BillAllocations.BillType",
		"BillAllocations.Amount",
	} {
		if !strings.Contains(xmlStr, want) {
			t.Errorf("expected %q in ledger sync XML", want)
		}
	}
}
