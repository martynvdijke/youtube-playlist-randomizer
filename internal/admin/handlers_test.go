package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/martynvdijke/youtube-playlist-randomizer/internal/logging"
	"github.com/martynvdijke/youtube-playlist-randomizer/internal/store"
)

func newTestHandlers(t *testing.T) *Handlers {
	t.Helper()
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("Failed to open test store: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	logger := logging.New(logging.LogOptions{
		Store:    s,
		MinLevel: logging.WARN,
		Service:  "test",
	})

	return New(s, logger)
}

func TestHandleSettingsGotify_Get(t *testing.T) {
	h := newTestHandlers(t)

	// Set some initial settings
	if err := h.store.SetSetting("gotify_url", "http://gotify:8080"); err != nil {
		t.Fatalf("SetSetting failed: %v", err)
	}
	if err := h.store.SetSetting("gotify_token", "myapptoken"); err != nil {
		t.Fatalf("SetSetting failed: %v", err)
	}
	if err := h.store.SetSetting("gotify_enabled", "true"); err != nil {
		t.Fatalf("SetSetting failed: %v", err)
	}

	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/admin/settings/gotify", nil)
	h.HandleSettingsGotify(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", rr.Code)
	}

	var result gotifySettings
	if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if result.URL != "http://gotify:8080" {
		t.Errorf("expected URL 'http://gotify:8080', got '%s'", result.URL)
	}
	if result.Token != maskedSecret {
		t.Errorf("expected masked Token %q, got '%s'", maskedSecret, result.Token)
	}
	if result.Enabled != "true" {
		t.Errorf("expected Enabled 'true', got '%s'", result.Enabled)
	}
}

func TestHandleSettingsGotify_GetDefaults(t *testing.T) {
	h := newTestHandlers(t)

	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/admin/settings/gotify", nil)
	h.HandleSettingsGotify(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", rr.Code)
	}

	var result gotifySettings
	if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if result.URL != "" {
		t.Errorf("expected empty URL, got '%s'", result.URL)
	}
	if result.Token != "" {
		t.Errorf("expected empty Token, got '%s'", result.Token)
	}
	if result.Enabled != "" {
		t.Errorf("expected empty Enabled, got '%s'", result.Enabled)
	}
}

func TestHandleSettingsGotify_Post(t *testing.T) {
	h := newTestHandlers(t)

	body := "url=http://gotify:8080&token=apptoken&enabled=true"
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/admin/settings/gotify", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	h.HandleSettingsGotify(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d: body=%s", rr.Code, rr.Body.String())
	}

	// Verify settings were saved
	got, _ := h.store.GetSetting("gotify_url")
	if got != "http://gotify:8080" {
		t.Errorf("expected gotify_url 'http://gotify:8080', got '%s'", got)
	}
	got, _ = h.store.GetSecretSetting("gotify_token")
	if got != "apptoken" {
		t.Errorf("expected gotify_token 'apptoken', got '%s'", got)
	}
	got, _ = h.store.GetSetting("gotify_enabled")
	if got != "true" {
		t.Errorf("expected gotify_enabled 'true', got '%s'", got)
	}
}

func TestHandleSettingsGotify_BlankTokenKeepsExisting(t *testing.T) {
	h := newTestHandlers(t)
	if err := h.store.SetSecretSetting("gotify_token", "existing-token"); err != nil {
		t.Fatalf("set token: %v", err)
	}

	body := "url=http://gotify:8080&token=&enabled=true"
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/admin/settings/gotify", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	h.HandleSettingsGotify(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	got, err := h.store.GetSecretSetting("gotify_token")
	if err != nil {
		t.Fatalf("get token: %v", err)
	}
	if got != "existing-token" {
		t.Fatalf("expected existing token preserved, got %q", got)
	}

	// The API must never echo the token back.
	rr = httptest.NewRecorder()
	h.HandleSettingsGotify(rr, httptest.NewRequest("GET", "/api/admin/settings/gotify", nil))
	if strings.Contains(rr.Body.String(), "existing-token") {
		t.Fatalf("token leaked in settings response: %s", rr.Body.String())
	}
}

func TestHandleSettingsGotifyHTML_MasksToken(t *testing.T) {
	h := newTestHandlers(t)
	if err := h.store.SetSecretSetting("gotify_token", "html-secret"); err != nil {
		t.Fatalf("set token: %v", err)
	}
	rr := httptest.NewRecorder()
	h.HandleSettingsGotifyHTML(rr, httptest.NewRequest("GET", "/api/admin/settings/gotify/html", nil))
	if strings.Contains(rr.Body.String(), "html-secret") {
		t.Fatalf("token leaked in HTML: %s", rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "leave blank to keep current") {
		t.Errorf("expected masked placeholder hint, got: %s", rr.Body.String())
	}
}

func TestHandleSettingsGotify_PostInvalidURL(t *testing.T) {
	h := newTestHandlers(t)

	body := "url=ftp://bad&token=token&enabled=true"
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/admin/settings/gotify", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	h.HandleSettingsGotify(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Errorf("expected status 400, got %d", rr.Code)
	}
}

