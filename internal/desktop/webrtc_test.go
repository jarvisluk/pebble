package desktop

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

func createTestWebRTCOffer(t *testing.T) (string, func()) {
	t.Helper()
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("NewPeerConnection: %v", err)
	}
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		_ = pc.Close()
		t.Fatalf("AddTransceiverFromKind: %v", err)
	}
	if _, err := pc.CreateDataChannel("input", nil); err != nil {
		_ = pc.Close()
		t.Fatalf("CreateDataChannel: %v", err)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		_ = pc.Close()
		t.Fatalf("CreateOffer: %v", err)
	}
	gatherDone := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		_ = pc.Close()
		t.Fatalf("SetLocalDescription: %v", err)
	}
	select {
	case <-gatherDone:
	case <-time.After(5 * time.Second):
		_ = pc.Close()
		t.Fatal("timed out gathering client ICE candidates")
	}
	return pc.LocalDescription().SDP, func() { _ = pc.Close() }
}

func newStubWebRTCEngine(t *testing.T, startCounter *atomic.Int32) *Engine {
	t.Helper()
	origSR := screenRecordingGrantedFn
	screenRecordingGrantedFn = func() (bool, bool) { return true, true }
	t.Cleanup(func() { screenRecordingGrantedFn = origSR })

	eng := NewEngineWithBackend(VirtualConfig{Mode: "native"}, &mockVirtualBackend{
		probe: ProbeInfo{HasNativeDisplay: true, DisplayServer: "x11"},
	})
	eng.host = nil
	eng.streamHub = NewStreamHub(func(
		ctx context.Context,
		preset, codec string,
		onMeta func(H264Meta) error,
		onReady func(StreamControl),
		onChunk func(H264Chunk) error,
	) error {
		if startCounter != nil {
			startCounter.Add(1)
		}
		if onMeta != nil {
			_ = onMeta(H264Meta{Width: 1280, Height: 720, FPS: 30, Preset: preset, Codec: codec})
		}
		if onReady != nil {
			onReady(&stubStreamCtrl{})
		}
		<-ctx.Done()
		return ctx.Err()
	})
	t.Cleanup(eng.Close)
	return eng
}

type stubStreamCtrl struct {
	bitrates  atomic.Int32
	keyframes atomic.Int32
}

func (s *stubStreamCtrl) SetBitrate(kbps int) { s.bitrates.Store(int32(kbps)) }
func (s *stubStreamCtrl) ForceKeyframe()      { s.keyframes.Add(1) }

func TestWebRTCSessionCapSharedEncoderAndCleanClose(t *testing.T) {
	var startCalls atomic.Int32
	eng := newStubWebRTCEngine(t, &startCalls)
	eng.maxWebRTCSessions = 2

	offer1, close1 := createTestWebRTCOffer(t)
	defer close1()
	offer2, close2 := createTestWebRTCOffer(t)
	defer close2()
	offer3, close3 := createTestWebRTCOffer(t)
	defer close3()

	ctx := context.Background()
	res1, err := eng.StreamOffer(ctx, offer1, "", 30, 1280, 6_000_000)
	if err != nil {
		t.Fatalf("StreamOffer #1: %v", err)
	}
	if !strings.HasPrefix(res1.Session, "rtc_") || res1.SDP == "" || res1.Codec != "h264" {
		t.Fatalf("unexpected StreamOffer #1 result: %+v", res1)
	}

	res2, err := eng.StreamOffer(ctx, offer2, "", 30, 1280, 6_000_000)
	if err != nil {
		t.Fatalf("StreamOffer #2: %v", err)
	}
	if eng.activeWebRTCSessionCount() != 2 {
		t.Fatalf("active sessions = %d, want 2", eng.activeWebRTCSessionCount())
	}

	// Wait briefly for both sessions to attach to StreamHub and verify they share 1 encoder.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && startCalls.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if got := startCalls.Load(); got != 1 {
		t.Fatalf("expected 1 shared StreamHub encoder for 2 WebRTC sessions, got %d", got)
	}

	// 3rd offer must be rejected cleanly with ErrMaxWebRTCSessions.
	if _, err := eng.StreamOffer(ctx, offer3, "", 30, 1280, 6_000_000); !errors.Is(err, ErrMaxWebRTCSessions) {
		t.Fatalf("StreamOffer #3 err = %v, want ErrMaxWebRTCSessions", err)
	}
	if eng.activeWebRTCSessionCount() != 2 {
		t.Fatalf("active sessions after cap reject = %d, want 2", eng.activeWebRTCSessionCount())
	}

	// Closing session 1 frees capacity for offer 3.
	if err := eng.StreamClose(ctx, res1.Session); err != nil {
		t.Fatalf("StreamClose(%s): %v", res1.Session, err)
	}
	if eng.activeWebRTCSessionCount() != 1 {
		t.Fatalf("active sessions after close = %d, want 1", eng.activeWebRTCSessionCount())
	}
	res3, err := eng.StreamOffer(ctx, offer3, "", 30, 1280, 6_000_000)
	if err != nil {
		t.Fatalf("StreamOffer #3 after close: %v", err)
	}
	if res3.Session == "" || res2.Session == "" {
		t.Fatal("expected non-empty session ids")
	}

	// Closing engine must cleanly shut down all sessions and reject new offers.
	eng.Close()
	if eng.activeWebRTCSessionCount() != 0 {
		t.Fatalf("active sessions after Engine.Close = %d, want 0", eng.activeWebRTCSessionCount())
	}
	if _, err := eng.StreamOffer(ctx, offer1, "", 30, 1280, 6_000_000); err == nil {
		t.Fatal("expected error from StreamOffer after Engine.Close")
	}
}

