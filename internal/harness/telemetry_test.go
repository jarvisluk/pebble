package harness

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"bot-hub/internal/config"
)

func TestUsageTotalInputTokens(t *testing.T) {
	uExclusive := Usage{
		InputTokens:      1200,
		CacheReadTokens:  18000,
		CacheWriteTokens: 4000,
	}
	if got := uExclusive.TotalInputTokens(); got != 23200 {
		t.Fatalf("exclusive TotalInputTokens = %d, want 23200", got)
	}

	uInclusive := Usage{
		InputTokens:        20000,
		CacheReadTokens:    16000,
		InputIncludesCache: true,
	}
	if got := uInclusive.TotalInputTokens(); got != 20000 {
		t.Fatalf("inclusive TotalInputTokens = %d, want 20000", got)
	}

	uInclusiveClamp := Usage{
		InputTokens:        500,
		CacheReadTokens:    800,
		InputIncludesCache: true,
	}
	if got := uInclusiveClamp.TotalInputTokens(); got != 800 {
		t.Fatalf("inclusive clamped TotalInputTokens = %d, want 800", got)
	}
}

func TestClassifyToolKindSearchHistory(t *testing.T) {
	if got := ClassifyToolKind("search_history"); got != "read" {
		t.Fatalf("ClassifyToolKind(search_history) = %q, want read", got)
	}
}

