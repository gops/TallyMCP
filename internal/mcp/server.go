package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"tally-mcp/internal/auth"
	"tally-mcp/internal/config"
	"tally-mcp/internal/mdns"
	"tally-mcp/internal/relay"
	"tally-mcp/internal/tally"
	"tally-mcp/internal/updater"
)

// Server coordinates the MCP server, tools, and transports.
type Server struct {
	cfg             *config.Config
	tallyClient     *tally.Client
	mcpServer       *server.MCPServer
	handlers        *ToolHandlers
	version         string
	activePort      int
	updaterStatusFn func() updater.AutoStatus
	relayStatusFn   func() relay.StatusSnapshot
	mdnsStatusFn    func() mdns.Status
	mu              sync.Mutex
}

// SetUpdaterStatusProvider wires live auto-updater status into MCP tools, resources, and /health.
func (s *Server) SetUpdaterStatusProvider(fn func() updater.AutoStatus) {
	s.mu.Lock()
	s.updaterStatusFn = fn
	s.mu.Unlock()
	if s.handlers != nil {
		s.handlers.SetUpdaterStatusProvider(fn)
	}
}

func (s *Server) getUpdaterStatus() *updater.AutoStatus {
	s.mu.Lock()
	fn := s.updaterStatusFn
	s.mu.Unlock()
	if fn == nil {
		return nil
	}
	st := fn()
	return &st
}

// SetRelayStatusProvider wires live 1erp.work relay status into /health and the web dashboard.
func (s *Server) SetRelayStatusProvider(fn func() relay.StatusSnapshot) {
	s.mu.Lock()
	s.relayStatusFn = fn
	s.mu.Unlock()
}

func (s *Server) getRelayStatus() *relay.StatusSnapshot {
	s.mu.Lock()
	fn := s.relayStatusFn
	s.mu.Unlock()
	if fn == nil {
		return nil
	}
	st := fn()
	return &st
}

// SetMDNSStatusProvider wires live mDNS / ZeroConf advertisement status into /health.
func (s *Server) SetMDNSStatusProvider(fn func() mdns.Status) {
	s.mu.Lock()
	s.mdnsStatusFn = fn
	s.mu.Unlock()
}

func (s *Server) getMDNSStatus() mdns.Status {
	s.mu.Lock()
	fn := s.mdnsStatusFn
	s.mu.Unlock()
	if fn == nil {
		return mdns.Status{
			Enabled: false,
			Service: mdns.ServiceType,
			Domain:  mdns.Domain,
		}
	}
	return fn()
}

// ActivePort returns the currently bound network port.
func (s *Server) ActivePort() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activePort
}

// ServeRelayMCP dispatches a single JSON-RPC MCP message received from the 1erp.work relay.
// Unless allowWrites is true, mutating operations are blocked via read-only context enforcement.
func (s *Server) ServeRelayMCP(ctx context.Context, rawJSON []byte, allowWrites bool) []byte {
	if !allowWrites {
		ctx = WithReadOnlyContext(ctx)
	}
	resp := s.mcpServer.HandleMessage(ctx, json.RawMessage(rawJSON))
	if resp == nil {
		return nil
	}
	b, err := json.Marshal(resp)
	if err != nil {
		return nil
	}
	return b
}

const mcpServerInstructions = `TallyMCP connects to Tally ERP 9 / TallyPrime (responses use compact TOON format by default).
- Priority: Error-free, bug-free, and token-efficient execution. Never guess names or numbers; verify with tools and keep payloads compact (summary_only=true, fields='...').
- Skip tally_status/tally_list_companies warmup; call domain tools directly (or read tally://context).
- Tally sign convention: negative (-) = Debit (assets/receivables/expenses), positive (+) = Credit (liabilities/payables/income).
- Fast 1-call shortcuts: tally_get_financial_summary (+ compare_to), tally_get_party_overview, tally_get_ledger(names="A,B,C"), tally_get_gst_summary, tally_get_bank_recon, tally_get_sales_analytics, tally_list_vouchers(aggregate_only=true), tally_get_outstandings.
- Safe writes: Always dry-run tally_create_voucher with preview=true (default) before posting with preview=false.
- Dates accept YYYYMMDD, YYYY-MM-DD, DD-MM-YYYY, or keywords: today, yesterday, this_month, last_month, this_fy, last_fy, last_7d, last_30d, q1, q2, q3, q4.`

// NewServer initializes a new MCP Server with all tools registered.
func NewServer(cfg *config.Config, tallyClient *tally.Client, version string) *Server {
	handlers := NewToolHandlers(tallyClient, version, cfg.Updater.GitHubRepo, cfg.Server.PayloadFormat)
	handlers.SetReadOnly(cfg.Server.ReadOnly)

	s := &Server{
		cfg:         cfg,
		tallyClient: tallyClient,
		version:     version,
		handlers:    handlers,
		mcpServer:   server.NewMCPServer("tally-mcp", version, server.WithInstructions(mcpServerInstructions)),
	}

	s.registerTools()
	s.registerResources()
	s.registerPrompts()
	return s
}

