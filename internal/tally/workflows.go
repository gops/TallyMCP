package tally

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	recentPostTTL         = 5 * time.Minute
	maxRecentPosts        = 512
	idempotencyTTL        = 24 * time.Hour
	maxIdempotencyEntries = 1000
)

func cloneCreateVoucherResult(src *CreateVoucherResult) *CreateVoucherResult {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Entries = slices.Clone(src.Entries)
	cp.InventoryEntries = slices.Clone(src.InventoryEntries)
	cp.AccountingWarnings = slices.Clone(src.AccountingWarnings)
	return &cp
}

func scopedIdempotencyKey(company, key string) string {
	return strings.ToLower(strings.TrimSpace(company)) + "|" + strings.TrimSpace(key)
}

func (c *Client) pruneRecentPostsLocked(now time.Time) {
	for k, ts := range c.recentPosts {
		if now.Sub(ts) >= recentPostTTL {
			delete(c.recentPosts, k)
		}
	}
	for len(c.recentPosts) > maxRecentPosts {
		var oldestKey string
		var oldestTime time.Time
		first := true
		for k, ts := range c.recentPosts {
			if first || ts.Before(oldestTime) {
				oldestKey = k
				oldestTime = ts
				first = false
			}
		}
		if oldestKey == "" {
			break
		}
		delete(c.recentPosts, oldestKey)
	}
}

func (c *Client) pruneIdempotencyLocked(now time.Time) {
	for k, entry := range c.idempotencyResults {
		if now.Sub(entry.createdAt) >= idempotencyTTL {
			delete(c.idempotencyResults, k)
		}
	}
	for len(c.idempotencyResults) > maxIdempotencyEntries {
		var oldestKey string
		var oldestTime time.Time
		first := true
		for k, entry := range c.idempotencyResults {
			if first || entry.createdAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = entry.createdAt
				first = false
			}
		}
		if oldestKey == "" {
			break
		}
		delete(c.idempotencyResults, oldestKey)
	}
}

func isFiniteNonZero(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v != 0
}

func (c *Client) recordPostAndIdempotency(company, voucherType, date, partyLedger string, totalDebit float64, idemKey string, result *CreateVoucherResult) {
	postFingerprint := fmt.Sprintf("%s|%s|%s|%s|%.2f", strings.ToLower(company), strings.ToLower(voucherType), date, strings.ToLower(partyLedger), totalDebit)
	now := time.Now()
	c.idempotencyMu.Lock()
	if c.recentPosts == nil {
		c.recentPosts = make(map[string]time.Time)
	}
	c.recentPosts[postFingerprint] = now
	c.pruneRecentPostsLocked(now)
	if trimmedKey := strings.TrimSpace(idemKey); trimmedKey != "" && result != nil {
		if c.idempotencyResults == nil {
			c.idempotencyResults = make(map[string]idempotencyEntry)
		}
		scopedKey := scopedIdempotencyKey(company, trimmedKey)
		c.idempotencyResults[scopedKey] = idempotencyEntry{
			result:    cloneCreateVoucherResult(result),
			createdAt: now,
		}
		c.pruneIdempotencyLocked(now)
	}
	c.idempotencyMu.Unlock()
}

func isCashOrBankParent(parent string) bool {
	p := strings.ToLower(strings.TrimSpace(parent))
	return strings.Contains(p, "cash") || strings.Contains(p, "bank")
}

// validateVoucherAccountingRules checks voucher-type/ledger-nature conventions (e.g. Contra Cash/Bank only, Payment/Receipt has Cash/Bank).
func (c *Client) validateVoucherAccountingRules(ctx context.Context, company, voucherType string, entries []VoucherEntryInput) ([]string, error) {
	vType := strings.ToLower(strings.TrimSpace(voucherType))
	if vType != "contra" && vType != "payment" && vType != "receipt" {
		return nil, nil
	}

	ledgers, err := c.ListLedgersForCompany(ctx, company, "")
	if err != nil || len(ledgers) == 0 {
		return nil, nil
	}

	parentByName := make(map[string]string, len(ledgers))
	for _, l := range ledgers {
		parentByName[strings.ToLower(strings.TrimSpace(l.Name))] = l.Parent
	}

	var warnings []string
	hasCashOrBank := false
	allKnown := true

	for _, e := range entries {
		parent, ok := parentByName[strings.ToLower(strings.TrimSpace(e.LedgerName))]
		if !ok || strings.TrimSpace(parent) == "" {
			allKnown = false
			continue
		}
		if isCashOrBankParent(parent) {
			hasCashOrBank = true
		} else if vType == "contra" {
			warnings = append(warnings, fmt.Sprintf("Contra voucher includes non-Cash/Bank ledger %q (parent: %q)", e.LedgerName, parent))
		}
	}

	if (vType == "payment" || vType == "receipt") && allKnown && !hasCashOrBank {
		warnings = append(warnings, fmt.Sprintf("%s voucher has no Cash or Bank ledger entry", voucherType))
	}

	if len(warnings) > 0 && c.strictAccountingRules {
		return warnings, fmt.Errorf("accounting rule violation: %s", strings.Join(warnings, "; "))
	}
	return warnings, nil
}

// CreateVoucherForCompany validates, resolves ledgers, checks for duplicates, and either previews or imports a voucher into Tally.
func (c *Client) CreateVoucherForCompany(
	ctx context.Context,
	company, voucherType, date, voucherNumber, reference, partyLedger, narration string,
	rawEntries []VoucherEntryInput,
	rawInventory []InventoryEntryInput,
	preview, allowDuplicate bool,
) (*CreateVoucherResult, error) {
	return c.CreateVoucherWithOptions(ctx, CreateVoucherOptions{
		Company:          company,
		VoucherType:      voucherType,
		Date:             date,
		VoucherNumber:    voucherNumber,
		Reference:        reference,
		PartyLedger:      partyLedger,
		Narration:        narration,
		Entries:          rawEntries,
		InventoryEntries: rawInventory,
		Preview:          preview,
		AllowDuplicate:   allowDuplicate,
	})
}

