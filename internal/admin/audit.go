package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/martynvdijke/youtube-playlist-randomizer/internal/audit"
	"github.com/martynvdijke/youtube-playlist-randomizer/internal/store"
)

// auditEntryData is the view model for one audit row in the admin viewer.
type auditEntryData struct {
	CreatedAt     string
	ActorType     string
	ActorID       string
	ActorUsername string
	ActorRole     string
	AuthMethod    string
	IP            string
	UserAgent     string
	Action        string
	EntityType    string
	EntityID      string
	Summary       string
	Metadata      string
	Status        string
	HTTPStatus    int
}

type auditViewerData struct {
	Total      int
	Entries    []auditEntryData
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

type auditAPIResponse struct {
	Entries []store.AuditEntry `json:"entries"`
	Count   int                `json:"count"`
	Limit   int                `json:"limit"`
	Offset  int                `json:"offset"`
}

// jsonObjectKeys returns the sorted top-level key names of a JSON object
// body without exposing any of its values (which may be secrets).
func jsonObjectKeys(body []byte) []string {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return []string{}
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func marshalAuditMetadata(metadata map[string]any) string {
	if len(metadata) == 0 {
		return "{}"
	}
	b, err := json.Marshal(metadata)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func adminAuditAuthMethod(r *http.Request) string {
	if r == nil {
		return "none"
	}
	if _, err := r.Cookie("ypr_session"); err == nil {
		return "password"
	}
	if audit.IsLoopbackRequest(r) {
		return "loopback"
	}
	return "none"
}

// recordAudit writes an explicit settings audit event. Callers must pass only
// allow-listed, non-secret metadata (never API keys, tokens, passwords or
// header values).
func (h *Handlers) recordAudit(r *http.Request, action, entityID, summary string, metadata map[string]any, status string, httpStatus int) {
	if h == nil || h.store == nil {
		audit.MarkRecorded(r)
		return
	}
	if status == "" {
		status = store.AuditStatusSuccess
	}
	entry := store.AuditEntry{
		ActorType:     "admin",
		ActorID:       "admin",
		ActorUsername: "admin",
		ActorRole:     "admin",
		AuthMethod:    adminAuditAuthMethod(r),
		Action:        action,
		EntityType:    "settings",
		EntityID:      entityID,
		Summary:       summary,
		Metadata:      marshalAuditMetadata(metadata),
		Status:        status,
		HTTPStatus:    httpStatus,
	}
	_ = audit.Record(h.store, r, entry)
}

func parseAuditFilter(r *http.Request, defaultLimit int) (store.AuditFilter, int, int) {
	q := r.URL.Query()
	limit := defaultLimit
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 500 {
		limit = 500
	}
	offset := 0
	if v := q.Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			offset = n
		}
	}
	filter := store.AuditFilter{
		Actor:      strings.TrimSpace(q.Get("actor")),
		Action:     strings.TrimSpace(q.Get("action")),
		EntityType: strings.TrimSpace(q.Get("entity_type")),
		EntityID:   strings.TrimSpace(q.Get("entity_id")),
		IP:         strings.TrimSpace(q.Get("ip")),
		Status:     strings.TrimSpace(q.Get("status")),
		From:       strings.TrimSpace(q.Get("from")),
		To:         strings.TrimSpace(q.Get("to")),
		Limit:      limit,
		Offset:     offset,
	}
	return filter, limit, offset
}

// HandleAuditAPI returns audit entries as JSON, newest first, with filters:
// actor, action, entity_type, entity_id, ip, status, from, to, limit, offset.
func (h *Handlers) HandleAuditAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	filter, limit, offset := parseAuditFilter(r, 100)
	entries, err := h.store.ListAudit(filter)
	if err != nil {
		if h.logger != nil {
			h.logger.Errorc(r.Context(), "Failed to query audit log", "error", err.Error())
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"error":"internal error"}`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(auditAPIResponse{
		Entries: entries,
		Count:   len(entries),
		Limit:   limit,
		Offset:  offset,
	})
}

// HandleAuditHTML renders the admin audit viewer HTML fragment.
func (h *Handlers) HandleAuditHTML(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	filter, limit, offset := parseAuditFilter(r, 200)
	entries, err := h.store.ListAudit(filter)
	if err != nil {
		if h.logger != nil {
			h.logger.Errorc(r.Context(), "Failed to query audit log", "error", err.Error())
		}
		http.Error(w, "Internal error", http.StatusInternalServerError)
		return
	}

	rows := make([]auditEntryData, 0, len(entries))
	for _, e := range entries {
		rows = append(rows, auditEntryData{
			CreatedAt:     e.CreatedAt,
			ActorType:     e.ActorType,
			ActorID:       e.ActorID,
			ActorUsername: e.ActorUsername,
			ActorRole:     e.ActorRole,
			AuthMethod:    e.AuthMethod,
			IP:            e.IP,
			UserAgent:     e.UserAgent,
			Action:        e.Action,
			EntityType:    e.EntityType,
			EntityID:      e.EntityID,
			Summary:       e.Summary,
			Metadata:      truncateAttrs(e.Metadata, 200),
			Status:        e.Status,
			HTTPStatus:    e.HTTPStatus,
		})
	}

	w.Header().Set("Content-Type", "text/html")
	adminTmpl.ExecuteTemplate(w, "auditViewer", auditViewerData{
		Total:      len(rows),
		Entries:    rows,
		Actor:      filter.Actor,
		Action:     filter.Action,
		EntityType: filter.EntityType,
		EntityID:   filter.EntityID,
		IP:         filter.IP,
		Status:     filter.Status,
		From:       filter.From,
		To:         filter.To,
		Limit:      limit,
		Offset:     offset,
	})
}
