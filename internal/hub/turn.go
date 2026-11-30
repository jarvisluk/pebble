package hub

import (
	"bot-hub/internal/cachewindow"
	"bot-hub/internal/config"
	"bot-hub/internal/harness"
	"bot-hub/internal/state"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type turnJob struct {
	ctx             context.Context
	prompt          string
	attachments     []harness.Attachment
	opts            SendOptions
	userMsgID       string
	queuedSessionID string
	respCh          chan turnResponse
}

type turnResponse struct {
	res *harness.TurnResult
	err error
}

type botLane struct {
	bot      config.BotConfig
	ch       chan turnJob
	busy     atomic.Bool
	queued   atomic.Int64
	stopCh   chan struct{}
	stopped  chan struct{}
	stopOnce sync.Once

	sessionGen atomic.Uint64

	turnSentCount   atomic.Int64
	turnMu          sync.Mutex
	activeSessionID string
	activeTurn      int
	turnLastMsgID   string

	rotateMu       sync.Mutex
	pendingRotate  bool
	pendingHandoff string

	cancelMu sync.Mutex
	cancel   context.CancelFunc // interrupts the running turn
}

func (l *botLane) stop() {
	l.stopOnce.Do(func() { close(l.stopCh) })
	<-l.stopped
}

func (h *Hub) startLaneLocked(bot config.BotConfig) {
	lane := &botLane{
		bot:     bot,
		ch:      make(chan turnJob, 64),
		stopCh:  make(chan struct{}),
		stopped: make(chan struct{}),
	}
	h.lanes[bot.ID] = lane
	h.order = append(h.order, bot.ID)
	go h.runLane(lane)
}

func (h *Hub) emitStatus(lane *botLane) {
	h.lanesMu.RLock()
	st := h.statusOfLocked(lane)
	h.lanesMu.RUnlock()
	h.broadcast(Event{
		Type:    "bot_status",
		BotID:   lane.bot.ID,
		Payload: st,
	})
}

func (h *Hub) runLane(lane *botLane) {
	defer close(lane.stopped)
	for {
		select {
		case <-lane.stopCh:
			return
		case job := <-lane.ch:
			lane.queued.Add(-1)
			lane.busy.Store(true)
			h.emitStatus(lane)
			ctx, cancel := context.WithCancel(job.ctx)
			lane.cancelMu.Lock()
			lane.cancel = cancel
			lane.cancelMu.Unlock()
			h.lanesMu.RLock()
			bot := lane.bot
			h.lanesMu.RUnlock()
			res, err := h.executeTurn(ctx, lane, bot, job.prompt, job.attachments, job.opts, job.userMsgID, job.queuedSessionID)
			lane.cancelMu.Lock()
			lane.cancel = nil
			lane.cancelMu.Unlock()
			cancel()
			lane.busy.Store(false)
			h.flushPendingReload(bot.Harness)
			h.emitStatus(lane)
			job.respCh <- turnResponse{res: res, err: err}
		}
	}
}

func (h *Hub) platformInstructionsPath() string {
	h.lanesMu.RLock()
	sharedDir := h.cfg.SharedDir
	h.lanesMu.RUnlock()
	if sharedDir == "" {
		return ""
	}
	return filepath.Join(sharedDir, config.PlatformInstructionsFilename)
}

func (h *Hub) buildTurnPrompt(bot config.BotConfig, prompt string, isFirstTurn bool, platPath string, pendingReceipts []state.RoutineRun, memorySnapshot string) string {
	return h.buildTurnPromptForSession(bot, prompt, isFirstTurn, "", platPath, pendingReceipts, nil, memorySnapshot)
}

func (h *Hub) buildTurnPromptWithTasks(bot config.BotConfig, prompt string, isFirstTurn bool, platPath string, pendingReceipts []state.RoutineRun, pendingTasks []state.BotTask, memorySnapshot string) string {
	return h.buildTurnPromptForSession(bot, prompt, isFirstTurn, "", platPath, pendingReceipts, pendingTasks, memorySnapshot)
}

func (h *Hub) buildTurnPromptForSession(bot config.BotConfig, prompt string, isFirstTurn bool, excludeMsgID string, platPath string, pendingReceipts []state.RoutineRun, pendingTasks []state.BotTask, memorySnapshot string) string {
	// Slash commands must stay at the start of the prompt so harnesses recognize them.
	if strings.HasPrefix(strings.TrimSpace(prompt), "/") {
		return prompt
	}
	var prefixParts []string
	if isFirstTurn {
		if strings.TrimSpace(memorySnapshot) != "" {
			prefixParts = append(prefixParts, strings.TrimSpace(memorySnapshot))
		}
		if h.store != nil {
			h.lanesMu.RLock()
			sc := bot.EffectiveSessionContext(h.cfg)
			h.lanesMu.RUnlock()

			recentLimit := sc.EffectiveRecentMessages()
			var recentMsgs []state.ChatMessage
			if recentLimit > 0 {
				recentMsgs = h.loadRecentSeedMessages(bot.ID, recentLimit, excludeMsgID)
			}

			if prev, ok := h.store.LatestArchivedSession(bot.ID); ok {
				details := []string{fmt.Sprintf("%d turns", prev.TurnCount), "status=" + prev.Status}
				if prev.LastError != "" {
					details = append(details, fmt.Sprintf("lastError=%q", firstLineSummary(prev.LastError, 120)))
				}
				if prev.HandoffNote != "" {
					details = append(details, fmt.Sprintf("handoff=%q", firstLineSummary(prev.HandoffNote, 120)))
				}
				if len(recentMsgs) > 0 {
					prefixParts = append(prefixParts, fmt.Sprintf(
						"[System Note: New session started. Previous session %s (%s) is archived. Recent messages are seeded below; use search_history to search older history. Use recall_session if you need prior context.]",
						prev.ID, strings.Join(details, ", "),
					))
					if block := formatRecentSeedMessages(recentMsgs, sc.EffectiveSeedMaxChars()); block != "" {
						prefixParts = append(prefixParts, block)
					}
				} else {
					prefixParts = append(prefixParts, fmt.Sprintf(
						"[System Note: New session started. Previous session %s (%s) is archived. Use search_history to search older history. Use recall_session if you need prior context.]",
						prev.ID, strings.Join(details, ", "),
					))
				}
			} else if len(recentMsgs) > 0 {
				prefixParts = append(prefixParts, "[System Note: Cross-host session handoff — fresh runtime session seeded with recent conversation. Search older history with search_history and expand sessions with recall_session.]")
				if block := formatRecentSeedMessages(recentMsgs, sc.EffectiveSeedMaxChars()); block != "" {
					prefixParts = append(prefixParts, block)
				}
			}
		}
		if bot.Harness == "dsh" && platPath != "" {
			if raw, err := os.ReadFile(platPath); err == nil && len(raw) > 0 {
				prefixParts = append(prefixParts, strings.TrimSpace(string(raw)))
			}
		}
	}
	if len(pendingReceipts) > 0 {
		prefixParts = append(prefixParts, formatRoutineReceiptsPrefix(pendingReceipts))
	}
	if len(pendingTasks) > 0 {
		prefixParts = append(prefixParts, formatTaskReceiptsPrefix(pendingTasks))
	}
	if len(prefixParts) == 0 {
		return prompt
	}
	return strings.Join(prefixParts, "\n\n") + "\n\n" + prompt
}

const seedMessageMaxRunes = 2500

func (h *Hub) loadRecentSeedMessages(botID string, limit int, excludeMsgID string) []state.ChatMessage {
	if h.store == nil || limit <= 0 {
		return nil
	}
	fetchLimit := limit
	if excludeMsgID != "" {
		fetchLimit = limit + 1
	}
	raw, err := h.store.RecentContextMessages(botID, fetchLimit)
	if err != nil || len(raw) == 0 {
		return nil
	}
	out := make([]state.ChatMessage, 0, len(raw))
	for _, m := range raw {
		if excludeMsgID != "" && m.ID == excludeMsgID {
			continue
		}
		out = append(out, m)
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

func formatSeedMessageLine(m state.ChatMessage) string {
	var ts string
	if parsed, ok := parseTimestamp(m.CreatedAt); ok {
		ts = parsed.In(time.Local).Format("01-02 15:04")
	}
	speaker := m.Role
	switch m.Role {
	case "bot_in":
		if m.From != "" {
			speaker = m.From
		}
	case "bot_out":
		if m.To != "" {
			speaker = "assistant->" + m.To
		}
	}
	toolsSuffix := ""
	if len(m.Tools) > 0 {
		toolsSuffix = " [tools: " + strings.Join(m.Tools, ", ") + "]"
	}
	text := truncateRunes(strings.TrimSpace(m.Text), seedMessageMaxRunes)
	if ts != "" {
		return fmt.Sprintf("- [%s] %s%s: %s", ts, speaker, toolsSuffix, text)
	}
	return fmt.Sprintf("- %s%s: %s", speaker, toolsSuffix, text)
}

func formatRecentSeedMessages(msgs []state.ChatMessage, maxChars int) string {
	block, _ := formatRecentSeedMessagesWithCount(msgs, maxChars)
	return block
}

func formatRecentSeedMessagesWithCount(msgs []state.ChatMessage, maxChars int) (string, int) {
	if len(msgs) == 0 {
		return "", 0
	}
	if maxChars <= 0 {
		maxChars = config.DefaultSessionSeedMaxChars
	}
	header := "[Recent conversation window]"
	budget := maxChars - len(header) - 1
	if budget <= 0 {
		return "", 0
	}

	// Keep the newest messages that fit within maxChars, then emit chronologically.
	var keptRev []string
	used := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		line := formatSeedMessageLine(msgs[i])
		need := len(line)
		if len(keptRev) > 0 {
			need++ // newline
		}
		if used+need > budget {
			if len(keptRev) == 0 {
				keptRev = append(keptRev, truncateRunes(line, budget))
			}
			break
		}
		keptRev = append(keptRev, line)
		used += need
	}
	if len(keptRev) == 0 {
		return "", 0
	}
	lines := make([]string, 0, len(keptRev)+1)
	lines = append(lines, header)
	for i := len(keptRev) - 1; i >= 0; i-- {
		lines = append(lines, keptRev[i])
	}
	return strings.Join(lines, "\n"), len(keptRev)
}

func harnessColdStartTokens(harnessKind string) int {
	switch strings.ToLower(strings.TrimSpace(harnessKind)) {
	case "pi", "opencode", "dsh":
		return 4500
	case "claude", "codex", "agy", "codebuddy", "qoder", "grok", "trae":
		return 10000
	default:
		return 6000
	}
}

func (h *Hub) estimateSeedTokens(bot config.BotConfig, sc *config.SessionContextConfig, memorySnapshot string, excludeMsgID string) (estTokens, seedMsgs, seedChars, memChars int) {
	estTokens = harnessColdStartTokens(bot.Harness)
	trimmedMem := strings.TrimSpace(memorySnapshot)
	memChars = len(trimmedMem)
	estTokens += memChars / 3

	if h.store == nil || sc == nil {
		return estTokens, 0, 0, memChars
	}
	recentLimit := sc.EffectiveRecentMessages()
	if recentLimit <= 0 {
		return estTokens, 0, 0, memChars
	}
	msgs := h.loadRecentSeedMessages(bot.ID, recentLimit, excludeMsgID)
	if len(msgs) == 0 {
		return estTokens, 0, 0, memChars
	}
	preview, keptCount := formatRecentSeedMessagesWithCount(msgs, sc.EffectiveSeedMaxChars())
	seedMsgs = keptCount
	seedChars = len(preview)
	estTokens += seedChars / 3
	return estTokens, seedMsgs, seedChars, memChars
}

func formatRoutineReceiptsPrefix(receipts []state.RoutineRun) string {
	var lines []string
	lines = append(lines, "[Background routine receipt — results from earlier background checks, for context only; no need to repeat]")
	for _, r := range receipts {
		name := r.RoutineName
		if name == "" {
			name = r.RoutineID
		}
		ts := r.FinishedAt
		if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			ts = parsed.In(time.Local).Format("01-02 15:04")
		} else if parsed, err := time.Parse(time.RFC3339, ts); err == nil {
			ts = parsed.In(time.Local).Format("01-02 15:04")
		}
		excerpt := truncateRunes(strings.TrimSpace(r.Output), 1500)
		lines = append(lines, fmt.Sprintf("- [%s @ %s]: %s", name, ts, excerpt))
	}
	return strings.Join(lines, "\n")
}

func formatTaskReceiptsPrefix(tasks []state.BotTask) string {
	var lines []string
	lines = append(lines, "[Background task receipt — results from earlier background tasks, for context only; no need to repeat]")
	for _, t := range tasks {
		name := strings.TrimSpace(t.Title)
		if name == "" {
			name = t.ID
		}
		ts := t.FinishedAt
		if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			ts = parsed.In(time.Local).Format("01-02 15:04")
		} else if parsed, err := time.Parse(time.RFC3339, ts); err == nil {
			ts = parsed.In(time.Local).Format("01-02 15:04")
		}
		excerpt := truncateRunes(strings.TrimSpace(t.Output), 1500)
		lines = append(lines, fmt.Sprintf("- [%s (%s) @ %s]: %s", name, t.ID, ts, excerpt))
	}
	return strings.Join(lines, "\n")
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max <= 1 {
		return string(r[:max])
	}
	return string(r[:max-1]) + "…"
}

