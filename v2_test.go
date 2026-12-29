package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ad/domru/config"
	"github.com/ad/domru/fcm"
	"github.com/ad/domru/go2rtc"
	"github.com/ad/domru/handlers"
	"github.com/ad/domru/media"
	"github.com/ad/domru/notify"
	"github.com/ad/domru/proptech"
	"github.com/ad/domru/sip"
	"github.com/gorilla/websocket"
)

func boolPtr(b bool) *bool { return &b }

func newV2TestEnv(t *testing.T, upstream http.Handler) (*config.Store, *handlers.Handler, *http.ServeMux) {
	t.Helper()
	store, h, mux, _ := newTestServer(t, upstream)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h.Shutdown(ctx)
	})
	return store, h, mux
}

func makeMinimalValidMP4() []byte {
	var buf bytes.Buffer
	writeBox := func(kind string, payload []byte) {
		size := uint32(8 + len(payload))
		var hdr [8]byte
		binary.BigEndian.PutUint32(hdr[0:4], size)
		copy(hdr[4:8], kind)
		buf.Write(hdr[:])
		buf.Write(payload)
	}
	writeBox("ftyp", []byte("isom\x00\x00\x02\x00isommp41"))
	writeBox("mdat", bytes.Repeat([]byte{0x42}, 64))
	writeBox("moov", []byte("mvhd-mock-payload"))
	return buf.Bytes()
}

// --- 1. API-Key Middleware & HA Ingress Bypass ----------------------------- //

func TestV2AuthMiddleware(t *testing.T) {
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/v3/subscriber-places":
			_, _ = w.Write([]byte(`{"data":[{"id":1,"place":{"id":1001,"operatorId":2}}]}`))
		case handlers.API_SUBSCRIBER_PLACES:
			_, _ = w.Write([]byte(`{"data":[{"id":1,"place":{"id":1001}}]}`))
		default:
			http.NotFound(w, r)
		}
	})

	store, h, mux := newV2TestEnv(t, upstream)
	_, err := store.Add(config.Account{
		Name:     "Main",
		Login:    79111111111,
		Operator: 2,
		Token:    "tok-main",
		UUID:     "uuid-main",
		Enabled:  true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Default (empty api_key): unauthenticated LAN access allowed.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with empty api_key, got %d: %s", rec.Code, rec.Body.String())
	}

	// Configure API key.
	if _, err := store.UpdateSettings(func(s *config.Settings) {
		s.APIKey = "secret-lan-key-123"
	}); err != nil {
		t.Fatal(err)
	}

	// Missing key -> 401.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/places", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without key, got %d", rec.Code)
	}
	if rec.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("expected WWW-Authenticate: Bearer, got %q", rec.Header().Get("WWW-Authenticate"))
	}

	// Wrong key -> 401.
	req := httptest.NewRequest(http.MethodGet, "/v2/places", nil)
	req.Header.Set("X-API-Key", "wrong-key")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong X-API-Key, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/v2/places", nil)
	req.Header.Set("Authorization", "Bearer wrong-key")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong Bearer, got %d", rec.Code)
	}

	// Valid X-API-Key -> 200.
	req = httptest.NewRequest(http.MethodGet, "/v2/places", nil)
	req.Header.Set("X-API-Key", "secret-lan-key-123")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid X-API-Key, got %d: %s", rec.Code, rec.Body.String())
	}

	// Valid Authorization: Bearer -> 200.
	req = httptest.NewRequest(http.MethodGet, "/v2/places", nil)
	req.Header.Set("Authorization", "Bearer secret-lan-key-123")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid Bearer, got %d: %s", rec.Code, rec.Body.String())
	}

	// Trusted HA Ingress bypass (172.30.32.2) -> 200 without API key.
	req = httptest.NewRequest(http.MethodGet, "/v2/status", nil)
	req.RemoteAddr = "172.30.32.2:12345"
	req.Header.Set("X-Ingress-Path", "/api/hassio_ingress/abcdef")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with trusted HA Ingress bypass, got %d: %s", rec.Code, rec.Body.String())
	}

	// Spoofed X-Ingress-Path from an untrusted LAN IP -> MUST return 401!
	req = httptest.NewRequest(http.MethodGet, "/v2/status", nil)
	req.RemoteAddr = "192.168.1.50:12345"
	req.Header.Set("X-Ingress-Path", "/api/hassio_ingress/spoofed")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for spoofed X-Ingress-Path from LAN IP, got %d: %s", rec.Code, rec.Body.String())
	}

	// Custom trusted proxy configured via SetTrustedIngressProxies -> 200.
	h.SetTrustedIngressProxies([]string{"172.30.32.2", "10.0.0.5"})
	req = httptest.NewRequest(http.MethodGet, "/v2/status", nil)
	req.RemoteAddr = "10.0.0.5:54321"
	req.Header.Set("X-Ingress-Path", "/api/hassio_ingress/custom")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for custom trusted proxy, got %d", rec.Code)
	}
	h.SetTrustedIngressProxies([]string{"172.30.32.2"})

	// POST /v2/auth/session with wrong key -> 401.
	req = httptest.NewRequest(http.MethodPost, "/v2/auth/session", nil)
	req.Header.Set("X-API-Key", "wrong-key")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on POST /v2/auth/session with wrong key, got %d", rec.Code)
	}

	// POST /v2/auth/session with valid key -> 200 and HttpOnly SameSite=Strict cookie.
	req = httptest.NewRequest(http.MethodPost, "/v2/auth/session", nil)
	req.Header.Set("X-API-Key", "secret-lan-key-123")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on POST /v2/auth/session, got %d: %s", rec.Code, rec.Body.String())
	}
	var sessionCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "domru_v2_session" {
			sessionCookie = c
			break
		}
	}
	if sessionCookie == nil || sessionCookie.Value == "" || !sessionCookie.HttpOnly || sessionCookie.SameSite != http.SameSiteStrictMode || sessionCookie.Path != "/" {
		t.Fatalf("unexpected session cookie: %+v", sessionCookie)
	}

	// Session cookie authenticates HTTP /v2/places without X-API-Key header.
	req = httptest.NewRequest(http.MethodGet, "/v2/places", nil)
	req.AddCookie(sessionCookie)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on HTTP /v2/places with session cookie, got %d: %s", rec.Code, rec.Body.String())
	}

	// Session cookie also authenticates real WebSocket /v2/ws upgrade!
	ts := httptest.NewServer(mux)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v2/ws"
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{
		"Cookie": []string{sessionCookie.Name + "=" + sessionCookie.Value},
	})
	if err != nil {
		t.Fatalf("expected /v2/ws upgrade with domru_v2_session cookie to succeed, got %v", err)
	}
	_ = wsConn.Close()

	// DELETE /v2/auth/session clears cookie.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v2/auth/session", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 on DELETE /v2/auth/session, got %d", rec.Code)
	}
	var clearedCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "domru_v2_session" {
			clearedCookie = c
			break
		}
	}
	if clearedCookie == nil || clearedCookie.MaxAge >= 0 {
		t.Fatalf("expected cleared cookie with MaxAge < 0, got %+v", clearedCookie)
	}

	// WebSocket & SSE routes also enforce API key.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/ws", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on /v2/ws without key, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/events/stream", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on /v2/events/stream without key, got %d", rec.Code)
	}

	// Legacy route remains accessible without API key.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/places", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected legacy /places 200 even with api_key set, got %d", rec.Code)
	}
}

func TestV2WebSocketCheckOriginCSWSH(t *testing.T) {
	_, h, mux := newV2TestEnv(t, http.NotFoundHandler())
	ts := httptest.NewServer(mux)
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v2/ws"

	// Cross-origin Origin rejected with 403.
	_, respEvil, err := websocket.DefaultDialer.Dial(wsURL, http.Header{
		"Origin": []string{"https://evil.example"},
	})
	if err == nil {
		t.Fatalf("expected cross-origin /v2/ws dial to fail")
	}
	if respEvil == nil || respEvil.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin /v2/ws status = %v, want 403", respEvil)
	}

	// Matching Origin succeeds.
	connSame, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{
		"Origin": []string{ts.URL},
	})
	if err != nil {
		t.Fatalf("same-origin /v2/ws dial failed: %v", err)
	}
	_ = connSame.Close()

	// Empty Origin succeeds.
	connEmpty, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("empty-origin /v2/ws dial failed: %v", err)
	}
	_ = connEmpty.Close()

	// Trusted HA Ingress proxy allowed even with different Origin header.
	h.SetTrustedIngressProxies([]string{"127.0.0.1", "::1"})
	connIngress, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{
		"Origin":         []string{"https://ha.local:8123"},
		"X-Ingress-Path": []string{"/api/hassio_ingress/tok"},
	})
	if err != nil {
		t.Fatalf("trusted HA Ingress /v2/ws dial failed: %v", err)
	}
	_ = connIngress.Close()
}

// --- 2. Settings Masking, Validation, Live-Update & Status ----------------- //

