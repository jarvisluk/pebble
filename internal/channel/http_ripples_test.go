package channel

import (
	"bot-hub/internal/config"
	"bot-hub/internal/harness"
	"bot-hub/internal/hub"
	"bot-hub/internal/state"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHTTPRippleEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	store, err := state.NewStore(filepath.Join(tmp, "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	reg := harness.NewRegistry()
	th := &taskHTTPHarness{
		fn: func(ctx context.Context, opts harness.RunOptions) (*harness.TurnResult, error) {
			return &harness.TurnResult{
				BotID:     opts.Bot.ID,
				SessionID: "r_sess_" + opts.ExtraEnv["PEBBLE_RIPPLE_ALIAS"],
				Text:      "completed turn",
			}, nil
		},
	}
	reg.Register(th)

	cfg := &config.HubConfig{
		ProjectRoot: tmp,
		SharedDir:   filepath.Join(tmp, "workspaces", "_shared"),
		StateFile:   filepath.Join(tmp, "sessions.json"),
		MessagesDir: filepath.Join(tmp, "messages"),
		Bots: []config.BotConfig{
			{ID: "ops", Name: "Ops", Workspace: filepath.Join(tmp, "workspaces", "ops"), Harness: "opencode"},
		},
	}
	h := hub.New(cfg, store, nil, reg)
	defer h.Close()

	srv := NewHTTPServer(h, config.HTTPConfig{Host: "127.0.0.1"})
	defer srv.Shutdown(t.Context())
	handler := srv.srv.Handler

	doJSON := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Host = "127.0.0.1:3789"
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. POST /api/bots/ops/ripples -> 201
	rec := doJSON(http.MethodPost, "/api/bots/ops/ripples", `{"title":"API Audit","goal":"Audit routes in parallel"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create ripple status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created state.Ripple
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.ID == "" {
		t.Fatalf("unmarshal created ripple: %v body=%s", err, rec.Body.String())
	}

	// 2. POST /api/ripples/{id}/members -> 201
	mRec := doJSON(http.MethodPost, "/api/ripples/"+created.ID+"/members", `{"alias":"auditor","role":"worker","brief":"Audit auth routes"}`)
	if mRec.Code != http.StatusCreated {
		t.Fatalf("add member status=%d body=%s", mRec.Code, mRec.Body.String())
	}

	// Wait until member reaches waiting.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		gRec := doJSON(http.MethodGet, "/api/ripples/"+created.ID, "")
		var cur state.Ripple
		_ = json.Unmarshal(gRec.Body.Bytes(), &cur)
		if cur.WaitingCount >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 3. POST /api/ripples/{id}/posts -> 201
	pRec := doJSON(http.MethodPost, "/api/ripples/"+created.ID+"/posts", `{"authorKind":"user","authorAlias":"user","body":"@auditor also check rate limits"}`)
	if pRec.Code != http.StatusCreated {
		t.Fatalf("post board status=%d body=%s", pRec.Code, pRec.Body.String())
	}

	// 4. GET /api/ripples/{id}/posts?member=auditor -> 200
	lpRec := doJSON(http.MethodGet, "/api/ripples/"+created.ID+"/posts?member=auditor", "")
	if lpRec.Code != http.StatusOK {
		t.Fatalf("list posts status=%d body=%s", lpRec.Code, lpRec.Body.String())
	}
	var postsDoc struct {
		Posts []state.RipplePost `json:"posts"`
	}
	if err := json.Unmarshal(lpRec.Body.Bytes(), &postsDoc); err != nil || len(postsDoc.Posts) < 2 {
		t.Fatalf("expected >=2 posts mentioning/from auditor, got %+v err=%v", postsDoc.Posts, err)
	}

	// 5. GET /api/bots/ops/ripples -> 200
	listRec := doJSON(http.MethodGet, "/api/bots/ops/ripples", "")
	if listRec.Code != http.StatusOK {
		t.Fatalf("list bot ripples status=%d", listRec.Code)
	}

	// 6. PATCH /api/ripples/{id} close -> 200
	closeRec := doJSON(http.MethodPatch, "/api/ripples/"+created.ID, `{"status":"completed","summary":"Audit complete"}`)
	if closeRec.Code != http.StatusOK {
		t.Fatalf("close ripple status=%d body=%s", closeRec.Code, closeRec.Body.String())
	}
	var closed state.Ripple
	_ = json.Unmarshal(closeRec.Body.Bytes(), &closed)
	if closed.Status != state.RippleStatusCompleted {
		t.Fatalf("expected completed ripple, got %s", closed.Status)
	}
}
