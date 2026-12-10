package tally

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tally-mcp/internal/config"
)

type stubRoundTripper func(*http.Request) (*http.Response, error)

func (f stubRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestFetchSyncDeltaIncrementalAndPagination(t *testing.T) {
	client := NewClient(config.TallyConfig{
		URL:             "http://localhost:9000",
		DefaultCompany:  "Acme India Pvt Ltd",
		DisableThrottle: true,
		DisableCache:    true,
	})

	client.SetTransport(stubRoundTripper(func(r *http.Request) (*http.Response, error) {
		bodyBytes, _ := io.ReadAll(r.Body)
		reqBody := string(bodyBytes)
		var respXML string
		switch {
		case strings.Contains(reqBody, "SyncCompanyColl"):
			respXML = `<ENVELOPE><BODY><DATA><COLLECTION>
				<COMPANY NAME="Acme India Pvt Ltd"><GUID>comp-guid-1001</GUID><STATENAME>Maharashtra</STATENAME></COMPANY>
			</COLLECTION></DATA></BODY></ENVELOPE>`
		case strings.Contains(reqBody, "SyncLedgerColl"):
			respXML = `<ENVELOPE><BODY><DATA><COLLECTION>
				<LEDGER NAME="Zeta Corp"><GUID>led-guid-3</GUID><ALTERID>30</ALTERID><PARENT>Sundry Debtors</PARENT><LEDGSTREGDETAILS.LIST><GSTIN>27AAACZ1234F1Z5</GSTIN><STATE>Maharashtra</STATE></LEDGSTREGDETAILS.LIST></LEDGER>
				<LEDGER NAME="Alpha Old"><GUID>led-guid-1</GUID><ALTERID>10</ALTERID><PARENT>Sundry Debtors</PARENT></LEDGER>
				<LEDGER NAME="Beta Updated"><GUID>led-guid-2</GUID><ALTERID>20</ALTERID><PARENT>Sundry Creditors</PARENT><PARTYGSTIN>29AAACB9999K1Z2</PARTYGSTIN><INCOMETAXNUMBER>AAACB9999K</INCOMETAXNUMBER></LEDGER>
			</COLLECTION></DATA></BODY></ENVELOPE>`
		case strings.Contains(reqBody, "SyncVoucherColl"):
			respXML = `<ENVELOPE><BODY><DATA><COLLECTION>
				<VOUCHER><GUID>vch-guid-2</GUID><ALTERID>55</ALTERID><MASTERID>202</MASTERID><DATE>20260402</DATE><VOUCHERTYPENAME>Sales</VOUCHERTYPENAME><VOUCHERNUMBER>INV-2</VOUCHERNUMBER><ISCANCELLED>Yes</ISCANCELLED></VOUCHER>
				<VOUCHER><GUID>vch-guid-1</GUID><ALTERID>51</ALTERID><MASTERID>201</MASTERID><DATE>20260401</DATE><VOUCHERTYPENAME>Sales</VOUCHERTYPENAME><VOUCHERNUMBER>INV-1</VOUCHERNUMBER><ISCANCELLED>No</ISCANCELLED></VOUCHER>
			</COLLECTION></DATA></BODY></ENVELOPE>`
		default:
			respXML = `<ENVELOPE><BODY><DATA><COLLECTION></COLLECTION></DATA></BODY></ENVELOPE>`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(respXML)),
			Header:     make(http.Header),
		}, nil
	}))

	// 1. Ledgers with SinceAlterID=10, Limit=1 should filter out AlterID=10, sort ASC (20 then 30), and paginate cleanly.
	page1, err := client.FetchSyncDelta(context.Background(), SyncDeltaOptions{
		Company:      "Acme India Pvt Ltd",
		EntityType:   "ledgers",
		SinceAlterID: 10,
		Limit:        1,
		Offset:       0,
	})
	if err != nil {
		t.Fatalf("FetchSyncDelta(ledgers page1) failed: %v", err)
	}
	if page1.CompanyGUID != "comp-guid-1001" {
		t.Fatalf("expected company_guid comp-guid-1001, got %q", page1.CompanyGUID)
	}
	if page1.TotalMatched != 2 || page1.Returned != 1 || !page1.HasMore || page1.NextOffset == nil || *page1.NextOffset != 1 {
		t.Fatalf("unexpected pagination on page1: %+v", page1)
	}
	if page1.MaxAlterID != 20 {
		t.Fatalf("expected page1 MaxAlterID=20, got %d", page1.MaxAlterID)
	}

	page2, err := client.FetchSyncDelta(context.Background(), SyncDeltaOptions{
		Company:      "Acme India Pvt Ltd",
		EntityType:   "ledgers",
		SinceAlterID: 10,
		Limit:        1,
		Offset:       1,
	})
	if err != nil {
		t.Fatalf("FetchSyncDelta(ledgers page2) failed: %v", err)
	}
	if page2.HasMore || page2.MaxAlterID != 30 {
		t.Fatalf("unexpected page2: %+v", page2)
	}
	ledgers2 := page2.Items.([]LedgerItem)
	if len(ledgers2) != 1 || ledgers2[0].GSTIN != "27AAACZ1234F1Z5" || ledgers2[0].GUID != "led-guid-3" {
		t.Fatalf("expected TallyPrime 3.0 GSTIN fallback & GUID on page2 ledger, got %+v", ledgers2)
	}

	// 2. Vouchers should sort AlterID ASC and preserve IsCancelled flag.
	vRes, err := client.FetchSyncDelta(context.Background(), SyncDeltaOptions{
		Company:      "Acme India Pvt Ltd",
		EntityType:   "vouchers",
		SinceAlterID: 50,
		Limit:        10,
	})
	if err != nil {
		t.Fatalf("FetchSyncDelta(vouchers) failed: %v", err)
	}
	vouchers := vRes.Items.([]VoucherItem)
	if len(vouchers) != 2 || vouchers[0].AlterID != 51 || vouchers[1].AlterID != 55 || !vouchers[1].IsCancelled {
		t.Fatalf("unexpected vouchers delta result: %+v", vouchers)
	}
}


