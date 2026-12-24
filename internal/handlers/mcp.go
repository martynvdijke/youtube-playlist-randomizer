package handlers

import (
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

// mcpYouTube is the read-only subset of the YouTube client the MCP server
// needs. Keeping it an interface lets tests substitute a stub without network.
type mcpYouTube interface {
	GetPlaylists(ctx context.Context) ([]models.Playlist, error)
	GetPlaylistItems(ctx context.Context, playlistID string) ([]models.PlayListItem, error)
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

// handleMCP is the HTTP entry point for /api/mcp. It implements a read-only
// Model Context Protocol server over Streamable HTTP (JSON-RPC 2.0). It is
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

	if !h.validMCPToken(r) {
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
		return map[string]any{
			"protocolVersion": version,
			"capabilities": map[string]any{
				"tools": map[string]any{"listChanged": false},
			},
			"serverInfo": map[string]any{
				"name":    mcpServerName,
				"version": mcpServerVersion,
			},
			"instructions": "Read-only access to the YouTube Playlist Randomizer: current YouTube API quota, playlists from the authenticated YouTube account, randomize jobs and their progress, and application logs. This server cannot start, resume, undo, archive, or delete anything; use the web UI for changes.",
		}, nil

	case "ping":
		return map[string]any{}, nil

	case "tools/list":
		return map[string]any{"tools": mcpToolDefinitions()}, nil

	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.Name == "" {
			return nil, &rpcError{Code: -32602, Message: "tools/call requires a tool name"}
		}
		if !mcpToolExists(params.Name) {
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

func mcpToolDefinitions() []map[string]any {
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

func mcpToolExists(name string) bool {
	for _, t := range mcpToolDefinitions() {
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
	if j != nil && h.jobRunner != nil {
		if p := h.jobRunner.GetProgress(j.ID); p != nil {
			res["progress"] = p.Snapshot()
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
