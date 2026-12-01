package channel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestDesktopStreamWSAuthAndUpgrade(t *testing.T) {
	// Prevent the desktop engine from discovering and spawning a real host
	// bot-host binary during unit tests.
	t.Setenv("BOT_HOST_BIN", "")
	t.Setenv("PATH", t.TempDir())
	t.Setenv("HOME", t.TempDir())

	srv, _ := newTestServer(t, `{"http":{"apiToken":"ws-secret"},"bots":[{"id":"a","name":"A"}]}`)
	ts := httptest.NewServer(srv.srv.Handler)
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/desktop/stream/ws?target=local&preset=auto"

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Unauthenticated upgrade must be rejected with 401.
	_, resp, err := websocket.Dial(ctx, wsURL, nil)
	if err == nil {
		t.Fatal("expected unauthenticated WS dial to fail")
	}
	if resp != nil && resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}

	// Authenticated upgrade with explicit preview preset must also succeed.
	previewURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/desktop/stream/ws?target=local&preset=preview"
	conn2, resp2, err := websocket.Dial(ctx, previewURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer ws-secret"}},
	})
	if err != nil {
		t.Fatalf("authenticated preview WS dial failed (resp=%v): %v", resp2, err)
	}
	_ = conn2.Close(websocket.StatusNormalClosure, "test done")

	// Authenticated upgrade must succeed.
	conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer ws-secret"}},
	})
	if err != nil {
		t.Fatalf("authenticated WS dial failed (resp=%v): %v", resp, err)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "test done")
}

func TestResolveWSProfileUpdate(t *testing.T) {
	t.Parallel()
	// Promoting a preview stream to auto should immediately step up to high and unlock ultra.
	cur, maxP, reconf := resolveWSProfileUpdate("preview", "preview", "auto")
	if cur != "high" || maxP != "ultra" || !reconf {
		t.Fatalf("preview->auto got (%q, %q, %v), want (high, ultra, true)", cur, maxP, reconf)
	}

	// Already on high -> auto only raises maxPreset without forcing an encoder restart.
	cur, maxP, reconf = resolveWSProfileUpdate("high", "high", "auto")
	if cur != "high" || maxP != "ultra" || reconf {
		t.Fatalf("high->auto got (%q, %q, %v), want (high, ultra, false)", cur, maxP, reconf)
	}

	// Demoting from high back to preview should reconfigure to preview.
	cur, maxP, reconf = resolveWSProfileUpdate("high", "ultra", "preview")
	if cur != "preview" || maxP != "preview" || !reconf {
		t.Fatalf("high->preview got (%q, %q, %v), want (preview, preview, true)", cur, maxP, reconf)
	}
}
