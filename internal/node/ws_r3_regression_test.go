package node

import (
	"bot-hub/internal/harness"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func dialTestNodeWS(t *testing.T, reg *Registry, nodeID string, activeTasks []string) (*wsConn, func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		reg.ServeWSWithAuth(r.Context(), c, NodeAuth{})
	}))
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	raw, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		srv.Close()
		t.Fatalf("dial ws: %v", err)
	}
	wsc := newWSConn(raw)
	if err := wsc.writeFrame(ctx, FrameHello, WSHelloPayload{
		ID:            nodeID,
		Name:          nodeID,
		OS:            "darwin",
		Arch:          "arm64",
		Permissions:   []string{PermAgent},
		ActiveTaskIDs: activeTasks,
	}); err != nil {
		raw.CloseNow()
		srv.Close()
		t.Fatalf("write hello: %v", err)
	}
	ack, err := wsc.readFrame(ctx)
	if err != nil || ack.Type != FrameHelloAck {
		raw.CloseNow()
		srv.Close()
		t.Fatalf("read hello_ack: frame=%+v err=%v", ack, err)
	}
	return wsc, func() {
		raw.CloseNow()
		srv.Close()
	}
}

func TestWSPromptSemaphoreAndNotRunningRejection(t *testing.T) {
	origLimit := wsMaxConcurrentPrompts
	wsMaxConcurrentPrompts = 2
	t.Cleanup(func() { wsMaxConcurrentPrompts = origLimit })

	reg := NewRegistry(nil)
	reg.SetDisconnectGracePeriod(0)

	wsc, cleanup := dialTestNodeWS(t, reg, "flood-node", nil)
	defer cleanup()

	blockPrompts := make(chan struct{})
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	if err := reg.StartAgentTask(context.Background(), "flood-node", AgentStartRequest{
		TaskID:  "tsk-flood",
		BotID:   "ops",
		Harness: "fake",
		Prompt:  "go",
	}, AgentTaskCallbacks{
		OnApproval: func(ctx context.Context, _ AgentApprovalRequest) (harness.PermissionResponse, error) {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)
			select {
			case <-blockPrompts:
				return harness.PermissionResponse{Decision: "allow_once"}, nil
			case <-ctx.Done():
				return harness.PermissionResponse{Decision: "cancelled"}, ctx.Err()
			}
		},
		OnQuestion: func(ctx context.Context, _ AgentQuestionRequest) (harness.QuestionResponse, error) {
			return harness.QuestionResponse{Answers: map[string]any{"ok": true}}, nil
		},
	}); err != nil {
		t.Fatalf("StartAgentTask: %v", err)
	}

	// Drain initial agent_start frame.
	rctx, rcancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer rcancel()
	startFrame, err := wsc.readFrame(rctx)
	if err != nil || startFrame.Type != FrameAgentStart {
		t.Fatalf("expected agent_start, got %+v err=%v", startFrame, err)
	}

	// Send 5 concurrent approval prompts when semaphore cap is 2: at least 3 must be rejected immediately.
	for i := 0; i < 5; i++ {
		if err := wsc.writeFrame(rctx, FrameAgentApprovalReq, AgentApprovalRequest{
			RequestID: fmt.Sprintf("req-%d", i),
			TaskID:    "tsk-flood",
			Request:   harness.PermissionRequest{ToolName: "bash"},
		}); err != nil {
			t.Fatalf("write approval req %d: %v", i, err)
		}
	}

	var rejectedCount int
	deadline := time.Now().Add(3 * time.Second)
	for rejectedCount < 3 && time.Now().Before(deadline) {
		fctx, fcancel := context.WithTimeout(context.Background(), 2*time.Second)
		fr, ferr := wsc.readFrame(fctx)
		fcancel()
		if ferr != nil {
			t.Fatalf("read overflow response: %v", ferr)
		}
		if fr.Type == FrameAgentApprovalResp {
			var resp AgentApprovalResponse
			_ = json.Unmarshal(fr.Payload, &resp)
			if resp.Response.Decision == "reject" && strings.Contains(resp.Error, "too many concurrent") {
				rejectedCount++
			}
		}
	}
	if rejectedCount < 3 {
		t.Fatalf("expected >=3 overflow prompts rejected, got %d", rejectedCount)
	}
	if got := maxInFlight.Load(); got > 2 {
		t.Fatalf("concurrent approval handlers = %d, exceeds semaphore cap 2", got)
	}

	// Unblock the 2 in-flight handlers and drain their allow_once responses.
	close(blockPrompts)
	for drained := 0; drained < 2; {
		fctx, fcancel := context.WithTimeout(context.Background(), 2*time.Second)
		fr, ferr := wsc.readFrame(fctx)
		fcancel()
		if ferr != nil {
			t.Fatalf("drain allowed response: %v", ferr)
		}
		if fr.Type == FrameAgentApprovalResp {
			drained++
		}
	}

	// Complete task (task.running -> false); subsequent approval and question prompts MUST be rejected.
	if err := wsc.writeFrame(rctx, FrameAgentEvent, AgentEvent{
		TaskID: "tsk-flood",
		Type:   AgentEventDone,
		Text:   "finished",
	}); err != nil {
		t.Fatalf("write done: %v", err)
	}
	time.Sleep(30 * time.Millisecond)

	if err := wsc.writeFrame(rctx, FrameAgentApprovalReq, AgentApprovalRequest{
		RequestID: "after-done-apr",
		TaskID:    "tsk-flood",
		Request:   harness.PermissionRequest{ToolName: "bash"},
	}); err != nil {
		t.Fatalf("write post-done approval: %v", err)
	}
	fr1, err := wsc.readFrame(rctx)
	if err != nil || fr1.Type != FrameAgentApprovalResp {
		t.Fatalf("expected post-done approval resp, got %+v err=%v", fr1, err)
	}
	var aResp AgentApprovalResponse
	_ = json.Unmarshal(fr1.Payload, &aResp)
	if aResp.Response.Decision != "reject" || !strings.Contains(aResp.Error, "not running") {
		t.Fatalf("expected not-running rejection for approval, got %+v", aResp)
	}

	if err := wsc.writeFrame(rctx, FrameAgentQuestionReq, AgentQuestionRequest{
		RequestID: "after-done-q",
		TaskID:    "tsk-flood",
		Request:   harness.QuestionRequest{Title: "late"},
	}); err != nil {
		t.Fatalf("write post-done question: %v", err)
	}
	fr2, err := wsc.readFrame(rctx)
	if err != nil || fr2.Type != FrameAgentQuestionResp {
		t.Fatalf("expected post-done question resp, got %+v err=%v", fr2, err)
	}
	var qResp AgentQuestionResponse
	_ = json.Unmarshal(fr2.Payload, &qResp)
	if !qResp.Response.Cancelled || !strings.Contains(qResp.Error, "not running") {
		t.Fatalf("expected not-running rejection for question, got %+v", qResp)
	}
}

