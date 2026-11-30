package desktop

import (
	"context"
	"encoding/base64"
	"errors"
	"hash/fnv"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrVirtualScreenAsleep indicates a virtual screen is frozen or stopped and must not be auto-woken by grid polling.
var ErrVirtualScreenAsleep = errors.New("virtual screen is asleep")

// FrameIfAwake captures a frame only if the screen is already awake (never wakes frozen/stopped virtual slots).
// Returns (frame, hash, powerState, err). When asleep, err is ErrVirtualScreenAsleep and powerState is "frozen"|"stopped".
func (e *Engine) FrameIfAwake(ctx context.Context, maxDim, quality int) (*FrameResult, string, PowerState, error) {
	if e == nil {
		return nil, "", PowerStopped, errors.New("desktop engine unavailable")
	}
	if e.vm != nil {
		vst := e.vm.Status()
		if vst.Virtual && vst.PowerState != PowerRunning {
			return nil, "", vst.PowerState, ErrVirtualScreenAsleep
		}
	}
	fr, err := e.Frame(ctx, "", maxDim, quality)
	if err != nil {
		return nil, "", PowerRunning, err
	}
	return fr, FrameHash(fr.JPEGBase64), PowerRunning, nil
}

// FrameHash computes a fast 64-bit content hash over encoded frame bytes so unchanged screens emit 0 bytes.
func FrameHash(b64 string) string {
	if b64 == "" {
		return ""
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(b64))
	return strconv.FormatUint(h.Sum64(), 16)
}

// FrameBytesHash computes a fast 64-bit content hash over raw JPEG/WebP frame bytes.
func FrameBytesHash(data []byte) string {
	if len(data) == 0 {
		return ""
	}
	h := fnv.New64a()
	_, _ = h.Write(data)
	return strconv.FormatUint(h.Sum64(), 16)
}

// DecodeFrameBytes decodes a FrameResult's base64 JPEG into raw bytes.
func DecodeFrameBytes(fr *FrameResult) ([]byte, error) {
	if fr == nil || fr.JPEGBase64 == "" {
		return nil, errors.New("empty frame")
	}
	return base64.StdEncoding.DecodeString(fr.JPEGBase64)
}

type streamHubKey struct {
	codec  string
	preset string
}

type streamSubscriber struct {
	id         uint64
	ch         chan H264Chunk
	metaCh     chan H264Meta
	needIDR    atomic.Bool
	lastMetaOK bool
}

type sharedVideoStream struct {
	key             streamHubKey
	mu              sync.Mutex
	subs            map[uint64]*streamSubscriber
	meta            *H264Meta
	ctrl            StreamControl
	cancel          context.CancelFunc
	done            chan struct{}
	err             error
	lastKeyReqAt    time.Time
	graceTimer      *time.Timer
}

// StreamHub multiplexes one shared hardware/ffmpeg encoder per (codec, preset) across multiple viewers,
// preventing duplicate SCStream/VTCompressionSession/ffmpeg processes and isolating slow subscribers.
type StreamHub struct {
	mu      sync.Mutex
	nextID  uint64
	streams map[streamHubKey]*sharedVideoStream
	startFn func(ctx context.Context, preset, codec string, onMeta func(H264Meta) error, onReady func(StreamControl), onChunk func(H264Chunk) error) error
	grace   time.Duration
}

// NewStreamHub creates a StreamHub backed by startFn (typically Engine.StartVideoStream).
func NewStreamHub(startFn func(ctx context.Context, preset, codec string, onMeta func(H264Meta) error, onReady func(StreamControl), onChunk func(H264Chunk) error) error) *StreamHub {
	return &StreamHub{
		streams: make(map[streamHubKey]*sharedVideoStream),
		startFn: startFn,
		grace:   0,
	}
}

// ActiveStreamCount reports how many shared encoders are currently running (useful in tests & metrics).
func (h *StreamHub) ActiveStreamCount() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.streams)
}

// Close cancels all active shared encoders.
func (h *StreamHub) Close() {
	if h == nil {
		return
	}
	h.mu.Lock()
	list := make([]*sharedVideoStream, 0, len(h.streams))
	for k, st := range h.streams {
		list = append(list, st)
		delete(h.streams, k)
	}
	h.mu.Unlock()
	for _, st := range list {
		st.mu.Lock()
		if st.graceTimer != nil {
			st.graceTimer.Stop()
			st.graceTimer = nil
		}
		cancel := st.cancel
		st.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}
}

