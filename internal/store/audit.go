package store

import (
	"encoding/json"
	"strings"
	"time"
)

// Audit outcome values.
const (
	AuditStatusSuccess = "success"
	AuditStatusFailure = "failure"
	AuditStatusDenied  = "denied"
)

// AuditEntry is one append-only audit trail record. Field names mirror the
// cross-project audit logging contract.
type AuditEntry struct {
	ID            int64  `json:"id"`
	CreatedAt     string `json:"created_at"`
	ActorType     string `json:"actor_type"`
	ActorID       string `json:"actor_id"`
	ActorUsername string `json:"actor_username"`
	ActorRole     string `json:"actor_role"`
	AuthMethod    string `json:"auth_method"`
	IP            string `json:"ip"`
	UserAgent     string `json:"user_agent"`
	Action        string `json:"action"`
	EntityType    string `json:"entity_type"`
	EntityID      string `json:"entity_id"`
	Summary       string `json:"summary"`
	Metadata      string `json:"metadata"`
	Status        string `json:"status"`
	HTTPStatus    int    `json:"http_status"`
}

// AuditFilter selects audit entries for ListAudit. Zero values mean "no
// filter". From and To accept a date (YYYY-MM-DD) or an RFC3339 timestamp.
type AuditFilter struct {
	Actor      string
	Action     string
	EntityType string
	EntityID   string
	IP         string
	Status     string
	From       string
	To         string
	Limit      int
	Offset     int
}

// RecordAudit appends one entry to the audit trail. It fills in defaults so
// callers can supply only the fields they know.
func (s *Store) RecordAudit(entry AuditEntry) error {
	if entry.CreatedAt == "" {
		entry.CreatedAt = nowRFC3339()
	}
	if entry.ActorType == "" {
		entry.ActorType = "system"
	}
	if entry.AuthMethod == "" {
		entry.AuthMethod = "none"
	}
	if entry.Status == "" {
		entry.Status = AuditStatusSuccess
	}
	if entry.Metadata == "" || !json.Valid([]byte(entry.Metadata)) {
		entry.Metadata = "{}"
	}
	entry.UserAgent = truncateText(entry.UserAgent, 256)
	entry.IP = truncateText(entry.IP, 64)

	_, err := s.db.Exec(`INSERT INTO audit_log
		(created_at, actor_type, actor_id, actor_username, actor_role, auth_method, ip, user_agent,
		 action, entity_type, entity_id, summary, metadata, status, http_status)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		entry.CreatedAt, entry.ActorType, entry.ActorID, entry.ActorUsername, entry.ActorRole,
		entry.AuthMethod, entry.IP, entry.UserAgent, entry.Action, entry.EntityType, entry.EntityID,
		entry.Summary, entry.Metadata, entry.Status, entry.HTTPStatus)
	return err
}

const auditColumns = `id, created_at, actor_type, actor_id, actor_username, actor_role, auth_method,
	ip, user_agent, action, entity_type, entity_id, summary, metadata, status, http_status`

// ListAudit returns audit entries matching filter, newest first.
func (s *Store) ListAudit(filter AuditFilter) ([]AuditEntry, error) {
	query := `SELECT ` + auditColumns + ` FROM audit_log WHERE 1=1`
	args := []any{}

	if filter.Actor != "" {
		query += ` AND (actor_username LIKE '%' || ? || '%' OR actor_id LIKE '%' || ? || '%')`
		args = append(args, filter.Actor, filter.Actor)
	}
	if filter.Action != "" {
		if strings.Contains(filter.Action, "%") {
			query += ` AND action LIKE ?`
		} else {
			query += ` AND action = ?`
		}
		args = append(args, filter.Action)
	}
	if filter.EntityType != "" {
		query += ` AND entity_type = ?`
		args = append(args, filter.EntityType)
	}
	if filter.EntityID != "" {
		query += ` AND entity_id = ?`
		args = append(args, filter.EntityID)
	}
	if filter.IP != "" {
		query += ` AND ip = ?`
		args = append(args, filter.IP)
	}
	if filter.Status != "" {
		query += ` AND status = ?`
		args = append(args, filter.Status)
	}
	if filter.From != "" {
		query += ` AND created_at >= ?`
		args = append(args, normalizeAuditTime(filter.From, false))
	}
	if filter.To != "" {
		query += ` AND created_at <= ?`
		args = append(args, normalizeAuditTime(filter.To, true))
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	query += ` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	entries := make([]AuditEntry, 0)
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(&e.ID, &e.CreatedAt, &e.ActorType, &e.ActorID, &e.ActorUsername,
			&e.ActorRole, &e.AuthMethod, &e.IP, &e.UserAgent, &e.Action, &e.EntityType,
			&e.EntityID, &e.Summary, &e.Metadata, &e.Status, &e.HTTPStatus); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// normalizeAuditTime turns a date or timestamp filter into the UTC RFC3339
// form stored in audit_log.created_at. Unparseable input is returned as-is.
func normalizeAuditTime(value string, endOfDay bool) string {
	value = strings.TrimSpace(value)
	if t, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	if t, err := time.Parse("2006-01-02", value); err == nil {
		if endOfDay {
			return t.Format("2006-01-02") + "T23:59:59Z"
		}
		return t.Format("2006-01-02") + "T00:00:00Z"
	}
	return value
}

func truncateText(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}
