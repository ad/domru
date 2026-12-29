package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ad/domru/config"
	"github.com/gorilla/websocket"
)

const (
	DefaultDeliveryTimeout   = 5 * time.Second
	DefaultSubscriberBuffer  = 32
	DefaultDeliveryQueueSize = 64
	DefaultDeliveryWorkers   = 2
	DefaultSSEKeepalive      = 25 * time.Second
	DefaultWSPingInterval    = 30 * time.Second
	DefaultWSWriteTimeout    = 5 * time.Second
)

// Options configures an EventHub instance.
type Options struct {
	// Settings specifies initial webhook and HA Supervisor event delivery settings.
	Settings config.NotificationSettings

	// SupervisorToken overrides the SUPERVISOR_TOKEN environment variable when
	// non-empty. When empty, NewEventHub reads os.Getenv("SUPERVISOR_TOKEN").
	SupervisorToken string

	// SupervisorBaseURL overrides DefaultSupervisorBaseURL ("http://supervisor"),
	// primarily for tests.
	SupervisorBaseURL string

	// HTTPClient is used for HA Supervisor and Webhook POSTs. When nil, a client
	// configured with DeliveryTimeout is created.
	HTTPClient *http.Client

	// DeliveryTimeout is the per-request timeout for HA Supervisor and Webhook
	// deliveries. Defaults to DefaultDeliveryTimeout (5s).
	DeliveryTimeout time.Duration

	// SubscriberBuffer is the buffered channel capacity per SSE/WS/channel
	// subscriber. Defaults to DefaultSubscriberBuffer (32).
	SubscriberBuffer int

	// DeliveryQueueSize is the bounded async queue capacity for each external
	// delivery target (HA Supervisor and Webhook). Defaults to 64.
	DeliveryQueueSize int

	// DeliveryWorkers is the number of worker goroutines per external delivery
	// target. Defaults to 2.
	DeliveryWorkers int

	// CheckOrigin customizes the gorilla/websocket Upgrader.CheckOrigin check.
	// Defaults to CheckSameOrigin (allows empty Origin or Origin host matching r.Host).
	CheckOrigin func(r *http.Request) bool

	// Logger receives redacted warning/error messages. Defaults to log.Printf.
	Logger func(format string, args ...any)

	// Now overrides the clock used for event timestamps. Defaults to time.Now.
	Now func() time.Time

	// SSEKeepaliveInterval controls SSE ": keepalive" comments. Zero uses
	// DefaultSSEKeepalive (25s); negative disables keepalives.
	SSEKeepaliveInterval time.Duration

	// WSPingInterval controls WebSocket ping frames. Zero uses
	// DefaultWSPingInterval (30s); negative disables pings.
	WSPingInterval time.Duration

	// WSWriteTimeout controls per-frame WebSocket write deadlines. Defaults to 5s.
	WSWriteTimeout time.Duration
}

type broadcastItem struct {
	event   Event
	payload []byte
}

type subscriber struct {
	id uint64
	ch chan broadcastItem
}

// EventHub broadcasts doorbell and intercom call-state events to SSE clients,
// WebSocket clients, in-process subscribers, the Home Assistant Core Event API,
// and an optional custom webhook without blocking publishers on slow consumers.
type EventHub struct {
	ctx    context.Context
	cancel context.CancelFunc

	mu                sync.RWMutex
	closed            bool
	subsClosed        bool
	settings          config.NotificationSettings
	supervisorToken   string
	supervisorBaseURL string
	nextSubID         uint64
	subs              map[uint64]*subscriber

	haCh      chan haDeliveryJob
	webhookCh chan webhookDeliveryJob
	wg        sync.WaitGroup

	httpClient      *http.Client
	deliveryTimeout time.Duration
	subBuffer       int
	checkOrigin     func(r *http.Request) bool
	logf            func(format string, args ...any)
	now             func() time.Time
	sseKeepalive    time.Duration
	wsPingInterval  time.Duration
	wsWriteTimeout  time.Duration

	droppedSubEvents  atomic.Uint64
	droppedDeliveries atomic.Uint64
}

