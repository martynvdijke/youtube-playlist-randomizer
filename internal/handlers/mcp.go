package handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/martynvdijke/youtube-playlist-randomizer/internal/audit"
	"github.com/martynvdijke/youtube-playlist-randomizer/internal/job"
	"github.com/martynvdijke/youtube-playlist-randomizer/internal/models"
	"github.com/martynvdijke/youtube-playlist-randomizer/internal/store"
)

const (
	mcpServerName       = "youtube-playlist-randomizer"
	mcpServerVersion    = "1.0.0"
	mcpLegacyProtocol   = "2025-11-25"
	mcpMaxRequestBody   = 4 << 20
	mcpDefaultListLimit = 50
	mcpMaxListLimit     = 200
	mcpMaxJobLimit      = 100
	mcpMaxLogLimit      = 200
)

// mcpSupportedLegacyProtocols lists the MCP revisions this server's initialize
// handshake supports. Unknown versions fall back to the latest one.
var mcpSupportedLegacyProtocols = []string{
	"2024-11-05",
	"2025-03-26",
	"2025-06-18",
	"2025-11-25",
}

// mcpYouTube is the subset of the YouTube client the MCP server needs. Keeping
// it an interface lets tests substitute a stub without network.
type mcpYouTube interface {
	GetPlaylists(ctx context.Context) ([]models.Playlist, error)
	GetPlaylistItems(ctx context.Context, playlistID string) ([]models.PlayListItem, error)
	DeletePlaylist(ctx context.Context, playlistID string) error
}

// mcpJobRunner is the subset of the job runner used by MCP write tools. The
// concrete *job.Runner satisfies it; tests can substitute a stub.
type mcpJobRunner interface {
	Run(ctx context.Context, jobID, newName string, playlistIDs ...string) *job.Progress
	Resume(ctx context.Context, j store.Job) *job.Progress
	GetProgress(jobID string) *job.Progress
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

var rpcNullID = json.RawMessage("null")

// handleMCP is the HTTP entry point for /api/mcp. It implements a Model
// Context Protocol server over Streamable HTTP (JSON-RPC 2.0). Read tools are
// always available; mutating tools are opt-in via MCP_WRITES. It is
// bearer-token only: no session cookie, CSRF token, or loopback fallback is
// accepted, and it is skipped by the cookie auth and CSRF middleware.
func (h *Handlers) handleMCP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeMCPResponse(w, http.StatusMethodNotAllowed, rpcResponse{
			JSONRPC: "2.0",
			ID:      rpcNullID,
			Error:   &rpcError{Code: -32600, Message: "method not allowed; use POST"},
		})
		return
	}

	// All MCP traffic is handled here: read-only calls are not audited, and
	// mutating tool calls are recorded explicitly below.
	defer audit.MarkRecorded(r)

	if !h.validMCPToken(r) {
		h.auditMCPUnauthorized(r)
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeMCPResponse(w, http.StatusUnauthorized, rpcResponse{
			JSONRPC: "2.0",
			ID:      rpcNullID,
			Error:   &rpcError{Code: -32001, Message: "unauthorized"},
		})
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, mcpMaxRequestBody+1))
	if err != nil {
		writeMCPResponse(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      rpcNullID,
			Error:   &rpcError{Code: -32700, Message: "failed to read request body"},
		})
		return
	}
	if len(body) > mcpMaxRequestBody {
		writeMCPResponse(w, http.StatusRequestEntityTooLarge, rpcResponse{
			JSONRPC: "2.0",
			ID:      rpcNullID,
			Error:   &rpcError{Code: -32600, Message: "request body too large"},
		})
		return
	}

	trimmed := strings.TrimSpace(string(body))
	if strings.HasPrefix(trimmed, "[") {
		writeMCPResponse(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      rpcNullID,
			Error:   &rpcError{Code: -32600, Message: "JSON-RPC batch requests are not supported"},
		})
		return
	}

	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeMCPResponse(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      rpcNullID,
			Error:   &rpcError{Code: -32700, Message: "parse error"},
		})
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		id := req.ID
		if len(id) == 0 {
			id = rpcNullID
		}
		writeMCPResponse(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &rpcError{Code: -32600, Message: "invalid JSON-RPC request"},
		})
		return
	}

	// JSON-RPC notifications have no id and expect no response body.
	if len(req.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	w.Header().Set("MCP-Protocol-Version", mcpNegotiateProtocol(req))
	result, rpcErr := h.dispatchMCP(r.Context(), req)
	h.auditMCPToolCall(r, req, result, rpcErr)
	if rpcErr != nil {
		writeMCPResponse(w, http.StatusOK, rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: rpcErr})
		return
	}
	writeMCPResponse(w, http.StatusOK, rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result})
}

