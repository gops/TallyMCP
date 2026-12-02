package tally_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"tally-mcp/internal/config"
	"tally-mcp/internal/tally"
)

func TestPeriodLock_BlocksMutationsOnOrBeforeLockDate(t *testing.T) {
	mockXML := `<ENVELOPE><BODY><DATA><COLLECTION>
		<LEDGER NAME="Cash"><PARENT>Cash-in-Hand</PARENT></LEDGER>
		<LEDGER NAME="Rent"><PARENT>Indirect Expenses</PARENT></LEDGER>
		<VOUCHER MASTERID="101" VOUCHERNUMBER="P-1" DATE="20260331" VOUCHERTYPENAME="Payment" PARTYLEDGERNAME="Rent" AMOUNT="-500.00">
			<MASTERID>101</MASTERID><VOUCHERNUMBER>P-1</VOUCHERNUMBER><DATE>20260331</DATE><VOUCHERTYPENAME>Payment</VOUCHERTYPENAME><PARTYLEDGERNAME>Rent</PARTYLEDGERNAME>
			<ALLLEDGERENTRIES.LIST><LEDGERNAME>Rent</LEDGERNAME><AMOUNT>-500.00</AMOUNT></ALLLEDGERENTRIES.LIST>
			<ALLLEDGERENTRIES.LIST><LEDGERNAME>Cash</LEDGERNAME><AMOUNT>500.00</AMOUNT></ALLLEDGERENTRIES.LIST>
		</VOUCHER>
	</COLLECTION></DATA></BODY></ENVELOPE>`

	client := tally.NewClient(config.TallyConfig{
		URL:              "http://mock-tally:9000",
		LockedBeforeDate: "2026-03-31",
		DisableCache:     true,
	})
	client.SetTransport(fnRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(mockXML)),
			Header:     make(http.Header),
		}, nil
	}))

	ctx := context.Background()

	// Create on lock date -> rejected
	_, err := client.CreateVoucherForCompany(ctx, "", "Payment", "2026-03-31", "", "", "Rent", "Locked",
		[]tally.VoucherEntryInput{
			{LedgerName: "Rent", Amount: 500, IsDebit: true},
			{LedgerName: "Cash", Amount: 500, IsDebit: false},
		}, nil, true, false)
	if err == nil || !strings.Contains(err.Error(), "period locked") {
		t.Fatalf("expected period locked error on create, got: %v", err)
	}

	// Update voucher dated on lock date -> rejected
	_, err = client.UpdateVoucherForCompany(ctx, tally.UpdateVoucherOptions{
		MasterID:  "101",
		Narration: "Should fail",
		DryRun:    true,
	})
	if err == nil || !strings.Contains(err.Error(), "period locked") {
		t.Fatalf("expected period locked error on update, got: %v", err)
	}

	// Delete voucher dated on lock date -> rejected
	_, err = client.DeleteVoucherForCompany(ctx, "", "101", true)
	if err == nil || !strings.Contains(err.Error(), "period locked") {
		t.Fatalf("expected period locked error on delete, got: %v", err)
	}

	// Cancel voucher dated on lock date -> rejected
	_, err = client.CancelVoucherForCompany(ctx, "", "101", "", "", "", "Cancel", true)
	if err == nil || !strings.Contains(err.Error(), "period locked") {
		t.Fatalf("expected period locked error on cancel, got: %v", err)
	}

	// Create after lock date -> allowed
	res, err := client.CreateVoucherForCompany(ctx, "", "Payment", "2026-04-01", "", "", "Rent", "Unlocked",
		[]tally.VoucherEntryInput{
			{LedgerName: "Rent", Amount: 500, IsDebit: true},
			{LedgerName: "Cash", Amount: 500, IsDebit: false},
		}, nil, true, false)
	if err != nil || !res.Valid {
		t.Fatalf("expected create after lock date to succeed, got res=%+v err=%v", res, err)
	}

	rejected := client.QueryAuditLogs(10, "", "rejected")
	if len(rejected) < 4 {
		t.Errorf("expected at least 4 rejected audit entries, got %d", len(rejected))
	}
}