// prepareVoucherForCreate validates, resolves ledgers/stock items, checks period lock & duplicates, and builds the XML action spec.
func (c *Client) prepareVoucherForCreate(ctx context.Context, opts CreateVoucherOptions) (*CreateVoucherResult, VoucherActionSpec, error) {
	vType := NormalizeVoucherTypeAlias(opts.VoucherType)
	if vType == "" {
		return nil, VoucherActionSpec{}, fmt.Errorf("voucher_type cannot be empty")
	}
	cleanDate := CleanDate(opts.Date)
	if cleanDate == "" {
		cleanDate = time.Now().Format("20060102")
	}
	if err := c.checkPeriodLock(opts.Company, cleanDate, "create_voucher", opts.Preview); err != nil {
		return nil, VoucherActionSpec{}, err
	}
	if len(opts.Entries) < 2 {
		return nil, VoucherActionSpec{}, fmt.Errorf("at least 2 ledger entries are required (debit and credit)")
	}

	resolvedEntries := make([]VoucherEntryInput, 0, len(opts.Entries))
	var totalDebit, totalCredit float64
	var accountingWarnings []string

	for i, e := range opts.Entries {
		name := strings.TrimSpace(e.LedgerName)
		if name == "" {
			return nil, VoucherActionSpec{}, fmt.Errorf("entry[%d] ledger_name cannot be empty", i)
		}
		if !isFiniteNonZero(e.Amount) {
			return nil, VoucherActionSpec{}, fmt.Errorf("entry[%d] (%s) amount must be a finite non-zero number", i, name)
		}

		resolvedName, correctedFrom, rErr := c.ResolveLedgerName(ctx, opts.Company, name)
		if rErr != nil {
			return nil, VoucherActionSpec{}, fmt.Errorf("entry[%d]: %w", i, rErr)
		}

		absAmt := math.Abs(e.Amount)
		isDebit := e.IsDebit
		if !isDebit && e.Amount < 0 {
			isDebit = true
		}

		signedAmt := absAmt
		deemedPos := "No"
		if isDebit {
			signedAmt = -absAmt
			deemedPos = "Yes"
			totalDebit += absAmt
		} else {
			totalCredit += absAmt
		}

		var resolvedBills []BillAllocationInput
		var billSum float64
		for bi, b := range e.BillAllocations {
			bName := strings.TrimSpace(b.Name)
			if bName == "" {
				bName = strings.TrimSpace(b.BillName)
			}
			if bName == "" {
				return nil, VoucherActionSpec{}, fmt.Errorf("entry[%d].bill_allocations[%d] name/bill_name cannot be empty", i, bi)
			}
			if !isFiniteNonZero(b.Amount) {
				return nil, VoucherActionSpec{}, fmt.Errorf("entry[%d].bill_allocations[%d] (%s) amount must be a finite non-zero number", i, bi, bName)
			}
			bType := strings.TrimSpace(b.BillType)
			if bType == "" {
				bType = "New Ref"
			}
			billSum += math.Abs(b.Amount)
			bSigned := math.Abs(b.Amount)
			if isDebit {
				bSigned = -bSigned
			}
			resolvedBills = append(resolvedBills, BillAllocationInput{
				Name:     bName,
				BillType: bType,
				Amount:   round2(bSigned),
			})
		}
		if len(resolvedBills) > 0 {
			if round2(billSum) > round2(absAmt)+0.01 {
				return nil, VoucherActionSpec{}, fmt.Errorf("entry[%d] (%s): bill_allocations total (%.2f) exceeds entry amount (%.2f)", i, resolvedName, round2(billSum), round2(absAmt))
			}
			if round2(billSum) < round2(absAmt)-0.01 {
				accountingWarnings = append(accountingWarnings, fmt.Sprintf("entry[%d] (%s): bill_allocations total (%.2f) is less than entry amount (%.2f); remainder %.2f will be On Account", i, resolvedName, round2(billSum), round2(absAmt), round2(absAmt-billSum)))
			}
		}

		resolvedEntries = append(resolvedEntries, VoucherEntryInput{
			LedgerName:          resolvedName,
			ResolvedFrom:        correctedFrom,
			Amount:              round2(signedAmt),
			IsDebit:             isDebit,
			IsDeemedPositive:    deemedPos,
			BillAllocations:     resolvedBills,
			BankAllocations:     e.BankAllocations,
			CategoryAllocations: e.CategoryAllocations,
		})
	}

	totalDebit = round2(totalDebit)
	totalCredit = round2(totalCredit)
	if !(math.Abs(totalDebit-totalCredit) <= 0.01) {
		return nil, VoucherActionSpec{}, fmt.Errorf("voucher is unbalanced: total_debit=%.2f != total_credit=%.2f (difference=%.2f)", totalDebit, totalCredit, math.Abs(totalDebit-totalCredit))
	}

	ruleWarnings, ruleErr := c.validateVoucherAccountingRules(ctx, opts.Company, vType, resolvedEntries)
	accountingWarnings = append(accountingWarnings, ruleWarnings...)
	if ruleErr != nil {
		return nil, VoucherActionSpec{}, ruleErr
	}

	resolvedInv := make([]InventoryEntryInput, 0, len(opts.InventoryEntries))
	for i, inv := range opts.InventoryEntries {
		itemName := strings.TrimSpace(inv.StockItemName)
		if itemName == "" {
			return nil, VoucherActionSpec{}, fmt.Errorf("inventory_entries[%d] stock_item_name cannot be empty", i)
		}
		if !isFiniteNonZero(inv.Amount) {
			return nil, VoucherActionSpec{}, fmt.Errorf("inventory_entries[%d] (%s) amount must be a finite non-zero number", i, itemName)
		}
		resolvedItem, itemCorrectedFrom, sErr := c.ResolveStockItemName(ctx, opts.Company, itemName)
		if sErr != nil {
			return nil, VoucherActionSpec{}, fmt.Errorf("inventory_entries[%d]: %w", i, sErr)
		}
		isDebit := inv.IsDebit || inv.Amount < 0
		if !inv.IsDebit && inv.Amount > 0 && strings.EqualFold(vType, "Purchase") {
			isDebit = true
		}
		signedAmt := math.Abs(inv.Amount)
		deemedPos := "No"
		if isDebit {
			signedAmt = -signedAmt
			deemedPos = "Yes"
		}
		actualQty := strings.TrimSpace(inv.ActualQty)
		billedQty := strings.TrimSpace(inv.BilledQty)
		if actualQty == "" {
			actualQty = billedQty
		}
		resolvedInv = append(resolvedInv, InventoryEntryInput{
			StockItemName:    resolvedItem,
			ResolvedFrom:     itemCorrectedFrom,
			Rate:             strings.TrimSpace(inv.Rate),
			BilledQty:        billedQty,
			ActualQty:        actualQty,
			Amount:           round2(signedAmt),
			IsDebit:          isDebit,
			IsDeemedPositive: deemedPos,
			GodownName:       strings.TrimSpace(inv.GodownName),
			BatchName:        strings.TrimSpace(inv.BatchName),
			BatchAllocations: inv.BatchAllocations,
		})
	}

	resolvedParty := strings.TrimSpace(opts.PartyLedger)
	if resolvedParty != "" {
		pName, _, pErr := c.ResolveLedgerName(ctx, opts.Company, resolvedParty)
		if pErr != nil {
			return nil, VoucherActionSpec{}, fmt.Errorf("party_ledger: %w", pErr)
		}
		resolvedParty = pName
	} else if !strings.EqualFold(vType, "Contra") && !strings.EqualFold(vType, "Journal") {
		resolvedParty = resolvedEntries[0].LedgerName
	}

	var duplicateMsg string
	vNum := strings.TrimSpace(opts.VoucherNumber)
	ref := strings.TrimSpace(opts.Reference)
	if !opts.AllowDuplicate && (vNum != "" || ref != "") {
		existing, fErr := c.FilterVouchers(ctx, VoucherFilterOptions{
			Company:     opts.Company,
			VoucherType: vType,
			FromDate:    cleanDate,
			ToDate:      cleanDate,
		})
		if fErr == nil {
			for _, ex := range existing {
				if vNum != "" && strings.EqualFold(strings.TrimSpace(ex.VoucherNumber), vNum) {
					duplicateMsg = fmt.Sprintf("duplicate %s voucher detected: voucher_number=%q already exists on %s (party=%q)", vType, ex.VoucherNumber, cleanDate, ex.PartyLedgerName)
					break
				}
				if ref != "" && strings.EqualFold(strings.TrimSpace(ex.Reference), ref) && strings.EqualFold(strings.TrimSpace(ex.PartyLedgerName), resolvedParty) {
					duplicateMsg = fmt.Sprintf("duplicate %s voucher detected: reference=%q for party=%q already exists on %s", vType, ex.Reference, resolvedParty, cleanDate)
					break
				}
			}
		}
	}

	// Guard against accidental retry double-posts when voucher_number & reference are both auto/empty.
	postFingerprint := fmt.Sprintf("%s|%s|%s|%s|%.2f", strings.ToLower(opts.Company), strings.ToLower(vType), cleanDate, strings.ToLower(resolvedParty), totalDebit)
	if !opts.AllowDuplicate && duplicateMsg == "" && vNum == "" && ref == "" {
		now := time.Now()
		c.idempotencyMu.Lock()
		if prevAt, exists := c.recentPosts[postFingerprint]; exists {
			if now.Sub(prevAt) < recentPostTTL {
				duplicateMsg = fmt.Sprintf("potential duplicate %s voucher: an identical voucher (party=%q, date=%s, amount=%.2f) was already posted in this session", vType, resolvedParty, cleanDate, totalDebit)
			} else {
				delete(c.recentPosts, postFingerprint)
			}
		}
		c.idempotencyMu.Unlock()
	}

	if duplicateMsg != "" && !opts.Preview {
		return nil, VoucherActionSpec{}, fmt.Errorf("%s (pass allow_duplicate=true to override)", duplicateMsg)
	}

	spec := VoucherActionSpec{
		Action:           "Create",
		VoucherType:      vType,
		Date:             cleanDate,
		VoucherNumber:    vNum,
		Reference:        ref,
		PartyLedger:      resolvedParty,
		Narration:        opts.Narration,
		Entries:          resolvedEntries,
		InventoryEntries: resolvedInv,
	}

	result := &CreateVoucherResult{
		Status:             "preview",
		Valid:              true,
		Company:            opts.Company,
		VoucherType:        vType,
		Date:               cleanDate,
		VoucherNumber:      vNum,
		Reference:          ref,
		PartyLedger:        resolvedParty,
		Narration:          opts.Narration,
		TotalDebit:         totalDebit,
		TotalCredit:        totalCredit,
		Entries:            resolvedEntries,
		InventoryEntries:   resolvedInv,
		DuplicateWarning:   duplicateMsg,
		AccountingWarnings: accountingWarnings,
		IdempotencyKey:     strings.TrimSpace(opts.IdempotencyKey),
	}
	return result, spec, nil
}