func TestHandleSettingsGotify_PostDisabled(t *testing.T) {
	h := newTestHandlers(t)

	// When checkbox is unchecked, enabled form value is empty
	body := "url=http://gotify:8080&token=token"
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/admin/settings/gotify", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	h.HandleSettingsGotify(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", rr.Code)
	}

	got, _ := h.store.GetSetting("gotify_enabled")
	if got != "false" {
		t.Errorf("expected gotify_enabled 'false', got '%s'", got)
	}
}

func TestHandleSettingsGotify_MethodNotAllowed(t *testing.T) {
	h := newTestHandlers(t)

	rr := httptest.NewRecorder()
	req := httptest.NewRequest("PUT", "/api/admin/settings/gotify", nil)
	h.HandleSettingsGotify(rr, req)

	if rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("expected status 405, got %d", rr.Code)
	}
}

func TestHandleSettingsGotifyHTML(t *testing.T) {
	h := newTestHandlers(t)

	// Set some settings to verify they appear in the form
	h.store.SetSetting("gotify_url", "http://gotify:8080")
	h.store.SetSetting("gotify_token", "secret")
	h.store.SetSetting("gotify_enabled", "true")

	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/admin/settings/gotify/html", nil)
	h.HandleSettingsGotifyHTML(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", rr.Code)
	}

	body := rr.Body.String()
	if !strings.Contains(body, "Gotify Notifications") {
		t.Errorf("expected 'Gotify Notifications' in body, got: %s", body)
	}
	if !strings.Contains(body, "http://gotify:8080") {
		t.Errorf("expected URL in form, got: %s", body)
	}
	if !strings.Contains(body, `checked`) {
		t.Errorf("expected checkbox to be checked, got: %s", body)
	}
}

func TestHandleSettingsGotifyHTML_MethodNotAllowed(t *testing.T) {
	h := newTestHandlers(t)

	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/admin/settings/gotify/html", nil)
	h.HandleSettingsGotifyHTML(rr, req)

	if rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("expected status 405, got %d", rr.Code)
	}
}

func TestHandleAuditAPI_FiltersNewestFirstAndPagination(t *testing.T) {
	h := newTestHandlers(t)
	entries := []store.AuditEntry{
		{CreatedAt: "2026-02-01T10:00:00Z", ActorType: "admin", ActorUsername: "admin", AuthMethod: "password", IP: "203.0.113.5", Action: "auth.login.success", EntityType: "session", Summary: "admin signed in", Status: store.AuditStatusSuccess, HTTPStatus: 303},
		{CreatedAt: "2026-02-02T10:00:00Z", ActorType: "api_token", ActorUsername: "mcp", AuthMethod: "bearer", IP: "198.51.100.7", Action: "mcp.job.delete", EntityType: "job", EntityID: "job-9", Summary: "mcp deleted job job-9", Status: store.AuditStatusSuccess, HTTPStatus: 200},
		{CreatedAt: "2026-02-03T10:00:00Z", ActorType: "admin", ActorUsername: "admin", AuthMethod: "password", IP: "203.0.113.5", Action: "job.archive", EntityType: "job", EntityID: "job-1", Summary: "admin archived job job-1", Status: store.AuditStatusSuccess, HTTPStatus: 200},
	}
	for _, e := range entries {
		if err := h.store.RecordAudit(e); err != nil {
			t.Fatalf("record audit: %v", err)
		}
	}

	get := func(query string) auditAPIResponse {
		t.Helper()
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/admin/audit"+query, nil)
		h.HandleAuditAPI(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 for %q, got %d: %s", query, rr.Code, rr.Body.String())
		}
		var resp auditAPIResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response for %q: %v", query, err)
		}
		return resp
	}

	all := get("")
	if all.Count != 3 || len(all.Entries) != 3 {
		t.Fatalf("expected 3 entries, got %d", all.Count)
	}
	if all.Entries[0].EntityID != "job-1" || all.Entries[2].EntityID != "" {
		t.Errorf("expected newest first ordering, got %q then %q", all.Entries[0].EntityID, all.Entries[2].EntityID)
	}

	if got := get("?action=job.archive"); got.Count != 1 || got.Entries[0].EntityID != "job-1" {
		t.Errorf("action filter failed: %+v", got)
	}
	if got := get("?actor=mcp"); got.Count != 1 || got.Entries[0].Action != "mcp.job.delete" {
		t.Errorf("actor filter failed: %+v", got)
	}
	if got := get("?entity_type=job&entity_id=job-9"); got.Count != 1 || got.Entries[0].Action != "mcp.job.delete" {
		t.Errorf("entity filter failed: %+v", got)
	}
	if got := get("?ip=203.0.113.5"); got.Count != 2 {
		t.Errorf("ip filter failed: got %d", got.Count)
	}
	if got := get("?status=success"); got.Count != 3 {
		t.Errorf("status filter failed: got %d", got.Count)
	}
	if got := get("?from=2026-02-02&to=2026-02-02"); got.Count != 1 || got.Entries[0].EntityID != "job-9" {
		t.Errorf("date filter failed: %+v", got)
	}
	page := get("?limit=1&offset=1")
	if page.Count != 1 || page.Limit != 1 || page.Offset != 1 || page.Entries[0].EntityID != "job-9" {
		t.Errorf("pagination failed: %+v", page)
	}

	rr := httptest.NewRecorder()
	h.HandleAuditAPI(rr, httptest.NewRequest(http.MethodPost, "/api/admin/audit", nil))
	if rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("expected 405 for POST, got %d", rr.Code)
	}
}

