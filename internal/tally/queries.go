package tally

import (
	"bytes"
	"fmt"
	"math"
	"strings"
	"sync"
	"text/template"
	"time"
)

// Standard TDL XML envelopes for Tally ERP 9 and TallyPrime.
// Tally uses XML envelopes with <ENVELOPE><HEADER>...</HEADER><BODY>...</BODY></ENVELOPE>.

const listCompaniesTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Collection</TYPE>
    <ID>Company</ID>
  </HEADER>
  <BODY>
    <DESC>
      <STATICVARIABLES>
        <SVEXPORTFORMAT>$$SysName:XML</SVEXPORTFORMAT>
      </STATICVARIABLES>
    </DESC>
  </BODY>
</ENVELOPE>`

const listLedgersTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Collection</TYPE>
    <ID>LedgerColl</ID>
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
          <COLLECTION NAME="LedgerColl" ISMODIFY="No" ISFIXED="No">
            <TYPE>Ledger</TYPE>
            {{if .Group}}<CHILDOF>{{.Group}}</CHILDOF>{{end}}
            <FETCH>Name, Parent, OpeningBalance, ClosingBalance, LedgerPhone, Email, LedgerContact, CountryName, LedgerStateName, PriorStateName, PartyGSTIN, GSTRegistrationType, IncomeTaxNumber, IsBillWiseOn, BillCreditPeriod, CreditLimit, LedGSTRegDetails.*, BankDetails, AccountNumber, BankAccHolderName, IFSCode, SwiftCode, BankingConfigBank, BankName, BankBranchName, BranchName</FETCH>
          </COLLECTION>
        </TDLMESSAGE>
      </TDL>
    </DESC>
  </BODY>
</ENVELOPE>`

const listGroupsTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Collection</TYPE>
    <ID>GroupColl</ID>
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
          <COLLECTION NAME="GroupColl" ISMODIFY="No" ISFIXED="No">
            <TYPE>Group</TYPE>
            <FETCH>Name, Parent, OpeningBalance, ClosingBalance</FETCH>
          </COLLECTION>
        </TDLMESSAGE>
      </TDL>
    </DESC>
  </BODY>
</ENVELOPE>`

const getLedgerTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Collection</TYPE>
    <ID>SingleLedgerColl</ID>
  </HEADER>
  <BODY>
    <DESC>
      <STATICVARIABLES>
        <SVEXPORTFORMAT>$$SysName:XML</SVEXPORTFORMAT>
        {{if .Company}}<SVCURRENTCOMPANY>{{.Company}}</SVCURRENTCOMPANY>{{end}}
      </STATICVARIABLES>
      <TDL>
        <TDLMESSAGE>
          <COLLECTION NAME="SingleLedgerColl" ISMODIFY="No">
            <TYPE>Ledger</TYPE>
            <FILTER>LedgerFilter</FILTER>
            <FETCH>Name, Parent, OpeningBalance, ClosingBalance, LedgerPhone, Email, LedgerContact, CountryName, LedgerStateName, PriorStateName, PartyGSTIN, GSTRegistrationType, IncomeTaxNumber, IsBillWiseOn, BillCreditPeriod, CreditLimit, Address, LedGSTRegDetails.*, BillAllocations.*, BankDetails, AccountNumber, BankAccHolderName, IFSCode, SwiftCode, BankingConfigBank, BankName, BankBranchName, BranchName, BankDetails.*, BankingConfig.*, BankAllocations.*, PaymentDetails.*</FETCH>
          </COLLECTION>
          <SYSTEM TYPE="Formulae" NAME="LedgerFilter">$Name = "{{.LedgerName}}"</SYSTEM>
        </TDLMESSAGE>
      </TDL>
    </DESC>
  </BODY>
</ENVELOPE>`

const listStockItemsTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Collection</TYPE>
    <ID>StockItemColl</ID>
  </HEADER>
  <BODY>
    <DESC>
      <STATICVARIABLES>
        <SVEXPORTFORMAT>$$SysName:XML</SVEXPORTFORMAT>
        {{if .Company}}<SVCURRENTCOMPANY>{{.Company}}</SVCURRENTCOMPANY>{{end}}
      </STATICVARIABLES>
      <TDL>
        <TDLMESSAGE>
          <COLLECTION NAME="StockItemColl" ISMODIFY="No" ISFIXED="No">
            <TYPE>StockItem</TYPE>
            {{if .Group}}<CHILDOF>{{.Group}}</CHILDOF>{{end}}
            <FETCH>Name, Parent, BaseUnits, OpeningBalance, OpeningValue, OpeningRate, ClosingBalance, ClosingValue, ClosingRate</FETCH>
          </COLLECTION>
        </TDLMESSAGE>
      </TDL>
    </DESC>
  </BODY>
</ENVELOPE>`

const listVouchersTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Collection</TYPE>
    <ID>VoucherColl</ID>
  </HEADER>
  <BODY>
    <DESC>
      <STATICVARIABLES>
        <SVEXPORTFORMAT>$$SysName:XML</SVEXPORTFORMAT>
        {{if .Company}}<SVCURRENTCOMPANY>{{.Company}}</SVCURRENTCOMPANY>{{end}}
        {{if .FromDate}}<SVFROMDATE>{{.FromDate}}</SVFROMDATE>{{end}}
        {{if .ToDate}}<SVTODATE>{{.ToDate}}</SVTODATE>{{end}}
        {{if .VoucherType}}<VOUCHERTYPENAME>{{.VoucherType}}</VOUCHERTYPENAME>{{end}}
      </STATICVARIABLES>
      <TDL>
        <TDLMESSAGE>
          <COLLECTION NAME="VoucherColl" ISMODIFY="No" ISFIXED="No">
            <TYPE>Voucher</TYPE>
            {{if .IncludeEntries}}<FETCH>Date, VoucherTypeName, VoucherNumber, Reference, PartyLedgerName, Amount, Narration, MasterId, AllLedgerEntries.*, AllInventoryEntries.*</FETCH>{{else}}<FETCH>Date, VoucherTypeName, VoucherNumber, Reference, PartyLedgerName, Amount, Narration, MasterId</FETCH>{{end}}
          </COLLECTION>
        </TDLMESSAGE>
      </TDL>
    </DESC>
  </BODY>
</ENVELOPE>`

const ledgerVouchersTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Collection</TYPE>
    <ID>LedgerStatementColl</ID>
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
          <COLLECTION NAME="LedgerStatementColl">
            <TYPE>Voucher</TYPE>
            <FILTER>LedgerMatchFilter</FILTER>
            <FETCH>Date, VoucherTypeName, VoucherNumber, Reference, PartyLedgerName, Narration, MasterId, AllLedgerEntries.*, LedgerEntries.*</FETCH>
          </COLLECTION>
          <SYSTEM TYPE="Formulae" NAME="LedgerMatchFilter">
            $LedgerEntries[1, @@IsLedgerMatch].LedgerName = "{{.LedgerName}}" OR $AllLedgerEntries[1, @@IsLedgerMatch].LedgerName = "{{.LedgerName}}"
          </SYSTEM>
          <SYSTEM TYPE="Formulae" NAME="IsLedgerMatch">
            $LedgerName = "{{.LedgerName}}"
          </SYSTEM>
        </TDLMESSAGE>
      </TDL>
    </DESC>
  </BODY>
