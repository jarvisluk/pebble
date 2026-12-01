package harness

import (
	"bot-hub/internal/config"
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// OpenCodeHarness keeps one long-lived `opencode serve` (or a configured
// external server) and drives sessions over its HTTP API, receiving output
// from a single shared SSE event stream.
type OpenCodeHarness struct {
	binary        string
	external      string
	dbPath        string
	httpClient    *http.Client
	modelsCache   ttlCache[[]string]
	killGrace     time.Duration // 0 = 2s default SIGTERM->SIGKILL grace
	interruptWait time.Duration // 0 = 500ms default wait for interrupted SSE ack

	startMu sync.Mutex // serializes server startup outside h.mu
	mu      sync.Mutex
	server  *ocServer
	closed  bool
	closeCh chan struct{}

	subsMu           sync.Mutex
	subs             map[string]*ocSub
	pendingInterrupt map[string]time.Time

	applied      sync.Map // sessionID -> model last applied
	appliedAgent sync.Map // sessionID -> agent last applied
}

type ocSub struct {
	events chan ocEvent
	resync chan struct{} // buffered(1), signaled when events drop for this session
}

type ocServer struct {
	baseURL  string
	password string
	cmd      *exec.Cmd
	exited   chan struct{} // closed when cmd.Wait() returns (nil for external server)
	stopEv   context.CancelFunc
	down     chan struct{}
	downOnce sync.Once

	resyncMu sync.Mutex
	resyncCh chan struct{}
}

func (s *ocServer) markDown() {
	s.downOnce.Do(func() {
		close(s.down)
	})
}

func (s *ocServer) isDown() bool {
	select {
	case <-s.down:
		return true
	default:
		return false
	}
}

func (s *ocServer) resyncChan() <-chan struct{} {
	s.resyncMu.Lock()
	ch := s.resyncCh
	s.resyncMu.Unlock()
	return ch
}

func (s *ocServer) notifyResync() {
	s.resyncMu.Lock()
	close(s.resyncCh)
	s.resyncCh = make(chan struct{})
	s.resyncMu.Unlock()
}

type ocEvent struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

var ocEventTypes = []string{
	"session.text.delta",
	"session.text.ended",
	"session.tool.input.started",
	"session.step.ended",
	"session.execution.succeeded",
	"session.execution.failed",
	"session.execution.interrupted",
	"permission.asked",
	"permission.replied",
	"form.created",
	"form.replied",
	"form.cancelled",
}

func NewOpenCodeHarness(externalURL string) *OpenCodeHarness {
	return NewOpenCodeHarnessWithDB(externalURL, "")
}

// NewOpenCodeHarnessWithDB constructs an OpenCodeHarness whose managed child
// processes store their SQLite database at dbPath instead of the user's shared
// ~/.local/share/opencode/opencode.db.
func NewOpenCodeHarnessWithDB(externalURL, dbPath string) *OpenCodeHarness {
	binary := os.Getenv("OPENCODE_BIN")
	if binary == "" {
		binary = "opencode"
	}
	return &OpenCodeHarness{
		binary:           binary,
		external:         strings.TrimRight(externalURL, "/"),
		dbPath:           strings.TrimSpace(dbPath),
		httpClient:       &http.Client{Timeout: 60 * time.Second},
		modelsCache:      ttlCache[[]string]{ttl: time.Minute},
		closeCh:          make(chan struct{}),
		subs:             make(map[string]*ocSub),
		pendingInterrupt: make(map[string]time.Time),
	}
}

func resolveOpenCodeDBPath(cfg *config.HubConfig) string {
	if cfg != nil {
		if sf := strings.TrimSpace(cfg.StateFile); sf != "" {
			return filepath.Join(filepath.Dir(sf), "opencode.db")
		}
		if root := strings.TrimSpace(cfg.ProjectRoot); root != "" {
			return filepath.Join(root, "state", "opencode.db")
		}
	}
	return defaultIsolatedOpenCodeDBPath()
}

func defaultIsolatedOpenCodeDBPath() string {
	if dir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(dir) != "" {
		return filepath.Join(dir, "pebble", "opencode.db")
	}
	return filepath.Join(os.TempDir(), "pebble", "opencode.db")
}

func (h *OpenCodeHarness) effectiveDBPath() string {
	if p := strings.TrimSpace(h.dbPath); p != "" {
		return p
	}
	return defaultIsolatedOpenCodeDBPath()
}

// opencodeEnv builds child-process environment variables with OPENCODE_DB
// pinned to Pebble's isolated database path (unless explicitly overridden in
// the caller's environment), preserving host auth/config files under XDG dirs.
func (h *OpenCodeHarness) opencodeEnv(extra map[string]string) []string {
	merged := make(map[string]string, len(extra)+2)
	for k, v := range extra {
		merged[k] = v
	}
	if strings.TrimSpace(os.Getenv("OPENCODE_DB")) == "" {
		dbPath := h.effectiveDBPath()
		_ = os.MkdirAll(filepath.Dir(dbPath), 0o755)
		merged["OPENCODE_DB"] = dbPath
	}
	if strings.TrimSpace(os.Getenv("OPENCODE_DISABLE_CHANNEL_DB")) == "" {
		merged["OPENCODE_DISABLE_CHANNEL_DB"] = "1"
	}
	return augmentedEnv(merged)
}

func (h *OpenCodeHarness) apiClient(base, pw string) *ocAPI {
	return &ocAPI{base: base, pw: pw, client: h.httpClient}
}

func (h *OpenCodeHarness) Kind() string { return "opencode" }

func (h *OpenCodeHarness) Label() string { return "OpenCode" }

func (h *OpenCodeHarness) PermissionCapabilities() PermissionCapabilities {
	return PermissionCapabilities{
		Modes: []string{
			config.PermissionModeAuto,
			config.PermissionModeAsk,
			config.PermissionModePlan,
		},
		InteractiveApproval: true,
		SupportsAllowAlways: true,
	}
}

func (h *OpenCodeHarness) resolveBinary() (string, bool) {
	return resolveBinaryFor("OPENCODE_BIN", "opencode", h.binary)
}

func (h *OpenCodeHarness) effectiveKillGrace() time.Duration {
	if h.killGrace > 0 {
		return h.killGrace
	}
	return 2 * time.Second
}

func (h *OpenCodeHarness) effectiveInterruptWait() time.Duration {
	if h.interruptWait > 0 {
		return h.interruptWait
	}
	return 500 * time.Millisecond
}

func terminateProcessGroup(cmd *exec.Cmd, exited <-chan struct{}, grace time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	if exited != nil {
		select {
		case <-exited:
			return
		default:
		}
	}
	pid := cmd.Process.Pid
	if grace > 0 && exited != nil {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-exited:
			return
		case <-timer.C:
		}
		// Re-check before SIGKILL to avoid signaling a reused PID.
		select {
		case <-exited:
			return
		default:
		}
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	if exited != nil {
		waitTimer := time.NewTimer(2 * time.Second)
		defer waitTimer.Stop()
		select {
		case <-exited:
		case <-waitTimer.C:
		}
	}
}

// ensure returns a ready server (started on first use) with its event stream connected.
func (h *OpenCodeHarness) ensure(ctx context.Context) (*ocServer, error) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, errors.New("opencode harness closed")
	}
	if h.server != nil {
		srv := h.server
		h.mu.Unlock()
		return srv, nil
	}
	h.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	h.startMu.Lock()
	defer h.startMu.Unlock()

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, errors.New("opencode harness closed")
	}
	if h.server != nil {
		srv := h.server
		h.mu.Unlock()
		return srv, nil
	}
	if h.closeCh == nil {
		h.closeCh = make(chan struct{})
	}
	closeCh := h.closeCh
	h.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	base, pw := h.external, os.Getenv("OPENCODE_SERVER_PASSWORD")
	var cmd *exec.Cmd
	var exited chan struct{}
	if base == "" {
		port, err := freePort()
		if err != nil {
			return nil, err
		}
		pw = randHex(16)
		base = fmt.Sprintf("http://127.0.0.1:%d", port)
		bin, ok := h.resolveBinary()
		if !ok {
			bin = h.binary
		}
		cmd = exec.Command(bin, "serve", "--hostname", "127.0.0.1", "--port", fmt.Sprint(port))
		cmd.Env = h.opencodeEnv(map[string]string{"OPENCODE_SERVER_PASSWORD": pw})
		// Own process group so Close also stops the MCP servers it spawns.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("start opencode serve: %w", err)
		}
		exited = make(chan struct{})
	}

	srv := &ocServer{
		baseURL:  base,
		password: pw,
		cmd:      cmd,
		exited:   exited,
		down:     make(chan struct{}),
		resyncCh: make(chan struct{}),
	}

	if cmd != nil {
		go func() {
			err := cmd.Wait()
			close(exited)
			srv.markDown()
			h.mu.Lock()
			if h.server == srv {
				log.Printf("[opencode] server exited: %v", err)
				h.resetLocked()
			}
			h.mu.Unlock()
		}()
	}

	cleanupFailedStart := func() {
		if srv.stopEv != nil {
			srv.stopEv()
		}
		srv.markDown()
		if cmd != nil {
			terminateProcessGroup(cmd, exited, 0)
		}
	}

	healthCtx, cancelHealth := context.WithCancel(ctx)
	go func() {
		select {
		case <-srv.down:
			cancelHealth()
		case <-closeCh:
			cancelHealth()
		case <-healthCtx.Done():
		}
	}()
	err := waitHealthy(healthCtx, base, pw)
	cancelHealth()
	if err != nil {
		cleanupFailedStart()
		select {
		case <-closeCh:
			return nil, errors.New("opencode harness closed")
		default:
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if cmd != nil && srv.isDown() {
			return nil, errors.New("opencode server exited before becoming healthy")
		}
		return nil, err
	}

	evCtx, cancelEv := context.WithCancel(context.Background())
	srv.stopEv = cancelEv
	ready := make(chan struct{})
	go h.eventLoop(evCtx, srv, ready)

	sseTimer := time.NewTimer(15 * time.Second)
	defer sseTimer.Stop()
	select {
	case <-ready:
	case <-ctx.Done():
		cleanupFailedStart()
		return nil, ctx.Err()
	case <-closeCh:
		cleanupFailedStart()
		return nil, errors.New("opencode harness closed")
	case <-srv.down:
		cleanupFailedStart()
		return nil, errors.New("opencode server exited before event stream connected")
	case <-sseTimer.C:
		cleanupFailedStart()
		return nil, errors.New("opencode event stream did not connect")
	}

	h.mu.Lock()
	if h.closed || srv.isDown() {
		wasClosed := h.closed
		h.mu.Unlock()
		cleanupFailedStart()
		if wasClosed {
			return nil, errors.New("opencode harness closed")
		}
		return nil, errors.New("opencode server exited during startup")
	}
	h.server = srv
	h.mu.Unlock()
	if cmd != nil {
		log.Printf("[opencode] server ready at %s (pid %d)", base, cmd.Process.Pid)
	}
	return srv, nil
}

