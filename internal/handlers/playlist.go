package handlers

import (
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/martynvdijke/youtube-playlist-randomizer/internal/store"
)

func (h *Handlers) handlePlaylists(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	client := h.getYTClient()
	if client == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"playlists":  []PlaylistResponse{},
			"authNeeded": true,
			"authURL":    h.oauthURLWithState(h.issueOAuthState(w)),
		})
		return
	}

	playlists, err := client.GetPlaylists(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, err := h.store.AddQuota(store.QuotaListPlaylists); err != nil {
		h.logger.Warnc(r.Context(), "failed to track quota", "error", err.Error())
	}

	resp := make([]PlaylistResponse, 0, len(playlists))
	for _, pl := range playlists {
		resp = append(resp, PlaylistResponse{
			ID:        pl.ID,
			Title:     pl.Title,
			ItemCount: pl.ItemCount,
		})
	}

	writeJSON(w, http.StatusOK, resp)
}

func (h *Handlers) handlePlaylistsHTML(w http.ResponseWriter, r *http.Request) {
	query := strings.ToLower(r.URL.Query().Get("q"))

	client := h.getYTClient()
	if client == nil {
		h.renderAuthRequired(w, r)
		return
	}

	playlists, err := client.GetPlaylists(r.Context())
	if err != nil {
		if h.logger != nil {
			h.logger.Warnc(r.Context(), "failed to load playlists", "error", err.Error())
		}
		retryURL := "/api/playlists/html"
		if q := r.URL.Query().Get("q"); q != "" {
			retryURL += "?q=" + url.QueryEscape(q)
		}
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("HX-Retarget", "#error")
		w.Header().Set("HX-Reswap", "innerHTML")
		w.WriteHeader(http.StatusInternalServerError)
		tmpl.ExecuteTemplate(w, "playlistError", PlaylistErrorData{
			Message:  "We couldn't load your playlists right now. Please try again.",
			RetryURL: retryURL,
		})
		return
	}
	if _, err := h.store.AddQuota(store.QuotaListPlaylists); err != nil {
		h.logger.Warnc(r.Context(), "failed to track quota", "error", err.Error())
	}

	quota, _ := h.store.GetQuota()

	var filtered []PlaylistResponse
	for _, pl := range playlists {
		if query == "" || strings.Contains(strings.ToLower(pl.Title), query) {
			filtered = append(filtered, PlaylistResponse{
				ID: pl.ID, Title: pl.Title, ItemCount: pl.ItemCount,
			})
		}
	}

	w.Header().Set("Content-Type", "text/html")
	if len(filtered) == 0 {
		if query != "" {
			tmpl.ExecuteTemplate(w, "noResults", nil)
		} else {
			tmpl.ExecuteTemplate(w, "emptyPlaylists", nil)
		}
		return
	}

	cards := make([]PlaylistCardData, 0, len(filtered))
	for _, pl := range filtered {
		cost := store.QuotaCreatePlaylist + pl.ItemCount*store.QuotaInsertItem
		insufficient := quota != nil && quota.Remaining < cost
		btnClass := "btn btn-randomize"
		btnText := "Randomize"
		if insufficient {
			btnClass += " btn-warning"
			btnText = "Randomize (may resume later)"
		}

		itemCountStr := "?"
		if pl.ItemCount > 0 {
			itemCountStr = strconv.Itoa(pl.ItemCount)
		}

		modalURL := template.URL(fmt.Sprintf("/api/modal/html?id=%s&itemCount=%d&title=%s",
			pl.ID, pl.ItemCount, url.QueryEscape(pl.Title)))

		cards = append(cards, PlaylistCardData{
			ID:           pl.ID,
			Title:        pl.Title,
			ItemCount:    pl.ItemCount,
			ItemCountStr: itemCountStr,
			Cost:         cost,
			ButtonClass:  btnClass,
			ButtonText:   btnText,
			ModalURL:     modalURL,
		})
	}

	tmpl.ExecuteTemplate(w, "playlistCards", cards)
}

func (h *Handlers) handleModalHTML(w http.ResponseWriter, r *http.Request) {
	playlistID := r.URL.Query().Get("id")
	itemCountStr := r.URL.Query().Get("itemCount")
	itemCount, _ := strconv.Atoi(itemCountStr)
	title := r.URL.Query().Get("title")
	if title == "" {
		title = "Selected Playlist"
	}

	quota, _ := h.store.GetQuota()
	cost := store.QuotaCreatePlaylist + itemCount*store.QuotaInsertItem

	now := time.Now()
	monthYear := now.Format("January 2006")
	defaultName := fmt.Sprintf("%s-randomized-%s", title, monthYear)

	w.Header().Set("Content-Type", "text/html")
	lowQuota := quota != nil && quota.Remaining < cost
	var warningHTML template.HTML
	if lowQuota {
		warningHTML = `<div class="quota-warning-banner"><p>⚠️ Insufficient quota for one session. The job will save progress and auto-resume when quota is available (within ~24h).</p></div>`
	}

	tmpl.ExecuteTemplate(w, "modal", ModalData{
		PlaylistIDs:    playlistID,
		FirstID:        playlistID,
		Title:          title,
		DefaultName:    defaultName,
		Cost:           cost,
		QuotaCostClass: quotaCostClass(quota, cost),
		QuotaText:      quotaText(quota, cost),
		WarningHTML:    warningHTML,
	})
}

func (h *Handlers) handlePlaylistPreviewHTML(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	playlistID := r.URL.Query().Get("id")
	if playlistID == "" {
		http.Error(w, "Missing playlist ID", http.StatusBadRequest)
		return
	}

	client := h.getYTClient()
	if client == nil {
		http.Error(w, "YouTube API not available", http.StatusBadRequest)
		return
	}

	items, err := client.GetPlaylistItems(r.Context(), playlistID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if _, err := h.store.AddQuota(store.QuotaListPlaylistItems); err != nil {
		h.logger.Warnc(r.Context(), "failed to track quota", "error", err.Error())
	}

	title := r.URL.Query().Get("title")
	totalItems := len(items)
	showAll := r.URL.Query().Get("all") == "1"

	// Cap the preview at 50 items unless the user explicitly asks for all.
	maxItems := 50
	if !showAll && len(items) > maxItems {
		items = items[:maxItems]
	}

	previewItems := make([]PreviewItemData, 0, len(items))
	for _, item := range items {
		previewItems = append(previewItems, PreviewItemData{
			ThumbnailURL: item.ThumbnailURL,
			Title:        item.Title,
			VideoID:      item.VideoID,
			ChannelTitle: item.ChannelTitle,
		})
	}

	data := previewModalData{
		Title:      title,
		TotalItems: totalItems,
		ShowCount:  len(previewItems),
		Truncated:  len(previewItems) < totalItems,
		YouTubeURL: template.URL("https://www.youtube.com/playlist?list=" + url.QueryEscape(playlistID)),
		Items:      previewItems,
	}
	if data.Truncated {
		data.ShowAllURL = template.URL(fmt.Sprintf("/api/playlists/preview/html?id=%s&title=%s&all=1",
			url.QueryEscape(playlistID), url.QueryEscape(title)))
	}

	w.Header().Set("Content-Type", "text/html")
	tmpl.ExecuteTemplate(w, "previewModal", data)
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