</ENVELOPE>`

const getVoucherTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Collection</TYPE>
    <ID>SingleVoucherColl</ID>
  </HEADER>
  <BODY>
    <DESC>
      <STATICVARIABLES>
        <SVEXPORTFORMAT>$$SysName:XML</SVEXPORTFORMAT>
        {{if .Company}}<SVCURRENTCOMPANY>{{.Company}}</SVCURRENTCOMPANY>{{end}}
        {{if .Date}}<SVFROMDATE>{{.Date}}</SVFROMDATE><SVTODATE>{{.Date}}</SVTODATE>{{end}}
      </STATICVARIABLES>
      <TDL>
        <TDLMESSAGE>
          <COLLECTION NAME="SingleVoucherColl" ISMODIFY="No">
            <TYPE>Voucher</TYPE>
            <FILTER>VoucherFilter</FILTER>
            <FETCH>Date, EffectiveDate, VoucherTypeName, VoucherNumber, Reference, ReferenceDate, PartyLedgerName, PartyName, Amount, Narration, MasterId, Guid, AllLedgerEntries.List.*, LedgerEntries.List.*, AllLedgerEntries.BillAllocations.List.*, AllLedgerEntries.BankAllocations.List.*, AllLedgerEntries.CategoryAllocations.List.*, AllLedgerEntries.CategoryAllocations.CostCentreAllocations.List.*, AllInventoryEntries.List.*, InventoryEntries.List.*, AllInventoryEntries.BatchAllocations.List.*, AllInventoryEntries.AccountingAllocations.List.*</FETCH>
          </COLLECTION>
          <SYSTEM TYPE="Formulae" NAME="VoucherFilter">{{.VoucherFilterFormula}}</SYSTEM>
        </TDLMESSAGE>
      </TDL>
    </DESC>
  </BODY>
</ENVELOPE>`

const trialBalanceTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Data</TYPE>
    <ID>Trial Balance</ID>
  </HEADER>
  <BODY>
    <DESC>
      <STATICVARIABLES>
        <SVEXPORTFORMAT>$$SysName:XML</SVEXPORTFORMAT>
        {{if .Company}}<SVCURRENTCOMPANY>{{.Company}}</SVCURRENTCOMPANY>{{end}}
        {{if .FromDate}}<SVFROMDATE>{{.FromDate}}</SVFROMDATE>{{end}}
        {{if .ToDate}}<SVTODATE>{{.ToDate}}</SVTODATE>{{end}}
      </STATICVARIABLES>
    </DESC>
  </BODY>
</ENVELOPE>`

const profitAndLossTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Data</TYPE>
    <ID>Profit and Loss</ID>
  </HEADER>
  <BODY>
    <DESC>
      <STATICVARIABLES>
        <SVEXPORTFORMAT>$$SysName:XML</SVEXPORTFORMAT>
        {{if .Company}}<SVCURRENTCOMPANY>{{.Company}}</SVCURRENTCOMPANY>{{end}}
        {{if .FromDate}}<SVFROMDATE>{{.FromDate}}</SVFROMDATE>{{end}}
        {{if .ToDate}}<SVTODATE>{{.ToDate}}</SVTODATE>{{end}}
        <EXPLODEFLAG>{{if .Explode}}Yes{{else}}No{{end}}</EXPLODEFLAG>
      </STATICVARIABLES>
    </DESC>
  </BODY>
</ENVELOPE>`

const balanceSheetTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Data</TYPE>
    <ID>Balance Sheet</ID>
  </HEADER>
  <BODY>
    <DESC>
      <STATICVARIABLES>
        <SVEXPORTFORMAT>$$SysName:XML</SVEXPORTFORMAT>
        {{if .Company}}<SVCURRENTCOMPANY>{{.Company}}</SVCURRENTCOMPANY>{{end}}
        {{if .FromDate}}<SVFROMDATE>{{.FromDate}}</SVFROMDATE>{{end}}
        {{if .AsOnDate}}<SVTODATE>{{.AsOnDate}}</SVTODATE>{{end}}
        <EXPLODEFLAG>{{if .Explode}}Yes{{else}}No{{end}}</EXPLODEFLAG>
      </STATICVARIABLES>
    </DESC>
  </BODY>
</ENVELOPE>`

const billsReceivableTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Data</TYPE>
    <ID>Bills Receivable</ID>
  </HEADER>
  <BODY>
    <DESC>
      <STATICVARIABLES>
        <SVEXPORTFORMAT>$$SysName:XML</SVEXPORTFORMAT>
        {{if .Company}}<SVCURRENTCOMPANY>{{.Company}}</SVCURRENTCOMPANY>{{end}}
        {{if .FromDate}}<SVFROMDATE>{{.FromDate}}</SVFROMDATE>{{end}}
        {{if .ToDate}}<SVTODATE>{{.ToDate}}</SVTODATE>{{end}}
        {{if .Party}}<LEDGERNAME>{{.Party}}</LEDGERNAME>{{end}}
        <EXPLODEFLAG>{{if .Explode}}Yes{{else}}No{{end}}</EXPLODEFLAG>
      </STATICVARIABLES>
    </DESC>
  </BODY>
</ENVELOPE>`

const billsPayableTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Data</TYPE>
    <ID>Bills Payable</ID>
  </HEADER>
  <BODY>
    <DESC>
      <STATICVARIABLES>
        <SVEXPORTFORMAT>$$SysName:XML</SVEXPORTFORMAT>
        {{if .Company}}<SVCURRENTCOMPANY>{{.Company}}</SVCURRENTCOMPANY>{{end}}
        {{if .FromDate}}<SVFROMDATE>{{.FromDate}}</SVFROMDATE>{{end}}
        {{if .ToDate}}<SVTODATE>{{.ToDate}}</SVTODATE>{{end}}
        {{if .Party}}<LEDGERNAME>{{.Party}}</LEDGERNAME>{{end}}
        <EXPLODEFLAG>{{if .Explode}}Yes{{else}}No{{end}}</EXPLODEFLAG>
      </STATICVARIABLES>
    </DESC>
  </BODY>
</ENVELOPE>`

const dayBookTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Data</TYPE>
    <ID>Day Book</ID>
  </HEADER>
  <BODY>
    <DESC>
      <STATICVARIABLES>
        <SVEXPORTFORMAT>$$SysName:XML</SVEXPORTFORMAT>
        {{if .Company}}<SVCURRENTCOMPANY>{{.Company}}</SVCURRENTCOMPANY>{{end}}
        {{if .Date}}<SVFROMDATE>{{.Date}}</SVFROMDATE><SVTODATE>{{.Date}}</SVTODATE>{{end}}
        <EXPLODEFLAG>{{if .Explode}}Yes{{else}}No{{end}}</EXPLODEFLAG>
      </STATICVARIABLES>
    </DESC>
  </BODY>
</ENVELOPE>`

const mutateLedgerTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Import</TALLYREQUEST>
    <TYPE>Data</TYPE>
    <ID>All Masters</ID>
  </HEADER>
  <BODY>
    <DESC>
      <STATICVARIABLES>
        {{if .Company}}<SVCURRENTCOMPANY>{{.Company}}</SVCURRENTCOMPANY>{{end}}
      </STATICVARIABLES>
    </DESC>
    <DATA>
      <TALLYMESSAGE xmlns:UDF="TallyUDF">
        <LEDGER NAME="{{.TargetNameAttr}}" ACTION="{{.Action}}">
          <NAME>{{.NewName}}</NAME>
          {{if .Parent}}<PARENT>{{.Parent}}</PARENT>{{end}}
          {{if .HasOpeningBalance}}<OPENINGBALANCE>{{printf "%.2f" .OpeningBalance}}</OPENINGBALANCE>{{end}}
          {{if .HasState}}<LEDGERSTATENAME>{{.State}}</LEDGERSTATENAME><PRIORSTATENAME>{{.State}}</PRIORSTATENAME>{{end}}
          {{if .HasCountry}}<COUNTRYNAME>{{.Country}}</COUNTRYNAME>{{end}}
          {{if .HasPAN}}<INCOMETAXNUMBER>{{.PAN}}</INCOMETAXNUMBER>{{end}}
          {{if .HasGSTIN}}<PARTYGSTIN>{{.GSTIN}}</PARTYGSTIN>{{end}}
          {{if .HasGSTRegType}}<GSTREGISTRATIONTYPE>{{.GSTRegistrationType}}</GSTREGISTRATIONTYPE>{{end}}
          {{if or .HasGSTIN .HasGSTRegType}}
          <LEDGSTREGDETAILS.LIST>
            <APPLICABLEFROM>20170701</APPLICABLEFROM>
            {{if .HasGSTRegType}}<GSTREGISTRATIONTYPE>{{.GSTRegistrationType}}</GSTREGISTRATIONTYPE>{{end}}
            {{if .HasGSTIN}}<GSTIN>{{.GSTIN}}</GSTIN>{{end}}
          </LEDGSTREGDETAILS.LIST>
          {{end}}
          {{if .HasBillWise}}<ISBILLWISEON>{{if .MaintainBillByBill}}Yes{{else}}No{{end}}</ISBILLWISEON>{{end}}
          {{if .HasCreditPeriod}}<BILLCREDITPERIOD>{{.CreditPeriod}}</BILLCREDITPERIOD>{{end}}
          {{if .HasAddress}}
          <ADDRESS.LIST TYPE="String">
            {{range .Address}}<ADDRESS>{{.}}</ADDRESS>{{end}}
          </ADDRESS.LIST>
          {{end}}
          {{if .ReplaceOpeningBills}}
          {{range .OpeningBills}}
          <BILLALLOCATIONS.LIST>
            <NAME>{{.Name}}</NAME>
            {{if .BillType}}<BILLTYPE>{{.BillType}}</BILLTYPE>{{end}}
            <AMOUNT>{{printf "%.2f" .Amount}}</AMOUNT>
          </BILLALLOCATIONS.LIST>
          {{end}}
          {{end}}
        </LEDGER>
      </TALLYMESSAGE>
    </DATA>
  </BODY>