func (h *OpenCodeHarness) resetLocked() {
	if h.server != nil {
		if h.server.stopEv != nil {
			h.server.stopEv()
		}
		h.server.markDown()
		h.server = nil
	}
}

func (h *OpenCodeHarness) Close() {
	h.mu.Lock()
	if !h.closed {
		h.closed = true
		if h.closeCh != nil {
			close(h.closeCh)
		}
	}
	srv := h.server
	h.resetLocked()
	h.mu.Unlock()
	if srv != nil && srv.cmd != nil {
		terminateProcessGroup(srv.cmd, srv.exited, h.effectiveKillGrace())
	}
}

// Reload terminates the idle opencode serve process (keeping the harness open)
// so subsequent turns restart it with updated CLI/provider configs.
func (h *OpenCodeHarness) Reload() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	srv := h.server
	h.resetLocked()
	h.mu.Unlock()
	if srv != nil && srv.cmd != nil {
		terminateProcessGroup(srv.cmd, srv.exited, h.effectiveKillGrace())
	}
	h.modelsCache.invalidate()
	h.applied.Range(func(k, _ any) bool {
		h.applied.Delete(k)
		return true
	})
	h.appliedAgent.Range(func(k, _ any) bool {
		h.appliedAgent.Delete(k)
		return true
	})
}

