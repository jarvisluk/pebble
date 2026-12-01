package channel

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"bot-hub/internal/desktop"
)

const (
	wsFrameH264Key   byte = 0x02
	wsFrameH264Delta byte = 0x03
	wsFrameHEVCKey   byte = 0x04
	wsFrameHEVCDelta byte = 0x05
)

type wsClientMsg struct {
	Type        string               `json:"type"`
	Preset      string               `json:"preset,omitempty"`
	BitrateKbps int                  `json:"kbps,omitempty"`
	Event       desktop.UnifiedInput `json:"event,omitempty"`
}

func resolveWSProfileUpdate(curPreset, maxPreset, rawWant string) (nextCur, nextMax string, reconfigure bool) {
	want := strings.ToLower(strings.TrimSpace(rawWant))
	nextCur = curPreset
	nextMax = maxPreset
	if want == "" || want == "auto" {
		nextMax = "ultra"
		if curPreset == "preview" {
			nextCur = "high"
			reconfigure = true
		}
		return nextCur, nextMax, reconfigure
	}
	resolved, _ := desktop.ResolveVideoPreset(want)
	nextMax = resolved
	if curPreset != resolved {
		nextCur = resolved
		reconfigure = true
	}
	return nextCur, nextMax, reconfigure
}

func (s *HTTPServer) handleDesktopStreamWS(w http.ResponseWriter, r *http.Request) {
	if !s.enforceClientProtocol(w, r) {
		return
	}
	resetCh := s.sseResetChan()
	select {
	case <-resetCh:
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "token rotated"})
		return
	default:
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // Origin is already verified by s.guard.
	})
	if err != nil {
		return
	}
	s.wsWG.Add(1)
	defer s.wsWG.Done()
	defer conn.CloseNow()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Tear down this WebSocket immediately if the API token is rotated or the server shuts down.
	go func() {
		select {
		case <-resetCh:
			cancel()
			_ = conn.Close(websocket.StatusPolicyViolation, "token rotated")
		case <-ctx.Done():
		}
	}()

	target := s.resolveDesktopTarget(r, "")
	spec := desktop.ParseTarget(target)
	selfHostID := s.selfHostID()
	if !spec.IsLocalFor(selfHostID) {
		s.serveRemoteDesktopWS(ctx, conn, selfHostID, target, spec)
		return
	}
	eng, err := s.localDeskPool().ForSlot(spec.VirtualSlot)
	if err != nil {
		_ = sendWSError(ctx, conn, "", err.Error())
		_ = conn.Close(websocket.StatusUnsupportedData, "unsupported slot")
		return
	}

	reqPreset := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("preset")))
	curPreset := "high"
	maxPreset := "ultra"
	if reqPreset != "" && reqPreset != "auto" {
		resolved, _ := desktop.ResolveVideoPreset(reqPreset)
		curPreset = resolved
		maxPreset = resolved
	}
	reqCodec := desktop.NormalizeVideoCodec(r.URL.Query().Get("codec"))

	var (
		mu           sync.Mutex
		streamCtrl   desktop.StreamControl
		streamCancel context.CancelFunc
		reconfigure  bool
		writeMu      sync.Mutex
	)
	congestionCh := make(chan struct{}, 4)

	writeText := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		wctx, wcancel := context.WithTimeout(ctx, 3*time.Second)
		defer wcancel()
		return conn.Write(wctx, websocket.MessageText, b)
	}

	// Ordered input worker: serialize mouse/keyboard events and guarantee synthetic modifier/button release on disconnect.
	inputSess := desktop.NewInputSession()
	inputCh := make(chan desktop.UnifiedInput, 128)
	inputDone := make(chan struct{})
	defer func() {
		cancel()
		<-inputDone
		if rels := inputSess.ReleaseEvents(); len(rels) > 0 {
			rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
			for _, ev := range rels {
				_ = eng.SendInput(rctx, ev)
			}
			rcancel()
		}
	}()
	go func() {
		defer close(inputDone)
		for {
			select {
			case <-ctx.Done():
				return
			case ev := <-inputCh:
				inputSess.Track(ev)
				ictx, icancel := context.WithTimeout(ctx, 4*time.Second)
				_ = eng.SendInput(ictx, ev)
				icancel()
			}
		}
	}()

	// Reader goroutine: handle input events and manual preset switches.
	go func() {
		defer cancel()
		for {
			_, data, rerr := conn.Read(ctx)
			if rerr != nil {
				return
			}
			var msg wsClientMsg
			if json.Unmarshal(data, &msg) != nil {
				continue
			}
			switch msg.Type {
			case "input":
				ev := msg.Event
				select {
				case inputCh <- ev:
				default:
					// Drop ephemeral mouse moves if input worker is saturated.
					if !strings.EqualFold(ev.Kind, "move") {
						select {
						case inputCh <- ev:
						case <-ctx.Done():
							return
						}
					}
				}
			case "blur":
				for _, rel := range inputSess.ReleaseEvents() {
					select {
					case inputCh <- rel:
					case <-ctx.Done():
						return
					}
				}
			case "keyframe":
				mu.Lock()
				ctrl := streamCtrl
				mu.Unlock()
				if ctrl != nil {
					ctrl.ForceKeyframe()
				}
			case "congestion":
				select {
				case congestionCh <- struct{}{}:
				default:
				}
			case "bitrate":
				if msg.BitrateKbps > 0 {
					mu.Lock()
					ctrl := streamCtrl
					mu.Unlock()
					if ctrl != nil {
						ctrl.SetBitrate(msg.BitrateKbps)
					}
				}
			case "profile":
				var cancelFn context.CancelFunc
				mu.Lock()
				nextCur, nextMax, needReconf := resolveWSProfileUpdate(curPreset, maxPreset, msg.Preset)
				curPreset = nextCur
				maxPreset = nextMax
				if needReconf {
					reconfigure = true
					cancelFn = streamCancel
				}
				mu.Unlock()
				if cancelFn != nil {
					cancelFn()
				}
			}
		}
	}()

	var pktBuf []byte

	for ctx.Err() == nil {
		// Drain any pending congestion triggers.
		for {
			select {
			case <-congestionCh:
			default:
				goto drained
			}
		}
	drained:

		mu.Lock()
		preset := curPreset
		sctx, scancel := context.WithCancel(ctx)
		streamCancel = scancel
		streamCtrl = nil
		reconfigure = false
		mu.Unlock()

		_, baseCfg := desktop.ResolveVideoPreset(preset)
		curBitrateKbps := baseCfg.BitrateKbps
		minBitrateKbps := max(500, baseCfg.BitrateKbps/3)
		activeCodec := reqCodec

		frameCh := make(chan desktop.H264Chunk, 2)
		writeErrCh := make(chan error, 1)
		steppedForCongestion := false

		// Non-blocking writer goroutine: drains frameCh, adapts bitrate smoothly, and avoids blocking encoder.
		writerDone := make(chan struct{})
		go func() {
			defer close(writerDone)
			slowWrites := 0
			lastCongestAt := time.Time{}
			lastSmoothAt := time.Now()
			notifyBitrate := func(kbps int) {
				_ = writeText(map[string]any{
					"type":        "bitrate",
					"preset":      preset,
					"bitrateKbps": kbps,
				})
			}
			applyCongestion := func() bool {
				now := time.Now()
				if !lastCongestAt.IsZero() && now.Sub(lastCongestAt) < 1200*time.Millisecond {
					return false
				}
				lastCongestAt = now
				lastSmoothAt = now
				mu.Lock()
				ctrl := streamCtrl
				mu.Unlock()
				if ctrl != nil && curBitrateKbps > minBitrateKbps {
					curBitrateKbps = max(minBitrateKbps, (curBitrateKbps*7)/10)
					ctrl.SetBitrate(curBitrateKbps)
					notifyBitrate(curBitrateKbps)
					return false
				}
				mu.Lock()
				if next, ok := desktop.StepDownPreset(curPreset); ok {
					curPreset = next
					steppedForCongestion = true
					mu.Unlock()
					scancel()
					return true
				}
				mu.Unlock()
				return false
			}

			for {
				select {
				case <-sctx.Done():
					return
				case <-congestionCh:
					if applyCongestion() {
						return
					}
				case chunk, ok := <-frameCh:
					if !ok {
						return
					}
					select {
					case <-congestionCh:
						if applyCongestion() {
							return
						}
					default:
					}

					needLen := 1 + len(chunk.Data)
					if cap(pktBuf) < needLen {
						pktBuf = make([]byte, needLen)
					} else {
						pktBuf = pktBuf[:needLen]
					}
					mu.Lock()
					codec := activeCodec
					mu.Unlock()
					if codec == "hevc" {
						if chunk.Key {
							pktBuf[0] = wsFrameHEVCKey
						} else {
							pktBuf[0] = wsFrameHEVCDelta
						}
					} else {
						if chunk.Key {
							pktBuf[0] = wsFrameH264Key
						} else {
							pktBuf[0] = wsFrameH264Delta
						}
					}
					copy(pktBuf[1:], chunk.Data)

					t0 := time.Now()
					writeMu.Lock()
					wctx, wcancel := context.WithTimeout(sctx, 3*time.Second)
					werr := conn.Write(wctx, websocket.MessageBinary, pktBuf)
					wcancel()
					writeMu.Unlock()
					if werr != nil {
						select {
						case writeErrCh <- werr:
						default:
						}
						scancel()
						return
					}

					dur := time.Since(t0)
					if dur > 200*time.Millisecond {
						slowWrites = 3
						lastSmoothAt = time.Now()
					} else if dur > 60*time.Millisecond {
						slowWrites++
						lastSmoothAt = time.Now()
					} else {
						if dur > 20*time.Millisecond {
							lastSmoothAt = time.Now()
						}
						slowWrites = 0
					}

					if slowWrites >= 3 {
						slowWrites = 0
						if applyCongestion() {
							return
						}
					} else if time.Since(lastSmoothAt) >= 5*time.Second {
						mu.Lock()
						ctrl := streamCtrl
						mu.Unlock()
						if ctrl != nil && curBitrateKbps < baseCfg.BitrateKbps {
							curBitrateKbps = min(baseCfg.BitrateKbps, (curBitrateKbps*13)/10)
							ctrl.SetBitrate(curBitrateKbps)
							notifyBitrate(curBitrateKbps)
							lastSmoothAt = time.Now()
						} else if preset != "preview" && preset != "ultra" && time.Since(lastSmoothAt) >= 8*time.Second {
							mu.Lock()
							maxP := maxPreset
							if next, ok := desktop.StepUpPreset(curPreset); ok && desktop.PresetRank(next) <= desktop.PresetRank(maxP) {
								curPreset = next
								steppedForCongestion = true
								mu.Unlock()
								scancel()
								return
							}
							mu.Unlock()
							lastSmoothAt = time.Now()
						}
					}
				}
			}
		}()

		err := eng.SubscribeVideoStream(
			sctx,
			preset,
			reqCodec,
			func(meta desktop.H264Meta) error {
				mu.Lock()
				if meta.Codec != "" {
					activeCodec = meta.Codec
				}
				codec := activeCodec
				mu.Unlock()
				return writeText(map[string]any{
					"type":          "meta",
					"codec":         codec,
					"preset":        meta.Preset,
					"auto":          true,
					"fps":           meta.FPS,
					"bitrateKbps":   meta.BitrateKbps,
					"imageWidth":    meta.Width,
					"imageHeight":   meta.Height,
					"logicalX":      meta.LogicalX,
					"logicalY":      meta.LogicalY,
					"logicalWidth":  meta.LogicalWidth,
					"logicalHeight": meta.LogicalHeight,
					"backend":       meta.Backend,
				})
			},
			func(ctrl desktop.StreamControl) {
				mu.Lock()
				streamCtrl = ctrl
				mu.Unlock()
			},
			func(chunk desktop.H264Chunk) error {
				if sctx.Err() != nil {
					return sctx.Err()
				}
				select {
				case frameCh <- chunk:
					return nil
				default:
					// Drop stale queued non-key frames so real-time latency never builds up.
					dropped := false
					for {
						select {
						case old := <-frameCh:
							if !old.Key {
								dropped = true
							} else {
								if !chunk.Key {
									select {
									case frameCh <- old:
									default:
									}
									return nil
								}
							}
						default:
							goto enqueued
						}
					}
				enqueued:
					if dropped {
						select {
						case congestionCh <- struct{}{}:
						default:
						}
						if !chunk.Key {
							mu.Lock()
							ctrl := streamCtrl
							mu.Unlock()
							if ctrl != nil {
								ctrl.ForceKeyframe()
							}
						}
					}
					select {
					case frameCh <- chunk:
					default:
					}
					return nil
				}
			},
		)
		scancel()
		<-writerDone
		mu.Lock()
		needRestart := steppedForCongestion || reconfigure
		streamCancel = nil
		mu.Unlock()
		select {
		case werr := <-writeErrCh:
			if err == nil || errors.Is(err, context.Canceled) {
				err = werr
			}
		default:
		}

		if ctx.Err() != nil {
			break
		}
		// Restart triggered by auto-adaptation or client profile change.
		if needRestart {
			continue
		}
		if err != nil {
			code := ""
			if desktop.IsScreenRecordingDeniedError(err) {
				code = "screen_recording_denied"
			}
			_ = writeText(map[string]any{
				"type":  "error",
				"code":  code,
				"error": err.Error(),
			})
			_ = conn.Close(websocket.StatusInternalError, "stream failed")
			return
		}
	}
}