</ENVELOPE>`

const exportPDFTemplate = `<ENVELOPE>
  <HEADER>
    <VERSION>1</VERSION>
    <TALLYREQUEST>Export</TALLYREQUEST>
    <TYPE>Data</TYPE>
    <ID>{{.ReportID}}</ID>
  </HEADER>
  <BODY>
    <DESC>
      <STATICVARIABLES>
        <SVEXPORTFORMAT>$$SysName:PDF</SVEXPORTFORMAT>
        <SVEXPORTLOCATION>{{.ExportLocation}}</SVEXPORTLOCATION>
        <SVPRINTFILENAME>{{.PrintFileName}}</SVPRINTFILENAME>
        <SVOPENFILEAFTEREXPORT>No</SVOPENFILEAFTEREXPORT>
        {{if .Company}}<SVCURRENTCOMPANY>{{.Company}}</SVCURRENTCOMPANY>{{end}}
        {{if .FromDate}}<SVFROMDATE>{{.FromDate}}</SVFROMDATE>{{end}}
        {{if .ToDate}}<SVTODATE>{{.ToDate}}</SVTODATE>{{end}}
        {{if .Date}}<SVFROMDATE>{{.Date}}</SVFROMDATE><SVTODATE>{{.Date}}</SVTODATE>{{end}}
        {{if .Party}}<LEDGERNAME>{{.Party}}</LEDGERNAME>{{end}}
        {{if .MasterID}}<MASTERID>{{.MasterID}}</MASTERID>{{end}}
        {{if .VoucherNo}}<VOUCHERNUMBER>{{.VoucherNo}}</VOUCHERNUMBER>{{end}}
        {{if .VoucherType}}<VOUCHERTYPENAME>{{.VoucherType}}</VOUCHERTYPENAME>{{end}}
        <EXPLODEFLAG>Yes</EXPLODEFLAG>
      </STATICVARIABLES>
    </DESC>
  </BODY>
