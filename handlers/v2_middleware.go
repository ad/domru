package handlers

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"strings"

	"github.com/ad/domru/notify"
)

const (
	// defaultTrustedIngressProxyIP is the Home Assistant Supervisor Ingress proxy IP.
	defaultTrustedIngressProxyIP = "172.30.32.2"
	v2SessionCookieName          = "domru_v2_session"
	v2SessionCookieMsg           = "domru-v2-session"
)

// SetTrustedIngressProxies overrides the set of remote IP addresses allowed to
// bypass /v2 API-key auth and WebSocket Origin checks when X-Ingress-Path is set.
func (h *Handler) SetTrustedIngressProxies(ips []string) {
	next := make(map[string]struct{}, len(ips))
	for _, raw := range ips {
		ip := parseRemoteIP(raw)
		if ip != "" {
			next[ip] = struct{}{}
		}
	}
	rt := h.v2
	rt.mu.Lock()
	rt.trustedIngressProxies = next
	rt.mu.Unlock()
}

func parseRemoteIP(addr string) string {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return ""
	}
	host := trimmed
	if h, _, err := net.SplitHostPort(trimmed); err == nil {
		host = h
	}
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	ip := net.ParseIP(host)
	if ip == nil {
		return ""
	}
	return ip.String()
}

func (h *Handler) isTrustedIngressRequest(r *http.Request) bool {
	if r == nil || strings.TrimSpace(r.Header.Get("X-Ingress-Path")) == "" {
		return false
	}
	remoteIP := parseRemoteIP(r.RemoteAddr)
	if remoteIP == "" {
		return false
	}
	rt := h.v2
	rt.mu.Lock()
	_, ok := rt.trustedIngressProxies[remoteIP]
	rt.mu.Unlock()
	return ok
}

func (h *Handler) checkWSOrigin(r *http.Request) bool {
	if h.isTrustedIngressRequest(r) {
		return true
	}
	return notify.CheckSameOrigin(r)
}

func v2SessionCookieValue(apiKey string) string {
	mac := hmac.New(sha256.New, []byte(apiKey))
	_, _ = mac.Write([]byte(v2SessionCookieMsg))
	return hex.EncodeToString(mac.Sum(nil))
}

// wrapV2 wraps a /v2/... HTTP or WebSocket handler with optional API-key auth.
//
// Rules (R1.2):
//   - When settings.api_key is empty, unauthenticated LAN access is allowed.
//   - Requests proxied from a trusted Home Assistant Ingress IP (default
//     172.30.32.2) with X-Ingress-Path present bypass the API key check so the
//     built-in Web UI works seamlessly.
//   - Otherwise, requires Authorization: Bearer <key>, X-API-Key: <key>, or a
//     valid HttpOnly domru_v2_session cookie checked via constant-time comparison,
//     returning 401 Unauthorized on failure.
func (h *Handler) wrapV2(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		apiKey := h.Store.Settings().APIKey
		if apiKey != "" && !h.isTrustedIngressRequest(r) {
			if !matchesAPIKey(r, apiKey) {
				w.Header().Set("WWW-Authenticate", "Bearer")
				writeJSONError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
		}
		next(w, r)
	}
}

func matchesAPIKeyHeader(r *http.Request, expected string) bool {
	if expected == "" {
		return true
	}

	if xKey := r.Header.Get("X-API-Key"); xKey != "" {
		if subtle.ConstantTimeCompare([]byte(xKey), []byte(expected)) == 1 {
			return true
		}
	}

	if auth := strings.TrimSpace(r.Header.Get("Authorization")); len(auth) > 7 {
		if strings.EqualFold(auth[:7], "Bearer ") {
			token := strings.TrimSpace(auth[7:])
			if subtle.ConstantTimeCompare([]byte(token), []byte(expected)) == 1 {
				return true
			}
		}
	}

	return false
}