func TestBuildSyncDeltaXML_VouchersPushdownAndLeanProjection(t *testing.T) {
	xmlStr, err := BuildSyncDeltaXML(SyncDeltaOptions{
		Company:      "Acme & Co",
		EntityType:   "vouchers",
		SinceAlterID: 4200,
		FromDate:     "2026-04-01",
		ToDate:       "2026-04-14",
	})
	if err != nil {
		t.Fatalf("BuildSyncDeltaXML(vouchers) failed: %v", err)
	}

	// Must pass pre-flight XML / TDL guard cleanly.
	if _, err := ValidateAndSanitizeTallyXML(xmlStr); err != nil {
		t.Fatalf("generated voucher sync XML failed pre-flight validation: %v\nXML:\n%s", err, xmlStr)
	}

	// Verify date range and company pushdown into STATICVARIABLES.
	mustContain := []string{
		"<SVCURRENTCOMPANY>Acme &amp; Co</SVCURRENTCOMPANY>",
		`<SVFROMDATE TYPE="Date">20260401</SVFROMDATE>`,
		`<SVTODATE TYPE="Date">20260414</SVTODATE>`,
		"<FILTER>SyncVoucherFilter</FILTER>",
		`<SYSTEM TYPE="Formulae" NAME="SyncVoucherFilter">$$Number:$AlterID &gt; 4200 AND $Date &gt;= $$Date:"20260401" AND $Date &lt;= $$Date:"20260414"</SYSTEM>`,
		"AllLedgerEntries.LedgerName",
		"AllLedgerEntries.Amount",
		"AllLedgerEntries.BankAllocations.InstrumentNumber",
		"AllInventoryEntries.StockItemName",
		"AllInventoryEntries.BatchAllocations.GodownName",
		"AllInventoryEntries.AccountingAllocations.LedgerName",
	}
	for _, want := range mustContain {
		if !strings.Contains(xmlStr, want) {
			t.Errorf("expected voucher sync XML to contain %q, got:\n%s", want, xmlStr)
		}
	}

	// Verify lean projection: no wildcard sub-collection dumps.
	for _, forbidden := range []string{"AllLedgerEntries.*", "AllInventoryEntries.*"} {
		if strings.Contains(xmlStr, forbidden) {
			t.Errorf("expected lean voucher projection without wildcard %q, got:\n%s", forbidden, xmlStr)
		}
	}

	// Verify SinceAlterID == 0 with dates still emits typed dates and collection-level date filter.
	xmlFull, err := BuildSyncDeltaXML(SyncDeltaOptions{
		Company:    "Acme & Co",
		EntityType: "vouchers",
		FromDate:   "2026-04-01",
		ToDate:     "2026-04-14",
	})
	if err != nil {
		t.Fatalf("BuildSyncDeltaXML(vouchers full) failed: %v", err)
	}
	if _, err := ValidateAndSanitizeTallyXML(xmlFull); err != nil {
		t.Fatalf("generated full voucher sync XML failed pre-flight validation: %v\nXML:\n%s", err, xmlFull)
	}
	if !strings.Contains(xmlFull, `<FILTER>SyncVoucherFilter</FILTER>`) ||
		!strings.Contains(xmlFull, `<SYSTEM TYPE="Formulae" NAME="SyncVoucherFilter">$Date &gt;= $$Date:"20260401" AND $Date &lt;= $$Date:"20260414"</SYSTEM>`) {
		t.Errorf("expected SinceAlterID=0 with dates to emit date-only SyncVoucherFilter, got:\n%s", xmlFull)
	}
	if strings.Contains(xmlFull, "$AlterID") {
		t.Errorf("expected SinceAlterID=0 to omit $AlterID clause, got:\n%s", xmlFull)
	}
}

func TestBuildSyncDeltaXML_VoucherFilterCombinations(t *testing.T) {
	tests := []struct {
		name           string
		opts           SyncDeltaOptions
		mustContain    []string
		mustNotContain []string
	}{
		{
			name: "FromDate and ToDate only (single-day initial sync)",
			opts: SyncDeltaOptions{
				Company:    "Acme Corp",
				EntityType: "vouchers",
				FromDate:   "2025-04-01",
				ToDate:     "2025-04-01",
			},
			mustContain: []string{
				`<SVFROMDATE TYPE="Date">20250401</SVFROMDATE>`,
				`<SVTODATE TYPE="Date">20250401</SVTODATE>`,
				`<FILTER>SyncVoucherFilter</FILTER>`,
				`<SYSTEM TYPE="Formulae" NAME="SyncVoucherFilter">$Date &gt;= $$Date:"20250401" AND $Date &lt;= $$Date:"20250401"</SYSTEM>`,
			},
			mustNotContain: []string{"$AlterID"},
		},
		{
			name: "FromDate only",
			opts: SyncDeltaOptions{
				Company:    "Acme Corp",
				EntityType: "vouchers",
				FromDate:   "2025-04-01",
			},
			mustContain: []string{
				`<SVFROMDATE TYPE="Date">20250401</SVFROMDATE>`,
				`<FILTER>SyncVoucherFilter</FILTER>`,
				`<SYSTEM TYPE="Formulae" NAME="SyncVoucherFilter">$Date &gt;= $$Date:"20250401"</SYSTEM>`,
			},
			mustNotContain: []string{"SVTODATE", "$AlterID"},
		},
		{
			name: "ToDate only",
			opts: SyncDeltaOptions{
				Company:    "Acme Corp",
				EntityType: "vouchers",
				ToDate:     "2025-04-30",
			},
			mustContain: []string{
				`<SVTODATE TYPE="Date">20250430</SVTODATE>`,
				`<FILTER>SyncVoucherFilter</FILTER>`,
				`<SYSTEM TYPE="Formulae" NAME="SyncVoucherFilter">$Date &lt;= $$Date:"20250430"</SYSTEM>`,
			},
			mustNotContain: []string{"SVFROMDATE", "$AlterID"},
		},
		{
			name: "SinceAlterID only",
			opts: SyncDeltaOptions{
				Company:      "Acme Corp",
				EntityType:   "vouchers",
				SinceAlterID: 4200,
			},
			mustContain: []string{
				`<FILTER>SyncVoucherFilter</FILTER>`,
				`<SYSTEM TYPE="Formulae" NAME="SyncVoucherFilter">$$Number:$AlterID &gt; 4200</SYSTEM>`,
			},
			mustNotContain: []string{"SVFROMDATE", "SVTODATE", "$$Date"},
		},
		{
			name: "SinceAlterID plus FromDate and ToDate",
			opts: SyncDeltaOptions{
				Company:      "Acme Corp",
				EntityType:   "vouchers",
				SinceAlterID: 4200,
				FromDate:     "2025-04-01",
				ToDate:       "2025-04-14",
			},
			mustContain: []string{
				`<SVFROMDATE TYPE="Date">20250401</SVFROMDATE>`,
				`<SVTODATE TYPE="Date">20250414</SVTODATE>`,
				`<FILTER>SyncVoucherFilter</FILTER>`,
				`<SYSTEM TYPE="Formulae" NAME="SyncVoucherFilter">$$Number:$AlterID &gt; 4200 AND $Date &gt;= $$Date:"20250401" AND $Date &lt;= $$Date:"20250414"</SYSTEM>`,
			},
		},
		{
			name: "Neither SinceAlterID nor dates",
			opts: SyncDeltaOptions{
				Company:    "Acme Corp",
				EntityType: "vouchers",
			},
			mustNotContain: []string{"<FILTER>", "<SYSTEM", "SVFROMDATE", "SVTODATE"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			xmlStr, err := BuildSyncDeltaXML(tc.opts)
			if err != nil {
				t.Fatalf("BuildSyncDeltaXML failed: %v", err)
			}
			if _, err := ValidateAndSanitizeTallyXML(xmlStr); err != nil {
				t.Fatalf("ValidateAndSanitizeTallyXML failed: %v\nXML:\n%s", err, xmlStr)
			}
			for _, want := range tc.mustContain {
				if !strings.Contains(xmlStr, want) {
					t.Errorf("expected XML to contain %q, got:\n%s", want, xmlStr)
				}
			}
			for _, forbid := range tc.mustNotContain {
				if strings.Contains(xmlStr, forbid) {
					t.Errorf("expected XML NOT to contain %q, got:\n%s", forbid, xmlStr)
				}
			}
		})
	}
}