</ENVELOPE>`

var parsedTemplateCache sync.Map

func executeTemplate(name, tmplStr string, data any) (string, error) {
	cacheKey := name + "\x00" + tmplStr
	var tmpl *template.Template
	if cached, ok := parsedTemplateCache.Load(cacheKey); ok {
		tmpl = cached.(*template.Template)
	} else {
		parsed, err := template.New(name).Parse(tmplStr)
		if err != nil {
			return "", fmt.Errorf("parsing template %s: %w", name, err)
		}
		actual, _ := parsedTemplateCache.LoadOrStore(cacheKey, parsed)
		tmpl = actual.(*template.Template)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("executing template %s: %w", name, err)
	}
	return buf.String(), nil
}

// isDigitsOnly checks if a string contains exclusively ASCII digits.
func isDigitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// isUUID checks if a string matches UUID format (32 hex characters, with or without hyphens).
func isUUID(s string) bool {
	clean := strings.ReplaceAll(s, "-", "")
	if len(clean) != 32 {
		return false
	}
	for _, r := range clean {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

// BuildListCompaniesXML generates the XML for exporting all loaded companies.
func BuildListCompaniesXML() string {
	return listCompaniesTemplate
}

// BuildListLedgersXML generates the XML for exporting ledgers, optionally filtered by group.
func BuildListLedgersXML(company, group string) (string, error) {
	return BuildListLedgersXMLWithDates(company, group, "", "")
}

// BuildListLedgersXMLWithDates generates the XML for exporting ledgers with optional group and date scope.
func BuildListLedgersXMLWithDates(company, group, fromDate, toDate string) (string, error) {
	return executeTemplate("listLedgers", listLedgersTemplate, map[string]string{
		"Company":  XMLEscapeText(company),
		"Group":    XMLEscapeText(group),
		"FromDate": CleanDate(fromDate),
		"ToDate":   CleanDate(toDate),
	})
}

// BuildListGroupsXML generates the XML for exporting account group hierarchy.
func BuildListGroupsXML(company string) (string, error) {
	return BuildListGroupsXMLWithDates(company, "", "")
}

// BuildListGroupsXMLWithDates generates the XML for exporting account groups with optional date bounds.
func BuildListGroupsXMLWithDates(company, fromDate, toDate string) (string, error) {
	return executeTemplate("listGroups", listGroupsTemplate, map[string]string{
		"Company":  XMLEscapeValue(company),
		"FromDate": CleanDate(fromDate),
		"ToDate":   CleanDate(toDate),
	})
}

// BuildGetLedgerXML generates the XML to fetch a specific ledger by name safely.
// Strips double quotes and control characters to prevent TDL syntax corruption.
func BuildGetLedgerXML(company, ledgerName string) (string, error) {
	cleanName := SanitizeTDLString(ledgerName)
	if cleanName == "" {
		return "", fmt.Errorf("ledger name must not be empty")
	}
	return executeTemplate("getLedger", getLedgerTemplate, map[string]string{
		"Company":    XMLEscapeText(company),
		"LedgerName": XMLEscapeText(cleanName),
	})
}

// BuildListStockItemsXML generates the XML for exporting inventory stock items.
func BuildListStockItemsXML(company, group string) (string, error) {
	return executeTemplate("listStockItems", listStockItemsTemplate, map[string]string{
		"Company": XMLEscapeText(company),
		"Group":   XMLEscapeText(group),
	})
}

// CleanDate normalizes common agent date formats (YYYYMMDD, YYYY-MM-DD, DD-MM-YYYY, DD/MM/YYYY,
// RFC3339 timestamps, "02 Jan 2006", or relative keywords like "today", "yesterday", "this_fy")
// into the YYYYMMDD format required by Tally.
func CleanDate(d string) string {
	return CleanDateWithNow(d, time.Now())
}

// CleanDateWithNow normalizes dates and relative date keywords against a reference time.
func CleanDateWithNow(d string, now time.Time) string {
	s := strings.TrimSpace(d)
	if s == "" {
		return ""
	}
	if len(s) == 8 && isDigitsOnly(s) {
		return s
	}

	switch strings.ToLower(strings.ReplaceAll(s, " ", "_")) {
	case "today":
		return now.Format("20060102")
	case "yesterday":
		return now.AddDate(0, 0, -1).Format("20060102")
	case "this_month", "month_start":
		return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).Format("20060102")
	case "month_end":
		first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
		return first.AddDate(0, 1, -1).Format("20060102")
	case "last_month":
		firstLast := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).AddDate(0, -1, 0)
		return firstLast.Format("20060102")
	case "this_fy", "fy_start":
		return CurrentFinancialYearStart(now)
	case "fy_end":
		return CurrentFinancialYearEnd(now)
	case "last_fy":
		prev := now.AddDate(-1, 0, 0)
		return CurrentFinancialYearStart(prev)
	}

	// Handle ISO-8601 timestamps like 2026-10-01T00:00:00Z
	if idx := strings.IndexByte(s, 'T'); idx == 10 {
		if t, err := time.Parse("2006-01-02", s[:10]); err == nil {
			return t.Format("20060102")
		}
	}

	layouts := []string{
		"2006-01-02",
		"2006/01/02",
		"02-01-2006",
		"02/01/2006",
		"2-1-2006",
		"2/1/2006",
		"02 Jan 2006",
		"2 Jan 2006",
		"02-Jan-2006",
		"2-Jan-2006",
		"Jan 02, 2006",
		"Jan 2, 2006",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Format("20060102")
		}
	}

	// Fallback: strip hyphens and slashes
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, "/", "")
	return s
}

// ResolveDateRange expands relative period keywords (e.g. "this_month", "last_month", "this_fy", "last_fy", "today", "yesterday", "last_7_days", "last_30_days")
// into explicit YYYYMMDD fromDate and toDate pairs.
func ResolveDateRange(fromDate, toDate string, now time.Time) (string, string) {
	fRaw := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(fromDate), " ", "_"))
	tRaw := strings.TrimSpace(toDate)

	if tRaw == "" {
		switch fRaw {
		case "today":
			d := now.Format("20060102")
			return d, d
		case "yesterday":
			d := now.AddDate(0, 0, -1).Format("20060102")
			return d, d
		case "this_month", "mtd":
			start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).Format("20060102")
			return start, now.Format("20060102")
		case "last_month":
			firstThis := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
			firstLast := firstThis.AddDate(0, -1, 0)
			lastDayLast := firstThis.AddDate(0, 0, -1)
			return firstLast.Format("20060102"), lastDayLast.Format("20060102")
		case "this_fy", "ytd":
			return CurrentFinancialYearStart(now), CurrentFinancialYearEnd(now)
		case "last_fy":
			prev := now.AddDate(-1, 0, 0)
			return CurrentFinancialYearStart(prev), CurrentFinancialYearEnd(prev)
		case "last_7_days", "last_7d":
			return now.AddDate(0, 0, -6).Format("20060102"), now.Format("20060102")
		case "last_30_days", "last_30d":
			return now.AddDate(0, 0, -29).Format("20060102"), now.Format("20060102")
		case "q1":
			fyYear := now.Year()
			if now.Month() < time.April {
				fyYear--
			}
			return fmt.Sprintf("%04d0401", fyYear), fmt.Sprintf("%04d0630", fyYear)
		case "q2":
			fyYear := now.Year()
			if now.Month() < time.April {
				fyYear--
			}
			return fmt.Sprintf("%04d0701", fyYear), fmt.Sprintf("%04d0930", fyYear)
		case "q3":
			fyYear := now.Year()
			if now.Month() < time.April {
				fyYear--
			}
			return fmt.Sprintf("%04d1001", fyYear), fmt.Sprintf("%04d1231", fyYear)
		case "q4":
			fyYear := now.Year()
			if now.Month() < time.April {
				fyYear--
			}
			return fmt.Sprintf("%04d0101", fyYear+1), fmt.Sprintf("%04d0331", fyYear+1)
		}
	}
	return CleanDateWithNow(fromDate, now), CleanDateWithNow(toDate, now)
}

// CurrentFinancialYearStart returns the YYYYMMDD start date (April 1st) of the Indian Financial Year for the given time.
// In India, the financial year runs from April 1 to March 31.
func CurrentFinancialYearStart(t time.Time) string {
	year := t.Year()
	if t.Month() < time.April {
		year--
	}
	return fmt.Sprintf("%04d0401", year)
}

// CurrentFinancialYearEnd returns the YYYYMMDD end date (March 31st) of the Indian Financial Year for the given time.
func CurrentFinancialYearEnd(t time.Time) string {
	year := t.Year()
	if t.Month() >= time.April {
		year++
	}
	return fmt.Sprintf("%04d0331", year)
}

// BuildLedgerStatementXML generates the XML for exporting vouchers for a specific ledger statement.
func BuildLedgerStatementXML(company, ledgerName, fromDate, toDate string) (string, error) {
	cleanName := SanitizeTDLString(ledgerName)
	if cleanName == "" {
		return "", fmt.Errorf("ledger name must not be empty")
	}
	data := map[string]any{
		"Company":    XMLEscapeText(company),
		"LedgerName": XMLEscapeText(cleanName),
		"FromDate":   CleanDate(fromDate),
		"ToDate":     CleanDate(toDate),
	}
	return executeTemplate("ledgerVouchers", ledgerVouchersTemplate, data)
}

// BuildListVouchersXML generates the XML for exporting vouchers with optional date and type filters.
func BuildListVouchersXML(company, voucherType, fromDate, toDate string) (string, error) {
	return BuildFilteredListVouchersXML(company, VoucherFilterOptions{
		VoucherType: voucherType,
		FromDate:    fromDate,
		ToDate:      toDate,
	})
}

// BuildFilteredListVouchersXML generates the XML for exporting vouchers scoped safely by date range and type.
// Multi-attribute searches (party, amount tolerance, narration, reference) are processed cleanly in Go memory
// to prevent brittle TDL formula compilation errors ("Bad formula") from crashing Tally.
// AllLedgerEntries.* is only fetched when filtering by a specific ledger leg or explicitly requested,
// keeping default list exports fast and TOON-tabular.
func BuildFilteredListVouchersXML(company string, opts VoucherFilterOptions) (string, error) {
	includeEntries := opts.IncludeEntries || strings.TrimSpace(opts.Ledger) != ""
	data := map[string]any{
		"Company":        XMLEscapeText(company),
		"VoucherType":    XMLEscapeText(opts.VoucherType),
		"FromDate":       CleanDate(opts.FromDate),
		"ToDate":         CleanDate(opts.ToDate),
		"IncludeEntries": includeEntries,
	}

	return executeTemplate("listVouchers", listVouchersTemplate, data)
}

// BuildGetVoucherXML generates the XML for exporting a single voucher drilldown safely.
// Validates types and strictly constructs TDL formulas to eliminate "Bad formula" crashes.
func BuildGetVoucherXML(company, masterID, voucherNumber, voucherType, date string) (string, error) {
	cleanMasterID := strings.TrimSpace(masterID)
	cleanVoucherNumber := SanitizeTDLString(voucherNumber)
	cleanVoucherType := SanitizeTDLString(voucherType)

	var formula string
	if cleanMasterID != "" {
		// Strict validation: MasterID in Tally is numeric. Passing non-digits into $MasterId = ...
		// causes Tally's C++ core to fail compilation and terminate with "Can not understand, bad formula".
		if isDigitsOnly(cleanMasterID) {
			formula = fmt.Sprintf("$MasterId = %s", cleanMasterID)
		} else if isUUID(cleanMasterID) {
			formula = fmt.Sprintf("$Guid = %q", cleanMasterID)
		} else {
			return "", fmt.Errorf("invalid master_id %q: must contain only digits or valid GUID to prevent Tally 'Bad formula' crashes", masterID)
		}
	} else if cleanVoucherNumber != "" {
		formula = fmt.Sprintf("$VoucherNumber = %q", cleanVoucherNumber)
		if cleanVoucherType != "" {
			formula += fmt.Sprintf(" AND $VoucherTypeName = %q", cleanVoucherType)
		}
	} else {
		return "", fmt.Errorf("either master_id or voucher_number must be provided to fetch a voucher")
	}

	return executeTemplate("getVoucher", getVoucherTemplate, map[string]string{
		"Company":              XMLEscapeText(company),
		"Date":                 CleanDate(date),
		"VoucherFilterFormula": XMLEscapeText(formula),
	})
}

// BuildTrialBalanceXML generates the XML for exporting Trial Balance.
func BuildTrialBalanceXML(company, fromDate, toDate string) (string, error) {
	return executeTemplate("trialBalance", trialBalanceTemplate, map[string]string{
		"Company":  XMLEscapeText(company),
		"FromDate": CleanDate(fromDate),
		"ToDate":   CleanDate(toDate),
	})
}

// BuildCreateLedgerXML generates the XML for creating a new ledger in Tally.
func BuildCreateLedgerXML(company, name, parent string, openingBalance float64) (string, error) {
	opts := LedgerWriteOptions{
		Company:        company,
		Name:           name,
		Parent:         parent,
		OpeningBalance: &openingBalance,
	}
	return BuildCreateLedgerXMLWithOptions(opts)
}

// BuildCreateLedgerXMLWithOptions generates the XML for creating a new ledger with full GST/address/bill-wise fields.
func BuildCreateLedgerXMLWithOptions(opts LedgerWriteOptions) (string, error) {
	if strings.TrimSpace(opts.Name) == "" {
		return "", fmt.Errorf("ledger name cannot be empty")
	}
	if strings.TrimSpace(opts.Parent) == "" {
		return "", fmt.Errorf("parent group cannot be empty")
	}
	return buildLedgerMutationXML("Create", opts)
}

// BuildUpdateLedgerXML generates the XML for altering or renaming an existing ledger in Tally.
func BuildUpdateLedgerXML(opts LedgerWriteOptions) (string, error) {
	if strings.TrimSpace(opts.Name) == "" {
		return "", fmt.Errorf("ledger name cannot be empty")
	}
	return buildLedgerMutationXML("Alter", opts)
}

// BuildDeleteLedgerXML generates the XML for deleting an empty, unused ledger in Tally.
func BuildDeleteLedgerXML(company, name string) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("ledger name cannot be empty")
	}
	return buildLedgerMutationXML("Delete", LedgerWriteOptions{
		Company: company,
		Name:    name,
	})
}

func buildLedgerMutationXML(action string, opts LedgerWriteOptions) (string, error) {
	targetName := strings.TrimSpace(stripIllegalControlChars(opts.Name))
	if targetName == "" {
		return "", fmt.Errorf("ledger name cannot be empty")
	}
	newName := strings.TrimSpace(stripIllegalControlChars(opts.NewName))
	if newName == "" {
		newName = targetName
	}

	var gstinVal string
	hasGSTIN := false
	if opts.GSTIN != nil {
		cleaned, err := ValidateGSTIN(*opts.GSTIN)
		if err != nil {
			return "", err
		}
		gstinVal = cleaned
		hasGSTIN = true
	}

	var gstRegType string
	hasGSTRegType := false
	if opts.GSTRegistrationType != nil {
		gstRegType = strings.TrimSpace(*opts.GSTRegistrationType)
		hasGSTRegType = gstRegType != ""
	}
	if hasGSTIN && gstinVal != "" && !hasGSTRegType {
		gstRegType = "Regular"
		hasGSTRegType = true
	}

	var stateVal string
	hasState := false
	if opts.State != nil {
		stateVal = strings.TrimSpace(*opts.State)
		hasState = true
	}

	var countryVal string
	hasCountry := false
	if opts.Country != nil {
		countryVal = strings.TrimSpace(*opts.Country)
		hasCountry = true
	}

	var panVal string
	hasPAN := false
	if opts.PAN != nil {
		panVal = strings.ToUpper(strings.TrimSpace(*opts.PAN))
		hasPAN = true
	}

	var creditPeriodVal string
	hasCreditPeriod := false
	if opts.CreditPeriod != nil {
		creditPeriodVal = strings.TrimSpace(*opts.CreditPeriod)
		hasCreditPeriod = true
	}

	escapedAddr := make([]string, 0, len(opts.Address))
	for _, line := range opts.Address {
		if trimmed := XMLEscapeValue(line); trimmed != "" {
			escapedAddr = append(escapedAddr, trimmed)
		}
	}

	type xmlOpeningBill struct {
		Name     string
		BillType string
		Amount   float64
	}
	if opts.OpeningBalance != nil && (math.IsNaN(*opts.OpeningBalance) || math.IsInf(*opts.OpeningBalance, 0)) {
		return "", fmt.Errorf("opening_balance must be a finite number")
	}
	escapedBills := make([]xmlOpeningBill, 0, len(opts.OpeningBills))
	for i, b := range opts.OpeningBills {
		if math.IsNaN(b.Amount) || math.IsInf(b.Amount, 0) {
			return "", fmt.Errorf("opening_bills[%d] amount must be a finite number", i)
		}
		escapedBills = append(escapedBills, xmlOpeningBill{
			Name:     XMLEscapeValue(b.Name),
			BillType: XMLEscapeValue(b.BillType),
			Amount:   round2(b.Amount),
		})
	}

	data := map[string]any{
		"Action":              XMLEscapeAttr(action),
		"Company":             XMLEscapeValue(opts.Company),
		"TargetNameAttr":      XMLEscapeAttr(targetName),
		"NewName":             XMLEscapeValue(newName),
		"Parent":              XMLEscapeValue(opts.Parent),
		"HasOpeningBalance":   opts.OpeningBalance != nil,
		"OpeningBalance":      0.0,
		"HasState":            hasState,
		"State":               XMLEscapeValue(stateVal),
		"HasCountry":          hasCountry,
		"Country":             XMLEscapeValue(countryVal),
		"HasPAN":              hasPAN,
		"PAN":                 XMLEscapeValue(panVal),
		"HasGSTIN":            hasGSTIN,
		"GSTIN":               XMLEscapeValue(gstinVal),
		"HasGSTRegType":       hasGSTRegType,
		"GSTRegistrationType": XMLEscapeValue(gstRegType),
		"HasBillWise":         opts.MaintainBillByBill != nil,
		"MaintainBillByBill":  opts.MaintainBillByBill != nil && *opts.MaintainBillByBill,
		"HasCreditPeriod":     hasCreditPeriod,
		"CreditPeriod":        XMLEscapeValue(creditPeriodVal),
		"HasAddress":          opts.HasAddress,
		"Address":             escapedAddr,
		"ReplaceOpeningBills": opts.ReplaceOpeningBills,
		"OpeningBills":        escapedBills,
	}
	if opts.OpeningBalance != nil {
		data["OpeningBalance"] = round2(*opts.OpeningBalance)
	}

	return executeTemplate("mutateLedger", mutateLedgerTemplate, data)
}

const voucherBodyTemplate = `        <TALLYMESSAGE xmlns:UDF="TallyUDF">
          <VOUCHER VCHTYPE="{{.VoucherTypeAttr}}" ACTION="{{.Action}}" OBJVIEW="{{.ObjView}}">
            {{if .MasterID}}<MASTERID>{{.MasterID}}</MASTERID>{{end}}
            <DATE>{{.Date}}</DATE>
            <VOUCHERTYPENAME>{{.VoucherType}}</VOUCHERTYPENAME>
            {{if .VoucherNumber}}<VOUCHERNUMBER>{{.VoucherNumber}}</VOUCHERNUMBER>{{end}}
            {{if .Reference}}<REFERENCE>{{.Reference}}</REFERENCE>{{end}}
            {{if .PartyLedger}}<PARTYLEDGERNAME>{{.PartyLedger}}</PARTYLEDGERNAME>{{end}}
            {{if .Narration}}<NARRATION>{{.Narration}}</NARRATION>{{end}}
            {{if .IsCancelled}}<ISCANCELLED>Yes</ISCANCELLED>{{end}}
            {{range .Entries}}
            <ALLLEDGERENTRIES.LIST>
              <LEDGERNAME>{{.LedgerName}}</LEDGERNAME>
              <ISDEEMEDPOSITIVE>{{.IsDeemedPositive}}</ISDEEMEDPOSITIVE>
              <AMOUNT>{{printf "%.2f" .Amount}}</AMOUNT>
              {{range .BillAllocations}}
              <BILLALLOCATIONS.LIST>
                <NAME>{{.Name}}</NAME>
                <BILLTYPE>{{.BillType}}</BILLTYPE>
                <AMOUNT>{{printf "%.2f" .Amount}}</AMOUNT>
              </BILLALLOCATIONS.LIST>
              {{end}}
              {{range .BankAllocations}}
              <BANKALLOCATIONS.LIST>
                {{if .PaymentFavouring}}<PAYMENTFAVOURING>{{.PaymentFavouring}}</PAYMENTFAVOURING>{{end}}
                {{if .TransactionType}}<TRANSACTIONTYPE>{{.TransactionType}}</TRANSACTIONTYPE>{{end}}
                {{if .InstrumentNumber}}<INSTRUMENTNUMBER>{{.InstrumentNumber}}</INSTRUMENTNUMBER>{{end}}
                {{if .InstrumentDate}}<INSTRUMENTDATE>{{.InstrumentDate}}</INSTRUMENTDATE>{{end}}
                {{if .BankersDate}}<BANKERSDATE>{{.BankersDate}}</BANKERSDATE>{{end}}
                {{if ne .Amount 0.0}}<AMOUNT>{{printf "%.2f" .Amount}}</AMOUNT>{{end}}
              </BANKALLOCATIONS.LIST>
              {{end}}
              {{range .CategoryAllocations}}
              <CATEGORYALLOCATIONS.LIST>
                <CATEGORY>{{.Category}}</CATEGORY>
                {{if .IsDeemedPositive}}<ISDEEMEDPOSITIVE>{{.IsDeemedPositive}}</ISDEEMEDPOSITIVE>{{end}}
                {{range .CostCentreAllocations}}
                <COSTCENTREALLOCATIONS.LIST>
                  <NAME>{{.Name}}</NAME>
                  <AMOUNT>{{printf "%.2f" .Amount}}</AMOUNT>
                </COSTCENTREALLOCATIONS.LIST>
                {{end}}
              </CATEGORYALLOCATIONS.LIST>
              {{end}}
            </ALLLEDGERENTRIES.LIST>
            {{end}}
            {{range .InventoryEntries}}
            <ALLINVENTORYENTRIES.LIST>
              <STOCKITEMNAME>{{.StockItemName}}</STOCKITEMNAME>
              <ISDEEMEDPOSITIVE>{{.IsDeemedPositive}}</ISDEEMEDPOSITIVE>
              {{if .Rate}}<RATE>{{.Rate}}</RATE>{{end}}
              <AMOUNT>{{printf "%.2f" .Amount}}</AMOUNT>
              {{if .ActualQty}}<ACTUALQTY>{{.ActualQty}}</ACTUALQTY>{{end}}
              {{if .BilledQty}}<BILLEDQTY>{{.BilledQty}}</BILLEDQTY>{{end}}
              {{if .BatchAllocations}}
              {{range .BatchAllocations}}
              <BATCHALLOCATIONS.LIST>
                {{if .GodownName}}<GODOWNNAME>{{.GodownName}}</GODOWNNAME>{{end}}
                {{if .BatchName}}<BATCHNAME>{{.BatchName}}</BATCHNAME>{{end}}
                <AMOUNT>{{printf "%.2f" .Amount}}</AMOUNT>
                {{if .ActualQty}}<ACTUALQTY>{{.ActualQty}}</ACTUALQTY>{{end}}
                {{if .BilledQty}}<BILLEDQTY>{{.BilledQty}}</BILLEDQTY>{{end}}
              </BATCHALLOCATIONS.LIST>
              {{end}}
              {{else if or .GodownName .BatchName}}
              <BATCHALLOCATIONS.LIST>
                {{if .GodownName}}<GODOWNNAME>{{.GodownName}}</GODOWNNAME>{{end}}
                {{if .BatchName}}<BATCHNAME>{{.BatchName}}</BATCHNAME>{{end}}
                <AMOUNT>{{printf "%.2f" .Amount}}</AMOUNT>
                {{if .ActualQty}}<ACTUALQTY>{{.ActualQty}}</ACTUALQTY>{{end}}
                {{if .BilledQty}}<BILLEDQTY>{{.BilledQty}}</BILLEDQTY>{{end}}
              </BATCHALLOCATIONS.LIST>
              {{end}}
            </ALLINVENTORYENTRIES.LIST>
            {{end}}
          </VOUCHER>
        </TALLYMESSAGE>`

const createVoucherTemplate = `<ENVELOPE>
  <HEADER>
    <TALLYREQUEST>Import Data</TALLYREQUEST>
  </HEADER>
  <BODY>
    <IMPORTDATA>
      <REQUESTDESC>
        <REPORTNAME>Vouchers</REPORTNAME>
        <STATICVARIABLES>
          {{if .Company}}<SVCURRENTCOMPANY>{{.Company}}</SVCURRENTCOMPANY>{{end}}
        </STATICVARIABLES>
      </REQUESTDESC>
      <REQUESTDATA>
