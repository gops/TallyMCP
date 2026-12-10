package tally

import (
	"context"
	"encoding/xml"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultSyncCacheTTL        = 3 * time.Minute
	defaultSyncCacheMaxEntries = 16
	defaultSyncCacheMaxBytes   = 32 * 1024 * 1024 // 32 MiB bounded snapshot cache
)

// UnitItem represents a Unit of Measure master in Tally.
type UnitItem struct {
	GUID            string `xml:"GUID,omitempty" json:"guid,omitempty"`
	AlterID         int64  `xml:"ALTERID,omitempty" json:"alter_id,omitempty"`
	Name            string `xml:"NAME,attr" json:"name"`
	NameElem        string `xml:"NAME,omitempty" json:"-"`
	OriginalName    string `xml:"ORIGINALNAME,omitempty" json:"original_name,omitempty"`
	FormalName      string `xml:"FORMALNAME,omitempty" json:"formal_name,omitempty"`
	IsSimpleUnitRaw string `xml:"ISSIMPLEUNIT,omitempty" json:"-"`
	IsSimpleUnit    bool   `xml:"-" json:"is_simple_unit"`
	BaseUnits       string `xml:"BASEUNITS,omitempty" json:"base_units,omitempty"`
	AdditionalUnits string `xml:"ADDITIONALUNITS,omitempty" json:"additional_units,omitempty"`
	Conversion      string `xml:"CONVERSION,omitempty" json:"conversion,omitempty"`
}

// GodownItem represents a Godown (Warehouse) master in Tally.
type GodownItem struct {
	GUID     string   `xml:"GUID,omitempty" json:"guid,omitempty"`
	AlterID  int64    `xml:"ALTERID,omitempty" json:"alter_id,omitempty"`
	Name     string   `xml:"NAME,attr" json:"name"`
	NameElem string   `xml:"NAME,omitempty" json:"-"`
	Parent   string   `xml:"PARENT,omitempty" json:"parent,omitempty"`
	Address  []string `xml:"ADDRESS.LIST>ADDRESS" json:"address,omitempty"`
}

// SyncDeltaOptions controls incremental, paginated Tally delta extraction for ERP sync.
type SyncDeltaOptions struct {
	Company      string `json:"company,omitempty"`
	EntityType   string `json:"entity_type"` // companies | groups | units | godowns | ledgers | stock_items | vouchers
	SinceAlterID int64  `json:"since_alter_id,omitempty"`
	FromDate     string `json:"from_date,omitempty"`
	ToDate       string `json:"to_date,omitempty"`
	Limit        int    `json:"limit,omitempty"`
	Offset       int    `json:"offset,omitempty"`
}

// SyncDeltaResponse is a deterministic, lossless page of Tally master/voucher records sorted by AlterID ASC.
type SyncDeltaResponse struct {
	CompanyName  string `json:"company_name,omitempty"`
	CompanyGUID  string `json:"company_guid,omitempty"`
	EntityType   string `json:"entity_type"`
	SinceAlterID int64  `json:"since_alter_id"`
	MaxAlterID   int64  `json:"max_alter_id"`
	TotalMatched int    `json:"total_matched"`
	Returned     int    `json:"returned"`
	Offset       int    `json:"offset"`
	Limit        int    `json:"limit"`
	HasMore      bool   `json:"has_more"`
	NextOffset   *int   `json:"next_offset,omitempty"`
	Items        any    `json:"items"`
}

type syncDeltaSnapshot struct {
	companyName string
	companyGUID string
	entityType  string
	items       any
	totalCount  int
	approxBytes int64
	expiresAt   time.Time
}

// syncSnapshotCache is a thread-safe, short-TTL, memory-bounded cache for paginated sync_delta snapshots.
type syncSnapshotCache struct {
	mu         sync.RWMutex
	entries    map[string]*syncDeltaSnapshot
	companies  []CompanyItem
	compExpiry time.Time
	ttl        time.Duration
	maxEntries int
	maxBytes   int64
	totalBytes int64
}

func newSyncSnapshotCache(ttl time.Duration, maxEntries int, maxBytes int64) *syncSnapshotCache {
	if ttl <= 0 {
		ttl = defaultSyncCacheTTL
	}
	if maxEntries <= 0 {
		maxEntries = defaultSyncCacheMaxEntries
	}
	if maxBytes <= 0 {
		maxBytes = defaultSyncCacheMaxBytes
	}
	return &syncSnapshotCache{
		entries:    make(map[string]*syncDeltaSnapshot),
		ttl:        ttl,
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
	}
}

func (sc *syncSnapshotCache) Get(key string) (*syncDeltaSnapshot, bool) {
	if sc == nil {
		return nil, false
	}
	now := time.Now()
	sc.mu.RLock()
	snap, ok := sc.entries[key]
	sc.mu.RUnlock()
	if !ok || snap == nil || now.After(snap.expiresAt) {
		return nil, false
	}
	return snap, true
}

func (sc *syncSnapshotCache) Set(key string, snap *syncDeltaSnapshot) {
	if sc == nil || snap == nil {
		return
	}
	now := time.Now()
	approx := snap.approxBytes
	if approx <= 0 {
		approx = 256
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()

	// Remove existing entry for key before re-evaluating capacity.
	if prev, exists := sc.entries[key]; exists {
		sc.totalBytes -= prev.approxBytes
		delete(sc.entries, key)
	}

	// Never exceed total memory budget with a single oversized snapshot.
	if sc.maxBytes > 0 && approx > sc.maxBytes {
		return
	}

	// Prune expired entries first.
	for k, e := range sc.entries {
		if now.After(e.expiresAt) {
			sc.totalBytes -= e.approxBytes
			delete(sc.entries, k)
		}
	}

	// Evict earliest-expiring entries until entry count and byte budget allow insertion.
	for (sc.maxEntries > 0 && len(sc.entries) >= sc.maxEntries) ||
		(sc.maxBytes > 0 && sc.totalBytes+approx > sc.maxBytes && len(sc.entries) > 0) {
		var oldestKey string
		var oldestExp time.Time
		for k, e := range sc.entries {
			if oldestKey == "" || e.expiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = e.expiresAt
			}
		}
		if oldestKey == "" {
			break
		}
		sc.totalBytes -= sc.entries[oldestKey].approxBytes
		delete(sc.entries, oldestKey)
	}

	snap.approxBytes = approx
	snap.expiresAt = now.Add(sc.ttl)
	sc.entries[key] = snap
	sc.totalBytes += approx
}

