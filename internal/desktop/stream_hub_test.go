package desktop

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeStreamControl struct {
	keyframes atomic.Int32
	bitrate   atomic.Int32
}

func (f *fakeStreamControl) SetBitrate(kbps int) { f.bitrate.Store(int32(kbps)) }
func (f *fakeStreamControl) ForceKeyframe()      { f.keyframes.Add(1) }

func TestStreamHubSingleEncoderFanOutAndZeroFPSRelease(t *testing.T) {
	t.Parallel()
	var starts atomic.Int32
	var active atomic.Int32
	ctrl := &fakeStreamControl{}

	hub := NewStreamHub(func(
		ctx context.Context,
		preset, codec string,
		onMeta func(H264Meta) error,
		onReady func(StreamControl),
		onChunk func(H264Chunk) error,
	) error {
		starts.Add(1)
		active.Add(1)
		defer active.Add(-1)

		_ = onMeta(H264Meta{Width: 1920, Height: 1080, FPS: 60, Preset: preset, Codec: codec, Backend: "fake"})
		if onReady != nil {
			onReady(ctrl)
		}

		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		seq := 0
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-tick.C:
				seq++
				key := seq%3 == 1
				if err := onChunk(H264Chunk{Data: []byte{byte(seq)}, Key: key}); err != nil {
					return err
				}
			}
		}
	})
	defer hub.Close()

	// Attach 3 concurrent viewers to the same (h264, high) stream.
	var wg sync.WaitGroup
	var counts [3]atomic.Int32
	cancels := make([]context.CancelFunc, 3)

	for i := 0; i < 3; i++ {
		idx := i
		vctx, vcancel := context.WithCancel(context.Background())
		cancels[idx] = vcancel
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = hub.Subscribe(vctx, "high", "h264", nil, nil, func(c H264Chunk) error {
				counts[idx].Add(1)
				return nil
			})
		}()
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if counts[0].Load() >= 2 && counts[1].Load() >= 2 && counts[2].Load() >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	if got := starts.Load(); got != 1 {
		t.Fatalf("expected exactly 1 hardware encoder start for 3 viewers, got %d", got)
	}
	for i := 0; i < 3; i++ {
		if counts[i].Load() < 2 {
			t.Fatalf("viewer %d received too few frames: %d", i, counts[i].Load())
		}
	}

	// Disconnect all viewers -> encoder must immediately stop (0 FPS).
	for _, c := range cancels {
		c()
	}
	wg.Wait()

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if active.Load() == 0 && hub.ActiveStreamCount() == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if active.Load() != 0 || hub.ActiveStreamCount() != 0 {
		t.Fatalf("expected encoder released on 0 viewers, active=%d streams=%d", active.Load(), hub.ActiveStreamCount())
	}
}

func TestCoordinatorControlClaimYieldAndNonEmptyResolve(t *testing.T) {
	t.Parallel()
	coord := NewCoordinator(nil, nil)
	coord.SetControlLeaseTTL(120 * time.Millisecond)

	// Begin AI task on target A.
	st := coord.BeginAITask("node:linux-gpu", "researcher", "Researcher", "tsk_1", "host_macbook")
	if st.Owner != OwnerAI || st.BotID != "researcher" || st.TaskID != "tsk_1" {
		t.Fatalf("unexpected AI screen state: %+v", st)
	}

	// Client A claims manual control -> pauses AI.
	st, err := coord.ClaimControl("node:linux-gpu", "client-a", "MacBook Web", false)
	if err != nil || st.Owner != OwnerHumanManual || st.OwnerClientID != "client-a" {
		t.Fatalf("expected client-a manual control, got st=%+v err=%v", st, err)
	}

	// Client B without force receives *ErrControlHeld.
	_, err = coord.ClaimControl("node:linux-gpu", "client-b", "iPad", false)
	var held *ErrControlHeld
	if !errors.As(err, &held) || held.OwnerClientID != "client-a" {
		t.Fatalf("expected ErrControlHeld(client-a), got %v", err)
	}

	// AI worker waits on WaitHumanYield until lease expires or is released.
	yielded := make(chan error, 1)
	go func() {
		yielded <- coord.WaitHumanYield(context.Background(), "node:linux-gpu")
	}()

	// Client B forces claim -> takes ownership cleanly.
	st, err = coord.ClaimControl("node:linux-gpu", "client-b", "iPad", true)
	if err != nil || st.OwnerClientID != "client-b" {
		t.Fatalf("expected forced transfer to client-b, got st=%+v err=%v", st, err)
	}

	// Wait for disconnect grace TTL to auto-release and unblock WaitHumanYield.
	select {
	case yerr := <-yielded:
		if yerr != nil {
			t.Fatalf("WaitHumanYield returned error: %v", yerr)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("WaitHumanYield did not unblock after control lease TTL expired")
	}
	if cur := coord.ScreenState("node:linux-gpu"); cur.Owner != OwnerAI {
		t.Fatalf("expected OwnerAI restored after manual lease expiry, got %+v", cur)
	}

	// Empty key must NOT resolve pending takeovers.
	go func() {
		_, _ = coord.RequestTakeover(context.Background(), "node:win", "ops", "Ops", "SSO login", "Edge")
	}()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && len(coord.ListTakeovers()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if coord.ResolveTakeover("", "should-fail") {
		t.Fatal("ResolveTakeover with empty key must return false")
	}
	if len(coord.ListTakeovers()) != 1 {
		t.Fatalf("takeover must still be pending after empty-key resolve")
	}
	coord.CancelTakeoversByBot("ops")
}

func TestCanonicalTargetGrammarAndInputSession(t *testing.T) {
	t.Parallel()
	spec := ParseTarget("host:host_macmini")
	if spec.Kind != TargetKindHost || spec.HostID != "host_macmini" || !spec.IsPeerHost("host_macbook") || spec.IsLocalFor("host_macbook") {
		t.Fatalf("unexpected peer host parse: %+v", spec)
	}
	if !spec.IsLocalFor("host_macmini") || spec.IsPeerHost("host_macmini") {
		t.Fatalf("expected host_macmini to be local for itself: %+v", spec)
	}

	vspec := ParseTarget("host:host_linux:virtual:research")
	if vspec.Kind != TargetKindHost || vspec.HostID != "host_linux" || vspec.VirtualSlot != "research" {
		t.Fatalf("unexpected host virtual slot parse: %+v", vspec)
	}

	nspec := ParseTarget("node:linux-gpu:virtual:dev")
	if nspec.Kind != TargetKindNode || nspec.NodeID != "linux-gpu" || nspec.VirtualSlot != "dev" {
		t.Fatalf("unexpected node virtual slot parse: %+v", nspec)
	}

	if got := CanonicalTarget("local", "host_macbook"); got != "host:host_macbook" {
		t.Fatalf("CanonicalTarget(local) = %q, want host:host_macbook", got)
	}
	if !EquivalentTarget("local", "host:host_macbook", "host_macbook") {
		t.Fatal("expected local and host:host_macbook to be equivalent on host_macbook")
	}

	sess := NewInputSession()
	sess.Track(UnifiedInput{Kind: "keydown", Key: "Meta", Code: "MetaLeft"})
	sess.Track(UnifiedInput{Kind: "down", Button: "left"})
	rels := sess.ReleaseEvents()
	if len(rels) != 2 {
		t.Fatalf("expected 2 synthetic release events (up + keyup), got %+v", rels)
	}
	if len(sess.ReleaseEvents()) != 0 {
		t.Fatal("expected second ReleaseEvents() call to be empty")
	}
}