` + voucherBodyTemplate + `
      </REQUESTDATA>
    </IMPORTDATA>
  </BODY>
</ENVELOPE>`

const batchVouchersTemplate = `<ENVELOPE>
  <HEADER>
    <TALLYREQUEST>Import Data</TALLYREQUEST>
  </HEADER>
  <BODY>
    <IMPORTDATA>
      <REQUESTDESC>
        <REPORTNAME>Vouchers</REPORTNAME>
        <STATICVARIABLES>
          {{if .Company}}<SVCURRENTCOMPANY>{{.Company}}</SVCURRENTCOMPANY>{{end}}
        </STATICVARIABLES>
      </REQUESTDESC>
      <REQUESTDATA>
{{range .Vouchers}}` + voucherBodyTemplate + `
{{end}}
      </REQUESTDATA>
    </IMPORTDATA>
  </BODY>
</ENVELOPE>`

// BuildCreateVoucherXML generates the XML import envelope for creating a voucher in Tally.
func BuildCreateVoucherXML(company, voucherType, date, voucherNumber, reference, partyLedger, narration string, entries []VoucherEntryInput, inventoryEntries []InventoryEntryInput) (string, error) {
	return buildVoucherActionXML(company, "Create", "", voucherType, date, voucherNumber, reference, partyLedger, narration, false, entries, inventoryEntries)
}

// BuildAlterVoucherXML generates the XML import envelope for altering or cancelling an existing voucher in Tally.
func BuildAlterVoucherXML(company, action, masterID, voucherType, date, voucherNumber, reference, partyLedger, narration string, isCancelled bool, entries []VoucherEntryInput, inventoryEntries []InventoryEntryInput) (string, error) {
	return buildVoucherActionXML(company, action, masterID, voucherType, date, voucherNumber, reference, partyLedger, narration, isCancelled, entries, inventoryEntries)
}

// VoucherActionSpec describes a single voucher Create/Alter/Delete action for single or batch XML generation.
type VoucherActionSpec struct {
	Action           string
	MasterID         string
	VoucherType      string
	Date             string
	VoucherNumber    string
	Reference        string
	PartyLedger      string
	Narration        string
	IsCancelled      bool
	Entries          []VoucherEntryInput
	InventoryEntries []InventoryEntryInput
}

func buildVoucherTemplateData(spec VoucherActionSpec) (map[string]any, error) {
	cleanType := SanitizeTDLString(spec.VoucherType)
	if cleanType == "" {
		return nil, fmt.Errorf("voucher_type cannot be empty")
	}
	cleanDate := CleanDate(spec.Date)
	if cleanDate == "" {
		return nil, fmt.Errorf("date cannot be empty")
	}
	if !spec.IsCancelled && !strings.EqualFold(strings.TrimSpace(spec.Action), "Delete") && len(spec.Entries) < 2 {
		return nil, fmt.Errorf("at least 2 ledger entries are required")
	}

	type xmlBill struct {
		Name     string
		BillType string
		Amount   float64
	}
	type xmlBank struct {
		PaymentFavouring string
		TransactionType  string
		InstrumentNumber string
		InstrumentDate   string
		BankersDate      string
		Amount           float64
	}
	type xmlCostCentre struct {
		Name   string
		Amount float64
	}
	type xmlCategory struct {
		Category              string
		IsDeemedPositive      string
		CostCentreAllocations []xmlCostCentre
	}
	type xmlEntry struct {
		LedgerName          string
		IsDeemedPositive    string
		Amount              float64
		BillAllocations     []xmlBill
		BankAllocations     []xmlBank
		CategoryAllocations []xmlCategory
	}
	escapedEntries := make([]xmlEntry, 0, len(spec.Entries))
	for _, e := range spec.Entries {
		var bills []xmlBill
		for _, b := range e.BillAllocations {
			bName := strings.TrimSpace(b.Name)
			if bName == "" {
				bName = strings.TrimSpace(b.BillName)
			}
			bills = append(bills, xmlBill{
				Name:     XMLEscapeValue(bName),
				BillType: XMLEscapeValue(b.BillType),
				Amount:   b.Amount,
			})
		}
		var banks []xmlBank
		for _, bk := range e.BankAllocations {
			banks = append(banks, xmlBank{
				PaymentFavouring: XMLEscapeValue(bk.PaymentFavouring),
				TransactionType:  XMLEscapeValue(bk.TransactionType),
				InstrumentNumber: XMLEscapeValue(bk.InstrumentNumber),
				InstrumentDate:   XMLEscapeValue(bk.InstrumentDate),
				BankersDate:      XMLEscapeValue(bk.BankersDate),
				Amount:           bk.Amount,
			})
		}
		var cats []xmlCategory
		for _, cat := range e.CategoryAllocations {
			var centres []xmlCostCentre
			for _, cc := range cat.CostCentreAllocations {
				centres = append(centres, xmlCostCentre{
					Name:   XMLEscapeValue(cc.Name),
					Amount: cc.Amount,
				})
			}
			cats = append(cats, xmlCategory{
				Category:              XMLEscapeValue(cat.Category),
				IsDeemedPositive:      cat.IsDeemedPositive,
				CostCentreAllocations: centres,
			})
		}
		escapedEntries = append(escapedEntries, xmlEntry{
			LedgerName:          XMLEscapeValue(e.LedgerName),
			IsDeemedPositive:    e.IsDeemedPositive,
			Amount:              e.Amount,
			BillAllocations:     bills,
			BankAllocations:     banks,
			CategoryAllocations: cats,
		})
	}

	type xmlBatch struct {
		GodownName string
		BatchName  string
		Amount     float64
		ActualQty  string
		BilledQty  string
	}
	type xmlInv struct {
		StockItemName    string
		IsDeemedPositive string
		Rate             string
		BilledQty        string
		ActualQty        string
		Amount           float64
		GodownName       string
		BatchName        string
		BatchAllocations []xmlBatch
	}
	escapedInv := make([]xmlInv, 0, len(spec.InventoryEntries))
	for _, inv := range spec.InventoryEntries {
		var batches []xmlBatch
		for _, b := range inv.BatchAllocations {
			batches = append(batches, xmlBatch{
				GodownName: XMLEscapeValue(b.GodownName),
				BatchName:  XMLEscapeValue(b.BatchName),
				Amount:     b.Amount,
				ActualQty:  XMLEscapeValue(b.ActualQty),
				BilledQty:  XMLEscapeValue(b.BilledQty),
			})
		}
		escapedInv = append(escapedInv, xmlInv{
			StockItemName:    XMLEscapeValue(inv.StockItemName),
			IsDeemedPositive: inv.IsDeemedPositive,
			Rate:             XMLEscapeValue(inv.Rate),
			BilledQty:        XMLEscapeValue(inv.BilledQty),
			ActualQty:        XMLEscapeValue(inv.ActualQty),
			Amount:           inv.Amount,
			GodownName:       XMLEscapeValue(inv.GodownName),
			BatchName:        XMLEscapeValue(inv.BatchName),
			BatchAllocations: batches,
		})
	}

	objView := "Accounting Voucher View"
	if len(escapedInv) > 0 {
		objView = "Invoice Voucher View"
	}

	return map[string]any{
		"Action":           XMLEscapeAttr(spec.Action),
		"MasterID":         XMLEscapeValue(SanitizeTDLString(spec.MasterID)),
		"VoucherTypeAttr":  XMLEscapeAttr(cleanType),
		"VoucherType":      XMLEscapeValue(cleanType),
		"ObjView":          objView,
		"Date":             cleanDate,
		"VoucherNumber":    XMLEscapeValue(spec.VoucherNumber),
		"Reference":        XMLEscapeValue(spec.Reference),
		"PartyLedger":      XMLEscapeValue(spec.PartyLedger),
		"Narration":        XMLEscapeValue(spec.Narration),
		"IsCancelled":      spec.IsCancelled,
		"Entries":          escapedEntries,
		"InventoryEntries": escapedInv,
	}, nil
}

func buildVoucherActionXML(company, action, masterID, voucherType, date, voucherNumber, reference, partyLedger, narration string, isCancelled bool, entries []VoucherEntryInput, inventoryEntries []InventoryEntryInput) (string, error) {
	data, err := buildVoucherTemplateData(VoucherActionSpec{
		Action:           action,
		MasterID:         masterID,
		VoucherType:      voucherType,
		Date:             date,
		VoucherNumber:    voucherNumber,
		Reference:        reference,
		PartyLedger:      partyLedger,
		Narration:        narration,
		IsCancelled:      isCancelled,
		Entries:          entries,
		InventoryEntries: inventoryEntries,
	})
	if err != nil {
		return "", err
	}
	data["Company"] = XMLEscapeValue(company)
	return executeTemplate("createVoucher", createVoucherTemplate, data)
}

// BuildBatchVouchersXML generates a single Import Data XML envelope containing multiple TALLYMESSAGE voucher blocks.
func BuildBatchVouchersXML(company string, specs []VoucherActionSpec) (string, error) {
	if len(specs) == 0 {
		return "", fmt.Errorf("at least one voucher is required for batch XML")
	}
	vouchersData := make([]map[string]any, 0, len(specs))
	for i, s := range specs {
		d, err := buildVoucherTemplateData(s)
		if err != nil {
			return "", fmt.Errorf("voucher[%d]: %w", i, err)
		}
		vouchersData = append(vouchersData, d)
	}
	return executeTemplate("batchVouchers", batchVouchersTemplate, map[string]any{
		"Company":  XMLEscapeValue(company),
		"Vouchers": vouchersData,
	})
}

const createStockItemTemplate = `<ENVELOPE>
  <HEADER>
    <TALLYREQUEST>Import Data</TALLYREQUEST>
  </HEADER>
  <BODY>
    <IMPORTDATA>
      <REQUESTDESC>
        <REPORTNAME>All Masters</REPORTNAME>
        <STATICVARIABLES>
          {{if .Company}}<SVCURRENTCOMPANY>{{.Company}}</SVCURRENTCOMPANY>{{end}}
        </STATICVARIABLES>
      </REQUESTDESC>
      <REQUESTDATA>
        <TALLYMESSAGE xmlns:UDF="TallyUDF">
          <STOCKITEM NAME="{{.NameAttr}}" ACTION="Create">
            <NAME>{{.Name}}</NAME>
            {{if .Parent}}<PARENT>{{.Parent}}</PARENT>{{end}}
            <BASEUNITS>{{.Unit}}</BASEUNITS>
            {{if .HSNCode}}<HSNCODE>{{.HSNCode}}</HSNCODE>{{end}}
            {{if gt .GSTRate 0.0}}
            <GSTAPPLICABLE>Applicable</GSTAPPLICABLE>
            <GSTDETAILS.LIST>
              <APPLICABILITY>Applicable</APPLICABILITY>
              <STATEWISEDETAILS.LIST>
                <STATENAME>Any</STATENAME>
                <RATEDETAILS.LIST>
                  <GSTRATEDUTYHEAD>Integrated Tax</GSTRATEDUTYHEAD>
                  <GSTRATE>{{printf "%.2f" .GSTRate}}</GSTRATE>
                </RATEDETAILS.LIST>
              </STATEWISEDETAILS.LIST>
            </GSTDETAILS.LIST>
            {{end}}
            {{if .OpeningQty}}<OPENINGBALANCE>{{.OpeningQty}}</OPENINGBALANCE>{{end}}
            {{if .OpeningRate}}<OPENINGRATE>{{.OpeningRate}}</OPENINGRATE>{{end}}
            {{if ne .OpeningValue 0.0}}<OPENINGVALUE>{{printf "%.2f" .OpeningValue}}</OPENINGVALUE>{{end}}
          </STOCKITEM>
        </TALLYMESSAGE>
      </REQUESTDATA>
    </IMPORTDATA>
  </BODY>
