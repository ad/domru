package notify

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ad/domru/config"
	"github.com/ad/domru/fcm"
	"github.com/ad/domru/sip"
	"github.com/gorilla/websocket"
)

func boolPtr(v bool) *bool { return &v }

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func readSSEEvent(t *testing.T, reader *bufio.Reader) (string, Event) {
	t.Helper()
	var eventName string
	var dataLine string
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read SSE line: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if dataLine != "" {
				var ev Event
				if err := json.Unmarshal([]byte(dataLine), &ev); err != nil {
					t.Fatalf("unmarshal SSE data %q: %v", dataLine, err)
				}
				return eventName, ev
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			dataLine = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		}
	}
}

func TestEventConversions(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	doorbellEv := EventFromDoorbell(fcm.DoorbellEvent{
		AccountID:       "acc-1",
		EventType:       EventRing,
		PlaceID:         "101",
		AccessControlID: "202",
		GateName:        "Entrance 1",
		Apartment:       "42",
		CallID:          "call-99",
		AllowOpen:       true,
		ReceivedAt:      now,
	}, "cam-303")

	if doorbellEv.EventType != EventRing ||
		doorbellEv.AccountID != "acc-1" ||
		doorbellEv.PlaceID != "101" ||
		doorbellEv.AccessControlID != "202" ||
		doorbellEv.CameraID != "cam-303" ||
		doorbellEv.CallID != "call-99" ||
		doorbellEv.GateName != "Entrance 1" ||
		doorbellEv.Apartment != "42" ||
		!doorbellEv.AllowOpen ||
		!doorbellEv.Timestamp.Equal(now) {
		t.Fatalf("unexpected EventFromDoorbell result: %+v", doorbellEv)
	}

	cases := []struct {
		phase    string
		wantType string
		wantOK   bool
	}{
		{sip.PhaseIdle, "", false},
		{sip.PhaseRinging, EventRing, true},
		{sip.PhaseConnecting, EventConnecting, true},
		{sip.PhaseActive, EventActive, true},
		{sip.PhaseEnded, EventEnded, true},
		{sip.PhaseError, EventError, true},
		{"unknown", "", false},
	}

	for _, tc := range cases {
		ev, ok := EventFromCallState(sip.CallStateSnapshot{
			Phase:           tc.phase,
			AccountID:       "acc-2",
			PlaceID:         "11",
			AccessControlID: "22",
			CameraID:        "33",
			CallID:          "call-abc",
			GateName:        "Yard",
			Apartment:       "7",
			AllowOpen:       true,
			Go2RTCStream:    "eg_intercom_call",
			UpdatedAt:       now,
		})
		if ok != tc.wantOK {
			t.Fatalf("phase %q: got ok=%v want %v", tc.phase, ok, tc.wantOK)
		}
		if ok && (ev.EventType != tc.wantType || ev.Go2RTCStream != "eg_intercom_call") {
			t.Fatalf("phase %q: unexpected event %+v", tc.phase, ev)
		}
	}
}