func (s *HTTPServer) serveRemoteDesktopWS(
	parentCtx context.Context,
	conn *websocket.Conn,
	selfHostID string,
	target string,
	spec desktop.TargetSpec,
) {
	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	var writeMu sync.Mutex
	writeText := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		wctx, wcancel := context.WithTimeout(ctx, 3*time.Second)
		defer wcancel()
		return conn.Write(wctx, websocket.MessageText, b)
	}
	writeJPEG := func(jpegBytes []byte) error {
		pkt := make([]byte, 1+len(jpegBytes))
		pkt[0] = wsSoloFrameJPEG
		copy(pkt[1:], jpegBytes)
		writeMu.Lock()
		defer writeMu.Unlock()
		wctx, wcancel := context.WithTimeout(ctx, 3*time.Second)
		defer wcancel()
		return conn.Write(wctx, websocket.MessageBinary, pkt)
	}

	sendRemoteInput := func(ictx context.Context, ev desktop.UnifiedInput) {
		if spec.IsPeerHost(selfHostID) {
			_ = s.callPeerDesktopJSON(ictx, spec.HostID, http.MethodPost, "/api/peer/desktop/input", withSlotInput(ev, spec.VirtualSlot), nil)
			return
		}
		_ = s.callRemoteDesktop(ictx, spec.NodeID, "desktop_input", withSlotInput(ev, spec.VirtualSlot), 4*time.Second, nil)
	}

	inputSess := desktop.NewInputSession()
	inputCh := make(chan desktop.UnifiedInput, 128)
	inputDone := make(chan struct{})
	defer func() {
		cancel()
		<-inputDone
		if rels := inputSess.ReleaseEvents(); len(rels) > 0 {
			rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
			for _, ev := range rels {
				sendRemoteInput(rctx, ev)
			}
			rcancel()
		}
	}()
	go func() {
		defer close(inputDone)
		for {
			select {
			case <-ctx.Done():
				return
			case ev := <-inputCh:
				inputSess.Track(ev)
				ictx, icancel := context.WithTimeout(ctx, 4*time.Second)
				sendRemoteInput(ictx, ev)
				icancel()
			}
		}
	}()

	go func() {
		defer cancel()
		for {
			_, data, rerr := conn.Read(ctx)
			if rerr != nil {
				return
			}
			var msg wsClientMsg
			if json.Unmarshal(data, &msg) != nil {
				continue
			}
			switch msg.Type {
			case "input":
				ev := msg.Event
				select {
				case inputCh <- ev:
				default:
					if !strings.EqualFold(ev.Kind, "move") {
						select {
						case inputCh <- ev:
						case <-ctx.Done():
							return
						}
					}
				}
			case "blur":
				for _, rel := range inputSess.ReleaseEvents() {
					select {
					case inputCh <- rel:
					case <-ctx.Done():
						return
					}
				}
			}
		}
	}()

	lastHash := ""
	sentMeta := false
	ticker := time.NewTicker(160 * time.Millisecond)
	defer ticker.Stop()

	for {
		fctx, fcancel := context.WithTimeout(ctx, 5*time.Second)
		jpegBytes, hash, stateStr, unchanged, ferr := s.fetchGridThumb(fctx, selfHostID, target, 1440, 75, lastHash)
		fcancel()

		if ctx.Err() != nil {
			return
		}
		if ferr != nil {
			code := ""
			if stateStr == "permission_denied" {
				code = "screen_recording_denied"
			}
			_ = writeText(map[string]any{
				"type":   "target_state",
				"target": target,
				"state":  stateStr,
				"code":   code,
				"error":  ferr.Error(),
			})
		} else {
			if !sentMeta {
				sentMeta = true
				_ = writeText(map[string]any{
					"type":    "meta",
					"codec":   "jpeg",
					"preset":  "medium",
					"fps":     6,
					"backend": "remote/ws-jpeg",
				})
			}
			if !unchanged && len(jpegBytes) > 0 {
				lastHash = hash
				if werr := writeJPEG(jpegBytes); werr != nil {
					return
				}
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func sendWSError(ctx context.Context, conn *websocket.Conn, code, msg string) error {
	b, _ := json.Marshal(map[string]any{
		"type":  "error",
		"code":  code,
		"error": msg,
	})
	wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return conn.Write(wctx, websocket.MessageText, b)
}
