package channel

import (
	"bot-hub/internal/hub"
	"bot-hub/internal/state"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
)

func scopedCallerContext(r *http.Request) context.Context {
	ctx := r.Context()
	if p := authPrincipalFromRequest(r); p.Kind == principalScoped {
		if p.BotID != "" {
			ctx = hub.WithCallerBotID(ctx, p.BotID)
		}
		if p.TaskID != "" {
			ctx = hub.WithCallerTaskID(ctx, p.TaskID)
		}
	}
	return ctx
}

func (s *HTTPServer) ensureRippleAccessible(w http.ResponseWriter, r *http.Request, rippleID string) bool {
	p := authPrincipalFromRequest(r)
	if p.Kind != principalScoped || p.BotID == "" {
		return true
	}
	ripple, err := s.hub.GetRipple(rippleID)
	if err != nil {
		return true
	}
	if s.hub.IsPrivateFor(ripple.BotID, p.BotID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "bot ripple is private"})
		return false
	}
	return true
}

func (s *HTTPServer) ensureRippleOwned(w http.ResponseWriter, r *http.Request, rippleID string) bool {
	p := authPrincipalFromRequest(r)
	if p.Kind != principalScoped {
		return true
	}
	ripple, err := s.hub.GetRipple(rippleID)
	if err != nil {
		return true
	}
	if p.BotID == "" || ripple.BotID != p.BotID {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "scoped bot token cannot control another bot's ripple"})
		return false
	}
	return true
}

func (s *HTTPServer) handleListBotRipples(w http.ResponseWriter, r *http.Request) {
	if s.hub == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "hub unavailable"})
		return
	}
	botID := r.PathValue("id")
	if p := authPrincipalFromRequest(r); p.Kind == principalScoped && s.hub.IsPrivateFor(botID, p.BotID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "bot ripples are private"})
		return
	}
	q := r.URL.Query()
	limit := 30
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	ripples, err := s.hub.ListRipples(botID, state.RippleListFilter{
		Status: q.Get("status"),
		Limit:  limit,
	})
	if err != nil {
		writeHubErr(w, err)
		return
	}
	if ripples == nil {
		ripples = []state.Ripple{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ripples": ripples})
}

func (s *HTTPServer) handleCreateRipple(w http.ResponseWriter, r *http.Request) {
	if s.hub == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "hub unavailable"})
		return
	}
	botID := r.PathValue("id")
	if p := authPrincipalFromRequest(r); p.Kind == principalScoped {
		if p.BotID == "" || p.BotID != botID {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "scoped bot token cannot create ripples on another bot"})
			return
		}
		if s.hub.IsPrivateFor(botID, p.BotID) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "bot ripples are private"})
			return
		}
	}
	var req hub.RippleCreateRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
		return
	}
	req.BotID = botID
	created, err := s.hub.CreateRipple(scopedCallerContext(r), req)
	if err != nil {
		writeHubErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *HTTPServer) handleGetRipple(w http.ResponseWriter, r *http.Request) {
	if s.hub == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "hub unavailable"})
		return
	}
	rippleID := r.PathValue("rippleId")
	if !s.ensureRippleAccessible(w, r, rippleID) {
		return
	}
	ripple, err := s.hub.GetRipple(rippleID)
	if err != nil {
		writeHubErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ripple)
}

func (s *HTTPServer) handleUpdateRipple(w http.ResponseWriter, r *http.Request) {
	if s.hub == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "hub unavailable"})
		return
	}
	rippleID := r.PathValue("rippleId")
	if !s.ensureRippleOwned(w, r, rippleID) {
		return
	}
	var req hub.RippleUpdateRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
		return
	}
	updated, err := s.hub.UpdateRipple(scopedCallerContext(r), rippleID, req)
	if err != nil {
		writeHubErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *HTTPServer) handleAddRippleMembers(w http.ResponseWriter, r *http.Request) {
	if s.hub == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "hub unavailable"})
		return
	}
	rippleID := r.PathValue("rippleId")
	if !s.ensureRippleOwned(w, r, rippleID) {
		return
	}
	var req hub.RippleAddMembersRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
		return
	}
	members, err := s.hub.AddRippleMembers(scopedCallerContext(r), rippleID, req)
	if err != nil {
		writeHubErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"members": members})
}

