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

func TestUsageMultiStepContextAndFirstStepTelemetry(t *testing.T) {
	var u Usage
	// Step 1: cache MISS after idle (20,000 written, 0 read)
	u.RecordStep(500, 100, 0, 20000)
	// Step 2: tool loop HIT (20,600 read, 900 written)
	u.RecordStep(200, 120, 20600, 900)
	// Step 3: final answer HIT (21,700 read, 800 written)
	u.RecordStep(150, 200, 21700, 800)

	if u.Steps != 3 {
		t.Fatalf("Steps = %d, want 3", u.Steps)
	}
	if u.TotalInputTokens() != 64850 {
		t.Fatalf("cumulative TotalInputTokens = %d, want 64850", u.TotalInputTokens())
	}
	if u.ContextTokens() != 22650 {
		t.Fatalf("ContextTokens (Step 3) = %d, want 22650", u.ContextTokens())
	}
	firstTotal, firstRead, firstWrite, exact := u.FirstStepTelemetry()
	if !exact || firstTotal != 20500 || firstRead != 0 || firstWrite != 20000 {
		t.Fatalf("FirstStepTelemetry = (%d, %d, %d, %v), want (20500, 0, 20000, true)", firstTotal, firstRead, firstWrite, exact)
	}

	// AggregatedOnly without FirstStep must return exact=false.
	agg := Usage{
		InputTokens:     50000,
		CacheReadTokens: 35000,
		AggregatedOnly:  true,
	}
	if _, _, _, ok := agg.FirstStepTelemetry(); ok {
		t.Fatalf("expected AggregatedOnly Usage to return exact=false")
	}
}

