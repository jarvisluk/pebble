package hub

import (
	"bot-hub/internal/config"
	"bot-hub/internal/harness"
	"bot-hub/internal/state"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeHarness struct {
	delay         time.Duration
	activeByBot   sync.Map
	overlapFound  atomic.Bool
	maxConcurrent atomic.Int32
	currentGlobal atomic.Int32
	overlapDone   chan struct{}
	overlapOnce   sync.Once
}

func (f *fakeHarness) Kind() string { return "fake" }

func (f *fakeHarness) Label() string { return "Fake" }

func (f *fakeHarness) Models(context.Context) ([]string, error) { return nil, nil }

func (f *fakeHarness) Close() {}

func (f *fakeHarness) RunTurn(_ context.Context, opts harness.RunOptions) (*harness.TurnResult, error) {
	if _, loaded := f.activeByBot.LoadOrStore(opts.Bot.ID, true); loaded {
		f.overlapFound.Store(true)
	}
	defer f.activeByBot.Delete(opts.Bot.ID)

	cur := f.currentGlobal.Add(1)
	for {
		prev := f.maxConcurrent.Load()
		if cur <= prev || f.maxConcurrent.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer f.currentGlobal.Add(-1)

	if f.overlapDone != nil {
		if cur >= 2 {
			f.overlapOnce.Do(func() { close(f.overlapDone) })
		} else {
			select {
			case <-f.overlapDone:
			case <-time.After(2 * time.Second):
			}
		}
	}

	time.Sleep(f.delay)

	sid := opts.SessionID
	if sid == "" {
		sid = "ses_" + opts.Bot.ID
	}
	return &harness.TurnResult{
		BotID:      opts.Bot.ID,
		SessionID:  sid,
		Text:       "echo:" + opts.Prompt,
		DurationMs: f.delay.Milliseconds(),
		Usage:      harness.Usage{CostUSD: 0.01},
	}, nil
}

func TestHubSerializationConcurrencyCollabAndCreate(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	store, err := state.NewStore(filepath.Join(tmp, "sessions.json"))
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	msgStore, err := state.NewMessageStore(filepath.Join(tmp, "messages"))
	if err != nil {
		t.Fatalf("new message store: %v", err)
	}

	fake := &fakeHarness{delay: 10 * time.Millisecond, overlapDone: make(chan struct{})}
	reg := harness.NewRegistry()
	reg.Register(fake)

	cfg := &config.HubConfig{
		ProjectRoot: tmp,
		SharedDir:   filepath.Join(tmp, "workspaces", "_shared"),
		StateFile:   filepath.Join(tmp, "sessions.json"),
		MessagesDir: filepath.Join(tmp, "messages"),
		Bots: []config.BotConfig{
			{ID: "a", Name: "Bot A", Workspace: filepath.Join(tmp, "workspaces", "a"), Harness: "fake"},
			{ID: "b", Name: "Bot B", Workspace: filepath.Join(tmp, "workspaces", "b"), Harness: "fake"},
		},
	}

	h := New(cfg, store, msgStore, reg)
	defer h.Close()

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		if _, err := h.Send(context.Background(), "a", "turn1", SendOptions{}); err != nil {
			t.Errorf("a turn1: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		if _, err := h.Send(context.Background(), "a", "turn2", SendOptions{}); err != nil {
			t.Errorf("a turn2: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		if _, err := h.Send(context.Background(), "b", "turn1", SendOptions{}); err != nil {
			t.Errorf("b turn1: %v", err)
		}
	}()
	wg.Wait()

	if fake.overlapFound.Load() {
		t.Fatalf("same bot executed concurrently; expected strict per-bot serialization")
	}
	if fake.maxConcurrent.Load() < 2 {
		t.Fatalf("expected different bots to run concurrently, maxConcurrent=%d", fake.maxConcurrent.Load())
	}

	recA, ok := store.Get("a")
	if !ok || recA.SessionID != "ses_a" || recA.TurnCount != 2 {
		t.Fatalf("unexpected session record for a: %+v (ok=%v)", recA, ok)
	}

	// Cross-bot messaging
	askRes, err := h.MessageBot(context.Background(), "a", "b", "please summarize", 0)
	if err != nil {
		t.Fatalf("MessageBot failed: %v", err)
	}
	if askRes.SessionID != "ses_b" {
		t.Fatalf("expected forwarded turn to use ses_b, got %q", askRes.SessionID)
	}

	// Verify both timelines recorded collaboration
	msgsA, _ := h.Messages("a", 50)
	hasOut := false
	for _, m := range msgsA {
		if m.Role == "bot_out" && m.To == "bot:b" {
			hasOut = true
		}
	}
	if !hasOut {
		t.Fatalf("expected bot_out message in sender timeline")
	}

	// Verify hop limit blocks infinite loop
	if _, err := h.MessageBot(context.Background(), "a", "b", "loop", MaxBotHopDepth); err == nil || !strings.Contains(err.Error(), "hop limit") {
		t.Fatalf("expected hop limit error, got %v", err)
	}

	// Dynamic CreateBot
	created, err := h.CreateBot(CreateBotRequest{
		ID:           "writer",
		Harness:      "fake",
		Name:         "Writer Bot",
		Description:  "Writes docs",
		Instructions: "# Writer\nWrite clearly.",
	})
	if err != nil {
		t.Fatalf("CreateBot failed: %v", err)
	}
	if created.ID != "writer" {
		t.Fatalf("unexpected created bot: %+v", created)
	}
	detail, err := h.GetBotDetail("writer")
	if err != nil || !strings.Contains(detail.Instructions, "Write clearly.") {
		t.Fatalf("GetBotDetail failed: %+v, err=%v", detail, err)
	}

	// Reset session
	if _, err := h.HandleInput(context.Background(), "a", "/reset", SendOptions{}); err != nil {
		t.Fatalf("/reset failed: %v", err)
	}
	if _, ok := store.Get("a"); ok {
		t.Fatalf("expected session a to be cleared after /reset")
	}
}

// failOnceHarness fails its first turn after opencode already created a session.
type failOnceHarness struct {
	calls     atomic.Int32
	gotSecond string
}

func (f *failOnceHarness) Kind() string { return "failonce" }

func (f *failOnceHarness) Label() string { return "FailOnce" }

func (f *failOnceHarness) Models(context.Context) ([]string, error) { return nil, nil }

func (f *failOnceHarness) Close() {}

func (f *failOnceHarness) RunTurn(_ context.Context, opts harness.RunOptions) (*harness.TurnResult, error) {
	if f.calls.Add(1) == 1 {
		return &harness.TurnResult{BotID: opts.Bot.ID, SessionID: "ses_first"}, context.DeadlineExceeded
	}
	f.gotSecond = opts.SessionID
	return &harness.TurnResult{BotID: opts.Bot.ID, SessionID: opts.SessionID, Text: "ok"}, nil
}

func TestFailedTurnKeepsSession(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	store, _ := state.NewStore(filepath.Join(tmp, "sessions.json"))
	msgStore, _ := state.NewMessageStore(filepath.Join(tmp, "messages"))
	fake := &failOnceHarness{}
	reg := harness.NewRegistry()
	reg.Register(fake)
	cfg := &config.HubConfig{
		ProjectRoot: tmp,
		StateFile:   filepath.Join(tmp, "sessions.json"),
		MessagesDir: filepath.Join(tmp, "messages"),
		Bots:        []config.BotConfig{{ID: "a", Name: "A", Workspace: filepath.Join(tmp, "a"), Harness: "failonce"}},
	}
	h := New(cfg, store, msgStore, reg)
	defer h.Close()

	if _, err := h.Send(context.Background(), "a", "hi", SendOptions{}); err == nil {
		t.Fatal("expected first turn to fail")
	}
	if _, err := h.Send(context.Background(), "a", "again", SendOptions{}); err != nil {
		t.Fatalf("second turn: %v", err)
	}
	if fake.gotSecond != "ses_first" {
		t.Fatalf("second turn session = %q, want ses_first", fake.gotSecond)
	}
}

func TestRunTurnInjectsPebbleEnvAndMCP(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	store, err := state.NewStore(filepath.Join(tmp, "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	capH := &envCaptureHarness{}
	reg := harness.NewRegistry()
	reg.Register(capH)

	cfgPath := filepath.Join(tmp, "config", "bots.json")
	cfg := &config.HubConfig{
		ProjectRoot: tmp,
		ConfigPath:  cfgPath,
		SharedDir:   filepath.Join(tmp, "workspaces", "_shared"),
		StateFile:   filepath.Join(tmp, "sessions.json"),
		HTTP:        config.HTTPConfig{Host: "127.0.0.1", Port: 3789, APIToken: "tok-run"},
		Bots: []config.BotConfig{
			{ID: "alpha", Name: "Alpha", Workspace: filepath.Join(tmp, "workspaces", "alpha"), Harness: "fake"},
		},
	}
	h := New(cfg, store, nil, reg)
	defer h.Close()

	if _, err := h.Send(context.Background(), "alpha", "hello", SendOptions{}); err != nil {
		t.Fatalf("Send failed: %v", err)
	}

	capH.mu.Lock()
	opts := capH.lastOpts
	capH.mu.Unlock()

	tok := opts.ExtraEnv["PEBBLE_API_TOKEN"]
	if opts.ExtraEnv["PEBBLE_URL"] != "http://127.0.0.1:3789" ||
		opts.ExtraEnv["PEBBLE_BOT_ID"] != "alpha" ||
		opts.ExtraEnv["PEBBLE_CONFIG"] != cfgPath {
		t.Fatalf("unexpected ExtraEnv in RunTurn: %+v", opts.ExtraEnv)
	}
	if tok == "" || tok == "tok-run" || !strings.HasPrefix(tok, ScopedTokenPrefix) {
		t.Fatalf("expected hub-issued scoped token in ExtraEnv, got %q", tok)
	}
	if opts.MCPEnv["PEBBLE_API_TOKEN"] != tok {
		t.Fatalf("expected MCPEnv PEBBLE_API_TOKEN %q to match ExtraEnv %q", opts.MCPEnv["PEBBLE_API_TOKEN"], tok)
	}
	claims, ok := h.LookupScopedToken(tok)
	if !ok || claims.BotID != "alpha" || claims.Role != "" {
		t.Fatalf("unexpected scoped token claims: ok=%v claims=%+v", ok, claims)
	}
}

type cancelTestHarness struct {
	started    chan struct{}
	cancelErr  error
	mu         sync.Mutex
}

func (c *cancelTestHarness) Kind() string                          { return "fake" }
func (c *cancelTestHarness) Label() string                         { return "Fake" }
func (c *cancelTestHarness) Models(context.Context) ([]string, error) { return nil, nil }
func (c *cancelTestHarness) Close()                                {}
func (c *cancelTestHarness) RunTurn(ctx context.Context, opts harness.RunOptions) (*harness.TurnResult, error) {
	select {
	case c.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	c.mu.Lock()
	err := c.cancelErr
	c.mu.Unlock()
	if err != nil {
		return &harness.TurnResult{BotID: opts.Bot.ID, SessionID: "ses-cancel"}, err
	}
	return &harness.TurnResult{BotID: opts.Bot.ID, SessionID: "ses-cancel"}, ctx.Err()
}

func TestTurnCancelCausesDistinguishUserStopFromUnexpectedCancel(t *testing.T) {
	tmp := t.TempDir()
	store, err := state.NewStore(filepath.Join(tmp, "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ch := &cancelTestHarness{started: make(chan struct{}, 4)}
	reg := harness.NewRegistry()
	reg.Register(ch)
	cfg := &config.HubConfig{
		ProjectRoot: tmp,
		SharedDir:   filepath.Join(tmp, "workspaces", "_shared"),
		StateFile:   filepath.Join(tmp, "sessions.json"),
		Bots: []config.BotConfig{
			{ID: "a", Name: "A", Workspace: filepath.Join(tmp, "workspaces", "a"), Harness: "fake"},
		},
	}
	h := New(cfg, store, nil, reg)
	defer h.Close()

	// 1. Explicit Interrupt writes "Stopped" without an error card.
	done1 := make(chan error, 1)
	go func() {
		_, err := h.Send(context.Background(), "a", "turn-user-stop", SendOptions{Source: "web"})
		done1 <- err
	}()
	<-ch.started
	if ok, err := h.Interrupt("a"); err != nil || !ok {
		t.Fatalf("Interrupt failed: ok=%v err=%v", ok, err)
	}
	if err := <-done1; err == nil {
		t.Fatal("expected error after Interrupt")
	}
	msgs, _ := h.Messages("a", 10)
	if len(msgs) == 0 || msgs[len(msgs)-1].From != "system" || msgs[len(msgs)-1].Text != "Stopped" {
		t.Fatalf("expected final message to be Stopped system note, got %+v", msgs)
	}
	for _, m := range msgs {
		if m.From == "error" {
			t.Fatalf("unexpected error card on clean manual Stop: %+v", msgs)
		}
	}

	// 2. Explicit Interrupt while runner captured an upstream error records both error and Stopped.
	ch.mu.Lock()
	ch.cancelErr = &harness.InterruptedAfterError{Cause: `pi interrupted after error for bot "a": HTTP 429 rate limit`}
	ch.mu.Unlock()
	done2 := make(chan error, 1)
	go func() {
		_, err := h.Send(context.Background(), "a", "turn-stop-after-err", SendOptions{Source: "web"})
		done2 <- err
	}()
	<-ch.started
	if ok, err := h.Interrupt("a"); err != nil || !ok {
		t.Fatalf("Interrupt 2 failed: ok=%v err=%v", ok, err)
	}
	<-done2
	msgs, _ = h.Messages("a", 20)
	var sawRetryErr, sawStopped bool
	for _, m := range msgs[len(msgs)-2:] {
		if m.From == "error" && strings.Contains(m.Text, "HTTP 429 rate limit") {
			sawRetryErr = true
		}
		if m.From == "system" && m.Text == "Stopped" {
			sawStopped = true
		}
	}
	if !sawRetryErr || !sawStopped {
		t.Fatalf("expected both upstream error and Stopped, got %+v", msgs[len(msgs)-2:])
	}

	// 3. Unexpected caller context cancel (not Interrupt) records an error card instead of silent Stopped.
	ch.mu.Lock()
	ch.cancelErr = nil
	ch.mu.Unlock()
	callerCtx, callerCancel := context.WithCancelCause(context.Background())
	done3 := make(chan error, 1)
	go func() {
		_, err := h.Send(callerCtx, "a", "turn-external-cancel", SendOptions{Source: "web"})
		done3 <- err
	}()
	<-ch.started
	callerCancel(errors.New("caller connection dropped"))
	<-done3
	// Wait for executeTurn to finish persisting its error message after Send unblocked on callerCtx.Done().
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		msgs, _ = h.Messages("a", 30)
		last := msgs[len(msgs)-1]
		if last.From == "error" && strings.Contains(last.Text, "caller connection dropped") {
			return
		}
		if last.From == "system" && last.Text == "Stopped" && last.Turn == 3 {
			t.Fatalf("unexpected silent Stopped on non-user cancellation: %+v", last)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected error message with cancel cause, got %+v", msgs)
}

type emptyTurnHarness struct{}

func (emptyTurnHarness) Kind() string                          { return "fake" }
func (emptyTurnHarness) Label() string                         { return "Fake" }
func (emptyTurnHarness) Models(context.Context) ([]string, error) { return nil, nil }
func (emptyTurnHarness) Close()                                {}
func (emptyTurnHarness) RunTurn(_ context.Context, opts harness.RunOptions) (*harness.TurnResult, error) {
	return &harness.TurnResult{BotID: opts.Bot.ID, SessionID: "ses-empty", Text: ""}, nil
}

func TestEmptyDirectTurnRecordsNoResponseSystemNote(t *testing.T) {
	tmp := t.TempDir()
	store, err := state.NewStore(filepath.Join(tmp, "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	reg := harness.NewRegistry()
	reg.Register(emptyTurnHarness{})
	cfg := &config.HubConfig{
		ProjectRoot: tmp,
		SharedDir:   filepath.Join(tmp, "workspaces", "_shared"),
		StateFile:   filepath.Join(tmp, "sessions.json"),
		Bots: []config.BotConfig{
			{ID: "a", Name: "A", Workspace: filepath.Join(tmp, "workspaces", "a"), Harness: "fake"},
		},
	}
	h := New(cfg, store, nil, reg)
	defer h.Close()

	// 1. Direct user turn with empty output & no send_message writes a system notice instead of silent drop.
	if _, err := h.Send(context.Background(), "a", "hello", SendOptions{Source: "web"}); err != nil {
		t.Fatalf("direct Send failed: %v", err)
	}
	msgs, _ := h.Messages("a", 10)
	if len(msgs) != 2 || msgs[1].Role != "system" || msgs[1].From != "system" || msgs[1].Text != "No response returned." {
		t.Fatalf("expected user + No response returned system note, got %+v", msgs)
	}

	// 2. Background webhook turn with empty output remains silent (no extra system note).
	if _, err := h.Send(context.Background(), "a", "bg event", SendOptions{Source: "webhook"}); err != nil {
		t.Fatalf("webhook Send failed: %v", err)
	}
	msgs, _ = h.Messages("a", 10)
	if len(msgs) != 3 || msgs[2].Role != "user" {
		t.Fatalf("expected webhook empty turn to stay silent, got %+v", msgs)
	}
}
