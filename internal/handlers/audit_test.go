package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/martynvdijke/youtube-playlist-randomizer/internal/admin"
	"github.com/martynvdijke/youtube-playlist-randomizer/internal/job"
	"github.com/martynvdijke/youtube-playlist-randomizer/internal/logging"
	"github.com/martynvdijke/youtube-playlist-randomizer/internal/store"
	"github.com/martynvdijke/youtube-playlist-randomizer/internal/youtube"
)

func newAuditFixture(t *testing.T, password string) (*Handlers, *store.Store) {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	logger := logging.New(logging.LogOptions{Store: s, MinLevel: logging.ERROR, Service: "test"})
	h := New(&Config{
		Store:         s,
		Logger:        logger,
		AdminHandlers: admin.New(s, logger),
		AdminPassword: password,
		SessionSecret: "01234567890123456789012345678901",
		Version:       "test",
	})
	return h, s
}

func auditBlob(entries []store.AuditEntry) string {
	var b strings.Builder
	for _, e := range entries {
		b.WriteString(e.Summary + " " + e.Metadata + " " + e.UserAgent + " " + e.EntityID + " " + e.ActorUsername + " ")
	}
	return b.String()
}

func TestRandomizeAuditRecordsActorIPAndJob(t *testing.T) {
	h, s := newAuditFixture(t, "admin-password")
	h.setYTClient(&youtube.Client{})
	h.jobRunner = job.New(s, h.logger, nil, nil, nil)

	body := `{"playlistId":"PL_SOURCE_1","newName":"Road Trip Mix"}`
	req := httptest.NewRequest(http.MethodPost, "/api/randomize", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "audit-agent/1.0")
	req.RemoteAddr = "203.0.113.7:4321"
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: h.newSessionToken()})
	rr := httptest.NewRecorder()
	h.handleRandomize(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rr.Code, rr.Body.String())
	}
	var resp JobResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	entries, err := s.ListAudit(store.AuditFilter{Action: "randomize.create"})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 randomize audit entry, got %d", len(entries))
	}
	e := entries[0]
	if e.ActorType != "admin" || e.ActorID != "admin" || e.ActorUsername != "admin" || e.ActorRole != "admin" || e.AuthMethod != "password" {
		t.Errorf("unexpected actor snapshot: %+v", e)
	}
	if e.IP != "203.0.113.7" {
		t.Errorf("expected IP 203.0.113.7, got %q", e.IP)
	}
	if !strings.Contains(e.UserAgent, "audit-agent/1.0") {
		t.Errorf("expected user agent captured, got %q", e.UserAgent)
	}
	if e.EntityType != "job" || e.EntityID != resp.JobID {
		t.Errorf("expected entity job %q, got %s#%s", resp.JobID, e.EntityType, e.EntityID)
	}
	if e.Status != store.AuditStatusSuccess || e.HTTPStatus != http.StatusAccepted {
		t.Errorf("expected success/202, got %s/%d", e.Status, e.HTTPStatus)
	}
	for _, want := range []string{"PL_SOURCE_1", "Road Trip Mix", resp.JobID} {
		if !strings.Contains(e.Metadata, want) {
			t.Errorf("expected metadata to contain %q, got %s", want, e.Metadata)
		}
	}

	// Loopback fallback mode: actor admin with auth_method loopback.
	h2, s2 := newAuditFixture(t, "")
	req2 := httptest.NewRequest(http.MethodPost, "/api/randomize", strings.NewReader(`{"playlistId":"PL1","newName":"x"}`))
	req2.Header.Set("Content-Type", "application/json")
	req2.RemoteAddr = "127.0.0.1:5555"
	rr = httptest.NewRecorder()
	h2.handleRandomize(rr, req2)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 without YouTube client, got %d", rr.Code)
	}
	entries, err = s2.ListAudit(store.AuditFilter{Action: "randomize.create"})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 failure audit entry, got %d", len(entries))
	}
	f := entries[0]
	if f.ActorType != "admin" || f.AuthMethod != "loopback" || f.IP != "127.0.0.1" {
		t.Errorf("expected loopback admin actor, got %+v", f)
	}
	if f.Status != store.AuditStatusFailure || f.HTTPStatus != http.StatusBadRequest {
		t.Errorf("expected failure/400, got %s/%d", f.Status, f.HTTPStatus)
	}
	if f.EntityType != "job" {
		t.Errorf("expected entity type job, got %q", f.EntityType)
	}
}