func TestV2SettingsMaskingValidationAndLiveUpdate(t *testing.T) {
	var (
		whMu   sync.Mutex
		whBody []byte
		whSig  string
		whDone = make(chan struct{}, 2)
	)
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		whMu.Lock()
		whBody = b
		whSig = r.Header.Get(notify.SignatureHeader)
		whMu.Unlock()
		w.WriteHeader(http.StatusOK)
		select {
		case whDone <- struct{}{}:
		default:
		}
	}))
	defer webhookSrv.Close()

	store, h, mux := newV2TestEnv(t, http.NotFoundHandler())
	_, _ = store.Add(config.Account{
		Name:         "Home",
		Login:        79111111111,
		Operator:     1,
		Token:        "super-secret-access-token",
		RefreshToken: "super-secret-refresh-token",
		UUID:         "uuid-1",
		Enabled:      true,
	})

	if _, err := store.UpdateSettings(func(s *config.Settings) {
		s.APIKey = "initial-api-key"
		s.Go2RTC = config.Go2RTCSettings{
			Enabled:  false,
			BaseURL:  "http://127.0.0.1:1984",
			Username: "admin",
			Password: "go2rtc-secret-password",
		}
		s.Notifications = config.NotificationSettings{
			WebhookURL:    "http://127.0.0.1:1/old",
			WebhookSecret: "wh-secret-original",
		}
	}); err != nil {
		t.Fatal(err)
	}

	// Ensure EventHub and StreamManager are initialized before PUT /v2/settings.
	hub := h.EventHub()
	_ = h.StreamManager()

	// GET /v2/settings masks all secrets.
	req := httptest.NewRequest(http.MethodGet, "/v2/settings", nil)
	req.Header.Set("X-API-Key", "initial-api-key")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v2/settings failed: %d %s", rec.Code, rec.Body.String())
	}
	rawSettings := rec.Body.String()
	for _, secret := range []string{"initial-api-key", "go2rtc-secret-password", "wh-secret-original"} {
		if strings.Contains(rawSettings, secret) {
			t.Fatalf("GET /v2/settings leaked secret %q: %s", secret, rawSettings)
		}
	}
	var gotSettings map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &gotSettings); err != nil {
		t.Fatal(err)
	}
	if gotSettings["api_key"] != proptech.Redacted || gotSettings["api_key_set"] != true {
		t.Fatalf("unexpected masked api_key: %+v", gotSettings)
	}

	// GET /v2/status exposes sanitized info without secrets.
	req = httptest.NewRequest(http.MethodGet, "/v2/status", nil)
	req.Header.Set("X-API-Key", "initial-api-key")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v2/status failed: %d %s", rec.Code, rec.Body.String())
	}
	rawStatus := rec.Body.String()
	for _, secret := range []string{"initial-api-key", "go2rtc-secret-password", "wh-secret-original", "super-secret-access-token", "super-secret-refresh-token"} {
		if strings.Contains(rawStatus, secret) {
			t.Fatalf("GET /v2/status leaked secret %q: %s", secret, rawStatus)
		}
	}
	if !strings.Contains(rawStatus, `"brand":"ntk"`) {
		t.Fatalf("expected ntk brand in status for operator 1, got %s", rawStatus)
	}

	// Invalid PUT /v2/settings rejected with 400.
	badBody := `{"go2rtc":{"enabled":true,"base_url":"ftp://invalid"}}`
	req = httptest.NewRequest(http.MethodPut, "/v2/settings", strings.NewReader(badBody))
	req.Header.Set("X-API-Key", "initial-api-key")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid go2rtc url, got %d: %s", rec.Code, rec.Body.String())
	}

	// PUT /v2/settings with masked secrets preserves unmodified secrets and live-updates webhook URL!
	updateBody := fmt.Sprintf(`{
		"api_key": "***",
		"go2rtc": {"password": "***", "keep_warm": true},
		"notifications": {"webhook_url": %q, "webhook_secret": "***", "ha_events_enabled": false}
	}`, webhookSrv.URL)
	req = httptest.NewRequest(http.MethodPut, "/v2/settings", strings.NewReader(updateBody))
	req.Header.Set("X-API-Key", "initial-api-key")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /v2/settings failed: %d %s", rec.Code, rec.Body.String())
	}

	persisted := store.Settings()
	if persisted.APIKey != "initial-api-key" ||
		persisted.Go2RTC.Password != "go2rtc-secret-password" ||
		persisted.Notifications.WebhookSecret != "wh-secret-original" ||
		!persisted.Go2RTC.KeepWarm ||
		persisted.Notifications.WebhookURL != webhookSrv.URL ||
		persisted.Notifications.IsHAEventsEnabled() {
		t.Fatalf("unexpected persisted settings after masked PUT: %+v", persisted)
	}

	// Verify live EventHub update delivers to the new webhook URL signed with the preserved secret.
	hub.Publish(notify.Event{EventType: notify.EventRing, PlaceID: "1001", AccessControlID: "11"})
	select {
	case <-whDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for live-updated webhook delivery")
	}
	whMu.Lock()
	okSig := notify.VerifySignature("wh-secret-original", whBody, whSig)
	whMu.Unlock()
	if !okSig {
		t.Fatalf("webhook signature verification failed: sig=%q", whSig)
	}

	// Clearing API key via empty string re-opens LAN access.
	req = httptest.NewRequest(http.MethodPut, "/v2/settings", strings.NewReader(`{"api_key":""}`))
	req.Header.Set("X-API-Key", "initial-api-key")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear api_key failed: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 after clearing api_key, got %d", rec.Code)
	}
}

// --- 3. Places, Finances, AccessControls, Cameras, Door, Snapshots --------- //

