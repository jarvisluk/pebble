package pebbleapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestScopedTokenPolicyAndNoMasterFallback(t *testing.T) {
	t.Parallel()

	// Scoped token with empty SelfBotID must fail closed on task approval.
	p := Policy{ScopedToken: true, SelfBotID: "", CoordinatorCanApprove: false}
	if p.CanApproveTasks() {
		t.Fatal("expected ScopedToken policy without CoordinatorCanApprove to forbid task approval")
	}

	// Client with scoped token must NOT fall back to config master token on HTTP 401.
	cfgPath := filepath.Join(t.TempDir(), "bots.json")
	if err := os.WriteFile(cfgPath, []byte(`{"http":{"apiToken":"master-secret"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var attempts atomic.Int32
	var sawMaster atomic.Bool
	var sawFromTaskID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/bots/target/message" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			sawFromTaskID, _ = body["fromTaskId"].(string)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		attempts.Add(1)
		if r.Header.Get("Authorization") == "Bearer master-secret" {
			sawMaster.Store(true)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
	}))
	defer srv.Close()

	cli := NewClient(Options{
		HubURL:     srv.URL,
		BotID:      "alpha",
		TaskID:     "task-42",
		Token:      ScopedTokenPrefix + "revoked",
		ConfigPath: cfgPath,
	})
	if !cli.Policy().ScopedToken {
		t.Fatal("expected Client Policy.ScopedToken to be true")
	}
	if _, err := cli.DoJSON(context.Background(), http.MethodGet, "/api/settings", nil); err == nil {
		t.Fatal("expected 401 error for revoked scoped token")
	}
	if attempts.Load() != 1 || sawMaster.Load() {
		t.Fatalf("scoped token client retried or fell back to master token: attempts=%d sawMaster=%v", attempts.Load(), sawMaster.Load())
	}

	// MessageBot must propagate TaskID as fromTaskId for server-side hop tracking.
	if _, err := cli.MessageBot(context.Background(), BotMessageRequest{BotID: "target", Message: "hi"}); err != nil {
		t.Fatalf("MessageBot failed: %v", err)
	}
	if sawFromTaskID != "task-42" {
		t.Fatalf("fromTaskId = %q, want task-42", sawFromTaskID)
	}
}
