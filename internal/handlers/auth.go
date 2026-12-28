package handlers

import (
	"context"
	"net/http"

	"github.com/martynvdijke/youtube-playlist-randomizer/internal/store"
	"github.com/martynvdijke/youtube-playlist-randomizer/internal/youtube"
)

func (h *Handlers) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	actor := adminActorFor(r, "oauth_state")

	if oauthErr := r.URL.Query().Get("error"); oauthErr != "" {
		if h.logger != nil {
			h.logger.Warnc(r.Context(), "OAuth provider returned an error", "error", oauthErr)
		}
		h.auditAs(r, actor, "auth.oauth.callback", "oauth_token", "youtube",
			"admin OAuth callback failed: provider rejected the request",
			map[string]any{"reason": "provider_error", "token_saved": false}, store.AuditStatusFailure, http.StatusBadRequest)
		http.Error(w, "Authentication was cancelled or rejected", http.StatusBadRequest)
		return
	}

	code := r.URL.Query().Get("code")
	if code == "" {
		h.auditAs(r, actor, "auth.oauth.callback", "oauth_token", "youtube",
			"admin OAuth callback failed: missing authorization code",
			map[string]any{"reason": "missing_code", "token_saved": false}, store.AuditStatusFailure, http.StatusBadRequest)
		http.Error(w, "Missing authorization code", http.StatusBadRequest)
		return
	}

	// Verify the browser-bound state and consume it before exchanging the code
	// or doing any other work.
	state := r.URL.Query().Get("state")
	if !h.verifyOAuthState(r, state) {
		h.clearOAuthStateCookie(w)
		if h.logger != nil {
			h.logger.Warnc(r.Context(), "OAuth callback rejected: invalid or replayed state")
		}
		h.auditAs(r, actor, "auth.oauth.callback", "oauth_token", "youtube",
			"admin OAuth callback rejected: invalid or replayed state",
			map[string]any{"reason": "invalid_state", "token_saved": false}, store.AuditStatusFailure, http.StatusBadRequest)
		http.Error(w, "Invalid or expired OAuth state", http.StatusBadRequest)
		return
	}
	h.clearOAuthStateCookie(w)

	if h.oauthSetup == nil {
		h.auditAs(r, actor, "auth.oauth.callback", "oauth_token", "youtube",
			"admin OAuth callback failed: OAuth is not configured",
			map[string]any{"reason": "oauth_not_configured", "token_saved": false}, store.AuditStatusFailure, http.StatusInternalServerError)
		http.Error(w, "OAuth not configured", http.StatusInternalServerError)
		return
	}

	if err := youtube.HandleCallback(h.oauthSetup, code, h.dataDir); err != nil {
		if h.logger != nil {
			h.logger.Errorc(r.Context(), "OAuth callback error", "error", err.Error())
		}
		h.auditAs(r, actor, "auth.oauth.callback", "oauth_token", "youtube",
			"admin OAuth callback failed: token exchange failed",
			map[string]any{"reason": "token_exchange_failed", "token_saved": false}, store.AuditStatusFailure, http.StatusInternalServerError)
		http.Error(w, "Authentication failed", http.StatusInternalServerError)
		return
	}

	if h.logger != nil {
		h.logger.Infoc(r.Context(), "OAuth authentication successful! Token saved. Recreating YouTube client...")
	}

	clientRecreated := false
	newClient, err := youtube.NewClient(context.Background(), h.clientSecretPath, h.dataDir, h.otel, h.logger)
	if err == nil && newClient != nil {
		h.setYTClient(newClient)
		if h.jobRunner != nil {
			h.jobRunner.SetYTClient(newClient)
		}
		clientRecreated = true
		if h.logger != nil {
			h.logger.Infoc(r.Context(), "YouTube client recreated successfully!")
		}
	} else if err == nil && newClient == nil {
		if h.logger != nil {
			h.logger.Warnc(r.Context(), "Token still invalid after callback (unexpected)")
		}
	} else {
		if h.logger != nil {
			h.logger.Warnc(r.Context(), "New client error (non-critical)", "error", err.Error())
		}
		if newClient != nil {
			h.setYTClient(newClient)
			if h.jobRunner != nil {
				h.jobRunner.SetYTClient(newClient)
			}
			clientRecreated = true
		}
	}

	h.auditAs(r, actor, "auth.oauth.callback", "oauth_token", "youtube",
		"admin completed YouTube OAuth callback and saved token",
		map[string]any{"token_saved": true, "client_recreated": clientRecreated}, store.AuditStatusSuccess, http.StatusOK)

	w.Header().Set("Content-Type", "text/html")
	tmpl.ExecuteTemplate(w, "authSuccess", nil)
}

func (h *Handlers) handleAuth(w http.ResponseWriter, r *http.Request) {
	h.renderAuthRequired(w, r)
}

func (h *Handlers) renderAuthRequired(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	if h.oauthSetup == nil {
		tmpl.ExecuteTemplate(w, "authNotConfigured", nil)
		return
	}
	tmpl.ExecuteTemplate(w, "authRequired", AuthRequiredData{
		AuthURL: h.oauthURLWithState(h.issueOAuthState(w)),
	})
}