func (s *Server) registerTools() {
	// 1. tally_status
	s.mcpServer.AddTool(
		mcp.NewTool("tally_status",
			mcp.WithDescription("Check Tally connection and loaded companies; optionally start Tally."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("company", mcp.Description("Optional target company to validate against loaded companies")),
			mcp.WithBoolean("start_if_stopped", mcp.Description("Start Tally automatically if stopped")),
			mcp.WithNumber("wait_seconds", mcp.Description("Max seconds to wait on start (default 30)")),
		),
		s.handlers.HandleTallyStatus,
	)

	// 2. tally_start
	s.mcpServer.AddTool(
		mcp.NewTool("tally_start",
			mcp.WithDescription("Start Tally ERP 9 / TallyPrime and wait for XML server readiness."),
			mcp.WithReadOnlyHintAnnotation(false),
			mcp.WithDestructiveHintAnnotation(false),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("exe_path", mcp.Description("Optional custom tally.exe path")),
			mcp.WithNumber("wait_seconds", mcp.Description("Max wait seconds (default 30)")),
		),
		s.handlers.HandleStartTally,
	)

	// 3. tally_list_companies
	s.mcpServer.AddTool(
		mcp.NewTool("tally_list_companies",
			mcp.WithDescription("List loaded companies in Tally."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
		),
		s.handlers.HandleListCompanies,
	)

	// 4. tally_list_ledgers
	s.mcpServer.AddTool(
		mcp.NewTool("tally_list_ledgers",
			mcp.WithDescription("List ledgers with state, GSTIN, GST reg type, PAN, opening/closing balances, and bill-wise flags; supports filters, search, sort, and pagination."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("company", mcp.Description("Target company")),
			mcp.WithString("group", mcp.Description("Group or alias (e.g. 'customers', 'vendors', 'Bank Accounts')")),
			mcp.WithString("search", mcp.Description("Case-insensitive substring filter")),
			mcp.WithString("gstin", mcp.Description("Filter by GSTIN substring")),
			mcp.WithString("state", mcp.Description("Filter by state substring")),
			mcp.WithString("pan", mcp.Description("Filter by PAN substring")),
			mcp.WithBoolean("non_zero_only", mcp.Description("Only return ledgers with non-zero opening or closing balance")),
			mcp.WithString("sort", mcp.Enum("balance_desc", "balance_asc", "name_asc"), mcp.Description("Sort order")),
			mcp.WithNumber("limit", mcp.Description("Page size (default 25, max 250)")),
			mcp.WithNumber("offset", mcp.Description("Zero-based offset")),
			mcp.WithBoolean("summary_only", mcp.Description("Compact fields only (default true)")),
			mcp.WithString("fields", mcp.Description("Comma-separated fields to keep (e.g. 'name,gstin,balance')")),
		),
		s.handlers.HandleListLedgers,
	)

	// 5. tally_get_ledger
	s.mcpServer.AddTool(
		mcp.NewTool("tally_get_ledger",
			mcp.WithDescription("Get profile and closing balance for one ledger ('name') or multiple ledgers ('names' comma-separated) in 1 call."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("company", mcp.Description("Target company")),
			mcp.WithString("name", mcp.Description("Single ledger name (fuzzy matched)")),
			mcp.WithString("names", mcp.Description("Comma-separated ledger names for batch lookup (up to 25)")),
		),
		s.handlers.HandleGetLedger,
	)

	// 5b. tally_get_party_overview
	s.mcpServer.AddTool(
		mcp.NewTool("tally_get_party_overview",
			mcp.WithDescription("1-call party 360: profile, closing balance, top pending/overdue bills, and recent vouchers."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("company", mcp.Description("Target company")),
			mcp.WithString("party", mcp.Description("Customer or vendor ledger name (fuzzy matched)"), mcp.Required()),
			mcp.WithString("from_date", mcp.Description("Recent voucher start date or keyword (default FY start)")),
			mcp.WithString("to_date", mcp.Description("End date")),
			mcp.WithNumber("recent_limit", mcp.Description("Max recent vouchers (default 10, max 50)")),
		),
		s.handlers.HandleGetPartyOverview,
	)

	// 6. tally_get_ledger_statement
	s.mcpServer.AddTool(
		mcp.NewTool("tally_get_ledger_statement",
			mcp.WithDescription("Get paginated transaction statement with running balance for a ledger."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("company", mcp.Description("Target company")),
			mcp.WithString("ledger_name", mcp.Required(), mcp.Description("Ledger name")),
			mcp.WithString("from_date", mcp.Description("Start date (YYYYMMDD/YYYY-MM-DD; default FY start)")),
			mcp.WithString("to_date", mcp.Description("End date (default FY end)")),
			mcp.WithNumber("limit", mcp.Description("Page size (default 50, max 500)")),
			mcp.WithNumber("offset", mcp.Description("Zero-based offset")),
			mcp.WithString("sort", mcp.Enum("asc", "desc"), mcp.Description("Date sort order (default asc)")),
			mcp.WithBoolean("summary_only", mcp.Description("Compact signed amount + truncated narration (default true)")),
			mcp.WithNumber("max_narration_len", mcp.Description("Max narration chars when summary_only=true (default 80, 0=full)")),
			mcp.WithString("fields", mcp.Description("Comma-separated entry fields to keep")),
		),
		s.handlers.HandleGetLedgerStatement,
	)

	// 6b. tally_get_ledger_vouchers
	s.mcpServer.AddTool(
		mcp.NewTool("tally_get_ledger_vouchers",
			mcp.WithDescription("Fetch full ledger vouchers across any debit/credit line (party, expense, tax, bank, suspense) with master_id, contra ledger, running balance, and opening/closing balances."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("company", mcp.Description("Target company")),
			mcp.WithString("ledger_name", mcp.Required(), mcp.Description("Ledger name (fuzzy matched)")),
			mcp.WithString("from_date", mcp.Description("Start date (YYYYMMDD/YYYY-MM-DD; default FY start)")),
			mcp.WithString("to_date", mcp.Description("End date (default FY end)")),
			mcp.WithNumber("limit", mcp.Description("Page size (default 50, max 500)")),
			mcp.WithNumber("offset", mcp.Description("Zero-based offset")),
			mcp.WithString("sort", mcp.Enum("asc", "desc"), mcp.Description("Date sort order (default asc)")),
			mcp.WithBoolean("summary_only", mcp.Description("Compact mode (default false for full debit/credit + master_id + running_balance)")),
			mcp.WithNumber("max_narration_len", mcp.Description("Max narration chars when summary_only=true (default 80, 0=full)")),
			mcp.WithString("fields", mcp.Description("Comma-separated entry fields to keep")),
		),
		s.handlers.HandleGetLedgerVouchers,
	)

	// 6c. tally_list_groups
	s.mcpServer.AddTool(
		mcp.NewTool("tally_list_groups",
			mcp.WithDescription("List Tally account group hierarchy (name, parent, opening_balance, closing_balance)."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("company", mcp.Description("Target company")),
			mcp.WithString("parent", mcp.Description("Optional parent group filter")),
			mcp.WithString("search", mcp.Description("Case-insensitive substring filter")),
			mcp.WithString("from_date", mcp.Description("Optional start date")),
			mcp.WithString("to_date", mcp.Description("Optional end date")),
			mcp.WithBoolean("non_zero_only", mcp.Description("Only return groups with non-zero opening or closing balance")),
			mcp.WithNumber("limit", mcp.Description("Page size (default 100, max 500)")),
			mcp.WithNumber("offset", mcp.Description("Zero-based offset")),
		),
		s.handlers.HandleListGroups,
	)

	// 6d. tally_get_group_summary
	s.mcpServer.AddTool(
		mcp.NewTool("tally_get_group_summary",
			mcp.WithDescription("Get group hierarchy balances and child ledgers/sub-groups for any group (e.g. 'Suspense A/c', 'Current Liabilities', 'Duties & Taxes')."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("company", mcp.Description("Target company")),
			mcp.WithString("group", mcp.Required(), mcp.Description("Group name or alias")),
			mcp.WithString("from_date", mcp.Description("Optional start date")),
			mcp.WithString("to_date", mcp.Description("Optional end date")),
			mcp.WithBoolean("include_sub_groups", mcp.Description("Recursively include child sub-groups and their ledgers (default true)")),
			mcp.WithBoolean("non_zero_only", mcp.Description("Only include non-zero ledgers and sub-groups")),
		),
		s.handlers.HandleGetGroupSummary,
	)

	// 7. tally_list_vouchers
	s.mcpServer.AddTool(
		mcp.NewTool("tally_list_vouchers",
			mcp.WithDescription("Search/list vouchers or aggregate totals. TIP: set aggregate_only=true for counts/sums; pass recent from_date for speed."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("company", mcp.Description("Target company")),
			mcp.WithString("voucher_type", mcp.Description("Receipt, Payment, Sales, Purchase, Journal, Contra")),
			mcp.WithString("party", mcp.Description("Party ledger substring")),
			mcp.WithString("ledger", mcp.Description("Filter touching any debit/credit split")),
			mcp.WithNumber("amount", mcp.Description("Exact gross amount")),
			mcp.WithNumber("amount_tolerance", mcp.Description("Amount tolerance (default 1.0)")),
			mcp.WithNumber("min_amount", mcp.Description("Min gross amount")),
			mcp.WithNumber("max_amount", mcp.Description("Max gross amount")),
			mcp.WithString("search", mcp.Description("Search party, voucher_number, reference, narration")),
			mcp.WithString("from_date", mcp.Description("Start date (default FY start; pass 'all' for full history)")),
			mcp.WithString("to_date", mcp.Description("End date")),
			mcp.WithString("sort", mcp.Enum("date_desc", "date_asc", "amount_desc", "amount_asc"), mcp.Description("Sort order (default date_desc)")),
			mcp.WithBoolean("include_entries", mcp.Description("Include compact split summary (default false)")),
			mcp.WithNumber("max_narration_len", mcp.Description("Max narration chars (default 120, 0=full)")),
			mcp.WithBoolean("aggregate_only", mcp.Description("Return count and total_amount only (no row list)")),
			mcp.WithString("group_by", mcp.Enum("voucher_type", "party", "month"), mcp.Description("Bucket aggregation when aggregate_only=true")),
			mcp.WithString("fields", mcp.Description("Comma-separated voucher fields to keep")),
			mcp.WithNumber("limit", mcp.Description("Page size (default 25, max 250)")),
			mcp.WithNumber("offset", mcp.Description("Zero-based offset")),
		),
		s.handlers.HandleListVouchers,
	)

	// 8. tally_get_voucher
	s.mcpServer.AddTool(
		mcp.NewTool("tally_get_voucher",
			mcp.WithDescription("Get full voucher drilldown (ledger splits, inventory, bills, bank allocations)."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("company", mcp.Description("Target company")),
			mcp.WithString("voucher_no", mcp.Description("Voucher/invoice number")),
			mcp.WithString("master_id", mcp.Description("Tally Master ID")),
			mcp.WithString("voucher_type", mcp.Description("Disambiguate voucher type")),
			mcp.WithString("date", mcp.Description("Disambiguate voucher date")),
			mcp.WithBoolean("include_taxes", mcp.Description("Include duplicate taxes summary (default false)")),
		),
		s.handlers.HandleGetVoucher,
	)

	// 9. tally_get_stock_summary
	s.mcpServer.AddTool(
		mcp.NewTool("tally_get_stock_summary",
			mcp.WithDescription("List inventory items, closing balances, and valuations with search and pagination."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("company", mcp.Description("Target company")),
			mcp.WithString("group", mcp.Description("Stock group filter")),
			mcp.WithString("search", mcp.Description("Substring search")),
			mcp.WithNumber("limit", mcp.Description("Page size (default 25, max 250)")),
			mcp.WithNumber("offset", mcp.Description("Zero-based offset")),
			mcp.WithBoolean("summary_only", mcp.Description("Compact fields only (default true)")),
			mcp.WithString("fields", mcp.Description("Comma-separated fields to keep")),
		),
		s.handlers.HandleListStockItems,
	)

	// 10. tally_get_financial_summary
	s.mcpServer.AddTool(
		mcp.NewTool("tally_get_financial_summary",
			mcp.WithDescription("Executive KPI snapshot (Cash/Bank, Receivables, Payables, Top 5 Debtors/Creditors, Revenue, Net Profit)."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("company", mcp.Description("Target company")),
			mcp.WithString("as_on_date", mcp.Description("Cutoff date (default today)")),
			mcp.WithString("from_date", mcp.Description("Optional FY start date")),
			mcp.WithString("compare_to", mcp.Description("Optional comparison period (e.g. 'last_month', 'last_fy', 'q1', or 'YYYYMMDD..YYYYMMDD')")),
		),
		s.handlers.HandleGetFinancialSummary,
	)

	// 11. tally_get_report (consolidated Trial Balance, P&L, Balance Sheet, Day Book)
	s.mcpServer.AddTool(
		mcp.NewTool("tally_get_report",
			mcp.WithDescription("Fetch normalized, paginated financial report (trial_balance, profit_and_loss, balance_sheet, day_book)."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("report_type", mcp.Required(), mcp.Enum("trial_balance", "profit_and_loss", "balance_sheet", "day_book"), mcp.Description("Report kind")),
			mcp.WithString("company", mcp.Description("Target company")),
			mcp.WithString("from_date", mcp.Description("Start date")),
			mcp.WithString("to_date", mcp.Description("End / as-on date")),
			mcp.WithString("date", mcp.Description("Single date for day_book")),
			mcp.WithString("compare_to", mcp.Description("Optional comparison period for trial_balance/profit_and_loss/balance_sheet (e.g. 'last_month', 'last_fy', 'q1')")),
			mcp.WithBoolean("explode", mcp.Description("Expand sub-groups in P&L/Balance Sheet (default false)")),
			mcp.WithString("search", mcp.Description("Filter rows by label/particulars")),
			mcp.WithString("voucher_type", mcp.Description("Filter day_book by voucher type")),
			mcp.WithString("sort", mcp.Enum("amount_desc", "amount_asc", "name_asc", "date_asc", "date_desc"), mcp.Description("Sort order")),
			mcp.WithNumber("min_amount", mcp.Description("Minimum absolute row amount")),
			mcp.WithBoolean("include_zero", mcp.Description("Include zero-value rows (default false)")),
			mcp.WithNumber("limit", mcp.Description("Page size (default 50, max 250)")),
			mcp.WithNumber("offset", mcp.Description("Zero-based offset")),
		),
		s.handlers.HandleGetReport,
	)

	// 12. tally_get_outstandings (consolidated Bills Receivable / Payable)
	s.mcpServer.AddTool(
		mcp.NewTool("tally_get_outstandings",
			mcp.WithDescription("Fetch paginated Bills Receivable or Bills Payable aging report."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("type", mcp.Required(), mcp.Enum("receivable", "payable"), mcp.Description("receivable (debtors) or payable (creditors)")),
			mcp.WithString("company", mcp.Description("Target company")),
			mcp.WithString("party", mcp.Description("Optional party filter (fuzzy matched)")),
			mcp.WithString("from_date", mcp.Description("Start date")),
			mcp.WithString("to_date", mcp.Description("End date")),
			mcp.WithBoolean("overdue_only", mcp.Description("Only overdue bills (overdue_days > 0)")),
			mcp.WithString("sort", mcp.Enum("overdue_desc", "amount_desc", "amount_asc", "date_asc", "date_desc"), mcp.Description("Sort order")),
			mcp.WithNumber("min_amount", mcp.Description("Minimum pending amount")),
			mcp.WithString("search", mcp.Description("Filter by party or bill ref")),
			mcp.WithNumber("limit", mcp.Description("Page size (default 50, max 250)")),
			mcp.WithNumber("offset", mcp.Description("Zero-based offset")),
		),
		s.handlers.HandleGetOutstandings,
	)

	// 12b. tally_get_outstanding_receivables
	s.mcpServer.AddTool(
		mcp.NewTool("tally_get_outstanding_receivables",
			mcp.WithDescription("Fetch paginated Bills Receivable aging report (bill_date, bill_ref, due_date, overdue_days, pending_amount)."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("company", mcp.Description("Target company")),
			mcp.WithString("party", mcp.Description("Optional party filter (fuzzy matched)")),
			mcp.WithString("from_date", mcp.Description("Start date")),
			mcp.WithString("to_date", mcp.Description("End date")),
			mcp.WithBoolean("overdue_only", mcp.Description("Only overdue bills (overdue_days > 0)")),
			mcp.WithString("sort", mcp.Enum("overdue_desc", "amount_desc", "amount_asc", "date_asc", "date_desc"), mcp.Description("Sort order")),
			mcp.WithNumber("min_amount", mcp.Description("Minimum pending amount")),
			mcp.WithString("search", mcp.Description("Filter by party or bill ref")),
			mcp.WithNumber("limit", mcp.Description("Page size (default 50, max 250)")),
			mcp.WithNumber("offset", mcp.Description("Zero-based offset")),
		),
		s.handlers.HandleGetOutstandingReceivables,
	)

	// 12c. tally_get_outstanding_payables
	s.mcpServer.AddTool(
		mcp.NewTool("tally_get_outstanding_payables",
			mcp.WithDescription("Fetch paginated Bills Payable aging report (bill_date, bill_ref, due_date, overdue_days, pending_amount)."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("company", mcp.Description("Target company")),
			mcp.WithString("party", mcp.Description("Optional party filter (fuzzy matched)")),
			mcp.WithString("from_date", mcp.Description("Start date")),
			mcp.WithString("to_date", mcp.Description("End date")),
			mcp.WithBoolean("overdue_only", mcp.Description("Only overdue bills (overdue_days > 0)")),
			mcp.WithString("sort", mcp.Enum("overdue_desc", "amount_desc", "amount_asc", "date_asc", "date_desc"), mcp.Description("Sort order")),
			mcp.WithNumber("min_amount", mcp.Description("Minimum pending amount")),
			mcp.WithString("search", mcp.Description("Filter by party or bill ref")),
			mcp.WithNumber("limit", mcp.Description("Page size (default 50, max 250)")),
			mcp.WithNumber("offset", mcp.Description("Zero-based offset")),
		),
		s.handlers.HandleGetOutstandingPayables,
	)

	// 13. tally_generate_pdf
	s.mcpServer.AddTool(
		mcp.NewTool("tally_generate_pdf",
			mcp.WithDescription("Export a Tally report or voucher to PDF and return its path and download URL."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(false),
			mcp.WithString("company", mcp.Description("Target company")),
			mcp.WithString("report_type", mcp.Description("Balance Sheet, Profit and Loss, Day Book, Trial Balance, Bills Receivable, Bills Payable, Voucher, Invoice"), mcp.Required()),
			mcp.WithString("voucher_no", mcp.Description("Voucher/invoice number")),
			mcp.WithString("voucher_type", mcp.Description("Voucher type")),
			mcp.WithString("master_id", mcp.Description("Tally Master ID")),
			mcp.WithString("party", mcp.Description("Party filter")),
			mcp.WithString("from_date", mcp.Description("Start date")),
			mcp.WithString("to_date", mcp.Description("End / as-on date")),
			mcp.WithString("date", mcp.Description("Single date")),
			mcp.WithString("filename", mcp.Description("Custom PDF filename")),
			mcp.WithBoolean("include_base64", mcp.Description("Include base64_pdf in text payload (default false)")),
			mcp.WithBoolean("include_blob", mcp.Description("Attach PDF as MCP binary resource (default false)")),
		),
		s.handlers.HandleGeneratePDF,
	)

	// 13b. tally_sync_delta (read-only incremental delta pull for 1ERP sync)
	s.mcpServer.AddTool(
		mcp.NewTool("tally_sync_delta",
			mcp.WithDescription("Pull lossless, AlterID-sorted, paginated JSON batches (companies, groups, units, godowns, ledgers, stock_items, vouchers) for incremental ERP sync."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("company", mcp.Description("Target company name (optional for entity_type=companies)")),
			mcp.WithString("entity_type", mcp.Required(), mcp.Description("Entity collection: companies, groups, units, godowns, ledgers, stock_items, or vouchers")),
			mcp.WithNumber("since_alter_id", mcp.Description("Return only records with AlterID strictly greater than this cursor (0 for full pull)")),
			mcp.WithString("from_date", mcp.Description("Optional start date (YYYY-MM-DD or YYYYMMDD) for vouchers/ledgers")),
			mcp.WithString("to_date", mcp.Description("Optional end date (YYYY-MM-DD or YYYYMMDD) for vouchers/ledgers")),
			mcp.WithNumber("limit", mcp.Description("Page size (default 250, max 1000)")),
			mcp.WithNumber("offset", mcp.Description("Zero-based page offset (default 0)")),
		),
		s.handlers.HandleSyncDelta,
	)

	// 14. Mutating tools (omitted in read_only mode to save schema tokens and prevent failed calls)
	if !s.cfg.Server.ReadOnly {
		s.mcpServer.AddTool(
			mcp.NewTool("tally_create_ledger",
				mcp.WithDescription("Create a new ledger account in Tally with optional GSTIN, PAN, state, address, and bill-by-bill settings."),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(false),
				mcp.WithString("company", mcp.Description("Target company")),
				mcp.WithString("name", mcp.Description("Ledger name"), mcp.Required()),
				mcp.WithString("parent", mcp.Description("Parent group or alias (e.g. 'customers', 'vendors')"), mcp.Required()),
				mcp.WithNumber("opening_balance", mcp.Description("Optional opening balance (negative=Dr, positive=Cr)")),
				mcp.WithString("state", mcp.Description("State name (e.g. 'Maharashtra')")),
				mcp.WithString("country", mcp.Description("Country name (e.g. 'India')")),
				mcp.WithString("gstin", mcp.Description("Optional 15-character GSTIN (validated)")),
				mcp.WithString("gst_registration_type", mcp.Description("GST registration type (Regular, Composition, Unregistered, Consumer, Overseas, SEZ)")),
				mcp.WithString("pan", mcp.Description("Optional 10-character PAN (INCOMETAXNUMBER)")),
				mcp.WithString("address", mcp.Description("Mailing address (newline-separated or array of lines)")),
				mcp.WithBoolean("maintain_bill_by_bill", mcp.Description("Enable bill-by-bill tracking (ISBILLWISEON)")),
				mcp.WithString("credit_period", mcp.Description("Default credit period (e.g. '30 Days')")),
				mcp.WithBoolean("dry_run", mcp.Description("Validate and preview without creating in Tally (default false)")),
			),
			s.handlers.HandleCreateLedger,
		)

		s.mcpServer.AddTool(
			mcp.NewTool("tally_update_ledger",
				mcp.WithDescription("Alter an existing ledger (rename via new_name, reclassify parent group, update state/GSTIN/PAN/address/opening_balance/bill-wise). Supports dry_run."),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(true),
				mcp.WithString("company", mcp.Description("Target company")),
				mcp.WithString("name", mcp.Required(), mcp.Description("Existing ledger name")),
				mcp.WithString("new_name", mcp.Description("Optional new name to rename ledger across Tally (rejected if already exists)")),
				mcp.WithString("parent", mcp.Description("Optional new parent group or alias")),
				mcp.WithString("state", mcp.Description("State name")),
				mcp.WithString("country", mcp.Description("Country name")),
				mcp.WithString("gstin", mcp.Description("15-character GSTIN (validated)")),
				mcp.WithString("gst_registration_type", mcp.Description("GST registration type")),
				mcp.WithString("pan", mcp.Description("PAN (INCOMETAXNUMBER)")),
				mcp.WithString("address", mcp.Description("Address lines")),
				mcp.WithNumber("opening_balance", mcp.Description("Opening balance (negative=Dr, positive=Cr)")),
				mcp.WithBoolean("maintain_bill_by_bill", mcp.Description("Enable/disable bill-by-bill tracking")),
				mcp.WithString("credit_period", mcp.Description("Default credit period")),
				mcp.WithBoolean("dry_run", mcp.Description("Preview before/after changes without writing to Tally (default false)")),
			),
			s.handlers.HandleUpdateLedger,
		)

		s.mcpServer.AddTool(
			mcp.NewTool("tally_delete_ledger",
				mcp.WithDescription("Safely delete a ledger ONLY after verifying 0 opening/closing balance and 0 vouchers across the company book period. Defaults to dry_run=true; pass dry_run=false to delete."),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(true),
				mcp.WithIdempotentHintAnnotation(false),
				mcp.WithString("company", mcp.Description("Target company")),
				mcp.WithString("name", mcp.Required(), mcp.Description("Ledger name to delete")),
				mcp.WithBoolean("dry_run", mcp.Description("Verify emptiness and preview without deleting (default true; pass false to delete)")),
				mcp.WithBoolean("preview", mcp.Description("Alias for dry_run")),
			),
			s.handlers.HandleDeleteLedger,
		)

		s.mcpServer.AddTool(
			mcp.NewTool("tally_merge_ledgers",
				mcp.WithDescription("Safely merge source_ledger into target_ledger: verifies GSTINs, migrates all vouchers & opening balances/bills, verifies target closing balance, then deletes source_ledger. Defaults to dry_run=true; pass dry_run=false to execute."),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(true),
				mcp.WithIdempotentHintAnnotation(false),
				mcp.WithString("company", mcp.Description("Target company")),
				mcp.WithString("source_ledger", mcp.Required(), mcp.Description("Duplicate/source ledger name to merge and remove")),
				mcp.WithString("target_ledger", mcp.Required(), mcp.Description("Surviving/target ledger name")),
				mcp.WithBoolean("require_same_gstin", mcp.Description("Require identical non-empty GSTINs on both ledgers (default true; pass false only for verified missing-GSTIN typos)")),
				mcp.WithBoolean("dry_run", mcp.Description("Preview merge plan without modifying Tally (default true; pass false to execute)")),
				mcp.WithBoolean("preview", mcp.Description("Alias for dry_run")),
			),
			s.handlers.HandleMergeLedgers,
		)

		// 15b. tally_create_voucher (safe preview-by-default voucher creation)
		s.mcpServer.AddTool(
			mcp.NewTool("tally_create_voucher",
				mcp.WithDescription("Create or dry-run preview a Tally voucher (Sales, Purchase, Payment, Receipt, Journal, Contra, Debit Note, Credit Note). Defaults to preview=true; pass preview=false or dry_run=false to post."),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(false),
				mcp.WithString("company", mcp.Description("Target company")),
				mcp.WithString("voucher_type", mcp.Required(), mcp.Description("Voucher type (Sales, Purchase, Payment, Receipt, Journal, Contra, Credit Note, Debit Note)")),
				mcp.WithString("date", mcp.Description("Voucher date (YYYYMMDD, YYYY-MM-DD, or 'today', default today)")),
				mcp.WithString("party_ledger", mcp.Description("Optional party ledger name (optional for Contra/Journal)")),
				mcp.WithString("voucher_number", mcp.Description("Optional voucher number")),
				mcp.WithString("reference", mcp.Description("Optional reference / supplier invoice number")),
				mcp.WithString("narration", mcp.Description("Optional narration")),
				mcp.WithArray("entries", mcp.Required(), mcp.Description("Array of {ledger_name, amount, is_debit, bill_allocations:[{bill_name, bill_type, amount}]} objects (must balance: total debit == total credit)")),
				mcp.WithArray("inventory_entries", mcp.Description("Optional array of {stock_item_name, billed_qty, rate, amount, godown_name, batch_name} for item-invoice vouchers")),
				mcp.WithBoolean("preview", mcp.Description("Dry-run validate, check duplicates & resolve ledgers without posting (default true; pass false to post)")),
				mcp.WithBoolean("dry_run", mcp.Description("Alias for preview (overrides preview when provided)")),
				mcp.WithBoolean("allow_duplicate", mcp.Description("Allow posting even if a matching voucher_number or reference+party+date already exists (default false)")),
				mcp.WithString("idempotency_key", mcp.Description("Optional unique key to prevent accidental duplicate posting on retries")),
			),
			s.handlers.HandleCreateVoucher,
		)

		// 15b-batch. tally_create_vouchers_batch
		s.mcpServer.AddTool(
			mcp.NewTool("tally_create_vouchers_batch",
				mcp.WithDescription("Validate and preview (default) or batch-import up to 250 vouchers in chunked Tally XML envelopes. Ideal for bank statements or monthly entries."),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(false),
				mcp.WithString("company", mcp.Description("Target company")),
				mcp.WithArray("vouchers", mcp.Required(), mcp.Description("Array of voucher objects ({voucher_type, date, party_ledger, voucher_number, reference, narration, entries, inventory_entries, idempotency_key})")),
				mcp.WithBoolean("preview", mcp.Description("Dry-run validate all vouchers without posting (default true; pass false to import)")),
				mcp.WithBoolean("dry_run", mcp.Description("Alias for preview")),
				mcp.WithBoolean("allow_duplicate", mcp.Description("Allow posting even if matching voucher_number or reference+party+date exists (default false)")),
			),
			s.handlers.HandleCreateVouchersBatch,
		)

		// 15c. tally_update_voucher
		s.mcpServer.AddTool(
			mcp.NewTool("tally_update_voucher",
				mcp.WithDescription("Update an existing voucher identified by master_id (date, narration, reference, voucher_number, entries[], or reclassify_ledger). Validates debit==credit and supports dry_run."),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(true),
				mcp.WithString("company", mcp.Description("Target company")),
				mcp.WithString("master_id", mcp.Required(), mcp.Description("Tally internal MasterID of the voucher")),
				mcp.WithString("new_date", mcp.Description("Optional updated voucher date")),
				mcp.WithString("voucher_number", mcp.Description("Optional updated voucher number")),
				mcp.WithString("party_ledger", mcp.Description("Optional updated party ledger")),
				mcp.WithString("reference", mcp.Description("Optional updated reference")),
				mcp.WithString("narration", mcp.Description("Optional updated narration")),
				mcp.WithArray("entries", mcp.Description("Optional replacement entries [{ledger_name, amount, is_debit, bill_allocations}]")),
				mcp.WithObject("reclassify_ledger", mcp.Description("Optional {from_ledger, to_ledger, bill_allocations} to replace a ledger entry (e.g. Suspense -> customer/expense) and add Agst Ref bills")),
				mcp.WithString("from_ledger", mcp.Description("Alternative to reclassify_ledger.from_ledger")),
				mcp.WithString("to_ledger", mcp.Description("Alternative to reclassify_ledger.to_ledger")),
				mcp.WithArray("bill_allocations", mcp.Description("Optional bill allocations attached when using from_ledger/to_ledger")),
				mcp.WithBoolean("dry_run", mcp.Description("Preview before/after summary without writing to Tally (default false)")),
			),
			s.handlers.HandleUpdateVoucher,
		)

		// 15d. tally_delete_voucher
		s.mcpServer.AddTool(
			mcp.NewTool("tally_delete_voucher",
				mcp.WithDescription("Delete a single voucher by master_id. Defaults to dry_run=true to inspect full voucher details first; pass dry_run=false to delete."),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(true),
				mcp.WithIdempotentHintAnnotation(false),
				mcp.WithString("company", mcp.Description("Target company")),
				mcp.WithString("master_id", mcp.Required(), mcp.Description("Tally internal MasterID of the voucher to delete")),
				mcp.WithBoolean("dry_run", mcp.Description("Preview full voucher details without deleting (default true; pass false to delete)")),
				mcp.WithBoolean("preview", mcp.Description("Alias for dry_run")),
			),
			s.handlers.HandleDeleteVoucher,
		)

		// 15e. tally_alter_voucher
		s.mcpServer.AddTool(
			mcp.NewTool("tally_alter_voucher",
				mcp.WithDescription("Alter an existing Tally voucher by master_id or voucher_number+type+date (narration, date, party, or entries). Defaults to preview=true; pass preview=false to apply. For ledger reclassification or bill allocations by master_id, prefer tally_update_voucher."),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(true),
				mcp.WithString("company", mcp.Description("Target company")),
				mcp.WithString("master_id", mcp.Description("Tally internal MasterID of the voucher")),
				mcp.WithString("voucher_number", mcp.Description("Voucher number (if master_id not given)")),
				mcp.WithString("voucher_type", mcp.Description("Voucher type to disambiguate")),
				mcp.WithString("date", mcp.Description("Current voucher date to disambiguate")),
				mcp.WithString("new_date", mcp.Description("Optional updated voucher date")),
				mcp.WithString("party_ledger", mcp.Description("Optional updated party ledger")),
				mcp.WithString("reference", mcp.Description("Optional updated reference")),
				mcp.WithString("narration", mcp.Description("Optional updated narration")),
				mcp.WithArray("entries", mcp.Description("Optional replacement entries [{ledger_name, amount, is_debit}] (defaults to existing entries)")),
				mcp.WithBoolean("preview", mcp.Description("Dry-run validate without modifying Tally (default true)")),
				mcp.WithBoolean("dry_run", mcp.Description("Alias for preview")),
			),
			s.handlers.HandleAlterVoucher,
		)

		// 15f. tally_cancel_voucher
		s.mcpServer.AddTool(
			mcp.NewTool("tally_cancel_voucher",
				mcp.WithDescription("Cancel an existing Tally voucher (marks ISCANCELLED=Yes). Defaults to preview=true; pass preview=false to cancel."),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(true),
				mcp.WithIdempotentHintAnnotation(true),
				mcp.WithString("company", mcp.Description("Target company")),
				mcp.WithString("master_id", mcp.Description("Tally internal MasterID of the voucher")),
				mcp.WithString("voucher_number", mcp.Description("Voucher number (if master_id not given)")),
				mcp.WithString("voucher_type", mcp.Description("Voucher type to disambiguate")),
				mcp.WithString("date", mcp.Description("Voucher date to disambiguate")),
				mcp.WithString("narration", mcp.Description("Optional cancellation reason/narration")),
				mcp.WithBoolean("preview", mcp.Description("Dry-run validate without cancelling in Tally (default true)")),
				mcp.WithBoolean("dry_run", mcp.Description("Alias for preview")),
			),
			s.handlers.HandleCancelVoucher,
		)

		// 15g. tally_create_stock_item
		s.mcpServer.AddTool(
			mcp.NewTool("tally_create_stock_item",
				mcp.WithDescription("Create a new stock item master in Tally (with unit, HSN, GST rate). Defaults to preview=true; pass preview=false to create."),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(false),
				mcp.WithIdempotentHintAnnotation(false),
				mcp.WithString("company", mcp.Description("Target company")),
				mcp.WithString("name", mcp.Required(), mcp.Description("Stock item name")),
				mcp.WithString("unit", mcp.Required(), mcp.Description("Base unit of measure (e.g. 'Nos', 'Kg', 'Pcs')")),
				mcp.WithString("parent", mcp.Description("Stock group (default 'Primary')")),
				mcp.WithString("hsn_code", mcp.Description("Optional HSN/SAC code")),
				mcp.WithNumber("gst_rate", mcp.Description("Optional GST rate percentage (e.g. 18)")),
				mcp.WithString("opening_qty", mcp.Description("Optional opening quantity (e.g. '10 Nos')")),
				mcp.WithString("opening_rate", mcp.Description("Optional opening rate (e.g. '500/Nos')")),
				mcp.WithNumber("opening_value", mcp.Description("Optional opening value")),
				mcp.WithBoolean("preview", mcp.Description("Dry-run validate & check duplicates without creating (default true)")),
				mcp.WithBoolean("dry_run", mcp.Description("Alias for preview")),
			),
			s.handlers.HandleCreateStockItem,
		)
	}

	// 16. tally_get_gst_summary
	s.mcpServer.AddTool(
		mcp.NewTool("tally_get_gst_summary",
			mcp.WithDescription("1-call GST compliance summary: Output Tax vs Input Tax Credit (CGST/SGST/IGST/Cess), Net Payable, missing GSTIN flags, and optional B2B/B2C breakdown."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("company", mcp.Description("Target company")),
			mcp.WithString("from_date", mcp.Description("Start date or keyword (default this_month)")),
			mcp.WithString("to_date", mcp.Description("End date or keyword (default today)")),
			mcp.WithBoolean("breakdown", mcp.Description("Include B2B vs B2C taxable/tax totals for Sales & Purchases (default false)")),
		),
		s.handlers.HandleGetGSTSummary,
	)

	// 17. tally_get_bank_recon
	s.mcpServer.AddTool(
		mcp.NewTool("tally_get_bank_recon",
			mcp.WithDescription("Bank reconciliation summary: book balance, reconciled vs unreconciled counts/totals, and pending bank entries."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("company", mcp.Description("Target company")),
			mcp.WithString("bank_ledger", mcp.Description("Bank ledger name (optional; defaults to first Bank account)")),
			mcp.WithString("from_date", mcp.Description("Start date or keyword (default this_fy)")),
			mcp.WithString("to_date", mcp.Description("End date or keyword")),
			mcp.WithBoolean("unreconciled_only", mcp.Description("Return only unreconciled entries (default true)")),
			mcp.WithNumber("limit", mcp.Description("Max entries to return (default 50, max 250)")),
		),
		s.handlers.HandleGetBankRecon,
	)

	// 18. tally_get_sales_analytics
	s.mcpServer.AddTool(
		mcp.NewTool("tally_get_sales_analytics",
			mcp.WithDescription("1-call Sales/Purchase analytics: total value, top N parties, and top N stock items."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("company", mcp.Description("Target company")),
			mcp.WithString("voucher_type", mcp.Description("Voucher type: Sales (default) or Purchase")),
			mcp.WithString("from_date", mcp.Description("Start date or keyword (default this_fy)")),
			mcp.WithString("to_date", mcp.Description("End date or keyword")),
			mcp.WithNumber("top_n", mcp.Description("Top parties and items count (default 10, max 50)")),
		),
		s.handlers.HandleGetSalesAnalytics,
	)

	// 19. tally_month_end_check
	s.mcpServer.AddTool(
		mcp.NewTool("tally_month_end_check",
			mcp.WithDescription("1-call accounting close health check: flags non-zero Suspense ledgers, negative Cash/Bank, negative Stock, unreconciled Bank entries, and Opening Balance differences."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithString("company", mcp.Description("Target company")),
			mcp.WithString("as_on_date", mcp.Description("As-on date (YYYYMMDD, YYYY-MM-DD, or 'today', default today)")),
		),
		s.handlers.HandleGetMonthEndCheck,
	)

	// 20. tally_get_audit_logs
	s.mcpServer.AddTool(
		mcp.NewTool("tally_get_audit_logs",
			mcp.WithDescription("Inspect recent structured audit log entries recorded for mutating Tally operations and dry-run previews."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithNumber("limit", mcp.Description("Max entries to return (default 50, max 200)")),
			mcp.WithString("operation", mcp.Description("Optional filter by operation (e.g. create_voucher, update_voucher, delete_voucher, merge_ledgers)")),
			mcp.WithString("status", mcp.Description("Optional filter by status: preview, applied, rejected")),
		),
		s.handlers.HandleGetAuditLogs,
	)

	if s.cfg.Updater.ExposeMCPTools {
		s.mcpServer.AddTool(
			mcp.NewTool("system_check_update",
				mcp.WithDescription("Check GitHub Releases for a newer version of tally-mcp."),
				mcp.WithReadOnlyHintAnnotation(true),
				mcp.WithIdempotentHintAnnotation(true),
			),
			s.handlers.HandleCheckUpdate,
		)

		s.mcpServer.AddTool(
			mcp.NewTool("system_apply_update",
				mcp.WithDescription("Download and apply the latest release binary from GitHub."),
				mcp.WithReadOnlyHintAnnotation(false),
				mcp.WithDestructiveHintAnnotation(true),
				mcp.WithIdempotentHintAnnotation(true),
			),
			s.handlers.HandleApplyUpdate,
		)
	}
}

func (s *Server) registerResources() {
	s.mcpServer.AddResource(
		mcp.NewResource("tally://context", "tally_context",
			mcp.WithResourceTitle("Agent Session Context Snapshot"),
			mcp.WithResourceDescription("Single-read context: connectivity, active company, loaded companies, today, current Indian FY start/end dates, and read_only status."),
			mcp.WithMIMEType("text/plain"),
		),
		s.handlers.HandleResourceContext,
	)

	s.mcpServer.AddResource(
		mcp.NewResource("tally://status", "tally_status",
			mcp.WithResourceTitle("Tally Connection & Queue Status"),
			mcp.WithResourceDescription("Real-time connectivity status, loaded company count, queue metrics, and Tally executable detection in TOON format."),
			mcp.WithMIMEType("text/plain"),
		),
		s.handlers.HandleResourceStatus,
	)

	s.mcpServer.AddResource(
		mcp.NewResource("tally://companies", "tally_companies",
			mcp.WithResourceTitle("Loaded Tally Companies"),
			mcp.WithResourceDescription("List of companies currently loaded and active in Tally ERP 9 / TallyPrime in TOON format."),
			mcp.WithMIMEType("text/plain"),
		),
		s.handlers.HandleResourceCompanies,
	)

	s.mcpServer.AddResource(
		mcp.NewResource("tally://financial-summary", "tally_financial_summary",
			mcp.WithResourceTitle("Executive Financial Summary Snapshot"),
			mcp.WithResourceDescription("Compact executive KPI snapshot (< 350 tokens) containing Cash & Bank, Receivables, Top 5 Debtors, Payables, Top 5 Creditors, Working Capital, Revenue, and Net Profit in TOON format."),
			mcp.WithMIMEType("text/plain"),
		),
		s.handlers.HandleResourceFinancialSummary,
	)
}

func (s *Server) registerPrompts() {
	s.mcpServer.AddPrompt(
		mcp.NewPrompt("tally_accounting_rules",
			mcp.WithPromptTitle("Tally Accounting Rules & TOON Guide"),
			mcp.WithPromptDescription("Essential accounting rules, Indian GAAP & Tally terminology (Sundry Debtors, Creditors, Contra, FY), and TOON format guide for AI agents."),
		),
		s.handlers.HandlePromptAccountingRules,
	)

	s.mcpServer.AddPrompt(
		mcp.NewPrompt("financial_health_audit",
			mcp.WithPromptTitle("Financial Health & Cash Flow Audit Workflow"),
			mcp.WithPromptDescription("Step-by-step workflow for auditing company financial health, cash flow, receivables aging, and profitability."),
			mcp.WithArgument("as_on_date", mcp.ArgumentDescription("Optional cutoff date in YYYYMMDD format")),
		),
		s.handlers.HandlePromptFinancialHealthAudit,
	)
}

// Run starts the MCP server according to the configured transport.
func (s *Server) Run(ctx context.Context) error {
	switch s.cfg.Server.Transport {
	case "stdio":
		return s.RunStdio(ctx)
	default:
		return s.RunSSE(ctx)
	}
}

// RunStdio starts serving MCP over Standard I/O.
// It also spins up a background HTTP listener (trying port 8080 first, incrementing one by one if occupied)
// so that generated PDF downloads (/files/) and health check (/health) remain accessible over HTTP.
func (s *Server) RunStdio(ctx context.Context) error {
	log.Println("[INFO] Starting MCP server over stdio transport...")

	listenAddr := s.cfg.Server.ListenAddress
	if listenAddr == "" {
		listenAddr = "0.0.0.0:8080"
	}
	httpListener, _, activePort, _, err := BindAvailableListener(listenAddr)
	if err == nil {
		s.mu.Lock()
		s.activePort = activePort
		s.mu.Unlock()

		s.handlers.SetBaseURL(fmt.Sprintf("http://localhost:%d", activePort))

		mux := http.NewServeMux()
		authMiddleware := auth.NewMiddleware(s.cfg.Auth)
		pdfDir := filepath.Join(os.TempDir(), "tally-mcp-pdf")
		_ = os.MkdirAll(pdfDir, 0755)
		startPeriodicPDFPruner(ctx, pdfDir, 24*time.Hour, time.Hour)
		mux.Handle("/files/", authMiddleware.Wrap(http.StripPrefix("/files/", noDirListingFileServer(pdfDir))))

		mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			resp := map[string]any{
				"status":    "ok",
				"version":   s.version,
				"transport": "stdio+http-files",
				"port":      activePort,
				"endpoints": map[string]string{
					"files":  "/files",
					"health": "/health",
				},
			}
			if upd := s.getUpdaterStatus(); upd != nil {
				resp["auto_update"] = upd
			}
			if rel := s.getRelayStatus(); rel != nil {
				resp["relay"] = map[string]any{
					"enabled":      s.cfg.Relay.Enabled,
					"state":        rel.State,
					"logged_in":    rel.LoggedIn,
					"allow_writes": rel.AllowWrites,
				}
			}
			resp["mdns"] = s.getMDNSStatus()
			_ = json.NewEncoder(w).Encode(resp)
		})

		connCtx, cancelConns := context.WithCancel(context.Background())
		httpServer := &http.Server{
			Handler:           mux,
			ReadHeaderTimeout: 10 * time.Second,
			BaseContext: func(net.Listener) context.Context {
				return connCtx
			},
		}

		httpDone := make(chan struct{})
		go func() {
			defer close(httpDone)
			if serveErr := httpServer.Serve(httpListener); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
				log.Printf("[WARN] Background HTTP file server error: %v", serveErr)
			}
		}()

		shutdownHTTP := func() {
			httpServer.SetKeepAlivesEnabled(false)
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer shutdownCancel()
			if err := httpServer.Shutdown(shutdownCtx); err != nil {
				cancelConns()
				_ = httpServer.Close()
			} else {
				cancelConns()
			}
			select {
			case <-httpDone:
			case <-time.After(1 * time.Second):
			}
		}

		go func() {
			<-ctx.Done()
			shutdownHTTP()
		}()
		defer shutdownHTTP()
		log.Printf("[INFO] Background HTTP file server active on http://localhost:%d/files/ for PDF delivery.", activePort)
	} else {
		log.Printf("[WARN] Could not bind HTTP port for PDF serving: %v (PDFs will still be saved to disk)", err)
	}

	stdioServer := server.NewStdioServer(s.mcpServer)
	return stdioServer.Listen(ctx, nil, nil)
}

// RunSSE starts serving MCP over HTTP Server-Sent Events (SSE) for Local Network access,
// automatically finding an available port if the configured port is busy.
func (s *Server) RunSSE(ctx context.Context) error {
	listener, _, _, _, err := BindAvailableListener(s.cfg.Server.ListenAddress)
	if err != nil {
		return err
	}
	return s.RunSSEWithListener(ctx, listener)
}

// RunSSEWithListener serves MCP over Streamable HTTP (/mcp) and SSE (/sse) using an already bound net.Listener.
func (s *Server) RunSSEWithListener(ctx context.Context, listener net.Listener) error {
	addr := listener.Addr().String()
	_, portStr, _ := net.SplitHostPort(addr)
	port, _ := strconv.Atoi(portStr)

	s.mu.Lock()
	s.activePort = port
	s.mu.Unlock()

	s.handlers.SetBaseURL(fmt.Sprintf("http://localhost:%d", port))

	// Disable localhost protection so other machines on the LAN can connect cleanly
	sseServer := server.NewSSEServer(s.mcpServer, server.WithSSEDisableLocalhostProtection(true))
	streamableServer := server.NewStreamableHTTPServer(s.mcpServer, server.WithDisableLocalhostProtection(true))

	authMiddleware := auth.NewMiddleware(s.cfg.Auth)

	mux := http.NewServeMux()

	// Streamable HTTP endpoint (/mcp) - MCP Spec 2025-03-26
	mux.Handle("/mcp", withRequestBaseURL(authMiddleware.Wrap(streamableServer)))
	mux.Handle("/mcp/", withRequestBaseURL(authMiddleware.Wrap(streamableServer)))

	// Legacy SSE endpoint (/sse and /message)
	mux.Handle("/sse", withRequestBaseURL(authMiddleware.Wrap(sseServer)))
	mux.Handle("/message", withRequestBaseURL(authMiddleware.Wrap(sseServer)))

	// PDF file downloads endpoint (/files/) - directory listing disabled
	pdfDir := filepath.Join(os.TempDir(), "tally-mcp-pdf")
	_ = os.MkdirAll(pdfDir, 0755)
	startPeriodicPDFPruner(ctx, pdfDir, 24*time.Hour, time.Hour)
	fileServer := http.StripPrefix("/files/", noDirListingFileServer(pdfDir))
	mux.Handle("/files/", authMiddleware.Wrap(fileServer))

	// Health endpoint
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		qLen, qCap := s.tallyClient.QueueStats()
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"status":     "ok",
			"version":    s.version,
			"transport":  "streamable-http,sse",
			"transports": []string{"streamable-http", "sse"},
			"endpoints": map[string]string{
				"streamable_http": "/mcp",
				"sse":             "/sse",
				"message":         "/message",
				"files":           "/files",
			},
			"port":           port,
			"tally_url":      s.tallyClient.BaseURL(),
			"tally_running":  s.tallyClient.IsRunning(r.Context()),
			"tally_busy":     s.tallyClient.IsBusy(),
			"auto_start":     s.tallyClient.AutoStartEnabled(),
			"queue_length":   qLen,
			"queue_capacity": qCap,
			"pacer":          s.tallyClient.PacerStats(),
			"auth":           s.cfg.Auth.Enabled,
			"timestamp":      time.Now().Format(time.RFC3339),
		}
		if upd := s.getUpdaterStatus(); upd != nil {
			resp["auto_update"] = upd
		}
		if rel := s.getRelayStatus(); rel != nil {
			resp["relay"] = map[string]any{
				"enabled":      s.cfg.Relay.Enabled,
				"state":        rel.State,
				"logged_in":    rel.LoggedIn,
				"allow_writes": rel.AllowWrites,
			}
		}
		resp["mdns"] = s.getMDNSStatus()
		_ = json.NewEncoder(w).Encode(resp)
	})

	// Web status / info page
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!DOCTYPE html>
<html>
<head>
  <meta charset="utf-8">
  <title>Tally MCP Server</title>
  <style>
    body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif; margin: 40px; background: #0f172a; color: #f8fafc; }
    .card { background: #1e293b; border-radius: 12px; padding: 24px; max-width: 680px; margin: 0 auto; box-shadow: 0 4px 6px -1px rgba(0,0,0,0.3); }
    h1 { margin-top: 0; color: #38bdf8; font-size: 24px; }
    .badge { display: inline-block; padding: 4px 10px; border-radius: 6px; font-size: 12px; font-weight: bold; background: #0284c7; color: #fff; margin-bottom: 16px; margin-right: 6px; }
    .port-badge { background: #10b981; }
    code { background: #0f172a; padding: 3px 6px; border-radius: 4px; color: #38bdf8; font-size: 13px; }
    pre { background: #0f172a; padding: 12px; border-radius: 8px; overflow-x: auto; color: #cbd5e1; font-size: 13px; }
    ul { padding-left: 20px; line-height: 1.6; }
    li { margin-bottom: 6px; }
  </style>
</head>
<body>
  <div class="card">
    <h1>🚀 Tally ERP MCP Server</h1>
    <span class="badge">Version %s</span>
    <span class="badge port-badge">Port %d</span>
    <p>This server bridges AI agents and MCP clients across your local network directly into Tally ERP 9 / TallyPrime.</p>
    
    <h3>Network Endpoints</h3>
    <ul>
      <li><strong>Streamable HTTP Endpoint:</strong> <code>/mcp</code> <span style="color:#38bdf8;">(Recommended - MCP Spec 2025-03-26)</span></li>
      <li><strong>MCP SSE Endpoint:</strong> <code>/sse</code> (Legacy SSE)</li>
      <li><strong>MCP Message Endpoint:</strong> <code>/message</code></li>
      <li><strong>PDF Downloads Endpoint:</strong> <code>/files/</code></li>
      <li><strong>Health Check:</strong> <code>/health</code></li>
    </ul>

    <h3>Configured Target</h3>
    <ul>
      <li><strong>Tally URL:</strong> <code>%s</code></li>
      <li><strong>Tally Status:</strong> %s</li>
      <li><strong>Auto-start Tally:</strong> %s</li>
      <li><strong>Authentication:</strong> %s</li>
      <li><strong>1erp.work Cloud Relay:</strong> %s</li>
      <li><strong>Auto-Update:</strong> %s</li>
    </ul>

    <h3>Modern MCP Client Configuration (Cursor / Windsurf / VS Code):</h3>
    <pre>{
  "mcpServers": {
    "tally": {
      "url": "http://&lt;server-ip&gt;:%d/mcp"
    }
  }
}</pre>

    <h3>Legacy SSE Client Configuration (Claude Desktop):</h3>
    <pre>{
  "mcpServers": {
    "tally": {
      "url": "http://&lt;server-ip&gt;:%d/sse"
    }
  }
}</pre>
  </div>
</body>
</html>`, s.version, port, s.tallyClient.BaseURL(), func() string {
			if s.tallyClient.IsRunning(r.Context()) {
				return `<span style="color:#10b981;">● Connected (Running)</span>`
			}
			return `<span style="color:#f59e0b;">○ Not Running (Use 'tally_start' tool or tray to launch)</span>`
		}(), func() string {
			if s.tallyClient.AutoStartEnabled() {
				return `<span style="color:#10b981;">Enabled (auto-launches when needed)</span>`
			}
			return "Disabled"
		}(), func() string {
			if s.cfg.Auth.Enabled {
				return "Enabled (API Key required)"
			}
			return "Disabled (Open LAN)"
		}(), func() string {
			if !s.cfg.Relay.Enabled {
				return "Disabled in config.yaml"
			}
			rel := s.getRelayStatus()
			if rel == nil {
				return `<span style="color:#94a3b8;">○ Not connected (Right-click tray → 'Log in to 1erp.work...' or run <code>--1erp-login</code>)</span>`
			}
			mode := "read-only"
			if rel.AllowWrites {
				mode = "read-write"
			}
			switch rel.State {
			case relay.StateConnected:
				return fmt.Sprintf(`<span style="color:#10b981;">● Connected (%s)</span>`, mode)
			case relay.StateConnecting:
				return `<span style="color:#38bdf8;">● Connecting...</span>`
			default:
				if rel.LoggedIn {
					return `<span style="color:#f59e0b;">○ Reconnecting...</span>`
				}
				return `<span style="color:#94a3b8;">○ Not connected (Right-click tray → 'Log in to 1erp.work...' or run <code>--1erp-login</code>)</span>`
			}
		}(), func() string {
			upd := s.getUpdaterStatus()
			if upd == nil {
				return "Not configured"
			}
			switch upd.State {
			case updater.StateError:
				return fmt.Sprintf(`<span style="color:#ef4444;">⚠️ Error (%s): %s</span>`, html.EscapeString(upd.LatestVersion), html.EscapeString(upd.LastError))
			case updater.StateUpdateAvailable:
				return fmt.Sprintf(`<span style="color:#38bdf8;">⬆ Update available: %s</span>`, html.EscapeString(upd.LatestVersion))
			case updater.StateDownloading, updater.StateInstalling, updater.StateRestarting:
				return fmt.Sprintf(`<span style="color:#38bdf8;">⟳ %s (%s)</span>`, html.EscapeString(string(upd.State)), html.EscapeString(upd.LatestVersion))
			case updater.StateUpToDate:
				return `<span style="color:#10b981;">● Up to date</span>`
			default:
				return fmt.Sprintf("Idle (%s)", html.EscapeString(string(upd.State)))
			}
		}(), port, port)
	})

	connCtx, cancelConns := context.WithCancel(context.Background())
	defer cancelConns()

	httpServer := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context {
			return connCtx
		},
	}

	// Server shutdown channels
	serverErr := make(chan error, 1)
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		log.Printf("[INFO] MCP Server listening on http://%s (Streamable HTTP: http://%s/mcp, SSE: http://%s/sse)", addr, addr, addr)
		if err := httpServer.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	select {
	case <-ctx.Done():
		log.Println("[INFO] Shutting down MCP server and closing active client connections...")
		httpServer.SetKeepAlivesEnabled(false)

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// Terminate active SSE and Streamable HTTP sessions immediately so streaming
		// clients don't stall http.Server.Shutdown until timeout.
		sseServer.CloseSessions()
		_ = streamableServer.Shutdown(shutdownCtx)

		shutdownDone := make(chan error, 1)
		go func() {
			shutdownDone <- httpServer.Shutdown(shutdownCtx)
		}()

		// Re-drain any streaming sessions that raced in right before the listener closed.
		drainTicker := time.NewTicker(25 * time.Millisecond)
		var shutdownErr error
	drainLoop:
		for {
			select {
			case shutdownErr = <-shutdownDone:
				break drainLoop
			case <-drainTicker.C:
				sseServer.CloseSessions()
				streamableServer.CloseSessions(shutdownCtx)
			case <-shutdownCtx.Done():
				shutdownErr = shutdownCtx.Err()
				break drainLoop
			}
		}
		drainTicker.Stop()

		cancelConns()
		if shutdownErr != nil {
			log.Printf("[WARN] Graceful HTTP drain timed out (%v); force-closing remaining connections.", shutdownErr)
			_ = httpServer.Close()
		}

		// Wait until Serve() has fully returned so the TCP listener is guaranteed released.
		select {
		case <-serveDone:
		case <-time.After(1 * time.Second):
		}
		return nil
	case err := <-serverErr:
		sseServer.CloseSessions()
		_ = streamableServer.Shutdown(context.Background())
		return err
	}
}

type ctxKeyRequestBaseURL struct{}

func withRequestBaseURL(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "" {
			scheme := "http"
			if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
				scheme = "https"
			}
			ctx := context.WithValue(r.Context(), ctxKeyRequestBaseURL{}, scheme+"://"+r.Host)
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}

func requestBaseURLFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(ctxKeyRequestBaseURL{}).(string); ok {
		return v
	}
	return ""
}

// noDirListingFileServer serves files from dir while blocking directory listings (returning 404).
func noDirListingFileServer(dir string) http.Handler {
	fs := http.FileServer(http.Dir(dir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cleanPath := strings.TrimPrefix(filepath.Clean("/"+r.URL.Path), "/")
		if cleanPath == "" || cleanPath == "." || strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		fullPath := filepath.Join(dir, filepath.FromSlash(cleanPath))
		if fi, err := os.Stat(fullPath); err == nil && fi.IsDir() {
			http.NotFound(w, r)
			return
		}
		fs.ServeHTTP(w, r)
	})
}

// startPeriodicPDFPruner prunes expired temp PDFs immediately and repeats on interval until ctx is done.
func startPeriodicPDFPruner(ctx context.Context, dir string, maxAge, interval time.Duration) {
	PruneTempPDFs(dir, maxAge)
	if interval <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				PruneTempPDFs(dir, maxAge)
			}
		}
	}()
}

// PruneTempPDFs removes PDF files in dir older than maxAge.
func PruneTempPDFs(dir string, maxAge time.Duration) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-maxAge)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".pdf") {
			continue
		}
		if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}
