package tally

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// AuditEntry records a structured audit trail event for any mutating Tally operation or dry-run preview.
type AuditEntry struct {
	Timestamp         string   `json:"timestamp"`
	Company           string   `json:"company,omitempty"`
	Operation         string   `json:"operation"`
	DryRun            bool     `json:"dry_run"`
	Status            string   `json:"status"` // "preview", "applied", "rejected"
	AffectedMasterIDs []string `json:"affected_master_ids,omitempty"`
	AffectedLedgers   []string `json:"affected_ledgers,omitempty"`
	Before            any      `json:"before,omitempty"`
	After             any      `json:"after,omitempty"`
	Error             string   `json:"error,omitempty"`
}

const maxRetainedAuditEntries = 200

func (c *Client) emitAudit(entry AuditEntry) {
	if entry.Timestamp == "" {
		entry.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}
	if entry.Company == "" {
		entry.Company = c.defaultCompany
	}

	b, err := json.Marshal(entry)
	if err == nil {
		log.Printf("[AUDIT] %s", string(b))
	}

	c.auditMu.Lock()
	if len(c.auditLogs) >= maxRetainedAuditEntries {
		c.auditLogs = append(c.auditLogs[1:], entry)
	} else {
		c.auditLogs = append(c.auditLogs, entry)
	}
	if err == nil && c.auditLogFile != "" {
		if dir := filepath.Dir(c.auditLogFile); dir != "" && dir != "." {
			_ = os.MkdirAll(dir, 0o755)
		}
		if f, fErr := os.OpenFile(c.auditLogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); fErr == nil {
			_, _ = f.Write(append(b, '\n'))
			_ = f.Close()
		} else {
			log.Printf("[WARN] failed to write audit log file %q: %v", c.auditLogFile, fErr)
		}
	}
	c.auditMu.Unlock()
}

// AuditLogs returns a copy of recent structured audit log entries recorded by this client.
func (c *Client) AuditLogs() []AuditEntry {
	c.auditMu.Lock()
	defer c.auditMu.Unlock()
	return slices.Clone(c.auditLogs)
}

// QueryAuditLogs returns recent audit entries filtered by optional operation and status, newest first.
func (c *Client) QueryAuditLogs(limit int, operation, status string) []AuditEntry {
	all := c.AuditLogs()
	opFilter := strings.ToLower(strings.TrimSpace(operation))
	stFilter := strings.ToLower(strings.TrimSpace(status))
	if limit <= 0 {
		limit = 50
	}
	if limit > maxRetainedAuditEntries {
		limit = maxRetainedAuditEntries
	}

	out := make([]AuditEntry, 0, min(limit, len(all)))
	for i := len(all) - 1; i >= 0; i-- {
		e := all[i]
		if opFilter != "" && !strings.EqualFold(e.Operation, opFilter) {
			continue
		}
		if stFilter != "" && !strings.EqualFold(e.Status, stFilter) {
			continue
		}
		out = append(out, e)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// checkPeriodLock verifies that voucherDate is strictly after the configured locked_before_date.
func (c *Client) checkPeriodLock(company, voucherDate, operation string, dryRun bool) error {
	lockDate := CleanDate(c.lockedBeforeDate)
	if lockDate == "" {
		return nil
	}
	cleanVDate := CleanDate(voucherDate)
	if cleanVDate == "" {
		return nil
	}
	if cleanVDate <= lockDate {
		errMsg := fmt.Sprintf("period locked: cannot %s voucher dated %s on or before locked_before_date %s", operation, cleanVDate, lockDate)
		c.emitAudit(AuditEntry{
			Company:   company,
			Operation: operation,
			DryRun:    dryRun,
			Status:    "rejected",
			Error:     errMsg,
		})
		return fmt.Errorf("%s", errMsg)
	}
	return nil
}