func writeMCPResponse(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// validMCPToken reports whether the request carries the configured
// YPR_MCP_TOKEN bearer token. An unset token disables access entirely so the
// endpoint never falls open.
func (h *Handlers) validMCPToken(r *http.Request) bool {
	if h.mcpToken == "" {
		return false
	}
	header := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	presented := strings.TrimSpace(strings.TrimPrefix(header, prefix))
	if presented == "" {
		return false
	}
	hp := sha256.Sum256([]byte(presented))
	he := sha256.Sum256([]byte(h.mcpToken))
	return subtle.ConstantTimeCompare(hp[:], he[:]) == 1
}

func mcpSupportedProtocol(version string) bool {
	for _, v := range mcpSupportedLegacyProtocols {
		if version == v {
			return true
		}
	}
	return false
}

func mcpNegotiateProtocol(req rpcRequest) string {
	if req.Method == "initialize" && len(req.Params) > 0 {
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if json.Unmarshal(req.Params, &params) == nil && mcpSupportedProtocol(params.ProtocolVersion) {
			return params.ProtocolVersion
		}
	}
	return mcpLegacyProtocol
}

func (h *Handlers) dispatchMCP(ctx context.Context, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		version := mcpLegacyProtocol
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(req.Params) > 0 && json.Unmarshal(req.Params, &params) == nil && mcpSupportedProtocol(params.ProtocolVersion) {
			version = params.ProtocolVersion
		}
		instructions := "Read-only access to the YouTube Playlist Randomizer: current YouTube API quota, playlists from the authenticated YouTube account, randomize jobs and their progress, and application logs. This server cannot start, resume, undo, archive, or delete anything; use the web UI for changes."
		if h.mcpWrites {
			instructions = "Access to the YouTube Playlist Randomizer: current YouTube API quota, playlists from the authenticated YouTube account, randomize jobs and their progress, and application logs. Write tools are enabled (MCP_WRITES): start, resume, undo, archive and delete randomize jobs. These mutate your YouTube playlists and job history."
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities": map[string]any{
				"tools": map[string]any{"listChanged": false},
			},
			"serverInfo": map[string]any{
				"name":    mcpServerName,
				"version": mcpServerVersion,
			},
			"instructions": instructions,
		}, nil

	case "ping":
		return map[string]any{}, nil

	case "tools/list":
		return map[string]any{"tools": h.mcpToolDefinitions()}, nil

	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.Name == "" {
			return nil, &rpcError{Code: -32602, Message: "tools/call requires a tool name"}
		}
		if !h.mcpToolExists(params.Name) {
			if mcpWriteToolExists(params.Name) && !h.mcpWrites {
				return nil, &rpcError{Code: -32602, Message: fmt.Sprintf("tool disabled: %s (MCP writes are not enabled)", params.Name)}
			}
			return nil, &rpcError{Code: -32602, Message: fmt.Sprintf("unknown tool: %s", params.Name)}
		}
		result, err := h.callMCPTool(ctx, params.Name, params.Arguments)
		if err != nil {
			return mcpToolErrorResult(err.Error()), nil
		}
		return mcpToolResult(result), nil

	case "notifications/initialized", "notifications/cancelled":
		return map[string]any{}, nil

	default:
		if strings.HasPrefix(req.Method, "notifications/") {
			return map[string]any{}, nil
		}
		return nil, &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", req.Method)}
	}
}

func mcpToolErrorResult(message string) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": message}},
		"isError": true,
	}
}

func mcpToolResult(v any) map[string]any {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return mcpToolErrorResult("failed to encode tool result")
	}
	return map[string]any{
		"content":           []map[string]any{{"type": "text", "text": string(b)}},
		"structuredContent": v,
	}
}

