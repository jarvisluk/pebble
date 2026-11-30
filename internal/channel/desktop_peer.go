package channel

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"bot-hub/internal/config"
	"bot-hub/internal/desktop"
	"bot-hub/internal/tunnel"
)

func (s *HTTPServer) selfHostID() string {
	if s.hub != nil {
		return s.hub.HostID()
	}
	host, _ := os.Hostname()
	host = strings.TrimSpace(host)
	if host == "" {
		return "pebble"
	}
	return host
}

func (s *HTTPServer) peerDesktopViewAllowed() bool {
	if s.hub == nil || s.hub.Config() == nil {
		return true
	}
	return s.hub.Config().Desktop.ShouldAllowPeerView()
}

func (s *HTTPServer) peerDesktopControlAllowed() bool {
	if s.hub == nil || s.hub.Config() == nil {
		return true
	}
	return s.hub.Config().Desktop.ShouldAllowPeerControl()
}

func (s *HTTPServer) configuredPeerHosts() []config.SyncPeerConfig {
	if s.hub == nil || s.hub.Config() == nil || s.hub.Config().Sync == nil {
		return nil
	}
	sc := s.hub.Config().Sync
	out := make([]config.SyncPeerConfig, 0, len(sc.Peers)+1)
	seen := make(map[string]bool)
	for _, p := range sc.Peers {
		u := strings.TrimRight(strings.TrimSpace(p.URL), "/")
		if u == "" {
			continue
		}
		id := strings.TrimSpace(p.ID)
		if id == "" {
			id = strings.TrimSpace(p.Label)
		}
		if id == "" {
			id = u
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		p.ID = id
		p.URL = u
		if p.Priority <= 0 {
			p.Priority = 20
		}
		out = append(out, p)
	}
	if len(out) == 0 && strings.TrimSpace(sc.PeerURL) != "" {
		u := strings.TrimRight(strings.TrimSpace(sc.PeerURL), "/")
		out = append(out, config.SyncPeerConfig{
			ID:       "peer",
			Label:    "Peer Host",
			URL:      u,
			Token:    sc.PeerToken,
			Priority: 20,
		})
	}
	return out
}

func (s *HTTPServer) findPeerHost(hostID string) (config.SyncPeerConfig, bool) {
	want := strings.TrimSpace(hostID)
	if want == "" {
		return config.SyncPeerConfig{}, false
	}
	for _, p := range s.configuredPeerHosts() {
		if p.ID == want || strings.EqualFold(p.ID, want) {
			return p, true
		}
	}
	return config.SyncPeerConfig{}, false
}

func (s *HTTPServer) dialPeerHTTP(ctx context.Context, peer config.SyncPeerConfig, timeout time.Duration) (*http.Client, string, string, func(), error) {
	if timeout <= 0 {
		timeout = 6 * time.Second
	}
	peerURL := strings.TrimRight(strings.TrimSpace(peer.URL), "/")
	peerToken := strings.TrimSpace(peer.Token)
	if peerURL == "" {
		return nil, "", "", func() {}, errors.New("peer url is empty")
	}
	if strings.HasPrefix(peerURL, "tailcat://") {
		link, linkTok := tunnel.ExtractTokenFromLink(peerURL)
		if peerToken == "" {
			peerToken = linkTok
		}
		dial, closeClient, err := tunnel.Connect(ctx, link)
		if err != nil {
			return nil, "", "", func() {}, err
		}
		cli := &http.Client{
			Timeout: timeout,
			Transport: &http.Transport{
				DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) { return dial(dctx) },
			},
		}
		return cli, "http://tailcat.local", peerToken, func() { _ = closeClient() }, nil
	}
	return &http.Client{Timeout: timeout}, peerURL, peerToken, func() {}, nil
}

type peerHTTPError struct {
	Status int
	Code   string
	Msg    string
}

func (e *peerHTTPError) Error() string {
	if e.Msg != "" {
		return e.Msg
	}
	return fmt.Sprintf("peer desktop request failed (http %d)", e.Status)
}