func TestJobMutationActionsAudit(t *testing.T) {
	h, s := newAuditFixture(t, "")
	if err := s.CreateJob("job-a", "PL1", "Title", "New Name"); err != nil {
		t.Fatalf("create job: %v", err)
	}
	if err := s.CreateJob("job-audit-2", "PL1", "Title", "Name"); err != nil {
		t.Fatalf("create job: %v", err)
	}

	loopReq := func(target, form string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.RemoteAddr = "127.0.0.1:6000"
		return req
	}

	// Archive success.
	rr := httptest.NewRecorder()
	h.handleArchiveJob(rr, loopReq("/api/jobs/archive", "jobId=job-a"))
	if rr.Code != http.StatusOK {
		t.Fatalf("archive expected 200, got %d", rr.Code)
	}
	entries, err := s.ListAudit(store.AuditFilter{Action: "job.archive"})
	if err != nil {
		t.Fatalf("ListAudit archive: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 archive entry, got %d", len(entries))
	}
	if entries[0].EntityType != "job" || entries[0].EntityID != "job-a" || entries[0].Status != store.AuditStatusSuccess ||
		entries[0].ActorType != "admin" || entries[0].AuthMethod != "loopback" || entries[0].IP != "127.0.0.1" {
		t.Errorf("unexpected archive audit entry: %+v", entries[0])
	}
	if !strings.Contains(entries[0].Metadata, `"job_id":"job-a"`) {
		t.Errorf("expected job id in archive metadata, got %s", entries[0].Metadata)
	}

	// Delete missing job id -> failure.
	rr = httptest.NewRecorder()
	h.handleDeleteJob(rr, loopReq("/api/jobs/delete", ""))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("delete missing expected 400, got %d", rr.Code)
	}
	entries, _ = s.ListAudit(store.AuditFilter{Action: "job.delete"})
	if len(entries) != 1 || entries[0].Status != store.AuditStatusFailure || entries[0].HTTPStatus != http.StatusBadRequest {
		t.Errorf("expected delete failure audit, got %+v", entries)
	}

	// Undo a job that is not done -> failure with reason.
	rr = httptest.NewRecorder()
	h.handleUndo(rr, loopReq("/api/jobs/undo", "jobId=job-audit-2"))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("undo expected 400, got %d", rr.Code)
	}
	entries, _ = s.ListAudit(store.AuditFilter{Action: "job.undo"})
	if len(entries) != 1 || entries[0].Status != store.AuditStatusFailure || entries[0].EntityID != "job-audit-2" {
		t.Errorf("expected undo failure audit, got %+v", entries)
	}
	if !strings.Contains(entries[0].Metadata, `"reason":"invalid_state"`) {
		t.Errorf("expected failure reason in undo metadata, got %s", entries[0].Metadata)
	}

	// Resume without YouTube client -> failure.
	rr = httptest.NewRecorder()
	h.handleForceResume(rr, loopReq("/api/jobs/resume", "jobId=job-audit-2"))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("resume expected 400, got %d", rr.Code)
	}
	entries, _ = s.ListAudit(store.AuditFilter{Action: "job.resume"})
	if len(entries) != 1 || entries[0].Status != store.AuditStatusFailure || entries[0].HTTPStatus != http.StatusBadRequest {
		t.Errorf("expected resume failure audit, got %+v", entries)
	}
	if !strings.Contains(entries[0].Metadata, `"previous_status":"pending"`) {
		t.Errorf("expected previous status in resume metadata, got %s", entries[0].Metadata)
	}
}

