package handlers

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ad/domru/sip"
	"github.com/gorilla/websocket"
)

const (
	downlinkCodec           = "PCMU"
	downlinkSampleRate      = 8000
	downlinkFrameMS         = 20
	downlinkBatchFrames     = 2
	downlinkPartialDeadline = 40 * time.Millisecond
	downlinkQueueCap        = 64
	callWSWriteTimeout      = 5 * time.Second

	defaultUplinkSampleRate = 48000
	maxUplinkFrameBytes     = 64 * 1024
)

func (h *Handler) callWSUpgrader() websocket.Upgrader {
	return websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		CheckOrigin:     h.checkWSOrigin,
	}
}

func (h *Handler) v2CallsStateHandler(w http.ResponseWriter, _ *http.Request) {
	writeJSONPayload(w, http.StatusOK, h.CallController().State())
}

func (h *Handler) v2CallsAnswerHandler(w http.ResponseWriter, r *http.Request) {
	callID := strings.TrimSpace(r.PathValue("callID"))
	cc := h.CallController()
	if err := cc.Answer(r.Context(), callID); err != nil {
		writeCallControlError(w, err)
		return
	}
	writeJSONPayload(w, http.StatusOK, cc.State())
}

func (h *Handler) v2CallsHangupHandler(w http.ResponseWriter, r *http.Request) {
	callID := strings.TrimSpace(r.PathValue("callID"))
	cc := h.CallController()
	if err := cc.Hangup(r.Context(), callID); err != nil {
		writeCallControlError(w, err)
		return
	}
	writeJSONPayload(w, http.StatusOK, cc.State())
}

func writeCallControlError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, sip.ErrNoActiveCall):
		writeJSONError(w, http.StatusNotFound, "no_active_call")
	case errors.Is(err, sip.ErrCallAlreadyActive):
		writeJSONError(w, http.StatusConflict, "call_already_active")
	case errors.Is(err, sip.ErrCallIDMismatch):
		writeJSONError(w, http.StatusConflict, "call_id_mismatch")
	case errors.Is(err, sip.ErrMissingFCMToken), errors.Is(err, sip.ErrMissingMinter):
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
	default:
		writeJSONError(w, http.StatusBadGateway, "call_control_failed")
	}
}

func (h *Handler) v2EventsSSEHandler(w http.ResponseWriter, r *http.Request) {
	// Disable any server-level WriteTimeout for long-lived SSE streaming.
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})
	h.EventHub().SubscribeSSE(w, r)
}

func (h *Handler) v2EventsWSHandler(w http.ResponseWriter, r *http.Request) {
	h.EventHub().SubscribeWS(w, r)
}

type downlinkAudioPayload struct {
	Codec      string `json:"codec"`
	SampleRate int    `json:"sample_rate"`
	FrameMS    int    `json:"frame_ms"`
	Data       string `json:"data"`
}