func (sc *syncSnapshotCache) GetCompanies() ([]CompanyItem, bool) {
	if sc == nil {
		return nil, false
	}
	now := time.Now()
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	if len(sc.companies) == 0 || now.After(sc.compExpiry) {
		return nil, false
	}
	return slices.Clone(sc.companies), true
}

func (sc *syncSnapshotCache) SetCompanies(comps []CompanyItem) {
	if sc == nil || len(comps) == 0 {
		return
	}
	sc.mu.Lock()
	sc.companies = slices.Clone(comps)
	sc.compExpiry = time.Now().Add(sc.ttl)
	sc.mu.Unlock()
}

func (sc *syncSnapshotCache) InvalidateAll() {
	if sc == nil {
		return
	}
	sc.mu.Lock()
	sc.entries = make(map[string]*syncDeltaSnapshot)
	sc.totalBytes = 0
	sc.companies = nil
	sc.compExpiry = time.Time{}
	sc.mu.Unlock()
}

func (sc *syncSnapshotCache) PruneExpired() int {
	if sc == nil {
		return 0
	}
	now := time.Now()
	sc.mu.Lock()
	defer sc.mu.Unlock()
	removed := 0
	for k, e := range sc.entries {
		if now.After(e.expiresAt) {
			sc.totalBytes -= e.approxBytes
			delete(sc.entries, k)
			removed++
		}
	}
	if removed > 0 && len(sc.entries) == 0 {
		sc.entries = make(map[string]*syncDeltaSnapshot)
		sc.totalBytes = 0
	}
	if len(sc.companies) > 0 && now.After(sc.compExpiry) {
		sc.companies = nil
		sc.compExpiry = time.Time{}
	}
	return removed
}

func (sc *syncSnapshotCache) StartCleanup(ctx context.Context, interval time.Duration) {
	if sc == nil || ctx == nil {
		return
	}
	if interval <= 0 {
		interval = time.Minute
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				sc.PruneExpired()
			}
		}
	}()
}

const syncCompaniesTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Collection</TYPE>
    <ID>SyncCompanyColl</ID>
  </HEADER>
  <BODY>
    <DESC>
      <STATICVARIABLES>
        <SVEXPORTFORMAT>$$SysName:XML</SVEXPORTFORMAT>
      </STATICVARIABLES>
      <TDL>
        <TDLMESSAGE>
          <COLLECTION NAME="SyncCompanyColl" ISMODIFY="No" ISFIXED="No">
            <TYPE>Company</TYPE>
            <FETCH>Name, FormalName, GUID, StartingFrom, BooksFrom, EndingAt, StateName, CountryName, BaseCurrencyName, IsActiveCompany</FETCH>
          </COLLECTION>
        </TDLMESSAGE>
      </TDL>
    </DESC>
  </BODY>
</ENVELOPE>`

const syncGroupsTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Collection</TYPE>
    <ID>SyncGroupColl</ID>
  </HEADER>
  <BODY>
    <DESC>
      <STATICVARIABLES>
        <SVEXPORTFORMAT>$$SysName:XML</SVEXPORTFORMAT>
        {{if .Company}}<SVCURRENTCOMPANY>{{.Company}}</SVCURRENTCOMPANY>{{end}}
      </STATICVARIABLES>
      <TDL>
        <TDLMESSAGE>
          <COLLECTION NAME="SyncGroupColl" ISMODIFY="No" ISFIXED="No">
            <TYPE>Group</TYPE>
            {{if gt .SinceAlterID 0}}<FILTER>SyncAlterFilter</FILTER>{{end}}
            <FETCH>Name, Parent, GUID, AlterID, OpeningBalance, ClosingBalance</FETCH>
          </COLLECTION>
          {{if gt .SinceAlterID 0}}<SYSTEM TYPE="Formulae" NAME="SyncAlterFilter">$$Number:$AlterID &gt; {{.SinceAlterID}}</SYSTEM>{{end}}
        </TDLMESSAGE>
      </TDL>
    </DESC>
  </BODY>
</ENVELOPE>`

const syncUnitsTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Collection</TYPE>
    <ID>SyncUnitColl</ID>
  </HEADER>
  <BODY>
    <DESC>
      <STATICVARIABLES>
        <SVEXPORTFORMAT>$$SysName:XML</SVEXPORTFORMAT>
        {{if .Company}}<SVCURRENTCOMPANY>{{.Company}}</SVCURRENTCOMPANY>{{end}}
      </STATICVARIABLES>
      <TDL>
        <TDLMESSAGE>
          <COLLECTION NAME="SyncUnitColl" ISMODIFY="No" ISFIXED="No">
            <TYPE>Unit</TYPE>
            {{if gt .SinceAlterID 0}}<FILTER>SyncAlterFilter</FILTER>{{end}}
            <FETCH>Name, OriginalName, FormalName, GUID, AlterID, IsSimpleUnit, BaseUnits, AdditionalUnits, Conversion</FETCH>
          </COLLECTION>
          {{if gt .SinceAlterID 0}}<SYSTEM TYPE="Formulae" NAME="SyncAlterFilter">$$Number:$AlterID &gt; {{.SinceAlterID}}</SYSTEM>{{end}}
        </TDLMESSAGE>
      </TDL>
    </DESC>
  </BODY>