func TestSSEBroadcastAndDisconnectCleanup(t *testing.T) {
	t.Setenv("SUPERVISOR_TOKEN", "")
	fixedTime := time.Date(2026, 12, 29, 17, 30, 0, 0, time.UTC)

	hub := NewEventHub(Options{
		Now:                  func() time.Time { return fixedTime },
		SSEKeepaliveInterval: -1,
		WSPingInterval:       -1,
	})
	defer hub.Close()

	srv := httptest.NewServer(http.HandlerFunc(hub.SubscribeSSE))
	defer srv.Close()

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	req1, err := http.NewRequestWithContext(ctx1, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatalf("new req1: %v", err)
	}
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatalf("SSE connect 1: %v", err)
	}
	defer func() { _ = resp1.Body.Close() }()

	if ct := resp1.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("unexpected Content-Type: %q", ct)
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	req2, err := http.NewRequestWithContext(ctx2, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatalf("new req2: %v", err)
	}
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("SSE connect 2: %v", err)
	}
	defer func() { _ = resp2.Body.Close() }()

	if got := hub.SubscriberCount(); got != 2 {
		t.Fatalf("SubscriberCount = %d, want 2", got)
	}

	expectedTypes := []string{EventRing, EventConnecting, EventActive, EventEnded, EventError}
	for _, et := range expectedTypes {
		hub.Publish(Event{
			EventType:       et,
			AccountID:       "acc-1",
			PlaceID:         "100",
			AccessControlID: "200",
			CameraID:        "300",
			CallID:          "call-1",
			GateName:        "Main Gate",
			Apartment:       "12",
			AllowOpen:       true,
		})
	}

	r1 := bufio.NewReader(resp1.Body)
	r2 := bufio.NewReader(resp2.Body)
	for _, wantType := range expectedTypes {
		name1, ev1 := readSSEEvent(t, r1)
		name2, ev2 := readSSEEvent(t, r2)
		if name1 != wantType || ev1.EventType != wantType || !ev1.Timestamp.Equal(fixedTime) {
			t.Fatalf("client 1 got (%q, %+v), want type %q at %v", name1, ev1, wantType, fixedTime)
		}
		if name2 != wantType || ev2.EventType != wantType || ev2.CameraID != "300" || !ev2.AllowOpen {
			t.Fatalf("client 2 got (%q, %+v), want type %q", name2, ev2, wantType)
		}
	}

	// Disconnect client 1 and verify cleanup.
	cancel1()
	_ = resp1.Body.Close()
	waitUntil(t, 2*time.Second, func() bool { return hub.SubscriberCount() == 1 }, "SSE client 1 unsubscribe")

	// Disconnect client 2 and verify cleanup.
	cancel2()
	_ = resp2.Body.Close()
	waitUntil(t, 2*time.Second, func() bool { return hub.SubscriberCount() == 0 }, "SSE client 2 unsubscribe")

	// Closed hub rejects new SSE connections with 503.
	hub.Close()
	respClosed, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("SSE after close: %v", err)
	}
	defer func() { _ = respClosed.Body.Close() }()
	if respClosed.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("closed hub SSE status = %d, want 503", respClosed.StatusCode)
	}
}

func TestWebSocketBroadcastAndDisconnectCleanup(t *testing.T) {
	t.Setenv("SUPERVISOR_TOKEN", "")
	hub := NewEventHub(Options{
		SSEKeepaliveInterval: -1,
		WSPingInterval:       -1,
	})
	defer hub.Close()

	srv := httptest.NewServer(http.HandlerFunc(hub.SubscribeWS))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	c1, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("WS dial 1: %v", err)
	}
	defer func() { _ = c1.Close() }()

	c2, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("WS dial 2: %v", err)
	}
	defer func() { _ = c2.Close() }()

	if got := hub.SubscriberCount(); got != 2 {
		t.Fatalf("SubscriberCount = %d, want 2", got)
	}

	want := Event{
		EventType:       EventRing,
		AccountID:       "acc-ws",
		PlaceID:         "501",
		AccessControlID: "601",
		CameraID:        "701",
		CallID:          "call-ws-1",
		GateName:        "Porch 2",
		Apartment:       "88",
		AllowOpen:       true,
	}
	hub.Publish(want)

	for idx, conn := range []*websocket.Conn{c1, c2} {
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		mt, payload, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("WS client %d read: %v", idx+1, err)
		}
		if mt != websocket.TextMessage {
			t.Fatalf("WS client %d message type = %d, want TextMessage", idx+1, mt)
		}
		var got Event
		if err := json.Unmarshal(payload, &got); err != nil {
			t.Fatalf("WS client %d unmarshal: %v", idx+1, err)
		}
		if got.EventType != want.EventType ||
			got.AccountID != want.AccountID ||
			got.PlaceID != want.PlaceID ||
			got.AccessControlID != want.AccessControlID ||
			got.CameraID != want.CameraID ||
			got.CallID != want.CallID ||
			got.GateName != want.GateName ||
			got.Apartment != want.Apartment ||
			got.AllowOpen != want.AllowOpen ||
			got.Timestamp.IsZero() {
			t.Fatalf("WS client %d unexpected event: %+v", idx+1, got)
		}
	}

	// Disconnect client 1 cleanly and verify unsubscribe.
	_ = c1.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "bye"))
	_ = c1.Close()
	waitUntil(t, 2*time.Second, func() bool { return hub.SubscriberCount() == 1 }, "WS client 1 unsubscribe")

	// Close hub and verify client 2 observes disconnect and count drops to 0.
	hub.Close()
	waitUntil(t, 2*time.Second, func() bool { return hub.SubscriberCount() == 0 }, "WS client 2 close on hub shutdown")

	_ = c2.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := c2.ReadMessage(); err == nil {
		t.Fatalf("expected WS client 2 read error after hub close")
	}

	// Closed hub rejects new WS connections with 503.
	_, respClosed, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err == nil {
		t.Fatalf("expected WS dial to fail on closed hub")
	}
	if respClosed == nil || respClosed.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("closed hub WS status = %v, want 503", respClosed)
	}
}