func TestV2PlacesFinancesAccessControlsCamerasDoorAndSnapshots(t *testing.T) {
	testJPG := makeTestJPEG(t)
	var (
		mu          sync.Mutex
		doorCalls   []string
		snapQueries []string
	)

	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/v3/subscriber-places":
			if r.Header.Get("Authorization") == "Bearer tok-a" {
				_, _ = w.Write([]byte(`{"data":[{"id":1,"place":{"id":1001,"operatorId":2,"address":{"visibleAddress":"Lenina 1"}},"subscriber":{"id":10,"name":"Alice"}}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":2,"place":{"id":2002,"operatorId":1,"address":{"visibleAddress":"Mira 2"}},"subscriber":{"id":20,"name":"Bob"}}]}`))
		case "/api/mh-payment/mobile/v1/finance":
			_, _ = w.Write([]byte(`{"data":{"balance":420.5,"amountSum":null,"blocked":false,"blockType":"NONE"}}`))
		case "/rest/v1/places/1001/accesscontrols":
			_, _ = w.Write([]byte(`{"data":[{"id":50,"name":"Main Gate","externalCameraId":"ac-fallback","entrances":[{"id":501,"name":"Door 1","externalCameraId":"cam-intercom-1","allowOpen":true,"allowVideo":true,"previewAvailable":true,"videoDownloadAvailable":true}]}]}`))
		case "/rest/v1/places/1001/cameras":
			// Duplicate cam-intercom-1 (must lose to intercom rank) + unique place cam.
			_, _ = w.Write([]byte(`{"data":[{"id":"cam-intercom-1","name":"Dup Place"},{"id":"cam-place-1","name":"Hallway","videoDownloadAvailable":true}]}`))
		case "/rest/v2/places/1001/public/cameras":
			_, _ = w.Write([]byte(`{"data":[{"id":"cam-pub-1","name":"Courtyard"},{"id":"cam-pub-hidden","name":"Hidden Yard"}]}`))
		case "/rest/v1/places/1001/screen-sections":
			_, _ = w.Write([]byte(`{"sections":[{"type":"ACCESS_CONTROL_CAMERA","entities":[{"accessControlId":901,"name":"Neighbor 1","externalCameraId":"cam-neighbor-1","allowVideo":true,"serviceActivated":true},{"accessControlId":902,"name":"Disabled Neighbor","externalCameraId":"cam-neighbor-off","allowVideo":true,"serviceActivated":false}]}]}`))
		case "/api/mh-customer/mobile/v1/customers/places/1001/settings/screens":
			_, _ = w.Write([]byte(`{"screens":[{"type":"PUBLIC_CAMERAS","hidden":[{"id":"cam-pub-hidden"}]},{"type":"ACCESS_CONTROLS","hidden":[{"id":"901","type":"NEIGHBORING_ENTRANCE"}]}]}`))
		case "/rest/v1/places/1001/accesscontrols/50/actions",
			"/rest/v1/places/1001/accesscontrols/50/entrances/501/actions":
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			doorCalls = append(doorCalls, r.URL.Path+"|"+string(body))
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status":true}`))
		case "/rest/v1/forpost/cameras/cam-intercom-1/snapshots":
			mu.Lock()
			snapQueries = append(snapQueries, r.URL.RawQuery)
			mu.Unlock()
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(testJPG)
		case "/rest/v1/forpost/cameras/cam-err/snapshots":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"errorCode":"5001","errorMessage":"camera offline"}`))
		case "/rest/v1/places/1001/accesscontrols/50/snapshots":
			mu.Lock()
			snapQueries = append(snapQueries, r.URL.RawQuery)
			mu.Unlock()
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(testJPG)
		default:
			http.NotFound(w, r)
		}
	})

	store, _, mux := newV2TestEnv(t, upstream)
	accA, _ := store.Add(config.Account{Name: "A", Login: 79111111111, Operator: 2, Token: "tok-a", UUID: "uuid-a", Enabled: true})
	_, _ = store.Add(config.Account{Name: "B", Login: 79222222222, Operator: 1, Token: "tok-b", UUID: "uuid-b", Enabled: true})

	// GET /v2/places?accountID=all
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/places?accountID=all", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v2/places?accountID=all failed: %d %s", rec.Code, rec.Body.String())
	}
	var placesResp struct {
		Data []struct {
			AccountID string `json:"account_id"`
			Place     struct {
				ID int64 `json:"id"`
			} `json:"place"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &placesResp); err != nil || len(placesResp.Data) != 2 {
		t.Fatalf("unexpected places response: %s", rec.Body.String())
	}

	// GET /v2/places/1001/finances (nullable amountSum)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/places/1001/finances", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"balance":420.5`) || !strings.Contains(rec.Body.String(), `"amountSum":null`) {
		t.Fatalf("unexpected finances response: %d %s", rec.Code, rec.Body.String())
	}

	// GET /v2/places/1001/accesscontrols
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/places/1001/accesscontrols", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"cam-intercom-1"`) {
		t.Fatalf("unexpected accesscontrols response: %d %s", rec.Code, rec.Body.String())
	}

	// GET /v2/places/1001/cameras (rank dedup + hidden + neighbor separation)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/places/1001/cameras", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v2/places/1001/cameras failed: %d %s", rec.Code, rec.Body.String())
	}
	var camsResp struct {
		Data []struct {
			ID                      string `json:"id"`
			Source                  string `json:"source"`
			Hidden                  bool   `json:"hidden"`
			AccessControlID         *int64 `json:"access_control_id"`
			NeighborAccessControlID *int64 `json:"neighbor_access_control_id"`
			AccountID               string `json:"account_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &camsResp); err != nil {
		t.Fatal(err)
	}
	byID := make(map[string]struct {
		source string
		hidden bool
		acID   *int64
		nACID  *int64
	})
	for _, c := range camsResp.Data {
		if c.AccountID != accA.ID {
			t.Fatalf("unexpected account_id %q", c.AccountID)
		}
		byID[c.ID] = struct {
			source string
			hidden bool
			acID   *int64
			nACID  *int64
		}{c.Source, c.Hidden, c.AccessControlID, c.NeighborAccessControlID}
	}
	if len(byID) != 5 {
		t.Fatalf("expected 5 deduplicated cameras, got %d: %s", len(byID), rec.Body.String())
	}
	if byID["cam-intercom-1"].source != proptech.CameraSourceIntercom {
		t.Fatalf("cam-intercom-1 should win as intercom, got %+v", byID["cam-intercom-1"])
	}
	if !byID["cam-pub-hidden"].hidden || byID["cam-pub-1"].hidden {
		t.Fatalf("unexpected public camera hidden flags: %+v", byID)
	}
	if !byID["cam-neighbor-1"].hidden || byID["cam-neighbor-1"].acID != nil || byID["cam-neighbor-1"].nACID == nil || *byID["cam-neighbor-1"].nACID != 901 {
		t.Fatalf("unexpected neighbor camera mapping: %+v", byID["cam-neighbor-1"])
	}

	// GET /v2/cameras
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/cameras?accountID="+accA.ID, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"cam-place-1"`) {
		t.Fatalf("GET /v2/cameras failed: %d %s", rec.Code, rec.Body.String())
	}

	// POST /v2/door with entranceID (JSON body) and GET /v2/door without entranceID
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v2/door", strings.NewReader(`{"place_id":"1001","access_control_id":"50","entrance_id":"501"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /v2/door failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/door?placeID=1001&accessControlID=50", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v2/door failed: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if len(doorCalls) != 2 ||
		!strings.HasPrefix(doorCalls[0], "/rest/v1/places/1001/accesscontrols/50/entrances/501/actions|") ||
		!strings.HasPrefix(doorCalls[1], "/rest/v1/places/1001/accesscontrols/50/actions|") {
		t.Fatalf("unexpected door calls: %+v", doorCalls)
	}
	mu.Unlock()

	// Snapshots: Forpost camera, AC entrance, error JSON, and ?placeholder=1 JPEG.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/cameras/cam-intercom-1/snapshot?width=640&height=360", nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), testJPG) {
		t.Fatalf("camera snapshot failed: %d len=%d", rec.Code, rec.Body.Len())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/places/1001/accesscontrols/50/snapshot?entranceID=501&width=320&height=180", nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), testJPG) {
		t.Fatalf("AC snapshot failed: %d len=%d", rec.Code, rec.Body.Len())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/cameras/cam-err/snapshot", nil))
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), `"error_code":"5001"`) {
		t.Fatalf("expected JSON error for failed snapshot, got %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/cameras/cam-err/snapshot?placeholder=1", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" || http.DetectContentType(rec.Body.Bytes()) != "image/jpeg" {
		t.Fatalf("expected JPEG placeholder, got %d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}
}

// --- 4. DND, Events Search, Camera Events ---------------------------------- //

func TestV2DNDAndEvents(t *testing.T) {
	var (
		mu              sync.Mutex
		dndState        = `{"do_not_disturb":[{"type":"DO_NOT_DISTURB_ROOT","name":"DND","status":false,"hint":"","editable":true},{"type":"INTERCOM_CALLS","name":"Intercom","status":false,"hint":"","editable":true},{"type":"MANAGEMENT_COMPANY_CALLS","name":"UK","status":true,"hint":"","editable":true}]}`
		postedDND       []proptech.DNDItem
		lastSearchURI   string
		lastSearchBody  string
		lastCamEvQuery  string
	)

	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/mh-customer/mobile/v1/customers/places/1001/settings/do_not_disturb":
			if r.Method == http.MethodGet {
				mu.Lock()
				_, _ = w.Write([]byte(dndState))
				mu.Unlock()
				return
			}
			body, _ := io.ReadAll(r.Body)
			var items []proptech.DNDItem
			if err := json.Unmarshal(body, &items); err != nil {
				http.Error(w, "expected bare array", http.StatusBadRequest)
				return
			}
			mu.Lock()
			postedDND = items
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case "/rest/v1/events/search":
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			lastSearchURI = r.URL.RequestURI()
			lastSearchBody = string(body)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"content":[{"id":"ev-10","placeId":1001,"eventTypeName":"CALL_INCOMING","timestamp":1767225600,"source":{"type":"accessControl","id":50}}],"number":1,"last":true}`))
		case "/rest/v2/forpost/cameras/cam-1/events":
			mu.Lock()
			lastCamEvQuery = r.URL.RawQuery
			mu.Unlock()
			_, _ = w.Write([]byte(`{"data":[{"ID":9001,"CameraID":300,"Time":1767225600,"Duration":25,"EventSubjectID":1,"isAvailable":true,"IsGotoEnabled":true}]}`))
		default:
			http.NotFound(w, r)
		}
	})

	store, _, mux := newV2TestEnv(t, upstream)
	_, _ = store.Add(config.Account{Name: "A", Login: 79111111111, Operator: 2, Token: "tok-a", UUID: "uuid-a", Enabled: true})

	// GET DND
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/places/1001/dnd", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "DO_NOT_DISTURB_ROOT") {
		t.Fatalf("GET DND failed: %d %s", rec.Code, rec.Body.String())
	}

	// POST DND partial update merges full array preserving MANAGEMENT_COMPANY_CALLS=true
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v2/places/1001/dnd", strings.NewReader(`{"DO_NOT_DISTURB_ROOT":true,"INTERCOM_CALLS":true}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST DND failed: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if len(postedDND) != 3 || !postedDND[0].Status || !postedDND[1].Status || !postedDND[2].Status {
		t.Fatalf("expected merged 3-item DND array all true, got %+v", postedDND)
	}
	mu.Unlock()

	// GET /v2/events with comma-separated placeIDs
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/events?placeID=1001,1002&page=1", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ev-10"`) {
		t.Fatalf("GET /v2/events failed: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if lastSearchURI != "/rest/v1/events/search?page=1&sort=occurredAt%2CDESC" || lastSearchBody != `{"placeIds":[1001,1002]}` {
		t.Fatalf("unexpected events search upstream: uri=%q body=%q", lastSearchURI, lastSearchBody)
	}
	mu.Unlock()

	// GET /v2/cameras/cam-1/events
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/cameras/cam-1/events?lowerDate=2026-01-01T00:00:00Z&upperDate=2026-01-01T02:00:00Z&count=50&order=ASC", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"9001"`) {
		t.Fatalf("GET camera events failed: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if !strings.Contains(lastCamEvQuery, "Count=50") || !strings.Contains(lastCamEvQuery, "orderByTime=ASC") {
		t.Fatalf("unexpected camera events query: %q", lastCamEvQuery)
	}
	mu.Unlock()
}

// --- 5. Streams, Archive HLS, and MP4 Clip Proxy --------------------------- //

type fakeHLSProc struct {
	done chan struct{}
	once sync.Once
}

func newFakeHLSProc() *fakeHLSProc { return &fakeHLSProc{done: make(chan struct{})} }
func (p *fakeHLSProc) Wait() error { <-p.done; return nil }
func (p *fakeHLSProc) Kill() error { p.once.Do(func() { close(p.done) }); return nil }

type fakeHLSRunner struct{}

func (fakeHLSRunner) Start(_ context.Context, _ string, args []string) (media.Process, error) {
	// Write playlist & segment into the temp dir extracted from the last ffmpeg arg.
	playlistPath := args[len(args)-1]
	dir := filepath.Dir(playlistPath)
	_ = os.WriteFile(playlistPath, []byte("#EXTM3U\n#EXTINF:2.0,\nseg_00000.ts\n#EXT-X-ENDLIST\n"), 0600)
	_ = os.WriteFile(filepath.Join(dir, "seg_00000.ts"), []byte("FAKE-TS-SEGMENT"), 0600)
	return newFakeHLSProc(), nil
}

func TestV2StreamsArchiveHLSAndClipProxy(t *testing.T) {
	validMP4 := makeMinimalValidMP4()
	var storageHits atomic.Int32

	storageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit := storageHits.Add(1)
		if hit == 1 {
			w.WriteHeader(http.StatusLocked)
			_, _ = w.Write([]byte(`{"errorCode":"102"}`))
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write(validMP4)
	}))
	defer storageSrv.Close()

	var mintCalls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/v1/forpost/cameras/cam-1/video":
			q := r.URL.Query()
			if q.Get("TS") == "999" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"errorCode":"11005","errorMessage":"archive out of range"}`))
				return
			}
			if q.Get("TS") != "" {
				_, _ = w.Write([]byte(`{"data":{"URL":"https://archive.example/cam-1.flv"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"URL":"https://live.example/cam-1.flv"}}`))
		case "/rest/v1/forpost/events/ev-mp4/downloads":
			mintCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"data":%q}`, storageSrv.URL+"/clip.mp4?sig=secret")
		default:
			http.NotFound(w, r)
		}
	})

	store, h, mux := newV2TestEnv(t, upstream)
	_, _ = store.Add(config.Account{Name: "A", Login: 79111111111, Operator: 2, Token: "tok-a", UUID: "uuid-a", Enabled: true})

	h.SetArchiveHLS(media.NewArchiveHLS(media.ArchiveHLSOptions{
		Runner:      fakeHLSRunner{},
		TempBaseDir: t.TempDir(),
	}))
	h.SetClipProxy(media.NewClipProxy(media.ClipProxyOptions{
		HTTPClient:     storageSrv.Client(),
		PrepareBackoff: []time.Duration{5 * time.Millisecond},
		PrepareBudget:  2 * time.Second,
	}))

	// Live stream JSON & redirect
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/cameras/cam-1/stream", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "https://live.example/cam-1.flv") {
		t.Fatalf("live stream JSON failed: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/cameras/cam-1/stream?redirect=1", nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://live.example/cam-1.flv" {
		t.Fatalf("live stream redirect failed: %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}

	// Archive stream success & errorCode 11005 -> 404
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/cameras/cam-1/archive/stream?ts=1767225600&tz=10800", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "https://archive.example/cam-1.flv") {
		t.Fatalf("archive stream failed: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/cameras/cam-1/archive/stream?ts=999", nil))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "archive_out_of_range") {
		t.Fatalf("expected 404 archive_out_of_range, got %d %s", rec.Code, rec.Body.String())
	}

	// Archive HLS session start, playlist/segment serving, path-safety, and delete.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v2/cameras/cam-1/archive/hls", strings.NewReader(`{"ts":1767225600,"tz":10800}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST archive/hls failed: %d %s", rec.Code, rec.Body.String())
	}
	var hlsResp struct {
		SessionID   string `json:"session_id"`
		PlaylistURL string `json:"playlist_url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &hlsResp); err != nil || hlsResp.SessionID == "" {
		t.Fatalf("invalid archive/hls response: %s", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, hlsResp.PlaylistURL, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "#EXTM3U") {
		t.Fatalf("GET playlist failed: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/cameras/cam-1/archive/hls/"+hlsResp.SessionID+"/seg_00000.ts", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "FAKE-TS-SEGMENT" {
		t.Fatalf("GET segment failed: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v2/cameras/cam-1/archive/hls/"+hlsResp.SessionID, nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE archive/hls session failed: %d", rec.Code)
	}

	// Event download via ClipProxy: 423 retry, single mint, 200 + 206 + 416.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/events/ev-mp4/download", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Accept-Ranges") != "bytes" || !bytes.Equal(rec.Body.Bytes(), validMP4) {
		t.Fatalf("clip download failed: %d ar=%q len=%d", rec.Code, rec.Header().Get("Accept-Ranges"), rec.Body.Len())
	}
	if mintCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 mint call across 423 retry, got %d", mintCalls.Load())
	}

	// Range 206 Partial Content (served from cache without re-minting)
	req := httptest.NewRequest(http.MethodGet, "/v2/events/ev-mp4/download", nil)
	req.Header.Set("Range", "bytes=0-15")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || !bytes.Equal(rec.Body.Bytes(), validMP4[:16]) {
		t.Fatalf("expected 206 partial content, got %d len=%d", rec.Code, rec.Body.Len())
	}

	// Range 416 Out of Bounds
	req = httptest.NewRequest(http.MethodGet, "/v2/events/ev-mp4/download", nil)
	req.Header.Set("Range", "bytes=99999-100000")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("expected 416, got %d", rec.Code)
	}
}

// --- 6. Temporal Code, Home Invite, Temporary Passes ----------------------- //

func TestV2TemporalCodeInviteAndTempPasses(t *testing.T) {
	var (
		mu             sync.Mutex
		passes         = []proptech.TempPass{{ID: 700, SharedLinkMessage: "SECRET-BEARER-LINK", Status: "ACTIVE", ExpiredAt: "2026-12-30T10:00:00Z"}}
		deletePayload  string
		inviteHasCT    bool
		inviteBodySize int
	)

	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/v1/temporal-codes":
			if r.URL.Query().Get("accessControlIds") == "50" {
				_, _ = w.Write([]byte(`[{"accessControlId":"50","code":"54321","type":"KEYPAD"}]`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"errorCode":"6000","errorMessage":"not supported"}`))
		case "/api/mh-auth/mobile/v1/guests/link":
			var b []byte
			if r.Body != nil {
				b, _ = io.ReadAll(r.Body)
			}
			mu.Lock()
			inviteHasCT = r.Header.Get("Content-Type") != ""
			inviteBodySize = len(b)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"data":{"link":"https://invite.example/secret-token","message":"Join home"}}`))
		case "/api/mh-temp-pass/mobile/v1/rest/v1/temp-passes/time-to-life":
			if r.URL.Query().Get("placeId") == "9999" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`[3600, 86400]`))
		case "/api/mh-temp-pass/mobile/v1/rest/v1/temp-passes/access-controls":
			_, _ = w.Write([]byte(`[{"id":50,"name":"Front Door"},{"id":51,"name":"Gate"}]`))
		case "/api/mh-temp-pass/mobile/v1/rest/v1/temp-passes":
			if r.Method == http.MethodGet {
				mu.Lock()
				data, _ := json.Marshal(passes)
				mu.Unlock()
				_, _ = w.Write(data)
				return
			}
			if r.Method == http.MethodPost {
				created := proptech.TempPass{
					ID:                701,
					SharedLinkMessage: "ONE-TIME-GUEST-LINK",
					Status:            "ACTIVE",
					ExpiredAt:         "2026-12-30T12:00:00Z",
				}
				mu.Lock()
				passes = append(passes, created)
				mu.Unlock()
				data, _ := json.Marshal(created)
				_, _ = w.Write(data)
				return
			}
		case "/api/mh-temp-pass/mobile/v1/rest/v1/temp-passes/700":
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			deletePayload = string(b)
			filtered := passes[:0]
			for _, p := range passes {
				if p.ID != 700 {
					filtered = append(filtered, p)
				}
			}
			passes = filtered
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	})

	store, _, mux := newV2TestEnv(t, upstream)
	_, _ = store.Add(config.Account{Name: "A", Login: 79111111111, Operator: 2, Token: "tok-a", UUID: "uuid-a", Enabled: true})

	// Temporal code 200 & 500/6000 -> 404
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/accesscontrols/50/temporal-code", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"54321"`) {
		t.Fatalf("temporal-code failed: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/accesscontrols/99/temporal-code", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for errorCode 6000, got %d %s", rec.Code, rec.Body.String())
	}

	// Home invite (empty body, no Content-Type)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v2/places/1001/invite", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "https://invite.example/secret-token") {
		t.Fatalf("invite failed: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if inviteHasCT || inviteBodySize != 0 {
		t.Fatalf("invite should send empty body without Content-Type (ct=%v len=%d)", inviteHasCT, inviteBodySize)
	}
	mu.Unlock()

	// Temp passes meta
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/places/1001/temp-passes/meta", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "3600") || !strings.Contains(rec.Body.String(), "Front Door") {
		t.Fatalf("temp-passes/meta failed: %d %s", rec.Code, rec.Body.String())
	}

	// Temp passes list MUST strip sharedLinkMessage
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/places/1001/temp-passes", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET temp-passes failed: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "SECRET-BEARER-LINK") || strings.Contains(rec.Body.String(), "sharedLinkMessage") {
		t.Fatalf("GET temp-passes leaked sharedLinkMessage: %s", rec.Body.String())
	}

	// POST temp-passes validation: bad TTL -> 400, bad AC ID -> 400, disabled service -> 404
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v2/places/1001/temp-passes", strings.NewReader(`{"ttl":123,"access_control_ids":[50]}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid ttl, got %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v2/places/1001/temp-passes", strings.NewReader(`{"ttl":3600,"access_control_ids":[999]}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid ac id, got %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v2/places/9999/temp-passes", strings.NewReader(`{"ttl":3600}`)))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "TEMP_PASS service not enabled") {
		t.Fatalf("expected 404 temp_pass_unavailable, got %d %s", rec.Code, rec.Body.String())
	}

	// Valid POST temp-passes returns created pass with sharedLinkMessage once
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v2/places/1001/temp-passes", strings.NewReader(`{"ttl":3600,"access_control_ids":[50]}`)))
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), "ONE-TIME-GUEST-LINK") {
		t.Fatalf("POST temp-passes failed: %d %s", rec.Code, rec.Body.String())
	}

	// DELETE temp-passes confirms revocation and passes {"placeId":1001}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v2/places/1001/temp-passes/700", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"revoked"`) {
		t.Fatalf("DELETE temp-passes failed: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if deletePayload != `{"placeId":1001}` {
		t.Fatalf("unexpected delete payload: %q", deletePayload)
	}
	mu.Unlock()
}

