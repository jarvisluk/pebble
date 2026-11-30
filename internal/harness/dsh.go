package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"bot-hub/internal/config"
)

// DshHarness drives DeepSeek Harness through one long-lived
// `dsh --profile acp` process (Agent Client Protocol over stdio). Every bot
// is one ACP session on that connection.
type DshHarness struct {
	binary  string
	startMu sync.Mutex // serializes process start + initialize

	mu           sync.Mutex
	proc         *lineProc
	seq          int
	pending      map[int]chan acpResponse
	subs         map[string]chan acpSessionUpdate // sessionID → turn listener
	open         map[string]*dshSession           // sessions live on the current proc
	models       []string
	sessionToBot map[string]string
	commands     acpCommandCache
}

type dshSession struct {
	acpTurnState
	model string
}

type acpResponse struct {
	Result json.RawMessage
	Err    error
}

type acpConfigOption struct {
	ID      string `json:"id"`
	Options []struct {
		Options []struct {
			Value string `json:"value"`
		} `json:"options"`
	} `json:"options"`
}

func NewDshHarness() *DshHarness {
	return &DshHarness{binary: envOr("DSH_BIN", "dsh")}
}

func (h *DshHarness) Kind() string  { return "dsh" }
func (h *DshHarness) Label() string { return "DeepSeek Harness" }

func (h *DshHarness) PermissionCapabilities() PermissionCapabilities {
	return acpPermissionCapabilities()
}

func (h *DshHarness) ListCommands(_ context.Context, bot config.BotConfig) ([]SlashCommand, error) {
	builtins := []SlashCommand{
		{Name: "compact", Description: "Compact current session context", Source: "harness"},
		{Name: "clear", Description: "Clear session history", Source: "harness"},
		{Name: "help", Description: "Show available commands", Source: "harness"},
	}
	cached := h.commands.get(bot.ID)
	return mergeSlashCommands(cached, builtins, scanSharedSkills(bot.Workspace)), nil
}

// Models returns the model choices dsh advertised on the last session it
// opened, or its stock routes before any session exists.
func (h *DshHarness) Models(context.Context) ([]string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.models) > 0 {
		return append([]string(nil), h.models...), nil
	}
	return []string{"deepseek-account/deepseek-flash", "deepseek-account/deepseek-v4-pro", "deepseek-official/deepseek-v4-flash"}, nil
}

func (h *DshHarness) ModelDisplayNames(context.Context) map[string]string {
	return map[string]string{
		"deepseek-account/deepseek-flash":     "DeepSeek Flash",
		"deepseek-account/deepseek-v4-pro":    "DeepSeek V4 Pro",
		"deepseek-official/deepseek-v4-flash": "DeepSeek V4 Flash",
	}
}

func (h *DshHarness) Close() {
	h.mu.Lock()
	p := h.proc
	h.proc = nil
	h.mu.Unlock()
	if p != nil {
		p.kill()
	}
}

// Reload terminates the shared dsh ACP process so the next turn picks up updated configs.
func (h *DshHarness) Reload() {
	h.mu.Lock()
	p := h.proc
	h.proc = nil
	h.open = make(map[string]*dshSession)
	h.models = nil
	h.mu.Unlock()
	if p != nil {
		p.kill()
	}
}

// ensure starts the ACP server if needed and returns it.
func (h *DshHarness) ensure(ctx context.Context) (*lineProc, error) {
	h.startMu.Lock()
	defer h.startMu.Unlock()
	h.mu.Lock()
	if h.proc != nil && h.proc.alive() {
		p := h.proc
		h.mu.Unlock()
		return p, nil
	}
	cmd := exec.Command(h.binary, "--profile", "acp")
	p, err := startLineProc(cmd)
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}
	h.proc = p
	h.pending = make(map[int]chan acpResponse)
	h.subs = make(map[string]chan acpSessionUpdate)
	h.open = make(map[string]*dshSession)
	h.mu.Unlock()
	go h.readLoop(p)

	if _, err := h.request(ctx, p, "initialize", acpInitializeParams()); err != nil {
		p.kill()
		return nil, fmt.Errorf("dsh acp initialize: %w", err)
	}
	return p, nil
}