func TestAuthAuditLoginSuccessFailureLogout(t *testing.T) {
	const password = "s3cret-admin-password"
	h, s := newAuditFixture(t, password)

	postForm := func(target string, vals url.Values, remote string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(vals.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("User-Agent", "auth-audit-agent")
		req.RemoteAddr = remote
		return req
	}

	// Failure: wrong password.
	rr := httptest.NewRecorder()
	req := postForm("/login", url.Values{"password": {"wrong-password-value"}, "next": {"/"}}, "198.51.100.20:4444")
	h.handleLogin(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rr.Code)
	}
	entries, err := s.ListAudit(store.AuditFilter{Action: "auth.login.failure"})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 login failure entry, got %d", len(entries))
	}
	fail := entries[0]
	if fail.ActorType != "admin" || fail.ActorUsername != "admin" || fail.AuthMethod != "password" ||
		fail.IP != "198.51.100.20" || fail.Status != store.AuditStatusFailure || fail.HTTPStatus != http.StatusUnauthorized {
		t.Errorf("unexpected login failure entry: %+v", fail)
	}
	if !strings.Contains(fail.Metadata, `"reason":"invalid_password"`) {
		t.Errorf("expected invalid_password reason, got %s", fail.Metadata)
	}

	// Success: correct password.
	rr = httptest.NewRecorder()
	req = postForm("/login", url.Values{"password": {password}, "next": {"/"}}, "198.51.100.20:4445")
	h.handleLogin(rr, req)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d", rr.Code)
	}
	var sessionCookie *http.Cookie
	for _, c := range rr.Result().Cookies() {
		if c.Name == sessionCookieName {
			sessionCookie = c
		}
	}
	if sessionCookie == nil || sessionCookie.Value == "" {
		t.Fatal("expected session cookie on login success")
	}
	entries, _ = s.ListAudit(store.AuditFilter{Action: "auth.login.success"})
	if len(entries) != 1 {
		t.Fatalf("expected 1 login success entry, got %d", len(entries))
	}
	ok := entries[0]
	if ok.ActorType != "admin" || ok.AuthMethod != "password" || ok.IP != "198.51.100.20" ||
		ok.Status != store.AuditStatusSuccess || ok.HTTPStatus != http.StatusSeeOther {
		t.Errorf("unexpected login success entry: %+v", ok)
	}

	// Logout with the issued session.
	rr = httptest.NewRecorder()
	req = postForm("/logout", url.Values{}, "198.51.100.20:4446")
	req.AddCookie(sessionCookie)
	h.handleLogout(rr, req)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on logout, got %d", rr.Code)
	}
	entries, _ = s.ListAudit(store.AuditFilter{Action: "auth.logout"})
	if len(entries) != 1 {
		t.Fatalf("expected 1 logout entry, got %d", len(entries))
	}
	if entries[0].ActorType != "admin" || entries[0].AuthMethod != "password" || entries[0].Status != store.AuditStatusSuccess {
		t.Errorf("unexpected logout entry: %+v", entries[0])
	}

	// No secrets anywhere: password values or session token.
	all, _ := s.ListAudit(store.AuditFilter{})
	blob := auditBlob(all)
	for _, secret := range []string{password, "wrong-password-value", sessionCookie.Value} {
		if strings.Contains(blob, secret) {
			t.Errorf("secret %q leaked into audit entries: %s", secret, blob)
		}
	}

	// Loopback-only mode records loopback login and denied remote attempt.
	h2, s2 := newAuditFixture(t, "")
	rr = httptest.NewRecorder()
	h2.handleLogin(rr, postForm("/login", url.Values{}, "127.0.0.1:6001"))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 in loopback mode, got %d", rr.Code)
	}
	entries, _ = s2.ListAudit(store.AuditFilter{Action: "auth.login.loopback"})
	if len(entries) != 1 || entries[0].AuthMethod != "loopback" || entries[0].ActorType != "admin" || entries[0].Status != store.AuditStatusSuccess {
		t.Errorf("unexpected loopback login entry: %+v", entries)
	}
	rr = httptest.NewRecorder()
	h2.handleLogin(rr, postForm("/login", url.Values{}, "198.51.100.21:6001"))
	entries, _ = s2.ListAudit(store.AuditFilter{Action: "auth.login.failure"})
	if len(entries) != 1 || entries[0].Status != store.AuditStatusDenied || entries[0].IP != "198.51.100.21" {
		t.Errorf("expected denied remote loopback-mode login, got %+v", entries)
	}
}

