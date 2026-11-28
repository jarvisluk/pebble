package channel

import (
	"bot-hub/internal/cachewindow"
	"bot-hub/internal/hub"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

func (s *HTTPServer) handleListCacheWindows(w http.ResponseWriter, _ *http.Request) {
	res, err := s.hub.ListCacheWindows()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *HTTPServer) handleStartCacheProbe(w http.ResponseWriter, r *http.Request) {
	var req hub.StartCacheProbeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
		return
	}
	job, err := s.hub.StartCacheWindowProbe(req)
	if err != nil {
		status := http.StatusBadRequest
		switch {
		case errors.Is(err, cachewindow.ErrProbeAlreadyRunning):
			status = http.StatusConflict
		case errors.Is(err, hub.ErrBotNotFound):
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, job)
}

func (s *HTTPServer) handleCancelCacheProbe(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProfileKey string `json:"profileKey"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
		return
	}
	if strings.TrimSpace(req.ProfileKey) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "profileKey is required"})
		return
	}
	cancelled := s.hub.CancelCacheWindowProbe(req.ProfileKey)
	writeJSON(w, http.StatusOK, map[string]any{"cancelled": cancelled})
}

func (s *HTTPServer) handleDeleteCacheProfile(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProfileKey string `json:"profileKey"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
		return
	}
	if strings.TrimSpace(req.ProfileKey) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "profileKey is required"})
		return
	}
	if err := s.hub.DeleteCacheWindowProfile(req.ProfileKey); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}