// NewEventHub creates a running EventHub and starts its bounded async delivery
// workers for Home Assistant Supervisor API and webhook targets.
func NewEventHub(opts Options) *EventHub {
	deliveryTimeout := opts.DeliveryTimeout
	if deliveryTimeout <= 0 {
		deliveryTimeout = DefaultDeliveryTimeout
	}
	subBuffer := opts.SubscriberBuffer
	if subBuffer <= 0 {
		subBuffer = DefaultSubscriberBuffer
	}
	queueSize := opts.DeliveryQueueSize
	if queueSize <= 0 {
		queueSize = DefaultDeliveryQueueSize
	}
	workers := opts.DeliveryWorkers
	if workers <= 0 {
		workers = DefaultDeliveryWorkers
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: deliveryTimeout}
	}

	supervisorToken := strings.TrimSpace(opts.SupervisorToken)
	if supervisorToken == "" {
		supervisorToken = strings.TrimSpace(os.Getenv("SUPERVISOR_TOKEN"))
	}

	supervisorBaseURL := strings.TrimRight(strings.TrimSpace(opts.SupervisorBaseURL), "/")
	if supervisorBaseURL == "" {
		supervisorBaseURL = DefaultSupervisorBaseURL
	}

	checkOrigin := opts.CheckOrigin
	if checkOrigin == nil {
		checkOrigin = CheckSameOrigin
	}

	logf := opts.Logger
	if logf == nil {
		logf = log.Printf
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	sseKeepalive := opts.SSEKeepaliveInterval
	if sseKeepalive == 0 {
		sseKeepalive = DefaultSSEKeepalive
	}

	wsPing := opts.WSPingInterval
	if wsPing == 0 {
		wsPing = DefaultWSPingInterval
	}

	wsWriteTimeout := opts.WSWriteTimeout
	if wsWriteTimeout <= 0 {
		wsWriteTimeout = DefaultWSWriteTimeout
	}

	ctx, cancel := context.WithCancel(context.Background())
	h := &EventHub{
		ctx:               ctx,
		cancel:            cancel,
		settings:          cloneNotificationSettings(opts.Settings),
		supervisorToken:   supervisorToken,
		supervisorBaseURL: supervisorBaseURL,
		subs:              make(map[uint64]*subscriber),
		haCh:              make(chan haDeliveryJob, queueSize),
		webhookCh:         make(chan webhookDeliveryJob, queueSize),
		httpClient:        httpClient,
		deliveryTimeout:   deliveryTimeout,
		subBuffer:         subBuffer,
		checkOrigin:       checkOrigin,
		logf:              logf,
		now:               nowFn,
		sseKeepalive:      sseKeepalive,
		wsPingInterval:    wsPing,
		wsWriteTimeout:    wsWriteTimeout,
	}

	for i := 0; i < workers; i++ {
		h.wg.Add(2)
		go h.runHAWorker()
		go h.runWebhookWorker()
	}

	return h
}

// UpdateSettings atomically replaces the runtime notification settings (webhook
// URL/secret and HA events toggle) for subsequent published events.
func (h *EventHub) UpdateSettings(settings config.NotificationSettings) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.settings = cloneNotificationSettings(settings)
	h.mu.Unlock()
}