func TestFetchSyncDelta_VoucherGoSideDateFiltering(t *testing.T) {
	client := NewClient(config.TallyConfig{
		URL:             "http://localhost:9000",
		DefaultCompany:  "Acme India Pvt Ltd",
		DisableThrottle: true,
		DisableCache:    true,
	})
	client.SetLogger(func(string, ...any) {})

	client.SetTransport(stubRoundTripper(func(r *http.Request) (*http.Response, error) {
		bodyBytes, _ := io.ReadAll(r.Body)
		reqBody := string(bodyBytes)
		var respXML string
		switch {
		case strings.Contains(reqBody, "SyncCompanyColl"):
			respXML = `<ENVELOPE><BODY><DATA><COLLECTION><COMPANY NAME="Acme India Pvt Ltd"><GUID>comp-guid-1</GUID></COMPANY></COLLECTION></DATA></BODY></ENVELOPE>`
		case strings.Contains(reqBody, "SyncVoucherColl"):
			// Simulate Tally returning out-of-range vouchers alongside in-range vouchers.
			respXML = `<ENVELOPE><BODY><DATA><COLLECTION>
				<VOUCHER><GUID>v-before</GUID><ALTERID>10</ALTERID><MASTERID>1</MASTERID><DATE>20250331</DATE><VOUCHERNUMBER>INV-0</VOUCHERNUMBER></VOUCHER>
				<VOUCHER><GUID>v-start</GUID><ALTERID>20</ALTERID><MASTERID>2</MASTERID><DATE>20250401</DATE><VOUCHERNUMBER>INV-1</VOUCHERNUMBER></VOUCHER>
				<VOUCHER><GUID>v-mid</GUID><ALTERID>30</ALTERID><MASTERID>3</MASTERID><DATE>20250402</DATE><VOUCHERNUMBER>INV-2</VOUCHERNUMBER></VOUCHER>
				<VOUCHER><GUID>v-end</GUID><ALTERID>40</ALTERID><MASTERID>4</MASTERID><DATE>20250403</DATE><VOUCHERNUMBER>INV-3</VOUCHERNUMBER></VOUCHER>
				<VOUCHER><GUID>v-after</GUID><ALTERID>50</ALTERID><MASTERID>5</MASTERID><DATE>20250404</DATE><VOUCHERNUMBER>INV-4</VOUCHERNUMBER></VOUCHER>
			</COLLECTION></DATA></BODY></ENVELOPE>`
		default:
			respXML = `<ENVELOPE><BODY><DATA><COLLECTION></COLLECTION></DATA></BODY></ENVELOPE>`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(respXML)),
			Header:     make(http.Header),
		}, nil
	}))

	res, err := client.FetchSyncDelta(context.Background(), SyncDeltaOptions{
		Company:    "Acme India Pvt Ltd",
		EntityType: "vouchers",
		FromDate:   "2025-04-01",
		ToDate:     "2025-04-03",
		Limit:      2,
		Offset:     0,
	})
	if err != nil {
		t.Fatalf("FetchSyncDelta failed: %v", err)
	}
	if res.TotalMatched != 3 || res.Returned != 2 || !res.HasMore || res.NextOffset == nil || *res.NextOffset != 2 || res.MaxAlterID != 30 {
		t.Fatalf("unexpected filtered voucher metadata: %+v", res)
	}
	vouchers := res.Items.([]VoucherItem)
	if len(vouchers) != 2 || vouchers[0].GUID != "v-start" || vouchers[1].GUID != "v-mid" {
		t.Fatalf("unexpected page 1 vouchers: %+v", vouchers)
	}
}

