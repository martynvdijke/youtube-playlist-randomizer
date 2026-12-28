package handlers

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/martynvdijke/youtube-playlist-randomizer/internal/audit"
	"github.com/martynvdijke/youtube-playlist-randomizer/internal/store"
)

// auditResponseWriter records the HTTP status written by the wrapped handler.
type auditResponseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *auditResponseWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *auditResponseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	return w.ResponseWriter.Write(b)
}

// auditableRequest reports whether a request is a state-changing request that
// must be audited even when no handler records a richer event. Every
// non-read method is included, plus the state-changing OAuth callback GET.
func auditableRequest(r *http.Request) bool {
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return r.URL.Path == "/callback"
	default:
		return true
	}
}

// AuditMiddleware guarantees that every mutating request produces an audit
// record. Handlers with rich business context record explicitly and mark the
// request as audited; anything else (including auth denials and CSRF
// rejections) gets a generic fallback row after the response.
func (h *Handlers) AuditMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !auditableRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		ctx, state := audit.WithState(r.Context())
		r = r.WithContext(ctx)

		rec := &auditResponseWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)

		if state.Recorded() {
			return
		}
		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		route := audit.RouteTemplate(r.URL.Path)
		actor := h.resolveAuditActor(r)
		actorName := actor.ActorUsername
		if actorName == "" {
			actorName = actor.ActorType
		}
		action := "http." + strings.ToLower(r.Method) + "." + route
		summary := actorName + " " + strings.ToUpper(r.Method) + " " + r.URL.Path + " -> " + http.StatusText(status)
		if http.StatusText(status) == "" {
			summary += " (" + itoa(status) + ")"
		}
		h.auditAs(r, actor, action, "http_route", route, summary, map[string]any{
			"method":      r.Method,
			"path":        r.URL.Path,
			"route":       route,
			"http_status": status,
		}, audit.OutcomeForStatus(status), status)
	})
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// adminActorFor builds the fixed admin actor snapshot for this single-admin
// app with the given auth method.
func adminActorFor(r *http.Request, authMethod string) store.AuditEntry {
	entry := store.AuditEntry{
		ActorType:     "admin",
		ActorID:       "admin",
		ActorUsername: "admin",
		ActorRole:     "admin",
		AuthMethod:    authMethod,
	}
	if r != nil {
		entry.IP = audit.ClientIP(r)
		entry.UserAgent = audit.TruncateUserAgent(r.UserAgent())
	}
	return entry
}

// resolveAuditActor determines the actor and auth method for a request using
// the same rules as AuthMiddleware. There is no user table in this app: the
// single admin account is snapshotted as actor_id/actor_username/actor_role
// "admin", with auth_method "password" for a session cookie and "loopback"
// for the password-less local fallback.
func (h *Handlers) resolveAuditActor(r *http.Request) store.AuditEntry {
	entry := store.AuditEntry{
		IP:        audit.ClientIP(r),
		UserAgent: audit.TruncateUserAgent(r.UserAgent()),
	}
	if h.adminPassword == "" {
		if audit.IsLoopbackRequest(r) {
			entry.ActorType = "admin"
			entry.ActorID = "admin"
			entry.ActorUsername = "admin"
			entry.ActorRole = "admin"
			entry.AuthMethod = "loopback"
			return entry
		}
		entry.ActorType = "anonymous"
		entry.AuthMethod = "none"
		return entry
	}
	if h.validSession(r) {
		entry.ActorType = "admin"
		entry.ActorID = "admin"
		entry.ActorUsername = "admin"
		entry.ActorRole = "admin"
		entry.AuthMethod = "password"
		return entry
	}
	entry.ActorType = "anonymous"
	entry.AuthMethod = "none"
	return entry
}

// audit records an explicit audit event for r with the resolved actor.
func (h *Handlers) audit(r *http.Request, action, entityType, entityID, summary string, metadata map[string]any, status string, httpStatus int) {
	h.auditAs(r, h.resolveAuditActor(r), action, entityType, entityID, summary, metadata, status, httpStatus)
}

