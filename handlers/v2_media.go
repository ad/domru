package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ad/domru/go2rtc"
	"github.com/ad/domru/media"
	"github.com/ad/domru/proptech"
)

func (h *Handler) v2CameraStreamHandler(w http.ResponseWriter, r *http.Request) {
	cameraID := strings.TrimSpace(r.PathValue("cameraID"))
	if cameraID == "" {
		writeJSONError(w, http.StatusBadRequest, "cameraID is required")
		return
	}
	q := r.URL.Query()
	placeID := firstNonEmpty(q.Get("placeID"), q.Get("place_id"), h.placeForCamera(cameraID))
	wantRedirect := q.Get("redirect") == "1" || strings.EqualFold(q.Get("redirect"), "true")

	acc, err := h.resolveV2Account(r, placeID, cameraID, "")
	if err != nil {
		writeProptechError(w, err)
		return
	}

	streamURL, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) (string, error) {
		return h.ProptechClient().QueryCameraStream(r.Context(), creds, placeID, cameraID)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}

	if wantRedirect {
		http.Redirect(w, r, streamURL, http.StatusFound)
		return
	}

	rtspURL := ""
	if h.isGo2RTCEnabled() {
		sm := h.StreamManager()
		target := go2rtc.CameraTarget{
			CameraID:  cameraID,
			AccountID: acc.ID,
			PlaceID:   placeID,
		}
		if _, ensureErr := sm.EnsureStreamWithURL(r.Context(), target, streamURL); ensureErr != nil {
			log.Printf("go2rtc on-demand EnsureStream failed for camera %s: %v", cameraID, ensureErr)
		} else if client := sm.Client(); client != nil {
			rtspURL = client.SanitizedRTSPURL(go2rtc.StreamName(cameraID))
		}
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSONPayload(w, http.StatusOK, map[string]any{
		"url":      streamURL,
		"rtsp_url": rtspURL,
	})
}

func (h *Handler) v2CameraArchiveStreamHandler(w http.ResponseWriter, r *http.Request) {
	cameraID := strings.TrimSpace(r.PathValue("cameraID"))
	if cameraID == "" {
		writeJSONError(w, http.StatusBadRequest, "cameraID is required")
		return
	}
	q := r.URL.Query()
	tsStr := firstNonEmpty(q.Get("ts"), q.Get("TS"))
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil || ts <= 0 {
		writeJSONError(w, http.StatusBadRequest, "valid positive ts parameter is required")
		return
	}
	tz := 0
	if tzStr := firstNonEmpty(q.Get("tz"), q.Get("TZ")); tzStr != "" {
		v, tzErr := strconv.Atoi(tzStr)
		if tzErr != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid tz parameter")
			return
		}
		tz = v
	}

	placeID := firstNonEmpty(q.Get("placeID"), q.Get("place_id"), h.placeForCamera(cameraID))
	wantRedirect := q.Get("redirect") == "1" || strings.EqualFold(q.Get("redirect"), "true")

	acc, err := h.resolveV2Account(r, placeID, cameraID, "")
	if err != nil {
		writeProptechError(w, err)
		return
	}

	streamURL, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) (string, error) {
		return h.ProptechClient().QueryCameraArchiveStream(r.Context(), creds, placeID, cameraID, ts, tz)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}

	if wantRedirect {
		http.Redirect(w, r, streamURL, http.StatusFound)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSONPayload(w, http.StatusOK, map[string]any{
		"url": streamURL,
	})
}