// --- 7. go2rtc Status & Sync ----------------------------------------------- //

func TestV2Go2RTCStatusAndSync(t *testing.T) {
	var (
		g2Mu      sync.Mutex
		g2Streams = make(map[string]string)
		g2Preload = make(map[string]bool)
	)
	go2rtcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/streams":
			switch r.Method {
			case http.MethodGet:
				g2Mu.Lock()
				resp := make(map[string]any, len(g2Streams))
				for name, src := range g2Streams {
					resp[name] = map[string]any{
						"producers": []map[string]any{{"url": src, "bytes_recv": 1024}},
						"consumers": []map[string]any{},
					}
				}
				g2Mu.Unlock()
				_ = json.NewEncoder(w).Encode(resp)
			case http.MethodPatch, http.MethodPut:
				name := r.URL.Query().Get("name")
				src := r.URL.Query().Get("src")
				g2Mu.Lock()
				g2Streams[name] = src
				g2Mu.Unlock()
				w.WriteHeader(http.StatusOK)
			case http.MethodDelete:
				name := r.URL.Query().Get("src")
				g2Mu.Lock()
				delete(g2Streams, name)
				g2Mu.Unlock()
				w.WriteHeader(http.StatusOK)
			}
		case "/api/preload":
			switch r.Method {
			case http.MethodGet:
				g2Mu.Lock()
				resp := make(map[string]any, len(g2Preload))
				for name := range g2Preload {
					resp[name] = map[string]any{}
				}
				g2Mu.Unlock()
				_ = json.NewEncoder(w).Encode(resp)
			case http.MethodPut:
				name := r.URL.Query().Get("src")
				g2Mu.Lock()
				g2Preload[name] = true
				g2Mu.Unlock()
				w.WriteHeader(http.StatusOK)
			case http.MethodDelete:
				name := r.URL.Query().Get("src")
				g2Mu.Lock()
				delete(g2Preload, name)
				g2Mu.Unlock()
				w.WriteHeader(http.StatusOK)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer go2rtcSrv.Close()

	var failedPath atomic.Value
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failedPath.Load() == r.URL.Path {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		switch r.URL.Path {
		case "/rest/v3/subscriber-places":
			_, _ = w.Write([]byte(`{"data":[{"id":1,"place":{"id":1001,"operatorId":2}}]}`))
		case "/rest/v1/places/1001/accesscontrols":
			_, _ = w.Write([]byte(`{"data":[{"id":50,"name":"Main","entrances":[{"id":501,"name":"Door","externalCameraId":"cam-g2"}]}]}`))
		case "/rest/v1/places/1001/cameras", "/rest/v2/places/1001/public/cameras":
			_, _ = w.Write([]byte(`{"data":[]}`))
		case "/rest/v1/places/1001/screen-sections":
			_, _ = w.Write([]byte(`{"sections":[]}`))
		case "/api/mh-customer/mobile/v1/customers/places/1001/settings/screens":
			_, _ = w.Write([]byte(`{}`))
		case "/rest/v1/forpost/cameras/cam-g2/video":
			_, _ = w.Write([]byte(`{"data":{"URL":"https://secret-operator-stream.example/cam-g2.flv?token=supersecret"}}`))
		default:
			http.NotFound(w, r)
		}
	})

	store, h, mux := newV2TestEnv(t, upstream)
	_, _ = store.Add(config.Account{Name: "A", Login: 79111111111, Operator: 2, Token: "tok-a", UUID: "uuid-a", Enabled: true})
	_, _ = store.UpdateSettings(func(s *config.Settings) {
		s.Go2RTC = config.Go2RTCSettings{
			Enabled:  true,
			BaseURL:  go2rtcSrv.URL,
			Username: "u",
			Password: "secret-go2rtc-password",
			KeepWarm: true,
		}
	})
	h.SetStreamManager(go2rtc.NewStreamManager(go2rtc.ManagerOptions{
		Settings: store.Settings().Go2RTC,
		Client: go2rtc.NewClient(go2rtc.ClientConfig{
			BaseURL:    go2rtcSrv.URL,
			Username:   "u",
			Password:   "secret-go2rtc-password",
			HTTPClient: go2rtcSrv.Client(),
		}),
		Fetcher: func(ctx context.Context, target go2rtc.CameraTarget) (string, error) {
			return "https://secret-operator-stream.example/" + target.CameraID + ".flv?token=supersecret", nil
		},
		StartupJitterMax: -1,
	}))

	// POST /v2/go2rtc/sync
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v2/go2rtc/sync", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /v2/go2rtc/sync failed: %d %s", rec.Code, rec.Body.String())
	}

	for _, path := range []string{"/rest/v3/subscriber-places", "/rest/v1/places/1001/accesscontrols"} {
		failedPath.Store(path)
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v2/go2rtc/sync", nil))
		if path == "/rest/v3/subscriber-places" && rec.Code != http.StatusBadGateway {
			t.Fatalf("missing discovery failure: %d", rec.Code)
		}
		status := h.StreamManager().Status(t.Context())
		if len(status.Cameras) != 1 || !status.Cameras[0].Eligible || status.Cameras[0].CameraID != "cam-g2" {
			t.Fatalf("lost camera after failure of %s: %+v", path, status.Cameras)
		}
	}

	// GET /v2/go2rtc/status must never expose operator source URLs or go2rtc password.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/go2rtc/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v2/go2rtc/status failed: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"eg_cam-g2"`) || !strings.Contains(body, `"connected":true`) {
		t.Fatalf("expected connected eg_cam-g2 in go2rtc status: %s", body)
	}
	for _, leak := range []string{"secret-operator-stream", "supersecret", "secret-go2rtc-password"} {
		if strings.Contains(body, leak) {
			t.Fatalf("go2rtc status leaked %q: %s", leak, body)
		}
	}
}

