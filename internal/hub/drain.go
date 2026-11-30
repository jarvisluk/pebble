package hub

import (
	"context"
	"errors"
	"time"
)

// ErrHubDraining indicates the hub has entered graceful drain mode (e.g. for a
// self-update restart) and is temporarily rejecting new external work while
// allowing in-flight turns and tasks to finish cleanly.
var ErrHubDraining = errors.New("hub is draining for update")

// DrainActivity reports in-flight work the hub is waiting on before restarting.
type DrainActivity struct {
	ActiveTurns   int `json:"activeTurns"`
	QueuedTurns   int `json:"queuedTurns"`
	ActiveTasks   int `json:"activeTasks"`
	PendingInputs int `json:"pendingInputs"`
}

// Total returns the total count of active/queued turns and background tasks.
func (a DrainActivity) Total() int {
	return a.ActiveTurns + a.QueuedTurns + a.ActiveTasks
}

// IsIdle reports whether there are no active/queued turns, background tasks, or pending inputs.
func (a DrainActivity) IsIdle() bool {
	return a.Total() == 0 && a.PendingInputs == 0
}

// IsDraining reports whether the hub is currently draining for an update or shutdown.
func (h *Hub) IsDraining() bool {
	if h == nil {
		return false
	}
	h.drainMu.Lock()
	defer h.drainMu.Unlock()
	return h.draining
}

// BeginDrain puts the hub into graceful drain mode, cancelling passive cache
// probes and rejecting new external work while allowing in-flight turns and
// tasks to finish uninterrupted.
func (h *Hub) BeginDrain(reason string) DrainActivity {
	if h == nil {
		return DrainActivity{}
	}
	h.drainMu.Lock()
	h.draining = true
	h.drainReason = reason
	if h.drainStartedAt.IsZero() {
		h.drainStartedAt = h.now()
	}
	h.drainMu.Unlock()

	h.cancelAllCacheProbes()
	h.notifyDrainState()
	return h.DrainActivity()
}

// EndDrain exits graceful drain mode and resumes accepting external work.
func (h *Hub) EndDrain() {
	if h == nil {
		return
	}
	h.drainMu.Lock()
	was := h.draining
	h.draining = false
	h.drainReason = ""
	h.drainStartedAt = time.Time{}
	h.drainMu.Unlock()
	if was {
		h.notifyDrainState()
	}
}

// DrainActivity returns a live snapshot of in-flight turns, queued turns,
// background tasks, and pending user inputs (approvals/questions/takeovers).
func (h *Hub) DrainActivity() DrainActivity {
	if h == nil {
		return DrainActivity{}
	}
	var act DrainActivity

	h.lanesMu.RLock()
	for _, lane := range h.lanes {
		if lane.busy.Load() {
			act.ActiveTurns++
		}
		if q := int(lane.queued.Load()); q > 0 {
			act.QueuedTurns += q
		}
	}
	h.lanesMu.RUnlock()

	h.tasksMu.Lock()
	taskCount := len(h.taskRuns)
	h.tasksMu.Unlock()

	h.isolatedCancelsMu.Lock()
	isoCount := 0
	for _, m := range h.isolatedCancels {
		isoCount += len(m)
	}
	h.isolatedCancelsMu.Unlock()

	h.dreamMu.Lock()
	dreamCount := len(h.dreamActive)
	h.dreamMu.Unlock()

	extra := isoCount
	if dreamCount > extra {
		extra = dreamCount
	}
	act.ActiveTasks = taskCount + extra

	h.approvalsMu.Lock()
	approvalsCount := len(h.approvals)
	h.approvalsMu.Unlock()

	h.questionsMu.Lock()
	questionsCount := len(h.questions)
	h.questionsMu.Unlock()

	takeoversCount := 0
	if h.desktop != nil {
		takeoversCount = len(h.desktop.ListTakeovers())
	}
	act.PendingInputs = approvalsCount + questionsCount + takeoversCount

	return act
}

// WaitDrained blocks until DrainActivity().Total() reaches zero, drain mode is
// cancelled via EndDrain, or ctx is cancelled. onChange is invoked initially
// and whenever the observed DrainActivity changes.
func (h *Hub) WaitDrained(ctx context.Context, onChange func(DrainActivity)) error {
	if h == nil {
		return nil
	}
	last := h.DrainActivity()
	if onChange != nil {
		onChange(last)
	}
	if last.Total() == 0 {
		return nil
	}

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-h.drainNotify:
		case <-ticker.C:
		}
		if !h.IsDraining() {
			return context.Canceled
		}
		cur := h.DrainActivity()
		if cur != last {
			last = cur
			if onChange != nil {
				onChange(cur)
			}
		}
		if cur.Total() == 0 {
			return nil
		}
	}
}

// WaitIdle blocks until the hub has remained continuously idle (no active/queued
// turns, no background tasks, and no pending user inputs) for at least quiet, or
// until ctx is cancelled. Unlike WaitDrained, WaitIdle does not enter drain mode
// and continues accepting external traffic while waiting.
func (h *Hub) WaitIdle(ctx context.Context, quiet time.Duration, onChange func(DrainActivity)) error {
	if h == nil {
		return nil
	}
	if quiet < 0 {
		quiet = 0
	}
	last := h.DrainActivity()
	if onChange != nil {
		onChange(last)
	}

	var idleSince time.Time
	if last.IsIdle() {
		if quiet == 0 {
			return nil
		}
		idleSince = h.now()
	}

	pollInterval := 250 * time.Millisecond
	if quiet > 0 && quiet/4 < pollInterval {
		pollInterval = quiet / 4
		if pollInterval < 25*time.Millisecond {
			pollInterval = 25 * time.Millisecond
		}
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-h.drainNotify:
		case <-ticker.C:
		}
		cur := h.DrainActivity()
		if cur != last {
			last = cur
			if onChange != nil {
				onChange(cur)
			}
		}
		if cur.IsIdle() {
			if idleSince.IsZero() {
				if quiet == 0 {
					return nil
				}
				idleSince = h.now()
			} else if h.now().Sub(idleSince) >= quiet {
				return nil
			}
		} else {
			idleSince = time.Time{}
		}
	}
}

func (h *Hub) notifyDrainState() {
	if h == nil || h.drainNotify == nil {
		return
	}
	select {
	case h.drainNotify <- struct{}{}:
	default:
	}
}

func (h *Hub) isBotLaneBusy(botID string) bool {
	if h == nil || botID == "" {
		return false
	}
	h.lanesMu.RLock()
	lane := h.lanes[botID]
	h.lanesMu.RUnlock()
	return lane != nil && lane.busy.Load()
}

func (h *Hub) isBotActiveForDrain(botID string) bool {
	if h.isBotLaneBusy(botID) {
		return true
	}
	h.tasksMu.Lock()
	defer h.tasksMu.Unlock()
	for _, run := range h.taskRuns {
		if run != nil && run.botID == botID {
			return true
		}
	}
	return false
}