// CreateVoucherWithOptions validates, resolves ledgers/stock items, enforces idempotency/period-lock/rules, and previews or creates a voucher.
func (c *Client) CreateVoucherWithOptions(ctx context.Context, opts CreateVoucherOptions) (*CreateVoucherResult, error) {
	idemKey := strings.TrimSpace(opts.IdempotencyKey)
	scopedKey := scopedIdempotencyKey(opts.Company, idemKey)
	if idemKey != "" && !opts.Preview {
		now := time.Now()
		c.idempotencyMu.Lock()
		if prev, ok := c.idempotencyResults[scopedKey]; ok {
			if now.Sub(prev.createdAt) < idempotencyTTL && prev.result != nil {
				cp := cloneCreateVoucherResult(prev.result)
				cp.IdempotentReplay = true
				c.idempotencyMu.Unlock()
				return cp, nil
			}
			delete(c.idempotencyResults, scopedKey)
		}
		c.idempotencyMu.Unlock()
	}

	result, spec, err := c.prepareVoucherForCreate(ctx, opts)
	if err != nil {
		return nil, err
	}

	if opts.Preview {
		result.Hint = "Dry-run preview succeeded. Re-call tally_create_voucher with preview=false (or dry_run=false) to post this voucher to Tally."
		c.emitAudit(AuditEntry{
			Company:         opts.Company,
			Operation:       "create_voucher",
			DryRun:          true,
			Status:          "preview",
			AffectedLedgers: collectEntryLedgerNames(result.Entries),
			After:           result,
		})
		return result, nil
	}

	xmlPayload, err := BuildCreateVoucherXML(opts.Company, spec.VoucherType, spec.Date, spec.VoucherNumber, spec.Reference, spec.PartyLedger, spec.Narration, spec.Entries, spec.InventoryEntries)
	if err != nil {
		return nil, err
	}

	rawResp, err := c.ExecuteRawXML(ctx, xmlPayload)
	if err != nil {
		return nil, fmt.Errorf("executing Tally voucher import: %w", err)
	}
	if imp := ParseImportResult(rawResp); imp != nil {
		if imp.Errors > 0 || imp.Exceptions > 0 || imp.LineError != "" {
			return nil, fmt.Errorf("Tally reported import error: errors=%d exceptions=%d line_error=%q", imp.Errors, imp.Exceptions, imp.LineError)
		}
	}

	c.InvalidateCache("vouchers:")
	c.InvalidateCache("ledgers:")
	result.Status = "created"
	c.recordPostAndIdempotency(opts.Company, spec.VoucherType, spec.Date, spec.PartyLedger, result.TotalDebit, idemKey, result)

	c.emitAudit(AuditEntry{
		Company:         opts.Company,
		Operation:       "create_voucher",
		DryRun:          false,
		Status:          "applied",
		AffectedLedgers: collectEntryLedgerNames(result.Entries),
		After:           result,
	})
	return result, nil
}

func classifyGSTLedger(ledgerName string) string {
	lower := strings.ToLower(strings.TrimSpace(ledgerName))
	switch {
	case strings.Contains(lower, "cgst"):
		return "cgst"
	case strings.Contains(lower, "sgst") || strings.Contains(lower, "utgst"):
		return "sgst"
	case strings.Contains(lower, "igst"):
		return "igst"
	case strings.Contains(lower, "cess"):
		return "cess"
	default:
		return ""
	}
}

func addGSTComponent(t *GSTComponentTotals, kind string, amt float64) {
	switch kind {
	case "cgst":
		t.CGST += amt
	case "sgst":
		t.SGST += amt
	case "igst":
		t.IGST += amt
	case "cess":
		t.Cess += amt
	}
}

func finalizeGSTTotals(t *GSTComponentTotals) {
	t.CGST = math.Round(t.CGST*100) / 100
	t.SGST = math.Round(t.SGST*100) / 100
	t.IGST = math.Round(t.IGST*100) / 100
	t.Cess = math.Round(t.Cess*100) / 100
	t.Total = math.Round((t.CGST+t.SGST+t.IGST+t.Cess)*100) / 100
}

