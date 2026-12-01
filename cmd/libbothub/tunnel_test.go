package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestTunnelProxyAuthHostAndOriginGuards(t *testing.T) {
	var (
		mu             sync.Mutex
		upstreamHits   int
		lastAuthHeader string
		lastPath       string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		upstreamHits++
		lastAuthHeader = r.Header.Get("Authorization")
		lastPath = r.URL.Path
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	dial := func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", upstream.Listener.Addr().String())
	}

	handler, tr := newTunnelProxyHandler(dial)
	defer tr.CloseIdleConnections()

	// 1. Unauthenticated request must be rejected with 401 and never reach upstream.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:41234/api/bots", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", rec.Code)
	}

	// 2. Non-loopback Host header (DNS rebinding) must be rejected with 403 even with Bearer.
	reqHost := httptest.NewRequest(http.MethodGet, "http://evil.example:41234/api/bots", nil)
	reqHost.Header.Set("Authorization", "Bearer caller-tok")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, reqHost)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-loopback host status = %d, want 403", rec.Code)
	}

	// 3. Any Origin header (cross-origin or null) must be rejected with 403 even with Bearer.
	for _, orig := range []string{"https://evil.example", "null", "http://127.0.0.1:41234"} {
		reqOrig := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:41234/api/bots/a/message", strings.NewReader(`{}`))
		reqOrig.Header.Set("Authorization", "Bearer caller-tok")
		reqOrig.Header.Set("Origin", orig)
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, reqOrig)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("Origin=%q status = %d, want 403", orig, rec.Code)
		}
	}

	// 4. Malformed Authorization header (empty Bearer or non-Bearer) must be rejected with 401.
	for _, hdr := range []string{"Bearer ", "Basic abc", "raw-token"} {
		reqBad := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:41234/api/bots", nil)
		reqBad.Header.Set("Authorization", hdr)
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, reqBad)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("Authorization=%q status = %d, want 401", hdr, rec.Code)
		}
	}

	// 5. Query ?ticket=... is NOT accepted on arbitrary endpoints or POST.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:41234/api/bots?ticket=tk1", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("non-raw ticket status = %d, want 401", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "http://127.0.0.1:41234/api/bots/b1/files/raw?ticket=tk1", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("POST raw ticket status = %d, want 401", rec.Code)
	}

	mu.Lock()
	if upstreamHits != 0 {
		t.Fatalf("expected 0 upstream hits for rejected requests, got %d", upstreamHits)
	}
	mu.Unlock()

	// 6. Valid Bearer token is forwarded verbatim without master-token substitution.
	reqOK := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:41234/api/bots", nil)
	reqOK.Header.Set("Authorization", "Bearer rotated-caller-token")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, reqOK)
	if rec.Code != http.StatusOK {
		t.Fatalf("Bearer request status = %d, want 200", rec.Code)
	}
	mu.Lock()
	if lastAuthHeader != "Bearer rotated-caller-token" || lastPath != "/api/bots" {
		t.Fatalf("upstream saw auth=%q path=%q", lastAuthHeader, lastPath)
	}
	mu.Unlock()

	// 7. GET /api/bots/{id}/files/raw with ticket query param is forwarded without injecting Authorization.
	reqRaw := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:41234/api/bots/b1/files/raw?path=a.txt&ticket=tk-123", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, reqRaw)
	if rec.Code != http.StatusOK {
		t.Fatalf("raw file ticket status = %d, want 200", rec.Code)
	}
	mu.Lock()
	if lastAuthHeader != "" || lastPath != "/api/bots/b1/files/raw" {
		t.Fatalf("raw file ticket saw auth=%q path=%q", lastAuthHeader, lastPath)
	}
	mu.Unlock()
}

func TestStopTunnelClosesActiveSSEAndSerializesStarts(t *testing.T) {
	sseStarted := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/events" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				_, _ = io.WriteString(w, ": ready\n\n")
				f.Flush()
			}
			select {
			case sseStarted <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	dial := func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", upstream.Listener.Addr().String())
	}

	var closeCount atomic.Int32
	startOne := func() string {
		tunnelOpMu.Lock()
		defer tunnelOpMu.Unlock()
		stopTunnelInternalLocked()
		ctx, cancel := context.WithCancel(context.Background())
		u, _, err := startTunnelServerLocked(ctx, cancel, dial, func() error {
			closeCount.Add(1)
			return nil
		}, "master-secret", false)
		if err != nil {
			t.Fatalf("startTunnelServerLocked: %v", err)
		}
		return u
	}

	localURL := startOne()
	defer stopTunnelInternal()

	// Open a streaming SSE request through the proxy.
	sseDone := make(chan error, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodGet, localURL+"/api/events", nil)
		req.Header.Set("Authorization", "Bearer master-secret")
		resp, err := (&http.Client{}).Do(req)
		if err != nil {
			sseDone <- err
			return
		}
		defer resp.Body.Close()
		_, err = io.Copy(io.Discard, resp.Body)
		sseDone <- err
	}()

	select {
	case <-sseStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SSE stream to establish")
	}

	// Stopping the tunnel must cleanly terminate the active SSE stream quickly.
	stopStart := time.Now()
	stopTunnelInternal()
	if elapsed := time.Since(stopStart); elapsed > 2500*time.Millisecond {
		t.Fatalf("stopTunnelInternal took %v with active SSE stream", elapsed)
	}
	select {
	case <-sseDone:
	case <-time.After(2 * time.Second):
		t.Fatal("SSE client did not unblock after stopTunnelInternal")
	}

	// Concurrent starts must serialize and close every displaced instance.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = startOne()
		}()
	}
	wg.Wait()
	stopTunnelInternal()
	if got := closeCount.Load(); got != 5 {
		t.Fatalf("expected all 5 started instances to close cleanly, got %d", got)
	}
}