func TestBillAllocationsValidation_And_Idempotency(t *testing.T) {
	var postCount atomic.Int32
	mockLedgerXML := `<ENVELOPE><BODY><DATA><COLLECTION>
		<LEDGER NAME="Acme Corp"><PARENT>Sundry Debtors</PARENT></LEDGER>
		<LEDGER NAME="Sales Account"><PARENT>Sales Accounts</PARENT></LEDGER>
	</COLLECTION></DATA></BODY></ENVELOPE>`
	importOK := `<RESPONSE><CREATED>1</CREATED><ERRORS>0</ERRORS></RESPONSE>`

	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	client := tally.NewClient(config.TallyConfig{
		URL:             "http://mock-tally:9000",
		AuditLogFile:    auditPath,
		DisableThrottle: true,
	})
	client.SetTransport(fnRoundTripper(func(req *http.Request) (*http.Response, error) {
		bodyBytes, _ := io.ReadAll(req.Body)
		bodyStr := string(bodyBytes)
		resp := mockLedgerXML
		if strings.Contains(bodyStr, "<TALLYREQUEST>Import Data</TALLYREQUEST>") {
			postCount.Add(1)
			resp = importOK
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(resp)),
			Header:     make(http.Header),
		}, nil
	}))

	ctx := context.Background()

	// 1. Over-allocated bill_allocations must fail
	_, err := client.CreateVoucherWithOptions(ctx, tally.CreateVoucherOptions{
		VoucherType: "Sales",
		Date:        "20261120",
		Preview:     true,
		Entries: []tally.VoucherEntryInput{
			{
				LedgerName: "Acme Corp",
				Amount:     1000,
				IsDebit:    true,
				BillAllocations: []tally.BillAllocationInput{
					{Name: "INV-1", BillType: "New Ref", Amount: 1200},
				},
			},
			{LedgerName: "Sales Account", Amount: 1000, IsDebit: false},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "exceeds entry amount") {
		t.Fatalf("expected bill allocation sum error, got: %v", err)
	}

	// 2. Under-allocated bill_allocations must produce an On Account warning
	prevRes, err := client.CreateVoucherWithOptions(ctx, tally.CreateVoucherOptions{
		VoucherType: "Sales",
		Date:        "20261120",
		Preview:     true,
		Entries: []tally.VoucherEntryInput{
			{
				LedgerName: "Acme Corp",
				Amount:     1000,
				IsDebit:    true,
				BillAllocations: []tally.BillAllocationInput{
					{Name: "INV-1", BillType: "New Ref", Amount: 600},
				},
			},
			{LedgerName: "Sales Account", Amount: 1000, IsDebit: false},
		},
	})
	if err != nil || len(prevRes.AccountingWarnings) == 0 || !strings.Contains(prevRes.AccountingWarnings[0], "On Account") {
		t.Fatalf("expected On Account warning, got res=%+v err=%v", prevRes, err)
	}

	// 3. Idempotency key: second call must replay without hitting Tally Import Data
	opts := tally.CreateVoucherOptions{
		VoucherType:    "Sales",
		Date:           "20261120",
		Preview:        false,
		IdempotencyKey: "req-abc-123",
		Entries: []tally.VoucherEntryInput{
			{LedgerName: "Acme Corp", Amount: 1000, IsDebit: true},
			{LedgerName: "Sales Account", Amount: 1000, IsDebit: false},
		},
	}
	r1, err := client.CreateVoucherWithOptions(ctx, opts)
	if err != nil || r1.Status != "created" || r1.IdempotentReplay {
		t.Fatalf("expected first post created, got r1=%+v err=%v", r1, err)
	}
	r1.Entries[0].LedgerName = "Mutated Caller Copy"
	r2, err := client.CreateVoucherWithOptions(ctx, opts)
	if err != nil || !r2.IdempotentReplay || postCount.Load() != 1 {
		t.Fatalf("expected idempotent replay with postCount=1, got r2=%+v postCount=%d err=%v", r2, postCount.Load(), err)
	}
	if r2.Entries[0].LedgerName == "Mutated Caller Copy" {
		t.Fatalf("expected idempotent replay to return cloned slices, got mutated ledger name")
	}

	// Same idempotency key for a different company must NOT replay the first company's result
	optsOtherCo := opts
	optsOtherCo.Company = "Beta Corp"
	r3, err := client.CreateVoucherWithOptions(ctx, optsOtherCo)
	if err != nil || r3.IdempotentReplay || postCount.Load() != 2 {
		t.Fatalf("expected separate post for different company with same idempotency_key, got r3=%+v postCount=%d err=%v", r3, postCount.Load(), err)
	}

	// 4. Audit log file persisted
	rawAudit, err := os.ReadFile(auditPath)
	if err != nil || !strings.Contains(string(rawAudit), `"operation":"create_voucher"`) {
		t.Fatalf("expected persisted audit JSONL file, got err=%v content=%q", err, string(rawAudit))
	}
}

func TestStrictAccountingRules_ContraAndPayment(t *testing.T) {
	mockXML := `<ENVELOPE><BODY><DATA><COLLECTION>
		<LEDGER NAME="Cash"><PARENT>Cash-in-Hand</PARENT></LEDGER>
		<LEDGER NAME="Rent"><PARENT>Indirect Expenses</PARENT></LEDGER>
		<LEDGER NAME="Acme Corp"><PARENT>Sundry Debtors</PARENT></LEDGER>
	</COLLECTION></DATA></BODY></ENVELOPE>`

	client := tally.NewClient(config.TallyConfig{
		URL:                   "http://mock-tally:9000",
		StrictAccountingRules: true,
	})
	client.SetTransport(fnRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(mockXML)),
			Header:     make(http.Header),
		}, nil
	}))

	ctx := context.Background()
	_, err := client.CreateVoucherForCompany(ctx, "", "Contra", "20261120", "", "", "", "Bad contra",
		[]tally.VoucherEntryInput{
			{LedgerName: "Rent", Amount: 100, IsDebit: true},
			{LedgerName: "Cash", Amount: 100, IsDebit: false},
		}, nil, true, false)
	if err == nil || !strings.Contains(err.Error(), "accounting rule violation") {
		t.Fatalf("expected strict accounting rule violation for Contra, got: %v", err)
	}

	_, err = client.CreateVoucherForCompany(ctx, "", "Payment", "20261120", "", "", "", "No bank/cash",
		[]tally.VoucherEntryInput{
			{LedgerName: "Rent", Amount: 100, IsDebit: true},
			{LedgerName: "Acme Corp", Amount: 100, IsDebit: false},
		}, nil, true, false)
	if err == nil || !strings.Contains(err.Error(), "no Cash or Bank ledger") {
		t.Fatalf("expected strict accounting rule violation for Payment without Cash/Bank, got: %v", err)
	}
}