func mcpInputSchema(props map[string]any, required ...string) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	s := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func mcpLimitSchema() map[string]any {
	return map[string]any{
		"type":        "integer",
		"minimum":     1,
		"maximum":     mcpMaxListLimit,
		"description": fmt.Sprintf("Maximum number of items to return (default %d, max %d).", mcpDefaultListLimit, mcpMaxListLimit),
	}
}

func mcpReadToolDefinitions() []map[string]any {
	return []map[string]any{
		{
			"name":        "get_quota",
			"description": "Get today's YouTube Data API quota usage: date, used units, daily limit, and remaining usable quota.",
			"inputSchema": mcpInputSchema(map[string]any{}),
		},
		{
			"name":        "list_playlists",
			"description": "List playlists from the authenticated YouTube account (live API call; consumes 1 quota unit). Supports a case-insensitive title filter and a clamped limit.",
			"inputSchema": mcpInputSchema(map[string]any{
				"q":     map[string]any{"type": "string", "description": "Case-insensitive substring filter on playlist title."},
				"limit": mcpLimitSchema(),
			}),
		},
		{
			"name":        "get_latest_job",
			"description": "Get the most recently created randomize job (any status) plus its live progress snapshot when available.",
			"inputSchema": mcpInputSchema(map[string]any{}),
		},
		{
			"name":        "get_job",
			"description": "Get one randomize job by ID, including source playlists, target playlist, status, progress counts, and any error.",
			"inputSchema": mcpInputSchema(map[string]any{
				"id": map[string]any{"type": "string", "description": "Job ID."},
			}, "id"),
		},
		{
			"name":        "list_jobs",
			"description": "List randomize jobs, newest first. By default only active (non-archived) jobs; set archived to true for archived ones.",
			"inputSchema": mcpInputSchema(map[string]any{
				"archived": map[string]any{"type": "boolean", "description": "When true return archived jobs instead of active ones (default false)."},
				"limit":    mcpLimitSchema(),
			}),
		},
		{
			"name":        "get_logs",
			"description": "Read application log entries, newest first. Filter by minimum severity level and a substring of the source name.",
			"inputSchema": mcpInputSchema(map[string]any{
				"level": map[string]any{
					"type":        "string",
					"enum":        []string{"DEBUG", "INFO", "WARN", "ERROR"},
					"description": "Minimum severity to include (default all levels).",
				},
				"source": map[string]any{"type": "string", "description": "Case-insensitive substring filter on the log source."},
				"limit": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"maximum":     mcpMaxLogLimit,
					"description": fmt.Sprintf("Maximum entries to return (default %d, max %d).", mcpDefaultListLimit, mcpMaxLogLimit),
				},
				"offset": map[string]any{"type": "integer", "minimum": 0, "description": "Number of entries to skip (default 0)."},
			}),
		},
	}
}

func (h *Handlers) mcpToolDefinitions() []map[string]any {
	tools := mcpReadToolDefinitions()
	if h.mcpWrites {
		tools = append(tools, mcpWriteToolDefinitions()...)
	}
	return tools
}

func mcpWriteToolDefinitions() []map[string]any {
	return []map[string]any{
		{
			"name":        "start_randomize_job",
			"description": "Start a new randomize job: fetch items from one or more source playlists, shuffle them, and create a new YouTube playlist. Equivalent to POST /api/randomize; requires an authenticated YouTube client.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"playlistId":  map[string]any{"type": "string", "description": "Single source YouTube playlist ID. Ignored when playlistIds is non-empty."},
					"playlistIds": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "minItems": 1, "description": "Source YouTube playlist IDs to merge and shuffle."},
					"newName":     map[string]any{"type": "string", "minLength": 1, "description": "Title of the new randomized playlist."},
				},
				"required":             []string{"newName"},
				"anyOf":                []any{map[string]any{"required": []string{"playlistId"}}, map[string]any{"required": []string{"playlistIds"}}},
				"additionalProperties": false,
			},
		},
		{
			"name":        "resume_job",
			"description": "Resume a pending, paused or interrupted randomize job. Equivalent to POST /api/jobs/resume; requires an authenticated YouTube client.",
			"inputSchema": mcpInputSchema(map[string]any{
				"jobId": map[string]any{"type": "string", "description": "Job ID to resume."},
			}, "jobId"),
		},
		{
			"name":        "undo_job",
			"description": "Undo a completed randomize job by deleting the playlist it created on YouTube and marking the job undone. Equivalent to POST /api/jobs/undo; requires an authenticated YouTube client.",
			"inputSchema": mcpInputSchema(map[string]any{
				"jobId": map[string]any{"type": "string", "description": "Completed job ID to undo."},
			}, "jobId"),
		},
		{
			"name":        "archive_job",
			"description": "Archive a randomize job so it is hidden from the active job list. Equivalent to POST /api/jobs/archive.",
			"inputSchema": mcpInputSchema(map[string]any{
				"jobId": map[string]any{"type": "string", "description": "Job ID to archive."},
			}, "jobId"),
		},
		{
			"name":        "delete_job",
			"description": "Delete a randomize job and its stored shuffled items from the database. Equivalent to POST /api/jobs/delete; this does not delete any YouTube playlist.",
			"inputSchema": mcpInputSchema(map[string]any{
				"jobId": map[string]any{"type": "string", "description": "Job ID to delete."},
			}, "jobId"),
		},
	}
}