// GetGSTSummaryForCompany aggregates Output GST, Input Tax Credit, Net Payable, missing GSTIN flags, and optional B2B/B2C breakdown.
func (c *Client) GetGSTSummaryForCompany(ctx context.Context, company, fromDate, toDate string, breakdown bool) (*GSTSummary, error) {
	cleanFrom, cleanTo := ResolveDateRange(fromDate, toDate, time.Now())
	if cleanFrom == "" {
		cleanFrom = CurrentFinancialYearStart(time.Now())
	}
	if cleanTo == "" {
		cleanTo = time.Now().Format("20060102")
	}

	vouchers, err := c.FilterVouchers(ctx, VoucherFilterOptions{
		Company:        company,
		FromDate:       cleanFrom,
		ToDate:         cleanTo,
		IncludeEntries: true,
	})
	if err != nil {
		return nil, fmt.Errorf("fetching vouchers for GST summary: %w", err)
	}

	partyGSTIN := make(map[string]string)
	if ledgers, lErr := c.ListLedgersForCompany(ctx, company, ""); lErr == nil {
		for _, l := range ledgers {
			partyGSTIN[strings.ToLower(strings.TrimSpace(l.Name))] = strings.TrimSpace(l.GSTIN)
		}
	}

	summary := &GSTSummary{
		Company:  company,
		FromDate: cleanFrom,
		ToDate:   cleanTo,
	}
	if breakdown {
		summary.B2BSales = &GSTBucketTotals{}
		summary.B2CSales = &GSTBucketTotals{}
		summary.B2BPurchases = &GSTBucketTotals{}
		summary.B2CPurchases = &GSTBucketTotals{}
	}
	missingPartiesSet := make(map[string]bool)

	for _, v := range vouchers {
		vt := strings.ToLower(strings.TrimSpace(v.VoucherTypeName))
		isSales := strings.Contains(vt, "sales")
		isCreditNote := strings.Contains(vt, "credit note")
		isPurchase := strings.Contains(vt, "purchase")
		isDebitNote := strings.Contains(vt, "debit note")
		isSalesSide := isSales || isCreditNote
		isPurchaseSide := isPurchase || isDebitNote
		if !isSalesSide && !isPurchaseSide {
			continue
		}

		// Credit Notes reduce Output GST & Sales; Debit Notes reduce Input Tax Credit & Purchases.
		sign := 1.0
		if isCreditNote || isDebitNote {
			sign = -1.0
		}

		amt := math.Abs(v.Amount)
		if isSalesSide {
			summary.SalesVouchers++
			summary.TotalSalesValue += sign * amt
		} else {
			summary.PurchaseVouchers++
			summary.TotalPurchaseValue += sign * amt
		}

		party := strings.TrimSpace(v.PartyLedgerName)
		hasGSTIN := false
		if party != "" && !strings.EqualFold(party, "Cash") {
			if gstin, known := partyGSTIN[strings.ToLower(party)]; known {
				if gstin == "" {
					summary.MissingGSTINVouchers++
					missingPartiesSet[party] = true
				} else {
					hasGSTIN = true
				}
			}
		}

		var voucherTax float64
		for _, leg := range v.LedgerEntries {
			kind := classifyGSTLedger(leg.LedgerName)
			if kind == "" {
				continue
			}
			taxAmt := math.Abs(leg.Amount)
			voucherTax += taxAmt
			if isSalesSide {
				addGSTComponent(&summary.OutputTax, kind, sign*taxAmt)
			} else {
				addGSTComponent(&summary.InputTaxCredit, kind, sign*taxAmt)
			}
		}

		if breakdown {
			taxable := math.Max(0, amt-voucherTax)
			var bucket *GSTBucketTotals
			if isSalesSide {
				if hasGSTIN {
					bucket = summary.B2BSales
				} else {
					bucket = summary.B2CSales
				}
			} else {
				if hasGSTIN {
					bucket = summary.B2BPurchases
				} else {
					bucket = summary.B2CPurchases
				}
			}
			bucket.Vouchers++
			bucket.TaxableValue += sign * taxable
			bucket.TaxAmount += sign * voucherTax
			bucket.TotalValue += sign * amt
		}
	}

	if breakdown {
		for _, b := range []*GSTBucketTotals{summary.B2BSales, summary.B2CSales, summary.B2BPurchases, summary.B2CPurchases} {
			b.TaxableValue = math.Round(b.TaxableValue*100) / 100
			b.TaxAmount = math.Round(b.TaxAmount*100) / 100
			b.TotalValue = math.Round(b.TotalValue*100) / 100
		}
	}

	summary.TotalSalesValue = math.Round(summary.TotalSalesValue*100) / 100
	summary.TotalPurchaseValue = math.Round(summary.TotalPurchaseValue*100) / 100
	finalizeGSTTotals(&summary.OutputTax)
	finalizeGSTTotals(&summary.InputTaxCredit)

	summary.NetGSTPayable = GSTComponentTotals{
		CGST: math.Round((summary.OutputTax.CGST-summary.InputTaxCredit.CGST)*100) / 100,
		SGST: math.Round((summary.OutputTax.SGST-summary.InputTaxCredit.SGST)*100) / 100,
		IGST: math.Round((summary.OutputTax.IGST-summary.InputTaxCredit.IGST)*100) / 100,
		Cess: math.Round((summary.OutputTax.Cess-summary.InputTaxCredit.Cess)*100) / 100,
	}
	summary.NetGSTPayable.Total = math.Round((summary.OutputTax.Total-summary.InputTaxCredit.Total)*100) / 100

	for p := range missingPartiesSet {
		summary.MissingGSTINParties = append(summary.MissingGSTINParties, p)
	}
	sort.Strings(summary.MissingGSTINParties)
	if len(summary.MissingGSTINParties) > 25 {
		summary.MissingGSTINParties = summary.MissingGSTINParties[:25]
	}

	return summary, nil
}

// GetBankReconForCompany inspects bank vouchers and BANKALLOCATIONS.LIST to report reconciled vs unreconciled entries.
func (c *Client) GetBankReconForCompany(ctx context.Context, company, bankLedger, fromDate, toDate string, unreconciledOnly bool, limit int) (*BankReconResult, error) {
	ledgers, err := c.ListLedgersForCompany(ctx, company, "")
	if err != nil {
		return nil, fmt.Errorf("listing ledgers for bank recon: %w", err)
	}

	var bankLedgers []LedgerItem
	var availableBanks []string
	for _, l := range ledgers {
		p := strings.ToLower(strings.TrimSpace(l.Parent))
		if strings.Contains(p, "bank") {
			bankLedgers = append(bankLedgers, l)
			availableBanks = append(availableBanks, l.Name)
		}
	}

	targetBank := strings.TrimSpace(bankLedger)
	var bookBal float64
	if targetBank == "" {
		if len(bankLedgers) == 0 {
			return nil, fmt.Errorf("no bank ledgers found in company")
		}
		targetBank = bankLedgers[0].Name
		bookBal = bankLedgers[0].ClosingBalance
	} else {
		resolved, _, rErr := c.ResolveLedgerName(ctx, company, targetBank)
		if rErr != nil {
			return nil, rErr
		}
		targetBank = resolved
		for _, l := range ledgers {
			if strings.EqualFold(l.Name, targetBank) {
				bookBal = l.ClosingBalance
				break
			}
		}
	}

	cleanFrom, cleanTo := ResolveDateRange(fromDate, toDate, time.Now())
	if cleanFrom == "" {
		cleanFrom = CurrentFinancialYearStart(time.Now())
	}
	if cleanTo == "" {
		cleanTo = CurrentFinancialYearEnd(time.Now())
	}

	vouchers, err := c.GetLedgerStatementVouchersForCompany(ctx, company, targetBank, cleanFrom, cleanTo)
	if err != nil {
		return nil, fmt.Errorf("fetching bank vouchers for %q: %w", targetBank, err)
	}

	if limit <= 0 {
		limit = 50
	}
	if limit > 250 {
		limit = 250
	}

	balType := "Cr"
	if bookBal < 0 {
		balType = "Dr"
	}

	res := &BankReconResult{
		Company:            company,
		BankLedger:         targetBank,
		AvailableBanks:     availableBanks,
		FromDate:           cleanFrom,
		ToDate:             cleanTo,
		BookClosingBalance: math.Round(math.Abs(bookBal)*100) / 100,
		BookBalanceType:    balType,
		Entries:            make([]BankReconEntry, 0),
	}

	for _, v := range vouchers {
		var bankAmt float64
		var matched bool
		var contra []string
		var alloc BankAllocation
		var hasAlloc bool

		for _, leg := range v.LedgerEntries {
			if strings.EqualFold(strings.TrimSpace(leg.LedgerName), targetBank) {
				bankAmt += leg.Amount
				matched = true
				if len(leg.BankAllocations) > 0 && !hasAlloc {
					alloc = leg.BankAllocations[0]
					hasAlloc = true
				}
			} else if strings.TrimSpace(leg.LedgerName) != "" {
				contra = append(contra, leg.LedgerName)
			}
		}
		if !matched {
			continue
		}

		res.TotalEntries++
		reconciled := strings.TrimSpace(alloc.BankersDate) != ""
		var dr, cr float64
		if bankAmt < 0 {
			dr = math.Round(math.Abs(bankAmt)*100) / 100
		} else if bankAmt > 0 {
			cr = math.Round(bankAmt*100) / 100
		}

		if reconciled {
			res.ReconciledCount++
		} else {
			res.UnreconciledCount++
			res.UnreconciledDebit += dr
			res.UnreconciledCredit += cr
		}

		if unreconciledOnly && reconciled {
			continue
		}
		if len(res.Entries) < limit {
			res.Entries = append(res.Entries, BankReconEntry{
				Date:             v.Date,
				VoucherType:      v.VoucherTypeName,
				VoucherNumber:    v.VoucherNumber,
				Particulars:      strings.Join(contra, ", "),
				TransactionType:  alloc.TransactionType,
				InstrumentNumber: alloc.InstrumentNumber,
				InstrumentDate:   alloc.InstrumentDate,
				BankersDate:      alloc.BankersDate,
				Reconciled:       reconciled,
				Debit:            dr,
				Credit:           cr,
			})
		}
	}

	res.UnreconciledDebit = math.Round(res.UnreconciledDebit*100) / 100
	res.UnreconciledCredit = math.Round(res.UnreconciledCredit*100) / 100
	return res, nil
}