func TestWebRTCInvalidOfferAndCancelCleanUp(t *testing.T) {
	eng := newStubWebRTCEngine(t, nil)

	if _, err := eng.StreamOffer(context.Background(), "not-valid-sdp", "", 30, 1280, 4_000_000); err == nil {
		t.Fatal("expected error for malformed SDP")
	}
	if eng.activeWebRTCSessionCount() != 0 {
		t.Fatalf("leaked session after malformed SDP: %d", eng.activeWebRTCSessionCount())
	}

	offer, closeOffer := createTestWebRTCOffer(t)
	defer closeOffer()
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := eng.StreamOffer(cctx, offer, "", 30, 1280, 4_000_000); err == nil {
		t.Fatal("expected error for cancelled context")
	}
	if eng.activeWebRTCSessionCount() != 0 {
		t.Fatalf("leaked session after cancelled context: %d", eng.activeWebRTCSessionCount())
	}
}

func TestWebRTCAbandonedOfferExpires(t *testing.T) {
	eng := newStubWebRTCEngine(t, nil)
	eng.webrtcConnectTimeout = 150 * time.Millisecond

	offer, closeOffer := createTestWebRTCOffer(t)
	defer closeOffer()

	if _, err := eng.StreamOffer(context.Background(), offer, "", 30, 1280, 4_000_000); err != nil {
		t.Fatalf("StreamOffer: %v", err)
	}
	if eng.activeWebRTCSessionCount() != 1 {
		t.Fatalf("active sessions = %d, want 1", eng.activeWebRTCSessionCount())
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if eng.activeWebRTCSessionCount() == 0 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("abandoned WebRTC offer did not expire within timeout; active=%d", eng.activeWebRTCSessionCount())
}

func TestWebRTCPresetAndInputToggle(t *testing.T) {
	cases := []struct {
		fps, maxDim, bitrate int
		want                 string
	}{
		{60, 3840, 35_000_000, "ultra"},
		{60, 2560, 16_000_000, "high"},
		{30, 1600, 6_000_000, "medium"},
		{15, 800, 1_500_000, "low"},
	}
	for _, tc := range cases {
		if got := presetFromParams(tc.fps, tc.maxDim, tc.bitrate); got != tc.want {
			t.Errorf("presetFromParams(%d,%d,%d) = %q, want %q", tc.fps, tc.maxDim, tc.bitrate, got, tc.want)
		}
	}

	eng := newStubWebRTCEngine(t, nil)
	if eng.streamInputDisabled.Load() {
		t.Fatal("expected stream input enabled by default")
	}
	if err := eng.SetStreamInput(context.Background(), false); err != nil {
		t.Fatalf("SetStreamInput(false): %v", err)
	}
	if !eng.streamInputDisabled.Load() {
		t.Fatal("expected streamInputDisabled=true after SetStreamInput(false)")
	}
	if err := eng.SetStreamInput(context.Background(), true); err != nil {
		t.Fatalf("SetStreamInput(true): %v", err)
	}
	if eng.streamInputDisabled.Load() {
		t.Fatal("expected streamInputDisabled=false after SetStreamInput(true)")
	}

	if runtime.GOOS == "darwin" {
		origSR := screenRecordingGrantedFn
		screenRecordingGrantedFn = func() (bool, bool) { return false, true }
		defer func() { screenRecordingGrantedFn = origSR }()
		eng.resetPermissionCache()
		if _, err := eng.StreamOffer(context.Background(), "v=0", "", 30, 1280, 4_000_000); !errors.Is(err, ErrScreenRecordingDenied) {
			t.Fatalf("expected ErrScreenRecordingDenied, got %v", err)
		}
	}
}