func mcpWriteToolExists(name string) bool {
	for _, t := range mcpWriteToolDefinitions() {
		if t["name"] == name {
			return true
		}
	}
	return false
}

func (h *Handlers) mcpToolExists(name string) bool {
	for _, t := range h.mcpToolDefinitions() {
		if t["name"] == name {
			return true
		}
	}
	return false
}

func decodeMCPArgs(raw json.RawMessage, dst any) error {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("invalid tool arguments: %v", err)
	}
	return nil
}

// decodeMCPWriteArgs strictly decodes mutating tool arguments: unknown fields
// and trailing JSON values are rejected instead of being silently ignored.
func decodeMCPWriteArgs(raw json.RawMessage, dst any) error {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid tool arguments: %v", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return fmt.Errorf("invalid tool arguments: unexpected trailing data")
	}
	return nil
}

func clampMCPLimit(limit int) int {
	if limit <= 0 {
		return mcpDefaultListLimit
	}
	if limit > mcpMaxListLimit {
		return mcpMaxListLimit
	}
	return limit
}

func (h *Handlers) mcpYouTubeClient() mcpYouTube {
	if h.mcpYT != nil {
		return h.mcpYT
	}
	c := h.getYTClient()
	if c == nil {
		return nil
	}
	return c
}

func (h *Handlers) mcpRunner() mcpJobRunner {
	if h.mcpRunnerOverride != nil {
		return h.mcpRunnerOverride
	}
	if h.jobRunner == nil {
		return nil
	}
	return h.jobRunner
}

func (h *Handlers) callMCPTool(ctx context.Context, name string, rawArgs json.RawMessage) (any, error) {
	switch name {
	case "get_quota":
		return h.toolGetQuota()
	case "list_playlists":
		return h.toolListPlaylists(ctx, rawArgs)
	case "get_latest_job":
		return h.toolGetLatestJob()
	case "get_job":
		return h.toolGetJob(rawArgs)
	case "list_jobs":
		return h.toolListJobs(rawArgs)
	case "get_logs":
		return h.toolGetLogs(rawArgs)
	case "start_randomize_job":
		if !h.mcpWrites {
			return nil, fmt.Errorf("tool disabled: %s (MCP writes are not enabled)", name)
		}
		return h.toolStartRandomizeJob(ctx, rawArgs)
	case "resume_job":
		if !h.mcpWrites {
			return nil, fmt.Errorf("tool disabled: %s (MCP writes are not enabled)", name)
		}
		return h.toolResumeJob(ctx, rawArgs)
	case "undo_job":
		if !h.mcpWrites {
			return nil, fmt.Errorf("tool disabled: %s (MCP writes are not enabled)", name)
		}
		return h.toolUndoJob(ctx, rawArgs)
	case "archive_job":
		if !h.mcpWrites {
			return nil, fmt.Errorf("tool disabled: %s (MCP writes are not enabled)", name)
		}
		return h.toolArchiveJob(ctx, rawArgs)
	case "delete_job":
		if !h.mcpWrites {
			return nil, fmt.Errorf("tool disabled: %s (MCP writes are not enabled)", name)
		}
		return h.toolDeleteJob(ctx, rawArgs)
	default:
		return nil, fmt.Errorf("unknown tool: %s", name)
	}
}

