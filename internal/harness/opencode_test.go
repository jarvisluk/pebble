package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"bot-hub/internal/config"
)

func TestOpenCodeQuestionCardFlow(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		replies  []map[string]any
		cancels  []string
		evCh     = make(chan string, 16)
		prompted = make(chan struct{}, 1)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/info":
			w.WriteHeader(http.StatusOK)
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
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":{"id":"ses_1"}}`))

		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_1/prompt":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
			select {
			case prompted <- struct{}{}:
			default:
			}

		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_1/form/frm_1/reply":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			replies = append(replies, body)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
			evCh <- `{"type":"session.text.ended","data":{"sessionID":"ses_1","text":"选择了茶"}}`
			evCh <- `{"type":"session.execution.succeeded","data":{"sessionID":"ses_1"}}`

		case r.Method == http.MethodDelete && r.URL.Path == "/api/session/ses_1/form/frm_cancel":
			mu.Lock()
			cancels = append(cancels, r.URL.RawQuery)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
			evCh <- `{"type":"session.text.ended","data":{"sessionID":"ses_1","text":"已跳过"}}`
			evCh <- `{"type":"session.execution.succeeded","data":{"sessionID":"ses_1"}}`

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	h := NewOpenCodeHarness(srv.URL)
	defer h.Close()

	// 1. Reply flow: form.created with sessionID nested inside data.form.sessionID.
	go func() {
		<-prompted
		evCh <- `{"type":"form.created","data":{"form":{"id":"frm_1","sessionID":"ses_1","title":"Questions","fields":[{"key":"q0","title":"饮品","description":"茶还是咖啡？","type":"string","options":[{"value":"tea","label":"茶"},{"value":"coffee","label":"咖啡"}],"custom":true}]}}}`
	}()

	var gotReq QuestionRequest
	res, err := h.RunTurn(context.Background(), RunOptions{
		Bot:    config.BotConfig{ID: "b1", Workspace: t.TempDir()},
		Prompt: "ask",
		OnQuestion: func(_ context.Context, req QuestionRequest) (QuestionResponse, error) {
			gotReq = req
			return QuestionResponse{Answers: map[string]any{"q0": "tea"}}, nil
		},
	})
	if err != nil {
		t.Fatalf("RunTurn reply failed: %v", err)
	}
	if res.Text != "选择了茶" {
		t.Fatalf("unexpected text: %q", res.Text)
	}
	if gotReq.ID != "frm_1" || len(gotReq.Fields) != 1 || gotReq.Fields[0].Key != "q0" {
		t.Fatalf("unexpected QuestionRequest: %+v", gotReq)
	}
	mu.Lock()
	if len(replies) != 1 || replies[0]["answer"].(map[string]any)["q0"] != "tea" {
		mu.Unlock()
		t.Fatalf("unexpected reply payload: %+v", replies)
	}
	mu.Unlock()

	// 2. Non-interactive flow (OnQuestion == nil) must DELETE the form immediately.
	go func() {
		<-prompted
		evCh <- `{"type":"form.created","data":{"form":{"id":"frm_cancel","sessionID":"ses_1","title":"Questions","fields":[{"key":"q0","title":"饮品","type":"string"}]}}}`
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res2, err := h.RunTurn(ctx, RunOptions{
		Bot:    config.BotConfig{ID: "b1", Workspace: t.TempDir()},
		Prompt: "ask unattended",
	})
	if err != nil {
		t.Fatalf("RunTurn unattended failed: %v", err)
	}
	if res2.Text != "已跳过" {
		t.Fatalf("unexpected text: %q", res2.Text)
	}
	mu.Lock()
	if len(cancels) != 1 || cancels[0] != "message=non-interactive" {
		mu.Unlock()
		t.Fatalf("expected cancel query message=non-interactive, got %+v", cancels)
	}
	mu.Unlock()
}

func TestOpenCodeSlashCommandAndCompactAndFiles(t *testing.T) {
	t.Parallel()
	evCh := make(chan string, 16)
	var mu sync.Mutex
	var hits []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/info":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/event":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"type\":\"server.connected\",\"data\":{}}\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			for {
				select {
				case <-r.Context().Done():
					return
				case msg := <-evCh:
					_, _ = w.Write([]byte("data: " + msg + "\n\n"))
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
				}
			}
		case r.Method == http.MethodPost && r.URL.Path == "/api/session":
			_, _ = w.Write([]byte(`{"data":{"id":"ses_cmd"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/command":
			_, _ = w.Write([]byte(`{"data":[{"name":"review","description":"Code review"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/skill":
			_, _ = w.Write([]byte(`{"data":[{"name":"pdf","description":"PDF skill"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_cmd/command":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			hits = append(hits, "command:"+fmt.Sprint(body["name"]))
			mu.Unlock()
			if body["name"] == "unknown" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"command not found"}`))
				return
			}
			w.WriteHeader(http.StatusNoContent)
			evCh <- `{"type":"session.text.ended","data":{"sessionID":"ses_cmd","text":"cmd ok"}}`
			evCh <- `{"type":"session.execution.succeeded","data":{"sessionID":"ses_cmd"}}`
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_cmd/prompt":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			files, _ := body["files"].([]any)
			mu.Lock()
			hits = append(hits, fmt.Sprintf("prompt:%v:files=%d", body["text"], len(files)))
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
			evCh <- `{"type":"session.text.ended","data":{"sessionID":"ses_cmd","text":"prompt ok"}}`
			evCh <- `{"type":"session.execution.succeeded","data":{"sessionID":"ses_cmd"}}`
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_cmd/compact":
			mu.Lock()
			hits = append(hits, "compact")
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
			evCh <- `{"type":"session.execution.succeeded","data":{"sessionID":"ses_cmd"}}`
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	h := NewOpenCodeHarness(srv.URL)
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	bot := config.BotConfig{ID: "b1", Workspace: t.TempDir()}

	cmds, err := h.ListCommands(ctx, bot)
	if err != nil || len(cmds) < 3 {
		t.Fatalf("expected compact+review+pdf commands, got %+v err=%v", cmds, err)
	}

	if _, err := h.RunTurn(ctx, RunOptions{Bot: bot, Prompt: "/review src/main.go"}); err != nil {
		t.Fatalf("command RunTurn failed: %v", err)
	}
	if _, err := h.RunTurn(ctx, RunOptions{
		Bot:         bot,
		Prompt:      "/unknown fallback",
		Attachments: []Attachment{{ID: "a1", Kind: "file", Name: "doc.txt", Path: "/tmp/doc.txt", WorkspacePath: ".uploads/doc.txt"}},
	}); err != nil {
		t.Fatalf("fallback RunTurn failed: %v", err)
	}
	resCompact, err := h.RunTurn(ctx, RunOptions{Bot: bot, Prompt: "/compact"})
	if err != nil {
		t.Fatalf("compact RunTurn failed: %v", err)
	}
	if resCompact.Text == "" {
		t.Fatalf("expected non-empty compact result text")
	}

	mu.Lock()
	joined := strings.Join(hits, "|")
	mu.Unlock()
	if !strings.Contains(joined, "command:review") || !strings.Contains(joined, "command:unknown") || !strings.Contains(joined, "files=1") || !strings.Contains(joined, "compact") {
		t.Fatalf("unexpected hit sequence: %s", joined)
	}
}

func TestOpenCodeListCommandsSkipsColdStart(t *testing.T) {
	tmp := t.TempDir()
	marker := filepath.Join(tmp, "started")
	fakeOC := filepath.Join(tmp, "opencode")
	if err := os.WriteFile(fakeOC, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENCODE_BIN", fakeOC)

	h := NewOpenCodeHarness("")
	defer h.Close()

	cmds, err := h.ListCommands(context.Background(), config.BotConfig{ID: "b1", Workspace: tmp})
	if err != nil {
		t.Fatalf("ListCommands failed: %v", err)
	}
	if len(cmds) == 0 || cmds[0].Name != "compact" {
		t.Fatalf("expected builtin compact command, got %+v", cmds)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("ListCommands must not cold-start opencode serve when unstarted")
	}
}

func TestOpenCodeSkipsPreflightAndRecoversOn404(t *testing.T) {
	t.Parallel()
	evCh := make(chan string, 16)
	var sessionGetCount atomic.Int32
	var sessionCreateCount atomic.Int32
	var dropFirstSession atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/info":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/event":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"type\":\"server.connected\",\"data\":{}}\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			for {
				select {
				case <-r.Context().Done():
					return
				case msg := <-evCh:
					_, _ = w.Write([]byte("data: " + msg + "\n\n"))
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
				}
			}
		case r.Method == http.MethodPost && r.URL.Path == "/api/session":
			n := sessionCreateCount.Add(1)
			_, _ = fmt.Fprintf(w, `{"data":{"id":"ses_%d"}}`, n)
		case r.Method == http.MethodGet && r.URL.Path == "/api/session/ses_1":
			sessionGetCount.Add(1)
			_, _ = w.Write([]byte(`{"data":{"id":"ses_1"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_1/prompt":
			if dropFirstSession.Load() {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"session not found"}`))
				return
			}
			_, _ = w.Write([]byte(`{}`))
			evCh <- `{"type":"session.text.ended","data":{"sessionID":"ses_1","text":"ok1"}}`
			evCh <- `{"type":"session.execution.succeeded","data":{"sessionID":"ses_1"}}`
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_2/prompt":
			_, _ = w.Write([]byte(`{}`))
			evCh <- `{"type":"session.text.ended","data":{"sessionID":"ses_2","text":"recovered"}}`
			evCh <- `{"type":"session.execution.succeeded","data":{"sessionID":"ses_2"}}`
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	h := NewOpenCodeHarness(srv.URL)
	defer h.Close()

	bot := config.BotConfig{ID: "b1", Workspace: t.TempDir()}
	res1, err := h.RunTurn(context.Background(), RunOptions{Bot: bot, Prompt: "first"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.RunTurn(context.Background(), RunOptions{Bot: bot, SessionID: res1.SessionID, Prompt: "second"}); err != nil {
		t.Fatal(err)
	}
	if got := sessionGetCount.Load(); got != 0 {
		t.Fatalf("expected 0 preflight GET /api/session calls for known session, got %d", got)
	}

	// Simulate server restarting and forgetting ses_1; known session should recover via 404 -> create ses_2.
	dropFirstSession.Store(true)
	res3, err := h.RunTurn(context.Background(), RunOptions{Bot: bot, SessionID: res1.SessionID, Prompt: "third"})
	if err != nil {
		t.Fatalf("expected 404 recovery to succeed, got %v", err)
	}
	if res3.SessionID != "ses_2" || res3.Text != "recovered" {
		t.Fatalf("unexpected recovery result: %+v", res3)
	}
}

func TestOpenCodeListCommandsAndAgentsArrayAndLocalFallback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".opencode", "agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".opencode", "agents", "local-ag.md"), []byte("---\ndescription: 本地代理\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/info":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/event":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"type\":\"server.connected\",\"data\":{}}\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
		case "/api/command":
			_, _ = w.Write([]byte(`[{"name":"arr-cmd","description":"数组命令"}]`))
		case "/api/skill":
			_, _ = w.Write([]byte(`[{"name":"arr-skill","description":"数组技能"}]`))
		case "/api/agent":
			_, _ = w.Write([]byte(`[{"name":"build","description":"构建"},{"name":"hidden-ag","hidden":true}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	h := NewOpenCodeHarness(srv.URL)
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	bot := config.BotConfig{ID: "b1", Workspace: ws}
	cmds, err := h.ListCommands(ctx, bot)
	if err != nil {
		t.Fatal(err)
	}
	assertHasCommand(t, cmds, "arr-cmd")
	assertHasCommand(t, cmds, "arr-skill")
	assertHasCommand(t, cmds, "review")

	agents, err := h.ListAgents(ctx, bot)
	if err != nil {
		t.Fatal(err)
	}
	assertHasAgent(t, agents, "build")
	assertHasAgent(t, agents, "local-ag")
	for _, a := range agents {
		if a.Name == "hidden-ag" {
			t.Fatalf("hidden agent should be filtered: %+v", agents)
		}
	}
}

func TestOpenCodePermissionFlowAndAgentSwitch(t *testing.T) {
	t.Parallel()
	evCh := make(chan string, 16)
	var (
		mu          sync.Mutex
		permReplies []map[string]any
		agentPosts  []map[string]any
		promptCount int
		prompted    = make(chan struct{}, 4)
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
			_, _ = w.Write([]byte(`{"data":{"id":"ses_p1"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_p1/agent":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			agentPosts = append(agentPosts, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_p1/prompt":
			mu.Lock()
			promptCount++
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
			prompted <- struct{}{}
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/session/ses_p1/permission/") && strings.HasSuffix(r.URL.Path, "/reply"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			permReplies = append(permReplies, body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
			evCh <- `{"type":"session.text.ended","data":{"sessionID":"ses_p1","text":"perm handled"}}`
			evCh <- `{"type":"session.execution.succeeded","data":{"sessionID":"ses_p1"}}`
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	h := NewOpenCodeHarness(srv.URL)
	defer h.Close()

	// 1. Plan mode sets agent="plan" and auto-rejects non-read actions (e.g. bash) without invoking OnPermission.
	go func() {
		<-prompted
		evCh <- `{"type":"permission.asked","data":{"id":"p1","sessionID":"ses_p1","action":"bash","resources":["ls"],"metadata":{"apiKey":"topsecret"},"message":"List files"}}`
	}()
	if _, err := h.RunTurn(context.Background(), RunOptions{
		Bot:    config.BotConfig{ID: "b1", Workspace: t.TempDir(), PermissionMode: config.PermissionModePlan},
		Prompt: "plan",
		OnPermission: func(_ context.Context, req PermissionRequest) (PermissionResponse, error) {
			t.Fatalf("plan mode should auto-reject bash without prompting, got %+v", req)
			return PermissionResponse{}, nil
		},
	}); err != nil {
		t.Fatalf("turn 1 error: %v", err)
	}

	// 2. Ask mode switches agent back to "build" and prompts OnPermission (allow_once -> "once", apiKey redacted).
	go func() {
		<-prompted
		evCh <- `{"type":"permission.asked","data":{"id":"p1b","sessionID":"ses_p1","action":"bash","resources":["ls"],"metadata":{"apiKey":"topsecret"},"message":"List files"}}`
	}()
	if _, err := h.RunTurn(context.Background(), RunOptions{
		Bot:       config.BotConfig{ID: "b1", Workspace: t.TempDir(), PermissionMode: config.PermissionModeAsk},
		SessionID: "ses_p1",
		Prompt:    "ask allow",
		OnPermission: func(_ context.Context, req PermissionRequest) (PermissionResponse, error) {
			if req.Kind != "shell" || req.RawInput["apiKey"] != "[REDACTED]" {
				t.Fatalf("unexpected perm req: %+v", req)
			}
			return PermissionResponse{Decision: "allow_once"}, nil
		},
	}); err != nil {
		t.Fatalf("turn 2 error: %v", err)
	}

	// 3. permission.replied externally cancels pending OnPermission.
	permCancelled := make(chan struct{})
	permEntered := make(chan struct{})
	go func() {
		<-prompted
		evCh <- `{"type":"permission.asked","data":{"id":"p2","sessionID":"ses_p1","action":"write","resources":["/tmp/x"]}}`
		<-permEntered
		evCh <- `{"type":"permission.replied","data":{"sessionID":"ses_p1","requestID":"p2","reply":"once"}}`
		evCh <- `{"type":"session.text.ended","data":{"sessionID":"ses_p1","text":"external reply"}}`
		evCh <- `{"type":"session.execution.succeeded","data":{"sessionID":"ses_p1"}}`
	}()
	res3, err := h.RunTurn(context.Background(), RunOptions{
		Bot:       config.BotConfig{ID: "b1", Workspace: t.TempDir(), PermissionMode: config.PermissionModeAsk},
		SessionID: "ses_p1",
		Prompt:    "ask",
		OnPermission: func(pCtx context.Context, _ PermissionRequest) (PermissionResponse, error) {
			close(permEntered)
			<-pCtx.Done()
			close(permCancelled)
			return PermissionResponse{Decision: "cancelled"}, pCtx.Err()
		},
	})
	if err != nil {
		t.Fatalf("turn 3 error: %v", err)
	}
	if res3.Text != "external reply" {
		t.Fatalf("unexpected turn 3 text: %q", res3.Text)
	}
	select {
	case <-permCancelled:
	case <-time.After(time.Second):
		t.Fatal("permission.replied did not cancel pending OnPermission")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(permReplies) != 2 || permReplies[0]["decision"] != "reject" || permReplies[1]["decision"] != "once" {
		t.Fatalf("unexpected permission replies: %+v", permReplies)
	}
	if len(agentPosts) != 1 || agentPosts[0]["agent"] != "build" {
		t.Fatalf("expected agent switch back to build, got %+v", agentPosts)
	}
}

func TestOpenCodeModelsCLIAndMissingBinary(t *testing.T) {
	tmp := t.TempDir()
	fakeOC := filepath.Join(tmp, "opencode")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"models\" ]; then\n" +
		"  printf 'https://ignore.example.com/url\\n'\n" +
		"  printf 'openai/gpt-5\\n'\n" +
		"  printf 'anthropic/claude-sonnet-4\\n'\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(fakeOC, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("OPENCODE_BIN", fakeOC)
	h := NewOpenCodeHarness("")
	defer h.Close()

	models, err := h.Models(context.Background())
	if err != nil {
		t.Fatalf("expected CLI models without error, got %v", err)
	}
	if len(models) != 2 || models[0] != "openai/gpt-5" || models[1] != "anthropic/claude-sonnet-4" {
		t.Fatalf("unexpected parsed opencode models: %#v", models)
	}

	// Missing binary should return empty best-effort without starting serve or erroring.
	t.Setenv("OPENCODE_BIN", filepath.Join(tmp, "missing-opencode"))
	hMissing := NewOpenCodeHarness("")
	defer hMissing.Close()
	modelsMissing, err := hMissing.Models(context.Background())
	if err != nil {
		t.Fatalf("expected nil error when opencode binary is missing, got %v", err)
	}
	if len(modelsMissing) != 0 {
		t.Fatalf("expected empty models when opencode binary is missing, got %#v", modelsMissing)
	}
}

func envLookup(env []string, key string) (string, bool) {
	prefix := key + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			return strings.TrimPrefix(entry, prefix), true
		}
	}
	return "", false
}

func TestResolveOpenCodeDBPath(t *testing.T) {
	t.Parallel()
	if got, want := resolveOpenCodeDBPath(&config.HubConfig{StateFile: "/tmp/hub/state/hub.db"}), filepath.Join("/tmp/hub/state", "opencode.db"); got != want {
		t.Fatalf("StateFile resolved %q, want %q", got, want)
	}
	if got, want := resolveOpenCodeDBPath(&config.HubConfig{ProjectRoot: "/tmp/hub2"}), filepath.Join("/tmp/hub2", "state", "opencode.db"); got != want {
		t.Fatalf("ProjectRoot resolved %q, want %q", got, want)
	}
	for _, cfg := range []*config.HubConfig{nil, {}} {
		got := resolveOpenCodeDBPath(cfg)
		if !strings.HasSuffix(got, filepath.Join("pebble", "opencode.db")) {
			t.Fatalf("fallback path %q should end with pebble/opencode.db", got)
		}
		if strings.Contains(got, filepath.Join(".local", "share", "opencode")) {
			t.Fatalf("fallback path %q must not point inside user shared opencode dir", got)
		}
	}
}

func TestOpenCodeIsolatesDBEnvInModelsAndServe(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "nested", "state", "opencode.db")
	captureFile := filepath.Join(tmp, "captured.env")
	fakeOC := filepath.Join(tmp, "opencode")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"models\" ]; then\n" +
		"  printf '%s|%s\\n' \"$OPENCODE_DB\" \"$OPENCODE_DISABLE_CHANNEL_DB\" > " + fmt.Sprintf("%q", captureFile) + "\n" +
		"  printf 'anthropic/claude-sonnet-4\\n'\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(fakeOC, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("OPENCODE_BIN", fakeOC)
	t.Setenv("OPENCODE_DB", "")
	t.Setenv("OPENCODE_DISABLE_CHANNEL_DB", "")

	h := NewOpenCodeHarnessWithDB("", dbPath)
	defer h.Close()

	models, err := h.Models(context.Background())
	if err != nil {
		t.Fatalf("Models failed: %v", err)
	}
	if len(models) != 1 || models[0] != "anthropic/claude-sonnet-4" {
		t.Fatalf("unexpected models: %#v", models)
	}
	raw, err := os.ReadFile(captureFile)
	if err != nil {
		t.Fatalf("read capture file: %v", err)
	}
	if got, want := strings.TrimSpace(string(raw)), dbPath+"|1"; got != want {
		t.Fatalf("models env captured %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Dir(dbPath)); err != nil {
		t.Fatalf("expected isolated DB parent dir to exist: %v", err)
	}

	// Serve env preserves extra variables alongside isolated OPENCODE_DB.
	serveEnv := h.opencodeEnv(map[string]string{"OPENCODE_SERVER_PASSWORD": "secret"})
	if got, ok := envLookup(serveEnv, "OPENCODE_DB"); !ok || got != dbPath {
		t.Fatalf("serve env OPENCODE_DB = (%q, %v), want %q", got, ok, dbPath)
	}
	if got, ok := envLookup(serveEnv, "OPENCODE_DISABLE_CHANNEL_DB"); !ok || got != "1" {
		t.Fatalf("serve env OPENCODE_DISABLE_CHANNEL_DB = (%q, %v), want 1", got, ok)
	}
	if got, ok := envLookup(serveEnv, "OPENCODE_SERVER_PASSWORD"); !ok || got != "secret" {
		t.Fatalf("serve env OPENCODE_SERVER_PASSWORD = (%q, %v), want secret", got, ok)
	}

	// Explicit caller OPENCODE_DB override is respected.
	customDB := filepath.Join(tmp, "custom.db")
	t.Setenv("OPENCODE_DB", customDB)
	t.Setenv("OPENCODE_DISABLE_CHANNEL_DB", "0")
	overrideEnv := h.opencodeEnv(nil)
	if got, _ := envLookup(overrideEnv, "OPENCODE_DB"); got != customDB {
		t.Fatalf("explicit OPENCODE_DB overridden to %q, want %q", got, customDB)
	}
	if got, _ := envLookup(overrideEnv, "OPENCODE_DISABLE_CHANNEL_DB"); got != "0" {
		t.Fatalf("explicit OPENCODE_DISABLE_CHANNEL_DB overridden to %q, want 0", got)
	}
}

func TestOpenCodeCloseAndReloadWakeActiveRunTurn(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"close", "reload"} {
		action := action
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			prompted := make(chan struct{}, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/info":
					_, _ = w.Write([]byte(`{"ok":true}`))
				case r.Method == http.MethodGet && r.URL.Path == "/api/event":
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: {\"type\":\"server.connected\",\"data\":{}}\n\n"))
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
					<-r.Context().Done()
				case r.Method == http.MethodPost && r.URL.Path == "/api/session":
					_, _ = w.Write([]byte(`{"data":{"id":"ses_hang"}}`))
				case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_hang/prompt":
					_, _ = w.Write([]byte(`{}`))
					select {
					case prompted <- struct{}{}:
					default:
					}
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			h := NewOpenCodeHarness(srv.URL)
			defer h.Close()

			done := make(chan error, 1)
			go func() {
				_, err := h.RunTurn(context.Background(), RunOptions{
					Bot:    config.BotConfig{ID: "oc-wake", Workspace: t.TempDir()},
					Prompt: "stay open",
				})
				done <- err
			}()

			select {
			case <-prompted:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for prompt")
			}

			if action == "close" {
				h.Close()
			} else {
				h.Reload()
			}

			select {
			case err := <-done:
				if err == nil || !strings.Contains(err.Error(), "stopped") {
					t.Fatalf("expected server stopped error on %s, got %v", action, err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("RunTurn hung after %s()", action)
			}
		})
	}
}

func TestOpenCodeSSEReconnectRecoversCompletedTurn(t *testing.T) {
	t.Parallel()
	var (
		dropSSE  = make(chan struct{})
		prompted = make(chan struct{}, 1)
		sseCalls atomic.Int32
		doneFlag atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/info":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/event":
			call := sseCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("data: {\"type\":\"server.connected\",\"data\":{}}\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			if call == 1 {
				<-prompted
				_, _ = w.Write([]byte("data: {\"type\":\"session.text.ended\",\"data\":{\"sessionID\":\"ses_drop\",\"text\":\"partial before drop\"}}\n\n"))
				if flusher != nil {
					flusher.Flush()
				}
				<-dropSSE
				// Close SSE stream without sending session.execution.succeeded (dropped during gap).
				return
			}
			<-r.Context().Done()
		case r.Method == http.MethodPost && r.URL.Path == "/api/session":
			_, _ = w.Write([]byte(`{"data":{"id":"ses_drop"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_drop/prompt":
			_, _ = w.Write([]byte(`{}`))
			select {
			case prompted <- struct{}{}:
			default:
			}
		case r.Method == http.MethodGet && r.URL.Path == "/api/session/ses_drop":
			if doneFlag.Load() {
				_, _ = w.Write([]byte(`{"data":{"id":"ses_drop","status":"idle"}}`))
			} else {
				_, _ = w.Write([]byte(`{"data":{"id":"ses_drop","status":"running"}}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	h := NewOpenCodeHarness(srv.URL)
	defer h.Close()

	go func() {
		time.Sleep(150 * time.Millisecond)
		doneFlag.Store(true)
		close(dropSSE)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := h.RunTurn(ctx, RunOptions{
		Bot:    config.BotConfig{ID: "oc-drop", Workspace: t.TempDir()},
		Prompt: "drop sse",
	})
	if err != nil {
		t.Fatalf("expected status re-check on SSE drop to recover turn, got err: %v", err)
	}
	if res.Text != "partial before drop" {
		t.Fatalf("res.Text = %q, want 'partial before drop'", res.Text)
	}
}

func TestOpenCodeLateInterruptedDoesNotAbortNextTurn(t *testing.T) {
	t.Parallel()
	evCh := make(chan string, 16)
	promptNum := atomic.Int32{}
	interruptSeen := atomic.Bool{}
	turn2Prompted := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/info":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/event":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("data: {\"type\":\"server.connected\",\"data\":{}}\n\n"))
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
			_, _ = w.Write([]byte(`{"data":{"id":"ses_late"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_late/prompt":
			n := promptNum.Add(1)
			_, _ = w.Write([]byte(`{}`))
			if n == 1 {
				evCh <- `{"type":"session.text.delta","data":{"sessionID":"ses_late","delta":"starting"}}`
			} else {
				turn2Prompted <- struct{}{}
			}
		case r.Method == http.MethodPost && r.URL.Path == "/api/session/ses_late/interrupt":
			// Acknowledge HTTP /interrupt immediately, but intentionally withhold SSE event until Turn 2 starts.
			interruptSeen.Store(true)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	h := NewOpenCodeHarness(srv.URL)
	h.interruptWait = 40 * time.Millisecond
	defer h.Close()

	bot := config.BotConfig{ID: "oc-late", Workspace: t.TempDir()}

	// Turn 1: cancel once the turn is actively consuming SSE events.
	ctx1, cancel1 := context.WithCancel(context.Background())
	res1, err1 := h.RunTurn(ctx1, RunOptions{
		Bot:    bot,
		Prompt: "first",
		OnText: func(string) { cancel1() },
	})
	if err1 == nil || !strings.Contains(err1.Error(), "interrupted") {
		t.Fatalf("turn 1 expected interrupted error, got %v", err1)
	}
	if !interruptSeen.Load() {
		t.Fatal("expected Turn 1 cancellation to POST /interrupt")
	}

	// Turn 2: stale late session.execution.interrupted arrives right after Turn 2 starts, followed by Turn 2 output.
	go func() {
		<-turn2Prompted
		evCh <- `{"type":"session.execution.interrupted","data":{"sessionID":"ses_late"}}`
		evCh <- `{"type":"session.text.ended","data":{"sessionID":"ses_late","text":"turn2 ok"}}`
		evCh <- `{"type":"session.execution.succeeded","data":{"sessionID":"ses_late"}}`
	}()

	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	res2, err2 := h.RunTurn(ctx2, RunOptions{Bot: bot, SessionID: res1.SessionID, Prompt: "second"})
	if err2 != nil {
		t.Fatalf("late interrupted from Turn 1 aborted Turn 2: %v", err2)
	}
	if res2.Text != "turn2 ok" {
		t.Fatalf("Turn 2 text = %q, want 'turn2 ok'", res2.Text)
	}
}

func TestOpenCodeEnsureDoesNotBlockCloseAndEscalatesSIGKILL(t *testing.T) {
	t.Parallel()
	acquireShellSlot(t)

	// Subtest 1: Close() does not block on h.mu while ensure() is waiting for health,
	// and interrupts ensure() promptly.
	t.Run("close interrupts ensure without blocking on h.mu", func(t *testing.T) {
		tmp := t.TempDir()
		fakeOC := filepath.Join(tmp, "opencode-hang")
		// Never opens HTTP port so waitHealthy keeps polling.
		if err := os.WriteFile(fakeOC, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		h := NewOpenCodeHarnessWithDB("", filepath.Join(tmp, "oc.db"))
		h.binary = fakeOC

		ensureDone := make(chan error, 1)
		go func() {
			_, err := h.ensure(context.Background())
			ensureDone <- err
		}()
		time.Sleep(150 * time.Millisecond)

		closeDone := make(chan struct{})
		go func() {
			h.Close()
			close(closeDone)
		}()

		select {
		case <-closeDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Close() blocked while ensure() was starting")
		}
		select {
		case err := <-ensureDone:
			if err == nil {
				t.Fatal("expected ensure() to fail after Close()")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("ensure() did not exit promptly after Close()")
		}
	})

	// Subtest 2: terminateProcessGroup escalates SIGTERM -> SIGKILL when child ignores SIGTERM.
	t.Run("SIGKILL escalation when child ignores SIGTERM", func(t *testing.T) {
		cmd := exec.Command("/bin/sh", "-c", `trap '' TERM; sleep 30`)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		exited := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(exited)
		}()
		// Give shell time to install SIGTERM trap.
		time.Sleep(100 * time.Millisecond)

		start := time.Now()
		terminateProcessGroup(cmd, exited, 80*time.Millisecond)
		if time.Since(start) > 2*time.Second {
			t.Fatalf("terminateProcessGroup took too long: %v", time.Since(start))
		}
		select {
		case <-exited:
		default:
			t.Fatal("expected SIGTERM-ignoring process to be killed via SIGKILL escalation")
		}
	})
}