// Settings returns a copy of the active notification settings.
func (h *EventHub) Settings() config.NotificationSettings {
	if h == nil {
		return config.NotificationSettings{}
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return cloneNotificationSettings(h.settings)
}

// SubscriberCount returns the number of active subscribers (SSE, WS, and channel).
func (h *EventHub) SubscriberCount() int {
	if h == nil {
		return 0
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subs)
}

// DroppedEvents returns the total number of events dropped due to full
// subscriber buffers or full external delivery queues.
func (h *EventHub) DroppedEvents() uint64 {
	if h == nil {
		return 0
	}
	return h.droppedSubEvents.Load() + h.droppedDeliveries.Load()
}

// Publish fans out ev to all active subscribers (SSE, WS, and in-process
// channels) and enqueues asynchronous deliveries to Home Assistant Supervisor
// API and the configured webhook. Publish never blocks on slow consumers.
func (h *EventHub) Publish(ev Event) {
	if h == nil {
		return
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = h.now().UTC()
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		h.logf("notify: failed to marshal event: %v", err)
		return
	}

	item := broadcastItem{event: ev, payload: payload}

	h.mu.RLock()
	if h.closed {
		h.mu.RUnlock()
		return
	}

	for _, sub := range h.subs {
		select {
		case sub.ch <- item:
		default:
			h.droppedSubEvents.Add(1)
		}
	}

	if h.supervisorToken != "" && h.settings.IsHAEventsEnabled() {
		job := haDeliveryJob{
			endpoint: h.supervisorBaseURL + HAEventPath,
			token:    h.supervisorToken,
			payload:  payload,
		}
		select {
		case h.haCh <- job:
		default:
			h.droppedDeliveries.Add(1)
		}
	}

	if webhookURL := strings.TrimSpace(h.settings.WebhookURL); webhookURL != "" {
		job := webhookDeliveryJob{
			targetURL: webhookURL,
			secret:    h.settings.WebhookSecret,
			payload:   payload,
		}
		select {
		case h.webhookCh <- job:
		default:
			h.droppedDeliveries.Add(1)
		}
	}
	h.mu.RUnlock()
}

// Subscribe registers an in-process channel subscriber. The returned channel is
// closed when unsubscribe is called or the EventHub shuts down.
func (h *EventHub) Subscribe() (<-chan Event, func()) {
	if h == nil {
		ch := make(chan Event)
		close(ch)
		return ch, func() {}
	}
	sub, unsub, ok := h.subscribeRaw()
	if !ok {
		ch := make(chan Event)
		close(ch)
		return ch, func() {}
	}

	out := make(chan Event, h.subBuffer)
	go func() {
		defer close(out)
		for item := range sub.ch {
			select {
			case out <- item.event:
			default:
				h.droppedSubEvents.Add(1)
			}
		}
	}()
	return out, unsub
}

// CheckSameOrigin validates WebSocket Origin headers against r.Host to protect
// against Cross-Site WebSocket Hijacking (CSWSH). Empty Origin headers
// (non-browser clients) are permitted.
func CheckSameOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func (h *EventHub) subscribeRaw() (*subscriber, func(), bool) {
	h.mu.Lock()
	if h.closed || h.subsClosed {
		h.mu.Unlock()
		return nil, func() {}, false
	}
	h.nextSubID++
	id := h.nextSubID
	sub := &subscriber{
		id: id,
		ch: make(chan broadcastItem, h.subBuffer),
	}
	h.subs[id] = sub
	h.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			h.mu.Lock()
			if existing, ok := h.subs[id]; ok {
				delete(h.subs, id)
				close(existing.ch)
			}
			h.mu.Unlock()
		})
	}
	return sub, unsub, true
}