</ENVELOPE>`

// BuildCreateStockItemXML generates the XML import envelope for creating a stock item master in Tally.
func BuildCreateStockItemXML(company, name, parent, unit, hsnCode string, gstRate float64, openingQty, openingRate string, openingValue float64) (string, error) {
	cleanName := SanitizeTDLString(name)
	if cleanName == "" {
		return "", fmt.Errorf("stock item name cannot be empty")
	}
	cleanUnit := SanitizeTDLString(unit)
	if cleanUnit == "" {
		return "", fmt.Errorf("unit cannot be empty")
	}
	return executeTemplate("createStockItem", createStockItemTemplate, map[string]any{
		"Company":      XMLEscapeText(company),
		"NameAttr":     XMLEscapeAttr(cleanName),
		"Name":         XMLEscapeText(cleanName),
		"Parent":       XMLEscapeText(SanitizeTDLString(parent)),
		"Unit":         XMLEscapeText(cleanUnit),
		"HSNCode":      XMLEscapeText(SanitizeTDLString(hsnCode)),
		"GSTRate":      gstRate,
		"OpeningQty":   XMLEscapeText(SanitizeTDLString(openingQty)),
		"OpeningRate":  XMLEscapeText(SanitizeTDLString(openingRate)),
		"OpeningValue": openingValue,
	})
}

// BuildProfitAndLossXML generates the XML for exporting the Profit and Loss statement.
func BuildProfitAndLossXML(company, fromDate, toDate string) (string, error) {
	return BuildProfitAndLossXMLWithOptions(company, fromDate, toDate, true)
}

// BuildProfitAndLossXMLWithOptions generates Profit & Loss XML with configurable explosion.
func BuildProfitAndLossXMLWithOptions(company, fromDate, toDate string, explode bool) (string, error) {
	return executeTemplate("profitAndLoss", profitAndLossTemplate, map[string]any{
		"Company":  XMLEscapeText(company),
		"FromDate": CleanDate(fromDate),
		"ToDate":   CleanDate(toDate),
		"Explode":  explode,
	})
}

// BuildBalanceSheetXML generates the XML for exporting the Balance Sheet statement.
func BuildBalanceSheetXML(company, asOnDate, fromDate string) (string, error) {
	return BuildBalanceSheetXMLWithOptions(company, asOnDate, fromDate, true)
}

// BuildBalanceSheetXMLWithOptions generates Balance Sheet XML with configurable explosion.
func BuildBalanceSheetXMLWithOptions(company, asOnDate, fromDate string, explode bool) (string, error) {
	return executeTemplate("balanceSheet", balanceSheetTemplate, map[string]any{
		"Company":  XMLEscapeText(company),
		"AsOnDate": CleanDate(asOnDate),
		"FromDate": CleanDate(fromDate),
		"Explode":  explode,
	})
}

// BuildBillsReceivableXML generates the XML for exporting the Bills Receivable report.
func BuildBillsReceivableXML(company, party, fromDate, toDate string) (string, error) {
	return BuildBillsReceivableXMLWithOptions(company, party, fromDate, toDate, true)
}

// BuildBillsReceivableXMLWithOptions generates Bills Receivable XML with configurable explosion.
func BuildBillsReceivableXMLWithOptions(company, party, fromDate, toDate string, explode bool) (string, error) {
	return executeTemplate("billsReceivable", billsReceivableTemplate, map[string]any{
		"Company":  XMLEscapeText(company),
		"Party":    XMLEscapeText(SanitizeTDLString(party)),
		"FromDate": CleanDate(fromDate),
		"ToDate":   CleanDate(toDate),
		"Explode":  explode,
	})
}

// BuildBillsPayableXML generates the XML for exporting the Bills Payable report.
func BuildBillsPayableXML(company, party, fromDate, toDate string) (string, error) {
	return BuildBillsPayableXMLWithOptions(company, party, fromDate, toDate, true)
}

// BuildBillsPayableXMLWithOptions generates Bills Payable XML with configurable explosion.
func BuildBillsPayableXMLWithOptions(company, party, fromDate, toDate string, explode bool) (string, error) {
	return executeTemplate("billsPayable", billsPayableTemplate, map[string]any{
		"Company":  XMLEscapeText(company),
		"Party":    XMLEscapeText(SanitizeTDLString(party)),
		"FromDate": CleanDate(fromDate),
		"ToDate":   CleanDate(toDate),
		"Explode":  explode,
	})
}

// BuildDayBookXML generates the XML for exporting the Day Book report.
func BuildDayBookXML(company, date string) (string, error) {
	return BuildDayBookXMLWithOptions(company, date, true)
}

// BuildDayBookXMLWithOptions generates Day Book XML with configurable explosion.
func BuildDayBookXMLWithOptions(company, date string, explode bool) (string, error) {
	return executeTemplate("dayBook", dayBookTemplate, map[string]any{
		"Company": XMLEscapeText(company),
		"Date":    CleanDate(date),
		"Explode": explode,
	})
}

// NormalizeReportID standardizes user/agent report names into Tally's expected ID.
func NormalizeReportID(reportType string) string {
	lower := strings.ToLower(strings.TrimSpace(reportType))
	switch lower {
	case "balance sheet", "balancesheet", "bs":
		return "Balance Sheet"
	case "profit and loss", "profit & loss", "p&l", "pl", "profitandloss":
		return "Profit and Loss"
	case "day book", "daybook", "db":
		return "Day Book"
	case "trial balance", "trialbalance", "tb":
		return "Trial Balance"
	case "bills receivable", "receivable", "receivables", "outstanding receivables", "outstanding_receivables":
		return "Bills Receivable"
	case "bills payable", "payable", "payables", "outstanding payables", "outstanding_payables":
		return "Bills Payable"
	case "stock summary", "stocksummary", "inventory":
		return "Stock Summary"
	case "voucher", "invoice", "voucher printing", "sales invoice", "bill":
		return "Voucher"
	default:
		if strings.TrimSpace(reportType) != "" {
			return strings.TrimSpace(reportType)
		}
		return "Balance Sheet"
	}
}

// BuildExportPDFXML generates the XML telling Tally to export a report or voucher directly to a PDF file on disk.
func BuildExportPDFXML(company, reportID, exportLocation, printFileName, fromDate, toDate, date, party, voucherNo, voucherType string) (string, error) {
	return BuildExportPDFXMLWithMasterID(company, reportID, exportLocation, printFileName, fromDate, toDate, date, party, voucherNo, voucherType, "")
}

// BuildExportPDFXMLWithMasterID generates the PDF export XML with optional MasterID support.
func BuildExportPDFXMLWithMasterID(company, reportID, exportLocation, printFileName, fromDate, toDate, date, party, voucherNo, voucherType, masterID string) (string, error) {
	cleanMasterID := strings.TrimSpace(masterID)
	if cleanMasterID != "" && !isDigitsOnly(cleanMasterID) {
		cleanMasterID = ""
	}
	return executeTemplate("exportPDF", exportPDFTemplate, map[string]string{
		"Company":        XMLEscapeText(company),
		"ReportID":       NormalizeReportID(reportID),
		"ExportLocation": XMLEscapeText(strings.TrimSpace(exportLocation)),
		"PrintFileName":  XMLEscapeText(strings.TrimSpace(printFileName)),
		"FromDate":       CleanDate(fromDate),
		"ToDate":         CleanDate(toDate),
		"Date":           CleanDate(date),
		"Party":          XMLEscapeText(SanitizeTDLString(party)),
		"MasterID":       cleanMasterID,
		"VoucherNo":      XMLEscapeText(SanitizeTDLString(voucherNo)),
		"VoucherType":    XMLEscapeText(SanitizeTDLString(voucherType)),
	})
}
