package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/martynvdijke/youtube-playlist-randomizer/internal/job"
	"github.com/martynvdijke/youtube-playlist-randomizer/internal/models"
	"github.com/martynvdijke/youtube-playlist-randomizer/internal/store"
	"github.com/martynvdijke/youtube-playlist-randomizer/internal/youtube"
)

const mcpTestToken = "mcp-secret-token-value"

type mcpTestFixture struct {
	h      *Handlers
	store  *store.Store
	server http.Handler
}

func newMCPTestFixture(t *testing.T) *mcpTestFixture {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	h := New(&Config{
		Store:         s,
		Version:       "test",
		AdminPassword: "admin-secret-pass-do-not-leak",
		SessionSecret: "session-secret-key-do-not-leak",
		DataDir:       "/internal/data/dir",
		MCPToken:      mcpTestToken,
	})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	// Mirror main.go's middleware order: CORS(Auth(CSRF(mux))).
	var handler http.Handler = mux
	handler = h.CSRFMiddleware(handler)
	handler = h.AuthMiddleware(handler)
	handler = h.CORSMiddleware(handler)
	return &mcpTestFixture{h: h, store: s, server: handler}
}

func (fx *mcpTestFixture) do(method, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/mcp", strings.NewReader(body))
	req.RemoteAddr = "192.0.2.10:4321"
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	fx.server.ServeHTTP(rr, req)
	return rr
}

func (fx *mcpTestFixture) postRaw(body string) *httptest.ResponseRecorder {
	return fx.do(http.MethodPost, body, map[string]string{"Authorization": "Bearer " + mcpTestToken})
}

func (fx *mcpTestFixture) postJSON(t *testing.T, payload any) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	return fx.postRaw(string(b))
}

type mcpTestEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func decodeMCPTestEnvelope(t *testing.T, w *httptest.ResponseRecorder) mcpTestEnvelope {
	t.Helper()
	var env mcpTestEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("invalid JSON-RPC envelope (%q): %v", w.Body.String(), err)
	}
	return env
}

func (fx *mcpTestFixture) callTool(t *testing.T, name string, args any) (map[string]any, bool, string) {
	t.Helper()
	w := fx.postJSON(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": name, "arguments": args},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("tool %s: expected HTTP 200, got %d: %s", name, w.Code, w.Body.String())
	}
	env := decodeMCPTestEnvelope(t, w)
	if env.Error != nil {
		t.Fatalf("tool %s: unexpected RPC error %+v", name, env.Error)
	}
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent map[string]any `json:"structuredContent"`
		IsError           bool           `json:"isError"`
	}
	if err := json.Unmarshal(env.Result, &result); err != nil {
		t.Fatalf("tool %s: invalid result: %v", name, err)
	}
	text := ""
	if len(result.Content) > 0 {
		text = result.Content[0].Text
	}
	if !result.IsError && result.StructuredContent == nil {
		t.Fatalf("tool %s: missing structuredContent", name)
	}
	if !result.IsError && text == "" {
		t.Fatalf("tool %s: missing text content", name)
	}
	return result.StructuredContent, result.IsError, text
}

type stubMCPYouTube struct {
	playlists   []models.Playlist
	err         error
	calls       int
	deleted     []string
	deleteErr   error
	deleteCalls int
}

func (s *stubMCPYouTube) GetPlaylists(ctx context.Context) ([]models.Playlist, error) {
	s.calls++
	return s.playlists, s.err
}

func (s *stubMCPYouTube) GetPlaylistItems(ctx context.Context, playlistID string) ([]models.PlayListItem, error) {
	return nil, nil
}

func (s *stubMCPYouTube) DeletePlaylist(ctx context.Context, playlistID string) error {
	s.deleteCalls++
	if s.deleteErr != nil {
		return s.deleteErr
	}
	s.deleted = append(s.deleted, playlistID)
	return nil
}

func TestMCP_AuthMethodAndHeaders(t *testing.T) {
	fx := newMCPTestFixture(t)

	// POST without any credentials is 401 JSON with Bearer challenge.
	w := fx.do(http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, nil)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("no auth: expected 401, got %d: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("WWW-Authenticate"); got != "Bearer" {
		t.Errorf("no auth: WWW-Authenticate = %q, want Bearer", got)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("no auth: Content-Type = %q, want application/json", ct)
	}
	if env := decodeMCPTestEnvelope(t, w); env.Error == nil || env.Error.Code != -32001 {
		t.Errorf("no auth: expected -32001, got %+v", env.Error)
	}

	// Wrong token, empty bearer, non-bearer scheme.
	for _, hdr := range []string{"Bearer wrong-token", "Bearer ", "Basic " + mcpTestToken, mcpTestToken} {
		ww := fx.do(http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, map[string]string{"Authorization": hdr})
		if ww.Code != http.StatusUnauthorized {
			t.Errorf("header %q: expected 401, got %d", hdr, ww.Code)
		}
		if ww.Header().Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("header %q: missing Bearer challenge", hdr)
		}
	}

	// A session cookie must not authenticate the MCP route.
	wc := fx.do(http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, map[string]string{
		"Cookie": "ypr_session=1234567890.deadbeef; csrf_token=abc",
	})
	if wc.Code != http.StatusUnauthorized {
		t.Errorf("cookie-only: expected 401, got %d", wc.Code)
	}

	// GET is rejected with 405 + Allow: POST, even with a valid token.
	wg := fx.do(http.MethodGet, "", map[string]string{"Authorization": "Bearer " + mcpTestToken})
	if wg.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: expected 405, got %d: %s", wg.Code, wg.Body.String())
	}
	if wg.Header().Get("Allow") != "POST" {
		t.Errorf("GET: Allow = %q, want POST", wg.Header().Get("Allow"))
	}
	if env := decodeMCPTestEnvelope(t, wg); env.Error == nil || env.Error.Code != -32600 {
		t.Errorf("GET: expected -32600, got %+v", env.Error)
	}

	// Valid bearer without CSRF token/cookie succeeds and sets headers.
	wp := fx.do(http.MethodPost, `{"jsonrpc":"2.0","id":7,"method":"ping"}`, map[string]string{"Authorization": "Bearer " + mcpTestToken})
	if wp.Code != http.StatusOK {
		t.Fatalf("valid token without CSRF: expected 200, got %d: %s", wp.Code, wp.Body.String())
	}
	if wp.Header().Get("MCP-Protocol-Version") != mcpLegacyProtocol {
		t.Errorf("MCP-Protocol-Version = %q, want %q", wp.Header().Get("MCP-Protocol-Version"), mcpLegacyProtocol)
	}
	if wp.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", wp.Header().Get("Cache-Control"))
	}
	if len(wp.Result().Cookies()) != 0 {
		t.Errorf("MCP response must not set cookies, got %d", len(wp.Result().Cookies()))
	}
	for _, c := range wp.Result().Cookies() {
		if c.Name == "csrf_token" {
			t.Errorf("MCP response must not set csrf_token cookie")
		}
	}

	// Unconfigured token denies everything.
	fx2 := newMCPTestFixture(t)
	fx2.h.mcpToken = ""
	wun := fx2.do(http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, map[string]string{"Authorization": "Bearer "})
	if wun.Code != http.StatusUnauthorized {
		t.Errorf("unset token: expected 401, got %d", wun.Code)
	}

	// Other mutating routes are still protected (bypass is scoped to /api/mcp).
	req := httptest.NewRequest(http.MethodPost, "/api/randomize", strings.NewReader(""))
	req.RemoteAddr = "192.0.2.10:4321"
	rr := httptest.NewRecorder()
	fx.server.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("POST /api/randomize without session: expected 401, got %d", rr.Code)
	}
}