func TestV2CameraStreamOnDemandRegistersGo2RTCWithKeepWarmFalse(t *testing.T) {
	var (
		g2Mu          sync.Mutex
		patchedStream = make(map[string]string)
		preloadCalls  atomic.Int32
	)
	go2rtcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/streams":
			if r.Method == http.MethodPatch || r.Method == http.MethodPut {
				g2Mu.Lock()
				patchedStream[r.URL.Query().Get("name")] = r.URL.Query().Get("src")
				g2Mu.Unlock()
				w.WriteHeader(http.StatusOK)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{})
		case "/api/preload":
			if r.Method == http.MethodPut {
				preloadCalls.Add(1)
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer go2rtcSrv.Close()

	var proptechStreamFetches atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/v1/forpost/cameras/cam-ondemand/video" {
			proptechStreamFetches.Add(1)
			_, _ = w.Write([]byte(`{"data":{"URL":"https://live.example/cam-ondemand.flv?sig=tok"}}`))
			return
		}
		http.NotFound(w, r)
	})

	store, h, mux := newV2TestEnv(t, upstream)
	_, _ = store.Add(config.Account{Name: "A", Login: 79111111111, Operator: 2, Token: "tok-a", UUID: "uuid-a", Enabled: true})
	_, _ = store.UpdateSettings(func(s *config.Settings) {
		s.Go2RTC = config.Go2RTCSettings{
			Enabled:  true,
			BaseURL:  go2rtcSrv.URL,
			RTSPHost: "192.168.1.99:8554",
			Username: "g2u",
			Password: "g2-secret-password",
			KeepWarm: false,
		}
	})
	h.SetStreamManager(go2rtc.NewStreamManager(go2rtc.ManagerOptions{
		Settings: store.Settings().Go2RTC,
		Client: go2rtc.NewClient(go2rtc.ClientConfig{
			BaseURL:    go2rtcSrv.URL,
			RTSPHost:   "192.168.1.99:8554",
			Username:   "g2u",
			Password:   "g2-secret-password",
			HTTPClient: go2rtcSrv.Client(),
		}),
	}))

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/cameras/cam-ondemand/stream", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v2/cameras/cam-ondemand/stream failed: %d %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		URL     string `json:"url"`
		RTSPURL string `json:"rtsp_url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal stream response: %v", err)
	}
	if payload.URL != "https://live.example/cam-ondemand.flv?sig=tok" {
		t.Fatalf("unexpected url: %q", payload.URL)
	}
	if payload.RTSPURL != "rtsp://192.168.1.99:8554/eg_cam-ondemand" {
		t.Fatalf("unexpected sanitized rtsp_url: %q", payload.RTSPURL)
	}
	if strings.Contains(rec.Body.String(), "g2-secret-password") {
		t.Fatalf("stream response leaked go2rtc password: %s", rec.Body.String())
	}

	g2Mu.Lock()
	src, registered := patchedStream["eg_cam-ondemand"]
	g2Mu.Unlock()
	if !registered || !strings.Contains(src, "https://live.example/cam-ondemand.flv?sig=tok") {
		t.Fatalf("expected eg_cam-ondemand to be registered in go2rtc on-demand, got registered=%v src=%q", registered, src)
	}
	if preloadCalls.Load() != 0 {
		t.Fatalf("keep_warm=false must NOT enable preload, got %d preload calls", preloadCalls.Load())
	}
	if proptechStreamFetches.Load() != 1 {
		t.Fatalf("expected single Proptech stream fetch (no duplicate fetch), got %d", proptechStreamFetches.Load())
	}
}

// --- 8. Realtime SSE, WS, HA Supervisor & Webhook Fan-Out ------------------ //

func TestV2RealtimeSSEWebSocketHAAndWebhook(t *testing.T) {
	var (
		haMu     sync.Mutex
		haAuth   string
		haPath   string
		haBody   []byte
		haDone   = make(chan struct{}, 2)
		whMu     sync.Mutex
		whSig    string
		whBody   []byte
		whDone   = make(chan struct{}, 2)
	)

	haSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		haMu.Lock()
		haAuth = r.Header.Get("Authorization")
		haPath = r.URL.Path
		haBody = b
		haMu.Unlock()
		w.WriteHeader(http.StatusOK)
		select {
		case haDone <- struct{}{}:
		default:
		}
	}))
	defer haSrv.Close()

	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		whMu.Lock()
		whSig = r.Header.Get(notify.SignatureHeader)
		whBody = b
		whMu.Unlock()
		w.WriteHeader(http.StatusOK)
		select {
		case whDone <- struct{}{}:
		default:
		}
	}))
	defer whSrv.Close()

	store, h, mux := newV2TestEnv(t, http.NotFoundHandler())
	_, _ = store.UpdateSettings(func(s *config.Settings) {
		s.Notifications = config.NotificationSettings{
			WebhookURL:      whSrv.URL,
			WebhookSecret:   "hmac-test-secret",
			HAEventsEnabled: boolPtr(true),
		}
	})

	hub := notify.NewEventHub(notify.Options{
		Settings:          store.Settings().Notifications,
		SupervisorToken:   "sup-tok-123",
		SupervisorBaseURL: haSrv.URL,
		SSEKeepaliveInterval: -1,
		WSPingInterval:       -1,
	})
	h.SetEventHub(hub)

	ts := httptest.NewServer(mux)
	defer ts.Close()

	// Connect SSE client
	sseCtx, sseCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/v2/events/stream", nil)
	sseResp, err := ts.Client().Do(sseReq)
	if err != nil {
		t.Fatalf("SSE connect failed: %v", err)
	}
	defer func() { _ = sseResp.Body.Close() }()
	sseScanner := bufio.NewScanner(sseResp.Body)
	// Read initial ": connected" comment + blank line.
	for sseScanner.Scan() {
		if sseScanner.Text() == "" {
			break
		}
	}

	// Connect WS client
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v2/ws"
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("WS connect failed: %v", err)
	}
	defer func() { _ = wsConn.Close() }()

	// Publish doorbell ring event
	hub.Publish(notify.Event{
		EventType:       notify.EventRing,
		AccountID:       "acc-1",
		PlaceID:         "1001",
		AccessControlID: "50",
		CallID:          "call-sse-ws",
		GateName:        "Main Door",
	})

	// Verify SSE received event
	var sseData string
	for sseScanner.Scan() {
		line := sseScanner.Text()
		if strings.HasPrefix(line, "data: ") {
			sseData = strings.TrimPrefix(line, "data: ")
			break
		}
	}
	if !strings.Contains(sseData, `"call-sse-ws"`) {
		t.Fatalf("unexpected SSE data: %q", sseData)
	}

	// Verify WS received event
	_ = wsConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, wsMsg, err := wsConn.ReadMessage()
	if err != nil || !strings.Contains(string(wsMsg), `"call-sse-ws"`) {
		t.Fatalf("unexpected WS msg: %q err=%v", string(wsMsg), err)
	}

	// Verify HA Supervisor event API received POST
	select {
	case <-haDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for HA supervisor event")
	}
	haMu.Lock()
	if haAuth != "Bearer sup-tok-123" || haPath != notify.HAEventPath || !strings.Contains(string(haBody), `"call-sse-ws"`) {
		t.Fatalf("unexpected HA delivery: auth=%q path=%q body=%q", haAuth, haPath, string(haBody))
	}
	haMu.Unlock()

	// Verify Webhook received signed POST
	select {
	case <-whDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for webhook event")
	}
	whMu.Lock()
	if !notify.VerifySignature("hmac-test-secret", whBody, whSig) || !strings.Contains(string(whBody), `"call-sse-ws"`) {
		t.Fatalf("unexpected webhook delivery: sig=%q body=%q", whSig, string(whBody))
	}
	whMu.Unlock()
}

// --- 9. Full Loopback SIP + Downlink/Uplink Audio WS + Door Auto-Hangup ---- //

type mockSIPPanel struct {
	sipConn *net.UDPConn
	rtpConn *net.UDPConn
	stopCh  chan struct{}
	wg      sync.WaitGroup

	mu           sync.Mutex
	clientSIP    *net.UDPAddr
	clientRTP    *net.UDPAddr
	callID       string
	fromTag      string
	gotAnswer200 chan struct{}
	gotBye       chan struct{}
	uplinkFrames [][]byte
	answerOnce   sync.Once
	byeOnce      sync.Once
}

func startMockSIPPanel(t *testing.T) *mockSIPPanel {
	t.Helper()
	sipConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatalf("listen mock SIP: %v", err)
	}
	rtpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		_ = sipConn.Close()
		t.Fatalf("listen mock RTP: %v", err)
	}
	p := &mockSIPPanel{
		sipConn:      sipConn,
		rtpConn:      rtpConn,
		stopCh:       make(chan struct{}),
		callID:       "panel-sip-call-1",
		fromTag:      "panel-from-tag",
		gotAnswer200: make(chan struct{}),
		gotBye:       make(chan struct{}),
	}
	p.wg.Add(2)
	go p.sipLoop()
	go p.rtpLoop()
	t.Cleanup(func() { p.close() })
	return p
}

func (p *mockSIPPanel) addr() string { return p.sipConn.LocalAddr().String() }

func (p *mockSIPPanel) close() {
	select {
	case <-p.stopCh:
		return
	default:
		close(p.stopCh)
	}
	_ = p.sipConn.Close()
	_ = p.rtpConn.Close()
	p.wg.Wait()
}

func (p *mockSIPPanel) sipLoop() {
	defer p.wg.Done()
	buf := make([]byte, 8192)
	inviteSent := false
	for {
		n, addr, err := p.sipConn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		msg := sip.ParseMessage(string(buf[:n]))
		if msg == nil {
			continue
		}
		if !msg.IsResponse() {
			switch msg.Method() {
			case "REGISTER":
				p.mu.Lock()
				p.clientSIP = addr
				p.mu.Unlock()
				resp := fmt.Sprintf(
					"SIP/2.0 200 OK\r\nVia: %s\r\nFrom: %s\r\nTo: %s;tag=reg-tag\r\nCall-ID: %s\r\nCSeq: %s\r\nContact: %s;expires=30\r\nContent-Length: 0\r\n\r\n",
					msg.First("Via"), msg.First("From"), msg.First("To"), msg.First("Call-ID"), msg.First("CSeq"), msg.First("Contact"),
				)
				_, _ = p.sipConn.WriteToUDP([]byte(resp), addr)
				if !inviteSent {
					inviteSent = true
					rtpPort := p.rtpConn.LocalAddr().(*net.UDPAddr).Port
					sdp := fmt.Sprintf(
						"v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=Panel\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio %d RTP/AVP 0\r\na=rtpmap:0 PCMU/8000\r\n",
						rtpPort,
					)
					invite := fmt.Sprintf(
						"INVITE sip:user@127.0.0.1 SIP/2.0\r\nVia: SIP/2.0/UDP %s;branch=z9hG4bK-inv1\r\nFrom: <sip:panel@127.0.0.1>;tag=%s\r\nTo: <sip:user@127.0.0.1>\r\nCall-ID: %s\r\nCSeq: 1 INVITE\r\nContact: <sip:panel@%s>\r\nContent-Type: application/sdp\r\nContent-Length: %d\r\n\r\n%s",
						p.addr(), p.fromTag, p.callID, p.addr(), len(sdp), sdp,
					)
					_, _ = p.sipConn.WriteToUDP([]byte(invite), addr)
				}
			case "BYE":
				resp := fmt.Sprintf(
					"SIP/2.0 200 OK\r\nVia: %s\r\nFrom: %s\r\nTo: %s\r\nCall-ID: %s\r\nCSeq: %s\r\nContent-Length: 0\r\n\r\n",
					msg.First("Via"), msg.First("From"), msg.First("To"), msg.First("Call-ID"), msg.First("CSeq"),
				)
				_, _ = p.sipConn.WriteToUDP([]byte(resp), addr)
				p.byeOnce.Do(func() { close(p.gotBye) })
			}
		} else if msg.StatusCode() == 200 && strings.Contains(msg.First("CSeq"), "INVITE") {
			if parsedSDP := sip.ParseSDP(msg.Body); parsedSDP != nil {
				for _, m := range parsedSDP.Media {
					if m.Type == "audio" && m.Port > 0 {
						p.mu.Lock()
						p.clientRTP = &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: m.Port}
						p.mu.Unlock()
						break
					}
				}
			}
			ack := fmt.Sprintf(
				"ACK sip:user@127.0.0.1 SIP/2.0\r\nVia: SIP/2.0/UDP %s;branch=z9hG4bK-ack1\r\nFrom: <sip:panel@127.0.0.1>;tag=%s\r\nTo: %s\r\nCall-ID: %s\r\nCSeq: 1 ACK\r\nContent-Length: 0\r\n\r\n",
				p.addr(), p.fromTag, msg.First("To"), p.callID,
			)
			_, _ = p.sipConn.WriteToUDP([]byte(ack), addr)
			p.answerOnce.Do(func() { close(p.gotAnswer200) })
		}
	}
}

func (p *mockSIPPanel) rtpLoop() {
	defer p.wg.Done()
	buf := make([]byte, 2048)
	for {
		n, _, err := p.rtpConn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if n < 12 || (buf[0]&0xC0) != 0x80 {
			continue
		}
		payload := make([]byte, n-12)
		copy(payload, buf[12:n])
		p.mu.Lock()
		p.uplinkFrames = append(p.uplinkFrames, payload)
		p.mu.Unlock()
	}
}

func (p *mockSIPPanel) sendDownlinkFrame(seq uint16, ts uint32, payload []byte) {
	p.mu.Lock()
	dst := p.clientRTP
	p.mu.Unlock()
	if dst == nil {
		return
	}
	pkt := make([]byte, 12+len(payload))
	pkt[0] = 0x80
	pkt[1] = 0 // PCMU
	binary.BigEndian.PutUint16(pkt[2:4], seq)
	binary.BigEndian.PutUint32(pkt[4:8], ts)
	binary.BigEndian.PutUint32(pkt[8:12], 0x11223344)
	copy(pkt[12:], payload)
	_, _ = p.rtpConn.WriteToUDP(pkt, dst)
}

func (p *mockSIPPanel) hasNonSilenceUplink() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, f := range p.uplinkFrames {
		for _, b := range f {
			if b != 0xFF && b != 0x7F {
				return true
			}
		}
	}
	return false
}

func closeResponse(t *testing.T, resp *http.Response) {
	t.Helper()
	if err := resp.Body.Close(); err != nil {
		t.Errorf("close response: %v", err)
	}
}

func TestV2CallsAnswerDownlinkUplinkAndDoorAutoHangup(t *testing.T) {
	panel := startMockSIPPanel(t)

	var doorOpened atomic.Bool
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/v1/places/1001/accesscontrols/50/sipdevices":
			_, _ = w.Write([]byte(`{"data":{"id":"dev-1","realm":"127.0.0.1","login":"sipuser","password":"sippassword"}}`))
		case "/rest/v1/places/1001/accesscontrols/50/actions":
			doorOpened.Store(true)
			_, _ = w.Write([]byte(`{"status":true}`))
		default:
			http.NotFound(w, r)
		}
	})

	store, h, mux := newV2TestEnv(t, upstream)
	acc, _ := store.Add(config.Account{Name: "A", Login: 79111111111, Operator: 2, Token: "tok-a", UUID: "uuid-a", Enabled: true})

	// Seed FCM token in account store so CallController has a token without live Google Checkin.
	fcmCreds := &fcm.Credentials{
		ProjectID:     proptech.BrandSmartDomru.FCMProjectID,
		AndroidID:     12345,
		SecurityToken: 67890,
		FCMToken:      "mock-fcm-token-1",
	}
	cfgCreds, _ := fcmCreds.ToConfig()
	_ = store.UpdateFCMCredentials(acc.ID, cfgCreds)

	h.SetSIPControllerOptionsModifier(func(opts *sip.ControllerOptions) {
		opts.RegistrarAddrOverride = panel.addr()
		opts.Go2RTC = nil
		opts.IdleResetDelay = 5 * time.Second
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()

	// Before any call, downlink/uplink WS reject with 409 no_active_call.
	resp, err := ts.Client().Get(ts.URL + "/v2/ws/call/downlink")
	if err != nil {
		t.Fatal(err)
	}
	closeResponse(t, resp)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on idle downlink WS, got %d", resp.StatusCode)
	}
	resp, err = ts.Client().Get(ts.URL + "/v2/ws/call/uplink?rate=100")
	if err != nil {
		t.Fatal(err)
	}
	closeResponse(t, resp)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid uplink rate, got %d", resp.StatusCode)
	}

	// Inject FCM ring event -> CallController registers and holds INVITE from mock panel.
	cc := h.CallController()
	cc.HandleDoorbellEvent(context.Background(), fcm.DoorbellEvent{
		AccountID:       acc.ID,
		EventType:       "ring",
		PushType:        "CALL_INCOMING",
		PlaceID:         "1001",
		AccessControlID: "50",
		GateName:        "Main Door",
		CallID:          "call-e2e-1",
		AllowOpen:       true,
		CallInvalidated: time.Now().UTC().Add(30 * time.Second).Format(time.RFC3339),
	})

	// Verify /v2/calls/state reports ringing.
	resp, err = ts.Client().Get(ts.URL + "/v2/calls/state")
	if err != nil {
		t.Fatal(err)
	}
	var st sip.CallStateSnapshot
	_ = json.NewDecoder(resp.Body).Decode(&st)
	closeResponse(t, resp)
	if st.Phase != sip.PhaseRinging || st.CallID != "call-e2e-1" {
		t.Fatalf("expected ringing call-e2e-1, got %+v", st)
	}

	// Wrong callID returns 409.
	resp, err = ts.Client().Post(ts.URL+"/v2/calls/wrong-id/answer", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	closeResponse(t, resp)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for mismatched callID, got %d", resp.StatusCode)
	}

	// Answer the call via POST /v2/calls/call-e2e-1/answer.
	resp, err = ts.Client().Post(ts.URL+"/v2/calls/call-e2e-1/answer", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.NewDecoder(resp.Body).Decode(&st)
	closeResponse(t, resp)
	if resp.StatusCode != http.StatusOK || st.Phase != sip.PhaseActive {
		t.Fatalf("expected 200 active after answer, got %d %+v", resp.StatusCode, st)
	}

	select {
	case <-panel.gotAnswer200:
	case <-time.After(3 * time.Second):
		t.Fatal("mock SIP panel never received 200 OK")
	}

	// Cross-origin Origin on call downlink/uplink WS must be rejected with 403.
	downlinkURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v2/ws/call/downlink"
	if _, respEvil, err := websocket.DefaultDialer.Dial(downlinkURL, http.Header{"Origin": []string{"https://evil.example"}}); err == nil || respEvil == nil || respEvil.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin downlink WS, got err=%v resp=%v", err, respEvil)
	}
	uplinkURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v2/ws/call/uplink?rate=48000"
	if _, respEvil, err := websocket.DefaultDialer.Dial(uplinkURL, http.Header{"Origin": []string{"https://evil.example"}}); err == nil || respEvil == nil || respEvil.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin uplink WS, got err=%v resp=%v", err, respEvil)
	}

	// Open Downlink WS & Uplink WS.
	dlConn, _, err := websocket.DefaultDialer.Dial(downlinkURL, nil)
	if err != nil {
		t.Fatalf("downlink WS dial failed: %v", err)
	}
	defer func() { _ = dlConn.Close() }()

	ulConn, _, err := websocket.DefaultDialer.Dial(uplinkURL, nil)
	if err != nil {
		t.Fatalf("uplink WS dial failed: %v", err)
	}
	defer func() { _ = ulConn.Close() }()

	// Send 2 PCMU frames from panel -> downlink WS should emit 1 batched 320-byte JSON message.
	frame1 := bytes.Repeat([]byte{0x2A}, 160)
	frame2 := bytes.Repeat([]byte{0x3B}, 160)
	panel.sendDownlinkFrame(1, 160, frame1)
	panel.sendDownlinkFrame(2, 320, frame2)

	_ = dlConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, dlRaw, err := dlConn.ReadMessage()
	if err != nil {
		t.Fatalf("read downlink WS failed: %v", err)
	}
	var dlMsg struct {
		Codec      string `json:"codec"`
		SampleRate int    `json:"sample_rate"`
		FrameMS    int    `json:"frame_ms"`
		Data       string `json:"data"`
	}
	if err := json.Unmarshal(dlRaw, &dlMsg); err != nil {
		t.Fatalf("unmarshal downlink msg: %v (%s)", err, string(dlRaw))
	}
	decoded, err := base64.StdEncoding.DecodeString(dlMsg.Data)
	if err != nil {
		t.Fatal(err)
	}
	expectedBatch := append(append([]byte(nil), frame1...), frame2...)
	if dlMsg.Codec != "PCMU" || dlMsg.SampleRate != 8000 || dlMsg.FrameMS != 20 || !bytes.Equal(decoded, expectedBatch) {
		t.Fatalf("unexpected downlink batch: codec=%s rate=%d ms=%d len=%d", dlMsg.Codec, dlMsg.SampleRate, dlMsg.FrameMS, len(decoded))
	}

	// Send binary Int16 LE PCM sine wave at 48 kHz over uplink WS -> panel receives non-silence PCMU RTP.
	pcmSamples := 4800 // 100ms at 48kHz -> 5 G.711 frames
	pcm := make([]byte, pcmSamples*2)
	for i := 0; i < pcmSamples; i++ {
		val := int16(12000 * math.Sin(2*math.Pi*1000*float64(i)/48000.0))
		binary.LittleEndian.PutUint16(pcm[i*2:i*2+2], uint16(val))
	}
	if err := ulConn.WriteMessage(websocket.BinaryMessage, pcm); err != nil {
		t.Fatalf("write uplink PCM failed: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !panel.hasNonSilenceUplink() {
		time.Sleep(25 * time.Millisecond)
	}
	if !panel.hasNonSilenceUplink() {
		t.Fatal("mock SIP panel never received non-silence uplink RTP from /v2/ws/call/uplink")
	}

	// Trigger POST /v2/door for the active panel -> MUST auto-hangup the SIP call!
	resp, err = ts.Client().Post(ts.URL+"/v2/door", "application/json", strings.NewReader(`{"place_id":"1001","access_control_id":"50"}`))
	if err != nil {
		t.Fatal(err)
	}
	closeResponse(t, resp)
	if resp.StatusCode != http.StatusOK || !doorOpened.Load() {
		t.Fatalf("POST /v2/door failed: %d", resp.StatusCode)
	}

	select {
	case <-panel.gotBye:
	case <-time.After(3 * time.Second):
		t.Fatal("mock SIP panel never received BYE after /v2/door")
	}

	// Downlink WS must receive {"ended":true}.
	_ = dlConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	gotEnded := false
	for !gotEnded {
		_, raw, err := dlConn.ReadMessage()
		if err != nil {
			t.Fatalf("expected {ended:true} before WS close, got err: %v", err)
		}
		if strings.Contains(string(raw), `"ended":true`) {
			gotEnded = true
		}
	}

	// Verify /v2/calls/state transitioned to ended.
	resp, err = ts.Client().Get(ts.URL + "/v2/calls/state")
	if err != nil {
		t.Fatal(err)
	}
	_ = json.NewDecoder(resp.Body).Decode(&st)
	closeResponse(t, resp)
	if st.Phase != sip.PhaseEnded {
		t.Fatalf("expected ended phase after door open, got %+v", st)
	}

	// Also verify POST /v2/calls/hangup and POST /v2/calls/{callID}/hangup work on a new ringing call.
	cc.HandleDoorbellEvent(context.Background(), fcm.DoorbellEvent{
		AccountID:       acc.ID,
		EventType:       "ring",
		PushType:        "CALL_INCOMING",
		PlaceID:         "1001",
		AccessControlID: "50",
		GateName:        "Main Door",
		CallID:          "call-e2e-2",
		AllowOpen:       true,
		CallInvalidated: time.Now().UTC().Add(30 * time.Second).Format(time.RFC3339),
	})

	resp, err = ts.Client().Post(ts.URL+"/v2/calls/wrong-id/hangup", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	closeResponse(t, resp)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for mismatched hangup callID, got %d", resp.StatusCode)
	}

	resp, err = ts.Client().Post(ts.URL+"/v2/calls/hangup", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.NewDecoder(resp.Body).Decode(&st)
	closeResponse(t, resp)
	if resp.StatusCode != http.StatusOK || st.Phase != sip.PhaseEnded {
		t.Fatalf("expected 200 ended after /v2/calls/hangup, got %d %+v", resp.StatusCode, st)
	}
}

// --- 10. Lifecycle: Start, Account Mutations, FCM Unregister, Shutdown ----- //

func startMockMTalkPair(t *testing.T) (fcm.MTalkDialer, func()) {
	t.Helper()
	var (
		mu    sync.Mutex
		conns []net.Conn
	)
	dialer := func(_ context.Context, _ string) (net.Conn, error) {
		clientConn, serverConn := net.Pipe()
		mu.Lock()
		conns = append(conns, clientConn, serverConn)
		mu.Unlock()
		go func() {
			defer func() { _ = serverConn.Close() }()
			if err := fcm.ReadMCSVersion(serverConn); err != nil {
				return
			}
			tag, _, err := fcm.ReadMCSFrame(serverConn)
			if err != nil || tag != fcm.MCSTagLoginRequest {
				return
			}
			_ = fcm.WriteMCSVersion(serverConn)
			resp := fcm.LoginResponse{ID: "mock-login-ok"}
			_ = fcm.WriteMCSFrame(serverConn, fcm.MCSTagLoginResponse, resp.Marshal())
			// Hold connection open until closed by client.
			buf := make([]byte, 256)
			for {
				if _, err := serverConn.Read(buf); err != nil {
					return
				}
			}
		}()
		return clientConn, nil
	}
	cleanup := func() {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	}
	return dialer, cleanup
}

func startMockGoogleFCMServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/checkin":
			resp := fcm.AndroidCheckinResponse{
				StatsOK:       true,
				AndroidID:     111222333,
				SecurityToken: 444555666,
			}
			w.Header().Set("Content-Type", "application/x-protobuf")
			_, _ = w.Write(resp.Marshal())
		case r.URL.Path == "/c2dm/register3":
			_, _ = w.Write([]byte("token=mock-gcm-tok"))
		case strings.HasSuffix(r.URL.Path, "/installations"):
			_, _ = w.Write([]byte(`{"fid":"mock-fid","authToken":{"token":"mock-fis-auth"}}`))
		case strings.HasSuffix(r.URL.Path, "/registrations"):
			var tokBytes [8]byte
			_, _ = rand.Read(tokBytes[:])
			_, _ = fmt.Fprintf(w, `{"token":"fcm-tok-%x"}`, tokBytes)
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestV2LifecycleAccountReconcileAndShutdown(t *testing.T) {
	var (
		registerCalls   atomic.Int32
		unregisterCalls atomic.Int32
	)
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/mh-customer-device/mobile/public/v1/customers/device-installations":
			w.WriteHeader(http.StatusOK)
		case "/rest/v1/subscriberNotifications":
			switch r.Method {
			case http.MethodPost:
				registerCalls.Add(1)
			case http.MethodDelete:
				unregisterCalls.Add(1)
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	})

	googleSrv := startMockGoogleFCMServer(t)
	defer googleSrv.Close()
	mtalkDialer, closeMTalk := startMockMTalkPair(t)
	defer closeMTalk()

	store, h, mux := newV2TestEnv(t, upstream)
	h.SetFCMFactory(func(cfg fcm.ListenerConfig) *fcm.Listener {
		cfg.Registrar = &fcm.Registrar{
			HTTPClient:     googleSrv.Client(),
			CheckinURL:     googleSrv.URL + "/checkin",
			GCMRegisterURL: googleSrv.URL + "/c2dm/register3",
			FISBaseURL:     googleSrv.URL,
			FCMRegBaseURL:  googleSrv.URL,
		}
		cfg.Dialer = mtalkDialer
		cfg.DisableAutoWatchdog = true
		return fcm.NewListener(cfg)
	})

	acc1, _ := store.Add(config.Account{Name: "Acc1", Login: 79111111111, Operator: 2, Token: "tok-1", UUID: "uuid-1", Enabled: true})

	if err := h.Start(context.Background()); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// Wait for initial FCM listener to connect and bind push device.
	waitFor := func(desc string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", desc)
	}

	waitFor("acc1 FCM binding", func() bool { return registerCalls.Load() >= 1 })

	// Add second account via REST API -> triggers reconcile & starts FCM listener.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/accounts", strings.NewReader(`{"name":"Acc2","login":79222222222,"operator":1,"token":"tok-2"}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /accounts failed: %d %s", rec.Code, rec.Body.String())
	}
	var acc2 handlers.AccountSummary
	_ = json.Unmarshal(rec.Body.Bytes(), &acc2)

	waitFor("acc2 FCM binding", func() bool { return registerCalls.Load() >= 2 })

	// Disable acc1 -> stops its FCM listener and calls DELETE /rest/v1/subscriberNotifications.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/accounts/"+acc1.ID+"/disable", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("disable acc1 failed: %d", rec.Code)
	}
	if unregisterCalls.Load() < 1 {
		t.Fatalf("expected push unregister on disable, got %d", unregisterCalls.Load())
	}

	// Delete acc2 -> stops its FCM listener and unregisters push device.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/accounts/"+acc2.ID, nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete acc2 failed: %d", rec.Code)
	}
	if unregisterCalls.Load() < 2 {
		t.Fatalf("expected push unregister on delete, got %d", unregisterCalls.Load())
	}

	// Graceful shutdown completes cleanly.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
}

