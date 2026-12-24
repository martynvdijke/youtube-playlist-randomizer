package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/martynvdijke/youtube-playlist-randomizer/internal/models"
	"github.com/martynvdijke/youtube-playlist-randomizer/internal/store"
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
	playlists []models.Playlist
	err       error
	calls     int
}

func (s *stubMCPYouTube) GetPlaylists(ctx context.Context) ([]models.Playlist, error) {
	s.calls++
	return s.playlists, s.err
}

func (s *stubMCPYouTube) GetPlaylistItems(ctx context.Context, playlistID string) ([]models.PlayListItem, error) {
	return nil, nil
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