func (h *Handlers) toolGetQuota() (any, error) {
	q, err := h.store.GetQuota()
	if err != nil {
		return nil, fmt.Errorf("failed to read quota")
	}
	return map[string]any{
		"quota":        q,
		"generated_at": time.Now().UTC().Format(time.RFC3339),
	}, nil
}

type mcpPlaylist struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	ItemCount int    `json:"item_count"`
}

func (h *Handlers) toolListPlaylists(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Q     string `json:"q"`
		Limit int    `json:"limit"`
	}
	if err := decodeMCPArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	yt := h.mcpYouTubeClient()
	if yt == nil {
		return nil, fmt.Errorf("YouTube API is not authenticated; sign in through the web UI first")
	}
	playlists, err := yt.GetPlaylists(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch playlists from YouTube")
	}
	if _, qerr := h.store.AddQuota(store.QuotaListPlaylists); qerr != nil && h.logger != nil {
		h.logger.Warnc(ctx, "failed to track quota", "error", qerr.Error())
	}

	q := strings.ToLower(strings.TrimSpace(args.Q))
	matched := make([]mcpPlaylist, 0, len(playlists))
	for _, pl := range playlists {
		if q != "" && !strings.Contains(strings.ToLower(pl.Title), q) {
			continue
		}
		matched = append(matched, mcpPlaylist{ID: pl.ID, Title: pl.Title, ItemCount: pl.ItemCount})
	}
	total := len(matched)
	limit := clampMCPLimit(args.Limit)
	if len(matched) > limit {
		matched = matched[:limit]
	}
	return map[string]any{
		"playlists":     matched,
		"count":         len(matched),
		"total_matched": total,
	}, nil
}

func (h *Handlers) jobResult(j *store.Job) map[string]any {
	res := map[string]any{"job": j}
	if j != nil {
		if runner := h.mcpRunner(); runner != nil {
			if p := runner.GetProgress(j.ID); p != nil {
				res["progress"] = p.Snapshot()
			}
		}
	}
	return res
}

func (h *Handlers) toolGetLatestJob() (any, error) {
	j, err := h.store.GetLatestJob()
	if err != nil {
		return nil, fmt.Errorf("failed to read jobs")
	}
	return h.jobResult(j), nil
}

func (h *Handlers) toolGetJob(rawArgs json.RawMessage) (any, error) {
	var args struct {
		ID string `json:"id"`
	}
	if err := decodeMCPArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(args.ID)
	if id == "" {
		return nil, fmt.Errorf("id is required")
	}
	if len(id) > 128 {
		return nil, fmt.Errorf("id is too long")
	}
	j, err := h.store.GetJob(id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("job %q not found", id)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read job")
	}
	return h.jobResult(j), nil
}

func (h *Handlers) toolListJobs(rawArgs json.RawMessage) (any, error) {
	var args struct {
		Archived bool `json:"archived"`
		Limit    int  `json:"limit"`
	}
	if err := decodeMCPArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	limit := clampMCPLimit(args.Limit)
	if limit > mcpMaxJobLimit {
		limit = mcpMaxJobLimit
	}
	var (
		jobs []store.Job
		err  error
	)
	if args.Archived {
		jobs, err = h.store.GetArchivedJobs(limit)
	} else {
		jobs, err = h.store.GetAllJobs(limit)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read jobs")
	}
	if jobs == nil {
		jobs = []store.Job{}
	}
	return map[string]any{
		"jobs":  jobs,
		"count": len(jobs),
	}, nil
}

// mcpPathPattern matches absolute POSIX filesystem paths embedded in log
// messages/attributes so internal deployment paths are never exposed.
var mcpPathPattern = regexp.MustCompile(`(^|[\s"'(=])(/[A-Za-z0-9._\-]+(?:/[A-Za-z0-9._\-]+)+)`)

func redactMCPPaths(s string) string {
	return mcpPathPattern.ReplaceAllString(s, "${1}[redacted-path]")
}