func TestOAuthCallbackAudit(t *testing.T) {
	h, s := newAuditFixture(t, "")
	req := httptest.NewRequest(http.MethodGet, "/callback?code=secret-auth-code&state=bad-state", nil)
	req.RemoteAddr = "203.0.113.60:1234"
	rr := httptest.NewRecorder()
	h.handleOAuthCallback(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rr.Code)
	}
	entries, err := s.ListAudit(store.AuditFilter{Action: "auth.oauth.callback"})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 oauth audit entry, got %d", len(entries))
	}
	e := entries[0]
	if e.ActorType != "admin" || e.AuthMethod != "oauth_state" || e.EntityType != "oauth_token" || e.EntityID != "youtube" ||
		e.Status != store.AuditStatusFailure || e.HTTPStatus != http.StatusBadRequest || e.IP != "203.0.113.60" {
		t.Errorf("unexpected oauth audit entry: %+v", e)
	}
	if !strings.Contains(e.Metadata, `"reason":"invalid_state"`) {
		t.Errorf("expected invalid_state reason, got %s", e.Metadata)
	}
	if strings.Contains(e.Summary+e.Metadata, "secret-auth-code") {
		t.Errorf("authorization code leaked into audit: %+v", e)
	}

	// Missing code path also records.
	rr = httptest.NewRecorder()
	h.handleOAuthCallback(rr, httptest.NewRequest(http.MethodGet, "/callback", nil))
	entries, _ = s.ListAudit(store.AuditFilter{Action: "auth.oauth.callback"})
	if len(entries) != 2 {
		t.Fatalf("expected 2 oauth audit entries, got %d", len(entries))
	}
}

