package hub

import (
	"bot-hub/internal/config"
	"bot-hub/internal/harness"
	"bot-hub/internal/state"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func initRippleTestGitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@local",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@local",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("line1\nline2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "base.txt")
	run("commit", "--no-verify", "-m", "chore: init")
}

func waitCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestRippleBoardWakeupWaitingAndClose(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	var coordWoken bool

	th := &taskTestHarness{
		kind: "ripplefake",
		fn: func(ctx context.Context, opts harness.RunOptions) (*harness.TurnResult, error) {
			alias := opts.ExtraEnv["PEBBLE_RIPPLE_ALIAS"]
			mu.Lock()
			if alias == "" {
				coordWoken = true
				calls = append(calls, "coordinator:"+firstLineSummary(opts.Prompt, 40))
			} else {
				calls = append(calls, alias+":"+opts.SessionID)
			}
			mu.Unlock()
			if alias == "parser" {
				return &harness.TurnResult{
					BotID:     opts.Bot.ID,
					SessionID: "rt_parser_1",
					Text:      "@verifier parser implementation ready",
					Usage:     harness.Usage{CostUSD: 0.01},
				}, nil
			}
			if alias == "verifier" {
				return &harness.TurnResult{
					BotID:     opts.Bot.ID,
					SessionID: "rt_verifier_1",
					Text:      "@coordinator verified parser cleanly",
					Usage:     harness.Usage{CostUSD: 0.02},
				}, nil
			}
			return &harness.TurnResult{BotID: opts.Bot.ID, SessionID: "rt_coord", Text: "ok"}, nil
		},
	}

	h, _ := newTaskTestHub(t, th, nil)
	ctx := context.Background()

	r, err := h.CreateRipple(ctx, RippleCreateRequest{
		BotID: "ops",
		Title: "Parser Upgrade",
		Goal:  "Implement parser and verify",
	})
	if err != nil {
		t.Fatalf("CreateRipple: %v", err)
	}
	if r.Status != state.RippleStatusActive {
		t.Fatalf("expected active ripple, got %s", r.Status)
	}

	// Verify stage jump card was posted.
	msgs, _ := h.Messages("ops", 10)
	foundStage := false
	for _, m := range msgs {
		if m.Stage != nil && m.Stage.Kind == "ripple" && m.Stage.RippleID == r.ID {
			foundStage = true
		}
	}
	if !foundStage {
		t.Fatalf("expected ripple Stage jump card in bot timeline")
	}

	// Add verifier first (it finishes initial turn and goes to waiting), then parser (which auto-posts @verifier -> wakes verifier -> wakes coordinator).
	vMembers, err := h.AddRippleMembers(ctx, r.ID, RippleAddMembersRequest{
		Alias: "verifier",
		Role:  state.TaskRoleVerifier,
		Brief: "Stand by to verify parser work.",
	})
	if err != nil || len(vMembers) != 1 {
		t.Fatalf("AddRippleMembers verifier: %v len=%d", err, len(vMembers))
	}
	waitCondition(t, 3*time.Second, "verifier waiting", func() bool {
		tk, err := h.GetTask(vMembers[0].ID)
		return err == nil && tk.Status == state.TaskStatusWaiting
	})

	pMembers, err := h.AddRippleMembers(ctx, r.ID, RippleAddMembersRequest{
		Alias: "parser",
		Role:  state.TaskRoleWorker,
		Brief: "Build parser and notify @verifier.",
	})
	if err != nil || len(pMembers) != 1 {
		t.Fatalf("AddRippleMembers parser: %v len=%d", err, len(pMembers))
	}

	waitCondition(t, 4*time.Second, "verifier woken and coordinator notified", func() bool {
		mu.Lock()
		defer mu.Unlock()
		vTurns := 0
		for _, c := range calls {
			if strings.HasPrefix(c, "verifier:") {
				vTurns++
			}
		}
		return vTurns >= 2 && coordWoken
	})

	// Ensure verifier reused its runtimeSessionId across waiting -> wakeup.
	mu.Lock()
	reused := false
	for _, c := range calls {
		if c == "verifier:rt_verifier_1" {
			reused = true
		}
	}
	mu.Unlock()
	if !reused {
		t.Fatalf("expected verifier to reuse runtimeSessionId rt_verifier_1, calls=%v", calls)
	}

	// Check mentions candidate list exposes active members.
	mentions, err := h.ListBotMentions(ctx, "ops", "ver", 10)
	if err != nil {
		t.Fatalf("ListBotMentions: %v", err)
	}
	hasVerifierMention := false
	for _, mc := range mentions {
		if mc.Kind == "member" && mc.Value == "verifier" {
			hasVerifierMention = true
		}
	}
	if !hasVerifierMention {
		t.Fatalf("expected active ripple member @verifier in mentions, got %+v", mentions)
	}

	// Close ripple and ensure waiting members transition to completed.
	closedStatus := state.RippleStatusCompleted
	closed, err := h.UpdateRipple(ctx, r.ID, RippleUpdateRequest{
		Status:  &closedStatus,
		Summary: "All verified and done.",
	})
	if err != nil {
		t.Fatalf("UpdateRipple close: %v", err)
	}
	if closed.Status != state.RippleStatusCompleted || closed.RetiredCount != 2 {
		t.Fatalf("unexpected closed ripple state: %+v", closed)
	}
}

func TestRippleQuotaPauseAndCrossHarnessModelSwitch(t *testing.T) {
	var failFirst sync.Once
	var secondHarnessUsed bool
	var secondPrompt string
	var mu sync.Mutex

	h1 := &taskTestHarness{
		kind: "primary",
		fn: func(ctx context.Context, opts harness.RunOptions) (*harness.TurnResult, error) {
			if opts.ExtraEnv["PEBBLE_RIPPLE_ALIAS"] == "builder" {
				var hitQuota bool
				failFirst.Do(func() { hitQuota = true })
				if hitQuota {
					return nil, errors.New("HTTP 429 resource_exhausted: quota limit reached")
				}
			}
			return &harness.TurnResult{BotID: opts.Bot.ID, SessionID: "s_main", Text: "ok"}, nil
		},
	}
	h2 := &taskTestHarness{
		kind: "backup",
		fn: func(ctx context.Context, opts harness.RunOptions) (*harness.TurnResult, error) {
			mu.Lock()
			secondHarnessUsed = true
			secondPrompt = opts.Prompt
			mu.Unlock()
			return &harness.TurnResult{BotID: opts.Bot.ID, SessionID: "s_backup_1", Text: "@coordinator resumed on backup harness"}, nil
		},
	}

	h, _ := newTaskTestHub(t, h1, nil)
	h.registry.Register(h2)
	ctx := context.Background()

	r, err := h.CreateRipple(ctx, RippleCreateRequest{BotID: "ops", Title: "Failover", Goal: "Test quota pause"})
	if err != nil {
		t.Fatal(err)
	}
	members, err := h.AddRippleMembers(ctx, r.ID, RippleAddMembersRequest{
		Alias: "builder",
		Brief: "Build module A",
	})
	if err != nil {
		t.Fatal(err)
	}

	waitCondition(t, 3*time.Second, "builder paused_quota", func() bool {
		tk, err := h.GetTask(members[0].ID)
		return err == nil && tk.Status == state.TaskStatusPausedQuota
	})

	switched, err := h.SwitchRippleMemberModel(ctx, r.ID, "builder", RippleModelSwitchRequest{
		Harness: "backup",
		Model:   "backup-pro",
		Reason:  "quota failover",
	})
	if err != nil {
		t.Fatalf("SwitchRippleMemberModel: %v", err)
	}
	if switched.Harness != "backup" || switched.Model != "backup-pro" {
		t.Fatalf("unexpected switched member: %+v", switched)
	}

	waitCondition(t, 3*time.Second, "backup harness resumed", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return secondHarnessUsed
	})
	mu.Lock()
	gotPrompt := secondPrompt
	mu.Unlock()
	if !strings.Contains(gotPrompt, "Continued on harness backup") {
		t.Fatalf("expected cross-harness handoff brief in prompt, got: %s", gotPrompt)
	}
}

