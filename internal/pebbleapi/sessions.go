package pebbleapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type SessionListRequest struct {
	BotID string
	Query string
	Limit int
}

type SessionRecallRequest struct {
	SessionID string
	BotID     string
	Tail      int
	Offset    int
	Limit     int
	Query     string
	MaxChars  int
	MessageID string
}

type SessionRotateRequest struct {
	BotID       string
	HandoffNote string
	Defer       bool
}

type HistorySearchRequest struct {
	Query     string
	BotID     string
	SessionID string
	Before    string
	After     string
	Limit     int
	MaxChars  int
}

type CacheProbeRequest struct {
	Harness  string
	Provider string
	Model    string
	BotID    string
}

func (c *Client) ListSessions(ctx context.Context, req SessionListRequest) ([]byte, error) {
	if err := c.Check(CapSessionRead, "session list"); err != nil {
		return nil, err
	}
	target := c.ResolveBotID(req.BotID)
	q := url.Values{}
	if target != "" {
		q.Set("botId", target)
	}
	if c.selfBotID != "" {
		q.Set("callerBotId", c.selfBotID)
	}
	if strings.TrimSpace(req.Query) != "" {
		q.Set("query", strings.TrimSpace(req.Query))
	}
	if req.Limit > 0 {
		q.Set("limit", strconv.Itoa(req.Limit))
	}
	apiPath := "/api/sessions"
	if enc := q.Encode(); enc != "" {
		apiPath += "?" + enc
	}
	return c.DoJSON(ctx, http.MethodGet, apiPath, nil)
}

func (c *Client) RecallSession(ctx context.Context, req SessionRecallRequest) ([]byte, error) {
	if err := c.Check(CapSessionRead, "recall_session"); err != nil {
		return nil, err
	}
	sid := strings.TrimSpace(req.SessionID)
	if sid == "" {
		sid = "previous"
	}
	targetBot := strings.TrimSpace(req.BotID)
	if targetBot == "" && sid == "previous" {
		targetBot = c.selfBotID
	}
	q := url.Values{}
	if targetBot != "" {
		q.Set("botId", targetBot)
	}
	if c.selfBotID != "" {
		q.Set("callerBotId", c.selfBotID)
	}
	if req.Tail > 0 {
		q.Set("tail", strconv.Itoa(req.Tail))
	}
	if req.Offset > 0 {
		q.Set("offset", strconv.Itoa(req.Offset))
	}
	if req.Limit > 0 {
		q.Set("limit", strconv.Itoa(req.Limit))
	}
	if strings.TrimSpace(req.Query) != "" {
		q.Set("query", strings.TrimSpace(req.Query))
	}
	if req.MaxChars > 0 {
		q.Set("maxChars", strconv.Itoa(req.MaxChars))
	}
	if strings.TrimSpace(req.MessageID) != "" {
		q.Set("messageId", strings.TrimSpace(req.MessageID))
	}
	apiPath := "/api/sessions/" + url.PathEscape(sid)
	if enc := q.Encode(); enc != "" {
		apiPath += "?" + enc
	}
	return c.DoJSON(ctx, http.MethodGet, apiPath, nil)
}

func (c *Client) RotateSession(ctx context.Context, req SessionRotateRequest) ([]byte, error) {
	if err := c.Check(CapSessionMutate, "session rotate"); err != nil {
		return nil, err
	}
	target := c.ResolveBotID(req.BotID)
	if target == "" {
		return nil, errors.New("bot ID is required (--bot or PEBBLE_BOT_ID)")
	}
	return c.DoJSON(ctx, http.MethodPost, "/api/bots/"+url.PathEscape(target)+"/rotate", map[string]any{
		"handoffNote": req.HandoffNote,
		"defer":       req.Defer,
	})
}

func (c *Client) SearchHistory(ctx context.Context, req HistorySearchRequest) ([]byte, error) {
	if err := c.Check(CapSessionRead, "search_history"); err != nil {
		return nil, err
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return nil, errors.New("query is required")
	}
	targetBot := strings.TrimSpace(req.BotID)
	if targetBot == "" {
		targetBot = c.selfBotID
	}
	q := url.Values{}
	q.Set("query", query)
	if c.selfBotID != "" {
		q.Set("callerBotId", c.selfBotID)
	}
	if req.Limit > 0 {
		q.Set("limit", strconv.Itoa(req.Limit))
	}
	if strings.TrimSpace(req.Before) != "" {
		q.Set("before", strings.TrimSpace(req.Before))
	}
	if strings.TrimSpace(req.After) != "" {
		q.Set("after", strings.TrimSpace(req.After))
	}
	if strings.TrimSpace(req.SessionID) != "" {
		q.Set("sessionId", strings.TrimSpace(req.SessionID))
	}
	if req.MaxChars > 0 {
		q.Set("maxChars", strconv.Itoa(req.MaxChars))
	}
	var apiPath string
	if targetBot != "" && targetBot != "*" {
		apiPath = "/api/bots/" + url.PathEscape(targetBot) + "/history?" + q.Encode()
	} else {
		if targetBot == "*" {
			q.Set("botId", "*")
		}
		apiPath = "/api/history?" + q.Encode()
	}
	return c.DoJSON(ctx, http.MethodGet, apiPath, nil)
}

func (c *Client) ListCacheWindows(ctx context.Context) ([]byte, error) {
	if err := c.Check(CapCacheRead, "cache list"); err != nil {
		return nil, err
	}
	return c.DoJSON(ctx, http.MethodGet, "/api/cache-windows", nil)
}

func (c *Client) StartCacheProbe(ctx context.Context, req CacheProbeRequest) ([]byte, error) {
	if err := c.Check(CapCacheMutate, "cache probe"); err != nil {
		return nil, err
	}
	hVal := strings.TrimSpace(req.Harness)
	bVal := strings.TrimSpace(req.BotID)
	if hVal == "" && bVal == "" {
		return nil, errors.New("--harness or --bot is required")
	}
	payload := map[string]any{}
	if hVal != "" {
		payload["harness"] = hVal
	}
	if pVal := strings.TrimSpace(req.Provider); pVal != "" {
		payload["provider"] = pVal
	}
	if mVal := strings.TrimSpace(req.Model); mVal != "" {
		payload["model"] = mVal
	}
	if bVal != "" {
		payload["botId"] = bVal
	}
	return c.DoJSON(ctx, http.MethodPost, "/api/cache-windows/probe", payload)
}

func (c *Client) CancelCacheProbe(ctx context.Context, profileKey string) ([]byte, error) {
	if err := c.Check(CapCacheMutate, "cache cancel"); err != nil {
		return nil, err
	}
	key := strings.TrimSpace(profileKey)
	if key == "" {
		return nil, errors.New("profileKey is required")
	}
	return c.DoJSON(ctx, http.MethodPost, "/api/cache-windows/probe/cancel", map[string]any{
		"profileKey": key,
	})
}

func (c *Client) DeleteCacheProfile(ctx context.Context, profileKey string) ([]byte, error) {
	if err := c.Check(CapCacheMutate, "cache delete"); err != nil {
		return nil, err
	}
	key := strings.TrimSpace(profileKey)
	if key == "" {
		return nil, errors.New("profileKey is required")
	}
	return c.DoJSON(ctx, http.MethodPost, "/api/cache-windows/profile/delete", map[string]any{
		"profileKey": key,
	})
}