// Subscribe attaches a viewer to the shared (codec, preset) encoder, starting it if needed,
// and streams metadata and Annex-B access units until ctx is cancelled or the encoder exits.
func (h *StreamHub) Subscribe(
	ctx context.Context,
	preset string,
	codec string,
	onMeta func(H264Meta) error,
	onReady func(StreamControl),
	onChunk func(H264Chunk) error,
) error {
	if h == nil || h.startFn == nil {
		return errors.New("stream hub unavailable")
	}
	presetName, _ := ResolveVideoPreset(preset)
	codecName := NormalizeVideoCodec(codec)
	key := streamHubKey{codec: codecName, preset: presetName}

	sub := &streamSubscriber{
		ch:     make(chan H264Chunk, 2),
		metaCh: make(chan H264Meta, 1),
	}
	sub.needIDR.Store(true)

	h.mu.Lock()
	h.nextID++
	sub.id = h.nextID
	st := h.streams[key]
	created := false
	if st == nil {
		sctx, scancel := context.WithCancel(context.Background())
		st = &sharedVideoStream{
			key:    key,
			subs:   make(map[uint64]*streamSubscriber),
			cancel: scancel,
			done:   make(chan struct{}),
		}
		h.streams[key] = st
		created = true
		go h.runShared(sctx, st)
	}
	st.mu.Lock()
	if st.graceTimer != nil {
		st.graceTimer.Stop()
		st.graceTimer = nil
	}
	st.subs[sub.id] = sub
	cachedMeta := st.meta
	cachedCtrl := st.ctrl
	st.mu.Unlock()
	h.mu.Unlock()

	defer h.unsubscribe(key, st, sub.id)

	if cachedMeta != nil && onMeta != nil {
		if err := onMeta(*cachedMeta); err != nil {
			return err
		}
		sub.lastMetaOK = true
	}
	if cachedCtrl != nil {
		if onReady != nil {
			onReady(cachedCtrl)
		}
		if !created {
			// Request an IDR keyframe so late-joining viewers decode immediately.
			st.requestKeyframeRateLimited(150 * time.Millisecond)
		}
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-st.done:
			st.mu.Lock()
			err := st.err
			st.mu.Unlock()
			return err
		case meta := <-sub.metaCh:
			if onMeta != nil {
				if err := onMeta(meta); err != nil {
					return err
				}
			}
			sub.lastMetaOK = true
			st.mu.Lock()
			ctrl := st.ctrl
			st.mu.Unlock()
			if ctrl != nil && onReady != nil {
				onReady(ctrl)
			}
		case chunk := <-sub.ch:
			if !sub.lastMetaOK {
				st.mu.Lock()
				m := st.meta
				ctrl := st.ctrl
				st.mu.Unlock()
				if m != nil && onMeta != nil {
					if err := onMeta(*m); err != nil {
						return err
					}
					sub.lastMetaOK = true
				}
				if ctrl != nil && onReady != nil {
					onReady(ctrl)
				}
			}
			if onChunk != nil {
				if err := onChunk(chunk); err != nil {
					return err
				}
			}
		}
	}
}

func (st *sharedVideoStream) requestKeyframeRateLimited(minGap time.Duration) {
	st.mu.Lock()
	ctrl := st.ctrl
	now := time.Now()
	if ctrl == nil || (!st.lastKeyReqAt.IsZero() && now.Sub(st.lastKeyReqAt) < minGap) {
		st.mu.Unlock()
		return
	}
	st.lastKeyReqAt = now
	st.mu.Unlock()
	ctrl.ForceKeyframe()
}

func (h *StreamHub) runShared(ctx context.Context, st *sharedVideoStream) {
	defer func() {
		h.mu.Lock()
		if h.streams[st.key] == st {
			delete(h.streams, st.key)
		}
		h.mu.Unlock()
		close(st.done)
	}()

	err := h.startFn(
		ctx,
		st.key.preset,
		st.key.codec,
		func(meta H264Meta) error {
			m := meta
			st.mu.Lock()
			st.meta = &m
			for _, sub := range st.subs {
				select {
				case sub.metaCh <- m:
				default:
				}
			}
			st.mu.Unlock()
			return nil
		},
		func(ctrl StreamControl) {
			st.mu.Lock()
			st.ctrl = ctrl
			st.mu.Unlock()
		},
		func(chunk H264Chunk) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			needKeyframe := false
			st.mu.Lock()
			for _, sub := range st.subs {
				if sub.needIDR.Load() {
					if !chunk.Key {
						continue
					}
					sub.needIDR.Store(false)
				}
				select {
				case sub.ch <- chunk:
				default:
					if chunk.Key {
						// Drain stale frame and deliver keyframe so decoder recovers cleanly.
						select {
						case <-sub.ch:
						default:
						}
						select {
						case sub.ch <- chunk:
						default:
							sub.needIDR.Store(true)
							needKeyframe = true
						}
					} else {
						// Slow subscriber: drop delta and wait for next IDR without blocking other viewers.
						sub.needIDR.Store(true)
						needKeyframe = true
					}
				}
			}
			st.mu.Unlock()
			if needKeyframe {
				st.requestKeyframeRateLimited(1500 * time.Millisecond)
			}
			return nil
		},
	)
	st.mu.Lock()
	st.err = err
	st.mu.Unlock()
}