func TestClaudeTelemetryProviderAndNoPoolTwoTurnProbe(t *testing.T) {
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	argsLog := filepath.Join(tmp, "args.log")
	fakeClaude := filepath.Join(tmp, "claude")
	script := `#!/bin/sh
echo "ARGS:$*" >> "` + argsLog + `"
while IFS= read -r line; do
  case "$line" in
    *'"type":"user"'*)
      printf '{"type":"system","subtype":"init","session_id":"cl-probe-1","model":"claude-sonnet-4-5-20250929"}\n'
      printf '{"type":"assistant","session_id":"cl-probe-1","message":{"model":"claude-sonnet-4-5-20250929","content":[{"type":"text","text":"OK"}]}}\n'
      printf '{"type":"result","session_id":"cl-probe-1","is_error":false,"result":"OK","total_cost_usd":0.02,"usage":{"input_tokens":400,"output_tokens":10,"cache_read_input_tokens":3800,"cache_creation_input_tokens":600}}\n'
      ;;
  esac
done
`
	if err := os.WriteFile(fakeClaude, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	h := &ClaudeHarness{binary: fakeClaude, cmdCache: make(map[string][]SlashCommand)}
	defer h.Close()

	// Turn 1: NoPool warm turn with custom proxy ANTHROPIC_BASE_URL.
	res1, err := h.RunTurn(context.Background(), RunOptions{
		Bot: config.BotConfig{
			ID:        "probe-claude",
			Workspace: ws,
			Model:     "sonnet",
			Env:       map[string]string{"ANTHROPIC_BASE_URL": "https://relay.example.com:8443/v1"},
		},
		Prompt: "warm",
		NoPool: true,
	})
	if err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	if res1.Provider != "relay.example.com:8443" {
		t.Fatalf("Provider = %q, want relay.example.com:8443", res1.Provider)
	}
	if res1.Model != "claude-sonnet-4-5-20250929" {
		t.Fatalf("Model = %q, want claude-sonnet-4-5-20250929", res1.Model)
	}
	if res1.Usage.CacheReadTokens != 3800 || res1.Usage.CacheWriteTokens != 600 || res1.Usage.InputIncludesCache {
		t.Fatalf("unexpected usage: %+v", res1.Usage)
	}
	if res1.Usage.TotalInputTokens() != 4800 {
		t.Fatalf("TotalInputTokens = %d, want 4800", res1.Usage.TotalInputTokens())
	}

	// Turn 2: NoPool follow-up resumes res1.SessionID without polluting h.pool.
	res2, err := h.RunTurn(context.Background(), RunOptions{
		Bot: config.BotConfig{
			ID:        "probe-claude",
			Workspace: ws,
			Model:     "sonnet",
		},
		SessionID: res1.SessionID,
		Prompt:    "check",
		NoPool:    true,
	})
	if err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	if res2.Provider != "anthropic" {
		t.Fatalf("default Provider = %q, want anthropic", res2.Provider)
	}

	h.pool.mu.Lock()
	poolLen := len(h.pool.entries)
	h.pool.mu.Unlock()
	if poolLen != 0 {
		t.Fatalf("expected NoPool turns to leave pool empty, got %d entries", poolLen)
	}

	rawArgs, _ := os.ReadFile(argsLog)
	argsText := string(rawArgs)
	if strings.Contains(argsText, "--no-session-persistence") {
		t.Fatalf("NoPool probe must not disable session persistence:\n%s", argsText)
	}
	if !strings.Contains(argsText, "--resume cl-probe-1") {
		t.Fatalf("expected turn 2 to pass --resume cl-probe-1:\n%s", argsText)
	}
}

func TestPiMultiProviderTelemetryAndNoPool(t *testing.T) {
	dir := t.TempDir()
	argsLog := filepath.Join(dir, "args.log")
	script := filepath.Join(dir, "fake-pi.sh")
	sh := `#!/bin/sh
echo "ARGS:$*" >> "` + argsLog + `"
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
  case "$line" in
    *'"type":"get_commands"'*)
      printf '{"type":"response","id":"%s","command":"get_commands","success":true,"data":{"commands":[]}}\n' "$id"
      ;;
    *'"type":"prompt"'*)
      printf '{"type":"response","id":"%s","command":"prompt","success":true}\n' "$id"
      if printf '%s' "$line" | grep -q "via_openrouter"; then
        printf '{"type":"message_end","message":{"role":"assistant","provider":"openrouter","model":"anthropic/claude-sonnet-4-5","content":[{"type":"text","text":"OK"}],"usage":{"input":200,"output":8,"cacheRead":4100,"cacheWrite":300,"cost":{"total":0.005}}}}\n'
      else
        printf '{"type":"message_end","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":[{"type":"text","text":"OK"}],"usage":{"input":150,"output":6,"cacheRead":0,"cacheWrite":4300,"cost":{"total":0.012}}}}\n'
      fi
      printf '{"type":"agent_settled"}\n'
      ;;
  esac
done
`
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}

	h := &PiHarness{binary: script, commands: make(map[string][]SlashCommand)}
	defer h.Close()

	res1, err := h.RunTurn(context.Background(), RunOptions{
		Bot:    config.BotConfig{ID: "pi-probe", Workspace: dir, Model: "openrouter/anthropic/claude-sonnet-4-5"},
		Prompt: "via_openrouter",
		NoPool: true,
	})
	if err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	if res1.Provider != "openrouter" || res1.Model != "anthropic/claude-sonnet-4-5" {
		t.Fatalf("unexpected provider/model: %q / %q", res1.Provider, res1.Model)
	}
	if res1.Usage.CacheReadTokens != 4100 || res1.Usage.CacheWriteTokens != 300 || res1.Usage.TotalInputTokens() != 4600 {
		t.Fatalf("unexpected usage: %+v", res1.Usage)
	}
	if res1.SessionID == "" {
		t.Fatalf("expected non-empty SessionID for NoPool turn")
	}

	res2, err := h.RunTurn(context.Background(), RunOptions{
		Bot:       config.BotConfig{ID: "pi-probe", Workspace: dir, Model: "anthropic/claude-sonnet-4-5"},
		SessionID: res1.SessionID,
		Prompt:    "via_anthropic",
		NoPool:    true,
	})
	if err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	if res2.Provider != "anthropic" || res2.Model != "claude-sonnet-4-5" || res2.Usage.CacheWriteTokens != 4300 {
		t.Fatalf("unexpected turn 2 result: %+v", res2)
	}

	h.pool.mu.Lock()
	poolLen := len(h.pool.entries)
	h.pool.mu.Unlock()
	if poolLen != 0 {
		t.Fatalf("expected empty pi pool after NoPool turns, got %d", poolLen)
	}

	rawArgs, _ := os.ReadFile(argsLog)
	if strings.Contains(string(rawArgs), "--no-session") || !strings.Contains(string(rawArgs), "--session-id "+res1.SessionID) {
		t.Fatalf("unexpected pi NoPool args:\n%s", rawArgs)
	}
}