</ENVELOPE>`

const syncGodownsTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Collection</TYPE>
    <ID>SyncGodownColl</ID>
  </HEADER>
  <BODY>
    <DESC>
      <STATICVARIABLES>
        <SVEXPORTFORMAT>$$SysName:XML</SVEXPORTFORMAT>
        {{if .Company}}<SVCURRENTCOMPANY>{{.Company}}</SVCURRENTCOMPANY>{{end}}
      </STATICVARIABLES>
      <TDL>
        <TDLMESSAGE>
          <COLLECTION NAME="SyncGodownColl" ISMODIFY="No" ISFIXED="No">
            <TYPE>Godown</TYPE>
            {{if gt .SinceAlterID 0}}<FILTER>SyncAlterFilter</FILTER>{{end}}
            <FETCH>Name, Parent, GUID, AlterID, Address</FETCH>
          </COLLECTION>
          {{if gt .SinceAlterID 0}}<SYSTEM TYPE="Formulae" NAME="SyncAlterFilter">$$Number:$AlterID &gt; {{.SinceAlterID}}</SYSTEM>{{end}}
        </TDLMESSAGE>
      </TDL>
    </DESC>
  </BODY>
</ENVELOPE>`

const syncLedgersTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Collection</TYPE>
    <ID>SyncLedgerColl</ID>
  </HEADER>
  <BODY>
    <DESC>
      <STATICVARIABLES>
        <SVEXPORTFORMAT>$$SysName:XML</SVEXPORTFORMAT>
        {{if .Company}}<SVCURRENTCOMPANY>{{.Company}}</SVCURRENTCOMPANY>{{end}}
        {{if .FromDate}}<SVFROMDATE>{{.FromDate}}</SVFROMDATE>{{end}}
        {{if .ToDate}}<SVTODATE>{{.ToDate}}</SVTODATE>{{end}}
      </STATICVARIABLES>
      <TDL>
        <TDLMESSAGE>
          <COLLECTION NAME="SyncLedgerColl" ISMODIFY="No" ISFIXED="No">
            <TYPE>Ledger</TYPE>
            {{if gt .SinceAlterID 0}}<FILTER>SyncAlterFilter</FILTER>{{end}}
            <FETCH>Name, Parent, GUID, AlterID, OpeningBalance, ClosingBalance, LedgerPhone, LedgerMobile, Email, LedgerContact, CountryName, LedgerStateName, PriorStateName, Pincode, PartyGSTIN, GSTRegistrationType, IncomeTaxNumber, IsBillWiseOn, BillCreditPeriod, CreditLimit, Address, LedGSTRegDetails.ApplicableFrom, LedGSTRegDetails.GSTRegistrationType, LedGSTRegDetails.GSTIN, LedGSTRegDetails.State, BillAllocations.Name, BillAllocations.BillType, BillAllocations.Amount, BankDetails, AccountNumber, BankAccHolderName, IFSCode, SwiftCode, BankingConfigBank, BankName, BankBranchName, BranchName, BankDetails.AccountNumber, BankDetails.IFSCode, BankDetails.SwiftCode, BankDetails.BankName, BankDetails.BankingConfigBank, BankDetails.BankBranchName, BankDetails.BranchName, BankDetails.Branch, BankDetails.BankAccHolderName, BankDetails.AccountHolderName, BankDetails.SetAsDefault, BankingConfig.AccountNumber, BankingConfig.IFSCode, BankingConfig.SwiftCode, BankingConfig.BankName, BankingConfig.BankingConfigBank, BankingConfig.BankBranchName, BankingConfig.BranchName, BankingConfig.BankAccHolderName, BankingConfig.SetAsDefault, BankAllocations.AccountNumber, BankAllocations.IFSCode, BankAllocations.SwiftCode, BankAllocations.BankName, BankAllocations.BankBranchName, BankAllocations.BranchName, BankAllocations.BankAccHolderName, BankAllocations.PaymentFavouring, PaymentDetails.AccountNumber, PaymentDetails.IFSCode, PaymentDetails.SwiftCode, PaymentDetails.BankName, PaymentDetails.BankBranchName, PaymentDetails.BranchName, PaymentDetails.BankAccHolderName, PaymentDetails.PaymentFavouring, PaymentDetails.SetAsDefault</FETCH>
          </COLLECTION>
          {{if gt .SinceAlterID 0}}<SYSTEM TYPE="Formulae" NAME="SyncAlterFilter">$$Number:$AlterID &gt; {{.SinceAlterID}}</SYSTEM>{{end}}
        </TDLMESSAGE>
      </TDL>
    </DESC>
  </BODY>
</ENVELOPE>`

const syncStockItemsTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Collection</TYPE>
    <ID>SyncStockItemColl</ID>
  </HEADER>
  <BODY>
    <DESC>
      <STATICVARIABLES>
        <SVEXPORTFORMAT>$$SysName:XML</SVEXPORTFORMAT>
        {{if .Company}}<SVCURRENTCOMPANY>{{.Company}}</SVCURRENTCOMPANY>{{end}}
      </STATICVARIABLES>
      <TDL>
        <TDLMESSAGE>
          <COLLECTION NAME="SyncStockItemColl" ISMODIFY="No" ISFIXED="No">
            <TYPE>StockItem</TYPE>
            {{if gt .SinceAlterID 0}}<FILTER>SyncAlterFilter</FILTER>{{end}}
            <FETCH>Name, Parent, GUID, AlterID, PartNo, MailingName, BaseUnits, HSNCode, GSTDetails.*, OpeningBalance, OpeningValue, OpeningRate, ClosingBalance, ClosingValue, ClosingRate, StandardCost, StandardPrice</FETCH>
          </COLLECTION>
          {{if gt .SinceAlterID 0}}<SYSTEM TYPE="Formulae" NAME="SyncAlterFilter">$$Number:$AlterID &gt; {{.SinceAlterID}}</SYSTEM>{{end}}
        </TDLMESSAGE>
      </TDL>
    </DESC>
  </BODY>
</ENVELOPE>`