func TestAuditMiddlewareFallbackAndNoDoubleLogging(t *testing.T) {
	// Explicit handler record is not duplicated by the fallback.
	h, s := newAuditFixture(t, "")
	if err := s.CreateJob("job-mw", "PL1", "Title", "Name"); err != nil {
		t.Fatalf("create job: %v", err)
	}
	wrapped := h.AuditMiddleware(http.HandlerFunc(h.handleArchiveJob))
	req := httptest.NewRequest(http.MethodPost, "/api/jobs/archive", strings.NewReader("jobId=job-mw"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "127.0.0.1:7000"
	rr := httptest.NewRecorder()
	wrapped.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	entries, err := s.ListAudit(store.AuditFilter{})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	if len(entries) != 1 || entries[0].Action != "job.archive" {
		t.Fatalf("expected exactly one explicit job.archive entry, got %+v", entries)
	}

	// A mutating route that records nothing gets a generic fallback row.
	h2, s2 := newAuditFixture(t, "")
	fallback := h2.AuditMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	req = httptest.NewRequest(http.MethodPost, "/api/some/new/action", nil)
	req.RemoteAddr = "127.0.0.1:7001"
	rr = httptest.NewRecorder()
	fallback.ServeHTTP(rr, req)
	entries, _ = s2.ListAudit(store.AuditFilter{})
	if len(entries) != 1 {
		t.Fatalf("expected 1 fallback entry, got %d", len(entries))
	}
	f := entries[0]
	if f.Action != "http.post./api/some/new/action" || f.EntityType != "http_route" || f.EntityID != "/api/some/new/action" {
		t.Errorf("unexpected fallback entry: %+v", f)
	}
	if f.ActorType != "admin" || f.AuthMethod != "loopback" || f.Status != store.AuditStatusSuccess || f.HTTPStatus != http.StatusNoContent {
		t.Errorf("unexpected fallback actor/status: %+v", f)
	}

	// An unauthenticated mutating request denied by AuthMiddleware is recorded.
	h3, s3 := newAuditFixture(t, "admin-pw")
	mux := http.NewServeMux()
	h3.RegisterRoutes(mux)
	stack := h3.AuditMiddleware(h3.AuthMiddleware(mux))
	req = httptest.NewRequest(http.MethodPost, "/api/randomize", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "203.0.113.50:8000"
	rr = httptest.NewRecorder()
	stack.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rr.Code)
	}
	entries, _ = s3.ListAudit(store.AuditFilter{})
	if len(entries) != 1 {
		t.Fatalf("expected 1 denial entry, got %d: %+v", len(entries), entries)
	}
	d := entries[0]
	if d.Action != "http.post./api/randomize" || d.Status != store.AuditStatusDenied || d.HTTPStatus != http.StatusUnauthorized {
		t.Errorf("unexpected denial entry: %+v", d)
	}
	if d.IP != "203.0.113.50" || d.ActorType != "anonymous" {
		t.Errorf("unexpected denial actor/IP: %+v", d)
	}
}

func TestAdminAuditAPIRouteRequiresAdminAuth(t *testing.T) {
	h, s := newAuditFixture(t, "admin-pw")
	if err := s.RecordAudit(store.AuditEntry{
		ActorType: "admin", ActorUsername: "admin", AuthMethod: "password",
		Action: "job.archive", EntityType: "job", EntityID: "job-api",
		Summary: "admin archived job job-api", Status: store.AuditStatusSuccess, HTTPStatus: 200,
	}); err != nil {
		t.Fatalf("record audit: %v", err)
	}
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	stack := h.AuthMiddleware(mux)

	// Unauthenticated remote request is rejected.
	req := httptest.NewRequest(http.MethodGet, "/api/admin/audit", nil)
	req.RemoteAddr = "203.0.113.70:9000"
	rr := httptest.NewRecorder()
	stack.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without session, got %d: %s", rr.Code, rr.Body.String())
	}

	// Authenticated request gets the filtered JSON.
	req = httptest.NewRequest(http.MethodGet, "/api/admin/audit?action=job.archive", nil)
	req.RemoteAddr = "203.0.113.70:9001"
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: h.newSessionToken()})
	rr = httptest.NewRecorder()
	stack.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 with session, got %d: %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Entries []store.AuditEntry `json:"entries"`
		Count   int                `json:"count"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Count != 1 || resp.Entries[0].EntityID != "job-api" {
		t.Errorf("unexpected admin audit response: %+v", resp)
	}

	// Viewer HTML is likewise authenticated.
	req = httptest.NewRequest(http.MethodGet, "/api/admin/audit/html", nil)
	req.RemoteAddr = "203.0.113.70:9002"
	rr = httptest.NewRecorder()
	stack.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for HTML viewer without session, got %d", rr.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/admin/audit/html?action=job.archive", nil)
	req.RemoteAddr = "203.0.113.70:9003"
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: h.newSessionToken()})
	rr = httptest.NewRecorder()
	stack.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "admin archived job job-api") {
		t.Errorf("expected audit viewer HTML with entry, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestMCPWriteAuditAndInvalidTokenAudit(t *testing.T) {
	const token = "mcp-test-secret-token"
	h, s := newAuditFixture(t, "")
	h.mcpToken = token
	h.mcpWrites = true
	if err := s.CreateJob("job-mcp", "PL1", "Title", "Name"); err != nil {
		t.Fatalf("create job: %v", err)
	}

	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"delete_job","arguments":{"jobId":"job-mcp"}}}`
	req := httptest.NewRequest(http.MethodPost, "/api/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.RemoteAddr = "192.0.2.9:4000"
	rr := httptest.NewRecorder()
	h.handleMCP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	entries, err := s.ListAudit(store.AuditFilter{Action: "mcp.job.delete"})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 mcp audit entry, got %d", len(entries))
	}
	e := entries[0]
	if e.ActorType != "api_token" || e.ActorUsername != "mcp" || e.AuthMethod != "bearer" ||
		e.EntityType != "job" || e.EntityID != "job-mcp" || e.Status != store.AuditStatusSuccess || e.IP != "192.0.2.9" {
		t.Errorf("unexpected mcp audit entry: %+v", e)
	}

	// Invalid bearer token is recorded as denied.
	bad := httptest.NewRequest(http.MethodPost, "/api/mcp", strings.NewReader(body))
	bad.Header.Set("Content-Type", "application/json")
	bad.Header.Set("Authorization", "Bearer wrong-token-value")
	bad.RemoteAddr = "192.0.2.10:4001"
	rr = httptest.NewRecorder()
	h.handleMCP(rr, bad)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rr.Code)
	}
	denied, _ := s.ListAudit(store.AuditFilter{Action: "auth.mcp.unauthorized"})
	if len(denied) != 1 || denied[0].Status != store.AuditStatusDenied || denied[0].HTTPStatus != http.StatusUnauthorized {
		t.Errorf("expected denied mcp auth audit, got %+v", denied)
	}

	all, _ := s.ListAudit(store.AuditFilter{})
	blob := auditBlob(all)
	for _, secret := range []string{token, "wrong-token-value"} {
		if strings.Contains(blob, secret) {
			t.Errorf("bearer token %q leaked into audit: %s", secret, blob)
		}
	}
}