func TestMultiBatchAndCostCentrePreservation_And_StockResolution(t *testing.T) {
	mockXML := `<ENVELOPE><BODY><DATA><COLLECTION>
		<LEDGER NAME="Acme Corp"><PARENT>Sundry Debtors</PARENT></LEDGER>
		<LEDGER NAME="Sales Account"><PARENT>Sales Accounts</PARENT></LEDGER>
		<STOCKITEM NAME="Widget Pro 100"><PARENT>Primary</PARENT><BASEUNITS>Nos</BASEUNITS></STOCKITEM>
		<VOUCHER MASTERID="202" VOUCHERNUMBER="S-202" DATE="20261110" VOUCHERTYPENAME="Sales" PARTYLEDGERNAME="Acme Corp" AMOUNT="1000.00">
			<MASTERID>202</MASTERID><VOUCHERNUMBER>S-202</VOUCHERNUMBER><DATE>20261110</DATE><VOUCHERTYPENAME>Sales</VOUCHERTYPENAME><PARTYLEDGERNAME>Acme Corp</PARTYLEDGERNAME>
			<ALLLEDGERENTRIES.LIST>
				<LEDGERNAME>Acme Corp</LEDGERNAME><AMOUNT>-1000.00</AMOUNT>
			</ALLLEDGERENTRIES.LIST>
			<ALLLEDGERENTRIES.LIST>
				<LEDGERNAME>Sales Account</LEDGERNAME><AMOUNT>1000.00</AMOUNT>
				<CATEGORYALLOCATIONS.LIST>
					<CATEGORY>Primary Cost Category</CATEGORY>
					<COSTCENTREALLOCATIONS.LIST><NAME>North Region</NAME><AMOUNT>1000.00</AMOUNT></COSTCENTREALLOCATIONS.LIST>
				</CATEGORYALLOCATIONS.LIST>
			</ALLLEDGERENTRIES.LIST>
			<ALLINVENTORYENTRIES.LIST>
				<STOCKITEMNAME>Widget Pro 100</STOCKITEMNAME><AMOUNT>1000.00</AMOUNT><ACTUALQTY>10 Nos</ACTUALQTY><BILLEDQTY>10 Nos</BILLEDQTY>
				<BATCHALLOCATIONS.LIST><GODOWNNAME>Main Godown</GODOWNNAME><BATCHNAME>B1</BATCHNAME><AMOUNT>600.00</AMOUNT><ACTUALQTY>6 Nos</ACTUALQTY><BILLEDQTY>6 Nos</BILLEDQTY></BATCHALLOCATIONS.LIST>
				<BATCHALLOCATIONS.LIST><GODOWNNAME>Branch Godown</GODOWNNAME><BATCHNAME>B2</BATCHNAME><AMOUNT>400.00</AMOUNT><ACTUALQTY>4 Nos</ACTUALQTY><BILLEDQTY>4 Nos</BILLEDQTY></BATCHALLOCATIONS.LIST>
			</ALLINVENTORYENTRIES.LIST>
		</VOUCHER>
	</COLLECTION></DATA></BODY></ENVELOPE>`

	var capturedAlterXML string
	client := tally.NewClient(config.TallyConfig{URL: "http://mock-tally:9000", DisableThrottle: true})
	client.SetTransport(fnRoundTripper(func(req *http.Request) (*http.Response, error) {
		bodyBytes, _ := io.ReadAll(req.Body)
		bodyStr := string(bodyBytes)
		resp := mockXML
		if strings.Contains(bodyStr, "<TALLYREQUEST>Import Data</TALLYREQUEST>") {
			capturedAlterXML = bodyStr
			resp = `<RESPONSE><ALTERED>1</ALTERED><ERRORS>0</ERRORS></RESPONSE>`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(resp)),
			Header:     make(http.Header),
		}, nil
	}))

	ctx := context.Background()

	// Stock item fuzzy resolution
	resolved, from, err := client.ResolveStockItemName(ctx, "", "widget pro 100")
	if err != nil || resolved != "Widget Pro 100" || from != "widget pro 100" {
		t.Fatalf("expected stock resolution to 'Widget Pro 100', got resolved=%q from=%q err=%v", resolved, from, err)
	}
	if _, _, err := client.ResolveStockItemName(ctx, "", "Widget Pro"); err != nil {
		t.Fatalf("expected unambiguous substring stock resolution, got err=%v", err)
	}

	// Update narration on voucher 202 and ensure both batches + cost centre are preserved in Alter XML
	_, err = client.UpdateVoucherForCompany(ctx, tally.UpdateVoucherOptions{
		MasterID:  "202",
		Narration: "Updated narration",
		DryRun:    false,
	})
	if err != nil {
		t.Fatalf("UpdateVoucherForCompany failed: %v", err)
	}
	if !strings.Contains(capturedAlterXML, "Branch Godown") || !strings.Contains(capturedAlterXML, "B2") {
		t.Errorf("expected second batch allocation (Branch Godown / B2) to be preserved, got XML:\n%s", capturedAlterXML)
	}
	if !strings.Contains(capturedAlterXML, "Primary Cost Category") || !strings.Contains(capturedAlterXML, "North Region") {
		t.Errorf("expected cost centre allocation to be preserved, got XML:\n%s", capturedAlterXML)
	}
}

