package tally_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tally-mcp/internal/config"
	"tally-mcp/internal/tally"
)

func TestSanitizeTallyResponseXML_ZeroCopyAndEdgeCases(t *testing.T) {
	t.Run("clean input returns identical backing slice with zero allocs", func(t *testing.T) {
		clean := []byte("<ENVELOPE>\n\t<LEDGER NAME=\"Cash &amp; Bank\">&#9;&#10;&#13;&#32;&#x20;&#x09;&#x0A;&#x0D;OK</LEDGER>\r\n</ENVELOPE>")
		out := tally.SanitizeTallyResponseXML(clean)
		if !bytes.Equal(out, clean) {
			t.Fatalf("expected clean output unchanged, got %q", string(out))
		}
		if len(out) > 0 && &out[0] != &clean[0] {
			t.Fatalf("expected clean fast path to avoid copying slice")
		}
	})

	t.Run("strips illegal refs and control bytes without mutating input", func(t *testing.T) {
		orig := []byte("A&#0;B&#4;C&#00011;D&#12;E&#14;F&#31;G&#x0;H&#x0B;I&#X1f;J\x00\x04\x1FK&#9;&#10;&#13;&#32;&#x20;&;&#;&#x;L")
		origCopy := append([]byte(nil), orig...)
		out := tally.SanitizeTallyResponseXML(orig)
		expected := "ABCDEFGHIJK&#9;&#10;&#13;&#32;&#x20;&;&#;&#x;L"
		if string(out) != expected {
			t.Fatalf("got %q, want %q", string(out), expected)
		}
		if !bytes.Equal(orig, origCopy) {
			t.Fatalf("SanitizeTallyResponseXML mutated caller's input slice")
		}
	})
}

func TestCheckTallyError_FastPathAndErrors(t *testing.T) {
	if err := tally.CheckTallyError([]byte("<ENVELOPE><BODY><DATA><LEDGER>Cash</LEDGER></DATA></BODY></ENVELOPE>")); err != nil {
		t.Fatalf("expected nil error for clean XML, got %v", err)
	}
	if err := tally.CheckTallyError([]byte("<RESPONSE><EXCEPTIONS>0</EXCEPTIONS><STATUS>1</STATUS></RESPONSE>")); err != nil {
		t.Fatalf("expected nil error for zero exceptions, got %v", err)
	}
	if err := tally.CheckTallyError([]byte("<RESPONSE><lineerror>Company does not exist</lineerror></RESPONSE>")); err == nil || !strings.Contains(err.Error(), "Company does not exist") {
		t.Fatalf("expected lineerror extracted case-insensitively, got %v", err)
	}
	if err := tally.CheckTallyError([]byte("<RESPONSE><STATUS>0</STATUS></RESPONSE>")); err == nil {
		t.Fatalf("expected error for <STATUS>0</STATUS>")
	}
}

func TestMemoryCache_MaxEntriesAndPruneExpired(t *testing.T) {
	c := tally.NewMemoryCache(50 * time.Millisecond)
	c.SetMaxEntries(3)

	c.SetWithTTL("k1", 1, 20*time.Millisecond)
	c.SetWithTTL("k2", 2, 100*time.Millisecond)
	c.SetWithTTL("k3", 3, 200*time.Millisecond)
	// Adding k4 should evict k1 (earliest expiring)
	c.SetWithTTL("k4", 4, 300*time.Millisecond)

	if c.Size() != 3 {
		t.Fatalf("expected cache size capped at 3, got %d", c.Size())
	}
	if _, ok := c.Get("k1"); ok {
		t.Fatalf("expected earliest-expiring key k1 to be evicted")
	}
	if _, ok := c.Get("k4"); !ok {
		t.Fatalf("expected newly inserted key k4 to be present")
	}

	// Wait for all remaining keys to expire and verify PruneExpired clears them
	time.Sleep(320 * time.Millisecond)
	removed := c.PruneExpired()
	if removed != 3 {
		t.Fatalf("expected 3 expired keys pruned, got %d", removed)
	}
	if c.Size() != 0 {
		t.Fatalf("expected empty cache after prune, got %d", c.Size())
	}

	// Verify StartCleanup cleans up and exits on cancel
	ctx, cancel := context.WithCancel(context.Background())
	c.SetWithTTL("temp", "val", 15*time.Millisecond)
	c.StartCleanup(ctx, 20*time.Millisecond)
	time.Sleep(70 * time.Millisecond)
	cancel()
	if c.Size() != 0 {
		t.Fatalf("expected background cleanup to remove expired key, size=%d", c.Size())
	}
}

func TestClientIsRunning_ShortTTLCache(t *testing.T) {
	var hits atomic.Int32
	client := tally.NewClient(config.TallyConfig{
		URL:            "http://localhost:9000",
		TimeoutSeconds: 5,
	})
	client.SetTransport(roundTripFunc(func(req *http.Request) *http.Response {
		hits.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`<ENVELOPE><BODY><DATA><COLLECTION><COMPANY><NAME>Demo</NAME></COMPANY></COLLECTION></DATA></BODY></ENVELOPE>`)),
			Header:     make(http.Header),
		}
	}))

	ctx := context.Background()
	for i := 0; i < 5; i++ {
		if !client.IsRunning(ctx) {
			t.Fatalf("expected IsRunning=true on call %d", i)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected 5 rapid IsRunning calls to hit Tally once via cache, got %d hits", got)
	}
}

func BenchmarkSanitizeTallyResponseXML_Clean1MB(b *testing.B) {
	chunk := []byte(`<VOUCHER VCHTYPE="Sales"><DATE>20260401</DATE><PARTYLEDGERNAME>Acme Corp &amp; Sons</PARTYLEDGERNAME><AMOUNT>-12500.00</AMOUNT></VOUCHER>`)
	payload := bytes.Repeat(chunk, (1024*1024)/len(chunk))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = tally.SanitizeTallyResponseXML(payload)
	}
}

func BenchmarkCheckTallyError_Clean1MB(b *testing.B) {
	chunk := []byte(`<VOUCHER VCHTYPE="Sales"><DATE>20260401</DATE><PARTYLEDGERNAME>Acme Corp &amp; Sons</PARTYLEDGERNAME><AMOUNT>-12500.00</AMOUNT></VOUCHER>`)
	payload := bytes.Repeat(chunk, (1024*1024)/len(chunk))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := tally.CheckTallyError(payload); err != nil {
			b.Fatal(err)
		}
	}
}