func TestFetchSyncDelta_PaginationSnapshotCachingAndInvalidation(t *testing.T) {
	var voucherHits atomic.Int32
	var companyHits atomic.Int32
	var version atomic.Int32
	version.Store(1)

	makeVouchersXML := func(ver int32) string {
		var b strings.Builder
		b.WriteString("<ENVELOPE><BODY><DATA><COLLECTION>")
		for i := 1; i <= 450; i++ {
			fmt.Fprintf(&b, `<VOUCHER><GUID>vch-%d-%03d</GUID><ALTERID>%d</ALTERID><MASTERID>%d</MASTERID><DATE>20260405</DATE><VOUCHERTYPENAME>Sales</VOUCHERTYPENAME><VOUCHERNUMBER>INV-%d-%03d</VOUCHERNUMBER></VOUCHER>`,
				ver, i, 1000+i, i, ver, i)
		}
		b.WriteString("</COLLECTION></DATA></BODY></ENVELOPE>")
		return b.String()
	}

	client := NewClient(config.TallyConfig{
		URL:                 "http://localhost:9000",
		DefaultCompany:      "Acme India Pvt Ltd",
		DisableThrottle:     true,
		SyncCacheTTLSeconds: 180,
	})

	var logMu sync.Mutex
	var logs []string
	client.SetLogger(func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		logMu.Unlock()
	})

	client.SetTransport(stubRoundTripper(func(r *http.Request) (*http.Response, error) {
		bodyBytes, _ := io.ReadAll(r.Body)
		reqBody := string(bodyBytes)
		var respXML string
		switch {
		case strings.Contains(reqBody, "SyncCompanyColl"):
			companyHits.Add(1)
			respXML = `<ENVELOPE><BODY><DATA><COLLECTION><COMPANY NAME="Acme India Pvt Ltd"><GUID>comp-guid-1</GUID></COMPANY></COLLECTION></DATA></BODY></ENVELOPE>`
		case strings.Contains(reqBody, "SyncVoucherColl"):
			voucherHits.Add(1)
			respXML = makeVouchersXML(version.Load())
		case strings.Contains(reqBody, `ACTION="Create"`):
			respXML = `<RESPONSE><CREATED>1</CREATED><ERRORS>0</ERRORS></RESPONSE>`
		default:
			respXML = `<ENVELOPE><BODY><DATA><COLLECTION></COLLECTION></DATA></BODY></ENVELOPE>`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(respXML)),
			Header:     make(http.Header),
		}, nil
	}))

	baseOpts := SyncDeltaOptions{
		Company:      "Acme India Pvt Ltd",
		EntityType:   "vouchers",
		SinceAlterID: 1000,
		FromDate:     "2026-04-01",
		ToDate:       "2026-04-14",
		Limit:        200,
	}

	// Page 1 (offset=0) queries Tally once.
	p1Opts := baseOpts
	p1Opts.Offset = 0
	p1, err := client.FetchSyncDelta(context.Background(), p1Opts)
	if err != nil {
		t.Fatalf("page 1 failed: %v", err)
	}
	if p1.TotalMatched != 450 || p1.Returned != 200 || !p1.HasMore || p1.NextOffset == nil || *p1.NextOffset != 200 {
		t.Fatalf("unexpected page 1 metadata: %+v", p1)
	}
	if voucherHits.Load() != 1 {
		t.Fatalf("expected 1 voucher query after offset=0, got %d", voucherHits.Load())
	}

	// Page 2 (offset=200) must be served from snapshot cache (0 additional Tally queries).
	p2Opts := baseOpts
	p2Opts.Offset = 200
	p2, err := client.FetchSyncDelta(context.Background(), p2Opts)
	if err != nil {
		t.Fatalf("page 2 failed: %v", err)
	}
	if p2.Returned != 200 || !p2.HasMore || p2.NextOffset == nil || *p2.NextOffset != 400 || p2.MaxAlterID != 1400 {
		t.Fatalf("unexpected page 2 metadata: %+v", p2)
	}
	if p2.CompanyGUID != "comp-guid-1" {
		t.Fatalf("expected cached CompanyGUID on page 2, got %q", p2.CompanyGUID)
	}
	if voucherHits.Load() != 1 {
		t.Fatalf("expected page 2 (offset=200) to hit cache, voucherHits=%d", voucherHits.Load())
	}

	// Page 3 (offset=400) also served from snapshot cache.
	p3Opts := baseOpts
	p3Opts.Offset = 400
	p3, err := client.FetchSyncDelta(context.Background(), p3Opts)
	if err != nil {
		t.Fatalf("page 3 failed: %v", err)
	}
	if p3.Returned != 50 || p3.HasMore || p3.NextOffset != nil || p3.MaxAlterID != 1450 {
		t.Fatalf("unexpected page 3 metadata: %+v", p3)
	}
	if voucherHits.Load() != 1 || companyHits.Load() != 1 {
		t.Fatalf("expected 1 voucher hit and 1 company hit across 3 pages, got vouchers=%d companies=%d", voucherHits.Load(), companyHits.Load())
	}

	// Calling offset=0 forces a fresh query and updates the snapshot.
	version.Store(2)
	p1Fresh, err := client.FetchSyncDelta(context.Background(), p1Opts)
	if err != nil {
		t.Fatalf("fresh page 1 failed: %v", err)
	}
	if voucherHits.Load() != 2 {
		t.Fatalf("expected offset=0 to force refresh (2 hits), got %d", voucherHits.Load())
	}
	vFresh := p1Fresh.Items.([]VoucherItem)
	if len(vFresh) == 0 || !strings.HasPrefix(vFresh[0].GUID, "vch-2-") {
		t.Fatalf("expected refreshed v2 vouchers on offset=0, got %+v", vFresh[:1])
	}

	// Mutating XML write must invalidate sync snapshot cache.
	_, err = client.ExecuteRawXML(context.Background(), `<ENVELOPE><HEADER><TALLYREQUEST>Import</TALLYREQUEST></HEADER><BODY><DATA><TALLYMESSAGE><LEDGER NAME="New" ACTION="Create"></LEDGER></TALLYMESSAGE></DATA></BODY></ENVELOPE>`)
	if err != nil {
		t.Fatalf("mutating XML failed: %v", err)
	}
	if _, err := client.FetchSyncDelta(context.Background(), p2Opts); err != nil {
		t.Fatalf("page 2 after write invalidation failed: %v", err)
	}
	if voucherHits.Load() != 3 {
		t.Fatalf("expected write tool to invalidate sync cache (3 hits), got %d", voucherHits.Load())
	}

	// Verify structured metrics logging fields.
	logMu.Lock()
	joinedLogs := strings.Join(logs, "\n")
	logMu.Unlock()
	for _, field := range []string{
		"tally_sync_delta",
		"queue_wait_ms=",
		"tally_ttfb_ms=",
		"body_read_ms=",
		"xml_bytes=",
		"records_matched=450",
		"cache_hit=false",
		"cache_hit=true",
		"error_category=none",
	} {
		if !strings.Contains(joinedLogs, field) {
			t.Errorf("expected sync metrics log to contain %q, got:\n%s", field, joinedLogs)
		}
	}
}

