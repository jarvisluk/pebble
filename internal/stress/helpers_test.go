package stress

import (
	"bot-hub/internal/channel"
	"bot-hub/internal/config"
	"bot-hub/internal/harness"
	"bot-hub/internal/hub"
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func isHeavy() bool {
	return os.Getenv("PEBBLE_STRESS_HEAVY") == "1"
}

type latencySummary struct {
	Count int
	Mean  time.Duration
	P50   time.Duration
	P95   time.Duration
	P99   time.Duration
	Max   time.Duration
}

func (s latencySummary) String() string {
	return fmt.Sprintf("n=%d mean=%s p50=%s p95=%s p99=%s max=%s",
		s.Count,
		s.Mean.Round(time.Microsecond),
		s.P50.Round(time.Microsecond),
		s.P95.Round(time.Microsecond),
		s.P99.Round(time.Microsecond),
		s.Max.Round(time.Microsecond),
	)
}

type latencyRecorder struct {
	mu      sync.Mutex
	samples []time.Duration
}

func newLatencyRecorder(capHint int) *latencyRecorder {
	return &latencyRecorder{samples: make([]time.Duration, 0, capHint)}
}

func (r *latencyRecorder) Record(d time.Duration) {
	r.mu.Lock()
	r.samples = append(r.samples, d)
	r.mu.Unlock()
}

func (r *latencyRecorder) Summary() latencySummary {
	r.mu.Lock()
	cp := make([]time.Duration, len(r.samples))
	copy(cp, r.samples)
	r.mu.Unlock()

	if len(cp) == 0 {
		return latencySummary{}
	}
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	var sum int64
	for _, d := range cp {
		sum += int64(d)
	}
	pct := func(p float64) time.Duration {
		idx := int(math.Ceil(p*float64(len(cp)))) - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= len(cp) {
			idx = len(cp) - 1
		}
		return cp[idx]
	}
	return latencySummary{
		Count: len(cp),
		Mean:  time.Duration(sum / int64(len(cp))),
		P50:   pct(0.50),
		P95:   pct(0.95),
		P99:   pct(0.99),
		Max:   cp[len(cp)-1],
	}
}

type memSnap struct {
	HeapAlloc  uint64
	HeapInuse  uint64
	TotalAlloc uint64
	Sys        uint64
	NumGC      uint32
}

func readMemSnap() memSnap {
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return memSnap{
		HeapAlloc:  ms.HeapAlloc,
		HeapInuse:  ms.HeapInuse,
		TotalAlloc: ms.TotalAlloc,
		Sys:        ms.Sys,
		NumGC:      ms.NumGC,
	}
}

func formatMB(b uint64) string {
	return fmt.Sprintf("%.2fMB", float64(b)/(1024*1024))
}

func goroutineBaseline() int {
	runtime.GC()
	time.Sleep(30 * time.Millisecond)
	runtime.GC()
	return runtime.NumGoroutine()
}

func waitGoroutinesSettle(baseline, maxDelta int, timeout time.Duration) (int, int) {
	deadline := time.Now().Add(timeout)
	var cur int
	for {
		runtime.GC()
		cur = runtime.NumGoroutine()
		if cur <= baseline+maxDelta || time.Now().After(deadline) {
			return cur, cur - baseline
		}
		time.Sleep(40 * time.Millisecond)
	}
}

func pickEphemeralPort(t testing.TB) int {
	t.Helper()
	for range 8 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen ephemeral port: %v", err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()
		if port != 3789 && port > 0 {
			return port
		}
	}
	t.Fatal("failed to allocate non-3789 ephemeral port")
	return 0
}

type isolatedServer struct {
	Server   *channel.HTTPServer
	BaseURL  string
	HostPort string
	startErr chan error
	closed   atomic.Bool
}

func startIsolatedHTTPServer(t testing.TB, h *hub.Hub, cfg config.HTTPConfig) *isolatedServer {
	t.Helper()
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		port := pickEphemeralPort(t)
		localCfg := cfg
		localCfg.Host = "127.0.0.1"
		localCfg.Port = port

		srv := channel.NewHTTPServer(h, localCfg)
		errCh := make(chan error, 1)
		go func() {
			errCh <- srv.Start()
		}()

		hostPort := fmt.Sprintf("127.0.0.1:%d", port)
		baseURL := "http://" + hostPort
		probeTransport := &http.Transport{DisableKeepAlives: true}
		probeClient := &http.Client{Timeout: 300 * time.Millisecond, Transport: probeTransport}

		ready := false
		startFailed := false
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			select {
			case err := <-errCh:
				lastErr = err
				startFailed = true
			default:
			}
			if startFailed {
				break
			}
			resp, err := probeClient.Get(baseURL + "/healthz")
			if err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					ready = true
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
		}
		probeTransport.CloseIdleConnections()
		if ready {
			return &isolatedServer{
				Server:   srv,
				BaseURL:  baseURL,
				HostPort: hostPort,
				startErr: errCh,
			}
		}
		if !startFailed {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = srv.Shutdown(ctx)
			cancel()
			lastErr = fmt.Errorf("server did not become ready on %s", baseURL)
		}
	}
	t.Fatalf("failed to start isolated HTTPServer: %v", lastErr)
	return nil
}