func (h *OpenCodeHarness) eventLoop(ctx context.Context, srv *ocServer, ready chan struct{}) {
	q := url.Values{}
	for _, t := range ocEventTypes {
		q.Add("types", t)
	}
	var once sync.Once
	connectedOnce := false
	for ctx.Err() == nil {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.baseURL+"/api/event?"+q.Encode(), nil)
		req.SetBasicAuth(serverUser(), srv.password)
		resp, err := http.DefaultClient.Do(req)
		if err == nil && resp.StatusCode == http.StatusOK {
			sc := bufio.NewScanner(resp.Body)
			sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
			for sc.Scan() {
				line := sc.Text()
				if !strings.HasPrefix(line, "data:") {
					continue
				}
				var evt ocEvent
				if json.Unmarshal([]byte(strings.TrimSpace(line[5:])), &evt) != nil {
					continue
				}
				if evt.Type == "server.connected" {
					if connectedOnce {
						srv.notifyResync()
					}
					connectedOnce = true
					once.Do(func() { close(ready) })
					continue
				}
				h.dispatch(evt)
			}
		}
		if resp != nil {
			resp.Body.Close()
		}
		if ctx.Err() != nil {
			return
		}
		if connectedOnce {
			srv.notifyResync()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func (h *OpenCodeHarness) dispatch(evt ocEvent) {
	var d struct {
		SessionID string `json:"sessionID"`
		Form      *struct {
			SessionID string `json:"sessionID"`
		} `json:"form"`
	}
	if json.Unmarshal(evt.Data, &d) != nil {
		return
	}
	sid := d.SessionID
	if sid == "" && d.Form != nil {
		sid = d.Form.SessionID
	}
	if sid == "" {
		return
	}
	h.subsMu.Lock()
	sub := h.subs[sid]
	h.subsMu.Unlock()
	if sub == nil {
		return
	}
	select {
	case sub.events <- evt:
	default:
		log.Printf("[opencode] dropped %s for %s (consumer lagging)", evt.Type, sid)
		select {
		case sub.resync <- struct{}{}:
		default:
		}
	}
}

func (h *OpenCodeHarness) subscribe(sid string) *ocSub {
	sub := &ocSub{
		events: make(chan ocEvent, 1024),
		resync: make(chan struct{}, 1),
	}
	h.subsMu.Lock()
	if h.subs == nil {
		h.subs = make(map[string]*ocSub)
	}
	h.subs[sid] = sub
	h.subsMu.Unlock()
	return sub
}

func (h *OpenCodeHarness) unsubscribe(sid string, sub *ocSub) {
	h.subsMu.Lock()
	if h.subs[sid] == sub {
		delete(h.subs, sid)
	}
	h.subsMu.Unlock()
}

func (h *OpenCodeHarness) markPendingInterrupt(sid string) {
	h.subsMu.Lock()
	if h.pendingInterrupt == nil {
		h.pendingInterrupt = make(map[string]time.Time)
	}
	h.pendingInterrupt[sid] = time.Now()
	h.subsMu.Unlock()
}

func (h *OpenCodeHarness) clearPendingInterrupt(sid string) {
	h.subsMu.Lock()
	delete(h.pendingInterrupt, sid)
	h.subsMu.Unlock()
}

func (h *OpenCodeHarness) consumePendingInterrupt(sid string) bool {
	h.subsMu.Lock()
	defer h.subsMu.Unlock()
	ts, ok := h.pendingInterrupt[sid]
	if !ok {
		return false
	}
	delete(h.pendingInterrupt, sid)
	return time.Since(ts) <= 10*time.Second
}