func (h *DshHarness) readLoop(p *lineProc) {
	for line := range p.lines {
		var msg rpcMessage
		if json.Unmarshal(line, &msg) != nil {
			continue
		}
		switch {
		case msg.Method == "session/update":
			params, ok := parseACPSessionUpdate(msg)
			if !ok {
				continue
			}
			h.mu.Lock()
			botID := h.sessionToBot[params.SessionID]
			ch := h.subs[params.SessionID]
			h.mu.Unlock()
			if params.Update.SessionUpdate == "available_commands_update" && botID != "" {
				h.commands.set(botID, parseACPCommands(params.Update.AvailableCommands))
			}
			if ch != nil {
				select {
				case ch <- params.Update:
				default:
				}
			}
		case msg.Method == "session/request_permission":
			go h.answerPermission(p, msg)
		case msg.Method != "":
			// Unsupported client method (fs, terminal…): refuse.
			if msg.isRequest() {
				sendRPCMethodNotSupported(p, msg.ID)
			}
		default:
			var id int
			if json.Unmarshal(msg.ID, &id) != nil {
				continue
			}
			h.mu.Lock()
			ch := h.pending[id]
			delete(h.pending, id)
			h.mu.Unlock()
			if ch == nil {
				continue
			}
			res := acpResponse{Result: msg.Result}
			if msg.Error != nil {
				res.Err = fmt.Errorf("%s", msg.Error.Message)
			}
			ch <- res
		}
	}
	// Process exited: fail every waiter.
	h.mu.Lock()
	for id, ch := range h.pending {
		ch <- acpResponse{Err: fmt.Errorf("dsh exited: %s", p.exitDetail())}
		delete(h.pending, id)
	}
	if h.proc == p {
		h.proc = nil
	}
	h.mu.Unlock()
}

func (h *DshHarness) answerPermission(p *lineProc, msg rpcMessage) {
	rawID := append(json.RawMessage(nil), msg.ID...)
	sessID, req, acpOpts := buildACPPermissionRequest(msg.Params)

	h.mu.Lock()
	s := h.open[sessID]
	h.mu.Unlock()

	var resp PermissionResponse
	if s == nil {
		resp = PermissionResponse{Decision: "reject"}
	} else {
		resp = s.resolvePermission(strings.TrimSpace(string(rawID)), req)
	}
	sendACPPermissionResult(p, rawID, buildACPPermissionOutcome(resp, acpOpts))
}

func (h *DshHarness) request(ctx context.Context, p *lineProc, method string, params any) (json.RawMessage, error) {
	ch := make(chan acpResponse, 1)
	h.mu.Lock()
	h.seq++
	id := h.seq
	h.pending[id] = ch
	h.mu.Unlock()
	if err := sendRPCRequest(p, id, method, params); err != nil {
		h.mu.Lock()
		delete(h.pending, id)
		h.mu.Unlock()
		return nil, err
	}
	select {
	case res := <-ch:
		return res.Result, res.Err
	case <-ctx.Done():
		h.mu.Lock()
		delete(h.pending, id)
		h.mu.Unlock()
		return nil, ctx.Err()
	}
}

// openSession resumes the bot's persisted session on this connection, or
// starts a new one when there is none (or it can no longer be resumed).
func (h *DshHarness) openSession(ctx context.Context, p *lineProc, opts RunOptions) (string, error) {
	sid := opts.SessionID
	if opts.Ephemeral {
		sid = ""
	}
	h.mu.Lock()
	s := h.open[sid]
	h.mu.Unlock()
	if sid != "" && s != nil {
		return sid, nil
	}
	params := map[string]any{"cwd": opts.Bot.Workspace, "mcpServers": acpMCPServers(opts)}
	var raw json.RawMessage
	var err error
	if sid != "" {
		params["sessionId"] = sid
		raw, err = h.request(ctx, p, "session/resume", params)
		if err != nil {
			log.Printf("[dsh] resume %s for bot %s failed, starting a new session: %v", sid, opts.Bot.ID, err)
			delete(params, "sessionId")
			sid = ""
		}
	}
	if sid == "" {
		raw, err = h.request(ctx, p, "session/new", params)
		if err != nil {
			return "", fmt.Errorf("dsh session/new: %w", err)
		}
	}
	var res struct {
		SessionID     string            `json:"sessionId"`
		ConfigOptions []acpConfigOption `json:"configOptions"`
	}
	_ = json.Unmarshal(raw, &res)
	if res.SessionID != "" {
		sid = res.SessionID
	}
	h.mu.Lock()
	h.open[sid] = &dshSession{}
	if h.sessionToBot == nil {
		h.sessionToBot = make(map[string]string)
	}
	h.sessionToBot[sid] = opts.Bot.ID
	if m := acpModels(res.ConfigOptions); len(m) > 0 {
		h.models = m
	}
	h.mu.Unlock()
	return sid, nil
}

