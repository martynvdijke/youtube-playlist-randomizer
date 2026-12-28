package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/martynvdijke/youtube-playlist-randomizer/internal/store"
)

func (h *Handlers) handleRandomize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	if h.getYTClient() == nil {
		h.audit(r, "randomize.create", "job", "", "admin randomize request rejected: YouTube API not available",
			map[string]any{"channel": "json", "reason": "youtube_unavailable"}, store.AuditStatusFailure, http.StatusBadRequest)
		writeError(w, http.StatusBadRequest, "YouTube API not available in mock mode")
		return
	}

	var req RandomizeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.audit(r, "randomize.create", "job", "", "admin randomize request rejected: invalid request body",
			map[string]any{"channel": "json", "reason": "invalid_body"}, store.AuditStatusFailure, http.StatusBadRequest)
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	ids := req.PlaylistIDs
	if len(ids) == 0 && req.PlaylistID != "" {
		ids = []string{req.PlaylistID}
	}
	if len(ids) == 0 || req.NewName == "" {
		h.audit(r, "randomize.create", "job", "", "admin randomize request rejected: missing playlist or target name",
			map[string]any{"channel": "json", "reason": "missing_fields", "source_playlist_ids": ids, "target_playlist_name": req.NewName},
			store.AuditStatusFailure, http.StatusBadRequest)
		writeError(w, http.StatusBadRequest, "playlistId(s) and newName are required")
		return
	}

	jobID := fmt.Sprintf("%d", time.Now().UnixNano())

	if err := h.store.CreateJob(jobID, ids[0], "", req.NewName, ids[1:]...); err != nil {
		h.audit(r, "randomize.create", "job", jobID, "admin randomize request failed: could not create job",
			map[string]any{"channel": "json", "reason": "job_create_failed", "source_playlist_ids": ids, "target_playlist_name": req.NewName},
			store.AuditStatusFailure, http.StatusInternalServerError)
		writeError(w, http.StatusInternalServerError, "Failed to create job")
		return
	}

	if h.otel != nil {
		h.otel.RecordJobCreated(r.Context())
	}

	jp := h.jobRunner.Run(r.Context(), jobID, req.NewName, ids...)
	status := ""
	if jp != nil {
		status = string(jp.Status)
	}

	h.audit(r, "randomize.create", "job", jobID,
		fmt.Sprintf("admin started randomize job %s (%q) from %d source playlist(s)", jobID, req.NewName, len(ids)),
		map[string]any{
			"channel":               "json",
			"job_id":                jobID,
			"source_playlist_ids":   ids,
			"source_playlist_count": len(ids),
			"target_playlist_name":  req.NewName,
			"status":                status,
		},
		store.AuditStatusSuccess, http.StatusAccepted)

	writeJSON(w, http.StatusAccepted, JobResponse{JobID: jobID, Status: jp.Status})
}

func (h *Handlers) handleRandomizeHTML(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		tmpl.ExecuteTemplate(w, "randomizeError", RandomizeErrorData{Error: "Method not allowed"})
		return
	}

	if h.getYTClient() == nil {
		h.audit(r, "randomize.create", "job", "", "admin randomize request rejected: YouTube API not available",
			map[string]any{"channel": "html", "reason": "youtube_unavailable"}, store.AuditStatusFailure, http.StatusBadRequest)
		w.WriteHeader(http.StatusBadRequest)
		tmpl.ExecuteTemplate(w, "randomizeError", RandomizeErrorData{Error: "YouTube API not available in mock mode"})
		return
	}

	playlistIDs := r.Form["playlistId"]
	newName := r.FormValue("newName")

	if len(playlistIDs) == 0 || newName == "" {
		h.audit(r, "randomize.create", "job", "", "admin randomize request rejected: missing playlist or target name",
			map[string]any{"channel": "html", "reason": "missing_fields", "source_playlist_ids": playlistIDs, "target_playlist_name": newName},
			store.AuditStatusFailure, http.StatusBadRequest)
		w.WriteHeader(http.StatusBadRequest)
		tmpl.ExecuteTemplate(w, "randomizeError", RandomizeErrorData{Error: "playlistId(s) and newName are required"})
		return
	}

	jobID := fmt.Sprintf("%d", time.Now().UnixNano())

	if err := h.store.CreateJob(jobID, playlistIDs[0], "", newName, playlistIDs[1:]...); err != nil {
		h.audit(r, "randomize.create", "job", jobID, "admin randomize request failed: could not create job",
			map[string]any{"channel": "html", "reason": "job_create_failed", "source_playlist_ids": playlistIDs, "target_playlist_name": newName},
			store.AuditStatusFailure, http.StatusInternalServerError)
		w.WriteHeader(http.StatusInternalServerError)
		tmpl.ExecuteTemplate(w, "randomizeError", RandomizeErrorData{Error: fmt.Sprintf("Failed to create job: %s", err.Error())})
		return
	}

	jp := h.jobRunner.Run(r.Context(), jobID, newName, playlistIDs...)
	status := ""
	if jp != nil {
		status = string(jp.Status)
	}

	h.audit(r, "randomize.create", "job", jobID,
		fmt.Sprintf("admin started randomize job %s (%q) from %d source playlist(s)", jobID, newName, len(playlistIDs)),
		map[string]any{
			"channel":               "html",
			"job_id":                jobID,
			"source_playlist_ids":   playlistIDs,
			"source_playlist_count": len(playlistIDs),
			"target_playlist_name":  newName,
			"status":                status,
		},
		store.AuditStatusSuccess, http.StatusOK)

	writeJobProgressHTML(w, jobID, jp)
}