// GetSalesAnalyticsForCompany ranks top parties and top stock items for Sales or Purchase vouchers.
func (c *Client) GetSalesAnalyticsForCompany(ctx context.Context, company, voucherType, fromDate, toDate string, topN int) (*SalesAnalyticsResult, error) {
	vType := NormalizeVoucherTypeAlias(voucherType)
	if vType == "" {
		vType = "Sales"
	}
	cleanFrom, cleanTo := ResolveDateRange(fromDate, toDate, time.Now())
	if cleanFrom == "" {
		cleanFrom = CurrentFinancialYearStart(time.Now())
	}
	if cleanTo == "" {
		cleanTo = CurrentFinancialYearEnd(time.Now())
	}
	if topN <= 0 {
		topN = 10
	}
	if topN > 50 {
		topN = 50
	}

	vouchers, err := c.FilterVouchers(ctx, VoucherFilterOptions{
		Company:        company,
		VoucherType:    vType,
		FromDate:       cleanFrom,
		ToDate:         cleanTo,
		IncludeEntries: true,
	})
	if err != nil {
		return nil, fmt.Errorf("fetching %s vouchers for analytics: %w", vType, err)
	}

	partyAgg := make(map[string]*AnalyticsPartyRank)
	itemAgg := make(map[string]*AnalyticsItemRank)
	var totalAmt float64

	for _, v := range vouchers {
		amt := math.Abs(v.Amount)
		totalAmt += amt

		party := strings.TrimSpace(v.PartyLedgerName)
		if party == "" {
			party = "(Unspecified)"
		}
		p, ok := partyAgg[party]
		if !ok {
			p = &AnalyticsPartyRank{Party: party}
			partyAgg[party] = p
		}
		p.Count++
		p.TotalAmount += amt

		for _, inv := range v.InventoryEntries {
			itemName := strings.TrimSpace(inv.StockItemName)
			if itemName == "" {
				continue
			}
			it, ok := itemAgg[itemName]
			if !ok {
				it = &AnalyticsItemRank{Item: itemName, SampleQty: strings.TrimSpace(inv.BilledQty)}
				itemAgg[itemName] = it
			}
			it.Count++
			it.TotalAmount += math.Abs(inv.Amount)
		}
	}

	parties := make([]AnalyticsPartyRank, 0, len(partyAgg))
	for _, p := range partyAgg {
		p.TotalAmount = math.Round(p.TotalAmount*100) / 100
		parties = append(parties, *p)
	}
	sort.Slice(parties, func(i, j int) bool {
		return parties[i].TotalAmount > parties[j].TotalAmount
	})
	if len(parties) > topN {
		parties = parties[:topN]
	}

	items := make([]AnalyticsItemRank, 0, len(itemAgg))
	for _, it := range itemAgg {
		it.TotalAmount = math.Round(it.TotalAmount*100) / 100
		items = append(items, *it)
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].TotalAmount > items[j].TotalAmount
	})
	if len(items) > topN {
		items = items[:topN]
	}

	return &SalesAnalyticsResult{
		Company:       company,
		VoucherType:   vType,
		FromDate:      cleanFrom,
		ToDate:        cleanTo,
		TotalVouchers: len(vouchers),
		TotalAmount:   math.Round(totalAmt*100) / 100,
		TopParties:    parties,
		TopItems:      items,
	}, nil
}

// AlterVoucherForCompany looks up an existing voucher, validates updates, and previews or applies an Alter action.
func (c *Client) AlterVoucherForCompany(
	ctx context.Context,
	company, masterID, voucherNumber, voucherType, date, newDate, reference, partyLedger, narration string,
	rawEntries []VoucherEntryInput,
	preview bool,
) (*AlterVoucherResult, error) {
	existing, err := c.GetVoucherForCompany(ctx, company, masterID, voucherNumber, voucherType, date)
	if err != nil {
		return nil, fmt.Errorf("locating voucher to alter: %w", err)
	}

	before := voucherDetailToSnapshot(existing)

	if err := c.checkPeriodLock(company, existing.Date, "alter_voucher", preview); err != nil {
		return nil, err
	}

	targetDate := CleanDate(newDate)
	if targetDate == "" {
		targetDate = CleanDate(existing.Date)
	}
	if err := c.checkPeriodLock(company, targetDate, "alter_voucher", preview); err != nil {
		return nil, err
	}
	targetRef := strings.TrimSpace(reference)
	if targetRef == "" {
		targetRef = existing.Reference
	}
	targetNarr := strings.TrimSpace(narration)
	if targetNarr == "" {
		targetNarr = existing.Narration
	}

	var entriesInput []VoucherEntryInput
	if len(rawEntries) > 0 {
		entriesInput = rawEntries
	} else {
		entriesInput = ledgerRecordsToInputs(existing.LedgerEntries)
	}

	resolvedEntries, totalDebit, totalCredit, accountingWarnings, err := c.resolveAndValidateAlterEntries(ctx, company, existing.VoucherTypeName, entriesInput)
	if err != nil {
		return nil, err
	}

	targetParty, err := c.resolveAlterPartyLedger(ctx, company, partyLedger, existing.PartyLedgerName, existing.VoucherTypeName, resolvedEntries)
	if err != nil {
		return nil, err
	}

	invEntries := preserveInventoryEntries(existing.InventoryEntries)

	xmlPayload, err := BuildAlterVoucherXML(company, "Alter", existing.MasterID, existing.VoucherTypeName, targetDate, existing.VoucherNumber, targetRef, targetParty, targetNarr, false, resolvedEntries, invEntries)
	if err != nil {
		return nil, err
	}

	res := &AlterVoucherResult{
		Status:             "preview",
		Action:             "Alter",
		Valid:              true,
		Company:            company,
		MasterID:           existing.MasterID,
		VoucherType:        existing.VoucherTypeName,
		VoucherNumber:      existing.VoucherNumber,
		Date:               targetDate,
		PartyLedger:        targetParty,
		Narration:          targetNarr,
		TotalDebit:         totalDebit,
		TotalCredit:        totalCredit,
		Entries:            resolvedEntries,
		InventoryEntries:   invEntries,
		AccountingWarnings: accountingWarnings,
	}
	if preview {
		res.Hint = "Dry-run preview succeeded. Re-call tally_alter_voucher with preview=false to apply changes in Tally."
		c.emitAudit(AuditEntry{
			Company:           company,
			Operation:         "alter_voucher",
			DryRun:            true,
			Status:            "preview",
			AffectedMasterIDs: []string{existing.MasterID},
			AffectedLedgers:   collectEntryLedgerNames(resolvedEntries),
			Before:            before,
			After:             res,
		})
		return res, nil
	}

	rawResp, err := c.ExecuteRawXML(ctx, xmlPayload)
	if err != nil {
		return nil, fmt.Errorf("executing Tally voucher alter: %w", err)
	}
	if imp := ParseImportResult(rawResp); imp != nil {
		if imp.Errors > 0 || imp.Exceptions > 0 || imp.LineError != "" {
			return nil, fmt.Errorf("Tally reported alter error: errors=%d exceptions=%d line_error=%q", imp.Errors, imp.Exceptions, imp.LineError)
		}
	}

	c.InvalidateCache("vouchers:")
	c.InvalidateCache("ledgers:")
	res.Status = "altered"
	c.emitAudit(AuditEntry{
		Company:           company,
		Operation:         "alter_voucher",
		DryRun:            false,
		Status:            "applied",
		AffectedMasterIDs: []string{existing.MasterID},
		AffectedLedgers:   collectEntryLedgerNames(resolvedEntries),
		Before:            before,
		After:             res,
	})
	return res, nil
}