func TestRippleWorktreeDirtyInheritLandConflictAndRetireGuard(t *testing.T) {
	var repoDir string
	th := &taskTestHarness{
		kind: "wtfake",
		fn: func(ctx context.Context, opts harness.RunOptions) (*harness.TurnResult, error) {
			alias := opts.ExtraEnv["PEBBLE_RIPPLE_ALIAS"]
			if alias == "editor" {
				// Verify uncommitted dirty file from main workspace was inherited into worktree.
				dirtyBytes, err := os.ReadFile(filepath.Join(opts.Bot.Workspace, "dirty.txt"))
				if err != nil || string(dirtyBytes) != "uncommitted-before-spawn\n" {
					return nil, errors.New("dirty file not inherited into worktree")
				}
				// Make worker's own incremental change.
				if err := os.WriteFile(filepath.Join(opts.Bot.Workspace, "feature.txt"), []byte("hello from worker\n"), 0o644); err != nil {
					return nil, err
				}
				return &harness.TurnResult{BotID: opts.Bot.ID, SessionID: "wt_s1", Text: "wrote feature.txt"}, nil
			}
			return &harness.TurnResult{BotID: opts.Bot.ID, SessionID: "wt_main", Text: "ok"}, nil
		},
	}

	h, _ := newTaskTestHub(t, th, func(cfg *config.HubConfig) {
		repoDir = cfg.Bots[0].Workspace
	})
	initRippleTestGitRepo(t, repoDir)
	// Create an uncommitted untracked file in main workspace before spawning worktree worker.
	if err := os.WriteFile(filepath.Join(repoDir, "dirty.txt"), []byte("uncommitted-before-spawn\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	r, err := h.CreateRipple(ctx, RippleCreateRequest{BotID: "ops", Title: "WT Test", Goal: "Test dirty worktree + land"})
	if err != nil {
		t.Fatal(err)
	}
	members, err := h.AddRippleMembers(ctx, r.ID, RippleAddMembersRequest{
		Alias:     "editor",
		Role:      state.TaskRoleWorker,
		Isolation: state.TaskIsolationWorktree,
		Brief:     "Create feature.txt",
	})
	if err != nil {
		t.Fatalf("AddRippleMembers: %v", err)
	}
	waitCondition(t, 4*time.Second, "editor waiting", func() bool {
		tk, err := h.GetTask(members[0].ID)
		return err == nil && tk.Status == state.TaskStatusWaiting
	})

	// Diff should ONLY show feature.txt, NOT dirty.txt!
	diff, err := h.GetTaskDiff(ctx, members[0].ID)
	if err != nil {
		t.Fatalf("GetTaskDiff: %v", err)
	}
	if len(diff.Files) != 1 || diff.Files[0].Path != "feature.txt" {
		t.Fatalf("expected only feature.txt in worker incremental diff, got %+v", diff.Files)
	}

	// Retire without force must refuse while unlanded changes exist.
	if _, err := h.RetireRippleMember(ctx, r.ID, "editor", false); err == nil {
		t.Fatalf("expected retire guard to block unlanded worktree edits")
	}

	// Land cleanly into main workspace and remove worktree.
	landRes, err := h.LandRippleMember(ctx, r.ID, "editor", true)
	if err != nil {
		t.Fatalf("LandRippleMember: %v", err)
	}
	if !landRes.Landed || !landRes.RemovedWorktree || len(landRes.AppliedFiles) != 1 || landRes.AppliedFiles[0] != "feature.txt" {
		t.Fatalf("unexpected land result: %+v", landRes)
	}
	gotFeature, err := os.ReadFile(filepath.Join(repoDir, "feature.txt"))
	if err != nil || string(gotFeature) != "hello from worker\n" {
		t.Fatalf("expected feature.txt landed into main repo, got %q err=%v", string(gotFeature), err)
	}

	// Now retire succeeds cleanly.
	retired, err := h.RetireRippleMember(ctx, r.ID, "editor", false)
	if err != nil || retired.Status != state.TaskStatusCompleted {
		t.Fatalf("expected clean retire after land, got %+v err=%v", retired, err)
	}
}

func TestRippleWatchdogAndSlashCommand(t *testing.T) {
	var coordPrompts []string
	var mu sync.Mutex
	th := &taskTestHarness{
		kind: "cmdfake",
		fn: func(ctx context.Context, opts harness.RunOptions) (*harness.TurnResult, error) {
			mu.Lock()
			if opts.ExtraEnv["PEBBLE_TASK_ID"] == "" {
				coordPrompts = append(coordPrompts, opts.Prompt)
			}
			mu.Unlock()
			return &harness.TurnResult{BotID: opts.Bot.ID, SessionID: "s_cmd", Text: "ack"}, nil
		},
	}

	h, _ := newTaskTestHub(t, th, nil)
	ctx := context.Background()

	// /ripple <goal> starts a Ripple and wraps coordinator directive.
	if _, err := h.HandleInput(ctx, "ops", "/ripple Refactor auth and billing in parallel", SendOptions{}); err != nil {
		t.Fatalf("HandleInput /ripple: %v", err)
	}
	ripples, err := h.ListRipples("ops", state.RippleListFilter{Status: state.RippleStatusActive})
	if err != nil || len(ripples) != 1 {
		t.Fatalf("expected 1 active ripple from /ripple, got %d err=%v", len(ripples), err)
	}
	mu.Lock()
	if len(coordPrompts) == 0 || !strings.Contains(coordPrompts[0], "Ripple Coordinator Mode Active") {
		t.Fatalf("expected coordinator directive in prompt, got %v", coordPrompts)
	}
	mu.Unlock()

	// Spawn a sharded group (@fix-1, @fix-2) and verify deterministic watchdog nudge when stalled.
	members, err := h.AddRippleMembers(ctx, ripples[0].ID, RippleAddMembersRequest{
		Alias: "fix",
		Brief: "Fix package tests",
		Tasks: []string{"pkg/auth", "pkg/billing"},
	})
	if err != nil || len(members) != 2 || members[0].Alias != "fix-1" || members[1].Alias != "fix-2" {
		t.Fatalf("unexpected sharded group: %+v err=%v", members, err)
	}
	waitCondition(t, 3*time.Second, "group waiting", func() bool {
		t1, _ := h.GetTask(members[0].ID)
		t2, _ := h.GetTask(members[1].ID)
		return t1 != nil && t2 != nil && t1.Status == state.TaskStatusWaiting && t2.Status == state.TaskStatusWaiting
	})

	// Advance clock past stallTimeoutSec and invoke watchdog directly.
	future := time.Now().UTC().Add(5 * time.Minute)
	h.nowFunc = func() time.Time { return future }
	h.checkStalledRipples()

	posts, _ := h.ListRipplePosts(ripples[0].ID, state.RipplePostFilter{})
	foundWatchdog := false
	for _, p := range posts {
		if p.AuthorKind == state.RippleAuthorSystem && strings.Contains(p.Body, "Watchdog notice") {
			foundWatchdog = true
		}
	}
	if !foundWatchdog {
		t.Fatalf("expected deterministic watchdog notice on board, posts=%+v", posts)
	}
}
