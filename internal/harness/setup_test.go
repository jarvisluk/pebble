package harness

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestInstallWhitelistValidation(t *testing.T) {
	t.Parallel()
	if _, err := StartInstall("unknown-agent"); err == nil {
		t.Fatal("expected error for unsupported install target")
	}
	if _, err := StartLogin("opencode"); err == nil {
		t.Fatal("expected error for login on opencode")
	}
}

func TestStartLoginExtractsURLAndVerifiesAuth(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("OPENAI_API_KEY", "")

	origLookPath := lookPathFunc
	origOpen := openBrowserFunc
	origAuthCheck := runAuthCheckFunc
	t.Cleanup(func() {
		key := taskKey("codex", "login")
		setupMu.Lock()
		ent := setupTasks[key]
		var (
			cancel context.CancelFunc
			done   <-chan struct{}
		)
		if ent != nil {
			cancel = ent.cancel
			done = ent.done
		}
		setupMu.Unlock()
		if cancel != nil {
			cancel()
		}
		if done != nil {
			<-done
		}

		setupMu.Lock()
		delete(setupTasks, key)
		setupMu.Unlock()
		lookPathFunc = origLookPath
		openBrowserFunc = origOpen
		runAuthCheckFunc = origAuthCheck
	})

	binDir := filepath.Join(fakeHome, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mockCodex := filepath.Join(binDir, "codex")
	script := `#!/bin/sh
echo "Open https://auth.openai.com/device?code=XYZ to continue"
sleep 5
`
	if err := os.WriteFile(mockCodex, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	lookPathFunc = func(bin string) (string, error) {
		if bin == "codex" {
			return mockCodex, nil
		}
		return "", os.ErrNotExist
	}
	runAuthCheckFunc = func(context.Context, string, ...string) (int, string, error) {
		return 1, "not logged in", os.ErrNotExist
	}

	openedCh := make(chan string, 1)
	openBrowserFunc = func(u string) error {
		select {
		case openedCh <- u:
		default:
		}
		return nil
	}

	task, err := StartLogin("codex")
	if err != nil {
		t.Fatalf("StartLogin error: %v", err)
	}
	if task.State != "running" {
		t.Fatalf("initial state = %q, want running", task.State)
	}

	// Wait deterministically for URL extraction and browser-open callback.
	var openedURL string
	select {
	case openedURL = <-openedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for openBrowserFunc")
	}

	st := GetLoginStatus(context.Background(), "codex")
	if st.LoginURL != "https://auth.openai.com/device?code=XYZ" {
		t.Fatalf("LoginURL = %q", st.LoginURL)
	}
	if openedURL != st.LoginURL {
		t.Fatalf("openedURL = %q, want %q", openedURL, st.LoginURL)
	}

	// Simulate auth completion by writing ~/.codex/auth.json.
	codexDir := filepath.Join(fakeHome, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(`{"token":"ok"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	st = GetLoginStatus(context.Background(), "codex")
	if st.State != "done" || st.AuthStatus != "ready" {
		t.Fatalf("expected done+ready after auth.json, got %+v", st)
	}
}
