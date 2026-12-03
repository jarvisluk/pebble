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
	waitCondition(t, 3*time.Second, "group waiting and coordinator idle", func() bool {
		t1, _ := h.GetTask(members[0].ID)
		t2, _ := h.GetTask(members[1].ID)
		h.lanesMu.RLock()
		lane := h.lanes["ops"]
		h.lanesMu.RUnlock()
		coordIdle := lane == nil || (!lane.busy.Load() && lane.queued.Load() == 0)
		return t1 != nil && t2 != nil && t1.Status == state.TaskStatusWaiting && t2.Status == state.TaskStatusWaiting && coordIdle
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

func TestRippleLastReadSeqPostConsumptionAndRapidMentionCoalescing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var (
		mu              sync.Mutex
		verifierPrompts []string
		failNext        bool
		blockTurn       bool
		turnEntered     chan struct{}
		releaseTurn     chan struct{}
	)

	primary := &taskTestHarness{
		kind: "rcursorprimary",
		fn: func(_ context.Context, opts harness.RunOptions) (*harness.TurnResult, error) {
			if opts.ExtraEnv["PEBBLE_RIPPLE_ALIAS"] == "verifier" {
				mu.Lock()
				verifierPrompts = append(verifierPrompts, opts.Prompt)
				shouldFail := failNext
				failNext = false
				shouldBlock := blockTurn
				blockTurn = false
				entered := turnEntered
				release := releaseTurn
				mu.Unlock()
				if shouldFail {
					return nil, errors.New("HTTP 429 quota limit reached")
				}
				if shouldBlock {
					close(entered)
					<-release
				}
				return &harness.TurnResult{BotID: opts.Bot.ID, SessionID: "v_primary_1", Text: ""}, nil
			}
			return &harness.TurnResult{BotID: opts.Bot.ID, SessionID: "coord_1", Text: "ok"}, nil
		},
	}
	backup := &taskTestHarness{
		kind: "rcursorbackup",
		fn: func(_ context.Context, opts harness.RunOptions) (*harness.TurnResult, error) {
			if opts.ExtraEnv["PEBBLE_RIPPLE_ALIAS"] == "verifier" {
				mu.Lock()
				verifierPrompts = append(verifierPrompts, opts.Prompt)
				mu.Unlock()
				return &harness.TurnResult{BotID: opts.Bot.ID, SessionID: "v_backup_1", Text: ""}, nil
			}
			return &harness.TurnResult{BotID: opts.Bot.ID, SessionID: "coord_2", Text: "ok"}, nil
		},
	}

	h, store := newTaskTestHub(t, primary, nil)
	h.registry.Register(backup)

	r, err := h.CreateRipple(ctx, RippleCreateRequest{BotID: "ops", Title: "Cursor Durability", Goal: "No swallowed mentions"})
	if err != nil {
		t.Fatal(err)
	}
	members, err := h.AddRippleMembers(ctx, r.ID, RippleAddMembersRequest{
		Alias: "verifier",
		Role:  state.TaskRoleVerifier,
		Brief: "Verify work",
	})
	if err != nil {
		t.Fatal(err)
	}
	verifierID := members[0].ID
	waitCondition(t, 4*time.Second, "verifier initial waiting", func() bool {
		tk, gerr := h.GetTask(verifierID)
		return gerr == nil && tk.Status == state.TaskStatusWaiting
	})
	initialTk, _ := h.GetTask(verifierID)
	initialCursor := initialTk.LastReadSeq

	// 1. Trigger a mention whose worker turn hits quota error: LastReadSeq MUST NOT advance!
	mu.Lock()
	failNext = true
	mu.Unlock()
	p1, err := h.PostRippleBoard(ctx, r.ID, RipplePostRequest{
		AuthorKind:  state.RippleAuthorUser,
		AuthorAlias: "user",
		Body:        "@verifier please inspect patch one",
	})
	if err != nil {
		t.Fatal(err)
	}
	waitCondition(t, 4*time.Second, "verifier paused_quota", func() bool {
		tk, gerr := h.GetTask(verifierID)
		return gerr == nil && tk.Status == state.TaskStatusPausedQuota
	})
	pausedTk, _ := h.GetTask(verifierID)
	if pausedTk.LastReadSeq != initialCursor {
		t.Fatalf("LastReadSeq must NOT advance on failed/paused wakeup: got %d, want %d (post seq=%d)", pausedTk.LastReadSeq, initialCursor, p1.Seq)
	}
	pendAfterFail, _ := store.ListPendingDeliveries(state.DeliveryTargetTask, verifierID, 20)
	if len(pendAfterFail) != 1 || pendAfterFail[0].BoardSeq != p1.Seq {
		t.Fatalf("expected unconsumed ripple delivery preserved in pending, got %+v", pendAfterFail)
	}

	// Post a second mention while verifier is paused_quota.
	p2, err := h.PostRippleBoard(ctx, r.ID, RipplePostRequest{
		AuthorKind:  state.RippleAuthorUser,
		AuthorAlias: "user",
		Body:        "@verifier also inspect patch two",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Switch to backup harness -> resumes and consumes BOTH p1 and p2 in ONE coalesced digest!
	if _, err := h.SwitchRippleMemberModel(ctx, r.ID, "verifier", RippleModelSwitchRequest{
		Harness: "rcursorbackup",
		Model:   "backup-1",
	}); err != nil {
		t.Fatalf("SwitchRippleMemberModel: %v", err)
	}
	waitCondition(t, 4*time.Second, "verifier waiting after backup consumption", func() bool {
		tk, gerr := h.GetTask(verifierID)
		return gerr == nil && tk.Status == state.TaskStatusWaiting && tk.LastReadSeq == p2.Seq
	})
	if pendNow, _ := store.ListPendingDeliveries(state.DeliveryTargetTask, verifierID, 10); len(pendNow) != 0 {
		t.Fatalf("expected 0 pending deliveries after consumption, got %+v", pendNow)
	}
	mu.Lock()
	recoveredPrompt := verifierPrompts[len(verifierPrompts)-1]
	mu.Unlock()
	if !strings.Contains(recoveredPrompt, "please inspect patch one") || !strings.Contains(recoveredPrompt, "also inspect patch two") {
		t.Fatalf("expected coalesced unread digest containing both posts, got:\n%s", recoveredPrompt)
	}

	// 2. Rapid @mention storm while verifier is actively running coalesces into ONE next turn with zero dropped posts.
	// Switch back to primary (which supports our blockTurn hook).
	resumeFalse := false
	if _, err := h.SwitchRippleMemberModel(ctx, r.ID, "verifier", RippleModelSwitchRequest{
		Harness: "rcursorprimary",
		Model:   "primary-1",
		Resume:  &resumeFalse,
	}); err != nil {
		t.Fatalf("SwitchRippleMemberModel back to primary: %v", err)
	}
	turnEntered = make(chan struct{})
	releaseTurn = make(chan struct{})
	mu.Lock()
	blockTurn = true
	promptsBeforeStorm := len(verifierPrompts)
	mu.Unlock()

	pBlock, err := h.PostRippleBoard(ctx, r.ID, RipplePostRequest{
		AuthorKind:  state.RippleAuthorUser,
		AuthorAlias: "user",
		Body:        "@verifier start blocking turn",
	})
	if err != nil {
		t.Fatal(err)
	}
	<-turnEntered

	// Fire 3 rapid posts (including an intermediate general post) while verifier is busy.
	pStorm1, err := h.PostRippleBoard(ctx, r.ID, RipplePostRequest{
		AuthorKind:  state.RippleAuthorUser,
		AuthorAlias: "user",
		Body:        "@verifier storm item one",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.PostRippleBoard(ctx, r.ID, RipplePostRequest{
		AuthorKind:  state.RippleAuthorUser,
		AuthorAlias: "user",
		Body:        "intermediate context note",
		SuppressWake: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	pStorm2, err := h.PostRippleBoard(ctx, r.ID, RipplePostRequest{
		AuthorKind:  state.RippleAuthorUser,
		AuthorAlias: "user",
		Body:        "@verifier storm item two",
	})
	if err != nil {
		t.Fatal(err)
	}
	pStorm3, err := h.PostRippleBoard(ctx, r.ID, RipplePostRequest{
		AuthorKind:  state.RippleAuthorUser,
		AuthorAlias: "user",
		Body:        "@verifier storm item three",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = pBlock
	_ = pStorm1
	_ = pStorm2

	// While blocked turn is running, LastReadSeq must NOT yet have advanced to pStorm3.
	midTk, _ := h.GetTask(verifierID)
	if midTk.LastReadSeq >= pStorm3.Seq {
		t.Fatalf("LastReadSeq prematurely advanced to %d before consumption of %d", midTk.LastReadSeq, pStorm3.Seq)
	}

	close(releaseTurn)
	waitCondition(t, 4*time.Second, "verifier consumed coalesced storm", func() bool {
		tk, gerr := h.GetTask(verifierID)
		return gerr == nil && tk.Status == state.TaskStatusWaiting && tk.LastReadSeq == pStorm3.Seq
	})

	mu.Lock()
	stormPrompts := append([]string(nil), verifierPrompts[promptsBeforeStorm:]...)
	mu.Unlock()
	// Expect exactly 2 turns: 1 for pBlock + 1 single coalesced turn for pStorm1/intermediate/pStorm2/pStorm3.
	if len(stormPrompts) != 2 {
		t.Fatalf("expected 2 turns (1 blocked + 1 coalesced storm), got %d", len(stormPrompts))
	}
	coalesced := stormPrompts[1]
	for _, want := range []string{"storm item one", "intermediate context note", "storm item two", "storm item three"} {
		if !strings.Contains(coalesced, want) {
			t.Fatalf("expected coalesced digest to include %q, got:\n%s", want, coalesced)
		}
		if strings.Count(coalesced, want) != 1 {
			t.Fatalf("expected %q exactly once (deduplicated), got %d in:\n%s", want, strings.Count(coalesced, want), coalesced)
		}
	}

	// 3. wakeRippleCoordinator must NOT advance CoordinatorReadSeq when SendAsync fails.
	beforeCoord, _ := h.GetRipple(r.ID)
	bogusRipple := *beforeCoord
	bogusRipple.BotID = "missing-bot"
	h.wakeRippleCoordinator(bogusRipple, *pStorm3)
	afterFailedCoord, _ := h.GetRipple(r.ID)
	if afterFailedCoord.CoordinatorReadSeq != beforeCoord.CoordinatorReadSeq {
		t.Fatalf("CoordinatorReadSeq advanced despite failed SendAsync: before=%d after=%d", beforeCoord.CoordinatorReadSeq, afterFailedCoord.CoordinatorReadSeq)
	}
}

func TestRippleCrossHarnessRoundTripResumesOriginalSessionWithDelta(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	type rec struct {
		harness   string
		sessionID string
		prompt    string
	}
	var (
		mu    sync.Mutex
		calls []rec
	)
	hA := &taskTestHarness{
		kind: "rha",
		fn: func(_ context.Context, opts harness.RunOptions) (*harness.TurnResult, error) {
			if opts.ExtraEnv["PEBBLE_RIPPLE_ALIAS"] == "coder" {
				mu.Lock()
				calls = append(calls, rec{harness: "rha", sessionID: opts.SessionID, prompt: opts.Prompt})
				mu.Unlock()
				return &harness.TurnResult{BotID: opts.Bot.ID, SessionID: "rt_rha_1", Text: "rha-done"}, nil
			}
			return &harness.TurnResult{BotID: opts.Bot.ID, SessionID: "coord_rha", Text: "ok"}, nil
		},
	}
	hB := &taskTestHarness{
		kind: "rhb",
		fn: func(_ context.Context, opts harness.RunOptions) (*harness.TurnResult, error) {
			if opts.ExtraEnv["PEBBLE_RIPPLE_ALIAS"] == "coder" {
				mu.Lock()
				calls = append(calls, rec{harness: "rhb", sessionID: opts.SessionID, prompt: opts.Prompt})
				mu.Unlock()
				return &harness.TurnResult{BotID: opts.Bot.ID, SessionID: "rt_rhb_1", Text: "rhb-fixed-tests"}, nil
			}
			return &harness.TurnResult{BotID: opts.Bot.ID, SessionID: "coord_rhb", Text: "ok"}, nil
		},
	}

	h, _ := newTaskTestHub(t, hA, nil)
	h.registry.Register(hB)

	r, err := h.CreateRipple(ctx, RippleCreateRequest{BotID: "ops", Title: "RoundTrip", Goal: "A->B->A"})
	if err != nil {
		t.Fatal(err)
	}
	members, err := h.AddRippleMembers(ctx, r.ID, RippleAddMembersRequest{
		Alias:   "coder",
		Harness: "rha",
		Model:   "a-pro",
		Brief:   "Initial implementation on A",
	})
	if err != nil {
		t.Fatal(err)
	}
	coderID := members[0].ID
	waitCondition(t, 4*time.Second, "coder waiting after turn 1 on A", func() bool {
		tk, gerr := h.GetTask(coderID)
		return gerr == nil && tk.Status == state.TaskStatusWaiting && tk.RuntimeSessionID == "rt_rha_1"
	})

	// Switch A -> B and wake on B.
	resumeFalse := false
	if _, err := h.SwitchRippleMemberModel(ctx, r.ID, "coder", RippleModelSwitchRequest{
		Harness: "rhb",
		Model:   "b-pro",
		Resume:  &resumeFalse,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.SendToTask(ctx, coderID, "fix failing unit tests on B"); err != nil {
		t.Fatal(err)
	}
	waitCondition(t, 4*time.Second, "coder waiting after turn 2 on B", func() bool {
		tk, gerr := h.GetTask(coderID)
		return gerr == nil && tk.Status == state.TaskStatusWaiting && tk.RuntimeSessionID == "rt_rhb_1"
	})

	// Switch B -> A: restores rt_rha_1 and resumes with delta handoff from B!
	switchedBack, err := h.SwitchRippleMemberModel(ctx, r.ID, "coder", RippleModelSwitchRequest{
		Harness: "rha",
		Model:   "a-pro",
		Resume:  &resumeFalse,
	})
	if err != nil || switchedBack.RuntimeSessionID != "rt_rha_1" {
		t.Fatalf("expected rt_rha_1 restored on switch back to A, got %+v err=%v", switchedBack, err)
	}
	if _, err := h.SendToTask(ctx, coderID, "wrap up on A"); err != nil {
		t.Fatal(err)
	}
	waitCondition(t, 4*time.Second, "coder waiting after turn 3 back on A", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(calls) >= 3
	})

	mu.Lock()
	c2, c3 := calls[1], calls[2]
	mu.Unlock()
	if c2.harness != "rhb" || c2.sessionID != "" || !strings.Contains(c2.prompt, "Continued on harness rhb") {
		t.Fatalf("unexpected Turn 2 on B: %+v", c2)
	}
	if c3.harness != "rha" || c3.sessionID != "rt_rha_1" {
		t.Fatalf("expected Turn 3 back on A to resume rt_rha_1, got %+v", c3)
	}
	if !strings.Contains(c3.prompt, "Delta turns since your last turn") || !strings.Contains(c3.prompt, "rhb-fixed-tests") {
		t.Fatalf("expected Turn 3 delta handoff with B's reply, got:\n%s", c3.prompt)
	}
}

func TestRipplePromptsUseCLIToolsNotNonCoreMCP(t *testing.T) {
	t.Parallel()
	th := &taskTestHarness{
		kind: "promptfake",
		fn: func(_ context.Context, opts harness.RunOptions) (*harness.TurnResult, error) {
			return &harness.TurnResult{BotID: opts.Bot.ID, Text: "ok"}, nil
		},
	}
	h, store := newTaskTestHub(t, th, nil)
	ctx := context.Background()
	r, err := h.CreateRipple(ctx, RippleCreateRequest{BotID: "ops", Title: "Prompt Check", Goal: "Verify toolset alignment"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := store.AppendRipplePost(state.RipplePost{
		RippleID:    r.ID,
		BotID:       "ops",
		AuthorKind:  state.RippleAuthorWorker,
		AuthorID:    "tsk_1",
		AuthorAlias: "worker",
		Mentions:    []string{"coordinator"},
		Kind:        state.RipplePostKindUpdate,
		Body:        "@coordinator status update",
	})
	if err != nil {
		t.Fatal(err)
	}

	prompts := map[string]string{
		"initial":     formatRippleMemberInitialPrompt(*r, "worker", state.TaskRoleWorker, "Do work", ""),
		"digest":      h.buildRippleUnreadDigest(*r, 0, p.Seq),
		"emptyDigest": h.buildRippleUnreadDigest(*r, p.Seq, p.Seq),
		"coordinator": buildCoordinatorDirectivePrompt(*r, "Ship feature"),
	}
	for name, text := range prompts {
		if strings.Contains(text, "`ripple_post`") || strings.Contains(text, "`ripple_read`") {
			t.Fatalf("prompt %s must not reference non-core MCP tool ripple_post/ripple_read:\n%s", name, text)
		}
		if !strings.Contains(text, "pebble ripple post") {
			t.Fatalf("prompt %s should instruct accurate CLI `pebble ripple post`, got:\n%s", name, text)
		}
	}
}