func TestBatchVouchers_And_MonthEndCheck(t *testing.T) {
	var importCalls atomic.Int32
	mockXML := `<ENVELOPE><BODY><DATA><COLLECTION>
		<LEDGER NAME="Cash"><PARENT>Cash-in-Hand</PARENT><OPENINGBALANCE>-100.00</OPENINGBALANCE><CLOSINGBALANCE>50.00</CLOSINGBALANCE></LEDGER>
		<LEDGER NAME="Suspense A/c"><PARENT>Suspense A/c</PARENT><OPENINGBALANCE>0</OPENINGBALANCE><CLOSINGBALANCE>-250.00</CLOSINGBALANCE></LEDGER>
		<LEDGER NAME="HDFC Bank"><PARENT>Bank Accounts</PARENT><OPENINGBALANCE>0</OPENINGBALANCE><CLOSINGBALANCE>-1000.00</CLOSINGBALANCE></LEDGER>
		<LEDGER NAME="Rent"><PARENT>Indirect Expenses</PARENT><OPENINGBALANCE>0</OPENINGBALANCE><CLOSINGBALANCE>0</CLOSINGBALANCE></LEDGER>
		<STOCKITEM NAME="Widget A"><PARENT>Primary</PARENT><BASEUNITS>Nos</BASEUNITS><CLOSINGBALANCE>-5 Nos</CLOSINGBALANCE><CLOSINGVALUE>-500.00</CLOSINGVALUE></STOCKITEM>
		<VOUCHER MASTERID="301" VOUCHERNUMBER="P-301" DATE="20261101" VOUCHERTYPENAME="Payment" PARTYLEDGERNAME="Rent" AMOUNT="500.00">
			<ALLLEDGERENTRIES.LIST>
				<LEDGERNAME>HDFC Bank</LEDGERNAME><AMOUNT>500.00</AMOUNT>
				<BANKALLOCATIONS.LIST><TRANSACTIONTYPE>NEFT</TRANSACTIONTYPE><AMOUNT>500.00</AMOUNT></BANKALLOCATIONS.LIST>
			</ALLLEDGERENTRIES.LIST>
			<ALLLEDGERENTRIES.LIST><LEDGERNAME>Rent</LEDGERNAME><AMOUNT>-500.00</AMOUNT></ALLLEDGERENTRIES.LIST>
		</VOUCHER>
	</COLLECTION></DATA></BODY></ENVELOPE>`

	client := tally.NewClient(config.TallyConfig{URL: "http://mock-tally:9000", DisableThrottle: true})
	client.SetTransport(fnRoundTripper(func(req *http.Request) (*http.Response, error) {
		bodyBytes, _ := io.ReadAll(req.Body)
		bodyStr := string(bodyBytes)
		resp := mockXML
		if strings.Contains(bodyStr, "<TALLYREQUEST>Import Data</TALLYREQUEST>") {
			importCalls.Add(1)
			if strings.Count(bodyStr, "<TALLYMESSAGE") != 2 {
				t.Errorf("expected 2 TALLYMESSAGE blocks in single batch XML, got %d", strings.Count(bodyStr, "<TALLYMESSAGE"))
			}
			resp = `<RESPONSE><CREATED>2</CREATED><ERRORS>0</ERRORS></RESPONSE>`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(resp)),
			Header:     make(http.Header),
		}, nil
	}))

	ctx := context.Background()

	// 1. Batch voucher import (2 vouchers in 1 HTTP POST)
	batchRes, err := client.CreateVouchersBatchForCompany(ctx, "", []tally.CreateVoucherOptions{
		{
			VoucherType: "Payment",
			Date:        "20261110",
			Entries: []tally.VoucherEntryInput{
				{LedgerName: "Rent", Amount: 100, IsDebit: true},
				{LedgerName: "Cash", Amount: 100, IsDebit: false},
			},
		},
		{
			VoucherType: "Payment",
			Date:        "20261111",
			Entries: []tally.VoucherEntryInput{
				{LedgerName: "Rent", Amount: 200, IsDebit: true},
				{LedgerName: "HDFC Bank", Amount: 200, IsDebit: false},
			},
		},
	}, false, false)
	if err != nil || batchRes.Status != "created" || batchRes.ChunksSent != 1 || importCalls.Load() != 1 {
		t.Fatalf("expected 1 batch import call for 2 vouchers, got res=%+v importCalls=%d err=%v", batchRes, importCalls.Load(), err)
	}

	// 2. Month-end check detects all 5 anomaly categories
	health, err := client.GetMonthEndCheckForCompany(ctx, "", "20261127")
	if err != nil {
		t.Fatalf("GetMonthEndCheckForCompany failed: %v", err)
	}
	if health.Healthy || health.SuspenseLedgers != 1 || health.NegativeCashBankCount != 1 || health.NegativeStockCount != 1 || health.UnreconciledBankCount != 1 || health.OpeningBalanceDiff == 0 {
		t.Errorf("expected all month-end anomalies detected, got: %+v", health)
	}
}

