package channel

import (
	"bot-hub/internal/cluster"
	"bot-hub/internal/config"
	"bot-hub/internal/hub"
	"bot-hub/internal/node"
	"bot-hub/internal/state"
	"bot-hub/internal/syncer"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestScopedBotDetailPrivacyAndTaskOwnership(t *testing.T) {
	t.Parallel()
	srv, h := newTestServer(t, `{
		"http":{"apiToken":"master-tok"},
		"bots":[
			{"id":"alpha","name":"Alpha"},
			{"id":"beta","name":"Beta"},
			{"id":"secret","name":"Secret","privateSessions":true}
		]
	}`)
	mux := srv.srv.Handler

	// Write distinct AGENTS.md & latest stage for secret bot.
	if bot, ok := h.GetBot("secret"); ok {
		_ = os.MkdirAll(bot.Workspace, 0o755)
		_ = os.WriteFile(filepath.Join(bot.Workspace, "AGENTS.md"), []byte("TOP SECRET PROMPT"), 0o644)
	}
	_ = h.Store().UpsertBotLatestStage("secret", state.StageRef{Kind: "file", Path: "secret.txt"})

	alphaTok := h.IssueScopedToken(hub.ScopedTokenClaims{BotID: "alpha"})
	defer h.RevokeScopedToken(alphaTok)

	doReq := func(method, path, token, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		r.Host = "127.0.0.1:3789"
		r.Header.Set("Origin", "http://127.0.0.1:3789")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, r)
		return rr
	}

	// 1. handleBotDetail MUST enforce IsPrivateFor for principalScoped.
	if rec := doReq(http.MethodGet, "/api/bots/secret", alphaTok, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("scoped GET /api/bots/secret = %d (%s), want 403", rec.Code, rec.Body.String())
	}
	if rec := doReq(http.MethodGet, "/api/bots/alpha", alphaTok, ""); rec.Code != http.StatusOK {
		t.Fatalf("scoped GET /api/bots/alpha = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if rec := doReq(http.MethodGet, "/api/bots/secret", "master-tok", ""); rec.Code != http.StatusOK {
		t.Fatalf("admin GET /api/bots/secret = %d (%s), want 200", rec.Code, rec.Body.String())
	}

	// handleStatus must redact LatestStage for private bots when queried by another scoped bot.
	stRec := doReq(http.MethodGet, "/api/status", alphaTok, "")
	if stRec.Code != http.StatusOK {
		t.Fatalf("scoped GET /api/status = %d", stRec.Code)
	}
	if strings.Contains(stRec.Body.String(), "secret.txt") {
		t.Fatalf("scoped GET /api/status leaked private bot LatestStage: %s", stRec.Body.String())
	}

	// 2. Scoped Bot A MUST NOT spawn or control tasks on non-private Bot B.
	if rec := doReq(http.MethodPost, "/api/bots/beta/tasks", alphaTok, `{"prompt":"hijack"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("scoped POST /api/bots/beta/tasks = %d (%s), want 403", rec.Code, rec.Body.String())
	}
	betaTask, err := h.Store().CreateBotTask(state.BotTask{
		BotID:    "beta",
		Kind:     state.TaskKindWorker,
		Prompt:   "beta job",
		Status:   state.TaskStatusCompleted,
		DeviceID: "local",
		Delivery: state.TaskDeliverySilent,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/api/tasks/" + betaTask.ID + "/send", `{"message":"pwn"}`},
		{"/api/tasks/" + betaTask.ID + "/cancel", `{}`},
		{"/api/tasks/" + betaTask.ID + "/rollback", `{}`},
	} {
		if rec := doReq(http.MethodPost, tc.path, alphaTok, tc.body); rec.Code != http.StatusForbidden {
			t.Fatalf("scoped POST %s = %d (%s), want 403", tc.path, rec.Code, rec.Body.String())
		}
	}
}

func TestNotifyTokenChangedClosesActiveWebSockets(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServer(t, `{
		"http":{
			"apiToken":"tok-old",
			"deviceTokens":[{"id":"dev-node","token":"dev-secret","nodeId":"dev-node","scopes":["node"]}]
		},
		"bots":[{"id":"ops","name":"Ops"}]
	}`)
	ts := httptest.NewServer(srv.srv.Handler)
	defer ts.Close()
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Grid WS authenticated with APIToken.
	gridConn, _, err := websocket.Dial(ctx, wsBase+"/api/desktop/grid/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer tok-old"}},
	})
	if err != nil {
		t.Fatalf("dial grid ws: %v", err)
	}
	defer gridConn.CloseNow()

	// 2. Desktop WS authenticated with APIToken (use remote target so it doesn't depend on macOS Screen Recording).
	deskConn, _, err := websocket.Dial(ctx, wsBase+"/api/desktop/stream/ws?target=node:offline-box", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer tok-old"}},
	})
	if err != nil {
		t.Fatalf("dial desktop ws: %v", err)
	}
	defer deskConn.CloseNow()

	// 3. Node WS authenticated with APIToken (admin).
	adminNodeConn, _, err := websocket.Dial(ctx, wsBase+"/api/nodes/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer tok-old"}},
	})
	if err != nil {
		t.Fatalf("dial admin node ws: %v", err)
	}
	defer adminNodeConn.CloseNow()
	helloAdmin, _ := json.Marshal(node.WSFrame{
		Type:    node.FrameHello,
		Payload: mustMarshalJSON(t, node.WSHelloPayload{ID: "admin-node", Name: "Admin Node", Permissions: []string{node.PermFiles}}),
	})
	if err := adminNodeConn.Write(ctx, websocket.MessageText, helloAdmin); err != nil {
		t.Fatalf("write admin hello: %v", err)
	}
	if _, _, err := adminNodeConn.Read(ctx); err != nil {
		t.Fatalf("read admin hello_ack: %v", err)
	}

	// 4. Node WS authenticated with separate DeviceToken MUST remain open on APIToken rotation.
	devNodeConn, _, err := websocket.Dial(ctx, wsBase+"/api/nodes/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer dev-secret"}},
	})
	if err != nil {
		t.Fatalf("dial device node ws: %v", err)
	}
	defer devNodeConn.CloseNow()
	helloDev, _ := json.Marshal(node.WSFrame{
		Type:    node.FrameHello,
		Payload: mustMarshalJSON(t, node.WSHelloPayload{ID: "dev-node", Name: "Dev Node", Permissions: []string{node.PermFiles}}),
	})
	if err := devNodeConn.Write(ctx, websocket.MessageText, helloDev); err != nil {
		t.Fatalf("write dev hello: %v", err)
	}
	if _, _, err := devNodeConn.Read(ctx); err != nil {
		t.Fatalf("read dev hello_ack: %v", err)
	}

	// Trigger API token rotation.
	srv.notifyTokenChanged("tok-new")

	expectClosed := func(name string, c *websocket.Conn) {
		t.Helper()
		rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer rcancel()
		for {
			_, _, rerr := c.Read(rctx)
			if rerr != nil {
				if rctx.Err() != nil {
					t.Fatalf("%s did not close after notifyTokenChanged", name)
				}
				return
			}
		}
	}
	expectClosed("grid ws", gridConn)
	expectClosed("desktop ws", deskConn)
	expectClosed("admin node ws", adminNodeConn)

	// Device-token node WS should still respond to ping!
	pingFrame, _ := json.Marshal(node.WSFrame{
		Type:    node.FramePing,
		Payload: mustMarshalJSON(t, node.WSPingPayload{Timestamp: 123}),
	})
	pctx, pcancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer pcancel()
	if err := devNodeConn.Write(pctx, websocket.MessageText, pingFrame); err != nil {
		t.Fatalf("device node ws unexpectedly closed on APIToken rotation: %v", err)
	}
	if _, data, err := devNodeConn.Read(pctx); err != nil || !strings.Contains(string(data), node.FramePong) {
		t.Fatalf("expected pong on device node ws after APIToken rotation, got %q err=%v", string(data), err)
	}
}

func mustMarshalJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDesktopHandlersCanonicalLocalHostAndPeerRejection(t *testing.T) {
	t.Parallel()
	srv, h := newTestServer(t, `{
		"http":{"apiToken":"tok"},
		"sync":{"priority":10,"peers":[{"id":"other-mac","label":"Other Mac","url":"http://127.0.0.1:19998","priority":20}]},
		"bots":[{"id":"ops","name":"Ops"}]
	}`)
	mux := srv.srv.Handler
	selfHostID := h.HostID()

	// Register a connected remote execution node; if host:<selfHostID> or host:other-mac
	// accidentally fell through with empty NodeID, it would misroute to this remote node!
	pollCtx, pollCancel := context.WithCancel(context.Background())
	defer pollCancel()
	remoteDispatched := make(chan string, 4)
	go func() {
		for pollCtx.Err() == nil {
			cmd, err := h.Nodes().Poll(pollCtx, node.PollRequest{
				ID:          "remote-exec-1",
				Name:        "Remote Exec",
				OS:          "linux",
				Permissions: []string{node.PermDesktop},
			}, 500*time.Millisecond)
			if err != nil || cmd == nil {
				continue
			}
			remoteDispatched <- cmd.Action
			h.Nodes().Deliver(node.Result{CallID: cmd.CallID, NodeID: "remote-exec-1", OK: false, Error: "should not be called"})
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if n, ok := h.Nodes().Get("remote-exec-1"); ok && n.Connected {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	doReq := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		r.Host = "127.0.0.1:3789"
		r.Header.Set("Origin", "http://127.0.0.1:3789")
		r.Header.Set("Authorization", "Bearer tok")
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, r)
		return rr
	}

	// Canonical local target host:<selfHostID> must route locally (never to remote-exec-1).
	_ = doReq(http.MethodPost, "/api/desktop/stream/close", `{"target":"host:`+selfHostID+`","session":"none"}`)
	_ = doReq(http.MethodGet, "/api/desktop/permissions?target=host:"+selfHostID, "")

	// Remote peer host target host:other-mac must be rejected cleanly with 400 (never misrouted to remote-exec-1).
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/desktop/permissions?target=host:other-mac", ""},
		{http.MethodPost, "/api/desktop/permissions/request", `{"target":"host:other-mac","permission":"screen_recording"}`},
		{http.MethodPost, "/api/desktop/stream/offer", `{"target":"host:other-mac","sdp":"v=0"}`},
		{http.MethodPost, "/api/desktop/stream/close", `{"target":"host:other-mac","session":"s1"}`},
		{http.MethodPost, "/api/desktop/setup", `{"target":"host:other-mac"}`},
		{http.MethodPost, "/api/desktop/power", `{"target":"host:other-mac","action":"wake"}`},
	} {
		rec := doReq(tc.method, tc.path, tc.body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "peer host") {
			t.Fatalf("%s %s = %d (%s), want 400 peer host rejection", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	select {
	case act := <-remoteDispatched:
		t.Fatalf("target misrouted to remote execution node with action %q", act)
	default:
	}
}

func TestSyncFileSizeAndSHA256Enforcement(t *testing.T) {
	t.Parallel()
	srv, h := newTestServer(t, `{
		"http":{"apiToken":"tok"},
		"bots":[{"id":"ops","name":"Ops"}]
	}`)
	mux := srv.srv.Handler

	// 1. PUT /api/sync/file rejects sha256 mismatch with 400.
	payload := []byte("hello sync world")
	reqBadSHA := httptest.NewRequest(http.MethodPut, "/api/sync/file?path=workspaces/ops/note.md&host=peer-1&sha256=deadbeef", bytes.NewReader(payload))
	reqBadSHA.Host = "127.0.0.1:3789"
	reqBadSHA.Header.Set("Origin", "http://127.0.0.1:3789")
	reqBadSHA.Header.Set("Authorization", "Bearer tok")
	recBadSHA := httptest.NewRecorder()
	mux.ServeHTTP(recBadSHA, reqBadSHA)
	if recBadSHA.Code != http.StatusBadRequest || !strings.Contains(recBadSHA.Body.String(), "sha256 mismatch") {
		t.Fatalf("PUT with bad sha256 = %d (%s), want 400 sha256 mismatch", recBadSHA.Code, recBadSHA.Body.String())
	}

	// 2. PUT /api/sync/file accepts valid sha256.
	sum := sha256.Sum256(payload)
	goodSHA := hex.EncodeToString(sum[:])
	reqOK := httptest.NewRequest(http.MethodPut, "/api/sync/file?path=workspaces/ops/note.md&host=peer-1&sha256="+goodSHA, bytes.NewReader(payload))
	reqOK.Host = "127.0.0.1:3789"
	reqOK.Header.Set("Origin", "http://127.0.0.1:3789")
	reqOK.Header.Set("Authorization", "Bearer tok")
	recOK := httptest.NewRecorder()
	mux.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("PUT with valid sha256 = %d (%s), want 200", recOK.Code, recOK.Body.String())
	}

	// 3. GET /api/sync/file returns 413 for files exceeding syncer.MaxSyncFileSize (sparse file).
	bigPath := filepath.Join(h.Config().ProjectRoot, "workspaces", "ops", "huge.bin")
	f, err := os.Create(bigPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(syncer.MaxSyncFileSize + 1024); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	reqBig := httptest.NewRequest(http.MethodGet, "/api/sync/file?path=workspaces/ops/huge.bin", nil)
	reqBig.Host = "127.0.0.1:3789"
	reqBig.Header.Set("Authorization", "Bearer tok")
	recBig := httptest.NewRecorder()
	mux.ServeHTTP(recBig, reqBig)
	if recBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("GET oversized sync file = %d (%s), want 413", recBig.Code, recBig.Body.String())
	}
}

func TestFleetOwnershipHeartbeatAndYieldRecovery(t *testing.T) {
	t.Parallel()
	// Stand up a mock higher-priority peer host returning activeHostId="primary-mac".
	peerOnline := true
	peerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !peerOnline {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"selfHostId":   "primary-mac",
			"activeHostId": "primary-mac",
			"roleState":    cluster.RoleActive,
		})
	}))
	defer peerSrv.Close()

	srv, _ := newTestServer(t, `{
		"http":{"apiToken":"tok"},
		"sync":{"priority":20,"peers":[{"id":"primary-mac","label":"Primary Mac","url":"`+peerSrv.URL+`","priority":10}]},
		"bots":[{"id":"ops","name":"Ops"}]
	}`)

	// 1. Online higher-priority peer -> self transitions to RoleStandby with ActiveHostID="primary-mac".
	srv.evaluateFleetOwnership(context.Background())
	role, active, _, _ := srv.fleetRuntime().Snapshot()
	if role != cluster.RoleStandby || active != "primary-mac" {
		t.Fatalf("with higher-priority online peer: role=%q active=%q, want standby/primary-mac", role, active)
	}

	// 2. Peer goes offline -> handleClusterStatus reports Online=false (not hardcoded true).
	peerOnline = false
	srv.evaluateFleetOwnership(context.Background())

	req := httptest.NewRequest(http.MethodGet, "/api/cluster/status", nil)
	req.Host = "127.0.0.1:3789"
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	srv.srv.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/cluster/status = %d", rec.Code)
	}
	var statusResp struct {
		Hosts []clusterHostView `json:"hosts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &statusResp); err != nil {
		t.Fatal(err)
	}
	for _, host := range statusResp.Hosts {
		if host.HostID == "primary-mac" && host.Online {
			t.Fatal("expected unreachable peer primary-mac to report Online=false")
		}
	}

	// 3. Yield sets RoleHandingBack temporarily, and once expired evaluateFleetOwnership recovers cleanly.
	yReq := httptest.NewRequest(http.MethodPost, "/api/cluster/yield", nil)
	yReq.Host = "127.0.0.1:3789"
	yReq.Header.Set("Origin", "http://127.0.0.1:3789")
	yReq.Header.Set("Authorization", "Bearer tok")
	yRec := httptest.NewRecorder()
	srv.srv.Handler.ServeHTTP(yRec, yReq)
	if yRec.Code != http.StatusOK {
		t.Fatalf("POST /api/cluster/yield = %d", yRec.Code)
	}
	roleY, _, _, _ := srv.fleetRuntime().Snapshot()
	if roleY != cluster.RoleHandingBack {
		t.Fatalf("expected RoleHandingBack after yield, got %q", roleY)
	}
	// Expire yield window and re-evaluate -> no longer stuck in RoleHandingBack.
	srv.fleetObsMu.Lock()
	srv.fleetYieldUntil = time.Now().Add(-time.Second)
	srv.fleetObsMu.Unlock()
	srv.evaluateFleetOwnership(context.Background())
	roleAfter, _, _, _ := srv.fleetRuntime().Snapshot()
	if roleAfter == cluster.RoleHandingBack {
		t.Fatalf("expected fleet state to recover from RoleHandingBack after yield expiry, still %q", roleAfter)
	}
	_ = config.SyncPeerConfig{}
}