func TestHandleAuditHTML_RendersEntriesAndFilters(t *testing.T) {
	h := newTestHandlers(t)
	if err := h.store.RecordAudit(store.AuditEntry{
		ActorType: "admin", ActorUsername: "admin", AuthMethod: "password", IP: "203.0.113.5",
		Action: "job.archive", EntityType: "job", EntityID: "job-42",
		Summary: "admin archived job job-42", Status: store.AuditStatusSuccess, HTTPStatus: 200,
		Metadata: `{"job_id":"job-42"}`, UserAgent: "viewer-agent",
	}); err != nil {
		t.Fatalf("record audit: %v", err)
	}

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/admin/audit/html?action=job.archive&actor=admin", nil)
	h.HandleAuditHTML(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{"job.archive", "admin archived job job-42", "203.0.113.5", "job-42", "job_id"} {
		if !strings.Contains(body, want) {
			t.Errorf("expected %q in audit viewer HTML", want)
		}
	}
	if !strings.Contains(body, `value="admin"`) || !strings.Contains(body, `value="job.archive"`) {
		t.Errorf("expected filter values echoed in form")
	}

	empty := httptest.NewRecorder()
	h.HandleAuditHTML(empty, httptest.NewRequest(http.MethodGet, "/api/admin/audit/html?action=does.not.exist", nil))
	if empty.Code != http.StatusOK || !strings.Contains(empty.Body.String(), "No audit entries found") {
		t.Errorf("expected empty-state message, got %d: %s", empty.Code, empty.Body.String())
	}

	bad := httptest.NewRecorder()
	h.HandleAuditHTML(bad, httptest.NewRequest(http.MethodPost, "/api/admin/audit/html", nil))
	if bad.Code != http.StatusMethodNotAllowed {
		t.Errorf("expected 405, got %d", bad.Code)
	}
}

func TestSettingsAuditRedactsSecrets(t *testing.T) {
	h := newTestHandlers(t)

	const (
		gotifySecret = "gotify-super-secret-token-123"
		emailSecret  = "email-smtp-password-456"
		aiSecret     = "ai-api-key-789"
		otelSecret   = "otel-bearer-token-abc"
	)
	newReq := func(method, target, body, contentType string) *http.Request {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		req.RemoteAddr = "203.0.113.40:1234"
		req.AddCookie(&http.Cookie{Name: "ypr_session", Value: "dummy-session"})
		req.Header.Set("User-Agent", "settings-test-agent")
		return req
	}
	expectOK := func(rr *httptest.ResponseRecorder, name string) {
		t.Helper()
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: expected 200, got %d: %s", name, rr.Code, rr.Body.String())
		}
	}

	rr := httptest.NewRecorder()
	h.HandleSettingsGotify(rr, newReq(http.MethodPost, "/api/admin/settings/gotify",
		"url=http://gotify:8080&token="+gotifySecret+"&enabled=true", "application/x-www-form-urlencoded"))
	expectOK(rr, "gotify")

	rr = httptest.NewRecorder()
	h.HandleSettingsEmail(rr, newReq(http.MethodPost, "/api/admin/settings/email",
		`{"smtpPassword":"`+emailSecret+`","smtpHost":"smtp.example.com"}`, "application/json"))
	expectOK(rr, "email")

	rr = httptest.NewRecorder()
	h.HandleSettingsAI(rr, newReq(http.MethodPost, "/api/admin/settings/ai",
		`{"apiKey":"`+aiSecret+`","model":"test-model"}`, "application/json"))
	expectOK(rr, "ai")

	rr = httptest.NewRecorder()
	h.HandleSettingsOTel(rr, newReq(http.MethodPost, "/api/admin/settings/otel",
		`endpoint=http%3A%2F%2Fotel%3A4318&tracesEnabled=true&metricsEnabled=true&traceSampleRate=0.5&headers=`+
			`%7B%22Authorization%22%3A%22Bearer+`+otelSecret+`%22%7D`, "application/x-www-form-urlencoded"))
	expectOK(rr, "otel")

	rr = httptest.NewRecorder()
	h.HandleSettingsUmami(rr, newReq(http.MethodPost, "/api/admin/settings/umami",
		"url=https://analytics.example.com&websiteId=site-1&scriptUrl=", "application/x-www-form-urlencoded"))
	expectOK(rr, "umami")

	rr = httptest.NewRecorder()
	h.HandleLogLevelSet(rr, newReq(http.MethodPost, "/api/admin/settings/log_level", "INFO", ""))
	expectOK(rr, "log_level")

	entries, err := h.store.ListAudit(store.AuditFilter{})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	if len(entries) < 6 {
		t.Fatalf("expected at least 6 settings audit entries, got %d", len(entries))
	}
	wantActions := map[string]bool{
		"settings.gotify.update":    false,
		"settings.email.update":     false,
		"settings.ai.update":        false,
		"settings.otel.update":      false,
		"settings.umami.update":     false,
		"settings.log_level.update": false,
	}
	var gotifyMeta, emailMeta, aiMeta, otelMeta string
	for _, e := range entries {
		if _, ok := wantActions[e.Action]; ok {
			wantActions[e.Action] = true
		}
		if e.EntityType != "settings" {
			continue
		}
		if e.ActorType != "admin" || e.ActorUsername != "admin" || e.AuthMethod != "password" {
			t.Errorf("%s: unexpected actor fields: %+v", e.Action, e)
		}
		if e.IP != "203.0.113.40" {
			t.Errorf("%s: expected IP 203.0.113.40, got %q", e.Action, e.IP)
		}
		if e.Status != store.AuditStatusSuccess || e.HTTPStatus != http.StatusOK {
			t.Errorf("%s: expected success/200, got %s/%d", e.Action, e.Status, e.HTTPStatus)
		}
		blob := e.Summary + " " + e.Metadata + " " + e.UserAgent + " " + e.EntityID
		for _, secret := range []string{gotifySecret, emailSecret, aiSecret, otelSecret} {
			if strings.Contains(blob, secret) {
				t.Errorf("%s: secret value leaked into audit entry: %s", e.Action, blob)
			}
		}
		switch e.Action {
		case "settings.gotify.update":
			gotifyMeta = e.Metadata
		case "settings.email.update":
			emailMeta = e.Metadata
		case "settings.ai.update":
			aiMeta = e.Metadata
		case "settings.otel.update":
			otelMeta = e.Metadata
		}
	}
	for action, seen := range wantActions {
		if !seen {
			t.Errorf("missing audit entry for action %s", action)
		}
	}
	if !strings.Contains(gotifyMeta, `"token_changed":true`) || !strings.Contains(gotifyMeta, `"enabled":true`) {
		t.Errorf("unexpected gotify audit metadata: %s", gotifyMeta)
	}
	if !strings.Contains(emailMeta, `"smtpPassword"`) || !strings.Contains(emailMeta, `"smtpHost"`) {
		t.Errorf("expected email changed key names in metadata: %s", emailMeta)
	}
	if !strings.Contains(aiMeta, `"apiKey"`) || !strings.Contains(aiMeta, `"model"`) {
		t.Errorf("expected ai changed key names in metadata: %s", aiMeta)
	}
	if !strings.Contains(otelMeta, `"headers_changed":true`) || !strings.Contains(otelMeta, `"traces_enabled":true`) {
		t.Errorf("unexpected otel audit metadata: %s", otelMeta)
	}
}

func TestSettingsAuditRecordsFailure(t *testing.T) {
	h := newTestHandlers(t)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/admin/settings/gotify",
		strings.NewReader("url=ftp://bad&token=never-stored-secret&enabled=true"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "203.0.113.41:1234"
	h.HandleSettingsGotify(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rr.Code)
	}
	entries, err := h.store.ListAudit(store.AuditFilter{Action: "settings.gotify.update"})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 failure entry, got %d", len(entries))
	}
	e := entries[0]
	if e.Status != store.AuditStatusFailure || e.HTTPStatus != http.StatusBadRequest {
		t.Errorf("expected failure/400, got %s/%d", e.Status, e.HTTPStatus)
	}
	if strings.Contains(e.Summary+e.Metadata, "never-stored-secret") {
		t.Errorf("secret leaked in failure audit: %+v", e)
	}
}
