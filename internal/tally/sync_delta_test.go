package tally

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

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