// CancelVoucherForCompany looks up an existing voucher and previews or executes a Cancel action in Tally.
func (c *Client) CancelVoucherForCompany(ctx context.Context, company, masterID, voucherNumber, voucherType, date, narration string, preview bool) (*AlterVoucherResult, error) {
	existing, err := c.GetVoucherForCompany(ctx, company, masterID, voucherNumber, voucherType, date)
	if err != nil {
		return nil, fmt.Errorf("locating voucher to cancel: %w", err)
	}
	cleanDate := CleanDate(existing.Date)
	if err := c.checkPeriodLock(company, cleanDate, "cancel_voucher", preview); err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(narration)
	if reason == "" {
		reason = existing.Narration
	}

	xmlPayload, err := BuildAlterVoucherXML(company, "Cancel", existing.MasterID, existing.VoucherTypeName, cleanDate, existing.VoucherNumber, existing.Reference, existing.PartyLedgerName, reason, true, nil, nil)
	if err != nil {
		return nil, err
	}

	res := &AlterVoucherResult{
		Status:        "preview",
		Action:        "Cancel",
		Valid:         true,
		Company:       company,
		MasterID:      existing.MasterID,
		VoucherType:   existing.VoucherTypeName,
		VoucherNumber: existing.VoucherNumber,
		Date:          cleanDate,
		PartyLedger:   existing.PartyLedgerName,
		Narration:     reason,
	}
	if preview {
		res.Hint = "Dry-run preview succeeded. Re-call tally_cancel_voucher with preview=false to cancel this voucher in Tally."
		c.emitAudit(AuditEntry{
			Company:           company,
			Operation:         "cancel_voucher",
			DryRun:            true,
			Status:            "preview",
			AffectedMasterIDs: []string{existing.MasterID},
			After:             res,
		})
		return res, nil
	}

	rawResp, err := c.ExecuteRawXML(ctx, xmlPayload)
	if err != nil {
		return nil, fmt.Errorf("executing Tally voucher cancel: %w", err)
	}
	if imp := ParseImportResult(rawResp); imp != nil {
		if imp.Errors > 0 || imp.Exceptions > 0 || imp.LineError != "" {
			return nil, fmt.Errorf("Tally reported cancel error: errors=%d exceptions=%d line_error=%q", imp.Errors, imp.Exceptions, imp.LineError)
		}
	}

	c.InvalidateCache("vouchers:")
	c.InvalidateCache("ledgers:")
	res.Status = "cancelled"
	c.emitAudit(AuditEntry{
		Company:           company,
		Operation:         "cancel_voucher",
		DryRun:            false,
		Status:            "applied",
		AffectedMasterIDs: []string{existing.MasterID},
		After:             res,
	})
	return res, nil
}

// CreateStockItemForCompany validates, checks duplicates, and previews or creates a stock item master in Tally.
func (c *Client) CreateStockItemForCompany(ctx context.Context, company, name, parent, unit, hsnCode string, gstRate float64, openingQty, openingRate string, openingValue float64, preview bool) (*CreateStockItemResult, error) {
	cleanName := strings.TrimSpace(name)
	if cleanName == "" {
		return nil, fmt.Errorf("stock item 'name' cannot be empty")
	}
	cleanUnit := strings.TrimSpace(unit)
	if cleanUnit == "" {
		return nil, fmt.Errorf("stock item 'unit' cannot be empty (e.g. 'Nos', 'Kg', 'Pcs')")
	}
	cleanParent := strings.TrimSpace(parent)
	if cleanParent == "" {
		cleanParent = "Primary"
	}

	existing, lErr := c.ListStockItemsForCompany(ctx, company, "")
	if lErr != nil {
		return nil, fmt.Errorf("checking existing stock items: %w", lErr)
	}
	for _, item := range existing {
		if strings.EqualFold(strings.TrimSpace(item.Name), cleanName) {
			return nil, fmt.Errorf("stock item %q already exists in Tally", item.Name)
		}
	}

	xmlPayload, err := BuildCreateStockItemXML(company, cleanName, cleanParent, cleanUnit, hsnCode, gstRate, openingQty, openingRate, openingValue)
	if err != nil {
		return nil, err
	}

	res := &CreateStockItemResult{
		Status:       "preview",
		Valid:        true,
		Company:      company,
		Name:         cleanName,
		Parent:       cleanParent,
		Unit:         cleanUnit,
		HSNCode:      strings.TrimSpace(hsnCode),
		GSTRate:      gstRate,
		OpeningQty:   strings.TrimSpace(openingQty),
		OpeningRate:  strings.TrimSpace(openingRate),
		OpeningValue: openingValue,
	}
	if preview {
		res.Hint = "Dry-run preview succeeded. Re-call tally_create_stock_item with preview=false to create this stock item in Tally."
		return res, nil
	}

	rawResp, err := c.ExecuteRawXML(ctx, xmlPayload)
	if err != nil {
		return nil, fmt.Errorf("executing Tally stock item import: %w", err)
	}
	if imp := ParseImportResult(rawResp); imp != nil {
		if imp.Errors > 0 || imp.Exceptions > 0 || imp.LineError != "" {
			return nil, fmt.Errorf("Tally reported stock item import error: errors=%d exceptions=%d line_error=%q", imp.Errors, imp.Exceptions, imp.LineError)
		}
	}

	c.InvalidateCache("stock:")
	res.Status = "created"
	return res, nil
}