func (h *StreamHub) unsubscribe(key streamHubKey, st *sharedVideoStream, subID uint64) {
	h.mu.Lock()
	st.mu.Lock()
	delete(st.subs, subID)
	empty := len(st.subs) == 0
	var cancel context.CancelFunc
	if empty {
		if h.grace <= 0 {
			if h.streams[key] == st {
				delete(h.streams, key)
			}
			cancel = st.cancel
		} else if st.graceTimer == nil {
			st.graceTimer = time.AfterFunc(h.grace, func() {
				h.mu.Lock()
				st.mu.Lock()
				stillEmpty := len(st.subs) == 0
				var c context.CancelFunc
				if stillEmpty {
					if h.streams[key] == st {
						delete(h.streams, key)
					}
					c = st.cancel
				}
				st.graceTimer = nil
				st.mu.Unlock()
				h.mu.Unlock()
				if c != nil {
					c()
				}
			})
		}
	}
	st.mu.Unlock()
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// SubscribeVideoStream attaches a viewer to the Engine's shared StreamHub encoder.
func (e *Engine) SubscribeVideoStream(
	ctx context.Context,
	preset string,
	codec string,
	onMeta func(H264Meta) error,
	onReady func(StreamControl),
	onChunk func(H264Chunk) error,
) error {
	if e == nil {
		return errors.New("desktop engine unavailable")
	}
	return e.ensureStreamHub().Subscribe(ctx, preset, codec, onMeta, onReady, onChunk)
}

func (e *Engine) ensureStreamHub() *StreamHub {
	e.hubMu.Lock()
	defer e.hubMu.Unlock()
	if e.streamHub == nil {
		e.streamHub = NewStreamHub(e.StartVideoStream)
	}
	return e.streamHub
}

// InputSession tracks held modifier keys and mouse buttons for one client stream so
// focus loss, tab switch, or disconnect always injects synthetic release events.
type InputSession struct {
	mu          sync.Mutex
	heldMods    map[string]bool
	heldButtons map[string]bool
}

func NewInputSession() *InputSession {
	return &InputSession{
		heldMods:    make(map[string]bool),
		heldButtons: make(map[string]bool),
	}
}

// Track records held modifiers/buttons from an outgoing UnifiedInput event.
func (s *InputSession) Track(ev UnifiedInput) {
	if s == nil {
		return
	}
	kind := strings.ToLower(strings.TrimSpace(ev.Kind))
	s.mu.Lock()
	defer s.mu.Unlock()
	switch kind {
	case "down":
		btn := strings.ToLower(strings.TrimSpace(ev.Button))
		if btn == "" {
			btn = "left"
		}
		s.heldButtons[btn] = true
	case "up":
		btn := strings.ToLower(strings.TrimSpace(ev.Button))
		if btn == "" {
			btn = "left"
		}
		delete(s.heldButtons, btn)
	case "keydown":
		if mod := canonicalModifierKey(ev.Key, ev.Code); mod != "" {
			s.heldMods[mod] = true
		}
	case "keyup":
		if mod := canonicalModifierKey(ev.Key, ev.Code); mod != "" {
			delete(s.heldMods, mod)
		}
	}
}

// ReleaseEvents returns synthetic keyup and mouseup events for all currently held keys/buttons
// and clears the session's tracked state.
func (s *InputSession) ReleaseEvents() []UnifiedInput {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.heldMods) == 0 && len(s.heldButtons) == 0 {
		return nil
	}
	out := make([]UnifiedInput, 0, len(s.heldMods)+len(s.heldButtons))
	for btn := range s.heldButtons {
		out = append(out, UnifiedInput{Kind: "up", Button: btn})
		delete(s.heldButtons, btn)
	}
	for mod := range s.heldMods {
		out = append(out, UnifiedInput{Kind: "keyup", Key: mod, Code: mod})
		delete(s.heldMods, mod)
	}
	return out
}

func canonicalModifierKey(key, code string) string {
	for _, raw := range []string{key, code} {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "meta", "metaleft", "metaright", "cmd", "command", "super", "os":
			return "Meta"
		case "control", "controlleft", "controlright", "ctrl":
			return "Control"
		case "alt", "altleft", "altright", "option":
			return "Alt"
		case "shift", "shiftleft", "shiftright":
			return "Shift"
		}
	}
	return ""
}