func TestOpenCodeCacheWriteProviderAndCleanupSession(t *testing.T) {
	evCh := make(chan string, 16)
	var (
		mu      sync.Mutex
		deleted []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/info":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/event":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = fmt.Fprintf(w, "data: {\"type\":\"server.connected\",\"data\":{}}\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			for {
				select {
				case <-r.Context().Done():
					return
				case msg := <-evCh:
					_, _ = fmt.Fprintf(w, "data: %s\n\n", msg)
					if flusher != nil {
						flusher.Flush()
					}
				}
			}
		case r.Method == http.MethodPost && r.URL.Path == "/api/session":
			_, _ = w.Write([]byte(`{"data":{"id":"ses_probe_1"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_probe_1/prompt":
			_, _ = w.Write([]byte(`{}`))
			evCh <- `{"type":"session.step.ended","data":{"sessionID":"ses_probe_1","providerID":"openrouter","modelID":"anthropic/claude-sonnet-4-5","cost":0.01,"tokens":{"input":300,"output":15,"cache":{"read":3200,"write":900}}}}`
			evCh <- `{"type":"session.text.ended","data":{"sessionID":"ses_probe_1","text":"OK"}}`
			evCh <- `{"type":"session.execution.succeeded","data":{"sessionID":"ses_probe_1"}}`
		case r.Method == http.MethodDelete && r.URL.Path == "/api/session/ses_probe_1":
			mu.Lock()
			deleted = append(deleted, r.URL.Path)
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	h := NewOpenCodeHarness(srv.URL)
	defer h.Close()

	res, err := h.RunTurn(context.Background(), RunOptions{
		Bot:    config.BotConfig{ID: "oc-1", Workspace: t.TempDir(), Model: "anthropic/claude-sonnet-4-5"},
		Prompt: "ping",
		NoPool: true,
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res.Provider != "openrouter" || res.Model != "anthropic/claude-sonnet-4-5" {
		t.Fatalf("unexpected provider/model: %q / %q", res.Provider, res.Model)
	}
	if res.Usage.CacheReadTokens != 3200 || res.Usage.CacheWriteTokens != 900 || res.Usage.TotalInputTokens() != 4400 {
		t.Fatalf("unexpected usage: %+v", res.Usage)
	}

	if err := h.CleanupSession(context.Background(), res.SessionID); err != nil {
		t.Fatalf("CleanupSession failed: %v", err)
	}
	mu.Lock()
	delCount := len(deleted)
	mu.Unlock()
	if delCount != 1 {
		t.Fatalf("expected 1 DELETE call, got %d", delCount)
	}
}

func TestCodexInputIncludesCacheAndProvider(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "mock-codex")
	body := `#!/bin/sh
cat >/dev/null
echo '{"type":"thread.started","thread_id":"th-cache-1","model":"gpt-5.4"}'
echo '{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"OK"}}'
echo '{"type":"turn.completed","usage":{"input_tokens":5000,"output_tokens":12,"cached_input_tokens":4200}}'
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	h := &CodexHarness{binary: script}
	res, err := h.RunTurn(context.Background(), RunOptions{
		Bot: config.BotConfig{
			ID:        "cx-1",
			Workspace: dir,
			Model:     "gpt-5.4",
		},
		Prompt: "ping",
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if !res.Usage.InputIncludesCache {
		t.Fatalf("expected Codex InputIncludesCache == true")
	}
	if res.Usage.TotalInputTokens() != 5000 {
		t.Fatalf("TotalInputTokens = %d, want 5000", res.Usage.TotalInputTokens())
	}
	if res.Provider != "openai" || res.Model != "gpt-5.4" {
		t.Fatalf("unexpected provider/model: %q / %q", res.Provider, res.Model)
	}
}

func TestAgyAndDshTelemetryAndCleanup(t *testing.T) {
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}

	fakeAgy := filepath.Join(tmp, "agy")
	agyScript := `#!/bin/sh
while IFS= read -r line; do
  echo '{"event":"result","result":{"conversation_id":"conv-1","status":"SUCCESS","model":"gemini-4-neon-high","response":"OK","usage":{"input_tokens":300,"output_tokens":10,"cache_read_tokens":2000,"cache_write_tokens":500}}}'
done
`
	if err := os.WriteFile(fakeAgy, []byte(agyScript), 0o755); err != nil {
		t.Fatal(err)
	}
	ah := &AgyHarness{binary: fakeAgy, acpSupported: map[string]bool{fakeAgy: false}}
	defer ah.Close()

	ares, err := ah.RunTurn(context.Background(), RunOptions{
		Bot:    config.BotConfig{ID: "agy-p", Workspace: ws, Model: "gemini-4-neon-high"},
		Prompt: "hi",
		NoPool: true,
	})
	if err != nil {
		t.Fatalf("Agy RunTurn failed: %v", err)
	}
	if ares.Provider != "google" || ares.Model != "gemini-4-neon-high" || ares.Usage.InputIncludesCache ||
		ares.Usage.CacheReadTokens != 2000 || ares.Usage.CacheWriteTokens != 500 || ares.Usage.TotalInputTokens() != 2800 {
		t.Fatalf("unexpected agy result: %+v", ares)
	}

	// Verify multi-provider model inference on agy (e.g. claude-* -> anthropic).
	fakeAgyClaude := filepath.Join(tmp, "agy-claude")
	agyClaudeScript := `#!/bin/sh
while IFS= read -r line; do
  echo '{"event":"result","result":{"conversation_id":"conv-2","status":"SUCCESS","model":"claude-opus-4-6","response":"OK","usage":{"input_tokens":200,"output_tokens":10,"cache_read_tokens":1500,"cache_write_tokens":300}}}'
done
`
	if err := os.WriteFile(fakeAgyClaude, []byte(agyClaudeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	ahClaude := &AgyHarness{binary: fakeAgyClaude, acpSupported: map[string]bool{fakeAgyClaude: false}}
	defer ahClaude.Close()
	acRes, err := ahClaude.RunTurn(context.Background(), RunOptions{
		Bot:    config.BotConfig{ID: "agy-c", Workspace: ws, Model: "claude-opus-4-6"},
		Prompt: "hi",
		NoPool: true,
	})
	if err != nil {
		t.Fatalf("Agy claude RunTurn failed: %v", err)
	}
	if acRes.Provider != "anthropic" || acRes.Model != "claude-opus-4-6" {
		t.Fatalf("expected agy claude provider=anthropic model=claude-opus-4-6, got %q / %q", acRes.Provider, acRes.Model)
	}
	for model, wantProv := range map[string]string{
		"claude-sonnet-4-5": "anthropic",
		"gpt-5.4":           "openai",
		"o3-mini":           "openai",
		"deepseek-v3":       "deepseek",
		"grok-4":            "xai",
		"gemini-2.5-pro":    "google",
		"":                  "google",
	} {
		if got := inferAgyProvider(model); got != wantProv {
			t.Fatalf("inferAgyProvider(%q) = %q, want %q", model, got, wantProv)
		}
	}

	fakeDsh := filepath.Join(tmp, "dsh")
	dshScript := `#!/bin/sh
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"ses-dsh-probe"}}\n' "$id"
      ;;
    *'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"ses-dsh-probe","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"OK"}}}}\n'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":200,"outputTokens":5,"cachedReadTokens":1800,"cachedWriteTokens":400}}}\n' "$id"
      ;;
  esac
done
`
	if err := os.WriteFile(fakeDsh, []byte(dshScript), 0o755); err != nil {
		t.Fatal(err)
	}
	dh := &DshHarness{binary: fakeDsh}
	defer dh.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dres, err := dh.RunTurn(ctx, RunOptions{
		Bot:    config.BotConfig{ID: "dsh-p", Workspace: ws, Model: "deepseek-official/deepseek-v4-flash"},
		Prompt: "hi",
	})
	if err != nil {
		t.Fatalf("Dsh RunTurn failed: %v", err)
	}
	if dres.Provider != "deepseek-official" || dres.Model != "deepseek-v4-flash" ||
		dres.Usage.CacheReadTokens != 1800 || dres.Usage.CacheWriteTokens != 400 {
		t.Fatalf("unexpected dsh result: %+v", dres)
	}
	if err := dh.CleanupSession(ctx, dres.SessionID); err != nil {
		t.Fatalf("Dsh CleanupSession failed: %v", err)
	}
	dh.mu.Lock()
	_, stillOpen := dh.open[dres.SessionID]
	dh.mu.Unlock()
	if stillOpen {
		t.Fatalf("expected CleanupSession to remove dsh open session entry")
	}
}