// CreateVouchersBatchForCompany validates and previews or imports multiple vouchers in chunked Tally XML envelopes.
func (c *Client) CreateVouchersBatchForCompany(ctx context.Context, company string, items []CreateVoucherOptions, preview, allowDuplicate bool) (*BatchVouchersResult, error) {
	if len(items) == 0 {
		return nil, fmt.Errorf("vouchers array cannot be empty")
	}
	if len(items) > 250 {
		return nil, fmt.Errorf("batch size %d exceeds maximum 250 vouchers per call", len(items))
	}

	res := &BatchVouchersResult{
		Status:  "preview",
		DryRun:  preview,
		Company: company,
		Total:   len(items),
		Items:   make([]BatchVoucherItemResult, 0, len(items)),
	}

	type validEntry struct {
		idx      int
		spec     VoucherActionSpec
		prepared *CreateVoucherResult
		idemKey  string
		ledgers  []string
	}
	var validSpecs []validEntry
	seenIdemKeys := make(map[string]bool)
	seenNumbers := make(map[string]bool)
	seenRefs := make(map[string]bool)
	seenFingerprints := make(map[string]bool)

	for i, item := range items {
		item.Company = company
		item.Preview = preview
		item.AllowDuplicate = allowDuplicate || item.AllowDuplicate
		idemKey := strings.TrimSpace(item.IdempotencyKey)

		if idemKey != "" {
			if seenIdemKeys[idemKey] {
				res.ErrorCount++
				res.Items = append(res.Items, BatchVoucherItemResult{
					Index:         i,
					VoucherType:   item.VoucherType,
					Date:          CleanDate(item.Date),
					VoucherNumber: item.VoucherNumber,
					PartyLedger:   item.PartyLedger,
					Status:        "error",
					Error:         fmt.Sprintf("duplicate idempotency_key %q within batch", idemKey),
				})
				continue
			}
			seenIdemKeys[idemKey] = true

			if !preview {
				scopedKey := scopedIdempotencyKey(company, idemKey)
				now := time.Now()
				c.idempotencyMu.Lock()
				prev, hasPrev := c.idempotencyResults[scopedKey]
				if hasPrev && now.Sub(prev.createdAt) >= idempotencyTTL {
					delete(c.idempotencyResults, scopedKey)
					hasPrev = false
				}
				c.idempotencyMu.Unlock()
				if hasPrev && prev.result != nil {
					res.ValidCount++
					res.Items = append(res.Items, BatchVoucherItemResult{
						Index:         i,
						VoucherType:   prev.result.VoucherType,
						Date:          prev.result.Date,
						VoucherNumber: prev.result.VoucherNumber,
						PartyLedger:   prev.result.PartyLedger,
						TotalAmount:   prev.result.TotalDebit,
						Status:        "idempotent_replay",
					})
					continue
				}
			}
		}

		prepared, spec, err := c.prepareVoucherForCreate(ctx, item)
		if err != nil {
			res.ErrorCount++
			res.Items = append(res.Items, BatchVoucherItemResult{
				Index:         i,
				VoucherType:   item.VoucherType,
				Date:          CleanDate(item.Date),
				VoucherNumber: item.VoucherNumber,
				PartyLedger:   item.PartyLedger,
				Status:        "error",
				Error:         err.Error(),
			})
			continue
		}

		// Intra-batch duplicate detection (unless allow_duplicate=true).
		var intraDupMsg string
		numKey := fmt.Sprintf("%s|%s|%s", strings.ToLower(spec.VoucherType), spec.Date, strings.ToLower(spec.VoucherNumber))
		refKey := fmt.Sprintf("%s|%s|%s|%s", strings.ToLower(spec.VoucherType), spec.Date, strings.ToLower(spec.PartyLedger), strings.ToLower(spec.Reference))
		fpKey := fmt.Sprintf("%s|%s|%s|%s|%.2f", strings.ToLower(company), strings.ToLower(spec.VoucherType), spec.Date, strings.ToLower(spec.PartyLedger), prepared.TotalDebit)

		if !item.AllowDuplicate {
			if spec.VoucherNumber != "" && seenNumbers[numKey] {
				intraDupMsg = fmt.Sprintf("duplicate %s voucher within batch: voucher_number=%q on %s", spec.VoucherType, spec.VoucherNumber, spec.Date)
			} else if spec.Reference != "" && seenRefs[refKey] {
				intraDupMsg = fmt.Sprintf("duplicate %s voucher within batch: reference=%q for party=%q on %s", spec.VoucherType, spec.Reference, spec.PartyLedger, spec.Date)
			} else if spec.VoucherNumber == "" && spec.Reference == "" && seenFingerprints[fpKey] {
				intraDupMsg = fmt.Sprintf("potential duplicate %s voucher within batch: identical party=%q, date=%s, amount=%.2f", spec.VoucherType, spec.PartyLedger, spec.Date, prepared.TotalDebit)
			}
		}

		if intraDupMsg != "" {
			if !preview {
				res.ErrorCount++
				res.Items = append(res.Items, BatchVoucherItemResult{
					Index:         i,
					VoucherType:   prepared.VoucherType,
					Date:          prepared.Date,
					VoucherNumber: prepared.VoucherNumber,
					PartyLedger:   prepared.PartyLedger,
					TotalAmount:   prepared.TotalDebit,
					Status:        "error",
					Error:         intraDupMsg + " (pass allow_duplicate=true to override)",
				})
				continue
			}
			if prepared.DuplicateWarning == "" {
				prepared.DuplicateWarning = intraDupMsg
			}
		}

		if spec.VoucherNumber != "" {
			seenNumbers[numKey] = true
		}
		if spec.Reference != "" {
			seenRefs[refKey] = true
		}
		if spec.VoucherNumber == "" && spec.Reference == "" {
			seenFingerprints[fpKey] = true
		}

		res.ValidCount++
		res.Items = append(res.Items, BatchVoucherItemResult{
			Index:            i,
			VoucherType:      prepared.VoucherType,
			Date:             prepared.Date,
			VoucherNumber:    prepared.VoucherNumber,
			PartyLedger:      prepared.PartyLedger,
			TotalAmount:      prepared.TotalDebit,
			Status:           "preview",
			DuplicateWarning: prepared.DuplicateWarning,
			Warnings:         prepared.AccountingWarnings,
		})
		validSpecs = append(validSpecs, validEntry{
			idx:      i,
			spec:     spec,
			prepared: prepared,
			idemKey:  idemKey,
			ledgers:  collectEntryLedgerNames(prepared.Entries),
		})
	}

	if preview {
		res.Hint = fmt.Sprintf("Dry-run batch preview: %d valid, %d errors. Re-call tally_create_vouchers_batch with preview=false to import valid vouchers.", res.ValidCount, res.ErrorCount)
		c.emitAudit(AuditEntry{
			Company:   company,
			Operation: "create_vouchers_batch",
			DryRun:    true,
			Status:    "preview",
			After:     map[string]any{"total": res.Total, "valid": res.ValidCount, "errors": res.ErrorCount},
		})
		return res, nil
	}

	if res.ErrorCount > 0 {
		return nil, fmt.Errorf("batch validation failed for %d of %d vouchers (fix errors or run with preview=true to inspect)", res.ErrorCount, res.Total)
	}

	recordCommittedRange := func(committed []validEntry) {
		for _, v := range committed {
			if v.prepared != nil {
				cp := cloneCreateVoucherResult(v.prepared)
				cp.Status = "created"
				c.recordPostAndIdempotency(company, v.spec.VoucherType, v.spec.Date, v.spec.PartyLedger, cp.TotalDebit, v.idemKey, cp)
			}
			if v.idx >= 0 && v.idx < len(res.Items) {
				res.Items[v.idx].Status = "created"
			}
		}
	}

	var allLedgers []string
	seenLedger := make(map[string]bool)
	for _, v := range validSpecs {
		for _, l := range v.ledgers {
			if !seenLedger[l] {
				seenLedger[l] = true
				allLedgers = append(allLedgers, l)
			}
		}
	}

	const batchChunkSize = 50
	for start := 0; start < len(validSpecs); start += batchChunkSize {
		end := min(start+batchChunkSize, len(validSpecs))
		specsChunk := make([]VoucherActionSpec, 0, end-start)
		for _, v := range validSpecs[start:end] {
			specsChunk = append(specsChunk, v.spec)
		}

		failChunk := func(chunkErr error) error {
			if start > 0 {
				recordCommittedRange(validSpecs[:start])
				c.InvalidateCache("vouchers:")
				c.InvalidateCache("ledgers:")
				res.Status = "partial"
				c.emitAudit(AuditEntry{
					Company:         company,
					Operation:       "create_vouchers_batch",
					DryRun:          false,
					Status:          "partial",
					AffectedLedgers: allLedgers,
					After: map[string]any{
						"total":       res.Total,
						"committed":   start,
						"chunks_sent": res.ChunksSent,
					},
					Error: chunkErr.Error(),
				})
				return fmt.Errorf("batch partially committed (%d/%d vouchers in %d chunks succeeded before failure at [%d:%d]): %w", start, len(validSpecs), res.ChunksSent, start, end, chunkErr)
			}
			return chunkErr
		}

		xmlPayload, err := BuildBatchVouchersXML(company, specsChunk)
		if err != nil {
			return nil, failChunk(fmt.Errorf("building batch XML chunk [%d:%d]: %w", start, end, err))
		}
		rawResp, err := c.ExecuteRawXML(ctx, xmlPayload)
		if err != nil {
			return nil, failChunk(fmt.Errorf("executing batch XML chunk [%d:%d]: %w", start, end, err))
		}
		if err := checkTallyImportResponse(rawResp, fmt.Sprintf("batch create [%d:%d]", start, end)); err != nil {
			return nil, failChunk(err)
		}
		res.ChunksSent++
	}

	if len(validSpecs) > 0 {
		recordCommittedRange(validSpecs)
		c.InvalidateCache("vouchers:")
		c.InvalidateCache("ledgers:")
	}
	res.Status = "created"

	c.emitAudit(AuditEntry{
		Company:         company,
		Operation:       "create_vouchers_batch",
		DryRun:          false,
		Status:          "applied",
		AffectedLedgers: allLedgers,
		After:           map[string]any{"total": res.Total, "created": res.ValidCount, "chunks_sent": res.ChunksSent},
	})
	return res, nil
}