// SubscribeSSE serves a Server-Sent Events stream (GET /v2/events/stream),
// pushing each published event as an SSE frame until the client disconnects or
// the EventHub shuts down.
func (h *EventHub) SubscribeSSE(w http.ResponseWriter, r *http.Request) {
	if h == nil {
		http.Error(w, "event hub unavailable", http.StatusServiceUnavailable)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	sub, unsub, ok := h.subscribeRaw()
	if !ok {
		http.Error(w, "event hub closed", http.StatusServiceUnavailable)
		return
	}
	defer unsub()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte(": connected\n\n")); err != nil {
		return
	}
	flusher.Flush()

	var keepaliveC <-chan time.Time
	if h.sseKeepalive > 0 {
		ticker := time.NewTicker(h.sseKeepalive)
		defer ticker.Stop()
		keepaliveC = ticker.C
	}

	reqDone := r.Context().Done()
	hubDone := h.ctx.Done()

	for {
		select {
		case <-reqDone:
			return
		case <-hubDone:
			return
		case item, open := <-sub.ch:
			if !open {
				return
			}
			if err := writeSSEFrame(w, item.event.EventType, item.payload); err != nil {
				return
			}
			flusher.Flush()
		case <-keepaliveC:
			if _, err := w.Write([]byte(": keepalive\n\n")); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func writeSSEFrame(w http.ResponseWriter, eventType string, payload []byte) error {
	cleanType := sanitizeSSEField(eventType)
	if cleanType != "" {
		if _, err := fmt.Fprintf(w, "event: %s\n", cleanType); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
		return err
	}
	return nil
}

func sanitizeSSEField(v string) string {
	v = strings.ReplaceAll(v, "\r", "")
	v = strings.ReplaceAll(v, "\n", "")
	return strings.TrimSpace(v)
}

// SubscribeWS upgrades an HTTP connection to WebSocket (GET /v2/ws) via
// gorilla/websocket and streams published events as JSON text frames until the
// client disconnects or the EventHub shuts down.
func (h *EventHub) SubscribeWS(w http.ResponseWriter, r *http.Request) {
	if h == nil {
		http.Error(w, "event hub unavailable", http.StatusServiceUnavailable)
		return
	}

	sub, unsub, ok := h.subscribeRaw()
	if !ok {
		http.Error(w, "event hub closed", http.StatusServiceUnavailable)
		return
	}

	upgrader := websocket.Upgrader{
		ReadBufferSize:  1024,
		WriteBufferSize: 4096,
		CheckOrigin:     h.checkOrigin,
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		unsub()
		return
	}

	conn.SetReadLimit(4096)
	if h.wsPingInterval > 0 {
		_ = conn.SetReadDeadline(time.Now().Add(h.wsPingInterval * 2))
		conn.SetPongHandler(func(string) error {
			return conn.SetReadDeadline(time.Now().Add(h.wsPingInterval * 2))
		})
	}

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

	var pingC <-chan time.Time
	if h.wsPingInterval > 0 {
		ticker := time.NewTicker(h.wsPingInterval)
		defer ticker.Stop()
		pingC = ticker.C
	}

	reqDone := r.Context().Done()
	hubDone := h.ctx.Done()

	for {
		select {
		case <-readDone:
			return
		case <-reqDone:
			h.writeWSClose(conn)
			return
		case <-hubDone:
			h.writeWSClose(conn)
			return
		case item, open := <-sub.ch:
			if !open {
				h.writeWSClose(conn)
				return
			}
			_ = conn.SetWriteDeadline(time.Now().Add(h.wsWriteTimeout))
			if err := conn.WriteMessage(websocket.TextMessage, item.payload); err != nil {
				return
			}
		case <-pingC:
			_ = conn.SetWriteDeadline(time.Now().Add(h.wsWriteTimeout))
			if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func (h *EventHub) writeWSClose(conn *websocket.Conn) {
	_ = conn.SetWriteDeadline(time.Now().Add(h.wsWriteTimeout))
	_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
}

// CloseSubscribers closes all active SSE, WebSocket, and channel subscriber
// streams immediately and stops accepting new subscribers, while leaving
// external HA Supervisor and webhook delivery workers running until Shutdown.
// Call this before http.Server.Shutdown so long-lived SSE/WS handlers exit
// promptly without waiting for the HTTP shutdown deadline.
func (h *EventHub) CloseSubscribers() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.subsClosed = true
	for id, sub := range h.subs {
		delete(h.subs, id)
		close(sub.ch)
	}
	h.mu.Unlock()
}

// Shutdown stops accepting new subscribers and events, closes all active
// subscriber streams, and waits for queued HA Supervisor and webhook deliveries
// to finish until ctx expires. If ctx expires first, remaining in-flight HTTP
// requests are cancelled.
func (h *EventHub) Shutdown(ctx context.Context) error {
	if h == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	h.closeChannels()

	done := make(chan struct{})
	go func() {
		h.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		h.cancel()
		return nil
	case <-ctx.Done():
		h.cancel()
		<-done
		return ctx.Err()
	}
}

// Close immediately cancels in-flight deliveries, closes all active subscriber
// streams, and waits for background worker goroutines to exit.
func (h *EventHub) Close() {
	if h == nil {
		return
	}
	h.cancel()
	h.closeChannels()
	h.wg.Wait()
}

func (h *EventHub) closeChannels() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	h.subsClosed = true
	for id, sub := range h.subs {
		delete(h.subs, id)
		close(sub.ch)
	}
	close(h.haCh)
	close(h.webhookCh)
	h.mu.Unlock()
}

func cloneNotificationSettings(s config.NotificationSettings) config.NotificationSettings {
	cp := s
	if s.HAEventsEnabled != nil {
		v := *s.HAEventsEnabled
		cp.HAEventsEnabled = &v
	}
	return cp
}