func TestAlterVoucher_PreservesAllocationsInventoryAndRules(t *testing.T) {
	mockLedgers := `<LEDGER NAME="Acme Corp"><PARENT>Sundry Debtors</PARENT></LEDGER>
		<LEDGER NAME="Sales Account"><PARENT>Sales Accounts</PARENT></LEDGER>
		<LEDGER NAME="HDFC Bank"><PARENT>Bank Accounts</PARENT></LEDGER>
		<LEDGER NAME="Rent"><PARENT>Indirect Expenses</PARENT></LEDGER>`
	mockSales := `<VOUCHER MASTERID="401" VOUCHERNUMBER="S-401" DATE="20261115" VOUCHERTYPENAME="Sales" PARTYLEDGERNAME="Acme Corp" AMOUNT="-1000.00">
			<MASTERID>401</MASTERID><VOUCHERNUMBER>S-401</VOUCHERNUMBER><DATE>20261115</DATE><VOUCHERTYPENAME>Sales</VOUCHERTYPENAME><PARTYLEDGERNAME>Acme Corp</PARTYLEDGERNAME>
			<ALLLEDGERENTRIES.LIST>
				<LEDGERNAME>Acme Corp</LEDGERNAME><AMOUNT>-1000.00</AMOUNT>
				<BILLALLOCATIONS.LIST><NAME>INV-401</NAME><BILLTYPE>New Ref</BILLTYPE><AMOUNT>-1000.00</AMOUNT></BILLALLOCATIONS.LIST>
				<BANKALLOCATIONS.LIST><TRANSACTIONTYPE>NEFT</TRANSACTIONTYPE><INSTRUMENTNUMBER>UTR401</INSTRUMENTNUMBER><AMOUNT>1000.00</AMOUNT></BANKALLOCATIONS.LIST>
			</ALLLEDGERENTRIES.LIST>
			<ALLLEDGERENTRIES.LIST>
				<LEDGERNAME>Sales Account</LEDGERNAME><AMOUNT>1000.00</AMOUNT>
				<CATEGORYALLOCATIONS.LIST>
					<CATEGORY>Primary Cost Category</CATEGORY>
					<COSTCENTREALLOCATIONS.LIST><NAME>West Zone</NAME><AMOUNT>1000.00</AMOUNT></COSTCENTREALLOCATIONS.LIST>
				</CATEGORYALLOCATIONS.LIST>
			</ALLLEDGERENTRIES.LIST>
			<ALLINVENTORYENTRIES.LIST>
				<STOCKITEMNAME>Widget Pro 100</STOCKITEMNAME><AMOUNT>1000.00</AMOUNT><ACTUALQTY>10 Nos</ACTUALQTY><BILLEDQTY>10 Nos</BILLEDQTY>
				<BATCHALLOCATIONS.LIST><GODOWNNAME>Main Godown</GODOWNNAME><BATCHNAME>B1</BATCHNAME><AMOUNT>600.00</AMOUNT><ACTUALQTY>6 Nos</ACTUALQTY><BILLEDQTY>6 Nos</BILLEDQTY></BATCHALLOCATIONS.LIST>
				<BATCHALLOCATIONS.LIST><GODOWNNAME>Branch Godown</GODOWNNAME><BATCHNAME>B2</BATCHNAME><AMOUNT>400.00</AMOUNT><ACTUALQTY>4 Nos</ACTUALQTY><BILLEDQTY>4 Nos</BILLEDQTY></BATCHALLOCATIONS.LIST>
			</ALLINVENTORYENTRIES.LIST>
		</VOUCHER>`
	mockContra := `<VOUCHER MASTERID="402" VOUCHERNUMBER="C-402" DATE="20261116" VOUCHERTYPENAME="Contra" AMOUNT="-500.00">
			<MASTERID>402</MASTERID><VOUCHERNUMBER>C-402</VOUCHERNUMBER><DATE>20261116</DATE><VOUCHERTYPENAME>Contra</VOUCHERTYPENAME>
			<ALLLEDGERENTRIES.LIST><LEDGERNAME>HDFC Bank</LEDGERNAME><AMOUNT>-500.00</AMOUNT></ALLLEDGERENTRIES.LIST>
			<ALLLEDGERENTRIES.LIST><LEDGERNAME>HDFC Bank</LEDGERNAME><AMOUNT>500.00</AMOUNT></ALLLEDGERENTRIES.LIST>
		</VOUCHER>`

	var capturedAlterXML string
	client := tally.NewClient(config.TallyConfig{
		URL:                   "http://mock-tally:9000",
		StrictAccountingRules: true,
		DisableThrottle:       true,
	})
	client.SetTransport(fnRoundTripper(func(req *http.Request) (*http.Response, error) {
		bodyBytes, _ := io.ReadAll(req.Body)
		bodyStr := string(bodyBytes)
		resp := `<ENVELOPE><BODY><DATA><COLLECTION>` + mockLedgers + mockSales + mockContra + `</COLLECTION></DATA></BODY></ENVELOPE>`
		if strings.Contains(bodyStr, "$MasterId = 402") {
			resp = `<ENVELOPE><BODY><DATA><COLLECTION>` + mockLedgers + mockContra + `</COLLECTION></DATA></BODY></ENVELOPE>`
		} else if strings.Contains(bodyStr, "<TALLYREQUEST>Import Data</TALLYREQUEST>") {
			capturedAlterXML = bodyStr
			resp = `<RESPONSE><ALTERED>1</ALTERED><ERRORS>0</ERRORS></RESPONSE>`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(resp)),
			Header:     make(http.Header),
		}, nil
	}))

	ctx := context.Background()

	// 1. Altering narration must preserve inventory batches, bill allocations, bank allocations, and cost centres
	res, err := client.AlterVoucherForCompany(ctx, "", "401", "", "", "", "", "", "", "Narration updated safely", nil, false)
	if err != nil {
		t.Fatalf("AlterVoucherForCompany failed: %v", err)
	}
	if res.Status != "altered" || len(res.InventoryEntries) != 1 || len(res.InventoryEntries[0].BatchAllocations) != 2 {
		t.Fatalf("expected preserved multi-batch inventory in AlterVoucherResult, got: %+v", res)
	}
	for _, want := range []string{"Widget Pro 100", "Branch Godown", "INV-401", "UTR401", "Primary Cost Category", "West Zone"} {
		if !strings.Contains(capturedAlterXML, want) {
			t.Errorf("expected %q preserved in Alter XML, got:\n%s", want, capturedAlterXML)
		}
	}

	// Audit log must include Before snapshot for alter_voucher
	applied := client.QueryAuditLogs(5, "alter_voucher", "applied")
	if len(applied) == 0 || applied[0].Before == nil {
		t.Errorf("expected applied alter_voucher audit entry with Before snapshot, got: %+v", applied)
	}

	// 2. StrictAccountingRules must reject non-Cash/Bank entry when altering a Contra voucher
	_, err = client.AlterVoucherForCompany(ctx, "", "402", "", "", "", "", "", "", "", []tally.VoucherEntryInput{
		{LedgerName: "Rent", Amount: 500, IsDebit: true},
		{LedgerName: "HDFC Bank", Amount: 500, IsDebit: false},
	}, true)
	if err == nil || !strings.Contains(err.Error(), "accounting rule violation") {
		t.Fatalf("expected strict accounting rule violation on Contra alter, got: %v", err)
	}
}

