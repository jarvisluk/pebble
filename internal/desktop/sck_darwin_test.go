//go:build darwin && cgo

package desktop

import (
	"context"
	"errors"
	"runtime/cgo"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

func TestSCKNullSafetyAndAvailability(t *testing.T) {
	if !nativeCaptureAvailable() {
		t.Fatal("expected nativeCaptureAvailable() == true on darwin/cgo")
	}
	// Verify CGo bridge handles NULL pointers cleanly without crashing.
	cgoSCKSetBitrate(nil, 4000)
	cgoSCKForceKeyframe(nil)
	cgoSCKStop(nil)
	goSCKOnFrame(0, nil, 0, 0)
}

func TestSCKSessionConcurrentControlAndStopSerialization(t *testing.T) {
	origStart := sckStartFn
	origBitrate := sckSetBitrateFn
	origKey := sckForceKeyframeFn
	origStop := sckStopFn
	defer func() {
		sckStartFn = origStart
		sckSetBitrateFn = origBitrate
		sckForceKeyframeFn = origKey
		sckStopFn = origStop
	}()

	type fakeNativeCtx struct {
		// Plain non-atomic field mutated on stop and read on bitrate/keyframe so
		// `go test -race` immediately flags any lock ordering bug / UAF race.
		freed     bool
		bitrate   int
		keyframes int
	}

	var stopCalls atomic.Int32
	var ctxObj *fakeNativeCtx

	sckStartFn = func(handle cgo.Handle, w, h, fps, bitrateKbps, isHEVC int) (unsafe.Pointer, error) {
		ctxObj = &fakeNativeCtx{}
		return unsafe.Pointer(ctxObj), nil
	}
	sckSetBitrateFn = func(ptr unsafe.Pointer, kbps int) {
		fc := (*fakeNativeCtx)(ptr)
		if fc.freed {
			t.Errorf("SetBitrate invoked after native ctx freed (UAF)")
			return
		}
		fc.bitrate = kbps
	}
	sckForceKeyframeFn = func(ptr unsafe.Pointer) {
		fc := (*fakeNativeCtx)(ptr)
		if fc.freed {
			t.Errorf("ForceKeyframe invoked after native ctx freed (UAF)")
			return
		}
		fc.keyframes++
	}
	sckStopFn = func(ptr unsafe.Pointer) {
		stopCalls.Add(1)
		fc := (*fakeNativeCtx)(ptr)
		fc.freed = true
	}

	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan StreamControl, 1)
	doneCh := make(chan error, 1)

	go func() {
		doneCh <- startNativeVideoStream(ctx, 1280, 720, 30, 6000, "h264", func(ctrl StreamControl) {
			readyCh <- ctrl
		}, func(H264Chunk) error {
			return nil
		})
	}()

	var ctrl StreamControl
	select {
	case ctrl = <-readyCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for onReady")
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if j%2 == 0 {
					ctrl.SetBitrate(4000 + id*100 + j)
				} else {
					ctrl.ForceKeyframe()
				}
			}
		}(i)
	}

	time.Sleep(2 * time.Millisecond)
	cancel()
	wg.Wait()

	select {
	case err := <-doneCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("startNativeVideoStream did not exit after cancel")
	}

	// Calls after stop must be safe no-ops and never touch freed native state.
	ctrl.SetBitrate(8000)
	ctrl.ForceKeyframe()

	if got := stopCalls.Load(); got != 1 {
		t.Fatalf("expected stopFn called exactly once, got %d", got)
	}
}