func (s *HTTPServer) handleSwitchRippleMemberModel(w http.ResponseWriter, r *http.Request) {
	if s.hub == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "hub unavailable"})
		return
	}
	rippleID := r.PathValue("rippleId")
	if !s.ensureRippleOwned(w, r, rippleID) {
		return
	}
	alias := r.PathValue("alias")
	var req hub.RippleModelSwitchRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
		return
	}
	member, err := s.hub.SwitchRippleMemberModel(scopedCallerContext(r), rippleID, alias, req)
	if err != nil {
		writeHubErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, member)
}

func (s *HTTPServer) handleLandRippleMember(w http.ResponseWriter, r *http.Request) {
	if s.hub == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "hub unavailable"})
		return
	}
	rippleID := r.PathValue("rippleId")
	if !s.ensureRippleOwned(w, r, rippleID) {
		return
	}
	alias := r.PathValue("alias")
	var body struct {
		RemoveWorktree bool `json:"removeWorktree"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
			return
		}
	}
	if !body.RemoveWorktree && queryBool(r, "removeWorktree") {
		body.RemoveWorktree = true
	}
	res, err := s.hub.LandRippleMember(scopedCallerContext(r), rippleID, alias, body.RemoveWorktree)
	if err != nil {
		if errors.Is(err, hub.ErrLandConflict) && res != nil {
			writeJSON(w, http.StatusConflict, res)
			return
		}
		writeHubErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *HTTPServer) handleRetireRippleMember(w http.ResponseWriter, r *http.Request) {
	if s.hub == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "hub unavailable"})
		return
	}
	rippleID := r.PathValue("rippleId")
	if !s.ensureRippleOwned(w, r, rippleID) {
		return
	}
	alias := r.PathValue("alias")
	var body struct {
		Force bool `json:"force"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
			return
		}
	}
	if !body.Force && queryBool(r, "force") {
		body.Force = true
	}
	member, err := s.hub.RetireRippleMember(scopedCallerContext(r), rippleID, alias, body.Force)
	if err != nil {
		writeHubErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, member)
}

func (s *HTTPServer) handleListRipplePosts(w http.ResponseWriter, r *http.Request) {
	if s.hub == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "hub unavailable"})
		return
	}
	rippleID := r.PathValue("rippleId")
	if !s.ensureRippleAccessible(w, r, rippleID) {
		return
	}
	q := r.URL.Query()
	var afterSeq int64
	if raw := strings.TrimSpace(q.Get("afterSeq")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid afterSeq"})
			return
		}
		afterSeq = v
	}
	limit := 200
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	posts, err := s.hub.ListRipplePosts(rippleID, state.RipplePostFilter{
		AfterSeq: afterSeq,
		Limit:    limit,
		Member:   q.Get("member"),
	})
	if err != nil {
		writeHubErr(w, err)
		return
	}
	if posts == nil {
		posts = []state.RipplePost{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"posts": posts})
}

func (s *HTTPServer) handlePostRippleBoard(w http.ResponseWriter, r *http.Request) {
	if s.hub == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "hub unavailable"})
		return
	}
	rippleID := r.PathValue("rippleId")
	if !s.ensureRippleOwned(w, r, rippleID) {
		return
	}
	var req hub.RipplePostRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
		return
	}
	// Prevent sub-bot workers from spoofing coordinator/system authorship on the board.
	if p := authPrincipalFromRequest(r); p.Kind == principalScoped && p.TaskID != "" {
		req.AuthorKind = state.RippleAuthorWorker
		req.AuthorID = p.TaskID
	}
	post, err := s.hub.PostRippleBoard(scopedCallerContext(r), rippleID, req)
	if err != nil {
		writeHubErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, post)
}