// acpModels turns dsh's `["provider","model"]` option values into
// provider/model IDs.
func acpModels(opts []acpConfigOption) []string {
	var out []string
	for _, o := range opts {
		if o.ID != "model" {
			continue
		}
		for _, g := range o.Options {
			for _, v := range g.Options {
				var pm []string
				if json.Unmarshal([]byte(v.Value), &pm) == nil && len(pm) == 2 {
					out = append(out, pm[0]+"/"+pm[1])
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

func (h *DshHarness) RunTurn(ctx context.Context, opts RunOptions) (*TurnResult, error) {
	started := time.Now()
	bot := opts.Bot
	ctx, cancel := withTurnTimeout(ctx, bot.TimeoutSec, opts)
	defer cancel()
	p, err := h.ensure(ctx)
	if err != nil {
		return nil, err
	}
	sid, err := h.openSession(ctx, p, opts)
	if err != nil {
		return nil, err
	}
	if opts.Ephemeral && sid != "" {
		defer func(ephemeralSID string) {
			h.mu.Lock()
			delete(h.open, ephemeralSID)
			h.mu.Unlock()
		}(sid)
	}
	initProv, initModel := splitProviderModel(bot.Model)
	if initProv == "" {
		initProv = "deepseek"
	}
	partial := &TurnResult{
		BotID:     bot.ID,
		SessionID: sid,
		Provider:  initProv,
		Model:     initModel,
	}

	h.mu.Lock()
	s := h.open[sid]
	h.mu.Unlock()
	if bot.Model != "" && s.model != bot.Model {
		provider, id := splitModel(bot.Model)
		value, _ := json.Marshal([]string{provider, id})
		if _, err := h.request(ctx, p, "session/set_config_option", map[string]any{"sessionId": sid, "configId": "model", "value": string(value)}); err != nil {
			return partial, fmt.Errorf("dsh model %q: %w", bot.Model, err)
		}
		s.model = bot.Model
	}

	s.setTurn(ctx, opts)
	defer s.clearTurn()

	updates := make(chan acpSessionUpdate, 1024)
	h.mu.Lock()
	h.subs[sid] = updates
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		if h.subs[sid] == updates {
			delete(h.subs, sid)
		}
		h.mu.Unlock()
	}()

	type promptResult struct {
		raw json.RawMessage
		err error
	}
	reqCtx, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	done := make(chan promptResult, 1)
	go func() {
		// Not tied to ctx: an interrupt is session/cancel, and the prompt
		// still answers (with stopReason "cancelled"). reqCtx is cancelled if
		// cancelDeadline expires so pending map entries never leak.
		raw, err := h.request(reqCtx, p, "session/prompt", map[string]any{
			"sessionId": sid,
			"prompt":    acpPromptBlocks(opts, false),
		})
		done <- promptResult{raw, err}
	}()

	var texts strings.Builder
	var contextUsed, contextSize int
	cancelled := false
	sawToolCall := false
	applyUpdate := func(u acpSessionUpdate, notifyTool bool) {
		switch u.SessionUpdate {
		case "usage_update":
			if u.Used > 0 {
				contextUsed = u.Used
			}
			if u.Size > 0 {
				contextSize = u.Size
			}
		case "agent_message_chunk":
			if chunk := extractACPChunkText(u.Content); chunk != "" {
				texts.WriteString(chunk)
				if opts.OnText != nil {
					opts.OnText(chunk)
				}
			}
		case "tool_call":
			sawToolCall = true
			if notifyTool && opts.OnToolUse != nil {
				opts.OnToolUse(u.Title)
			}
		}
	}
	var cancelDeadline <-chan time.Time
	for {
		select {
		case <-ctxDone(ctx, cancelled):
			cancelled = true
			s.cancelAllPerms()
			sendACPCancel(p, sid)
			cancelDeadline = time.After(15 * time.Second)
		case <-cancelDeadline:
			cancelReq()
			partial.Text = strings.TrimSpace(texts.String())
			return partial, ctxErr(ctx, bot.ID, bot.TimeoutSec)
		case u := <-updates:
			applyUpdate(u, true)
		case r := <-done:
			// Drain updates delivered just before the response.
			for drained := false; !drained; {
				select {
				case u := <-updates:
					applyUpdate(u, false)
				default:
					drained = true
				}
			}
			if r.err != nil {
				partial.Text = strings.TrimSpace(texts.String())
				return partial, fmt.Errorf("dsh failed for bot %q: %w", bot.ID, r.err)
			}
			res := parseACPPromptResult(r.raw)
			if cancelled || res.StopReason == "cancelled" {
				partial.Text = strings.TrimSpace(texts.String())
				return partial, ctxErr(ctx, bot.ID, bot.TimeoutSec)
			}
			text := strings.TrimSpace(texts.String())
			if res.StopReason == "refusal" && text == "" {
				return partial, fmt.Errorf("dsh refused the prompt for bot %q", bot.ID)
			}
			usage := res.toUsage(contextUsed, contextSize, sawToolCall)
			return finish(partial, text, usage, started), nil
		}
	}
}

// CleanupSession removes an isolated session entry from the shared dsh process map.
func (h *DshHarness) CleanupSession(_ context.Context, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	h.mu.Lock()
	delete(h.open, sessionID)
	delete(h.sessionToBot, sessionID)
	h.mu.Unlock()
	return nil
}