func (s *HTTPServer) callPeerDesktopJSON(ctx context.Context, hostID, method, endpointPath string, body any, out any) error {
	peer, ok := s.findPeerHost(hostID)
	if !ok {
		return fmt.Errorf("peer host %q not configured", hostID)
	}
	cli, base, tok, cleanup, err := s.dialPeerHTTP(ctx, peer, 8*time.Second)
	if err != nil {
		return err
	}
	defer cleanup()

	var reader io.Reader
	if body != nil {
		b, merr := json.Marshal(body)
		if merr != nil {
			return merr
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+endpointPath, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if rerr != nil {
		return rerr
	}
	if resp.StatusCode >= 400 {
		var errPayload struct {
			Error string `json:"error"`
			Code  string `json:"code"`
		}
		_ = json.Unmarshal(raw, &errPayload)
		return &peerHTTPError{
			Status: resp.StatusCode,
			Code:   errPayload.Code,
			Msg:    strings.TrimSpace(errPayload.Error),
		}
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func (s *HTTPServer) fetchPeerGridThumb(
	ctx context.Context,
	hostID, slot string,
	maxDim, quality int,
	ifNoneMatchHash string,
) (jpegBytes []byte, hash string, stateStr string, unchanged bool, err error) {
	q := url.Values{}
	if slot != "" {
		q.Set("slot", slot)
	}
	if maxDim > 0 {
		q.Set("maxDim", strconv.Itoa(maxDim))
	}
	if quality > 0 {
		q.Set("quality", strconv.Itoa(quality))
	}
	if ifNoneMatchHash != "" {
		q.Set("ifNoneMatchHash", ifNoneMatchHash)
	}
	var resp struct {
		Asleep     bool   `json:"asleep"`
		Unchanged  bool   `json:"unchanged"`
		PowerState string `json:"powerState"`
		Hash       string `json:"hash"`
		JPEGBase64 string `json:"jpegBase64"`
	}
	err = s.callPeerDesktopJSON(ctx, hostID, http.MethodGet, "/api/peer/desktop/thumb?"+q.Encode(), nil, &resp)
	if err != nil {
		var pe *peerHTTPError
		if errors.As(err, &pe) && (pe.Code == "peer_view_disabled" || pe.Code == "screen_recording_denied") {
			return nil, "", "permission_denied", false, err
		}
		return nil, "", "offline", false, err
	}
	if resp.Asleep {
		st := resp.PowerState
		if st == "" {
			st = "frozen"
		}
		return nil, "", st, false, nil
	}
	if resp.Unchanged {
		return nil, resp.Hash, "live", true, nil
	}
	if resp.JPEGBase64 == "" {
		return nil, resp.Hash, "live", true, nil
	}
	raw, derr := base64.StdEncoding.DecodeString(resp.JPEGBase64)
	if derr != nil {
		return nil, "", "live", false, derr
	}
	h := resp.Hash
	if h == "" {
		h = desktop.FrameBytesHash(raw)
	}
	return raw, h, "live", false, nil
}

// --- Peer-only desktop endpoints (/api/peer/desktop/*) enforcing local-only ceilings ---

func (s *HTTPServer) handlePeerDesktopThumb(w http.ResponseWriter, r *http.Request) {
	if !s.peerDesktopViewAllowed() {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error": "peer screen viewing is disabled on this host",
			"code":  "peer_view_disabled",
		})
		return
	}
	slot := strings.TrimSpace(r.URL.Query().Get("slot"))
	maxDim, _ := strconv.Atoi(r.URL.Query().Get("maxDim"))
	quality, _ := strconv.Atoi(r.URL.Query().Get("quality"))
	ifNone := strings.TrimSpace(r.URL.Query().Get("ifNoneMatchHash"))
	if maxDim <= 0 {
		maxDim = 640
	}
	if quality <= 0 {
		quality = 62
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	eng, err := s.localDeskPool().ForSlot(slot)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	fr, hash, pState, err := eng.FrameIfAwake(ctx, maxDim, quality)
	if errors.Is(err, desktop.ErrVirtualScreenAsleep) {
		writeJSON(w, http.StatusOK, map[string]any{
			"asleep":     true,
			"powerState": string(pState),
		})
		return
	}
	if err != nil {
		status := http.StatusBadRequest
		payload := map[string]any{"error": err.Error()}
		if desktop.IsScreenRecordingDeniedError(err) {
			status = http.StatusForbidden
			payload["code"] = "screen_recording_denied"
		}
		writeJSON(w, status, payload)
		return
	}
	if ifNone != "" && hash == ifNone {
		writeJSON(w, http.StatusOK, map[string]any{
			"unchanged":  true,
			"hash":       hash,
			"powerState": string(pState),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"jpegBase64":    fr.JPEGBase64,
		"imageWidth":    fr.ImageWidth,
		"imageHeight":   fr.ImageHeight,
		"logicalX":      fr.LogicalX,
		"logicalY":      fr.LogicalY,
		"logicalWidth":  fr.LogicalWidth,
		"logicalHeight": fr.LogicalHeight,
		"hash":          hash,
		"powerState":    string(pState),
		"timestamp":     fr.Timestamp,
	})
}

func (s *HTTPServer) handlePeerDesktopState(w http.ResponseWriter, r *http.Request) {
	if !s.peerDesktopViewAllowed() {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error": "peer screen viewing is disabled on this host",
			"code":  "peer_view_disabled",
		})
		return
	}
	slot := strings.TrimSpace(r.URL.Query().Get("slot"))
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	eng, err := s.localDeskPool().ForSlot(slot)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	st, err := eng.Status(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":           st,
		"allowPeerView":    s.peerDesktopViewAllowed(),
		"allowPeerControl": s.peerDesktopControlAllowed(),
	})
}

func (s *HTTPServer) handlePeerDesktopFrame(w http.ResponseWriter, r *http.Request) {
	if !s.peerDesktopViewAllowed() {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error": "peer screen viewing is disabled on this host",
			"code":  "peer_view_disabled",
		})
		return
	}
	slot := strings.TrimSpace(r.URL.Query().Get("slot"))
	winID := strings.TrimSpace(r.URL.Query().Get("windowId"))
	maxDim, _ := strconv.Atoi(r.URL.Query().Get("maxDim"))
	quality, _ := strconv.Atoi(r.URL.Query().Get("quality"))
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	eng, err := s.localDeskPool().ForSlot(slot)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	fr, err := eng.Frame(ctx, winID, maxDim, quality)
	if err != nil {
		status := http.StatusBadRequest
		payload := map[string]any{"error": err.Error()}
		if desktop.IsScreenRecordingDeniedError(err) {
			status = http.StatusForbidden
			payload["code"] = "screen_recording_denied"
		}
		writeJSON(w, status, payload)
		return
	}
	writeJSON(w, http.StatusOK, fr)
}