// auditAs records an explicit audit event for r with a caller-supplied actor
// snapshot (used for failed logins, OAuth callbacks and MCP bearer traffic).
func (h *Handlers) auditAs(r *http.Request, actor store.AuditEntry, action, entityType, entityID, summary string, metadata map[string]any, status string, httpStatus int) {
	if h == nil || h.store == nil {
		if r != nil {
			audit.MarkRecorded(r)
		}
		return
	}
	entry := actor
	entry.Action = action
	entry.EntityType = entityType
	entry.EntityID = entityID
	entry.Summary = summary
	entry.Metadata = marshalAuditMetadata(metadata)
	entry.Status = status
	entry.HTTPStatus = httpStatus
	if entry.ActorType == "" {
		entry.ActorType = "system"
	}
	if entry.AuthMethod == "" {
		entry.AuthMethod = "none"
	}
	if entry.Status == "" {
		entry.Status = store.AuditStatusSuccess
	}
	if entry.IP == "" && r != nil {
		entry.IP = audit.ClientIP(r)
	}
	if entry.UserAgent == "" && r != nil {
		entry.UserAgent = audit.TruncateUserAgent(r.UserAgent())
	}
	_ = audit.Record(h.store, r, entry)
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

// mcpWriteToolActions maps MCP write tools to stable audit actions.
var mcpWriteToolActions = map[string]string{
	"start_randomize_job": "mcp.job.start_randomize",
	"resume_job":          "mcp.job.resume",
	"undo_job":            "mcp.job.undo",
	"archive_job":         "mcp.job.archive",
	"delete_job":          "mcp.job.delete",
}

func (h *Handlers) auditMCPUnauthorized(r *http.Request) {
	actor := store.AuditEntry{
		ActorType:  "anonymous",
		AuthMethod: "none",
		IP:         audit.ClientIP(r),
		UserAgent:  audit.TruncateUserAgent(r.UserAgent()),
	}
	h.auditAs(r, actor, "auth.mcp.unauthorized", "api_token", "mcp",
		"MCP request rejected: missing or invalid bearer token",
		map[string]any{"reason": "invalid_bearer_token"}, store.AuditStatusDenied, http.StatusUnauthorized)
}

// auditMCPToolCall records an audit entry for mutating MCP tool calls. The
// bearer token itself is never recorded.
func (h *Handlers) auditMCPToolCall(r *http.Request, req rpcRequest, result any, rpcErr *rpcError) {
	if req.Method != "tools/call" {
		return
	}
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return
	}
	action, ok := mcpWriteToolActions[params.Name]
	if !ok {
		return
	}

	var args struct {
		JobID       string   `json:"jobId"`
		PlaylistID  string   `json:"playlistId"`
		PlaylistIDs []string `json:"playlistIds"`
		NewName     string   `json:"newName"`
	}
	_ = json.Unmarshal(params.Arguments, &args)

	entityID := strings.TrimSpace(args.JobID)
	metadata := map[string]any{"tool": params.Name}
	summary := "mcp API token called " + params.Name
	if entityID != "" {
		metadata["job_id"] = entityID
		summary = "mcp API token called " + params.Name + " for job " + entityID
	}
	if params.Name == "start_randomize_job" {
		ids := args.PlaylistIDs
		if len(ids) == 0 && args.PlaylistID != "" {
			ids = []string{args.PlaylistID}
		}
		metadata["source_playlist_ids"] = ids
		metadata["source_playlist_count"] = len(ids)
		metadata["target_playlist_name"] = args.NewName
		summary = "mcp API token started randomize job (" + args.NewName + ")"
		if res, ok := result.(map[string]any); ok {
			if sc, ok := res["structuredContent"].(map[string]any); ok {
				if id, ok := sc["jobId"].(string); ok && id != "" {
					entityID = id
					metadata["job_id"] = id
					summary = "mcp API token started randomize job " + id + " (" + args.NewName + ")"
				}
				if st, ok := sc["status"].(string); ok {
					metadata["status"] = st
				}
			}
		}
	}

	status := store.AuditStatusSuccess
	if rpcErr != nil {
		status = store.AuditStatusFailure
		if strings.Contains(strings.ToLower(rpcErr.Message), "disabled") {
			status = store.AuditStatusDenied
		}
		metadata["error"] = rpcErr.Message
	} else if res, ok := result.(map[string]any); ok {
		if isErr, _ := res["isError"].(bool); isErr {
			status = store.AuditStatusFailure
			metadata["error"] = "tool call failed"
		}
	}

	actor := store.AuditEntry{
		ActorType:     "api_token",
		ActorID:       "mcp",
		ActorUsername: "mcp",
		ActorRole:     "api",
		AuthMethod:    "bearer",
		IP:            audit.ClientIP(r),
		UserAgent:     audit.TruncateUserAgent(r.UserAgent()),
	}
	h.auditAs(r, actor, action, "job", entityID, summary, metadata, status, http.StatusOK)
}
