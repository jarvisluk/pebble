//go:build darwin && cgo

package desktop

/*
#cgo CFLAGS: -fobjc-arc -x objective-c
#cgo LDFLAGS: -framework ScreenCaptureKit -framework VideoToolbox -framework CoreMedia -framework CoreVideo -framework CoreGraphics -framework Foundation
#include <stdlib.h>
#include "sck_darwin.h"
*/
import "C"

import (
	"context"
	"errors"
	"runtime/cgo"
	"sync"
	"sync/atomic"
	"unsafe"
)

type sckSession struct {
	mu      sync.Mutex
	cbMu    sync.RWMutex
	ptr     unsafe.Pointer
	closed  atomic.Bool
	onChunk func(H264Chunk) error
	errCh   chan error

	setBitrateFn    func(unsafe.Pointer, int)
	forceKeyframeFn func(unsafe.Pointer)
	stopFn          func(unsafe.Pointer)
}

var (
	sckStartFn         = cgoSCKStart
	sckSetBitrateFn    = cgoSCKSetBitrate
	sckForceKeyframeFn = cgoSCKForceKeyframe
	sckStopFn          = cgoSCKStop
)

func cgoSCKStart(handle cgo.Handle, w, h, fps, bitrateKbps, isHEVC int) (unsafe.Pointer, error) {
	var errPtr *C.char
	ptr := C.bh_sck_start(
		C.uintptr_t(handle),
		C.int(w),
		C.int(h),
		C.int(fps),
		C.int(bitrateKbps),
		C.int(isHEVC),
		&errPtr,
	)
	if ptr == nil {
		msg := "ScreenCaptureKit start failed"
		if errPtr != nil {
			msg = C.GoString(errPtr)
			C.free(unsafe.Pointer(errPtr))
		}
		return nil, errors.New(msg)
	}
	return ptr, nil
}

func cgoSCKSetBitrate(ptr unsafe.Pointer, kbps int) {
	C.bh_sck_set_bitrate(ptr, C.int(kbps))
}

func cgoSCKForceKeyframe(ptr unsafe.Pointer) {
	C.bh_sck_force_keyframe(ptr)
}

func cgoSCKStop(ptr unsafe.Pointer) {
	C.bh_sck_stop(ptr)
}

//export goSCKOnFrame
func goSCKOnFrame(handle C.uintptr_t, data unsafe.Pointer, length C.int, isKey C.int) {
	if handle == 0 || data == nil || length <= 0 {
		return
	}
	h := cgo.Handle(handle)
	sess, ok := h.Value().(*sckSession)
	if !ok || sess == nil || sess.closed.Load() {
		return
	}
	buf := C.GoBytes(data, length)
	sess.deliverFrame(buf, isKey != 0)
}

func (s *sckSession) deliverFrame(buf []byte, isKey bool) {
	s.cbMu.RLock()
	defer s.cbMu.RUnlock()
	if s.closed.Load() || s.onChunk == nil {
		return
	}
	if err := s.onChunk(H264Chunk{
		Data: buf,
		Key:  isKey,
	}); err != nil {
		select {
		case s.errCh <- err:
		default:
		}
	}
}

func (s *sckSession) SetBitrate(kbps int) {
	if kbps <= 0 || s.closed.Load() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() || s.ptr == nil {
		return
	}
	fn := s.setBitrateFn
	if fn == nil {
		fn = cgoSCKSetBitrate
	}
	fn(s.ptr, kbps)
}

func (s *sckSession) ForceKeyframe() {
	if s.closed.Load() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() || s.ptr == nil {
		return
	}
	fn := s.forceKeyframeFn
	if fn == nil {
		fn = cgoSCKForceKeyframe
	}
	fn(s.ptr)
}

func (s *sckSession) stop() {
	s.closed.Store(true)
	// Drain any in-flight goSCKOnFrame -> onChunk callbacks before acquiring s.mu
	// so re-entrant ForceKeyframe/SetBitrate calls from onChunk cannot deadlock
	// against bh_sck_stop draining sampleQueue and VideoToolbox.
	s.cbMu.Lock()
	s.cbMu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.ptr
	s.ptr = nil
	if p != nil {
		fn := s.stopFn
		if fn == nil {
			fn = cgoSCKStop
		}
		fn(p)
	}
}

func nativeCaptureAvailable() bool {
	return true
}

func startNativeVideoStream(
	ctx context.Context,
	w, h, fps, bitrateKbps int,
	codec string,
	onReady func(StreamControl),
	onChunk func(H264Chunk) error,
) error {
	sess := &sckSession{
		onChunk:         onChunk,
		errCh:           make(chan error, 1),
		setBitrateFn:    sckSetBitrateFn,
		forceKeyframeFn: sckForceKeyframeFn,
		stopFn:          sckStopFn,
	}
	handle := cgo.NewHandle(sess)
	defer handle.Delete()

	isHEVC := 0
	if codec == "hevc" {
		isHEVC = 1
	}

	ptr, err := sckStartFn(handle, w, h, fps, bitrateKbps, isHEVC)
	if err != nil {
		return err
	}

	sess.mu.Lock()
	sess.ptr = ptr
	sess.mu.Unlock()
	defer sess.stop()

	if onReady != nil {
		onReady(sess)
	}

	var retErr error
	select {
	case <-ctx.Done():
		retErr = ctx.Err()
	case err := <-sess.errCh:
		retErr = err
	}

	sess.stop()
	return retErr
}