func (is *isolatedServer) Shutdown(timeout time.Duration) (time.Duration, error) {
	if !is.closed.CompareAndSwap(false, true) {
		return 0, nil
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := is.Server.Shutdown(ctx)
	select {
	case sErr := <-is.startErr:
		if err == nil && sErr != nil {
			err = sErr
		}
	case <-time.After(timeout):
		if err == nil {
			err = fmt.Errorf("timed out waiting for Start() exit after %s", timeout)
		}
	}
	return time.Since(start), err
}

func newIsolatedHTTPClient(timeout time.Duration, maxConns int) (*http.Client, *http.Transport) {
	if maxConns <= 0 {
		maxConns = 64
	}
	tr := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 15 * time.Second}).DialContext,
		MaxIdleConns:        maxConns,
		MaxIdleConnsPerHost: maxConns,
		MaxConnsPerHost:     maxConns * 2,
		IdleConnTimeout:     10 * time.Second,
	}
	return &http.Client{Timeout: timeout, Transport: tr}, tr
}

type stressMockHarness struct {
	kind      string
	baseDelay time.Duration
	jitter    time.Duration
	chunks    int
	tools     []string
	onTurn    func(ctx context.Context, opts harness.RunOptions) (string, error)

	started   atomic.Int64
	completed atomic.Int64
	cancelled atomic.Int64
}

func (m *stressMockHarness) Kind() string {
	if m.kind == "" {
		return "stress-mock"
	}
	return m.kind
}

func (m *stressMockHarness) Label() string { return "Stress Mock Harness" }

func (m *stressMockHarness) Models(context.Context) ([]string, error) {
	return []string{"stress-fast-1"}, nil
}

func (m *stressMockHarness) Close() {}

func (m *stressMockHarness) RunTurn(ctx context.Context, opts harness.RunOptions) (*harness.TurnResult, error) {
	m.started.Add(1)
	start := time.Now()

	for _, tool := range m.tools {
		if ctx.Err() != nil {
			m.cancelled.Add(1)
			return nil, ctx.Err()
		}
		if opts.OnToolUse != nil {
			opts.OnToolUse(tool)
		}
	}

	delay := m.baseDelay
	if m.jitter > 0 {
		delay += time.Duration(rand.Int64N(int64(m.jitter)))
	}

	chunks := m.chunks
	if chunks <= 0 {
		chunks = 2
	}
	perChunk := delay / time.Duration(chunks)
	var sb strings.Builder
	for i := range chunks {
		if perChunk > 0 {
			timer := time.NewTimer(perChunk)
			select {
			case <-ctx.Done():
				timer.Stop()
				m.cancelled.Add(1)
				return nil, ctx.Err()
			case <-timer.C:
			}
		} else if ctx.Err() != nil {
			m.cancelled.Add(1)
			return nil, ctx.Err()
		}
		part := fmt.Sprintf("[%s:%d] ", opts.Bot.ID, i)
		sb.WriteString(part)
		if opts.OnText != nil {
			opts.OnText(part)
		}
	}

	if m.onTurn != nil {
		extra, err := m.onTurn(ctx, opts)
		if err != nil {
			if ctx.Err() != nil {
				m.cancelled.Add(1)
			}
			return nil, err
		}
		if extra != "" {
			sb.WriteString(extra)
		}
	}

	m.completed.Add(1)
	dur := time.Since(start)
	sessID := opts.SessionID
	if sessID == "" {
		sessID = "rt-" + opts.Bot.ID
	}
	return &harness.TurnResult{
		BotID:      opts.Bot.ID,
		SessionID:  sessID,
		Provider:   "mock",
		Model:      "stress-fast-1",
		Text:       strings.TrimSpace(sb.String()),
		Tools:      append([]string(nil), m.tools...),
		DurationMs: dur.Milliseconds(),
		Duration:   dur,
		Usage: harness.Usage{
			InputTokens:  64,
			OutputTokens: 32,
			CostUSD:      0.0001,
		},
	}, nil
}

func isSQLiteBusyErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked")
}