func TestAgentTasksCleanupOnTerminalErrorDisconnectReconnectAndIdleBound(t *testing.T) {
	t.Parallel()
	reg := NewRegistry(nil)
	reg.SetDisconnectGracePeriod(0)
	reg.mu.Lock()
	reg.maxIdleAgentTasks = 3
	reg.mu.Unlock()

	wsc, cleanup := dialTestNodeWS(t, reg, "clean-node", nil)
	defer cleanup()

	var errMu sync.Mutex
	var sawErr bool
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Terminal AgentEventError deletes r.agentTasks entry immediately.
	if err := reg.StartAgentTask(ctx, "clean-node", AgentStartRequest{
		TaskID: "tsk-err", BotID: "ops", Harness: "fake", Prompt: "fail",
	}, AgentTaskCallbacks{
		OnEvent: func(evt AgentEvent) {
			if evt.Type == AgentEventError {
				errMu.Lock()
				sawErr = true
				errMu.Unlock()
			}
		},
	}); err != nil {
		t.Fatal(err)
	}
	_, _ = wsc.readFrame(ctx)
	if err := wsc.writeFrame(ctx, FrameAgentEvent, AgentEvent{TaskID: "tsk-err", Type: AgentEventError, Error: "boom"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		reg.mu.Lock()
		_, exists := reg.agentTasks["tsk-err"]
		reg.mu.Unlock()
		if !exists {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	reg.mu.Lock()
	if _, exists := reg.agentTasks["tsk-err"]; exists {
		reg.mu.Unlock()
		t.Fatal("expected r.agentTasks[tsk-err] to be deleted on AgentEventError")
	}
	reg.mu.Unlock()
	errMu.Lock()
	if !sawErr {
		errMu.Unlock()
		t.Fatal("expected OnEvent to receive AgentEventError")
	}
	errMu.Unlock()

	// 2. Completing more than maxIdleAgentTasks (3) bounds idle entries in r.agentTasks.
	for i := 0; i < 5; i++ {
		tid := fmt.Sprintf("tsk-done-%d", i)
		if err := reg.StartAgentTask(ctx, "clean-node", AgentStartRequest{
			TaskID: tid, BotID: "ops", Harness: "fake", Prompt: "ok",
		}, AgentTaskCallbacks{}); err != nil {
			t.Fatal(err)
		}
		_, _ = wsc.readFrame(ctx)
		if err := wsc.writeFrame(ctx, FrameAgentEvent, AgentEvent{TaskID: tid, Type: AgentEventDone, Text: "ok"}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(15 * time.Millisecond)
	}
	reg.mu.Lock()
	idleCount := len(reg.agentTasks)
	reg.mu.Unlock()
	if idleCount > 3 {
		t.Fatalf("expected idle r.agentTasks bounded <= 3, got %d", idleCount)
	}

	// 3. Reconnecting without reporting those tasks purges all remaining idle entries for the node.
	wsc2, cleanup2 := dialTestNodeWS(t, reg, "clean-node", nil)
	defer cleanup2()
	_ = wsc2
	reg.mu.Lock()
	afterReconnect := len(reg.agentTasks)
	reg.mu.Unlock()
	if afterReconnect != 0 {
		t.Fatalf("expected 0 stale r.agentTasks after reconnect with empty ActiveTaskIDs, got %d", afterReconnect)
	}

	// 4. Disconnect purges all r.agentTasks entries for the disconnected node.
	if err := reg.StartAgentTask(ctx, "clean-node", AgentStartRequest{
		TaskID: "tsk-disc", BotID: "ops", Harness: "fake", Prompt: "ok",
	}, AgentTaskCallbacks{}); err != nil {
		t.Fatal(err)
	}
	_, _ = wsc2.readFrame(ctx)
	if err := wsc2.writeFrame(ctx, FrameAgentEvent, AgentEvent{TaskID: "tsk-disc", Type: AgentEventDone, Text: "ok"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	reg.Disconnect("clean-node")
	reg.mu.Lock()
	afterDisc := len(reg.agentTasks)
	reg.mu.Unlock()
	if afterDisc != 0 {
		t.Fatalf("expected 0 r.agentTasks after Disconnect, got %d", afterDisc)
	}
}