// Lean voucher projection: explicitly fetches only fields parsed by VoucherItem / LedgerEntryRecord /
// VoucherInventoryEntry instead of wildcard AllLedgerEntries.* / AllInventoryEntries.* so TallyPrime
// skips serializing dozens of unused sub-collections (audit trails, UDFs, GST overrides, order lists).
const syncVouchersTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Collection</TYPE>
    <ID>SyncVoucherColl</ID>
  </HEADER>
  <BODY>
    <DESC>
      <STATICVARIABLES>
        <SVEXPORTFORMAT>$$SysName:XML</SVEXPORTFORMAT>
        {{if .Company}}<SVCURRENTCOMPANY>{{.Company}}</SVCURRENTCOMPANY>{{end}}
        {{if .FromDate}}<SVFROMDATE TYPE="Date">{{.FromDate}}</SVFROMDATE>{{end}}
        {{if .ToDate}}<SVTODATE TYPE="Date">{{.ToDate}}</SVTODATE>{{end}}
      </STATICVARIABLES>
      <TDL>
        <TDLMESSAGE>
          <COLLECTION NAME="SyncVoucherColl" ISMODIFY="No" ISFIXED="No">
            <TYPE>Voucher</TYPE>
            {{if .VoucherFilterFormula}}<FILTER>SyncVoucherFilter</FILTER>{{end}}
            <FETCH>GUID, AlterID, MasterId, Date, EffectiveDate, VoucherTypeName, VoucherNumber, Reference, PartyLedgerName, Amount, Narration, IsCancelled, IsDeleted, AllLedgerEntries.LedgerName, AllLedgerEntries.Amount, AllLedgerEntries.IsDeemedPositive, AllLedgerEntries.BankAllocations.PaymentFavouring, AllLedgerEntries.BankAllocations.TransactionType, AllLedgerEntries.BankAllocations.InstrumentNumber, AllLedgerEntries.BankAllocations.InstrumentDate, AllLedgerEntries.BankAllocations.BankersDate, AllLedgerEntries.BankAllocations.Amount, AllInventoryEntries.StockItemName, AllInventoryEntries.Rate, AllInventoryEntries.BilledQty, AllInventoryEntries.ActualQty, AllInventoryEntries.Amount, AllInventoryEntries.Discount, AllInventoryEntries.BatchAllocations.GodownName, AllInventoryEntries.BatchAllocations.BatchName, AllInventoryEntries.BatchAllocations.Amount, AllInventoryEntries.BatchAllocations.ActualQty, AllInventoryEntries.BatchAllocations.BilledQty, AllInventoryEntries.AccountingAllocations.LedgerName, AllInventoryEntries.AccountingAllocations.Amount, AllInventoryEntries.AccountingAllocations.IsDeemedPositive</FETCH>
          </COLLECTION>
          {{if .VoucherFilterFormula}}<SYSTEM TYPE="Formulae" NAME="SyncVoucherFilter">{{.VoucherFilterFormula}}</SYSTEM>{{end}}
        </TDLMESSAGE>
      </TDL>
    </DESC>
  </BODY>