func matchesAPIKey(r *http.Request, expected string) bool {
	if matchesAPIKeyHeader(r, expected) {
		return true
	}

	if c, err := r.Cookie(v2SessionCookieName); err == nil && c.Value != "" {
		want := v2SessionCookieValue(expected)
		if subtle.ConstantTimeCompare([]byte(c.Value), []byte(want)) == 1 {
			return true
		}
	}

	return false
}

// v2CreateSessionHandler exchanges a valid X-API-Key or Authorization: Bearer
// header for an HttpOnly SameSite=Strict session cookie (domru_v2_session) so
// LAN browsers can authenticate WebSockets, <img> snapshots, and HLS playback.
func (h *Handler) v2CreateSessionHandler(w http.ResponseWriter, r *http.Request) {
	apiKey := h.Store.Settings().APIKey
	if apiKey == "" {
		writeJSONPayload(w, http.StatusOK, map[string]any{
			"status":        "ok",
			"auth_required": false,
		})
		return
	}
	if !matchesAPIKeyHeader(r, apiKey) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     v2SessionCookieName,
		Value:    v2SessionCookieValue(apiKey),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil,
	})
	writeJSONPayload(w, http.StatusOK, map[string]any{
		"status":        "ok",
		"auth_required": true,
	})
}

// v2DeleteSessionHandler clears the domru_v2_session cookie.
func (h *Handler) v2DeleteSessionHandler(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     v2SessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil,
	})
	w.WriteHeader(http.StatusNoContent)
}