// GetMonthEndCheckForCompany runs a single-call accounting close health check:
// non-zero Suspense ledgers, negative Cash/Bank balances, negative Stock, unreconciled Bank entries, and Opening Balance difference.
func (c *Client) GetMonthEndCheckForCompany(ctx context.Context, company, asOnDate string) (*MonthEndCheckResult, error) {
	cleanAsOn := CleanDate(asOnDate)
	if cleanAsOn == "" {
		cleanAsOn = time.Now().Format("20060102")
	}

	ledgers, err := c.ListLedgersWithDates(ctx, company, "", "", cleanAsOn)
	if err != nil {
		return nil, fmt.Errorf("fetching ledgers for month-end check: %w", err)
	}

	groupParentMap := make(map[string]string)
	if groups, gErr := c.ListGroupsForCompany(ctx, company); gErr == nil {
		for _, g := range groups {
			name := strings.ToLower(strings.TrimSpace(g.Name))
			if name != "" {
				groupParentMap[name] = strings.TrimSpace(g.Parent)
			}
		}
	}

	isUnderGroup := func(parent string, match func(lower string) bool) bool {
		curr := strings.TrimSpace(parent)
		for depth := 0; depth < 16 && curr != ""; depth++ {
			lower := strings.ToLower(curr)
			if match(lower) {
				return true
			}
			next, ok := groupParentMap[lower]
			if !ok || strings.EqualFold(next, curr) {
				break
			}
			curr = next
		}
		return false
	}

	res := &MonthEndCheckResult{
		Company:  company,
		AsOnDate: cleanAsOn,
	}

	var openingSum float64
	var bankLedgers []string
	for _, l := range ledgers {
		openingSum += l.OpeningBalance
		nLower := strings.ToLower(strings.TrimSpace(l.Name))

		isSuspense := strings.Contains(nLower, "suspense") || isUnderGroup(l.Parent, func(lower string) bool {
			return strings.Contains(lower, "suspense")
		})
		if isSuspense && math.Abs(l.ClosingBalance) > 0.01 {
			res.SuspenseLedgers++
			res.Issues = append(res.Issues, MonthEndIssue{
				Category: "suspense_balance",
				Severity: "high",
				Name:     l.Name,
				Detail:   fmt.Sprintf("Suspense ledger %q has non-zero balance %.2f", l.Name, round2(l.ClosingBalance)),
				Amount:   round2(l.ClosingBalance),
			})
		}

		isCashOrBankAsset := isUnderGroup(l.Parent, func(lower string) bool {
			return strings.Contains(lower, "cash-in-hand") || lower == "cash" || strings.Contains(lower, "bank accounts")
		})
		if isCashOrBankAsset && l.ClosingBalance > 0.01 {
			res.NegativeCashBankCount++
			res.Issues = append(res.Issues, MonthEndIssue{
				Category: "negative_cash_bank",
				Severity: "high",
				Name:     l.Name,
				Detail:   fmt.Sprintf("%s ledger %q has credit (negative) balance %.2f Cr", l.Parent, l.Name, round2(l.ClosingBalance)),
				Amount:   round2(l.ClosingBalance),
			})
		}

		if isUnderGroup(l.Parent, func(lower string) bool { return strings.Contains(lower, "bank") }) {
			bankLedgers = append(bankLedgers, l.Name)
		}
	}

	res.OpeningBalanceDiff = round2(openingSum)
	if math.Abs(res.OpeningBalanceDiff) > 0.01 {
		res.Issues = append(res.Issues, MonthEndIssue{
			Category: "opening_balance_diff",
			Severity: "high",
			Name:     "Difference in Opening Balances",
			Detail:   fmt.Sprintf("Net sum of ledger opening balances is %.2f (expected 0.00)", res.OpeningBalanceDiff),
			Amount:   res.OpeningBalanceDiff,
		})
	}

	if stockItems, sErr := c.ListStockItemsForCompany(ctx, company, ""); sErr == nil {
		for _, it := range stockItems {
			balTrim := strings.TrimSpace(it.ClosingBalance)
			if strings.HasPrefix(balTrim, "-") || it.ClosingValue < -0.01 {
				res.NegativeStockCount++
				res.Issues = append(res.Issues, MonthEndIssue{
					Category: "negative_stock",
					Severity: "medium",
					Name:     it.Name,
					Detail:   fmt.Sprintf("Stock item %q has negative closing balance (%s, value=%.2f)", it.Name, balTrim, round2(it.ClosingValue)),
					Amount:   round2(it.ClosingValue),
				})
			}
		}
	}

	reconFrom := "this_fy"
	if parsedAsOn, pErr := time.Parse("20060102", cleanAsOn); pErr == nil {
		reconFrom = CurrentFinancialYearStart(parsedAsOn)
	}
	for _, bName := range bankLedgers {
		recon, rErr := c.GetBankReconForCompany(ctx, company, bName, reconFrom, cleanAsOn, true, 10)
		if rErr == nil && recon != nil && recon.UnreconciledCount > 0 {
			res.UnreconciledBankCount += recon.UnreconciledCount
			res.Issues = append(res.Issues, MonthEndIssue{
				Category: "unreconciled_bank",
				Severity: "info",
				Name:     bName,
				Detail:   fmt.Sprintf("Bank %q has %d unreconciled entries (Dr=%.2f, Cr=%.2f)", bName, recon.UnreconciledCount, recon.UnreconciledDebit, recon.UnreconciledCredit),
				Amount:   round2(math.Abs(recon.UnreconciledDebit - recon.UnreconciledCredit)),
			})
		}
	}

	res.IssueCount = len(res.Issues)
	res.Healthy = res.IssueCount == 0
	return res, nil
}