</ENVELOPE>`

func buildSyncVoucherFilterFormula(sinceAlterID int64, fromDate, toDate string) string {
	cleanFrom := SanitizeTDLString(CleanDate(fromDate))
	cleanTo := SanitizeTDLString(CleanDate(toDate))

	var clauses []string
	if sinceAlterID > 0 {
		clauses = append(clauses, fmt.Sprintf("$$Number:$AlterID > %d", sinceAlterID))
	}
	if cleanFrom != "" {
		clauses = append(clauses, fmt.Sprintf(`$Date >= $$Date:"%s"`, cleanFrom))
	}
	if cleanTo != "" {
		clauses = append(clauses, fmt.Sprintf(`$Date <= $$Date:"%s"`, cleanTo))
	}
	if len(clauses) == 0 {
		return ""
	}
	return XMLEscapeText(strings.Join(clauses, " AND "))
}

// BuildSyncDeltaXML constructs a safe, read-only TDL XML query for incremental ERP sync.
func BuildSyncDeltaXML(opts SyncDeltaOptions) (string, error) {
	ent := strings.ToLower(strings.TrimSpace(opts.EntityType))
	cleanFrom := CleanDate(opts.FromDate)
	cleanTo := CleanDate(opts.ToDate)
	data := map[string]any{
		"Company":              XMLEscapeText(strings.TrimSpace(opts.Company)),
		"SinceAlterID":         opts.SinceAlterID,
		"FromDate":             cleanFrom,
		"ToDate":               cleanTo,
		"VoucherFilterFormula": buildSyncVoucherFilterFormula(opts.SinceAlterID, cleanFrom, cleanTo),
	}
	switch ent {
	case "companies":
		return syncCompaniesTemplate, nil
	case "groups":
		return executeTemplate("syncGroups", syncGroupsTemplate, data)
	case "units":
		return executeTemplate("syncUnits", syncUnitsTemplate, data)
	case "godowns":
		return executeTemplate("syncGodowns", syncGodownsTemplate, data)
	case "ledgers":
		return executeTemplate("syncLedgers", syncLedgersTemplate, data)
	case "stock_items":
		return executeTemplate("syncStockItems", syncStockItemsTemplate, data)
	case "vouchers":
		return executeTemplate("syncVouchers", syncVouchersTemplate, data)
	default:
		return "", fmt.Errorf("unsupported sync entity_type %q (allowed: companies, groups, units, godowns, ledgers, stock_items, vouchers)", opts.EntityType)
	}
}

type stockGSTDetailXML struct {
	HSNCode string `xml:"HSNCODE"`
}

type rawStockItemSyncXML struct {
	StockItemModel
	NameElem      string              `xml:"NAME"`
	GSTDetails    []stockGSTDetailXML `xml:"GSTDETAILS.LIST"`
	GSTDetailsAlt []stockGSTDetailXML `xml:"GSTDETAILS"`
}

func formatSyncDeltaParams(opts SyncDeltaOptions, cleanFrom, cleanTo string, offset, limit int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "entity_type=%s", opts.EntityType)
	if opts.Company != "" {
		fmt.Fprintf(&b, " company=%q", opts.Company)
	}
	fmt.Fprintf(&b, " since_alter_id=%d", opts.SinceAlterID)
	if cleanFrom != "" || cleanTo != "" {
		fmt.Fprintf(&b, " range=%s..%s", cleanFrom, cleanTo)
	}
	fmt.Fprintf(&b, " offset=%d limit=%d", offset, limit)
	return b.String()
}

func syncSnapshotCacheKey(company, entityType string, sinceAlterID int64, cleanFrom, cleanTo string) string {
	return fmt.Sprintf("sync_delta:%s:%s:%d:%s:%s",
		strings.ToLower(strings.TrimSpace(company)),
		entityType,
		sinceAlterID,
		cleanFrom,
		cleanTo,
	)
}

// FetchSyncDelta pulls incremental, AlterID-sorted, paginated Tally records for 1ERP sync.
// Snapshots are cached briefly across offset > 0 pagination calls; offset == 0 forces a fresh fetch.
func (c *Client) FetchSyncDelta(ctx context.Context, opts SyncDeltaOptions) (*SyncDeltaResponse, error) {
	ent := strings.ToLower(strings.TrimSpace(opts.EntityType))
	company := strings.TrimSpace(opts.Company)
	if company == "" {
		company = c.defaultCompany
	}
	opts.EntityType = ent
	opts.Company = company

	limit := opts.Limit
	if limit <= 0 {
		limit = 250
	}
	if limit > 1000 {
		limit = 1000
	}
	offset := opts.Offset
	if offset < 0 {
		offset = 0
	}

	cleanFrom := CleanDate(opts.FromDate)
	cleanTo := CleanDate(opts.ToDate)
	opName := fmt.Sprintf("tally_sync_delta(%s)", ent)
	paramsStr := formatSyncDeltaParams(opts, cleanFrom, cleanTo, offset, limit)
	cacheKey := syncSnapshotCacheKey(company, ent, opts.SinceAlterID, cleanFrom, cleanTo)

	// Serve subsequent pages (offset > 0) directly from the bounded snapshot cache when available.
	// offset == 0 always forces a fresh query against Tally and refreshes the cached snapshot.
	if offset > 0 && c.syncCache != nil {
		if snap, ok := c.syncCache.Get(cacheKey); ok {
			resp := buildSyncDeltaPage(snap, opts, offset, limit)
			c.logSyncDeltaMetrics(opts, cleanFrom, cleanTo, offset, limit, execMetrics{}, snap.totalCount, resp.Returned, true, nil)
			return resp, nil
		}
	}

	if ent == "vouchers" && opts.SinceAlterID == 0 && cleanFrom == "" && cleanTo == "" {
		c.logPrintf("[WARN] tally_sync_delta unbounded voucher export requested (company=%q since_alter_id=0 from_date= to_date=); pass from_date/to_date or since_alter_id to avoid hanging TallyPrime", company)
	}

	xmlQuery, err := BuildSyncDeltaXML(opts)
	if err != nil {
		c.logSyncDeltaMetrics(opts, cleanFrom, cleanTo, offset, limit, execMetrics{}, 0, 0, false, err)
		return nil, err
	}

	syncTimeout := c.syncTimeout
	if syncTimeout <= 0 {
		syncTimeout = 120 * time.Second
	}

	raw, metrics, err := c.executeRawXMLWithMeta(ctx, xmlQuery, execOptions{
		Operation: opName,
		Params:    paramsStr,
		Timeout:   syncTimeout,
	})
	if err != nil {
		c.logSyncDeltaMetrics(opts, cleanFrom, cleanTo, offset, limit, metrics, 0, 0, false, err)
		return nil, err
	}

	snap, parseErr := parseSyncDeltaSnapshot(ent, company, opts.SinceAlterID, cleanFrom, cleanTo, raw)
	if parseErr != nil {
		xmlErr := &TallyError{
			Code:            ErrCodeXMLError,
			Message:         fmt.Sprintf("Tally XML error at %s: %v", c.baseURL, parseErr),
			Operation:       opName,
			Params:          paramsStr,
			Endpoint:        c.baseURL,
			Phase:           PhaseParsingXML,
			Elapsed:         metrics.TotalTime,
			Timeout:         effectiveBudget(ctx, syncTimeout),
			QueueWait:       metrics.QueueWait,
			BytesReceived:   len(raw),
			ResponseSnippet: truncateSnippet(raw, 200),
			Cause:           parseErr,
		}
		c.logSyncDeltaMetrics(opts, cleanFrom, cleanTo, offset, limit, metrics, 0, 0, false, xmlErr)
		return nil, xmlErr
	}

	// Best-effort company GUID resolution (cached across sync phases to avoid extra Tally queries).
	if ent == "companies" {
		if comps, ok := snap.items.([]CompanyItem); ok && len(comps) > 0 {
			if c.syncCache != nil {
				c.syncCache.SetCompanies(comps)
			}
			if snap.companyGUID == "" {
				snap.companyName = comps[0].Name
				snap.companyGUID = comps[0].GUID
			}
		}
	} else {
		if comps, cErr := c.fetchSyncCompaniesCached(ctx); cErr == nil {
			for _, comp := range comps {
				if company == "" || strings.EqualFold(comp.Name, company) {
					snap.companyName = comp.Name
					snap.companyGUID = comp.GUID
					break
				}
			}
		}
	}

	snap.approxBytes = int64(len(raw))
	if snap.approxBytes < 256 {
		snap.approxBytes = 256
	}
	if c.syncCache != nil {
		c.syncCache.Set(cacheKey, snap)
	}

	resp := buildSyncDeltaPage(snap, opts, offset, limit)
	c.logSyncDeltaMetrics(opts, cleanFrom, cleanTo, offset, limit, metrics, snap.totalCount, resp.Returned, false, nil)
	return resp, nil
}

func (c *Client) logSyncDeltaMetrics(opts SyncDeltaOptions, cleanFrom, cleanTo string, offset, limit int, metrics execMetrics, recordsMatched, returned int, cacheHit bool, err error) {
	errCategory := ErrorCodeOf(err)
	if err != nil {
		c.logPrintf("[WARN] tally_sync_delta entity_type=%s company=%q since_alter_id=%d from_date=%s to_date=%s offset=%d limit=%d cache_hit=%v queue_wait_ms=%d tally_ttfb_ms=%d body_read_ms=%d xml_bytes=%d records_matched=%d error_category=%s err=%v",
			opts.EntityType, opts.Company, opts.SinceAlterID, cleanFrom, cleanTo, offset, limit,
			cacheHit, metrics.QueueWait.Milliseconds(), metrics.TallyTTFB.Milliseconds(), metrics.BodyRead.Milliseconds(),
			metrics.XMLBytes, recordsMatched, errCategory, err,
		)
		return
	}
	c.logPrintf("[INFO] tally_sync_delta entity_type=%s company=%q since_alter_id=%d from_date=%s to_date=%s offset=%d limit=%d cache_hit=%v queue_wait_ms=%d tally_ttfb_ms=%d body_read_ms=%d xml_bytes=%d records_matched=%d returned=%d error_category=none",
		opts.EntityType, opts.Company, opts.SinceAlterID, cleanFrom, cleanTo, offset, limit,
		cacheHit, metrics.QueueWait.Milliseconds(), metrics.TallyTTFB.Milliseconds(), metrics.BodyRead.Milliseconds(),
		metrics.XMLBytes, recordsMatched, returned,
	)
}

func parseSyncDeltaSnapshot(ent, company string, sinceAlterID int64, fromDate, toDate string, raw []byte) (*syncDeltaSnapshot, error) {
	snap := &syncDeltaSnapshot{
		companyName: company,
		entityType:  ent,
	}

	switch ent {
	case "companies":
		items, parseErr := parseSyncCompaniesXML(raw)
		if parseErr != nil {
			return nil, parseErr
		}
		sort.Slice(items, func(i, j int) bool {
			return strings.ToLower(items[i].Name) < strings.ToLower(items[j].Name)
		})
		snap.items = items
		snap.totalCount = len(items)

	case "groups":
		var env struct {
			Body struct {
				Data struct {
					Groups     []GroupItem `xml:"GROUP"`
					Collection struct {
						Groups []GroupItem `xml:"GROUP"`
					} `xml:"COLLECTION"`
				} `xml:"DATA"`
			} `xml:"BODY"`
		}
		if err := xml.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("parsing sync groups XML: %w", err)
		}
		items := env.Body.Data.Groups
		if len(items) == 0 {
			items = env.Body.Data.Collection.Groups
		}
		filtered := make([]GroupItem, 0, len(items))
		for _, g := range items {
			if g.Parent == "" && g.ParentAttr != "" {
				g.Parent = g.ParentAttr
			}
			g.Name = strings.TrimSpace(g.Name)
			g.Parent = strings.TrimSpace(g.Parent)
			g.GUID = strings.TrimSpace(g.GUID)
			if g.Name == "" {
				continue
			}
			if sinceAlterID > 0 && g.AlterID > 0 && g.AlterID <= sinceAlterID {
				continue
			}
			filtered = append(filtered, g)
		}
		sort.Slice(filtered, func(i, j int) bool {
			if filtered[i].AlterID != filtered[j].AlterID {
				return filtered[i].AlterID < filtered[j].AlterID
			}
			return strings.ToLower(filtered[i].Name) < strings.ToLower(filtered[j].Name)
		})
		snap.items = filtered
		snap.totalCount = len(filtered)

	case "units":
		var env struct {
			Body struct {
				Data struct {
					Units      []UnitItem `xml:"UNIT"`
					Collection struct {
						Units []UnitItem `xml:"UNIT"`
					} `xml:"COLLECTION"`
				} `xml:"DATA"`
			} `xml:"BODY"`
		}
		if err := xml.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("parsing sync units XML: %w", err)
		}
		items := env.Body.Data.Units
		if len(items) == 0 {
			items = env.Body.Data.Collection.Units
		}
		filtered := make([]UnitItem, 0, len(items))
		for _, u := range items {
			if strings.TrimSpace(u.Name) == "" {
				u.Name = strings.TrimSpace(u.NameElem)
			}
			u.Name = strings.TrimSpace(u.Name)
			u.GUID = strings.TrimSpace(u.GUID)
			u.IsSimpleUnit = strings.EqualFold(strings.TrimSpace(u.IsSimpleUnitRaw), "yes")
			if u.Name == "" {
				continue
			}
			if sinceAlterID > 0 && u.AlterID > 0 && u.AlterID <= sinceAlterID {
				continue
			}
			filtered = append(filtered, u)
		}
		sort.Slice(filtered, func(i, j int) bool {
			if filtered[i].AlterID != filtered[j].AlterID {
				return filtered[i].AlterID < filtered[j].AlterID
			}
			return strings.ToLower(filtered[i].Name) < strings.ToLower(filtered[j].Name)
		})
		snap.items = filtered
		snap.totalCount = len(filtered)

	case "godowns":
		var env struct {
			Body struct {
				Data struct {
					Godowns    []GodownItem `xml:"GODOWN"`
					Collection struct {
						Godowns []GodownItem `xml:"GODOWN"`
					} `xml:"COLLECTION"`
				} `xml:"DATA"`
			} `xml:"BODY"`
		}
		if err := xml.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("parsing sync godowns XML: %w", err)
		}
		items := env.Body.Data.Godowns
		if len(items) == 0 {
			items = env.Body.Data.Collection.Godowns
		}
		filtered := make([]GodownItem, 0, len(items))
		for _, g := range items {
			if strings.TrimSpace(g.Name) == "" {
				g.Name = strings.TrimSpace(g.NameElem)
			}
			g.Name = strings.TrimSpace(g.Name)
			g.Parent = strings.TrimSpace(g.Parent)
			g.GUID = strings.TrimSpace(g.GUID)
			if g.Name == "" {
				continue
			}
			if sinceAlterID > 0 && g.AlterID > 0 && g.AlterID <= sinceAlterID {
				continue
			}
			filtered = append(filtered, g)
		}
		sort.Slice(filtered, func(i, j int) bool {
			if filtered[i].AlterID != filtered[j].AlterID {
				return filtered[i].AlterID < filtered[j].AlterID
			}
			return strings.ToLower(filtered[i].Name) < strings.ToLower(filtered[j].Name)
		})
		snap.items = filtered
		snap.totalCount = len(filtered)

	case "ledgers":
		var env struct {
			Body struct {
				Data struct {
					Ledgers    []LedgerItem `xml:"LEDGER"`
					Collection struct {
						Ledgers []LedgerItem `xml:"LEDGER"`
					} `xml:"COLLECTION"`
				} `xml:"DATA"`
			} `xml:"BODY"`
		}
		if err := xml.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("parsing sync ledgers XML: %w", err)
		}
		items := env.Body.Data.Ledgers
		if len(items) == 0 {
			items = env.Body.Data.Collection.Ledgers
		}
		filtered := make([]LedgerItem, 0, len(items))
		for _, l := range items {
			normalizeSyncLedger(&l)
			if l.Name == "" {
				continue
			}
			if sinceAlterID > 0 && l.AlterID > 0 && l.AlterID <= sinceAlterID {
				continue
			}
			filtered = append(filtered, l)
		}
		sort.Slice(filtered, func(i, j int) bool {
			if filtered[i].AlterID != filtered[j].AlterID {
				return filtered[i].AlterID < filtered[j].AlterID
			}
			if filtered[i].GUID != filtered[j].GUID {
				return filtered[i].GUID < filtered[j].GUID
			}
			return strings.ToLower(filtered[i].Name) < strings.ToLower(filtered[j].Name)
		})
		snap.items = filtered
		snap.totalCount = len(filtered)

	case "stock_items":
		var env struct {
			Body struct {
				Data struct {
					Items      []rawStockItemSyncXML `xml:"STOCKITEM"`
					Collection struct {
						Items []rawStockItemSyncXML `xml:"STOCKITEM"`
					} `xml:"COLLECTION"`
				} `xml:"DATA"`
			} `xml:"BODY"`
		}
		if err := xml.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("parsing sync stock_items XML: %w", err)
		}
		rawItems := env.Body.Data.Items
		if len(rawItems) == 0 {
			rawItems = env.Body.Data.Collection.Items
		}
		filtered := make([]StockItemModel, 0, len(rawItems))
		for _, ri := range rawItems {
			si := ri.StockItemModel
			if strings.TrimSpace(si.Name) == "" {
				si.Name = strings.TrimSpace(ri.NameElem)
			}
			if si.Parent == "" && si.ParentAttr != "" {
				si.Parent = si.ParentAttr
			}
			si.Name = strings.TrimSpace(si.Name)
			si.Parent = strings.TrimSpace(si.Parent)
			si.GUID = strings.TrimSpace(si.GUID)
			si.PartNo = strings.TrimSpace(si.PartNo)
			si.BaseUnits = strings.TrimSpace(si.BaseUnits)
			si.HSNCode = strings.TrimSpace(si.HSNCode)
			if si.HSNCode == "" {
				for _, gd := range append(ri.GSTDetails, ri.GSTDetailsAlt...) {
					if h := strings.TrimSpace(gd.HSNCode); h != "" {
						si.HSNCode = h
						break
					}
				}
			}
			if si.Name == "" {
				continue
			}
			if sinceAlterID > 0 && si.AlterID > 0 && si.AlterID <= sinceAlterID {
				continue
			}
			filtered = append(filtered, si)
		}
		sort.Slice(filtered, func(i, j int) bool {
			if filtered[i].AlterID != filtered[j].AlterID {
				return filtered[i].AlterID < filtered[j].AlterID
			}
			if filtered[i].GUID != filtered[j].GUID {
				return filtered[i].GUID < filtered[j].GUID
			}
			return strings.ToLower(filtered[i].Name) < strings.ToLower(filtered[j].Name)
		})
		snap.items = filtered
		snap.totalCount = len(filtered)

	case "vouchers":
		var env struct {
			Body struct {
				Data struct {
					Vouchers   []VoucherItem `xml:"VOUCHER"`
					Collection struct {
						Vouchers []VoucherItem `xml:"VOUCHER"`
					} `xml:"COLLECTION"`
				} `xml:"DATA"`
			} `xml:"BODY"`
		}
		if err := xml.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("parsing sync vouchers XML: %w", err)
		}
		items := env.Body.Data.Vouchers
		if len(items) == 0 {
			items = env.Body.Data.Collection.Vouchers
		}
		cleanFrom := CleanDate(fromDate)
		cleanTo := CleanDate(toDate)
		filtered := make([]VoucherItem, 0, len(items))
		for _, v := range items {
			v.GUID = strings.TrimSpace(v.GUID)
			v.MasterID = strings.TrimSpace(v.MasterID)
			v.Date = strings.TrimSpace(v.Date)
			v.VoucherTypeName = strings.TrimSpace(v.VoucherTypeName)
			v.VoucherNumber = strings.TrimSpace(v.VoucherNumber)
			v.PartyLedgerName = strings.TrimSpace(v.PartyLedgerName)
			v.IsCancelled = strings.EqualFold(strings.TrimSpace(v.IsCancelledRaw), "yes")
			v.IsDeleted = strings.EqualFold(strings.TrimSpace(v.IsDeletedRaw), "yes")
			if sinceAlterID > 0 && v.AlterID > 0 && v.AlterID <= sinceAlterID {
				continue
			}
			if cleanFrom != "" || cleanTo != "" {
				cleanVDate := CleanDate(v.Date)
				if cleanFrom != "" && cleanVDate != "" && cleanVDate < cleanFrom {
					continue
				}
				if cleanTo != "" && cleanVDate != "" && cleanVDate > cleanTo {
					continue
				}
			}
			filtered = append(filtered, v)
		}
		sort.Slice(filtered, func(i, j int) bool {
			if filtered[i].AlterID != filtered[j].AlterID {
				return filtered[i].AlterID < filtered[j].AlterID
			}
			if filtered[i].Date != filtered[j].Date {
				return filtered[i].Date < filtered[j].Date
			}
			return filtered[i].GUID < filtered[j].GUID
		})
		snap.items = filtered
		snap.totalCount = len(filtered)
	}

	return snap, nil
}

func buildSyncDeltaPage(snap *syncDeltaSnapshot, opts SyncDeltaOptions, offset, limit int) *SyncDeltaResponse {
	resp := &SyncDeltaResponse{
		CompanyName:  snap.companyName,
		CompanyGUID:  snap.companyGUID,
		EntityType:   snap.entityType,
		SinceAlterID: opts.SinceAlterID,
		TotalMatched: snap.totalCount,
		Offset:       offset,
		Limit:        limit,
	}

	switch items := snap.items.(type) {
	case []CompanyItem:
		page, hasMore, nextOff := paginateSyncSlice(items, offset, limit)
		resp.Returned = len(page)
		resp.HasMore = hasMore
		resp.NextOffset = nextOff
		resp.Items = slices.Clone(page)

	case []GroupItem:
		page, hasMore, nextOff := paginateSyncSlice(items, offset, limit)
		for _, it := range page {
			if it.AlterID > resp.MaxAlterID {
				resp.MaxAlterID = it.AlterID
			}
		}
		resp.Returned = len(page)
		resp.HasMore = hasMore
		resp.NextOffset = nextOff
		resp.Items = slices.Clone(page)

	case []UnitItem:
		page, hasMore, nextOff := paginateSyncSlice(items, offset, limit)
		for _, it := range page {
			if it.AlterID > resp.MaxAlterID {
				resp.MaxAlterID = it.AlterID
			}
		}
		resp.Returned = len(page)
		resp.HasMore = hasMore
		resp.NextOffset = nextOff
		resp.Items = slices.Clone(page)

	case []GodownItem:
		page, hasMore, nextOff := paginateSyncSlice(items, offset, limit)
		for _, it := range page {
			if it.AlterID > resp.MaxAlterID {
				resp.MaxAlterID = it.AlterID
			}
		}
		resp.Returned = len(page)
		resp.HasMore = hasMore
		resp.NextOffset = nextOff
		resp.Items = slices.Clone(page)

	case []LedgerItem:
		page, hasMore, nextOff := paginateSyncSlice(items, offset, limit)
		for _, it := range page {
			if it.AlterID > resp.MaxAlterID {
				resp.MaxAlterID = it.AlterID
			}
		}
		resp.Returned = len(page)
		resp.HasMore = hasMore
		resp.NextOffset = nextOff
		resp.Items = slices.Clone(page)

	case []StockItemModel:
		page, hasMore, nextOff := paginateSyncSlice(items, offset, limit)
		for _, it := range page {
			if it.AlterID > resp.MaxAlterID {
				resp.MaxAlterID = it.AlterID
			}
		}
		resp.Returned = len(page)
		resp.HasMore = hasMore
		resp.NextOffset = nextOff
		resp.Items = slices.Clone(page)

	case []VoucherItem:
		page, hasMore, nextOff := paginateSyncSlice(items, offset, limit)
		for _, it := range page {
			if it.AlterID > resp.MaxAlterID {
				resp.MaxAlterID = it.AlterID
			}
		}
		resp.Returned = len(page)
		resp.HasMore = hasMore
		resp.NextOffset = nextOff
		resp.Items = slices.Clone(page)
	}

	return resp
}

func (c *Client) fetchSyncCompaniesCached(ctx context.Context) ([]CompanyItem, error) {
	if c.syncCache != nil {
		if comps, ok := c.syncCache.GetCompanies(); ok {
			return comps, nil
		}
	}
	raw, _, err := c.executeRawXMLWithMeta(ctx, syncCompaniesTemplate, execOptions{
		Operation: "tally_sync_companies",
	})
	if err != nil {
		return nil, err
	}
	comps, err := parseSyncCompaniesXML(raw)
	if err != nil {
		return nil, err
	}
	if c.syncCache != nil && len(comps) > 0 {
		c.syncCache.SetCompanies(comps)
	}
	return comps, nil
}

func parseSyncCompaniesXML(raw []byte) ([]CompanyItem, error) {
	var env struct {
		Body struct {
			Data struct {
				Companies  []CompanyItem `xml:"COMPANY"`
				Collection struct {
					Companies []CompanyItem `xml:"COMPANY"`
				} `xml:"COLLECTION"`
			} `xml:"DATA"`
		} `xml:"BODY"`
	}
	if err := xml.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("parsing sync companies XML: %w", err)
	}
	items := env.Body.Data.Companies
	if len(items) == 0 {
		items = env.Body.Data.Collection.Companies
	}
	for i := range items {
		if strings.TrimSpace(items[i].Name) == "" {
			items[i].Name = strings.TrimSpace(items[i].NameElem)
		}
		items[i].Name = strings.TrimSpace(items[i].Name)
		items[i].GUID = strings.TrimSpace(items[i].GUID)
	}
	return items, nil
}

func normalizeSyncLedger(l *LedgerItem) {
	l.Name = strings.TrimSpace(l.Name)
	l.GUID = strings.TrimSpace(l.GUID)
	if l.Parent == "" && l.ParentAttr != "" {
		l.Parent = l.ParentAttr
	}
	l.Parent = strings.TrimSpace(l.Parent)
	if l.State == "" && l.PriorState != "" {
		l.State = strings.TrimSpace(l.PriorState)
	}
	if l.Phone == "" && l.Mobile != "" {
		l.Phone = strings.TrimSpace(l.Mobile)
	}
	l.MaintainBillByBill = strings.EqualFold(strings.TrimSpace(l.IsBillWiseOnRaw), "yes")

	// TallyPrime 3.0+ stores GSTIN/State/RegistrationType in LEDGSTREGDETAILS.LIST
	regs := append(l.LedGSTRegDetails, l.LedGSTRegDetailsAlt...)
	for i := len(regs) - 1; i >= 0; i-- {
		reg := regs[i]
		if l.GSTIN == "" && strings.TrimSpace(reg.GSTIN) != "" {
			l.GSTIN = strings.TrimSpace(reg.GSTIN)
		}
		if l.GSTRegistrationType == "" && strings.TrimSpace(reg.GSTRegistrationType) != "" {
			l.GSTRegistrationType = strings.TrimSpace(reg.GSTRegistrationType)
		}
		if l.State == "" && strings.TrimSpace(reg.State) != "" {
			l.State = strings.TrimSpace(reg.State)
		}
	}
	normalizeLedgerItemBankMetadata(l)
}

func paginateSyncSlice[T any](items []T, offset, limit int) ([]T, bool, *int) {
	total := len(items)
	if offset >= total {
		return []T{}, false, nil
	}
	end := offset + limit
	if end > total {
		end = total
	}
	hasMore := end < total
	var nextOff *int
	if hasMore {
		v := end
		nextOff = &v
	}
	return items[offset:end], hasMore, nextOff
}