func TestSyncSnapshotCache_BoundsAndTTL(t *testing.T) {
	sc := newSyncSnapshotCache(40*time.Millisecond, 2, 1024)

	sc.Set("k1", &syncDeltaSnapshot{entityType: "vouchers", approxBytes: 400})
	time.Sleep(5 * time.Millisecond)
	sc.Set("k2", &syncDeltaSnapshot{entityType: "vouchers", approxBytes: 400})
	// k3 exceeds maxEntries=2 and byte budget (400+400+400 > 1024), should evict k1.
	sc.Set("k3", &syncDeltaSnapshot{entityType: "vouchers", approxBytes: 400})

	if _, ok := sc.Get("k1"); ok {
		t.Fatalf("expected earliest-expiring k1 to be evicted")
	}
	if _, ok := sc.Get("k2"); !ok {
		t.Fatalf("expected k2 to remain cached")
	}
	if _, ok := sc.Get("k3"); !ok {
		t.Fatalf("expected k3 to be cached")
	}

	// Oversized snapshot (> maxBytes) should not be cached.
	sc.Set("huge", &syncDeltaSnapshot{entityType: "vouchers", approxBytes: 2048})
	if _, ok := sc.Get("huge"); ok {
		t.Fatalf("expected oversized snapshot not to be cached")
	}

	// Wait for TTL expiry.
	time.Sleep(55 * time.Millisecond)
	if _, ok := sc.Get("k3"); ok {
		t.Fatalf("expected k3 to expire after TTL")
	}
	if removed := sc.PruneExpired(); removed != 2 {
		t.Fatalf("expected 2 expired snapshots pruned, got %d", removed)
	}
}