func (s *HTTPServer) handlePeerDesktopWindows(w http.ResponseWriter, r *http.Request) {
	if !s.peerDesktopViewAllowed() {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error": "peer screen viewing is disabled on this host",
			"code":  "peer_view_disabled",
		})
		return
	}
	slot := strings.TrimSpace(r.URL.Query().Get("slot"))
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	eng, err := s.localDeskPool().ForSlot(slot)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	wins, err := eng.Windows(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if wins == nil {
		wins = []desktop.WindowInfo{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"windows": wins})
}

func (s *HTTPServer) handlePeerDesktopFocus(w http.ResponseWriter, r *http.Request) {
	if !s.peerDesktopControlAllowed() {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error": "peer desktop control is disabled on this host",
			"code":  "peer_control_disabled",
		})
		return
	}
	var body struct {
		Slot     string `json:"slot"`
		App      string `json:"app"`
		WindowID string `json:"windowId"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	eng, err := s.localDeskPool().ForSlot(body.Slot)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := eng.Focus(ctx, body.App, body.WindowID); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *HTTPServer) handlePeerDesktopInput(w http.ResponseWriter, r *http.Request) {
	if !s.peerDesktopControlAllowed() {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error": "peer desktop control is disabled on this host",
			"code":  "peer_control_disabled",
		})
		return
	}
	var body struct {
		Slot string `json:"slot"`
		desktop.UnifiedInput
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	eng, err := s.localDeskPool().ForSlot(body.Slot)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := eng.SendInput(ctx, body.UnifiedInput); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