func TestMultiStepToolCallTelemetryAcrossHarnesses(t *testing.T) {
	t.Run("opencode", func(t *testing.T) {
		evCh := make(chan string, 16)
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
				_, _ = w.Write([]byte(`{"data":{"id":"ses_multi_oc"}}`))
			case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_multi_oc/prompt":
				_, _ = w.Write([]byte(`{}`))
				evCh <- `{"type":"session.step.ended","data":{"sessionID":"ses_multi_oc","providerID":"anthropic","modelID":"claude-sonnet-4-5","cost":0.02,"tokens":{"input":400,"output":50,"cache":{"read":0,"write":20000}}}}`
				evCh <- `{"type":"session.step.ended","data":{"sessionID":"ses_multi_oc","providerID":"anthropic","modelID":"claude-sonnet-4-5","cost":0.01,"tokens":{"input":200,"output":60,"cache":{"read":20450,"write":1000}}}}`
				evCh <- `{"type":"session.step.ended","data":{"sessionID":"ses_multi_oc","providerID":"anthropic","modelID":"claude-sonnet-4-5","cost":0.01,"tokens":{"input":100,"output":80,"cache":{"read":21650,"write":500}}}}`
				evCh <- `{"type":"session.text.ended","data":{"sessionID":"ses_multi_oc","text":"Done"}}`
				evCh <- `{"type":"session.execution.succeeded","data":{"sessionID":"ses_multi_oc"}}`
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		h := NewOpenCodeHarness(srv.URL)
		defer h.Close()
		res, err := h.RunTurn(context.Background(), RunOptions{
			Bot:    config.BotConfig{ID: "oc-m", Workspace: t.TempDir(), Model: "anthropic/claude-sonnet-4-5"},
			Prompt: "run tools",
			NoPool: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Usage.Steps != 3 {
			t.Fatalf("Steps = %d, want 3", res.Usage.Steps)
		}
		if res.Usage.ContextTokens() != 22250 {
			t.Fatalf("ContextTokens = %d, want 22250 (not sum %d)", res.Usage.ContextTokens(), res.Usage.TotalInputTokens())
		}
		ft, fr, fw, exact := res.Usage.FirstStepTelemetry()
		if !exact || ft != 20400 || fr != 0 || fw != 20000 {
			t.Fatalf("FirstStepTelemetry = (%d, %d, %d, %v), want (20400, 0, 20000, true)", ft, fr, fw, exact)
		}
	})

	t.Run("pi", func(t *testing.T) {
		dir := t.TempDir()
		script := filepath.Join(dir, "fake-pi.sh")
		sh := `#!/bin/sh
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
  case "$line" in
    *'"type":"get_commands"'*)
      printf '{"type":"response","id":"%s","command":"get_commands","success":true,"data":{"commands":[]}}\n' "$id"
      ;;
    *'"type":"prompt"'*)
      printf '{"type":"response","id":"%s","command":"prompt","success":true}\n' "$id"
      printf '{"type":"message_end","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":[{"type":"text","text":"step1"}],"usage":{"input":300,"output":40,"cacheRead":0,"cacheWrite":18000,"cost":{"total":0.02}}}}\n'
      printf '{"type":"message_end","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-5","content":[{"type":"text","text":"step2"}],"usage":{"input":150,"output":70,"cacheRead":18340,"cacheWrite":900,"cost":{"total":0.008}}}}\n'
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
		res, err := h.RunTurn(context.Background(), RunOptions{
			Bot:    config.BotConfig{ID: "pi-m", Workspace: dir, Model: "anthropic/claude-sonnet-4-5"},
			Prompt: "tools",
			NoPool: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Usage.Steps != 2 || res.Usage.ContextTokens() != 19390 {
			t.Fatalf("unexpected pi multi-step usage: %+v ctx=%d", res.Usage, res.Usage.ContextTokens())
		}
		ft, fr, fw, exact := res.Usage.FirstStepTelemetry()
		if !exact || ft != 18300 || fr != 0 || fw != 18000 {
			t.Fatalf("FirstStepTelemetry = (%d, %d, %d, %v)", ft, fr, fw, exact)
		}
	})

	t.Run("claude_dedup_and_fallback", func(t *testing.T) {
		tmp := t.TempDir()
		ws := filepath.Join(tmp, "ws")
		_ = os.MkdirAll(ws, 0o755)
		fakeClaude := filepath.Join(tmp, "claude")
		script := `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"type":"user"'*)
      if printf '%s' "$line" | grep -q "no_step_usage"; then
        printf '{"type":"assistant","session_id":"cl-m2","message":{"id":"m1","model":"claude-sonnet-4-5","content":[{"type":"tool_use","name":"Read"}]}}\n'
        printf '{"type":"assistant","session_id":"cl-m2","message":{"id":"m2","model":"claude-sonnet-4-5","content":[{"type":"text","text":"OK"}]}}\n'
        printf '{"type":"result","session_id":"cl-m2","is_error":false,"result":"OK","total_cost_usd":0.05,"usage":{"input_tokens":1000,"output_tokens":200,"cache_read_input_tokens":60000,"cache_creation_input_tokens":20000}}\n'
      else
        printf '{"type":"assistant","session_id":"cl-m1","message":{"id":"msg_s1","model":"claude-sonnet-4-5","content":[{"type":"tool_use","name":"Read"}],"usage":{"input_tokens":200,"output_tokens":10,"cache_read_input_tokens":0,"cache_creation_input_tokens":25000}}}\n'
        printf '{"type":"assistant","session_id":"cl-m1","message":{"id":"msg_s1","model":"claude-sonnet-4-5","content":[{"type":"tool_use","name":"Bash"}],"usage":{"input_tokens":200,"output_tokens":55,"cache_read_input_tokens":0,"cache_creation_input_tokens":25000}}}\n'
        printf '{"type":"assistant","session_id":"cl-m1","message":{"id":"msg_s2","model":"claude-sonnet-4-5","content":[{"type":"text","text":"All done"}],"usage":{"input_tokens":150,"output_tokens":90,"cache_read_input_tokens":25255,"cache_creation_input_tokens":1200}}}\n'
        printf '{"type":"result","session_id":"cl-m1","is_error":false,"result":"All done","total_cost_usd":0.04,"usage":{"input_tokens":350,"output_tokens":145,"cache_read_input_tokens":25255,"cache_creation_input_tokens":26200}}\n'
      fi
      ;;
  esac
done
`
		if err := os.WriteFile(fakeClaude, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		h := &ClaudeHarness{binary: fakeClaude, cmdCache: make(map[string][]SlashCommand)}
		defer h.Close()

		res, err := h.RunTurn(context.Background(), RunOptions{
			Bot:    config.BotConfig{ID: "cl-m", Workspace: ws, Model: "sonnet"},
			Prompt: "multi step",
			NoPool: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Usage.Steps != 2 {
			t.Fatalf("expected deduplicated Steps=2, got %d", res.Usage.Steps)
		}
		if res.Usage.FirstStep == nil || res.Usage.FirstStep.OutputTokens != 55 || res.Usage.FirstStep.CacheReadTokens != 0 {
			t.Fatalf("unexpected FirstStep: %+v", res.Usage.FirstStep)
		}
		if res.Usage.ContextTokens() != 26605 {
			t.Fatalf("ContextTokens = %d, want 26605 (cumulative %d)", res.Usage.ContextTokens(), res.Usage.TotalInputTokens())
		}
		if res.Usage.TotalInputTokens() != 51805 {
			t.Fatalf("expected cumulative TotalInputTokens=51805 from result event, got %d", res.Usage.TotalInputTokens())
		}
		ft, fr, fw, exact := res.Usage.FirstStepTelemetry()
		if !exact || ft != 25200 || fr != 0 || fw != 25000 {
			t.Fatalf("FirstStepTelemetry = (%d, %d, %d, %v)", ft, fr, fw, exact)
		}

		// When assistant events omit per-step usage but tools ran, mark AggregatedOnly.
		resAgg, err := h.RunTurn(context.Background(), RunOptions{
			Bot:    config.BotConfig{ID: "cl-m", Workspace: ws, Model: "sonnet"},
			Prompt: "no_step_usage",
			NoPool: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !resAgg.Usage.AggregatedOnly {
			t.Fatalf("expected AggregatedOnly=true when tools invoked with zero per-step usages")
		}
		if _, _, _, ok := resAgg.Usage.FirstStepTelemetry(); ok {
			t.Fatalf("expected FirstStepTelemetry exact=false for AggregatedOnly claude turn")
		}
	})

	t.Run("codex_app_server_and_exec", func(t *testing.T) {
		dir := t.TempDir()
		ws := filepath.Join(dir, "ws")
		_ = os.MkdirAll(ws, 0o755)
		appScript := filepath.Join(dir, "mock-codex-app")
		appBody := `#!/bin/sh
if [ "$1" = "app-server" ] && [ "$2" = "--help" ]; then
  echo "Usage: codex app-server --stdio"
  exit 0
fi
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"id":%s,"result":{"userAgent":"codex-test"}}\n' "$id"
      ;;
    *'"method":"thread/start"'*)
      printf '{"id":%s,"result":{"thread":{"id":"th-ms-1"}}}\n' "$id"
      ;;
    *'"method":"turn/start"'*)
      printf '{"id":%s,"result":{"turn":{"id":"turn-1","status":"inProgress"}}}\n' "$id"
      printf '{"method":"thread/tokenUsage/updated","params":{"tokenUsage":{"total":{"inputTokens":20000,"cachedInputTokens":0,"outputTokens":40},"last":{"inputTokens":20000,"cachedInputTokens":0,"outputTokens":40}}}}\n'
      printf '{"method":"item/started","params":{"item":{"type":"commandExecution"}}}\n'
      printf '{"method":"thread/tokenUsage/updated","params":{"tokenUsage":{"total":{"inputTokens":42000,"cachedInputTokens":20000,"outputTokens":110},"last":{"inputTokens":22000,"cachedInputTokens":20000,"outputTokens":70}}}}\n'
      printf '{"method":"item/completed","params":{"item":{"type":"agentMessage","text":"Done"}}}\n'
      printf '{"method":"turn/completed","params":{"threadId":"th-ms-1","turn":{"id":"turn-1","status":"completed"}}}\n'
      ;;
  esac
done
`
		if err := os.WriteFile(appScript, []byte(appBody), 0o755); err != nil {
			t.Fatal(err)
		}
		ch := &CodexHarness{binary: appScript}
		defer ch.Close()
		res, err := ch.RunTurn(context.Background(), RunOptions{
			Bot:    config.BotConfig{ID: "cx-app", Workspace: ws, Model: "gpt-5.4"},
			Prompt: "check",
			NoPool: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Usage.Steps != 2 || res.Usage.InputTokens != 42000 || res.Usage.ContextTokens() != 22000 {
			t.Fatalf("unexpected codex app-server usage: %+v ctx=%d", res.Usage, res.Usage.ContextTokens())
		}
		ft, fr, _, exact := res.Usage.FirstStepTelemetry()
		if !exact || ft != 20000 || fr != 0 {
			t.Fatalf("codex app-server FirstStepTelemetry = (%d, %d, %v), want (20000, 0, true)", ft, fr, exact)
		}

		// Exec mode with tool call must set AggregatedOnly=true.
		execScript := filepath.Join(dir, "mock-codex-exec")
		execBody := `#!/bin/sh
cat >/dev/null
echo '{"type":"thread.started","thread_id":"th-ex-1","model":"gpt-5.4"}'
echo '{"type":"item.completed","item":{"id":"i1","type":"command_execution","command":"ls"}}'
echo '{"type":"item.completed","item":{"id":"i2","type":"agent_message","text":"OK"}}'
echo '{"type":"turn.completed","usage":{"input_tokens":42000,"output_tokens":100,"cached_input_tokens":20000}}'
`
		if err := os.WriteFile(execScript, []byte(execBody), 0o755); err != nil {
			t.Fatal(err)
		}
		chExec := &CodexHarness{binary: execScript}
		resExec, err := chExec.RunTurn(context.Background(), RunOptions{
			Bot:    config.BotConfig{ID: "cx-ex", Workspace: ws, Model: "gpt-5.4"},
			Prompt: "ls",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !resExec.Usage.AggregatedOnly {
			t.Fatalf("expected codex exec with tools to set AggregatedOnly=true")
		}
		if _, _, _, ok := resExec.Usage.FirstStepTelemetry(); ok {
			t.Fatalf("expected codex exec AggregatedOnly FirstStepTelemetry exact=false")
		}
	})

	t.Run("agy_stream_and_acp_tools", func(t *testing.T) {
		tmp := t.TempDir()
		ws := filepath.Join(tmp, "ws")
		_ = os.MkdirAll(ws, 0o755)

		streamAgy := filepath.Join(tmp, "agy-stream")
		streamScript := `#!/bin/sh
while IFS= read -r line; do
  echo '{"event":"step_update","step_update":{"step_index":1,"step_type":"tool","tool_name":"read_file"}}'
  echo '{"event":"result","result":{"conversation_id":"conv-t1","status":"SUCCESS","model":"claude-opus-4-6","response":"OK","usage":{"input_tokens":1000,"output_tokens":100,"cache_read_tokens":25000,"cache_write_tokens":20000}}}'
done
`
		if err := os.WriteFile(streamAgy, []byte(streamScript), 0o755); err != nil {
			t.Fatal(err)
		}
		ah := &AgyHarness{binary: streamAgy, acpSupported: map[string]bool{streamAgy: false}}
		defer ah.Close()
		sres, err := ah.RunTurn(context.Background(), RunOptions{
			Bot:    config.BotConfig{ID: "agy-s", Workspace: ws, Model: "claude-opus-4-6"},
			Prompt: "read",
			NoPool: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !sres.Usage.AggregatedOnly {
			t.Fatalf("expected agy stream with tool call to set AggregatedOnly=true")
		}
		if _, _, _, ok := sres.Usage.FirstStepTelemetry(); ok {
			t.Fatalf("expected agy stream AggregatedOnly FirstStepTelemetry exact=false")
		}

		acpAgy := filepath.Join(tmp, "agy-acp")
		acpScript := `#!/bin/sh
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"ses-acp-t1"}}\n' "$id"
      ;;
    *'"method":"session/set_model"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"ses-acp-t1","update":{"sessionUpdate":"tool_call","toolName":"grep"}}}\n'
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"ses-acp-t1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"OK"}}}}\n'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":800,"outputTokens":80,"cachedReadTokens":30000,"cachedWriteTokens":15000}}}\n' "$id"
      ;;
  esac
done
`
		if err := os.WriteFile(acpAgy, []byte(acpScript), 0o755); err != nil {
			t.Fatal(err)
		}
		ahACP := &AgyHarness{binary: acpAgy, acpSupported: map[string]bool{acpAgy: true}}
		defer ahACP.Close()
		ares, err := ahACP.RunTurn(context.Background(), RunOptions{
			Bot:    config.BotConfig{ID: "agy-a", Workspace: ws, Model: "claude-opus-4-6"},
			Prompt: "grep",
			NoPool: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !ares.Usage.AggregatedOnly {
			t.Fatalf("expected agy acp with tool call to set AggregatedOnly=true")
		}
		if _, _, _, ok := ares.Usage.FirstStepTelemetry(); ok {
			t.Fatalf("expected agy acp AggregatedOnly FirstStepTelemetry exact=false")
		}
	})
}