func TestGSTSummary_CreditNoteAndDebitNoteNetting(t *testing.T) {
	mockXML := `<ENVELOPE><BODY><DATA><COLLECTION>
		<LEDGER NAME="Buyer B2B"><PARENT>Sundry Debtors</PARENT><PARTYGSTIN>27AABCU9603R1ZM</PARTYGSTIN></LEDGER>
		<LEDGER NAME="Supplier B2B"><PARENT>Sundry Creditors</PARENT><PARTYGSTIN>29AABCU9603R1ZX</PARTYGSTIN></LEDGER>
		<VOUCHER MASTERID="1" VOUCHERNUMBER="S-1" DATE="20261110" VOUCHERTYPENAME="Sales" PARTYLEDGERNAME="Buyer B2B" AMOUNT="-1180.00">
			<ALLLEDGERENTRIES.LIST><LEDGERNAME>Buyer B2B</LEDGERNAME><AMOUNT>-1180.00</AMOUNT></ALLLEDGERENTRIES.LIST>
			<ALLLEDGERENTRIES.LIST><LEDGERNAME>Sales Account</LEDGERNAME><AMOUNT>1000.00</AMOUNT></ALLLEDGERENTRIES.LIST>
			<ALLLEDGERENTRIES.LIST><LEDGERNAME>IGST</LEDGERNAME><AMOUNT>180.00</AMOUNT></ALLLEDGERENTRIES.LIST>
		</VOUCHER>
		<VOUCHER MASTERID="2" VOUCHERNUMBER="CN-1" DATE="20261112" VOUCHERTYPENAME="Credit Note" PARTYLEDGERNAME="Buyer B2B" AMOUNT="236.00">
			<ALLLEDGERENTRIES.LIST><LEDGERNAME>Buyer B2B</LEDGERNAME><AMOUNT>236.00</AMOUNT></ALLLEDGERENTRIES.LIST>
			<ALLLEDGERENTRIES.LIST><LEDGERNAME>Sales Account</LEDGERNAME><AMOUNT>-200.00</AMOUNT></ALLLEDGERENTRIES.LIST>
			<ALLLEDGERENTRIES.LIST><LEDGERNAME>IGST</LEDGERNAME><AMOUNT>-36.00</AMOUNT></ALLLEDGERENTRIES.LIST>
		</VOUCHER>
		<VOUCHER MASTERID="3" VOUCHERNUMBER="P-1" DATE="20261113" VOUCHERTYPENAME="Purchase" PARTYLEDGERNAME="Supplier B2B" AMOUNT="590.00">
			<ALLLEDGERENTRIES.LIST><LEDGERNAME>Supplier B2B</LEDGERNAME><AMOUNT>590.00</AMOUNT></ALLLEDGERENTRIES.LIST>
			<ALLLEDGERENTRIES.LIST><LEDGERNAME>Purchase Account</LEDGERNAME><AMOUNT>-500.00</AMOUNT></ALLLEDGERENTRIES.LIST>
			<ALLLEDGERENTRIES.LIST><LEDGERNAME>IGST</LEDGERNAME><AMOUNT>-90.00</AMOUNT></ALLLEDGERENTRIES.LIST>
		</VOUCHER>
		<VOUCHER MASTERID="4" VOUCHERNUMBER="DN-1" DATE="20261114" VOUCHERTYPENAME="Debit Note" PARTYLEDGERNAME="Supplier B2B" AMOUNT="-118.00">
			<ALLLEDGERENTRIES.LIST><LEDGERNAME>Supplier B2B</LEDGERNAME><AMOUNT>-118.00</AMOUNT></ALLLEDGERENTRIES.LIST>
			<ALLLEDGERENTRIES.LIST><LEDGERNAME>Purchase Account</LEDGERNAME><AMOUNT>100.00</AMOUNT></ALLLEDGERENTRIES.LIST>
			<ALLLEDGERENTRIES.LIST><LEDGERNAME>IGST</LEDGERNAME><AMOUNT>18.00</AMOUNT></ALLLEDGERENTRIES.LIST>
		</VOUCHER>
	</COLLECTION></DATA></BODY></ENVELOPE>`

	client := tally.NewClient(config.TallyConfig{URL: "http://mock-tally:9000", DisableThrottle: true})
	client.SetTransport(fnRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(mockXML)),
			Header:     make(http.Header),
		}, nil
	}))

	gst, err := client.GetGSTSummaryForCompany(context.Background(), "", "20261101", "20261130", true)
	if err != nil {
		t.Fatalf("GetGSTSummaryForCompany failed: %v", err)
	}
	if gst.TotalSalesValue != 944 || gst.OutputTax.IGST != 144 {
		t.Errorf("expected net sales=944 (1180-236) and output IGST=144 (180-36), got sales=%.2f igst=%.2f", gst.TotalSalesValue, gst.OutputTax.IGST)
	}
	if gst.TotalPurchaseValue != 472 || gst.InputTaxCredit.IGST != 72 {
		t.Errorf("expected net purchase=472 (590-118) and ITC IGST=72 (90-18), got purchase=%.2f itc=%.2f", gst.TotalPurchaseValue, gst.InputTaxCredit.IGST)
	}
	if gst.NetGSTPayable.Total != 72 {
		t.Errorf("expected net GST payable=72 (144-72), got %.2f", gst.NetGSTPayable.Total)
	}
	if gst.B2BSales.TaxAmount != 144 || gst.B2BPurchases.TaxAmount != 72 {
		t.Errorf("expected B2B breakdown taxes 144 and 72, got sales=%.2f purchase=%.2f", gst.B2BSales.TaxAmount, gst.B2BPurchases.TaxAmount)
	}
}

