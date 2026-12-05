package tally

import (
	"context"
	"encoding/xml"
	"fmt"
	"sort"
	"strings"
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
            <FETCH>Name, Parent, GUID, AlterID, OpeningBalance, ClosingBalance, LedgerPhone, LedgerMobile, Email, LedgerContact, CountryName, LedgerStateName, PriorStateName, Pincode, PartyGSTIN, GSTRegistrationType, IncomeTaxNumber, IsBillWiseOn, BillCreditPeriod, CreditLimit, Address, LedGSTRegDetails.*, BillAllocations.*</FETCH>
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
        {{if .FromDate}}<SVFROMDATE>{{.FromDate}}</SVFROMDATE>{{end}}
        {{if .ToDate}}<SVTODATE>{{.ToDate}}</SVTODATE>{{end}}
      </STATICVARIABLES>
      <TDL>
        <TDLMESSAGE>
          <COLLECTION NAME="SyncVoucherColl" ISMODIFY="No" ISFIXED="No">
            <TYPE>Voucher</TYPE>
            {{if gt .SinceAlterID 0}}<FILTER>SyncAlterFilter</FILTER>{{end}}
            <FETCH>GUID, AlterID, MasterId, Date, EffectiveDate, VoucherTypeName, VoucherNumber, Reference, PartyLedgerName, Amount, Narration, IsCancelled, IsDeleted, AllLedgerEntries.*, AllInventoryEntries.*</FETCH>
          </COLLECTION>
          {{if gt .SinceAlterID 0}}<SYSTEM TYPE="Formulae" NAME="SyncAlterFilter">$$Number:$AlterID &gt; {{.SinceAlterID}}</SYSTEM>{{end}}
        </TDLMESSAGE>
      </TDL>
    </DESC>
  </BODY>
</ENVELOPE>`

// BuildSyncDeltaXML constructs a safe, read-only TDL XML query for incremental ERP sync.
func BuildSyncDeltaXML(opts SyncDeltaOptions) (string, error) {
	ent := strings.ToLower(strings.TrimSpace(opts.EntityType))
	data := map[string]any{
		"Company":      XMLEscapeText(strings.TrimSpace(opts.Company)),
		"SinceAlterID": opts.SinceAlterID,
		"FromDate":     CleanDate(opts.FromDate),
		"ToDate":       CleanDate(opts.ToDate),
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

// FetchSyncDelta pulls incremental, AlterID-sorted, paginated Tally records for 1ERP sync.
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

	xmlQuery, err := BuildSyncDeltaXML(opts)
	if err != nil {
		return nil, err
	}
	raw, err := c.ExecuteRawXML(ctx, xmlQuery)
	if err != nil {
		return nil, err
	}

	resp := &SyncDeltaResponse{
		CompanyName:  company,
		EntityType:   ent,
		SinceAlterID: opts.SinceAlterID,
		Offset:       offset,
		Limit:        limit,
	}

	// Best-effort company GUID resolution (cached via ListCompanies or parsed directly for companies).
	if ent != "companies" {
		if comps, cErr := c.fetchSyncCompanies(ctx); cErr == nil {
			for _, comp := range comps {
				if company == "" || strings.EqualFold(comp.Name, company) {
					resp.CompanyName = comp.Name
					resp.CompanyGUID = comp.GUID
					break
				}
			}
		}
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
		page, hasMore, nextOff := paginateSyncSlice(items, offset, limit)
		if len(items) > 0 && resp.CompanyGUID == "" {
			resp.CompanyName = items[0].Name
			resp.CompanyGUID = items[0].GUID
		}
		resp.TotalMatched = len(items)
		resp.Returned = len(page)
		resp.HasMore = hasMore
		resp.NextOffset = nextOff
		resp.Items = page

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
			if opts.SinceAlterID > 0 && g.AlterID > 0 && g.AlterID <= opts.SinceAlterID {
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
		page, hasMore, nextOff := paginateSyncSlice(filtered, offset, limit)
		var maxAlter int64
		for _, it := range page {
			if it.AlterID > maxAlter {
				maxAlter = it.AlterID
			}
		}
		resp.MaxAlterID = maxAlter
		resp.TotalMatched = len(filtered)
		resp.Returned = len(page)
		resp.HasMore = hasMore
		resp.NextOffset = nextOff
		resp.Items = page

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
			if opts.SinceAlterID > 0 && u.AlterID > 0 && u.AlterID <= opts.SinceAlterID {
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
		page, hasMore, nextOff := paginateSyncSlice(filtered, offset, limit)
		var maxAlter int64
		for _, it := range page {
			if it.AlterID > maxAlter {
				maxAlter = it.AlterID
			}
		}
		resp.MaxAlterID = maxAlter
		resp.TotalMatched = len(filtered)
		resp.Returned = len(page)
		resp.HasMore = hasMore
		resp.NextOffset = nextOff
		resp.Items = page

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
			if opts.SinceAlterID > 0 && g.AlterID > 0 && g.AlterID <= opts.SinceAlterID {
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
		page, hasMore, nextOff := paginateSyncSlice(filtered, offset, limit)
		var maxAlter int64
		for _, it := range page {
			if it.AlterID > maxAlter {
				maxAlter = it.AlterID
			}
		}
		resp.MaxAlterID = maxAlter
		resp.TotalMatched = len(filtered)
		resp.Returned = len(page)
		resp.HasMore = hasMore
		resp.NextOffset = nextOff
		resp.Items = page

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
			if opts.SinceAlterID > 0 && l.AlterID > 0 && l.AlterID <= opts.SinceAlterID {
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
		page, hasMore, nextOff := paginateSyncSlice(filtered, offset, limit)
		var maxAlter int64
		for _, it := range page {
			if it.AlterID > maxAlter {
				maxAlter = it.AlterID
			}
		}
		resp.MaxAlterID = maxAlter
		resp.TotalMatched = len(filtered)
		resp.Returned = len(page)
		resp.HasMore = hasMore
		resp.NextOffset = nextOff
		resp.Items = page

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
			if opts.SinceAlterID > 0 && si.AlterID > 0 && si.AlterID <= opts.SinceAlterID {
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
		page, hasMore, nextOff := paginateSyncSlice(filtered, offset, limit)
		var maxAlter int64
		for _, it := range page {
			if it.AlterID > maxAlter {
				maxAlter = it.AlterID
			}
		}
		resp.MaxAlterID = maxAlter
		resp.TotalMatched = len(filtered)
		resp.Returned = len(page)
		resp.HasMore = hasMore
		resp.NextOffset = nextOff
		resp.Items = page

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
		filtered := make([]VoucherItem, 0, len(items))
		for _, v := range items {
			v.GUID = strings.TrimSpace(v.GUID)
			v.MasterID = strings.TrimSpace(v.MasterID)
			v.VoucherTypeName = strings.TrimSpace(v.VoucherTypeName)
			v.VoucherNumber = strings.TrimSpace(v.VoucherNumber)
			v.PartyLedgerName = strings.TrimSpace(v.PartyLedgerName)
			v.IsCancelled = strings.EqualFold(strings.TrimSpace(v.IsCancelledRaw), "yes")
			v.IsDeleted = strings.EqualFold(strings.TrimSpace(v.IsDeletedRaw), "yes")
			if opts.SinceAlterID > 0 && v.AlterID > 0 && v.AlterID <= opts.SinceAlterID {
				continue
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
		page, hasMore, nextOff := paginateSyncSlice(filtered, offset, limit)
		var maxAlter int64
		for _, it := range page {
			if it.AlterID > maxAlter {
				maxAlter = it.AlterID
			}
		}
		resp.MaxAlterID = maxAlter
		resp.TotalMatched = len(filtered)
		resp.Returned = len(page)
		resp.HasMore = hasMore
		resp.NextOffset = nextOff
		resp.Items = page
	}

	return resp, nil
}

func (c *Client) fetchSyncCompanies(ctx context.Context) ([]CompanyItem, error) {
	raw, err := c.ExecuteRawXML(ctx, syncCompaniesTemplate)
	if err != nil {
		return nil, err
	}
	return parseSyncCompaniesXML(raw)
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