func TestMCP_InitializeLifecycle(t *testing.T) {
	fx := newMCPTestFixture(t)

	for _, version := range []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"} {
		w := fx.postRaw(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + version + `","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}`)
		if w.Code != http.StatusOK {
			t.Fatalf("initialize %s: expected 200, got %d: %s", version, w.Code, w.Body.String())
		}
		if got := w.Header().Get("MCP-Protocol-Version"); got != version {
			t.Errorf("initialize %s: header = %q", version, got)
		}
		env := decodeMCPTestEnvelope(t, w)
		if env.Error != nil {
			t.Fatalf("initialize %s RPC error: %+v", version, env.Error)
		}
		var init struct {
			ProtocolVersion string `json:"protocolVersion"`
			Capabilities    struct {
				Tools map[string]any `json:"tools"`
			} `json:"capabilities"`
			ServerInfo struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"serverInfo"`
			Instructions string `json:"instructions"`
		}
		if err := json.Unmarshal(env.Result, &init); err != nil {
			t.Fatalf("decode initialize: %v", err)
		}
		if init.ProtocolVersion != version {
			t.Errorf("negotiated = %q, want %q", init.ProtocolVersion, version)
		}
		if init.ServerInfo.Name != "youtube-playlist-randomizer" || init.ServerInfo.Version != "1.0.0" {
			t.Errorf("serverInfo = %+v", init.ServerInfo)
		}
		if init.Capabilities.Tools == nil || init.Capabilities.Tools["listChanged"] != false {
			t.Errorf("capabilities.tools = %+v, want listChanged false", init.Capabilities.Tools)
		}
		if init.Instructions == "" {
			t.Error("expected non-empty instructions")
		}
	}

	// Unknown protocol version falls back to the latest supported one.
	w := fx.postRaw(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`)
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := json.Unmarshal(decodeMCPTestEnvelope(t, w).Result, &init); err != nil {
		t.Fatalf("decode fallback initialize: %v", err)
	}
	if init.ProtocolVersion != "2025-11-25" {
		t.Errorf("fallback protocol = %q, want 2025-11-25", init.ProtocolVersion)
	}

	// Notification (no id) -> 202 empty body.
	wn := fx.postRaw(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if wn.Code != http.StatusAccepted {
		t.Errorf("notification: expected 202, got %d", wn.Code)
	}
	if wn.Body.Len() != 0 {
		t.Errorf("notification: expected empty body, got %q", wn.Body.String())
	}

	// ping -> {}.
	wping := fx.postRaw(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	penv := decodeMCPTestEnvelope(t, wping)
	if penv.Error != nil || strings.TrimSpace(string(penv.Result)) != "{}" {
		t.Errorf("ping: error=%+v result=%s", penv.Error, penv.Result)
	}
}

func TestMCP_ToolsListAndErrors(t *testing.T) {
	fx := newMCPTestFixture(t)

	wl := fx.postRaw(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	env := decodeMCPTestEnvelope(t, wl)
	if env.Error != nil {
		t.Fatalf("tools/list RPC error: %+v", env.Error)
	}
	var list struct {
		Tools []struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(env.Result, &list); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	names := map[string]bool{}
	for _, tool := range list.Tools {
		names[tool.Name] = true
		if tool.Description == "" {
			t.Errorf("tool %s has empty description", tool.Name)
		}
		if tool.InputSchema["type"] != "object" || tool.InputSchema["additionalProperties"] != false {
			t.Errorf("tool %s schema = %v", tool.Name, tool.InputSchema)
		}
	}
	want := []string{"get_quota", "list_playlists", "get_latest_job", "get_job", "list_jobs", "get_logs"}
	if len(list.Tools) != len(want) {
		t.Errorf("tools count = %d, want %d", len(list.Tools), len(want))
	}
	for _, name := range want {
		if !names[name] {
			t.Errorf("tools/list missing %s", name)
		}
	}

	// Unknown tool -> -32602 RPC error.
	wu := fx.postJSON(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{"name": "randomize"}})
	if env := decodeMCPTestEnvelope(t, wu); env.Error == nil || env.Error.Code != -32602 {
		t.Errorf("unknown tool: expected -32602, got %+v", env.Error)
	}
	// Missing tool name -> -32602.
	wm := fx.postJSON(t, map[string]any{"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": map[string]any{}})
	if env := decodeMCPTestEnvelope(t, wm); env.Error == nil || env.Error.Code != -32602 {
		t.Errorf("missing tool name: expected -32602, got %+v", env.Error)
	}
	// Malformed args (wrong type) -> tool error isError:true.
	if _, isErr, _ := fx.callTool(t, "get_job", map[string]any{"id": 123}); !isErr {
		t.Error("get_job with numeric id: expected tool error")
	}
	if _, isErr, _ := fx.callTool(t, "list_jobs", map[string]any{"limit": "lots"}); !isErr {
		t.Error("list_jobs with string limit: expected tool error")
	}
	if _, isErr, _ := fx.callTool(t, "get_job", map[string]any{}); !isErr {
		t.Error("get_job without id: expected tool error")
	}

	// Malformed JSON -> 400 -32700.
	wbad := fx.postRaw(`{"jsonrpc":`)
	if wbad.Code != http.StatusBadRequest {
		t.Errorf("malformed JSON: expected 400, got %d", wbad.Code)
	}
	if env := decodeMCPTestEnvelope(t, wbad); env.Error == nil || env.Error.Code != -32700 {
		t.Errorf("malformed JSON: expected -32700, got %+v", env.Error)
	}
	// Bad JSON-RPC version -> 400 -32600.
	wver := fx.postRaw(`{"jsonrpc":"1.0","id":1,"method":"ping"}`)
	if wver.Code != http.StatusBadRequest {
		t.Errorf("bad jsonrpc: expected 400, got %d", wver.Code)
	}
	if env := decodeMCPTestEnvelope(t, wver); env.Error == nil || env.Error.Code != -32600 {
		t.Errorf("bad jsonrpc: expected -32600, got %+v", env.Error)
	}
	// Batch -> 400 -32600.
	wb := fx.postRaw(`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`)
	if wb.Code != http.StatusBadRequest {
		t.Errorf("batch: expected 400, got %d", wb.Code)
	}
	if env := decodeMCPTestEnvelope(t, wb); env.Error == nil || env.Error.Code != -32600 {
		t.Errorf("batch: expected -32600, got %+v", env.Error)
	}
	// Unknown method -> -32601.
	wmeth := fx.postRaw(`{"jsonrpc":"2.0","id":5,"method":"resources/list"}`)
	if env := decodeMCPTestEnvelope(t, wmeth); env.Error == nil || env.Error.Code != -32601 {
		t.Errorf("unknown method: expected -32601, got %+v", env.Error)
	}
	// Unknown notification -> 202.
	wun := fx.postRaw(`{"jsonrpc":"2.0","method":"notifications/progress"}`)
	if wun.Code != http.StatusAccepted || wun.Body.Len() != 0 {
		t.Errorf("unknown notification: expected 202 empty, got %d %q", wun.Code, wun.Body.String())
	}
	// Oversized body -> 413.
	wbig := fx.postRaw(strings.Repeat(" ", mcpMaxRequestBody+16))
	if wbig.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: expected 413, got %d", wbig.Code)
	}
}

func TestMCP_QuotaPlaylistsJobsAndLogs(t *testing.T) {
	fx := newMCPTestFixture(t)

	// --- quota ---
	out, isErr, text := fx.callTool(t, "get_quota", map[string]any{})
	if isErr {
		t.Fatalf("get_quota error: %s", text)
	}
	quota, _ := out["quota"].(map[string]any)
	if quota == nil || quota["limit"].(float64) != 10000 || quota["used"].(float64) != 0 {
		t.Fatalf("unexpected quota: %v", out)
	}
	for _, forbidden := range []string{mcpTestToken, "admin-secret-pass-do-not-leak", "session-secret-key-do-not-leak", "/internal/data/dir"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("get_quota leaked %q", forbidden)
		}
	}

	// --- playlists: no YouTube client -> tool error ---
	if _, isErr, _ := fx.callTool(t, "list_playlists", map[string]any{}); !isErr {
		t.Error("list_playlists without YouTube client: expected tool error")
	}

	stub := &stubMCPYouTube{playlists: []models.Playlist{
		{ID: "PL1", Title: "Road Trip", ItemCount: 12},
		{ID: "PL2", Title: "Focus Music", ItemCount: 40},
		{ID: "PL3", Title: "Road Trip 2", ItemCount: 5},
	}}
	fx.h.mcpYT = stub

	out, isErr, _ = fx.callTool(t, "list_playlists", map[string]any{"q": "road", "limit": 1})
	if isErr {
		t.Fatalf("list_playlists error: %v", out)
	}
	pls, _ := out["playlists"].([]any)
	if len(pls) != 1 || out["count"].(float64) != 1 || out["total_matched"].(float64) != 2 {
		t.Fatalf("filtered/clamped playlists = %v", out)
	}
	if got := pls[0].(map[string]any)["id"]; got != "PL1" {
		t.Errorf("first playlist = %v, want PL1", got)
	}

	// Clamped limit: absurd limit returns everything up to max, not an error.
	out, isErr, _ = fx.callTool(t, "list_playlists", map[string]any{"limit": 999999})
	if isErr {
		t.Fatalf("list_playlists max limit error: %v", out)
	}
	if out["count"].(float64) != 3 {
		t.Errorf("expected 3 playlists, got %v", out["count"])
	}

	// Quota was accounted for the two successful live fetches.
	out, _, _ = fx.callTool(t, "get_quota", map[string]any{})
	quota, _ = out["quota"].(map[string]any)
	if quota["used"].(float64) != 2 {
		t.Errorf("quota used = %v, want 2", quota["used"])
	}

	// YouTube error is surfaced as a tool error without internals.
	fx.h.mcpYT = &stubMCPYouTube{err: context.DeadlineExceeded}
	if _, isErr, text := fx.callTool(t, "list_playlists", map[string]any{}); !isErr {
		t.Errorf("expected tool error on YouTube failure, got %s", text)
	}

	// --- jobs ---
	if err := fx.store.CreateJob("job-1", "PL1", "Road Trip", "Road Trip Shuffled"); err != nil {
		t.Fatalf("create job 1: %v", err)
	}
	if err := fx.store.SetJobDone("job-1"); err != nil {
		t.Fatalf("set job 1 done: %v", err)
	}
	if err := fx.store.UpdateJobProgress("job-1", 12, "PLNEW1"); err != nil {
		t.Fatalf("update job 1 progress: %v", err)
	}
	time.Sleep(1100 * time.Millisecond)
	if err := fx.store.CreateJob("job-2", "PL2", "Focus Music", "Focus Shuffled"); err != nil {
		t.Fatalf("create job 2: %v", err)
	}
	if err := fx.store.UpdateJobProgress("job-2", 3, ""); err != nil {
		t.Fatalf("update job 2 progress: %v", err)
	}
	if err := fx.store.ArchiveJob("job-1"); err != nil {
		t.Fatalf("archive job 1: %v", err)
	}

	// get_latest_job -> job-2 (newest).
	out, isErr, _ = fx.callTool(t, "get_latest_job", map[string]any{})
	if isErr {
		t.Fatalf("get_latest_job error: %v", out)
	}
	latest, _ := out["job"].(map[string]any)
	if latest == nil || latest["id"] != "job-2" || latest["status"] != "pending" {
		t.Fatalf("latest job = %v", out)
	}

	// get_job by id.
	out, isErr, _ = fx.callTool(t, "get_job", map[string]any{"id": "job-1"})
	if isErr {
		t.Fatalf("get_job error: %v", out)
	}
	j1, _ := out["job"].(map[string]any)
	if j1 == nil || j1["status"] != "done" || j1["newPlaylistId"] != "PLNEW1" || j1["insertedItems"].(float64) != 12 {
		t.Fatalf("job-1 = %v", out)
	}
	if _, isErr, _ := fx.callTool(t, "get_job", map[string]any{"id": "missing"}); !isErr {
		t.Error("get_job missing: expected tool error")
	}

	// list_jobs active vs archived.
	out, isErr, _ = fx.callTool(t, "list_jobs", map[string]any{})
	if isErr {
		t.Fatalf("list_jobs error: %v", out)
	}
	if out["count"].(float64) != 1 {
		t.Errorf("active jobs count = %v, want 1", out["count"])
	}
	jobs, _ := out["jobs"].([]any)
	if len(jobs) != 1 || jobs[0].(map[string]any)["id"] != "job-2" {
		t.Errorf("active jobs = %v", out["jobs"])
	}
	out, isErr, _ = fx.callTool(t, "list_jobs", map[string]any{"archived": true})
	if isErr {
		t.Fatalf("list_jobs archived error: %v", out)
	}
	jobs, _ = out["jobs"].([]any)
	if len(jobs) != 1 || jobs[0].(map[string]any)["id"] != "job-1" {
		t.Errorf("archived jobs = %v", out["jobs"])
	}

	// --- logs ---
	now := time.Now().UTC().Format(time.RFC3339)
	for _, e := range []store.LogEntry{
		{Timestamp: now, Severity: "INFO", Source: "app", Message: "Application started"},
		{Timestamp: now, Severity: "ERROR", Source: "youtube", Message: "failed to open /config/client_secret.json", Attributes: `{"path":"/db/ypr.db","jobId":"job-1"}`},
		{Timestamp: now, Severity: "WARN", Source: "youtube", Message: "quota low"},
	} {
		if err := fx.store.InsertLog(e); err != nil {
			t.Fatalf("insert log: %v", err)
		}
	}

	out, isErr, text = fx.callTool(t, "get_logs", map[string]any{"level": "warn", "limit": 10})
	if isErr {
		t.Fatalf("get_logs error: %s", text)
	}
	if out["count"].(float64) != 2 {
		t.Fatalf("warn+ logs count = %v, want 2", out["count"])
	}
	if strings.Contains(text, "/config/client_secret.json") || strings.Contains(text, "/db/ypr.db") {
		t.Errorf("get_logs leaked internal path: %s", text)
	}
	if !strings.Contains(text, "[redacted-path]") {
		t.Errorf("expected redacted path marker in logs: %s", text)
	}
	for _, forbidden := range []string{mcpTestToken, "admin-secret-pass-do-not-leak", "session-secret-key-do-not-leak", "/internal/data/dir"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("get_logs leaked %q", forbidden)
		}
	}

	// Source filter.
	out, isErr, _ = fx.callTool(t, "get_logs", map[string]any{"source": "you", "limit": 10})
	if isErr || out["count"].(float64) != 2 {
		t.Errorf("source filter: isErr=%v out=%v", isErr, out)
	}
	// Invalid level -> tool error.
	if _, isErr, _ := fx.callTool(t, "get_logs", map[string]any{"level": "TRACE"}); !isErr {
		t.Error("invalid log level: expected tool error")
	}
	// Clamped limit and negative offset are accepted.
	out, isErr, _ = fx.callTool(t, "get_logs", map[string]any{"limit": 100000, "offset": -5})
	if isErr || out["count"].(float64) != 3 {
		t.Errorf("clamped logs: isErr=%v out=%v", isErr, out)
	}
}