func TestNaNInfValidation_And_XMLFieldClear(t *testing.T) {
	mockXML := `<ENVELOPE><BODY><DATA><COLLECTION>
		<LEDGER NAME="Cash"><PARENT>Cash-in-Hand</PARENT></LEDGER>
		<LEDGER NAME="Rent"><PARENT>Indirect Expenses</PARENT></LEDGER>
		<VOUCHER MASTERID="10" VOUCHERNUMBER="P-10" DATE="20261110" VOUCHERTYPENAME="Payment">
			<MASTERID>10</MASTERID><VOUCHERNUMBER>P-10</VOUCHERNUMBER><DATE>20261110</DATE><VOUCHERTYPENAME>Payment</VOUCHERTYPENAME>
			<ALLLEDGERENTRIES.LIST><LEDGERNAME>Rent</LEDGERNAME><AMOUNT>-100</AMOUNT></ALLLEDGERENTRIES.LIST>
			<ALLLEDGERENTRIES.LIST><LEDGERNAME>Cash</LEDGERNAME><AMOUNT>100</AMOUNT></ALLLEDGERENTRIES.LIST>
		</VOUCHER>
	</COLLECTION></DATA></BODY></ENVELOPE>`

	client := tally.NewClient(config.TallyConfig{URL: "http://mock-tally:9000", DisableThrottle: true})
	client.SetTransport(fnRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(mockXML)),
			Header:     make(http.Header),
		}, nil
	}))

	ctx := context.Background()
	for _, badAmt := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		_, err := client.CreateVoucherWithOptions(ctx, tally.CreateVoucherOptions{
			VoucherType: "Payment",
			Date:        "20261110",
			Preview:     true,
			Entries: []tally.VoucherEntryInput{
				{LedgerName: "Rent", Amount: badAmt, IsDebit: true},
				{LedgerName: "Cash", Amount: badAmt, IsDebit: false},
			},
		})
		if err == nil || !strings.Contains(err.Error(), "finite") {
			t.Errorf("expected finite amount error on create for %v, got: %v", badAmt, err)
		}

		_, err = client.UpdateVoucherForCompany(ctx, tally.UpdateVoucherOptions{
			MasterID: "10",
			DryRun:   true,
			Entries: []tally.VoucherEntryInput{
				{LedgerName: "Rent", Amount: badAmt, IsDebit: true},
				{LedgerName: "Cash", Amount: badAmt, IsDebit: false},
			},
		})
		if err == nil || !strings.Contains(err.Error(), "finite") {
			t.Errorf("expected finite amount error on update for %v, got: %v", badAmt, err)
		}
	}

	// BuildGetVoucherXML must request CategoryAllocations.List.*
	gvXML, err := tally.BuildGetVoucherXML("", "10", "", "", "")
	if err != nil || !strings.Contains(gvXML, "CategoryAllocations.List.*") {
		t.Fatalf("expected CategoryAllocations.List.* in BuildGetVoucherXML, got err=%v xml=%s", err, gvXML)
	}

	// BuildUpdateLedgerXML must emit clearing tags when State/Country/Address are explicitly empty
	empty := ""
	updXML, err := tally.BuildUpdateLedgerXML(tally.LedgerWriteOptions{
		Name:       "Cash",
		State:      &empty,
		Country:    &empty,
		Address:    nil,
		HasAddress: true,
	})
	if err != nil {
		t.Fatalf("BuildUpdateLedgerXML failed: %v", err)
	}
	for _, tag := range []string{"<LEDGERSTATENAME></LEDGERSTATENAME>", "<COUNTRYNAME></COUNTRYNAME>", `<ADDRESS.LIST TYPE="String">`} {
		if !strings.Contains(updXML, tag) {
			t.Errorf("expected clearing tag %s in update XML:\n%s", tag, updXML)
		}
	}
}

func TestBatchVouchers_IntraDup_Idempotency_And_PartialFailure(t *testing.T) {
	mockLedgers := `<ENVELOPE><BODY><DATA><COLLECTION>
		<LEDGER NAME="Cash"><PARENT>Cash-in-Hand</PARENT></LEDGER>
		<LEDGER NAME="Rent"><PARENT>Indirect Expenses</PARENT></LEDGER>
	</COLLECTION></DATA></BODY></ENVELOPE>`

	var importCalls atomic.Int32
	client := tally.NewClient(config.TallyConfig{URL: "http://mock-tally:9000", DisableThrottle: true})
	client.SetTransport(fnRoundTripper(func(req *http.Request) (*http.Response, error) {
		bodyBytes, _ := io.ReadAll(req.Body)
		bodyStr := string(bodyBytes)
		resp := mockLedgers
		if strings.Contains(bodyStr, "<TALLYREQUEST>Import Data</TALLYREQUEST>") {
			callNo := importCalls.Add(1)
			if callNo == 2 {
				resp = `<RESPONSE><ERRORS>1</ERRORS><LINEERROR>Chunk 2 rejected</LINEERROR></RESPONSE>`
			} else {
				resp = `<RESPONSE><CREATED>50</CREATED><ERRORS>0</ERRORS></RESPONSE>`
			}
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(resp)),
			Header:     make(http.Header),
		}, nil
	}))

	ctx := context.Background()

	// 1. Intra-batch duplicate rejected when preview=false
	_, err := client.CreateVouchersBatchForCompany(ctx, "", []tally.CreateVoucherOptions{
		{
			VoucherType:   "Payment",
			Date:          "20261110",
			VoucherNumber: "P-1",
			Entries: []tally.VoucherEntryInput{
				{LedgerName: "Rent", Amount: 100, IsDebit: true},
				{LedgerName: "Cash", Amount: 100, IsDebit: false},
			},
		},
		{
			VoucherType:   "Payment",
			Date:          "20261110",
			VoucherNumber: "P-1",
			Entries: []tally.VoucherEntryInput{
				{LedgerName: "Rent", Amount: 100, IsDebit: true},
				{LedgerName: "Cash", Amount: 100, IsDebit: false},
			},
		},
	}, false, false)
	if err == nil || !strings.Contains(err.Error(), "batch validation failed") {
		t.Fatalf("expected intra-batch duplicate failure, got: %v", err)
	}

	// 2. 55-voucher batch: chunk 1 (50) succeeds, chunk 2 (5) fails -> partial error + partial audit + idempotency preserved for chunk 1
	batch := make([]tally.CreateVoucherOptions, 55)
	for i := range batch {
		batch[i] = tally.CreateVoucherOptions{
			VoucherType:    "Payment",
			Date:           "20261110",
			VoucherNumber:  fmt.Sprintf("P-%d", i+100),
			IdempotencyKey: fmt.Sprintf("idem-%d", i+100),
			Entries: []tally.VoucherEntryInput{
				{LedgerName: "Rent", Amount: float64(100 + i), IsDebit: true},
				{LedgerName: "Cash", Amount: float64(100 + i), IsDebit: false},
			},
		}
	}
	_, err = client.CreateVouchersBatchForCompany(ctx, "", batch, false, false)
	if err == nil || !strings.Contains(err.Error(), "50/55 vouchers") {
		t.Fatalf("expected partial commit error naming 50/55 vouchers, got: %v", err)
	}

	partialAudits := client.QueryAuditLogs(5, "create_vouchers_batch", "partial")
	if len(partialAudits) != 1 {
		t.Fatalf("expected 1 partial audit entry, got %d", len(partialAudits))
	}

	// Re-running the same batch should replay chunk 1 (50 items) and only send the remaining 5 items in 1 chunk!
	res2, err := client.CreateVouchersBatchForCompany(ctx, "", batch, false, false)
	if err != nil {
		t.Fatalf("expected retry of batch to succeed for remaining 5 items, got: %v", err)
	}
	if res2.ChunksSent != 1 || res2.Items[0].Status != "idempotent_replay" || res2.Items[54].Status != "created" {
		t.Errorf("unexpected retry batch result: chunks=%d item0=%s item54=%s", res2.ChunksSent, res2.Items[0].Status, res2.Items[54].Status)
	}
}

