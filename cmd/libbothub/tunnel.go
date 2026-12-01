package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"time"

	"bot-hub/internal/tunnel"
)

type tunnelResp struct {
	URL   string `json:"url,omitempty"`
	Token string `json:"token,omitempty"`
	Error string `json:"error,omitempty"`
}

var (
	tunnelOpMu sync.Mutex
	tunnelMu   sync.Mutex
	active     *tunnelInstance
)

type tunnelInstance struct {
	cancel      context.CancelFunc
	done        chan struct{}
	url         string
	token       string
	isTailscale bool
}

func isLoopbackHost(rawHost string) bool {
	host := strings.TrimSpace(rawHost)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func isWorkspaceRawFilePath(p string) bool {
	if !strings.HasPrefix(p, "/api/bots/") || !strings.HasSuffix(p, "/files/raw") {
		return false
	}
	mid := strings.TrimPrefix(p, "/api/bots/")
	mid = strings.TrimSuffix(mid, "/files/raw")
	return mid != "" && !strings.Contains(mid, "/")
}

func hasCallerAuth(r *http.Request) bool {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(auth, "Bearer ") {
		if strings.TrimSpace(strings.TrimPrefix(auth, "Bearer ")) != "" {
			return true
		}
	}
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		isWorkspaceRawFilePath(r.URL.Path) &&
		strings.TrimSpace(r.URL.Query().Get("ticket")) != "" {
		return true
	}
	return false
}

func newTunnelProxyHandler(dial func(context.Context) (net.Conn, error)) (http.Handler, *http.Transport) {
	tr := &http.Transport{
		DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
			return dial(dctx)
		},
	}
	rp := &httputil.ReverseProxy{
		Transport:     tr,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = "127.0.0.1:3789"
			pr.Out.Host = "127.0.0.1:3789"
		},
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHost(r.Host) {
			http.Error(w, `{"error":"forbidden host"}`, http.StatusForbidden)
			return
		}
		if strings.TrimSpace(r.Header.Get("Origin")) != "" {
			http.Error(w, `{"error":"cross-origin request rejected"}`, http.StatusForbidden)
			return
		}
		if !hasCallerAuth(r) {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		rp.ServeHTTP(w, r)
	})
	return handler, tr
}

func startTunnelJSON(rawLink, explicitToken string) string {
	url, tok, err := startTunnelInternal(rawLink, explicitToken)
	if err != nil {
		b, _ := json.Marshal(tunnelResp{Error: err.Error()})
		return string(b)
	}
	b, _ := json.Marshal(tunnelResp{URL: url, Token: tok})
	return string(b)
}

func startTunnelInternal(rawLink, explicitToken string) (string, string, error) {
	cleanLink, fragTok := tunnel.ExtractTokenFromLink(rawLink)
	isTailscale := strings.HasPrefix(strings.ToLower(cleanLink), "tailscale://")
	var tsTarget string
	if isTailscale {
		var err error
		tsTarget, err = tunnel.ParseTailscaleLink(cleanLink)
		if err != nil {
			return "", "", err
		}
	} else if _, _, err := tunnel.ParseLink(cleanLink); err != nil {
		return "", "", err
	}
	tok := strings.TrimSpace(explicitToken)
	if tok == "" {
		tok = fragTok
	}

	tunnelOpMu.Lock()
	defer tunnelOpMu.Unlock()

	stopTunnelInternalLocked()

	ctx, cancel := context.WithCancel(context.Background())
	var (
		dial        func(context.Context) (net.Conn, error)
		closeClient func() error
	)
	if isTailscale {
		waitCtx, waitCancel := context.WithTimeout(ctx, 25*time.Second)
		_, err := dialTailscaleCheck(waitCtx)
		waitCancel()
		if err != nil {
			cancel()
			return "", "", err
		}
		dial = func(dctx context.Context) (net.Conn, error) {
			return dialTailscale(dctx, tsTarget)
		}
		closeClient = func() error { return nil }
	} else {
		var err error
		dial, closeClient, err = tunnel.Connect(ctx, cleanLink)
		if err != nil {
			cancel()
			return "", "", err
		}
	}

	return startTunnelServerLocked(ctx, cancel, dial, closeClient, tok, isTailscale)
}

func startTunnelServerLocked(
	ctx context.Context,
	cancel context.CancelFunc,
	dial func(context.Context) (net.Conn, error),
	closeClient func() error,
	tok string,
	isTailscale bool,
) (string, string, error) {
	if closeClient == nil {
		closeClient = func() error { return nil }
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		cancel()
		_ = closeClient()
		return "", "", err
	}

	localURL := "http://" + ln.Addr().String()
	handler, tr := newTunnelProxyHandler(dial)

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	done := make(chan struct{})
	inst := &tunnelInstance{
		cancel:      cancel,
		done:        done,
		url:         localURL,
		token:       tok,
		isTailscale: isTailscale,
	}

	tunnelMu.Lock()
	active = inst
	tunnelMu.Unlock()

	go func() {
		defer close(done)
		defer func() {
			tr.CloseIdleConnections()
			_ = closeClient()
		}()
		<-ctx.Done()
		sctx, scancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := srv.Shutdown(sctx)
		scancel()
		if err != nil {
			_ = srv.Close()
		}
	}()

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("[libbothub] proxy serve: %v", err)
		}
	}()

	return localURL, tok, nil
}

func stopTunnelInternal() {
	tunnelOpMu.Lock()
	defer tunnelOpMu.Unlock()
	stopTunnelInternalLocked()
}

func stopTunnelInternalLocked() {
	tunnelMu.Lock()
	inst := active
	active = nil
	tunnelMu.Unlock()
	if inst == nil {
		return
	}
	inst.cancel()
	select {
	case <-inst.done:
	case <-time.After(3 * time.Second):
	}
}

func stopTailscaleTunnelIfActive() {
	tunnelOpMu.Lock()
	defer tunnelOpMu.Unlock()
	tunnelMu.Lock()
	inst := active
	isTS := inst != nil && inst.isTailscale
	tunnelMu.Unlock()
	if isTS {
		stopTunnelInternalLocked()
	}
}

func dialTailscaleCheck(ctx context.Context) (*tunnel.TailscaleNode, error) {
	tsMu.Lock()
	node := tsNode
	tsMu.Unlock()
	if node == nil {
		return nil, errors.New("tailscale is not bound")
	}
	if err := node.WaitRunning(ctx); err != nil {
		return nil, err
	}
	return node, nil
}