func TestServerTimeoutsAndListenFailure(t *testing.T) {
	srv := newHTTPServer(18000, http.NotFoundHandler())
	if srv.ReadTimeout <= 0 || srv.WriteTimeout <= 0 {
		t.Fatal("missing HTTP deadlines")
	}
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	store := config.NewStore(filepath.Join(t.TempDir(), "account.json"))
	store.SetPort(ln.Addr().(*net.TCPAddr).Port)
	if err := run(store); err == nil {
		t.Fatal("listen failure reported as success")
	}
}

func TestSettingsURLCredentials(t *testing.T) {
	store, _, mux := newV2TestEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"data":[]}`) }))
	if _, err := store.Add(config.Account{Name: "Test", Login: 79110000000, Token: "tok", Enabled: true, Operator: 2}); err != nil {
		t.Fatal(err)
	}
	const full = "http://user:private-pass@example.org/path"
	const public = "http://example.org/path"
	for _, tc := range []struct{ method, path, value string }{
		{"PUT", "/v2/settings", full}, {"GET", "/v2/settings", ""}, {"GET", "/", ""}, {"PUT", "/v2/settings", public},
	} {
		rec := httptest.NewRecorder()
		body := fmt.Sprintf(`{"go2rtc":{"base_url":%q},"notifications":{"webhook_url":%q}}`, tc.value, tc.value)
		mux.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader(body)))
		if rec.Code != 200 || strings.Contains(rec.Body.String(), "private-pass") || strings.Count(rec.Body.String(), public) < 2 {
			t.Fatalf("%s %s: unsafe or missing URL, status %d", tc.method, tc.path, rec.Code)
		}
		if s := store.Settings(); s.Go2RTC.BaseURL != full || s.Notifications.WebhookURL != full {
			t.Fatal("form submission lost credentials")
		}
	}
}