func (h *Handler) v2StartArchiveHLSHandler(w http.ResponseWriter, r *http.Request) {
	cameraID := strings.TrimSpace(r.PathValue("cameraID"))
	if cameraID == "" {
		writeJSONError(w, http.StatusBadRequest, "cameraID is required")
		return
	}

	q := r.URL.Query()
	tsStr := firstNonEmpty(q.Get("ts"), q.Get("TS"))
	tzStr := firstNonEmpty(q.Get("tz"), q.Get("TZ"))
	placeID := firstNonEmpty(q.Get("placeID"), q.Get("place_id"))

	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, maxV2RequestBytes)
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_request_body")
			return
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 {
			var body struct {
				TS           json.RawMessage `json:"ts"`
				TZ           json.RawMessage `json:"tz"`
				PlaceID      json.RawMessage `json:"place_id"`
				PlaceIDCamel json.RawMessage `json:"placeID"`
			}
			if err := json.Unmarshal(trimmed, &body); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid_json")
				return
			}
			if tsStr == "" {
				tsStr = jsonScalarString(body.TS)
			}
			if tzStr == "" {
				tzStr = jsonScalarString(body.TZ)
			}
			if placeID == "" {
				placeID = firstNonEmpty(jsonScalarString(body.PlaceID), jsonScalarString(body.PlaceIDCamel))
			}
		}
	}

	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil || ts <= 0 {
		writeJSONError(w, http.StatusBadRequest, "valid positive ts parameter is required")
		return
	}
	tz := 0
	if tzStr != "" {
		v, tzErr := strconv.Atoi(tzStr)
		if tzErr != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid tz parameter")
			return
		}
		tz = v
	}

	if placeID == "" {
		placeID = h.placeForCamera(cameraID)
	}

	acc, err := h.resolveV2Account(r, placeID, cameraID, "")
	if err != nil {
		writeProptechError(w, err)
		return
	}

	streamURL, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) (string, error) {
		return h.ProptechClient().QueryCameraArchiveStream(r.Context(), creds, placeID, cameraID, ts, tz)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}

	sessionID, err := h.ArchiveHLS().StartSession(r.Context(), streamURL)
	if err != nil {
		switch {
		case errors.Is(err, media.ErrArchiveHLSClosed):
			writeJSONError(w, http.StatusServiceUnavailable, "archive_hls_unavailable")
		default:
			writeJSONError(w, http.StatusBadGateway, "failed_to_start_archive_hls")
		}
		return
	}

	playlistURL := fmt.Sprintf(
		"/v2/cameras/%s/archive/hls/%s/%s",
		url.PathEscape(cameraID),
		url.PathEscape(sessionID),
		media.HLSPlaylistFileName,
	)

	w.Header().Set("Cache-Control", "no-store")
	writeJSONPayload(w, http.StatusCreated, map[string]any{
		"session_id":   sessionID,
		"playlist_url": playlistURL,
	})
}

func (h *Handler) v2ServeArchiveHLSHandler(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSpace(r.PathValue("sessionID"))
	fileName := strings.TrimSpace(r.PathValue("file"))
	if sessionID == "" || fileName == "" {
		writeJSONError(w, http.StatusBadRequest, "sessionID and file are required")
		return
	}
	h.ArchiveHLS().ServeFile(w, r, sessionID, fileName)
}

func (h *Handler) v2StopArchiveHLSHandler(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSpace(r.PathValue("sessionID"))
	if sessionID == "" {
		writeJSONError(w, http.StatusBadRequest, "sessionID is required")
		return
	}
	if !h.ArchiveHLS().StopSession(sessionID) {
		writeJSONError(w, http.StatusNotFound, "archive_hls_session_not_found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) v2EventDownloadHandler(w http.ResponseWriter, r *http.Request) {
	eventID := strings.TrimSpace(r.PathValue("eventID"))
	if eventID == "" {
		writeJSONError(w, http.StatusBadRequest, "eventID is required")
		return
	}
	q := r.URL.Query()
	placeID := firstNonEmpty(q.Get("placeID"), q.Get("place_id"))

	acc, err := h.resolveV2Account(r, placeID, "", "")
	if err != nil {
		writeProptechError(w, err)
		return
	}

	mint := func(ctx context.Context) (string, error) {
		return withProptechRefresh(ctx, h, acc, func(creds proptech.Credentials) (string, error) {
			return h.ProptechClient().QueryEventDownload(ctx, creds, placeID, eventID)
		})
	}
	// Clip preparation and transfer can exceed the default HTTP write timeout.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(media.DefaultPrepareBudget + media.DefaultUpstreamTimeout + time.Minute))
	h.ClipProxy().ServeClip(w, r, acc.ID, eventID, mint)
}

func (h *Handler) v2Go2RTCStatusHandler(w http.ResponseWriter, r *http.Request) {
	status := h.StreamManager().Status(r.Context())
	writeJSONPayload(w, http.StatusOK, status)
}

func (h *Handler) v2Go2RTCSyncHandler(w http.ResponseWriter, r *http.Request) {
	if !h.isGo2RTCEnabled() {
		writeJSONError(w, http.StatusBadRequest, "go2rtc_disabled")
		return
	}
	status, err := h.syncGo2RTCCameras(r.Context())
	if err != nil {
		if errors.Is(err, go2rtc.ErrDisabled) {
			writeJSONError(w, http.StatusBadRequest, "go2rtc_disabled")
			return
		}
		writeJSONPayload(w, http.StatusBadGateway, map[string]any{
			"error":  "go2rtc_sync_failed",
			"status": status,
		})
		return
	}
	writeJSONPayload(w, http.StatusOK, status)
}