func TestHASupervisorDeliveryAndEnvToken(t *testing.T) {
	const token = "super-secret-supervisor-token-98765"
	t.Setenv("SUPERVISOR_TOKEN", token)

	type capturedReq struct {
		method string
		path   string
		auth   string
		ct     string
		body   []byte
	}

	var mu sync.Mutex
	var reqs []capturedReq

	haSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqs = append(reqs, capturedReq{
			method: r.Method,
			path:   r.URL.Path,
			auth:   r.Header.Get("Authorization"),
			ct:     r.Header.Get("Content-Type"),
			body:   body,
		})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"message":"Event domru_doorbell_call fired."}`))
	}))
	defer haSrv.Close()

	hub := NewEventHub(Options{
		SupervisorBaseURL:    haSrv.URL,
		SSEKeepaliveInterval: -1,
		WSPingInterval:       -1,
	})

	hub.Publish(Event{
		EventType:       EventRing,
		AccountID:       "acc-ha",
		PlaceID:         "10",
		AccessControlID: "20",
		CameraID:        "30",
		CallID:          "call-ha",
		GateName:        "Front",
		Apartment:       "5",
		AllowOpen:       true,
	})

	// Disable HA events at runtime and publish another event; it must not be delivered.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	waitUntil(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(reqs) == 1
	}, "HA Supervisor event delivery")

	hub.UpdateSettings(config.NotificationSettings{
		HAEventsEnabled: boolPtr(false),
	})
	hub.Publish(Event{
		EventType: EventEnded,
		CallID:    "call-ha",
	})

	if err := hub.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 1 {
		t.Fatalf("received %d HA requests, want 1", len(reqs))
	}
	got := reqs[0]
	if got.method != http.MethodPost {
		t.Fatalf("HA method = %q, want POST", got.method)
	}
	if got.path != HAEventPath {
		t.Fatalf("HA path = %q, want %q", got.path, HAEventPath)
	}
	if got.auth != "Bearer "+token {
		t.Fatalf("HA Authorization = %q, want Bearer token", got.auth)
	}
	if got.ct != "application/json" {
		t.Fatalf("HA Content-Type = %q, want application/json", got.ct)
	}
	var ev Event
	if err := json.Unmarshal(got.body, &ev); err != nil {
		t.Fatalf("unmarshal HA payload: %v", err)
	}
	if ev.EventType != EventRing || ev.CallID != "call-ha" || ev.CameraID != "30" || !ev.AllowOpen {
		t.Fatalf("unexpected HA event payload: %+v", ev)
	}
}

func TestWebhookDeliveryAndHMACSignature(t *testing.T) {
	t.Setenv("SUPERVISOR_TOKEN", "")
	const secret = "webhook-hmac-secret-xyz"

	type capturedWebhook struct {
		method string
		ct     string
		sig    string
		body   []byte
	}

	var mu sync.Mutex
	var hits []capturedWebhook

	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		hits = append(hits, capturedWebhook{
			method: r.Method,
			ct:     r.Header.Get("Content-Type"),
			sig:    r.Header.Get(SignatureHeader),
			body:   body,
		})
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer hookSrv.Close()

	hub := NewEventHub(Options{
		Settings: config.NotificationSettings{
			WebhookURL:    hookSrv.URL + "/doorbell",
			WebhookSecret: secret,
		},
		SSEKeepaliveInterval: -1,
		WSPingInterval:       -1,
	})

	hub.Publish(Event{
		EventType:       EventActive,
		AccountID:       "acc-wh",
		PlaceID:         "77",
		AccessControlID: "88",
		CameraID:        "99",
		CallID:          "call-wh-1",
		GateName:        "South Gate",
		Apartment:       "14",
		AllowOpen:       false,
	})

	waitUntil(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(hits) == 1
	}, "signed webhook delivery")

	// Clear secret and verify signature header is omitted.
	hub.UpdateSettings(config.NotificationSettings{
		WebhookURL:    hookSrv.URL + "/doorbell",
		WebhookSecret: "",
	})
	hub.Publish(Event{
		EventType: EventEnded,
		CallID:    "call-wh-1",
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := hub.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(hits) != 2 {
		t.Fatalf("received %d webhook calls, want 2", len(hits))
	}

	// Verify signed webhook independently with crypto/hmac + VerifySignature.
	signed := hits[0]
	if signed.method != http.MethodPost || signed.ct != "application/json" {
		t.Fatalf("unexpected webhook method/ct: %s / %s", signed.method, signed.ct)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(signed.body)
	wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if signed.sig != wantSig {
		t.Fatalf("X-Domru-Signature = %q, want %q", signed.sig, wantSig)
	}
	if !VerifySignature(secret, signed.body, signed.sig) {
		t.Fatalf("VerifySignature returned false for valid signature")
	}
	if VerifySignature("wrong-secret", signed.body, signed.sig) {
		t.Fatalf("VerifySignature returned true for wrong secret")
	}

	var ev Event
	if err := json.Unmarshal(signed.body, &ev); err != nil {
		t.Fatalf("unmarshal webhook body: %v", err)
	}
	if ev.EventType != EventActive || ev.CallID != "call-wh-1" || ev.AllowOpen {
		t.Fatalf("unexpected webhook payload: %+v", ev)
	}

	// Verify unsigned webhook has no signature header.
	unsigned := hits[1]
	if unsigned.sig != "" {
		t.Fatalf("expected empty X-Domru-Signature when secret unset, got %q", unsigned.sig)
	}
}

func TestSecretRedactionInErrorLogs(t *testing.T) {
	const (
		supToken    = "SUPERVISOR_SECRET_TOKEN_ABC123"
		hookSecret  = "WEBHOOK_HMAC_SECRET_XYZ789"
		urlPassword = "URL_EMBEDDED_PASSWORD_456"
		urlToken    = "QUERY_SECRET_TOKEN_789"
	)

	var logMu sync.Mutex
	var logs []string
	captureLog := func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		logMu.Unlock()
	}

	// 500 server for HA Supervisor + unreachable/failing server for webhook with embedded secrets.
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failSrv.Close()

	// Point webhook at a closed local port with userinfo & query token in URL to force a transport error.
	closedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedAddr := strings.TrimPrefix(closedSrv.URL, "http://")
	closedSrv.Close()

	hub := NewEventHub(Options{
		SupervisorToken:   supToken,
		SupervisorBaseURL: failSrv.URL,
		Settings: config.NotificationSettings{
			WebhookURL:    "http://user:" + urlPassword + "@" + closedAddr + "/hook?token=" + urlToken,
			WebhookSecret: hookSecret,
		},
		DeliveryTimeout:      500 * time.Millisecond,
		Logger:               captureLog,
		SSEKeepaliveInterval: -1,
		WSPingInterval:       -1,
	})

	hub.Publish(Event{
		EventType: EventRing,
		CallID:    "call-redact",
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := hub.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	logMu.Lock()
	defer logMu.Unlock()
	if len(logs) < 2 {
		t.Fatalf("expected at least 2 error log entries, got %d: %v", len(logs), logs)
	}
	joined := strings.Join(logs, "\n")
	for _, secret := range []string{supToken, hookSecret, urlPassword, urlToken} {
		if strings.Contains(joined, secret) {
			t.Fatalf("secret %q leaked into error logs:\n%s", secret, joined)
		}
	}
}

func TestSSEKeepaliveComment(t *testing.T) {
	t.Setenv("SUPERVISOR_TOKEN", "")
	hub := NewEventHub(Options{
		SSEKeepaliveInterval: 30 * time.Millisecond,
		WSPingInterval:       -1,
	})
	defer hub.Close()

	srv := httptest.NewServer(http.HandlerFunc(hub.SubscribeSSE))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatalf("new req: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("SSE connect: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read SSE keepalive: %v", err)
		}
		if strings.TrimSpace(line) == ": keepalive" {
			return
		}
	}
}

func TestNonBlockingSlowConsumersAndTimeout(t *testing.T) {
	t.Setenv("SUPERVISOR_TOKEN", "slow-test-token")

	// Hanging servers that never respond until released.
	release := make(chan struct{})
	hangSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer hangSrv.Close()
	defer close(release)

	hub := NewEventHub(Options{
		SupervisorBaseURL: hangSrv.URL,
		Settings: config.NotificationSettings{
			WebhookURL: hangSrv.URL + "/slow-hook",
		},
		DeliveryTimeout:      150 * time.Millisecond,
		SubscriberBuffer:     2,
		DeliveryQueueSize:    2,
		DeliveryWorkers:      1,
		Logger:               func(string, ...any) {},
		SSEKeepaliveInterval: -1,
		WSPingInterval:       -1,
	})
	defer hub.Close()

	// Slow subscriber that never drains its channel.
	_, unsubSlow := hub.Subscribe()
	defer unsubSlow()

	// Fast subscriber that drains continuously.
	fastCh, unsubFast := hub.Subscribe()
	defer unsubFast()

	var receivedFast int
	fastDone := make(chan struct{})
	go func() {
		defer close(fastDone)
		for range fastCh {
			receivedFast++
		}
	}()

	start := time.Now()
	const total = 50
	for i := 0; i < total; i++ {
		hub.Publish(Event{
			EventType: EventRing,
			CallID:    "call-burst",
		})
	}
	elapsed := time.Since(start)

	if elapsed > 200*time.Millisecond {
		t.Fatalf("Publish burst of %d events took %v, expected non-blocking (<200ms)", total, elapsed)
	}
	if hub.DroppedEvents() == 0 {
		t.Fatalf("expected DroppedEvents > 0 for slow consumer & full delivery queue")
	}

	unsubFast()
	<-fastDone
	if receivedFast == 0 {
		t.Fatalf("fast subscriber received 0 events")
	}
}

func TestConcurrentPublishSubscribeAndShutdown(t *testing.T) {
	t.Setenv("SUPERVISOR_TOKEN", "")
	hub := NewEventHub(Options{
		SubscriberBuffer:     4,
		SSEKeepaliveInterval: -1,
		WSPingInterval:       -1,
	})

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 40; j++ {
				hub.Publish(Event{EventType: EventRing, CallID: "race"})
			}
		}()
	}

	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				ch, unsub := hub.Subscribe()
				select {
				case <-ch:
				default:
				}
				unsub()
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 10; j++ {
			hub.UpdateSettings(config.NotificationSettings{
				HAEventsEnabled: boolPtr(j%2 == 0),
			})
		}
	}()

	time.Sleep(5 * time.Millisecond)
	hub.Close()
	wg.Wait()

	// Publishing and closing after Close must be safe no-ops.
	hub.Publish(Event{EventType: EventEnded})
	hub.Close()
}

func TestWebSocketCheckOrigin(t *testing.T) {
	t.Setenv("SUPERVISOR_TOKEN", "")
	hub := NewEventHub(Options{
		SSEKeepaliveInterval: -1,
		WSPingInterval:       -1,
	})
	defer hub.Close()

	srv := httptest.NewServer(http.HandlerFunc(hub.SubscribeWS))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	// Cross-origin Origin must be rejected with 403 Forbidden (CSWSH protection).
	evilHdr := http.Header{"Origin": []string{"https://evil.example"}}
	_, respEvil, err := websocket.DefaultDialer.Dial(wsURL, evilHdr)
	if err == nil {
		t.Fatalf("expected cross-origin WebSocket dial to fail")
	}
	if respEvil == nil || respEvil.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin WS status = %v, want 403", respEvil)
	}

	// Matching Origin succeeds.
	sameHdr := http.Header{"Origin": []string{srv.URL}}
	connSame, _, err := websocket.DefaultDialer.Dial(wsURL, sameHdr)
	if err != nil {
		t.Fatalf("same-origin WS dial failed: %v", err)
	}
	_ = connSame.Close()

	// Empty Origin (non-browser client) succeeds.
	connEmpty, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("empty-origin WS dial failed: %v", err)
	}
	_ = connEmpty.Close()
}

func TestCloseSubscribersUnblocksSSEWhileKeepingDeliveryWorkersAlive(t *testing.T) {
	t.Setenv("SUPERVISOR_TOKEN", "")
	delivered := make(chan struct{}, 1)
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		select {
		case delivered <- struct{}{}:
		default:
		}
	}))
	defer hookSrv.Close()

	hub := NewEventHub(Options{
		Settings: config.NotificationSettings{
			WebhookURL: hookSrv.URL,
		},
		SSEKeepaliveInterval: -1,
		WSPingInterval:       -1,
	})
	defer hub.Close()

	handlerDone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		hub.SubscribeSSE(w, r)
	}))
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("SSE GET failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	waitUntil(t, 2*time.Second, func() bool { return hub.SubscriberCount() == 1 }, "SSE subscriber registered")

	// CloseSubscribers must promptly unblock the active SSE handler without killing webhook workers.
	hub.CloseSubscribers()

	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("SubscribeSSE handler did not exit promptly after CloseSubscribers()")
	}
	if got := hub.SubscriberCount(); got != 0 {
		t.Fatalf("SubscriberCount after CloseSubscribers = %d, want 0", got)
	}

	// External delivery workers remain active until Shutdown.
	hub.Publish(Event{EventType: EventEnded, CallID: "post-close-subs"})
	select {
	case <-delivered:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected webhook worker to remain running after CloseSubscribers")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := hub.Shutdown(ctx); err != nil {
		t.Fatalf("hub.Shutdown failed: %v", err)
	}
}