func (h *Handlers) toolGetLogs(rawArgs json.RawMessage) (any, error) {
	var args struct {
		Level  string `json:"level"`
		Source string `json:"source"`
		Limit  int    `json:"limit"`
		Offset int    `json:"offset"`
	}
	if err := decodeMCPArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	level := strings.ToUpper(strings.TrimSpace(args.Level))
	switch level {
	case "", "DEBUG", "INFO", "WARN", "ERROR":
	default:
		return nil, fmt.Errorf("level must be DEBUG, INFO, WARN, or ERROR")
	}
	limit := clampMCPLimit(args.Limit)
	if limit > mcpMaxLogLimit {
		limit = mcpMaxLogLimit
	}
	offset := args.Offset
	if offset < 0 {
		offset = 0
	}
	entries, err := h.store.GetLogs(level, strings.TrimSpace(args.Source), limit, offset)
	if err != nil {
		return nil, fmt.Errorf("failed to read logs")
	}
	out := make([]store.LogEntry, 0, len(entries))
	for _, e := range entries {
		e.Message = redactMCPPaths(e.Message)
		e.Attributes = redactMCPPaths(e.Attributes)
		out = append(out, e)
	}
	return map[string]any{
		"entries": out,
		"count":   len(out),
	}, nil
}

func mcpJobNotFound(id string) error {
	return fmt.Errorf("job %q not found", id)
}

func mcpProgressMap(jp *job.Progress) map[string]any {
	if jp == nil {
		return nil
	}
	snap := jp.Snapshot()
	m := map[string]any{
		"status":   snap.Status,
		"progress": snap.Progress,
		"total":    snap.Total,
		"done":     snap.Done,
	}
	if snap.NewPlaylistID != "" {
		m["newPlaylistId"] = snap.NewPlaylistID
	}
	if snap.Error != "" {
		m["error"] = snap.Error
	}
	return m
}

func parseMCPJobID(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if id == "" {
		return "", fmt.Errorf("jobId is required")
	}
	if len(id) > 128 {
		return "", fmt.Errorf("jobId is too long")
	}
	return id, nil
}

func (h *Handlers) mcpYouTubeUnavailable() error {
	return fmt.Errorf("YouTube API is not authenticated; sign in through the web UI first")
}

func (h *Handlers) toolStartRandomizeJob(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		PlaylistID  string   `json:"playlistId"`
		PlaylistIDs []string `json:"playlistIds"`
		NewName     string   `json:"newName"`
	}
	if err := decodeMCPWriteArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	newName := strings.TrimSpace(args.NewName)
	if newName == "" {
		return nil, fmt.Errorf("newName is required")
	}
	ids := make([]string, 0, len(args.PlaylistIDs))
	for _, id := range args.PlaylistIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			return nil, fmt.Errorf("playlistIds must not contain empty values")
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		if id := strings.TrimSpace(args.PlaylistID); id != "" {
			ids = []string{id}
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("playlistId or playlistIds is required")
	}
	if h.getYTClient() == nil {
		return nil, h.mcpYouTubeUnavailable()
	}
	runner := h.mcpRunner()
	if runner == nil {
		return nil, fmt.Errorf("job runner is not available")
	}
	jobID := fmt.Sprintf("%d", time.Now().UnixNano())
	if err := h.store.CreateJob(jobID, ids[0], "", newName, ids[1:]...); err != nil {
		return nil, fmt.Errorf("failed to create job")
	}
	if h.otel != nil {
		h.otel.RecordJobCreated(ctx)
	}
	jp := runner.Run(ctx, jobID, newName, ids...)
	res := map[string]any{"jobId": jobID}
	if prog := mcpProgressMap(jp); prog != nil {
		res["status"] = prog["status"]
		res["progress"] = prog
	}
	if j, err := h.store.GetJob(jobID); err == nil {
		res["job"] = j
	}
	return res, nil
}