func TestGetVoucher_Ambiguity_MonthEndPriorFY_And_MasterErrorProp(t *testing.T) {
	var bankReconFrom string
	var ledgerToDate string
	mockXML := `<ENVELOPE><BODY><DATA><COLLECTION>
		<GROUP NAME="Petty Cash Sub"><PARENT>Cash-in-Hand</PARENT></GROUP>
		<LEDGER NAME="Branch Petty Cash"><PARENT>Petty Cash Sub</PARENT><CLOSINGBALANCE>25.00</CLOSINGBALANCE></LEDGER>
		<LEDGER NAME="HDFC Bank"><PARENT>Bank Accounts</PARENT><CLOSINGBALANCE>-500.00</CLOSINGBALANCE></LEDGER>
		<VOUCHER MASTERID="11" VOUCHERNUMBER="DUP-1" DATE="20250315" VOUCHERTYPENAME="Sales"><MASTERID>11</MASTERID><VOUCHERNUMBER>DUP-1</VOUCHERNUMBER><DATE>20250315</DATE><VOUCHERTYPENAME>Sales</VOUCHERTYPENAME></VOUCHER>
		<VOUCHER MASTERID="12" VOUCHERNUMBER="DUP-1" DATE="20250316" VOUCHERTYPENAME="Purchase"><MASTERID>12</MASTERID><VOUCHERNUMBER>DUP-1</VOUCHERNUMBER><DATE>20250316</DATE><VOUCHERTYPENAME>Purchase</VOUCHERTYPENAME></VOUCHER>
	</COLLECTION></DATA></BODY></ENVELOPE>`

	client := tally.NewClient(config.TallyConfig{URL: "http://mock-tally:9000", DisableThrottle: true, DisableCache: true})
	client.SetTransport(fnRoundTripper(func(req *http.Request) (*http.Response, error) {
		bodyBytes, _ := io.ReadAll(req.Body)
		bodyStr := string(bodyBytes)
		if strings.Contains(bodyStr, "LedgerColl") && strings.Contains(bodyStr, "<SVTODATE>") {
			ledgerToDate = bodyStr
		}
		if strings.Contains(bodyStr, "LedgerStatementColl") {
			bankReconFrom = bodyStr
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(mockXML)),
			Header:     make(http.Header),
		}, nil
	}))

	ctx := context.Background()

	// 1. Ambiguous voucher lookup by voucher_number without voucher_type/master_id must fail
	if _, err := client.GetVoucherForCompany(ctx, "", "", "DUP-1", "", ""); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguous voucher error, got: %v", err)
	}
	// Disambiguated by voucher_type succeeds
	if v, err := client.GetVoucherForCompany(ctx, "", "", "DUP-1", "Purchase", ""); err != nil || v.MasterID != "12" {
		t.Fatalf("expected Purchase voucher 12, got v=%+v err=%v", v, err)
	}

	// 2. MonthEndCheck with prior-FY as_on_date=20250331 uses 20240401..20250331 and catches custom Cash subgroup
	me, err := client.GetMonthEndCheckForCompany(ctx, "", "20250331")
	if err != nil {
		t.Fatalf("GetMonthEndCheckForCompany failed: %v", err)
	}
	if me.NegativeCashBankCount != 1 {
		t.Errorf("expected custom subgroup 'Petty Cash Sub' negative cash detected, got %+v", me)
	}
	if !strings.Contains(ledgerToDate, "<SVTODATE>20250331</SVTODATE>") {
		t.Errorf("expected SVTODATE=20250331 passed to ledger fetch, got:\n%s", ledgerToDate)
	}
	if !strings.Contains(bankReconFrom, "<SVFROMDATE>20240401</SVFROMDATE>") {
		t.Errorf("expected prior-FY SVFROMDATE=20240401 in bank recon, got:\n%s", bankReconFrom)
	}

	// 3. Transport errors on CreateLedgerWithOptions / CreateStockItemForCompany must propagate even in preview
	offlineClient := tally.NewClient(config.TallyConfig{URL: "http://mock-tally:9000", DisableThrottle: true})
	offlineClient.SetTransport(fnRoundTripper(func(req *http.Request) (*http.Response, error) {
		return nil, errors.New("dial tcp: connection refused")
	}))
	if _, err := offlineClient.CreateLedgerWithOptions(ctx, tally.LedgerWriteOptions{Name: "New Co", Parent: "Sundry Debtors"}, true); err == nil {
		t.Errorf("expected CreateLedgerWithOptions preview to fail when Tally is unreachable")
	}
	if _, err := offlineClient.CreateStockItemForCompany(ctx, "", "Item X", "", "Nos", "", 0, "", "", 0, true); err == nil {
		t.Errorf("expected CreateStockItemForCompany preview to fail when Tally is unreachable")
	}
}
