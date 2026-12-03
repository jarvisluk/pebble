package channel

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"bot-hub/internal/hub"
	"bot-hub/internal/protocol"
	"bot-hub/internal/update"
)

func (s *HTTPServer) updateManager() *update.Manager {
	s.updaterMu.Lock()
	defer s.updaterMu.Unlock()
	if s.updater != nil {
		return s.updater
	}
	var stateDir string
	if s.hub != nil && s.hub.Config() != nil && strings.TrimSpace(s.hub.Config().StateFile) != "" {
		stateDir = filepath.Dir(s.hub.Config().StateFile)
	}
	var drainHooks *update.DrainHooks
	if s.hub != nil {
		h := s.hub
		drainHooks = &update.DrainHooks{
			BeginDrain: func(reason string) update.DrainStatus {
				a := h.BeginDrain(reason)
				return toUpdateDrainStatus(a)
			},
			EndDrain: h.EndDrain,
			WaitDrained: func(ctx context.Context, onChange func(update.DrainStatus)) error {
				return h.WaitDrained(ctx, func(a hub.DrainActivity) {
					if onChange != nil {
						onChange(toUpdateDrainStatus(a))
					}
				})
			},
			WaitIdle: func(ctx context.Context, quiet time.Duration, onChange func(update.DrainStatus)) error {
				return h.WaitIdle(ctx, quiet, func(a hub.DrainActivity) {
					if onChange != nil {
						onChange(toUpdateDrainStatus(a))
					}
				})
			},
		}
	}
	s.updater = update.NewManager(update.Options{
		StateDir:       stateDir,
		CurrentVersion: protocol.AppVersion,
		Drain:          drainHooks,
		OnChange: func(st update.Status) {
			if s.hub != nil {
				s.hub.BroadcastUpdateStatus(st)
			}
		},
	})
	return s.updater
}

func toUpdateDrainStatus(a hub.DrainActivity) update.DrainStatus {
	return update.DrainStatus{
		ActiveTurns:   a.ActiveTurns,
		QueuedTurns:   a.QueuedTurns,
		ActiveTasks:   a.ActiveTasks,
		PendingInputs: a.PendingInputs,
	}
}

func (s *HTTPServer) handleUpdateStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.updateManager().Status())
}

func (s *HTTPServer) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Channel string `json:"channel"`
		Proxy   string `json:"proxy"`
	}
	if r.Body != nil {
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&body)
		if err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
			return
		}
	}
	if ch := strings.ToLower(strings.TrimSpace(body.Channel)); ch != "" && ch != update.ChannelStable && ch != update.ChannelPrerelease {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid update channel (expected stable or prerelease)"})
		return
	}
	if _, err := update.ValidateProxyURL(body.Proxy); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	st := s.updateManager().CheckNow(ctx, body.Channel, body.Proxy)
	writeJSON(w, http.StatusOK, st)
}

func (s *HTTPServer) handleUpdateConfig(w http.ResponseWriter, r *http.Request) {
	var patch update.ConfigPatch
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&patch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
		return
	}
	st, err := s.updateManager().UpdateConfig(patch)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func isLoopbackDirectRequest(r *http.Request) bool {
	if r == nil || viaTailcat(r) || viaTailscale(r) {
		return false
	}
	if strings.TrimSpace(r.Header.Get("X-Forwarded-For")) != "" ||
		strings.TrimSpace(r.Header.Get("Forwarded")) != "" {
		return false
	}
	host := strings.TrimSpace(r.RemoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *HTTPServer) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Version         string `json:"version"`
		Channel         string `json:"channel"`
		Proxy           string `json:"proxy"`
		LocalPath       string `json:"localPath"`
		IdleSeconds     int    `json:"idleSeconds"`
		DrainTimeoutSec int    `json:"drainTimeoutSec"`
		Force           bool   `json:"force"`
	}
	if r.Body != nil {
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&body)
		if err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
			return
		}
	}
	if body.DrainTimeoutSec < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "drainTimeoutSec must be >= 0"})
		return
	}
	if body.IdleSeconds < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "idleSeconds must be >= 0"})
		return
	}
	if strings.TrimSpace(body.LocalPath) != "" && !isLoopbackDirectRequest(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error": "localPath self-update is restricted to loopback requests",
			"code":  update.ErrCodeLocalUpdateForbidden,
		})
		return
	}

	st, err := s.updateManager().StartApply(r.Context(), update.ApplyOptions{
		Version:         body.Version,
		Channel:         body.Channel,
		Proxy:           body.Proxy,
		LocalPath:       body.LocalPath,
		IdleSeconds:     body.IdleSeconds,
		DrainTimeoutSec: body.DrainTimeoutSec,
		Force:           body.Force,
	})
	if err != nil {
		code := update.ErrorCodeOf(err)
		httpStatus := http.StatusBadRequest
		switch code {
		case update.ErrCodeSelfUpdateUnsupported:
			httpStatus = http.StatusNotImplemented
		case update.ErrCodeNotWritable, update.ErrCodeLocalUpdateForbidden:
			httpStatus = http.StatusForbidden
		case update.ErrCodeBusy:
			httpStatus = http.StatusConflict
		case update.ErrCodeNetwork, update.ErrCodeRateLimited:
			httpStatus = http.StatusBadGateway
		}
		payload := map[string]any{"error": err.Error()}
		if code != "" {
			payload["code"] = code
		}
		writeJSON(w, httpStatus, payload)
		return
	}
	if update.IsApplyingState(st.State) {
		writeJSON(w, http.StatusAccepted, st)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *HTTPServer) handleUpdateCancel(w http.ResponseWriter, _ *http.Request) {
	st, err := s.updateManager().CancelApply()
	if err != nil {
		code := update.ErrorCodeOf(err)
		httpStatus := http.StatusBadRequest
		if code == update.ErrCodeBusy {
			httpStatus = http.StatusConflict
		}
		payload := map[string]any{"error": err.Error()}
		if code != "" {
			payload["code"] = code
		}
		writeJSON(w, httpStatus, payload)
		return
	}
	writeJSON(w, http.StatusOK, st)
}