func TestFetchSyncDelta_ErrorClassificationAndFormatting(t *testing.T) {
	assertSingleLine := func(t *testing.T, errMsg string) {
		t.Helper()
		if strings.ContainsAny(errMsg, "\r\n") {
			t.Errorf("expected single-line diagnostic error, got multi-line: %q", errMsg)
		}
	}
	assert1ERPTimeoutCompatible := func(t *testing.T, errMsg string) {
		t.Helper()
		lower := strings.ToLower(errMsg)
		if !strings.Contains(lower, "timed out") && !strings.Contains(lower, "deadline exceeded") && !strings.Contains(lower, "client.timeout") {
			t.Errorf("timeout error must preserve 'timed out' or 'deadline exceeded' for 1ERP window splitting, got: %s", errMsg)
		}
	}

	t.Run("ConnectionRefused_TallyUnreachable", func(t *testing.T) {
		// Reserve a free port and immediately close it so TCP dial receives connection refused.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen failed: %v", err)
		}
		closedAddr := ln.Addr().String()
		_ = ln.Close()

		client := NewClient(config.TallyConfig{
			URL:                "http://" + closedAddr,
			DialTimeoutSeconds: 2,
			SyncTimeoutSeconds: 10,
			DisableThrottle:    true,
		})
		client.SetLogger(func(string, ...any) {})

		_, err = client.FetchSyncDelta(context.Background(), SyncDeltaOptions{
			Company:      "Acme Corp",
			EntityType:   "vouchers",
			SinceAlterID: 120,
			FromDate:     "2026-04-01",
			ToDate:       "2026-04-14",
			Limit:        200,
			Offset:       0,
		})
		if err == nil {
			t.Fatalf("expected connection refused error, got nil")
		}
		var te *TallyError
		if !errors.As(err, &te) {
			t.Fatalf("expected *TallyError, got %T: %v", err, err)
		}
		if te.Code != ErrCodeUnreachable {
			t.Errorf("expected code %s, got %s (err=%v)", ErrCodeUnreachable, te.Code, err)
		}
		if te.Phase != PhaseDial {
			t.Errorf("expected phase=%s, got %s", PhaseDial, te.Phase)
		}
		msg := err.Error()
		assertSingleLine(t, msg)
		for _, want := range []string{
			"[TALLY_UNREACHABLE]",
			closedAddr,
			"entity_type=vouchers",
			`company="Acme Corp"`,
			"since_alter_id=120",
			"range=20260401..20260414",
			"offset=0 limit=200",
			"phase=dial",
			"elapsed=",
			"timeout=",
			"queue_wait=",
			"bytes=0",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("expected %q in error message: %s", want, msg)
			}
		}
		// Unreachable errors must NOT trigger 1ERP adaptive date-window splitting.
		lower := strings.ToLower(msg)
		if strings.Contains(lower, "timed out") || strings.Contains(lower, "deadline exceeded") {
			t.Errorf("TALLY_UNREACHABLE should not look like a query timeout: %s", msg)
		}
	})

	t.Run("DialTimeout_TallyUnreachable", func(t *testing.T) {
		client := NewClient(config.TallyConfig{
			URL:                "http://127.0.0.1:9000",
			DialTimeoutSeconds: 1,
			SyncTimeoutSeconds: 10,
			DisableThrottle:    true,
		})
		client.SetLogger(func(string, ...any) {})
		client.SetTransport(&http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return nil, &net.OpError{
					Op:  "dial",
					Net: network,
					Err: context.DeadlineExceeded,
				}
			},
		})

		_, err := client.FetchSyncDelta(context.Background(), SyncDeltaOptions{
			Company:    "Acme Corp",
			EntityType: "vouchers",
			FromDate:   "2026-04-01",
			ToDate:     "2026-04-14",
		})
		if err == nil {
			t.Fatalf("expected dial timeout error, got nil")
		}
		var te *TallyError
		if !errors.As(err, &te) {
			t.Fatalf("expected *TallyError, got %T: %v", err, err)
		}
		if te.Code != ErrCodeUnreachable || te.Phase != PhaseDial {
			t.Errorf("expected TALLY_UNREACHABLE/dial for dial timeout, got %s/%s: %v", te.Code, te.Phase, err)
		}
		msg := err.Error()
		assertSingleLine(t, msg)
		if strings.Contains(strings.ToLower(msg), "timed out") || strings.Contains(strings.ToLower(msg), "deadline exceeded") {
			t.Errorf("dial timeout TALLY_UNREACHABLE should not contain query-timeout trigger phrases: %s", msg)
		}
	})

	t.Run("HeaderTimeout_TallyQueryTimeout", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Accept connection & read request body, then hang before sending headers.
			_, _ = io.ReadAll(r.Body)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		client := NewClient(config.TallyConfig{
			URL:                srv.URL,
			DialTimeoutSeconds: 2,
			TimeoutSeconds:     5,
			DisableThrottle:    true,
		})
		client.SetLogger(func(string, ...any) {})
		client.SetSyncTimeout(120 * time.Millisecond)

		_, err := client.FetchSyncDelta(context.Background(), SyncDeltaOptions{
			Company:      "Acme Corp",
			EntityType:   "vouchers",
			SinceAlterID: 500,
			FromDate:     "2026-04-01",
			ToDate:       "2026-04-14",
			Limit:        200,
			Offset:       0,
		})
		if err == nil {
			t.Fatalf("expected header timeout error, got nil")
		}
		var te *TallyError
		if !errors.As(err, &te) {
			t.Fatalf("expected *TallyError, got %T: %v", err, err)
		}
		if te.Code != ErrCodeQueryTimeout {
			t.Errorf("expected code %s, got %s (err=%v)", ErrCodeQueryTimeout, te.Code, err)
		}
		if te.Phase != PhaseAwaitingHeaders {
			t.Errorf("expected phase=%s, got %s", PhaseAwaitingHeaders, te.Phase)
		}
		msg := err.Error()
		assertSingleLine(t, msg)
		assert1ERPTimeoutCompatible(t, msg)
		for _, want := range []string{
			"[TALLY_QUERY_TIMEOUT]",
			"Tally is reachable at " + srv.URL,
			"awaiting response headers",
			"entity_type=vouchers",
			`company="Acme Corp"`,
			"since_alter_id=500",
			"range=20260401..20260414",
			"offset=0 limit=200",
			"phase=awaiting_headers",
			"bytes=0",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("expected %q in error message: %s", want, msg)
			}
		}
		if strings.Contains(msg, "ensure Tally is running") {
			t.Errorf("query timeout must not misleadingly claim Tally is not running: %s", msg)
		}
	})

	t.Run("BodyReadTimeout_TallyQueryTimeout", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		partialChunk := "<ENVELOPE><BODY><DATA><COLLECTION><VOUCHER><GUID>partial-1</GUID>"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/xml;charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(partialChunk))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		client := NewClient(config.TallyConfig{
			URL:                srv.URL,
			DialTimeoutSeconds: 2,
			DisableThrottle:    true,
		})
		client.SetLogger(func(string, ...any) {})
		client.SetSyncTimeout(150 * time.Millisecond)

		_, err := client.FetchSyncDelta(context.Background(), SyncDeltaOptions{
			Company:    "Acme Corp",
			EntityType: "vouchers",
			FromDate:   "2026-04-01",
			ToDate:     "2026-04-14",
			Limit:      200,
		})
		if err == nil {
			t.Fatalf("expected body read timeout error, got nil")
		}
		var te *TallyError
		if !errors.As(err, &te) {
			t.Fatalf("expected *TallyError, got %T: %v", err, err)
		}
		if te.Code != ErrCodeQueryTimeout {
			t.Errorf("expected code %s, got %s (err=%v)", ErrCodeQueryTimeout, te.Code, err)
		}
		if te.Phase != PhaseReadingBody {
			t.Errorf("expected phase=%s, got %s", PhaseReadingBody, te.Phase)
		}
		if te.BytesReceived != len(partialChunk) {
			t.Errorf("expected BytesReceived=%d, got %d", len(partialChunk), te.BytesReceived)
		}
		msg := err.Error()
		assertSingleLine(t, msg)
		assert1ERPTimeoutCompatible(t, msg)
		for _, want := range []string{
			"[TALLY_QUERY_TIMEOUT]",
			"reading response body",
			"phase=reading_body",
			fmt.Sprintf("bytes=%d", len(partialChunk)),
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("expected %q in error message: %s", want, msg)
			}
		}
	})

	t.Run("QueueTimeout_TallyQueueTimeout", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			select {
			case <-started:
			default:
				close(started)
			}
			<-release
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<ENVELOPE><BODY><DATA><COLLECTION></COLLECTION></DATA></BODY></ENVELOPE>`))
		}))
		defer srv.Close()

		client := NewClient(config.TallyConfig{
			URL:             srv.URL,
			DisableThrottle: true,
		})
		client.SetLogger(func(string, ...any) {})
		client.SetSyncTimeout(5 * time.Second)

		// Occupy Tally's single-flight slot with a slow ledgers sync.
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = client.FetchSyncDelta(context.Background(), SyncDeltaOptions{
				Company:    "Acme Corp",
				EntityType: "ledgers",
			})
		}()
		<-started
		// Allow holder duration to accumulate slightly.
		time.Sleep(25 * time.Millisecond)

		// Second request times out waiting in TallyMCP's local queue.
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()
		_, err := client.FetchSyncDelta(ctx, SyncDeltaOptions{
			Company:    "Acme Corp",
			EntityType: "vouchers",
			FromDate:   "2026-04-01",
			ToDate:     "2026-04-14",
			Limit:      200,
		})
		close(release)
		wg.Wait()

		if err == nil {
			t.Fatalf("expected queue timeout error, got nil")
		}
		var te *TallyError
		if !errors.As(err, &te) {
			t.Fatalf("expected *TallyError, got %T: %v", err, err)
		}
		if te.Code != ErrCodeQueueTimeout {
			t.Errorf("expected code %s, got %s (err=%v)", ErrCodeQueueTimeout, te.Code, err)
		}
		if te.Phase != PhaseQueue {
			t.Errorf("expected phase=%s, got %s", PhaseQueue, te.Phase)
		}
		if te.HeldBy != "tally_sync_delta(ledgers)" {
			t.Errorf("expected HeldBy=tally_sync_delta(ledgers), got %q", te.HeldBy)
		}
		msg := err.Error()
		assertSingleLine(t, msg)
		assert1ERPTimeoutCompatible(t, msg)
		for _, want := range []string{
			"[TALLY_QUEUE_TIMEOUT]",
			"held_by=tally_sync_delta(ledgers)",
			"held_for=",
			"phase=queue",
			"entity_type=vouchers",
			"queue_wait=",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("expected %q in error message: %s", want, msg)
			}
		}
	})

	t.Run("CompanyNotLoaded_And_MalformedXML", func(t *testing.T) {
		client := NewClient(config.TallyConfig{
			URL:             "http://localhost:9000",
			DisableThrottle: true,
		})
		client.SetLogger(func(string, ...any) {})

		// 1. Company not loaded error from Tally.
		client.SetTransport(stubRoundTripper(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("<RESPONSE>\n<LINEERROR>Could not find Company 'Ghost Co'</LINEERROR>\n</RESPONSE>")),
				Header:     make(http.Header),
			}, nil
		}))
		_, err := client.FetchSyncDelta(context.Background(), SyncDeltaOptions{
			Company:    "Ghost Co",
			EntityType: "vouchers",
		})
		var te *TallyError
		if !errors.As(err, &te) || te.Code != ErrCodeCompanyNotLoaded {
			t.Fatalf("expected TALLY_COMPANY_NOT_LOADED, got %v", err)
		}
		assertSingleLine(t, err.Error())
		if !strings.Contains(err.Error(), "[TALLY_COMPANY_NOT_LOADED]") || !strings.Contains(err.Error(), "snippet=") {
			t.Errorf("expected code and snippet in company-not-loaded error: %s", err.Error())
		}

		// 2. Malformed XML from Tally.
		client.SetTransport(stubRoundTripper(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("<ENVELOPE><BODY><DATA><VOUCHER><GUID>broken")),
				Header:     make(http.Header),
			}, nil
		}))
		_, err = client.FetchSyncDelta(context.Background(), SyncDeltaOptions{
			Company:    "Acme Corp",
			EntityType: "vouchers",
		})
		if !errors.As(err, &te) || te.Code != ErrCodeXMLError || te.Phase != PhaseParsingXML {
			t.Fatalf("expected TALLY_XML_ERROR/parsing_xml, got %v", err)
		}
		assertSingleLine(t, err.Error())
		if !strings.Contains(err.Error(), "[TALLY_XML_ERROR]") || !strings.Contains(err.Error(), "snippet=") {
			t.Errorf("expected code and snippet in XML parse error: %s", err.Error())
		}
	})
}

func TestClientSeparateDialAndSyncTimeouts(t *testing.T) {
	defClient := NewClient(config.TallyConfig{})
	if defClient.DialTimeout() != 5*time.Second {
		t.Errorf("expected default dial timeout 5s, got %s", defClient.DialTimeout())
	}
	if defClient.QueryTimeout() != 30*time.Second {
		t.Errorf("expected default query timeout 30s, got %s", defClient.QueryTimeout())
	}
	if defClient.SyncTimeout() != 120*time.Second {
		t.Errorf("expected default sync timeout 120s, got %s", defClient.SyncTimeout())
	}

	// Verify sync_delta honors SyncTimeout independently of a shorter QueryTimeout.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		if strings.Contains(string(bodyBytes), "SyncVoucherColl") {
			time.Sleep(120 * time.Millisecond)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<ENVELOPE><BODY><DATA><COLLECTION><VOUCHER><GUID>g1</GUID><ALTERID>10</ALTERID></VOUCHER></COLLECTION></DATA></BODY></ENVELOPE>`))
	}))
	defer srv.Close()

	client := NewClient(config.TallyConfig{
		URL:             srv.URL,
		DisableThrottle: true,
	})
	client.SetLogger(func(string, ...any) {})
	client.SetQueryTimeout(40 * time.Millisecond)
	client.SetSyncTimeout(500 * time.Millisecond)

	res, err := client.FetchSyncDelta(context.Background(), SyncDeltaOptions{
		Company:    "Acme Corp",
		EntityType: "vouchers",
	})
	if err != nil {
		t.Fatalf("expected FetchSyncDelta to use SyncTimeout (500ms) instead of QueryTimeout (40ms), got error: %v", err)
	}
	if res.TotalMatched != 1 {
		t.Fatalf("expected 1 voucher, got %d", res.TotalMatched)
	}
}

