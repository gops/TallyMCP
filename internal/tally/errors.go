package tally

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

// TallyErrorCode classifies failures communicating with TallyPrime / Tally ERP 9.
type TallyErrorCode string

const (
	// ErrCodeUnreachable indicates Tally is not running or its XML port cannot be reached (connection refused / dial timeout).
	ErrCodeUnreachable TallyErrorCode = "TALLY_UNREACHABLE"
	// ErrCodeQueryTimeout indicates TCP connection succeeded, but Tally timed out computing headers or streaming the response body.
	ErrCodeQueryTimeout TallyErrorCode = "TALLY_QUERY_TIMEOUT"
	// ErrCodeQueueTimeout indicates the caller timed out waiting in TallyMCP's local serial execution queue.
	ErrCodeQueueTimeout TallyErrorCode = "TALLY_QUEUE_TIMEOUT"
	// ErrCodeXMLError indicates Tally returned an application/TDL XML error or malformed XML.
	ErrCodeXMLError TallyErrorCode = "TALLY_XML_ERROR"
	// ErrCodeCompanyNotLoaded indicates Tally reported that the target company is not loaded / open / found.
	ErrCodeCompanyNotLoaded TallyErrorCode = "TALLY_COMPANY_NOT_LOADED"
	// ErrCodeHTTPError indicates an unexpected HTTP status or transport failure after connecting.
	ErrCodeHTTPError TallyErrorCode = "TALLY_HTTP_ERROR"
	// ErrCodeResponseTooLarge indicates Tally's XML response exceeded the safety size limit.
	ErrCodeResponseTooLarge TallyErrorCode = "TALLY_RESPONSE_TOO_LARGE"
	// ErrCodeCanceled indicates the caller explicitly canceled the request context.
	ErrCodeCanceled TallyErrorCode = "TALLY_REQUEST_CANCELED"
)

// Request execution phases reported in structured error diagnostics.
const (
	PhaseQueue           = "queue"
	PhaseDial            = "dial"
	PhaseAwaitingHeaders = "awaiting_headers"
	PhaseReadingBody     = "reading_body"
	PhaseTallyResponse   = "tally_response"
	PhaseParsingXML      = "parsing_xml"
)

// TallyError is a structured, single-line diagnostic error for Tally XML queries and 1ERP sync runs.
type TallyError struct {
	Code            TallyErrorCode
	Message         string
	Operation       string
	Params          string
	Endpoint        string
	Phase           string
	Elapsed         time.Duration
	Timeout         time.Duration
	QueueWait       time.Duration
	BytesReceived   int
	HeldBy          string
	HeldFor         time.Duration
	ResponseSnippet string
	Cause           error
}

// Error formats a concise single-line diagnostic string suitable for 1ERP error banners and logs.
func (e *TallyError) Error() string {
	var b strings.Builder
	code := e.Code
	if code == "" {
		code = ErrCodeHTTPError
	}
	fmt.Fprintf(&b, "[%s] %s", code, sanitizeSingleLine(e.Message))

	if e.Operation != "" || e.Params != "" {
		b.WriteString(" | ")
		if e.Operation != "" {
			fmt.Fprintf(&b, "op=%s", sanitizeSingleLine(e.Operation))
			if e.Params != "" {
				b.WriteByte(' ')
			}
		}
		if e.Params != "" {
			b.WriteString(sanitizeSingleLine(e.Params))
		}
	}

	b.WriteString(" | ")
	if e.Phase != "" {
		fmt.Fprintf(&b, "phase=%s ", e.Phase)
	}
	fmt.Fprintf(&b, "elapsed=%s timeout=%s queue_wait=%s bytes=%d",
		formatDiagDuration(e.Elapsed),
		formatDiagDuration(e.Timeout),
		formatDiagDuration(e.QueueWait),
		e.BytesReceived,
	)

	if e.Endpoint != "" && !strings.Contains(e.Message, e.Endpoint) {
		fmt.Fprintf(&b, " url=%s", sanitizeSingleLine(e.Endpoint))
	}
	if e.ResponseSnippet != "" {
		fmt.Fprintf(&b, " | snippet=%q", sanitizeSingleLine(e.ResponseSnippet))
	}
	return b.String()
}

// Unwrap returns the underlying cause error for errors.Is / errors.As compatibility.
func (e *TallyError) Unwrap() error {
	return e.Cause
}

// ErrorCodeOf extracts the TallyErrorCode from err, or returns "UNKNOWN" if err is not a *TallyError.
func ErrorCodeOf(err error) string {
	if err == nil {
		return "none"
	}
	var te *TallyError
	if errors.As(err, &te) && te.Code != "" {
		return string(te.Code)
	}
	return "UNKNOWN"
}

func formatDiagDuration(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	if d >= time.Second && d%time.Second == 0 {
		return fmt.Sprintf("%ds", int64(d/time.Second))
	}
	return fmt.Sprintf("%.2fs", d.Seconds())
}

func sanitizeSingleLine(s string) string {
	if !strings.ContainsAny(s, "\r\n\t") {
		return strings.TrimSpace(s)
	}
	r := strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ")
	out := r.Replace(s)
	return strings.Join(strings.Fields(out), " ")
}

func truncateSnippet(raw []byte, maxLen int) string {
	if maxLen <= 0 {
		maxLen = 200
	}
	s := sanitizeSingleLine(string(raw))
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

func isDialNetError(err error) bool {
	if err == nil {
		return false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	return false
}

func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "deadline exceeded") ||
		strings.Contains(lower, "timed out") ||
		strings.Contains(lower, "client.timeout") ||
		strings.Contains(lower, "i/o timeout")
}

func isCompanyNotLoadedError(errMsg string) bool {
	lower := strings.ToLower(errMsg)
	if !strings.Contains(lower, "company") {
		return false
	}
	return strings.Contains(lower, "not open") ||
		strings.Contains(lower, "not loaded") ||
		strings.Contains(lower, "does not exist") ||
		strings.Contains(lower, "not exist") ||
		strings.Contains(lower, "could not find") ||
		strings.Contains(lower, "cannot find") ||
		strings.Contains(lower, "not found") ||
		strings.Contains(lower, "no company")
}

func deriveXMLOperationName(xmlContent string) string {
	// Fast path: extract <ID>...</ID> tag from Tally XML envelope header.
	upper := strings.ToUpper(xmlContent)
	start := strings.Index(upper, "<ID>")
	if start >= 0 {
		valStart := start + 4
		end := strings.Index(upper[valStart:], "</ID>")
		if end > 0 && end <= 80 {
			id := strings.TrimSpace(xmlContent[valStart : valStart+end])
			if id != "" {
				return id
			}
		}
	}
	return "tally_xml_query"
}