func (h *Handlers) toolResumeJob(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		JobID string `json:"jobId"`
	}
	if err := decodeMCPWriteArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	id, err := parseMCPJobID(args.JobID)
	if err != nil {
		return nil, err
	}
	j, err := h.store.GetJob(id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, mcpJobNotFound(id)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read job")
	}
	if h.getYTClient() == nil {
		return nil, h.mcpYouTubeUnavailable()
	}
	runner := h.mcpRunner()
	if runner == nil {
		return nil, fmt.Errorf("job runner is not available")
	}
	var jp *job.Progress
	switch j.Status {
	case "pending":
		jp = runner.Run(ctx, j.ID, j.NewName, j.SourcePlaylistIDs...)
	case "paused", "fetching", "shuffling", "inserting":
		jp = runner.Resume(ctx, *j)
	default:
		return nil, fmt.Errorf("job is in state %s and cannot be resumed", j.Status)
	}
	res := map[string]any{"jobId": j.ID}
	if prog := mcpProgressMap(jp); prog != nil {
		res["status"] = prog["status"]
		res["progress"] = prog
	}
	if latest, err := h.store.GetJob(j.ID); err == nil {
		res["job"] = latest
	} else {
		res["job"] = j
	}
	return res, nil
}

func (h *Handlers) toolUndoJob(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		JobID string `json:"jobId"`
	}
	if err := decodeMCPWriteArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	id, err := parseMCPJobID(args.JobID)
	if err != nil {
		return nil, err
	}
	j, err := h.store.GetJob(id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, mcpJobNotFound(id)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read job")
	}
	if j.Status != "done" {
		return nil, fmt.Errorf("only completed jobs can be undone (job is in state %s)", j.Status)
	}
	if j.NewPlaylistID == "" {
		return nil, fmt.Errorf("no playlist to undo")
	}
	yt := h.mcpYouTubeClient()
	if yt == nil {
		return nil, h.mcpYouTubeUnavailable()
	}
	if err := yt.DeletePlaylist(ctx, j.NewPlaylistID); err != nil {
		if h.logger != nil {
			h.logger.Errorc(ctx, "failed to delete playlist for undo", "jobId", id, "playlistId", j.NewPlaylistID, "error", err.Error())
		}
		return nil, fmt.Errorf("failed to delete playlist from YouTube")
	}
	if err := h.store.SetJobUndone(id); err != nil {
		if h.logger != nil {
			h.logger.Errorc(ctx, "failed to mark job as undone", "jobId", id, "error", err.Error())
		}
		return nil, fmt.Errorf("failed to update job status")
	}
	if h.logger != nil {
		h.logger.Infoc(ctx, "Job undone via MCP", "jobId", id, "playlistId", j.NewPlaylistID)
	}
	res := map[string]any{
		"jobId":             id,
		"status":            "undone",
		"deletedPlaylistId": j.NewPlaylistID,
	}
	if updated, err := h.store.GetJob(id); err == nil {
		res["job"] = updated
	}
	return res, nil
}

func (h *Handlers) toolArchiveJob(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		JobID string `json:"jobId"`
	}
	if err := decodeMCPWriteArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	id, err := parseMCPJobID(args.JobID)
	if err != nil {
		return nil, err
	}
	if _, err := h.store.GetJob(id); errors.Is(err, sql.ErrNoRows) {
		return nil, mcpJobNotFound(id)
	} else if err != nil {
		return nil, fmt.Errorf("failed to read job")
	}
	if err := h.store.ArchiveJob(id); err != nil {
		if h.logger != nil {
			h.logger.Errorc(ctx, "failed to archive job", "jobId", id, "error", err.Error())
		}
		return nil, fmt.Errorf("failed to archive job")
	}
	res := map[string]any{"jobId": id, "archived": true}
	if updated, err := h.store.GetJob(id); err == nil {
		res["job"] = updated
	}
	return res, nil
}

func (h *Handlers) toolDeleteJob(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		JobID string `json:"jobId"`
	}
	if err := decodeMCPWriteArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	id, err := parseMCPJobID(args.JobID)
	if err != nil {
		return nil, err
	}
	if _, err := h.store.GetJob(id); errors.Is(err, sql.ErrNoRows) {
		return nil, mcpJobNotFound(id)
	} else if err != nil {
		return nil, fmt.Errorf("failed to read job")
	}
	if err := h.store.DeleteJob(id); err != nil {
		if h.logger != nil {
			h.logger.Errorc(ctx, "failed to delete job", "jobId", id, "error", err.Error())
		}
		return nil, fmt.Errorf("failed to delete job")
	}
	return map[string]any{"jobId": id, "deleted": true}, nil
}