// v2CallDownlinkWSHandler streams guest G.711 PCMU downlink audio over WebSocket
// in 2-frame (40ms) JSON batches (with a 40ms partial-batch flush deadline),
// emitting {"ended":true} when the call ends. Mirrors downlink_ws.py.
func (h *Handler) v2CallDownlinkWSHandler(w http.ResponseWriter, r *http.Request) {
	cc := h.CallController()
	state := cc.State()
	if state.Phase != sip.PhaseActive && state.Phase != sip.PhaseConnecting {
		writeJSONError(w, http.StatusConflict, "no_active_call")
		return
	}

	upgrader := h.callWSUpgrader()
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	frameCh := make(chan []byte, downlinkQueueCap)
	endCh := make(chan struct{})
	var endOnce sync.Once

	unsub := cc.AddDownlinkSink(
		func(frame []byte) {
			if len(frame) == 0 {
				return
			}
			cp := make([]byte, len(frame))
			copy(cp, frame)
			select {
			case frameCh <- cp:
			default:
				// Drop frame if client lags behind rather than stalling RTP receive loop.
			}
		},
		func() {
			endOnce.Do(func() { close(endCh) })
		},
	)

	conn.SetReadLimit(4096)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	defer func() {
		unsub()
		_ = conn.Close()
		<-readDone
	}()

	var (
		buf        []byte
		frameCount int
		timer      *time.Timer
		timerC     <-chan time.Time
	)

	stopTimer := func() {
		if timer != nil {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer = nil
			timerC = nil
		}
	}
	defer stopTimer()

	initialCodec := state.Codec
	if initialCodec == "" {
		initialCodec = sip.CodecName(state.PayloadType)
	}

	flush := func() error {
		stopTimer()
		if len(buf) == 0 {
			return nil
		}
		codec := cc.State().Codec
		if codec == "" {
			codec = initialCodec
		}
		if codec == "" {
			codec = downlinkCodec
		}
		payload, err := json.Marshal(downlinkAudioPayload{
			Codec:      codec,
			SampleRate: downlinkSampleRate,
			FrameMS:    downlinkFrameMS,
			Data:       base64.StdEncoding.EncodeToString(buf),
		})
		buf = buf[:0]
		frameCount = 0
		if err != nil {
			return err
		}
		_ = conn.SetWriteDeadline(time.Now().Add(callWSWriteTimeout))
		return conn.WriteMessage(websocket.TextMessage, payload)
	}

	reqDone := r.Context().Done()
	for {
		select {
		case <-readDone:
			return
		case <-reqDone:
			return
		case frame := <-frameCh:
			buf = append(buf, frame...)
			frameCount++
			if frameCount >= downlinkBatchFrames {
				if err := flush(); err != nil {
					return
				}
			} else if timer == nil {
				timer = time.NewTimer(downlinkPartialDeadline)
				timerC = timer.C
			}
		case <-timerC:
			timer = nil
			timerC = nil
			if err := flush(); err != nil {
				return
			}
		case <-endCh:
			// Drain any already-queued frames before flushing and signalling end.
		drainLoop:
			for {
				select {
				case frame := <-frameCh:
					buf = append(buf, frame...)
					frameCount++
					if frameCount >= downlinkBatchFrames {
						if err := flush(); err != nil {
							return
						}
					}
				default:
					break drainLoop
				}
			}
			if err := flush(); err != nil {
				return
			}
			_ = conn.SetWriteDeadline(time.Now().Add(callWSWriteTimeout))
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"ended":true}`))
			_ = conn.SetWriteDeadline(time.Now().Add(callWSWriteTimeout))
			_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
			return
		}
	}
}

// v2CallUplinkWSHandler accepts binary Int16 little-endian mono PCM microphone
// frames (default 48000 Hz, configurable via ?rate= or ?sample_rate= in
// 8000..192000) and feeds them to CallController.FeedUplink. Mirrors uplink_ws.py.
func (h *Handler) v2CallUplinkWSHandler(w http.ResponseWriter, r *http.Request) {
	sampleRate := defaultUplinkSampleRate
	if rawRate := firstNonEmpty(r.URL.Query().Get("rate"), r.URL.Query().Get("sample_rate")); rawRate != "" {
		parsed, err := strconv.Atoi(rawRate)
		if err != nil || parsed < sip.MinUplinkSampleRate || parsed > sip.MaxUplinkSampleRate {
			writeJSONError(w, http.StatusBadRequest, "invalid_sample_rate")
			return
		}
		sampleRate = parsed
	}

	cc := h.CallController()
	state := cc.State()
	if state.Phase != sip.PhaseActive && state.Phase != sip.PhaseConnecting {
		writeJSONError(w, http.StatusConflict, "no_active_call")
		return
	}

	upgrader := h.callWSUpgrader()
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	var closeOnce sync.Once
	closeConn := func() {
		closeOnce.Do(func() {
			_ = conn.Close()
		})
	}

	unsub := cc.AddDownlinkSink(nil, func() {
		_ = conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, "call ended"),
			time.Now().Add(time.Second),
		)
		closeConn()
	})
	defer func() {
		unsub()
		closeConn()
	}()

	conn.SetReadLimit(maxUplinkFrameBytes)
	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if msgType != websocket.BinaryMessage || len(data) == 0 {
			continue
		}
		cc.FeedUplink(data, sampleRate)
	}
}