func TestFetchSyncDelta_BankLedgerMetadataAndVoucherBankAllocations(t *testing.T) {
	xmlStr, err := BuildSyncDeltaXML(SyncDeltaOptions{
		Company:      "Acme Corp",
		EntityType:   "ledgers",
		SinceAlterID: 10,
	})
	if err != nil {
		t.Fatalf("BuildSyncDeltaXML(ledgers) failed: %v", err)
	}
	if _, err := ValidateAndSanitizeTallyXML(xmlStr); err != nil {
		t.Fatalf("BuildSyncDeltaXML(ledgers) failed pre-flight validation: %v", err)
	}
	for _, want := range []string{
		"BankDetails",
		"AccountNumber",
		"IFSCode",
		"SwiftCode",
		"BankingConfigBank",
		"BankName",
		"BankBranchName",
		"BranchName",
		"BankAccHolderName",
		"BankDetails.AccountNumber",
		"BankingConfig.IFSCode",
	} {
		if !strings.Contains(xmlStr, want) {
			t.Errorf("expected %q in syncLedgersTemplate FETCH list", want)
		}
	}
	for _, forbidden := range []string{"LedGSTRegDetails.*", "BillAllocations.*"} {
		if strings.Contains(xmlStr, forbidden) {
			t.Errorf("expected lean ledger projection without wildcard %q", forbidden)
		}
	}

	client := NewClient(config.TallyConfig{
		URL:             "http://localhost:9000",
		DefaultCompany:  "Acme India Pvt Ltd",
		DisableThrottle: true,
		DisableCache:    true,
	})
	client.SetLogger(func(string, ...any) {})

	client.SetTransport(stubRoundTripper(func(r *http.Request) (*http.Response, error) {
		bodyBytes, _ := io.ReadAll(r.Body)
		reqBody := string(bodyBytes)
		var respXML string
		switch {
		case strings.Contains(reqBody, "SyncCompanyColl"):
			respXML = `<ENVELOPE><BODY><DATA><COLLECTION>
				<COMPANY NAME="Acme India Pvt Ltd"><GUID>comp-guid-1</GUID></COMPANY>
			</COLLECTION></DATA></BODY></ENVELOPE>`
		case strings.Contains(reqBody, "SyncLedgerColl"):
			respXML = `<ENVELOPE><BODY><DATA><COLLECTION>
				<LEDGER NAME="HDFC Bank Current A/c">
					<GUID>bank-erp9-guid</GUID>
					<ALTERID>101</ALTERID>
					<PARENT>Bank Accounts</PARENT>
					<BANKDETAILS>50200012345678</BANKDETAILS>
					<BANKACCHOLDERNAME>Acme India Pvt Ltd</BANKACCHOLDERNAME>
					<IFSCODE>hdfc0001234</IFSCODE>
					<SWIFTCODE>hdfcinbbxxx</SWIFTCODE>
					<BANKINGCONFIGBANK>HDFC Bank</BANKINGCONFIGBANK>
					<BANKBRANCHNAME>Connaught Place</BANKBRANCHNAME>
				</LEDGER>
				<LEDGER NAME="ICICI Bank Prime A/c">
					<GUID>bank-prime-guid</GUID>
					<ALTERID>102</ALTERID>
					<PARENT>Bank Accounts</PARENT>
					<BANKDETAILS.LIST>
						<ACCOUNTNUMBER>999900001111</ACCOUNTNUMBER>
						<IFSCODE>ICIC0009999</IFSCODE>
						<SETASDEFAULT>No</SETASDEFAULT>
					</BANKDETAILS.LIST>
					<BANKDETAILS.LIST>
						<ACCOUNTNUMBER>000205012345</ACCOUNTNUMBER>
						<IFSCODE>icic0000002</IFSCODE>
						<SWIFTCODE>icicinbbcts</SWIFTCODE>
						<BANKNAME>ICICI Bank</BANKNAME>
						<BRANCHNAME>Nariman Point</BRANCHNAME>
						<BANKACCHOLDERNAME>Acme India Pvt Ltd</BANKACCHOLDERNAME>
						<SETASDEFAULT>Yes</SETASDEFAULT>
					</BANKDETAILS.LIST>
				</LEDGER>
				<LEDGER NAME="Beta Sundry Debtor">
					<GUID>party-guid-1</GUID>
					<ALTERID>103</ALTERID>
					<PARENT>Sundry Debtors</PARENT>
					<BANKINGCONFIGBANK>&#4; Not Applicable</BANKINGCONFIGBANK>
				</LEDGER>
			</COLLECTION></DATA></BODY></ENVELOPE>`
		case strings.Contains(reqBody, "SyncVoucherColl"):
			respXML = `<ENVELOPE><BODY><DATA><COLLECTION>
				<VOUCHER>
					<GUID>vch-pay-1</GUID>
					<ALTERID>201</ALTERID>
					<MASTERID>501</MASTERID>
					<DATE>20260410</DATE>
					<VOUCHERTYPENAME>Payment</VOUCHERTYPENAME>
					<VOUCHERNUMBER>PAY-01</VOUCHERNUMBER>
					<ALLLEDGERENTRIES.LIST>
						<LEDGERNAME>HDFC Bank Current A/c</LEDGERNAME>
						<AMOUNT>15000.00</AMOUNT>
						<BANKALLOCATIONS.LIST>
							<PAYMENTFAVOURING>Vendor Co</PAYMENTFAVOURING>
							<TRANSACTIONTYPE>Inter Bank Transfer</TRANSACTIONTYPE>
							<INSTRUMENTNUMBER>UTR998877</INSTRUMENTNUMBER>
							<INSTRUMENTDATE>20260410</INSTRUMENTDATE>
							<BANKERSDATE>20260411</BANKERSDATE>
							<AMOUNT>15000.00</AMOUNT>
						</BANKALLOCATIONS.LIST>
					</ALLLEDGERENTRIES.LIST>
				</VOUCHER>
			</COLLECTION></DATA></BODY></ENVELOPE>`
		default:
			respXML = `<ENVELOPE><BODY><DATA><COLLECTION></COLLECTION></DATA></BODY></ENVELOPE>`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(respXML)),
			Header:     make(http.Header),
		}, nil
	}))

	// 1. Verify ledgers sync extracts bank metadata cleanly and omits it on non-bank ledgers.
	lRes, err := client.FetchSyncDelta(context.Background(), SyncDeltaOptions{
		Company:    "Acme India Pvt Ltd",
		EntityType: "ledgers",
	})
	if err != nil {
		t.Fatalf("FetchSyncDelta(ledgers) failed: %v", err)
	}
	ledgers := lRes.Items.([]LedgerItem)
	if len(ledgers) != 3 {
		t.Fatalf("expected 3 ledgers, got %d", len(ledgers))
	}

	rawJSON, err := json.Marshal(ledgers)
	if err != nil {
		t.Fatalf("json.Marshal(ledgers) failed: %v", err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(ledgers) failed: %v", err)
	}

	// ERP 9 bank ledger
	erp9 := decoded[0]
	wantERP9 := map[string]string{
		"bank_account_number": "50200012345678",
		"ifsc_code":           "HDFC0001234",
		"swift_code":          "HDFCINBBXXX",
		"bank_name":           "HDFC Bank",
		"bank_branch_name":    "Connaught Place",
		"bank_account_holder": "Acme India Pvt Ltd",
	}
	for k, want := range wantERP9 {
		if got, _ := erp9[k].(string); got != want {
			t.Errorf("ERP9 ledger %q = %q, want %q", k, got, want)
		}
	}

	// TallyPrime bank ledger (SETASDEFAULT=Yes wins)
	prime := decoded[1]
	wantPrime := map[string]string{
		"bank_account_number": "000205012345",
		"ifsc_code":           "ICIC0000002",
		"swift_code":          "ICICINBBCTS",
		"bank_name":           "ICICI Bank",
		"bank_branch_name":    "Nariman Point",
		"bank_account_holder": "Acme India Pvt Ltd",
	}
	for k, want := range wantPrime {
		if got, _ := prime[k].(string); got != want {
			t.Errorf("TallyPrime ledger %q = %q, want %q", k, got, want)
		}
	}

	// Non-bank ledger omits all 6 bank JSON keys and ignores "Not Applicable"
	nonBank := decoded[2]
	for k := range wantERP9 {
		if _, exists := nonBank[k]; exists {
			t.Errorf("non-bank ledger unexpectedly emitted %q = %v", k, nonBank[k])
		}
	}

	// 2. Verify vouchers sync continues returning AllLedgerEntries.BankAllocations.
	vRes, err := client.FetchSyncDelta(context.Background(), SyncDeltaOptions{
		Company:    "Acme India Pvt Ltd",
		EntityType: "vouchers",
		FromDate:   "2026-04-01",
		ToDate:     "2026-04-30",
	})
	if err != nil {
		t.Fatalf("FetchSyncDelta(vouchers) failed: %v", err)
	}
	vJSON, err := json.Marshal(vRes.Items)
	if err != nil {
		t.Fatalf("json.Marshal(vouchers) failed: %v", err)
	}
	var vDecoded []map[string]any
	if err := json.Unmarshal(vJSON, &vDecoded); err != nil {
		t.Fatalf("json.Unmarshal(vouchers) failed: %v", err)
	}
	entries := vDecoded[0]["ledger_entries"].([]any)
	bankAllocs := entries[0].(map[string]any)["bank_allocations"].([]any)
	ba := bankAllocs[0].(map[string]any)
	if ba["payment_favouring"] != "Vendor Co" ||
		ba["transaction_type"] != "Inter Bank Transfer" ||
		ba["instrument_number"] != "UTR998877" ||
		ba["instrument_date"] != "20260410" ||
		ba["bankers_date"] != "20260411" ||
		ba["amount"] != float64(15000) {
		t.Fatalf("unexpected voucher bank_allocations payload: %+v", ba)
	}
}