func TestSCKSessionReentrantForceKeyframeNoDeadlock(t *testing.T) {
	origStart := sckStartFn
	origBitrate := sckSetBitrateFn
	origKey := sckForceKeyframeFn
	origStop := sckStopFn
	defer func() {
		sckStartFn = origStart
		sckSetBitrateFn = origBitrate
		sckForceKeyframeFn = origKey
		sckStopFn = origStop
	}()

	var (
		capturedHandle cgo.Handle
		frameEntered   = make(chan struct{})
		releaseFrame   = make(chan struct{})
		stopDone       = make(chan struct{})
		callbackDone   = make(chan struct{})
		dummy          int
	)

	sckStartFn = func(handle cgo.Handle, w, h, fps, bitrateKbps, isHEVC int) (unsafe.Pointer, error) {
		capturedHandle = handle
		return unsafe.Pointer(&dummy), nil
	}
	sckSetBitrateFn = func(unsafe.Pointer, int) {}
	sckForceKeyframeFn = func(unsafe.Pointer) {}
	sckStopFn = func(unsafe.Pointer) {
		// Simulate bh_sck_stop draining sampleQueue/VTCompressionSession until the
		// in-flight callback goroutine finishes.
		<-callbackDone
		close(stopDone)
	}

	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan StreamControl, 1)
	streamDone := make(chan error, 1)

	var ctrlRef atomic.Value
	go func() {
		streamDone <- startNativeVideoStream(ctx, 1280, 720, 30, 6000, "hevc",
			func(ctrl StreamControl) {
				ctrlRef.Store(ctrl)
				readyCh <- ctrl
			},
			func(chunk H264Chunk) error {
				close(frameEntered)
				<-releaseFrame
				// Re-entrantly invoke control methods while teardown is waiting.
				if c, ok := ctrlRef.Load().(StreamControl); ok && c != nil {
					c.ForceKeyframe()
					c.SetBitrate(5000)
				}
				return nil
			},
		)
	}()

	select {
	case <-readyCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for onReady")
	}

	// Simulate VT output callback running on a separate OS/dispatch thread.
	go func() {
		defer close(callbackDone)
		sess := capturedHandle.Value().(*sckSession)
		sess.deliverFrame([]byte{0x00, 0x00, 0x00, 0x01, 0x65}, true)
	}()

	<-frameEntered
	// Cancel stream while onChunk is active, then let onChunk call ForceKeyframe + SetBitrate.
	cancel()
	time.Sleep(15 * time.Millisecond)
	close(releaseFrame)

	select {
	case err := <-streamDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("deadlock detected during re-entrant callback teardown")
	}

	select {
	case <-stopDone:
	default:
		t.Fatal("expected stopFn to complete before startNativeVideoStream returned")
	}
}

func TestSCKSessionFrameErrorAndStartFailure(t *testing.T) {
	origStart := sckStartFn
	origStop := sckStopFn
	defer func() {
		sckStartFn = origStart
		sckStopFn = origStop
	}()

	// 1. Start failure must propagate error and not call stopFn.
	var stopCount atomic.Int32
	sckStartFn = func(cgo.Handle, int, int, int, int, int) (unsafe.Pointer, error) {
		return nil, errors.New("no capturable display found")
	}
	sckStopFn = func(unsafe.Pointer) {
		stopCount.Add(1)
	}
	if err := startNativeVideoStream(context.Background(), 640, 480, 30, 2000, "h264", nil, nil); err == nil {
		t.Fatal("expected start error")
	}
	if stopCount.Load() != 0 {
		t.Fatalf("expected 0 stop calls on start failure, got %d", stopCount.Load())
	}

	// 2. onChunk error stops stream cleanly and ignores subsequent deliverFrame calls.
	var (
		capturedHandle cgo.Handle
		dummy          int
		chunksSeen     atomic.Int32
		wantErr        = errors.New("downstream closed")
	)
	sckStartFn = func(handle cgo.Handle, w, h, fps, bitrateKbps, isHEVC int) (unsafe.Pointer, error) {
		capturedHandle = handle
		return unsafe.Pointer(&dummy), nil
	}
	readyCh := make(chan struct{}, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- startNativeVideoStream(context.Background(), 640, 480, 30, 2000, "h264",
			func(StreamControl) { readyCh <- struct{}{} },
			func(chunk H264Chunk) error {
				chunksSeen.Add(1)
				return wantErr
			},
		)
	}()
	<-readyCh
	sess := capturedHandle.Value().(*sckSession)
	sess.deliverFrame([]byte{1, 2, 3}, true)

	select {
	case err := <-errCh:
		if !errors.Is(err, wantErr) {
			t.Fatalf("got err=%v, want %v", err, wantErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stream exit on onChunk error")
	}
	// Late deliverFrame after stop must be ignored.
	sess.deliverFrame([]byte{4, 5, 6}, false)
	if chunksSeen.Load() != 1 || stopCount.Load() != 1 {
		t.Fatalf("unexpected counts: chunks=%d stops=%d", chunksSeen.Load(), stopCount.Load())
	}
}