func formatToolCounts(order []string, counts map[string]int) []string {
	if len(order) == 0 {
		return nil
	}
	out := make([]string, 0, len(order))
	for _, name := range order {
		if n := counts[name]; n > 1 {
			out = append(out, fmt.Sprintf("%s×%d", name, n))
		} else {
			out = append(out, name)
		}
	}
	return out
}

func isFatalSessionError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	s := strings.ToLower(err.Error())
	if strings.Contains(s, "timed out") || strings.Contains(s, "interrupted") {
		return false
	}
	patterns := []string{
		"context_length_exceeded",
		"context length exceeded",
		"maximum context length",
		"context window",
		"prompt is too long",
		"input is too long",
		"too many tokens",
		"session not found",
		"no conversation found",
		"invalid session",
		"failed to resume",
		"unable to resume",
	}
	for _, p := range patterns {
		if strings.Contains(s, p) {
			return true
		}
	}
	if strings.Contains(s, "tool_use") && strings.Contains(s, "tool_result") {
		return true
	}
	return false
}

func firstLineSummary(s string, max int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	r := []rune(s)
	if len(r) <= max || max <= 0 {
		return s
	}
	if max <= 1 {
		return string(r[:max])
	}
	return string(r[:max-1]) + "…"
}

func (h *Hub) executeTurn(ctx context.Context, lane *botLane, bot config.BotConfig, prompt string, attachments []harness.Attachment, opts SendOptions, userMsgID, queuedSessionID string) (*harness.TurnResult, error) {
	runner, err := h.registry.Get(bot.Harness)
	if err != nil {
		return nil, err
	}

	h.lanesMu.RLock()
	apiToken := h.cfg.HTTP.APIToken
	hubURL := h.cfg.HTTP.BaseURL()
	cfgPath := h.cfg.ConfigPath
	mcpCmd := config.MCPCommand(h.cfg, bot.ID)
	h.lanesMu.RUnlock()

	platPath := h.platformInstructionsPath()
	extraEnv := map[string]string{
		"PEBBLE_URL":    hubURL,
		"PEBBLE_BOT_ID": bot.ID,
		"PEBBLE_HOP":    strconv.Itoa(opts.Hop),
	}
	if cfgPath != "" {
		extraEnv["PEBBLE_CONFIG"] = cfgPath
	}
	if apiToken != "" {
		extraEnv["PEBBLE_API_TOKEN"] = apiToken
	}
	if h.memoryDisableClaudeAutoMemory() {
		if _, overridden := bot.Env["CLAUDE_CODE_DISABLE_AUTO_MEMORY"]; !overridden {
			extraEnv["CLAUDE_CODE_DISABLE_AUTO_MEMORY"] = "1"
		}
	}
	for k, v := range h.botBrowserEnv(bot) {
		if k != "" && v != "" {
			extraEnv[k] = v
		}
	}

	h.hopsMu.Lock()
	h.hops[bot.ID] = opts.Hop
	h.hopsMu.Unlock()
	defer func() {
		h.hopsMu.Lock()
		delete(h.hops, bot.ID)
		h.hopsMu.Unlock()
	}()

	var mcpEnv map[string]string
	if apiToken != "" {
		mcpEnv = map[string]string{"PEBBLE_API_TOKEN": apiToken}
	}
	if h.canCoordinatorApprove(bot.ID) {
		extraEnv["PEBBLE_COORDINATOR_CAN_APPROVE"] = "1"
		if mcpEnv == nil {
			mcpEnv = make(map[string]string, 1)
		}
		mcpEnv["PEBBLE_COORDINATOR_CAN_APPROVE"] = "1"
	}

	for attempt := 0; attempt < 2; attempt++ {
		gen := lane.sessionGen.Load()
		isSlashCmd := strings.HasPrefix(strings.TrimSpace(prompt), "/")
		var sess state.SessionRecord
		if h.store != nil {
			var sErr error
			sess, sErr = h.store.EnsureActiveSession(bot.ID, bot.Harness, bot.Model)
			if sErr != nil {
				return nil, sErr
			}
			if userMsgID != "" && sess.ID != queuedSessionID {
				_ = h.store.ReassignMessageSession(userMsgID, sess.ID, sess.TurnCount+1)
				queuedSessionID = sess.ID
			}
		}

		turnStart := h.now()
		var prebuiltMemSnapshot string
		var hasPrebuiltMemSnapshot bool

		// Dynamic cache-aware session rotation before calling the harness runtime.
		if attempt == 0 && !isSlashCmd && h.store != nil &&
			sess.TurnCount >= 1 && sess.RuntimeSessionID != "" && sess.LastCacheTouchAt != "" {
			if lastTouch, ok := parseTimestamp(sess.LastCacheTouchAt); ok {
				h.lanesMu.RLock()
				sc := bot.EffectiveSessionContext(h.cfg)
				h.lanesMu.RUnlock()

				idleSec := int(turnStart.Sub(lastTouch).Seconds())
				target := cachewindow.NormalizeTarget(bot.Harness, sess.Provider, sess.Model, bot.Model)
				var prof cachewindow.Profile
				if sp, found, err := h.store.GetCacheWindowProfile(target.Key()); err == nil && found {
					prof = stateProfileToCacheWindow(sp)
				}
				curCtx := sess.LastContextTokens
				if curCtx <= 0 {
					curCtx = sess.LastInputTokens
				}
				if sc.IsAutoRotate() && curCtx >= sc.EffectiveMinRotateTokens() {
					prebuiltMemSnapshot = h.buildMemorySnapshot(ctx, bot, 0)
					hasPrebuiltMemSnapshot = true
				}
				estSeedTokens, seedMsgs, seedChars, memChars := h.estimateSeedTokens(bot, sc, prebuiltMemSnapshot, userMsgID)
				dec := cachewindow.DecideRotation(cachewindow.RotationInput{
					Profile:              prof,
					IdleSec:              idleSec,
					CurrentContextTokens: curCtx,
					EstSeedTokens:        estSeedTokens,
					MinRotateTokens:      sc.EffectiveMinRotateTokens(),
					FallbackTTLSec:       sc.EffectiveFallbackTTLSec(),
					AutoRotateEnabled:    sc.IsAutoRotate(),
				})
				if dec.ShouldRotate {
					prevSess := sess
					if _, archived, _ := h.store.ArchiveSessionByID(prevSess.ID, "cache_rotated", "", ""); archived {
						if prevSess.TurnCount >= 3 {
							h.triggerSessionFlushAsync(bot.ID, prevSess.ID, "cache_rotate")
						}
						h.clearSessionAllow(bot.ID)
						newSess, sErr := h.store.EnsureActiveSession(bot.ID, bot.Harness, bot.Model)
						if sErr != nil {
							return nil, sErr
						}
						sess = newSess
						if userMsgID != "" {
							_ = h.store.ReassignMessageSession(userMsgID, sess.ID, sess.TurnCount+1)
							queuedSessionID = sess.ID
						}
						rotRec := state.ContextRotationRecord{
							ID:                  state.NewContextRotationID(),
							BotID:               bot.ID,
							OldSessionID:        prevSess.ID,
							NewSessionID:        newSess.ID,
							Harness:             target.Harness,
							Provider:            target.Provider,
							Model:               target.Model,
							Reason:              dec.Reason,
							IdleSec:             dec.IdleSec,
							EffectiveTTLSec:     dec.EffectiveTTLSec,
							HitProb:             dec.HitProb,
							PrevContextTokens:   curCtx,
							SeedMessages:        seedMsgs,
							SeedChars:           seedChars,
							MemorySnapshotChars: memChars,
							EstSeedTokens:       estSeedTokens,
							CreatedAt:           turnStart.UTC().Format(time.RFC3339Nano),
						}
						rotCopy := rotRec
						dividerMsg := h.appendMessage(state.ChatMessage{
							BotID:     bot.ID,
							SessionID: newSess.ID,
							Turn:      0,
							Role:      "context_rotation",
							From:      "system",
							Text:      "",
							Rotation:  &rotCopy,
						})
						rotRec.DividerMsgUID = dividerMsg.ID
						_, _ = h.store.InsertContextRotation(rotRec)
					}
				}
			}
		}

		prevTurnCount := sess.TurnCount
		prevContextTokens := sess.LastContextTokens
		if prevContextTokens <= 0 {
			prevContextTokens = sess.LastInputTokens
		}
		prevCacheTouchAt := sess.LastCacheTouchAt

		turnNum := sess.TurnCount + 1
		var pendingReceipts []state.RoutineRun
		var pendingTasks []state.BotTask
		if h.store != nil {
			pendingReceipts, _ = h.store.ListPendingReceipts(bot.ID, 5)
			pendingTasks, _ = h.store.ListPendingTaskReceipts(bot.ID, 5)
		}
		var memSnapshot string
		if sess.TurnCount == 0 && !isSlashCmd {
			if hasPrebuiltMemSnapshot {
				memSnapshot = prebuiltMemSnapshot
			} else {
				memSnapshot = h.buildMemorySnapshot(ctx, bot, 0)
			}
		}
		effectivePrompt := h.buildTurnPromptForSession(bot, prompt, sess.TurnCount == 0, userMsgID, platPath, pendingReceipts, pendingTasks, memSnapshot)

		var toolMu sync.Mutex
		var toolOrder []string
		toolCounts := make(map[string]int)

		var onQuestion func(context.Context, harness.QuestionRequest) (harness.QuestionResponse, error)
		var onPermission func(context.Context, harness.PermissionRequest) (harness.PermissionResponse, error)
		if isInteractiveQuestionSource(opts) {
			onQuestion = func(qCtx context.Context, req harness.QuestionRequest) (harness.QuestionResponse, error) {
				return h.AskQuestion(qCtx, bot, req)
			}
			onPermission = func(pCtx context.Context, req harness.PermissionRequest) (harness.PermissionResponse, error) {
				return h.RequestApproval(pCtx, bot, bot.EffectivePermissionMode(), req)
			}
		}

		lane.turnSentCount.Store(0)
		lane.turnMu.Lock()
		lane.activeSessionID = sess.ID
		lane.activeTurn = turnNum
		lane.turnLastMsgID = ""
		lane.turnMu.Unlock()

		res, err := runner.RunTurn(ctx, harness.RunOptions{
			Bot:                      bot,
			Prompt:                   effectivePrompt,
			Attachments:              attachments,
			SessionID:                sess.RuntimeSessionID,
			PermissionMode:           bot.EffectivePermissionMode(),
			PlatformInstructionsPath: platPath,
			MCPCommand:               mcpCmd,
			MCPEnv:                   mcpEnv,
			ExtraEnv:                 extraEnv,
			OnText:                   opts.OnText,
			OnQuestion:               onQuestion,
			OnPermission:             onPermission,
			OnToolUse: func(toolName string) {
				if toolName != "" {
					toolMu.Lock()
					if toolCounts[toolName] == 0 {
						toolOrder = append(toolOrder, toolName)
					}
					toolCounts[toolName]++
					toolMu.Unlock()
				}
				h.broadcast(Event{
					Type:  "tool_use",
					BotID: bot.ID,
					Payload: map[string]any{
						"botId": bot.ID,
						"tool":  toolName,
					},
				})
				if opts.OnToolUse != nil {
					opts.OnToolUse(toolName)
				}
			},
		})

		lane.turnMu.Lock()
		lane.activeSessionID = ""
		lane.activeTurn = 0
		lane.turnMu.Unlock()

		toolMu.Lock()
		tools := formatToolCounts(toolOrder, toolCounts)
		toolMu.Unlock()

		if err != nil {
			resetMidFlight := gen != lane.sessionGen.Load()
			if resetMidFlight {
				if res != nil && res.SessionID != "" && h.store != nil {
					_, _ = h.store.RecordTurnDetail(sess.ID, state.TurnRecordUpdate{
						RuntimeSessionID: res.SessionID,
						Harness:          bot.Harness,
						Model:            bot.Model,
						PromptTitle:      prompt,
					})
				}
				if errors.Is(ctx.Err(), context.Canceled) {
					h.appendMessage(state.ChatMessage{
						BotID: bot.ID, SessionID: sess.ID, Turn: turnNum, Tools: tools,
						Role: "system", From: "system", Text: "Stopped",
					})
				}
				return nil, err
			}

			if errors.Is(ctx.Err(), context.Canceled) {
				if res != nil && res.SessionID != "" && res.SessionID != sess.RuntimeSessionID && h.store != nil {
					_, _ = h.store.RecordTurnDetail(sess.ID, state.TurnRecordUpdate{
						RuntimeSessionID: res.SessionID,
						Harness:          bot.Harness,
						Model:            bot.Model,
						PromptTitle:      prompt,
					})
				}
				if res != nil && strings.TrimSpace(res.Text) != "" {
					h.appendInternalMessage(state.ChatMessage{
						BotID: bot.ID, SessionID: sess.ID, Turn: turnNum, Tools: tools,
						From: "bot:" + bot.ID, Text: res.Text,
					})
				}
				h.appendMessage(state.ChatMessage{
					BotID: bot.ID, SessionID: sess.ID, Turn: turnNum, Tools: tools,
					Role: "system", From: "system", Text: "Stopped",
				})
				return nil, err
			}

			// D2-A: Fatal session corruption/overflow on an existing session -> archive & retry once cleanly.
			if attempt == 0 && h.store != nil && sess.RuntimeSessionID != "" && isFatalSessionError(err) {
				if res != nil && strings.TrimSpace(res.Text) != "" {
					h.appendInternalMessage(state.ChatMessage{
						BotID: bot.ID, SessionID: sess.ID, Turn: turnNum, Tools: tools,
						From: "bot:" + bot.ID, Text: res.Text,
					})
				}
				h.appendMessage(state.ChatMessage{
					BotID: bot.ID, SessionID: sess.ID, Turn: turnNum, Tools: tools,
					Role: "system", From: "error",
					Text: fmt.Sprintf("Execution failed (%s): %v", firstLineSummary(prompt, 80), err),
				})
				_, _, _ = h.store.ArchiveSessionByID(sess.ID, "error", err.Error(), "")
				h.triggerSessionFlushAsync(bot.ID, sess.ID, "session_overflow")
				h.appendMessage(state.ChatMessage{
					BotID: bot.ID, SessionID: sess.ID, Turn: turnNum,
					Role: "system", From: "system",
					Text: fmt.Sprintf("Session error detected; archived previous session (%s) and retrying in a new session.", sess.ID),
				})
				h.emitStatus(lane)
				continue
			}

			if res != nil && res.SessionID != "" && res.SessionID != sess.RuntimeSessionID && h.store != nil {
				_, _ = h.store.RecordTurnDetail(sess.ID, state.TurnRecordUpdate{
					RuntimeSessionID: res.SessionID,
					Harness:          bot.Harness,
					Model:            bot.Model,
					PromptTitle:      prompt,
				})
			}
			if res != nil && strings.TrimSpace(res.Text) != "" {
				h.appendInternalMessage(state.ChatMessage{
					BotID: bot.ID, SessionID: sess.ID, Turn: turnNum, Tools: tools,
					From: "bot:" + bot.ID, Text: res.Text,
				})
			}
			h.appendMessage(state.ChatMessage{
				BotID: bot.ID, SessionID: sess.ID, Turn: turnNum, Tools: tools,
				Role: "system", From: "error", Text: fmt.Sprintf("Execution failed: %v", err),
			})
			return nil, err
		}

		target := cachewindow.NormalizeTarget(bot.Harness, res.Provider, res.Model, bot.Model)
		actualContextTokens := res.Usage.ContextTokens()
		modelToSave := strings.TrimSpace(res.Model)
		if modelToSave == "" {
			modelToSave = bot.Model
		}
		if h.store != nil && sess.ID != "" {
			if _, saveErr := h.store.RecordTurnDetail(sess.ID, state.TurnRecordUpdate{
				RuntimeSessionID: res.SessionID,
				Harness:          bot.Harness,
				Provider:         target.Provider,
				Model:            modelToSave,
				PromptTitle:      prompt,
				CostUSD:          res.Usage.CostUSD,
				InputTokens:      res.Usage.InputTokens,
				CacheReadTokens:  res.Usage.CacheReadTokens,
				CacheWriteTokens: res.Usage.CacheWriteTokens,
				ContextTokens:    actualContextTokens,
				IncrementTurn:    true,
			}); saveErr != nil {
				return res, fmt.Errorf("turn succeeded but failed to persist session: %w", saveErr)
			}
		}

		// Backfill actual Turn-1 context tokens and saved tokens for a freshly rotated session.
		if h.store != nil && prevTurnCount == 0 && sess.ID != "" && actualContextTokens > 0 {
			if completed, cErr := h.store.CompleteContextRotationByNewSession(sess.ID, actualContextTokens); cErr == nil && completed != nil && completed.DividerMsgUID != "" {
				if updatedMsg, ok, uErr := h.store.UpdateMessageRotation(completed.DividerMsgUID, *completed); uErr == nil && ok {
					h.broadcast(Event{
						Type:    "message_updated",
						BotID:   bot.ID,
						Payload: updatedMsg,
					})
				}
			}
		}

		// Step-1 telemetry for passive online learning and per-turn cache hit rate.
		firstTotal, firstCacheRead, firstCacheWrite, firstExact := res.Usage.FirstStepTelemetry()
		telemetryPresent := firstCacheRead > 0 || firstCacheWrite > 0 ||
			(firstTotal > 0 && harnessSupportsCacheTelemetry(bot.Harness))
		var cacheHitRate *float64
		if firstExact && telemetryPresent && firstTotal > 0 &&
			(firstTotal >= cachewindow.MinClassifyContextTokens || turnNum > 1 || firstCacheRead > 0) {
			rate := float64(firstCacheRead) / float64(firstTotal)
			if rate < 0 {
				rate = 0
			} else if rate > 1 {
				rate = 1
			}
			rounded := math.Round(rate*10000) / 10000
			cacheHitRate = &rounded
		}

		// Passive online learning: zero extra cost observation from warm multi-turn traffic.
		if firstExact && h.store != nil && prevTurnCount >= 1 && prevContextTokens >= cachewindow.MinClassifyContextTokens && prevCacheTouchAt != "" {
			if lastTouch, ok := parseTimestamp(prevCacheTouchAt); ok {
				idleSec := int(turnStart.Sub(lastTouch).Seconds())
				if idleSec >= 0 {
					if usable, hit, _ := cachewindow.ClassifyHit(prevContextTokens, firstTotal, firstCacheRead, firstCacheWrite, telemetryPresent); usable {
						h.recordPassiveCacheObservation(target, idleSec, hit, firstTotal, firstCacheRead, firstCacheWrite)
					}
				}
			}
		}

		if h.store != nil && (len(pendingReceipts) > 0 || len(pendingTasks) > 0) {
			receiptIDs := make([]string, 0, len(pendingReceipts)+len(pendingTasks))
			for _, pr := range pendingReceipts {
				receiptIDs = append(receiptIDs, pr.ID)
			}
			for _, pt := range pendingTasks {
				receiptIDs = append(receiptIDs, pt.ID)
			}
			_ = h.store.MarkReceiptsInjected(receiptIDs)
		}

		res.Tools = tools
		if opts.FromBotID != "" {
			if strings.TrimSpace(res.Text) != "" {
				h.appendMessage(state.ChatMessage{
					BotID:            bot.ID,
					SessionID:        sess.ID,
					Turn:             turnNum,
					Role:             "bot_out",
					From:             "bot:" + bot.ID,
					To:               "bot:" + opts.FromBotID,
					Text:             res.Text,
					Tools:            tools,
					DurationMs:       res.DurationMs,
					CostUSD:          res.Usage.CostUSD,
					InputTokens:      res.Usage.InputTokens,
					OutputTokens:     res.Usage.OutputTokens,
					CacheReadTokens:  res.Usage.CacheReadTokens,
					CacheWriteTokens: res.Usage.CacheWriteTokens,
					ContextTokens:    actualContextTokens,
					CacheHitRate:     cacheHitRate,
				})
			}
		} else {
			if strings.TrimSpace(res.Text) != "" {
				h.appendInternalMessage(state.ChatMessage{
					BotID:            bot.ID,
					SessionID:        sess.ID,
					Turn:             turnNum,
					From:             "bot:" + bot.ID,
					Text:             res.Text,
					Tools:            tools,
					DurationMs:       res.DurationMs,
					CostUSD:          res.Usage.CostUSD,
					InputTokens:      res.Usage.InputTokens,
					OutputTokens:     res.Usage.OutputTokens,
					CacheReadTokens:  res.Usage.CacheReadTokens,
					CacheWriteTokens: res.Usage.CacheWriteTokens,
					ContextTokens:    actualContextTokens,
					CacheHitRate:     cacheHitRate,
				})
			}
			if lane.turnSentCount.Load() > 0 {
				lane.turnMu.Lock()
				lastMsgID := lane.turnLastMsgID
				lane.turnMu.Unlock()
				h.updateMessageTurnMeta(lastMsgID, state.MessageTurnMeta{
					Tools:            tools,
					DurationMs:       res.DurationMs,
					CostUSD:          res.Usage.CostUSD,
					InputTokens:      res.Usage.InputTokens,
					OutputTokens:     res.Usage.OutputTokens,
					CacheReadTokens:  res.Usage.CacheReadTokens,
					CacheWriteTokens: res.Usage.CacheWriteTokens,
					ContextTokens:    actualContextTokens,
					CacheHitRate:     cacheHitRate,
				})
			} else if strings.TrimSpace(res.Text) != "" && isUserDirectSource(opts) {
				h.appendMessage(state.ChatMessage{
					BotID:            bot.ID,
					SessionID:        sess.ID,
					Turn:             turnNum,
					Role:             "assistant",
					From:             "bot:" + bot.ID,
					Text:             res.Text,
					Tools:            tools,
					DurationMs:       res.DurationMs,
					CostUSD:          res.Usage.CostUSD,
					InputTokens:      res.Usage.InputTokens,
					OutputTokens:     res.Usage.OutputTokens,
					CacheReadTokens:  res.Usage.CacheReadTokens,
					CacheWriteTokens: res.Usage.CacheWriteTokens,
					ContextTokens:    actualContextTokens,
					CacheHitRate:     cacheHitRate,
				})
			}
		}

		lane.rotateMu.Lock()
		doRotate := lane.pendingRotate
		handoff := lane.pendingHandoff
		lane.pendingRotate = false
		lane.pendingHandoff = ""
		lane.rotateMu.Unlock()

		if doRotate && h.store != nil && gen == lane.sessionGen.Load() {
			if _, archived, _ := h.store.ArchiveSessionByID(sess.ID, "reset", "", handoff); archived {
				h.clearSessionAllow(bot.ID)
				_ = h.store.DismissPendingReceipts(bot.ID)
				h.appendMessage(state.ChatMessage{
					BotID: bot.ID, SessionID: sess.ID, Turn: turnNum,
					Role: "system", From: "system",
					Text: fmt.Sprintf("Session archived (%s). The next turn will start a new session.", sess.ID),
				})
				if handoff == "" && turnNum >= 3 {
					h.triggerSessionFlushAsync(bot.ID, sess.ID, "session_rotate")
				}
			}
		}
		return res, nil
	}
	return nil, fmt.Errorf("bot %q exhausted retries", bot.ID)
}