func newMCPWriteTestFixture(t *testing.T) *mcpTestFixture {
	t.Helper()
	fx := newMCPTestFixture(t)
	fx.h.mcpWrites = true
	return fx
}

func (fx *mcpTestFixture) toolNames(t *testing.T) []string {
	t.Helper()
	w := fx.postRaw(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("tools/list: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	env := decodeMCPTestEnvelope(t, w)
	if env.Error != nil {
		t.Fatalf("tools/list RPC error: %+v", env.Error)
	}
	var list struct {
		Tools []struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(env.Result, &list); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	names := make([]string, 0, len(list.Tools))
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
		if tool.Description == "" {
			t.Errorf("tool %s has empty description", tool.Name)
		}
		if tool.InputSchema["type"] != "object" || tool.InputSchema["additionalProperties"] != false {
			t.Errorf("tool %s schema = %v", tool.Name, tool.InputSchema)
		}
	}
	return names
}

func (fx *mcpTestFixture) callToolExpectError(t *testing.T, name string, args any) string {
	t.Helper()
	_, isErr, text := fx.callTool(t, name, args)
	if !isErr {
		t.Fatalf("tool %s with args %#v: expected tool error, got success: %s", name, args, text)
	}
	if text == "" {
		t.Fatalf("tool %s: expected non-empty error text", name)
	}
	return text
}

type stubRunnerRunCall struct {
	jobID       string
	newName     string
	playlistIDs []string
}

type stubMCPRunner struct {
	store       *store.Store
	runCalls    []stubRunnerRunCall
	resumeCalls []store.Job
	getCalls    []string
	runStatus   job.Status
	resumeOK    bool
}

func (s *stubMCPRunner) Run(ctx context.Context, jobID, newName string, playlistIDs ...string) *job.Progress {
	s.runCalls = append(s.runCalls, stubRunnerRunCall{jobID: jobID, newName: newName, playlistIDs: append([]string(nil), playlistIDs...)})
	status := s.runStatus
	if status == "" {
		status = job.StatusFetching
	}
	if s.store != nil {
		_ = s.store.UpdateJobStatus(jobID, string(status))
	}
	return &job.Progress{Status: status}
}

func (s *stubMCPRunner) Resume(ctx context.Context, j store.Job) *job.Progress {
	s.resumeCalls = append(s.resumeCalls, j)
	status := job.StatusInserting
	if s.store != nil {
		_ = s.store.UpdateJobStatus(j.ID, string(status))
	}
	return &job.Progress{Status: status, Total: j.TotalItems, Done: j.InsertedItems, NewPlaylistID: j.NewPlaylistID}
}

func (s *stubMCPRunner) GetProgress(jobID string) *job.Progress {
	s.getCalls = append(s.getCalls, jobID)
	return nil
}

func TestMCP_WritesGateOff(t *testing.T) {
	fx := newMCPTestFixture(t)

	names := fx.toolNames(t)
	if len(names) != 6 {
		t.Fatalf("gate off tools/list = %v, want 6 read tools", names)
	}
	wantRead := map[string]bool{
		"get_quota": true, "list_playlists": true, "get_latest_job": true,
		"get_job": true, "list_jobs": true, "get_logs": true,
	}
	for _, name := range names {
		if !wantRead[name] {
			t.Errorf("gate off listed unexpected tool %q", name)
		}
	}
	writeTools := []string{"start_randomize_job", "resume_job", "undo_job", "archive_job", "delete_job"}
	for _, name := range writeTools {
		if strings.Contains(strings.Join(names, ","), name) {
			t.Errorf("gate off listed write tool %q", name)
		}
		w := fx.postJSON(t, map[string]any{
			"jsonrpc": "2.0", "id": 9, "method": "tools/call",
			"params": map[string]any{"name": name, "arguments": map[string]any{"jobId": "job-1", "newName": "x", "playlistId": "PL1"}},
		})
		env := decodeMCPTestEnvelope(t, w)
		if env.Error == nil || env.Error.Code != -32602 {
			t.Errorf("gate off %s: expected -32602 disabled error, got %+v result=%s", name, env.Error, env.Result)
		}
		if env.Error != nil && !strings.Contains(env.Error.Message, "disabled") {
			t.Errorf("gate off %s: message = %q, want disabled explanation", name, env.Error.Message)
		}
	}

	// No job was created by rejected write calls.
	out, isErr, text := fx.callTool(t, "list_jobs", map[string]any{})
	if isErr || out["count"].(float64) != 0 {
		t.Fatalf("gate off list_jobs: isErr=%v text=%s out=%v", isErr, text, out)
	}
	// Read tools still work unchanged.
	if _, isErr, text := fx.callTool(t, "get_quota", map[string]any{}); isErr {
		t.Fatalf("gate off get_quota failed: %s", text)
	}
}

func TestMCP_WritesGateOnToolListAndAuth(t *testing.T) {
	fx := newMCPWriteTestFixture(t)

	names := fx.toolNames(t)
	got := map[string]bool{}
	for _, n := range names {
		got[n] = true
	}
	want := []string{
		"get_quota", "list_playlists", "get_latest_job", "get_job", "list_jobs", "get_logs",
		"start_randomize_job", "resume_job", "undo_job", "archive_job", "delete_job",
	}
	if len(names) != len(want) {
		t.Fatalf("gate on tools count = %d (%v), want %d", len(names), names, len(want))
	}
	for _, n := range want {
		if !got[n] {
			t.Errorf("gate on tool missing %q", n)
		}
	}

	// Write tools are still bearer-token only: cookies and CSRF do not authenticate.
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"archive_job","arguments":{"jobId":"job-1"}}}`
	for _, headers := range []map[string]string{
		nil,
		{"Cookie": "ypr_session=1234567890.deadbeef; csrf_token=abc"},
		{"Authorization": "Bearer wrong-token"},
	} {
		w := fx.do(http.MethodPost, body, headers)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("write call with headers %v: expected 401, got %d: %s", headers, w.Code, w.Body.String())
		}
	}
	// Valid bearer token without CSRF succeeds (unknown job returns a tool error, not 401/403).
	w := fx.do(http.MethodPost, body, map[string]string{"Authorization": "Bearer " + mcpTestToken})
	if w.Code != http.StatusOK {
		t.Fatalf("write call with valid bearer: expected 200, got %d: %s", w.Code, w.Body.String())
	}

	// Read tools remain intact with writes enabled.
	out, isErr, text := fx.callTool(t, "get_quota", map[string]any{})
	if isErr {
		t.Fatalf("gate on get_quota failed: %s", text)
	}
	if q, _ := out["quota"].(map[string]any); q == nil || q["limit"].(float64) != 10000 {
		t.Errorf("gate on get_quota = %v", out)
	}
}

func TestMCP_WriteStrictArgsAndValidation(t *testing.T) {
	fx := newMCPWriteTestFixture(t)

	jobTools := []string{"resume_job", "undo_job", "archive_job", "delete_job"}
	for _, name := range jobTools {
		text := fx.callToolExpectError(t, name, map[string]any{"jobId": "x", "unknownField": true})
		if !strings.Contains(text, "unknown field") {
			t.Errorf("%s unknown field error = %q", name, text)
		}
		text = fx.callToolExpectError(t, name, map[string]any{"jobId": 123})
		if !strings.Contains(text, "invalid tool arguments") {
			t.Errorf("%s wrong type error = %q", name, text)
		}
		text = fx.callToolExpectError(t, name, map[string]any{"jobId": "   "})
		if !strings.Contains(text, "jobId is required") {
			t.Errorf("%s empty jobId error = %q", name, text)
		}
		text = fx.callToolExpectError(t, name, map[string]any{"jobId": strings.Repeat("a", 129)})
		if !strings.Contains(text, "too long") {
			t.Errorf("%s long jobId error = %q", name, text)
		}
		// Non-object arguments are rejected.
		if text := fx.callToolExpectError(t, name, json.RawMessage(`["jobId"]`)); !strings.Contains(text, "invalid tool arguments") {
			t.Errorf("%s array args error = %q", name, text)
		}
		// Trailing JSON after the argument object is rejected by the strict decoder.
		var decoded struct {
			JobID string `json:"jobId"`
		}
		if err := decodeMCPWriteArgs(json.RawMessage(`{"jobId":"x"} {"extra":1}`), &decoded); err == nil || !strings.Contains(err.Error(), "trailing") {
			t.Errorf("%s trailing args decoder error = %v", name, err)
		}
	}

	// start_randomize_job strictness and validation.
	if text := fx.callToolExpectError(t, "start_randomize_job", map[string]any{"newName": "Mix", "playlistId": "PL1", "surprise": 1}); !strings.Contains(text, "unknown field") {
		t.Errorf("start unknown field error = %q", text)
	}
	if text := fx.callToolExpectError(t, "start_randomize_job", map[string]any{"newName": "Mix", "playlistIds": "PL1"}); !strings.Contains(text, "invalid tool arguments") {
		t.Errorf("start wrong playlistIds type error = %q", text)
	}
	if text := fx.callToolExpectError(t, "start_randomize_job", map[string]any{"playlistId": "PL1"}); !strings.Contains(text, "newName is required") {
		t.Errorf("start missing newName error = %q", text)
	}
	if text := fx.callToolExpectError(t, "start_randomize_job", map[string]any{"newName": "Mix"}); !strings.Contains(text, "playlistId or playlistIds is required") {
		t.Errorf("start missing playlists error = %q", text)
	}
	if text := fx.callToolExpectError(t, "start_randomize_job", map[string]any{"newName": "Mix", "playlistIds": []string{"PL1", "  "}}); !strings.Contains(text, "empty") {
		t.Errorf("start empty playlist id error = %q", text)
	}
	if text := fx.callToolExpectError(t, "start_randomize_job", map[string]any{"newName": "Mix", "playlistId": "PL1"}); !strings.Contains(text, "not authenticated") {
		t.Errorf("start without YouTube auth error = %q", text)
	}
	// With a client but no runner wired: clear error and no persisted job.
	fx.h.setYTClient(&youtube.Client{})
	if text := fx.callToolExpectError(t, "start_randomize_job", map[string]any{"newName": "Mix", "playlistId": "PL1"}); !strings.Contains(text, "job runner is not available") {
		t.Errorf("start without runner error = %q", text)
	}
	out, _, _ := fx.callTool(t, "list_jobs", map[string]any{})
	if out["count"].(float64) != 0 {
		t.Errorf("failed start persisted jobs: %v", out)
	}
}

func TestMCP_StartRandomizeJobPersists(t *testing.T) {
	fx := newMCPWriteTestFixture(t)
	fx.h.setYTClient(&youtube.Client{})
	runner := &stubMCPRunner{store: fx.store}
	fx.h.mcpRunnerOverride = runner

	out, isErr, text := fx.callTool(t, "start_randomize_job", map[string]any{
		"playlistIds": []string{"PL1", "PL2"},
		"newName":     "Road Trip Shuffled",
	})
	if isErr {
		t.Fatalf("start_randomize_job failed: %s", text)
	}
	jobID, _ := out["jobId"].(string)
	if jobID == "" {
		t.Fatalf("missing jobId: %v", out)
	}
	if out["status"] != string(job.StatusFetching) {
		t.Errorf("start status = %v, want fetching", out["status"])
	}
	if prog, _ := out["progress"].(map[string]any); prog == nil || prog["status"] != string(job.StatusFetching) {
		t.Errorf("start progress = %v", out["progress"])
	}
	if len(runner.runCalls) != 1 {
		t.Fatalf("runner Run calls = %d, want 1", len(runner.runCalls))
	}
	call := runner.runCalls[0]
	if call.jobID != jobID || call.newName != "Road Trip Shuffled" || len(call.playlistIDs) != 2 || call.playlistIDs[0] != "PL1" || call.playlistIDs[1] != "PL2" {
		t.Errorf("runner Run call = %+v", call)
	}
	j, err := fx.store.GetJob(jobID)
	if err != nil {
		t.Fatalf("get created job: %v", err)
	}
	if j.NewName != "Road Trip Shuffled" || j.Status != "fetching" || j.SourcePlaylistID != "PL1" {
		t.Errorf("persisted job = %+v", j)
	}
	if len(j.SourcePlaylistIDs) != 2 || j.SourcePlaylistIDs[1] != "PL2" {
		t.Errorf("persisted source IDs = %v", j.SourcePlaylistIDs)
	}

	// Single playlistId form + trimming.
	out, isErr, text = fx.callTool(t, "start_randomize_job", map[string]any{
		"playlistId": " PL3 ",
		"newName":    "  Single  ",
	})
	if isErr {
		t.Fatalf("start single playlist failed: %s", text)
	}
	singleID := out["jobId"].(string)
	j, err = fx.store.GetJob(singleID)
	if err != nil {
		t.Fatalf("get single job: %v", err)
	}
	if j.SourcePlaylistID != "PL3" || j.NewName != "Single" {
		t.Errorf("single persisted job = %+v", j)
	}
}

func TestMCP_ResumeJobValidationAndStates(t *testing.T) {
	fx := newMCPWriteTestFixture(t)
	fx.h.setYTClient(&youtube.Client{})
	runner := &stubMCPRunner{store: fx.store}
	fx.h.mcpRunnerOverride = runner

	if text := fx.callToolExpectError(t, "resume_job", map[string]any{"jobId": "missing"}); !strings.Contains(text, "not found") {
		t.Errorf("resume missing job error = %q", text)
	}

	// Non-resumable state.
	if err := fx.store.CreateJob("job-done", "PL1", "Src", "Done"); err != nil {
		t.Fatal(err)
	}
	if err := fx.store.SetJobDone("job-done"); err != nil {
		t.Fatal(err)
	}
	if text := fx.callToolExpectError(t, "resume_job", map[string]any{"jobId": "job-done"}); !strings.Contains(text, "cannot be resumed") {
		t.Errorf("resume done job error = %q", text)
	}
	if len(runner.runCalls) != 0 || len(runner.resumeCalls) != 0 {
		t.Errorf("resume should not invoke runner for invalid state")
	}

	// Pending job resumes via Run.
	if err := fx.store.CreateJob("job-pending", "PLP", "Src", "Pending", "PLQ"); err != nil {
		t.Fatal(err)
	}
	out, isErr, text := fx.callTool(t, "resume_job", map[string]any{"jobId": "job-pending"})
	if isErr {
		t.Fatalf("resume pending failed: %s", text)
	}
	if out["jobId"] != "job-pending" || out["status"] != string(job.StatusFetching) {
		t.Errorf("resume pending result = %v", out)
	}
	if len(runner.runCalls) != 1 || runner.runCalls[0].jobID != "job-pending" || len(runner.runCalls[0].playlistIDs) != 2 {
		t.Errorf("resume pending runner calls = %+v", runner.runCalls)
	}
	j, _ := fx.store.GetJob("job-pending")
	if j.Status != "fetching" {
		t.Errorf("resume pending persisted status = %q", j.Status)
	}

	// Paused job resumes via Resume.
	if err := fx.store.CreateJob("job-paused", "PL2", "Src", "Paused"); err != nil {
		t.Fatal(err)
	}
	if err := fx.store.UpdateJobProgress("job-paused", 4, "PLNEW"); err != nil {
		t.Fatal(err)
	}
	if err := fx.store.SetJobPaused("job-paused"); err != nil {
		t.Fatal(err)
	}
	out, isErr, text = fx.callTool(t, "resume_job", map[string]any{"jobId": "job-paused"})
	if isErr {
		t.Fatalf("resume paused failed: %s", text)
	}
	if out["jobId"] != "job-paused" || out["status"] != string(job.StatusInserting) {
		t.Errorf("resume paused result = %v", out)
	}
	if len(runner.resumeCalls) != 1 || runner.resumeCalls[0].ID != "job-paused" || runner.resumeCalls[0].NewPlaylistID != "PLNEW" {
		t.Errorf("resume paused runner calls = %+v", runner.resumeCalls)
	}
	j, _ = fx.store.GetJob("job-paused")
	if j.Status != "inserting" {
		t.Errorf("resume paused persisted status = %q", j.Status)
	}

	// Without YouTube client, resume fails before invoking the runner.
	fx.h.setYTClient(nil)
	if err := fx.store.CreateJob("job-noauth", "PL3", "Src", "NoAuth"); err != nil {
		t.Fatal(err)
	}
	if text := fx.callToolExpectError(t, "resume_job", map[string]any{"jobId": "job-noauth"}); !strings.Contains(text, "not authenticated") {
		t.Errorf("resume without YouTube auth error = %q", text)
	}
	if len(runner.runCalls) != 1 || len(runner.resumeCalls) != 1 {
		t.Errorf("resume without auth invoked runner: run=%d resume=%d", len(runner.runCalls), len(runner.resumeCalls))
	}
}

func TestMCP_UndoJob(t *testing.T) {
	fx := newMCPWriteTestFixture(t)
	stub := &stubMCPYouTube{}
	fx.h.mcpYT = stub

	if text := fx.callToolExpectError(t, "undo_job", map[string]any{"jobId": "missing"}); !strings.Contains(text, "not found") {
		t.Errorf("undo missing job error = %q", text)
	}

	if err := fx.store.CreateJob("job-pending", "PL1", "Src", "New"); err != nil {
		t.Fatal(err)
	}
	if text := fx.callToolExpectError(t, "undo_job", map[string]any{"jobId": "job-pending"}); !strings.Contains(text, "only completed jobs can be undone") {
		t.Errorf("undo pending error = %q", text)
	}

	if err := fx.store.CreateJob("job-done-noid", "PL1", "Src", "New"); err != nil {
		t.Fatal(err)
	}
	if err := fx.store.SetJobDone("job-done-noid"); err != nil {
		t.Fatal(err)
	}
	if text := fx.callToolExpectError(t, "undo_job", map[string]any{"jobId": "job-done-noid"}); !strings.Contains(text, "no playlist to undo") {
		t.Errorf("undo no playlist error = %q", text)
	}

	if err := fx.store.CreateJob("job-done", "PL1", "Src", "New"); err != nil {
		t.Fatal(err)
	}
	if err := fx.store.UpdateJobProgress("job-done", 5, "PLNEW"); err != nil {
		t.Fatal(err)
	}
	if err := fx.store.SetJobDone("job-done"); err != nil {
		t.Fatal(err)
	}

	// Delete failure leaves the job done and surfaces a tool error.
	stub.deleteErr = errors.New("youtube unavailable")
	if text := fx.callToolExpectError(t, "undo_job", map[string]any{"jobId": "job-done"}); !strings.Contains(text, "failed to delete playlist") {
		t.Errorf("undo delete failure error = %q", text)
	}
	if len(stub.deleted) != 0 || stub.deleteCalls != 1 {
		t.Errorf("undo delete failure calls = %d deleted=%v", stub.deleteCalls, stub.deleted)
	}
	j, _ := fx.store.GetJob("job-done")
	if j.Status != "done" {
		t.Errorf("undo failed but status changed to %q", j.Status)
	}

	// No YouTube client -> clear error.
	fx.h.mcpYT = nil
	fx.h.setYTClient(nil)
	if text := fx.callToolExpectError(t, "undo_job", map[string]any{"jobId": "job-done"}); !strings.Contains(text, "not authenticated") {
		t.Errorf("undo without YouTube auth error = %q", text)
	}
	if j, _ := fx.store.GetJob("job-done"); j.Status != "done" {
		t.Errorf("undo without auth changed status to %q", j.Status)
	}

	// Success deletes the playlist and persists the undone state.
	fx.h.mcpYT = stub
	stub.deleteErr = nil
	out, isErr, text := fx.callTool(t, "undo_job", map[string]any{"jobId": " job-done "})
	if isErr {
		t.Fatalf("undo failed: %s", text)
	}
	if out["jobId"] != "job-done" || out["status"] != "undone" || out["deletedPlaylistId"] != "PLNEW" {
		t.Errorf("undo result = %v", out)
	}
	if stub.deleteCalls != 2 || len(stub.deleted) != 1 || stub.deleted[0] != "PLNEW" {
		t.Errorf("undo delete calls = %d deleted=%v", stub.deleteCalls, stub.deleted)
	}
	j, err := fx.store.GetJob("job-done")
	if err != nil {
		t.Fatalf("get undone job: %v", err)
	}
	if j.Status != "undone" {
		t.Errorf("undone persisted status = %q", j.Status)
	}
}

func TestMCP_ArchiveAndDeleteJob(t *testing.T) {
	fx := newMCPWriteTestFixture(t)

	for _, name := range []string{"archive_job", "delete_job"} {
		if text := fx.callToolExpectError(t, name, map[string]any{"jobId": "missing"}); !strings.Contains(text, "not found") {
			t.Errorf("%s missing job error = %q", name, text)
		}
	}

	if err := fx.store.CreateJob("job-arch", "PL1", "Src", "Arch"); err != nil {
		t.Fatal(err)
	}
	out, isErr, text := fx.callTool(t, "archive_job", map[string]any{"jobId": " job-arch "})
	if isErr {
		t.Fatalf("archive failed: %s", text)
	}
	if out["jobId"] != "job-arch" || out["archived"] != true {
		t.Errorf("archive result = %v", out)
	}
	if j, _ := fx.store.GetJob("job-arch"); !j.Archived {
		t.Errorf("archive not persisted: %+v", j)
	}
	out, isErr, _ = fx.callTool(t, "list_jobs", map[string]any{})
	if isErr || out["count"].(float64) != 0 {
		t.Errorf("active jobs after archive = %v", out)
	}
	out, isErr, _ = fx.callTool(t, "list_jobs", map[string]any{"archived": true})
	if isErr || out["count"].(float64) != 1 {
		t.Errorf("archived jobs after archive = %v", out)
	}

	if err := fx.store.CreateJob("job-del", "PL2", "Src", "Del"); err != nil {
		t.Fatal(err)
	}
	if err := fx.store.SaveShuffledItems("job-del", []string{"vid1", "vid2"}); err != nil {
		t.Fatal(err)
	}
	out, isErr, text = fx.callTool(t, "delete_job", map[string]any{"jobId": "job-del"})
	if isErr {
		t.Fatalf("delete failed: %s", text)
	}
	if out["jobId"] != "job-del" || out["deleted"] != true {
		t.Errorf("delete result = %v", out)
	}
	if _, err := fx.store.GetJob("job-del"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("deleted job still readable: err=%v", err)
	}
	if items, err := fx.store.GetUninsertedItems("job-del"); err != nil || len(items) != 0 {
		t.Errorf("deleted job items remain: items=%v err=%v", items, err)
	}
	// Other jobs remain untouched.
	if j, err := fx.store.GetJob("job-arch"); err != nil || j.ID != "job-arch" {
		t.Errorf("unrelated job affected by delete: j=%+v err=%v", j, err)
	}
}