// registerV2Routes registers all /v2/... HTTP and WebSocket endpoints behind
// the optional API-key auth middleware.
func (h *Handler) registerV2Routes(mux *http.ServeMux) {
	// Browser session cookie exchange (unwrapped; validates API key directly)
	mux.HandleFunc("POST /v2/auth/session", h.v2CreateSessionHandler)
	mux.HandleFunc("DELETE /v2/auth/session", h.v2DeleteSessionHandler)

	// Status & runtime settings
	mux.HandleFunc("GET /v2/status", h.wrapV2(h.v2StatusHandler))
	mux.HandleFunc("GET /v2/settings", h.wrapV2(h.v2GetSettingsHandler))
	mux.HandleFunc("PUT /v2/settings", h.wrapV2(h.v2PutSettingsHandler))

	// Places, finances, access controls, cameras, door, snapshots, DND, events
	mux.HandleFunc("GET /v2/places", h.wrapV2(h.v2PlacesHandler))
	mux.HandleFunc("GET /v2/places/{placeID}/finances", h.wrapV2(h.v2PlaceFinancesHandler))
	mux.HandleFunc("GET /v2/places/{placeID}/accesscontrols", h.wrapV2(h.v2PlaceAccessControlsHandler))
	mux.HandleFunc("GET /v2/places/{placeID}/cameras", h.wrapV2(h.v2PlaceCamerasHandler))
	mux.HandleFunc("GET /v2/cameras", h.wrapV2(h.v2CamerasHandler))

	mux.HandleFunc("POST /v2/door", h.wrapV2(h.v2DoorHandler))
	mux.HandleFunc("GET /v2/door", h.wrapV2(h.v2DoorHandler))

	mux.HandleFunc("GET /v2/cameras/{cameraID}/snapshot", h.wrapV2(h.v2CameraSnapshotHandler))
	mux.HandleFunc("GET /v2/places/{placeID}/accesscontrols/{acID}/snapshot", h.wrapV2(h.v2AccessControlSnapshotHandler))

	mux.HandleFunc("GET /v2/places/{placeID}/dnd", h.wrapV2(h.v2GetDNDHandler))
	mux.HandleFunc("POST /v2/places/{placeID}/dnd", h.wrapV2(h.v2PostDNDHandler))

	mux.HandleFunc("GET /v2/events", h.wrapV2(h.v2EventsHandler))
	mux.HandleFunc("GET /v2/cameras/{cameraID}/events", h.wrapV2(h.v2CameraEventsHandler))

	// Streams, archive HLS, MP4 clip proxy, go2rtc
	mux.HandleFunc("GET /v2/cameras/{cameraID}/stream", h.wrapV2(h.v2CameraStreamHandler))
	mux.HandleFunc("GET /v2/cameras/{cameraID}/archive/stream", h.wrapV2(h.v2CameraArchiveStreamHandler))
	mux.HandleFunc("POST /v2/cameras/{cameraID}/archive/hls", h.wrapV2(h.v2StartArchiveHLSHandler))
	mux.HandleFunc("GET /v2/cameras/{cameraID}/archive/hls/{sessionID}/{file}", h.wrapV2(h.v2ServeArchiveHLSHandler))
	mux.HandleFunc("HEAD /v2/cameras/{cameraID}/archive/hls/{sessionID}/{file}", h.wrapV2(h.v2ServeArchiveHLSHandler))
	mux.HandleFunc("DELETE /v2/cameras/{cameraID}/archive/hls/{sessionID}", h.wrapV2(h.v2StopArchiveHLSHandler))

	mux.HandleFunc("GET /v2/events/{eventID}/download", h.wrapV2(h.v2EventDownloadHandler))
	mux.HandleFunc("HEAD /v2/events/{eventID}/download", h.wrapV2(h.v2EventDownloadHandler))

	mux.HandleFunc("GET /v2/go2rtc/status", h.wrapV2(h.v2Go2RTCStatusHandler))
	mux.HandleFunc("POST /v2/go2rtc/sync", h.wrapV2(h.v2Go2RTCSyncHandler))

	// Temporal codes, home invites, temporary passes
	mux.HandleFunc("GET /v2/accesscontrols/{acID}/temporal-code", h.wrapV2(h.v2TemporalCodeHandler))
	mux.HandleFunc("POST /v2/places/{placeID}/invite", h.wrapV2(h.v2CreateInviteHandler))
	mux.HandleFunc("GET /v2/places/{placeID}/temp-passes/meta", h.wrapV2(h.v2TempPassesMetaHandler))
	mux.HandleFunc("GET /v2/places/{placeID}/temp-passes", h.wrapV2(h.v2ListTempPassesHandler))
	mux.HandleFunc("POST /v2/places/{placeID}/temp-passes", h.wrapV2(h.v2CreateTempPassHandler))
	mux.HandleFunc("DELETE /v2/places/{placeID}/temp-passes/{passID}", h.wrapV2(h.v2DeleteTempPassHandler))

	// Calls & realtime event/audio streams
	mux.HandleFunc("GET /v2/calls/state", h.wrapV2(h.v2CallsStateHandler))
	mux.HandleFunc("POST /v2/calls/answer", h.wrapV2(h.v2CallsAnswerHandler))
	mux.HandleFunc("POST /v2/calls/{callID}/answer", h.wrapV2(h.v2CallsAnswerHandler))
	mux.HandleFunc("POST /v2/calls/hangup", h.wrapV2(h.v2CallsHangupHandler))
	mux.HandleFunc("POST /v2/calls/{callID}/hangup", h.wrapV2(h.v2CallsHangupHandler))

	mux.HandleFunc("GET /v2/events/stream", h.wrapV2(h.v2EventsSSEHandler))
	mux.HandleFunc("GET /v2/ws", h.wrapV2(h.v2EventsWSHandler))
	mux.HandleFunc("GET /v2/ws/call/downlink", h.wrapV2(h.v2CallDownlinkWSHandler))
	mux.HandleFunc("GET /v2/ws/call/uplink", h.wrapV2(h.v2CallUplinkWSHandler))
}

func writeJSONPayload(w http.ResponseWriter, status int, payload any) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(payload); err != nil {
		log.Printf("encode v2 JSON response: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "internal_server_error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}
