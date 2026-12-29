package fcm

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ad/domru/config"
	"github.com/ad/domru/proptech"
)

const (
	DefaultMTalkAddr         = "mtalk.google.com:5228"
	DefaultAbortAfterErrors  = 3
	DefaultWatchdogInterval  = 2 * time.Minute
	DefaultHeartbeatInterval = 20 * time.Second
	heartbeatAckTimeout      = 5 * time.Second
	DefaultReconnectDelay    = 1 * time.Second
	DefaultDialTimeout       = 10 * time.Second
	maxPersistentIDHistory   = 100
)

// DefaultRetryBackoffs matches FCM_RETRY_BACKOFFS in reference fcm.py:
// 15m → 1h → 6h → 24h (repeating 24h thereafter).
var DefaultRetryBackoffs = []time.Duration{
	15 * time.Minute,
	1 * time.Hour,
	6 * time.Hour,
	24 * time.Hour,
}

// PushBinder binds and unbinds the FCM push token with the operator backend.
type PushBinder interface {
	RegisterPushDevice(ctx context.Context, token string) error
	UnregisterPushDevice(ctx context.Context) error
}

// CredentialsStore loads and persists per-account FCM credentials.
type CredentialsStore interface {
	Load() *config.FCMCredentials
	Save(creds *config.FCMCredentials) error
}

// MTalkDialer establishes a connection (TLS in production, TCP/pipe in tests)
// to the Google MCS MTalk endpoint.
type MTalkDialer func(ctx context.Context, addr string) (net.Conn, error)

// DefaultMTalkDialer connects via TLS 1.2+ to mtalk.google.com:5228.
func DefaultMTalkDialer(ctx context.Context, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = "mtalk.google.com"
	}
	d := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: DefaultDialTimeout},
		Config: &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: host,
		},
	}
	return d.DialContext(ctx, "tcp", addr)
}

// StoreCredentials adapts *config.Store for a single accountID.
type StoreCredentials struct {
	Store     *config.Store
	AccountID string
}

func (s StoreCredentials) Load() *config.FCMCredentials {
	if s.Store == nil || s.AccountID == "" {
		return nil
	}
	acc, ok := s.Store.Get(s.AccountID)
	if !ok {
		return nil
	}
	return acc.FCMCredentials
}

func (s StoreCredentials) Save(creds *config.FCMCredentials) error {
	if s.Store == nil || s.AccountID == "" {
		return nil
	}
	return s.Store.UpdateFCMCredentials(s.AccountID, creds)
}

// ProptechBinder adapts *proptech.Client to PushBinder for a single account.
type ProptechBinder struct {
	Client *proptech.Client
	Creds  func() proptech.Credentials
}

func (b ProptechBinder) RegisterPushDevice(ctx context.Context, token string) error {
	if b.Client == nil || b.Creds == nil {
		return nil
	}
	return b.Client.RegisterPushDevice(ctx, b.Creds(), token)
}

func (b ProptechBinder) UnregisterPushDevice(ctx context.Context) error {
	if b.Client == nil || b.Creds == nil {
		return nil
	}
	return b.Client.UnregisterPushDevice(ctx, b.Creds())
}

// RecoveryPhase tracks the per-account circuit-breaker state machine.
type RecoveryPhase string

const (
	PhaseHealthy   RecoveryPhase = "healthy"
	PhaseSuspect   RecoveryPhase = "suspect"
	PhaseVerifying RecoveryPhase = "verifying"
	PhaseOpen      RecoveryPhase = "open"
)

// Status is a sanitized, secret-free snapshot of a Listener's live state.
type Status struct {
	Phase          RecoveryPhase `json:"phase"`
	Connected      bool          `json:"connected"`
	BindingPending bool          `json:"binding_pending"`
	NextProbeAt    *time.Time    `json:"next_probe_at,omitempty"`
	Brand          string        `json:"brand,omitempty"`
	ProjectID      string        `json:"project_id,omitempty"`
	LastErrorClass string        `json:"last_error_class,omitempty"`
}

// ListenerConfig configures a per-account FCM MTalk Listener.
type ListenerConfig struct {
	AccountID           string
	Brand               proptech.AppBrand
	Binder              PushBinder
	Store               CredentialsStore
	Registrar           *Registrar
	Dialer              MTalkDialer
	MTalkAddr           string
	OnEvent             func(DoorbellEvent)
	Logf                func(format string, args ...any)
	AbortAfterErrors    int
	WatchdogInterval    time.Duration
	HeartbeatInterval   time.Duration
	ReconnectDelay      time.Duration
	RetryBackoffs       []time.Duration
	DisableAutoWatchdog bool
	Now                 func() time.Time
}

// Listener maintains a persistent Google MTalk push connection, operator token
// binding, and a bounded circuit-breaker watchdog for one account.
type Listener struct {
	cfg ListenerConfig

	// transitionMu serializes Start, Stop, and WatchdogTick transitions.
	// stateMu is a leaf lock protecting scalar status fields so Status() and
	// FCMToken() never block on network I/O.
	transitionMu sync.Mutex
	stateMu      sync.RWMutex

	stopping            atomic.Bool
	watchdogStarted     bool
	watchdogCancel      context.CancelFunc
	watchdogDone        chan struct{}
	opCancel            context.CancelFunc
	session             *mtalkSession
	fcmToken            string
	phase               RecoveryPhase
	nextProbeAt         *time.Time
	backoffIndex        int
	bindingPending      bool
	bindingNextRetryAt  *time.Time
	bindingBackoffIndex int
	lastErrorClass      string
}

// NewListener creates a Listener with sensible defaults filled in.
func NewListener(cfg ListenerConfig) *Listener {
	if cfg.Registrar == nil {
		cfg.Registrar = NewRegistrar(nil)
	}
	if cfg.Dialer == nil {
		cfg.Dialer = DefaultMTalkDialer
	}
	if cfg.MTalkAddr == "" {
		cfg.MTalkAddr = DefaultMTalkAddr
	}
	if cfg.AbortAfterErrors <= 0 {
		cfg.AbortAfterErrors = DefaultAbortAfterErrors
	}
	if cfg.WatchdogInterval <= 0 {
		cfg.WatchdogInterval = DefaultWatchdogInterval
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = DefaultHeartbeatInterval
	}
	if cfg.ReconnectDelay <= 0 {
		cfg.ReconnectDelay = DefaultReconnectDelay
	}
	if len(cfg.RetryBackoffs) == 0 {
		cfg.RetryBackoffs = append([]time.Duration(nil), DefaultRetryBackoffs...)
	} else {
		cfg.RetryBackoffs = append([]time.Duration(nil), cfg.RetryBackoffs...)
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}
	return &Listener{
		cfg:   cfg,
		phase: PhaseHealthy,
	}
}

// Start performs an initial contained connect attempt and launches the
// periodic watchdog. Start never fails on Google/operator errors and is
// idempotent if already started.
func (l *Listener) Start(ctx context.Context) error {
	l.transitionMu.Lock()
	defer l.transitionMu.Unlock()

	if l.stopping.Load() || l.watchdogStarted {
		return nil
	}

	opCtx, opCancel := context.WithCancel(context.Background())
	l.stateMu.Lock()
	l.opCancel = opCancel
	l.stateMu.Unlock()

	// Derive initial connect context from both caller ctx and listener opCtx.
	connectCtx, cancelConnect := context.WithCancel(opCtx)
	if ctx != nil {
		stopWatch := context.AfterFunc(ctx, cancelConnect)
		defer stopWatch()
	}
	defer cancelConnect()

	l.connectLocked(connectCtx)
	if l.stopping.Load() {
		l.disconnectLocked()
		return nil
	}

	l.watchdogStarted = true
	if !l.cfg.DisableAutoWatchdog {
		wdCtx, wdCancel := context.WithCancel(opCtx)
		done := make(chan struct{})
		l.stateMu.Lock()
		l.watchdogCancel = wdCancel
		l.watchdogDone = done
		l.stateMu.Unlock()
		go l.watchdogLoop(wdCtx, done)
	}
	return nil
}

// Stop stops the watchdog, waits for any active transition, closes the MTalk
// socket, and optionally unregisters the push device with the operator.
// Stop is idempotent.
func (l *Listener) Stop(ctx context.Context, unregister bool) error {
	l.stopping.Store(true)

	l.stateMu.Lock()
	if l.watchdogCancel != nil {
		l.watchdogCancel()
		l.watchdogCancel = nil
	}
	if l.opCancel != nil {
		l.opCancel()
		l.opCancel = nil
	}
	wdDone := l.watchdogDone
	l.watchdogDone = nil
	l.bindingPending = false
	l.bindingNextRetryAt = nil
	l.bindingBackoffIndex = 0
	l.stateMu.Unlock()

	if wdDone != nil {
		<-wdDone
	}

	l.transitionMu.Lock()
	l.watchdogStarted = false
	l.disconnectLocked()
	l.transitionMu.Unlock()

	if unregister && l.cfg.Binder != nil {
		unregCtx := ctx
		if unregCtx == nil {
			unregCtx = context.Background()
		}
		if err := l.cfg.Binder.UnregisterPushDevice(unregCtx); err != nil {
			l.cfg.Logf("fcm[%s]: push device unregister failed (%s)", l.cfg.AccountID, classifyError(err))
		}
	}
	return nil
}

// FCMToken returns the current FCM push token (for SIP REGISTER pn-tok), or "".
func (l *Listener) FCMToken() string {
	l.stateMu.RLock()
	defer l.stateMu.RUnlock()
	return l.fcmToken
}

// Status returns a sanitized, secret-free snapshot of the listener state.
func (l *Listener) Status() Status {
	l.stateMu.RLock()
	defer l.stateMu.RUnlock()

	var nextProbe *time.Time
	if l.nextProbeAt != nil {
		t := *l.nextProbeAt
		nextProbe = &t
	}
	connected := l.session != nil && l.session.IsStarted()
	return Status{
		Phase:          l.phase,
		Connected:      connected,
		BindingPending: l.bindingPending,
		NextProbeAt:    nextProbe,
		Brand:          l.cfg.Brand.Code,
		ProjectID:      l.cfg.Brand.FCMProjectID,
		LastErrorClass: l.lastErrorClass,
	}
}

func (l *Listener) watchdogLoop(ctx context.Context, done chan struct{}) {
	defer close(done)
	ticker := time.NewTicker(l.cfg.WatchdogInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			l.WatchdogTick(ctx, l.cfg.Now())
		}
	}
}

// WatchdogTick executes a single watchdog evaluation at timestamp now.
// It implements the exact HEALTHY → SUSPECT → VERIFYING → OPEN state machine
// and pending operator binding retry schedule from fcm.py.
// Overlapping ticks are skipped without advancing backoff.
func (l *Listener) WatchdogTick(ctx context.Context, now time.Time) {
	if l.stopping.Load() {
		return
	}
	if !l.transitionMu.TryLock() {
		return
	}
	defer l.transitionMu.Unlock()

	if l.stopping.Load() {
		return
	}
	if now.IsZero() {
		now = l.cfg.Now()
	}
	if ctx == nil {
		ctx = context.Background()
	}

	l.stateMu.RLock()
	sess := l.session
	phase := l.phase
	nextProbe := l.nextProbeAt
	l.stateMu.RUnlock()

	if sess != nil && sess.IsStarted() {
		l.markHealthyLocked()
		l.retryPendingBindingLocked(ctx, now)
		return
	}

	switch phase {
	case PhaseHealthy:
		// First inactive observation: observe only, give socket a tick to recover.
		l.stateMu.Lock()
		l.phase = PhaseSuspect
		l.stateMu.Unlock()

	case PhaseSuspect:
		l.cfg.Logf("fcm[%s]: push receiver inactive, attempting one reconnect", l.cfg.AccountID)
		if !l.reconnectLocked(ctx) {
			l.openCircuitLocked(now)
		}

	case PhaseVerifying:
		// Replacement did not stay alive through the next tick: open circuit.
		l.disconnectLocked()
		l.openCircuitLocked(now)

	case PhaseOpen:
		if nextProbe != nil && now.Before(*nextProbe) {
			return
		}
		l.cfg.Logf("fcm[%s]: running scheduled recovery probe", l.cfg.AccountID)
		if !l.reconnectLocked(ctx) {
			l.openCircuitLocked(now)
		}
	}
}

func (l *Listener) connectLocked(ctx context.Context) {
	if l.stopping.Load() {
		return
	}

	creds, err := l.cfg.Registrar.CheckinOrRegister(ctx, l.cfg.Brand, l.cfg.Store)
	if err != nil {
		errClass := classifyError(err)
		l.setLastErrorClass(errClass)
		l.cfg.Logf("fcm[%s]: checkin/register failed (%s)", l.cfg.AccountID, errClass)
		return
	}

	l.stateMu.Lock()
	l.fcmToken = creds.FCMToken
	l.stateMu.Unlock()

	if l.stopping.Load() {
		return
	}

	bound := true
	if l.cfg.Binder != nil {
		if err := l.cfg.Binder.RegisterPushDevice(ctx, creds.FCMToken); err != nil {
			bound = false
			l.setLastErrorClass("bind_error")
			l.cfg.Logf("fcm[%s]: operator push binding rejected (%s); will retry", l.cfg.AccountID, classifyError(err))
		}
	}

	if l.stopping.Load() {
		return
	}

	sess, err := newMTalkSession(l, creds)
	if err != nil {
		errClass := classifyError(err)
		l.setLastErrorClass(errClass)
		l.cfg.Logf("fcm[%s]: invalid push keys (%s)", l.cfg.AccountID, errClass)
		return
	}
	if err := sess.Start(ctx); err != nil {
		errClass := classifyError(err)
		l.setLastErrorClass(errClass)
		l.cfg.Logf("fcm[%s]: mtalk start failed (%s)", l.cfg.AccountID, errClass)
		return
	}

	if l.stopping.Load() {
		sess.Stop()
		return
	}

	l.stateMu.Lock()
	l.session = sess
	l.bindingPending = !bound
	l.bindingNextRetryAt = nil
	l.bindingBackoffIndex = 0
	if bound {
		l.lastErrorClass = ""
	}
	l.stateMu.Unlock()

	bindState := "accepted"
	if !bound {
		bindState = "pending"
	}
	l.cfg.Logf(
		"fcm[%s]: listener started (brand=%s, appId=%d, project=%s, binding=%s)",
		l.cfg.AccountID,
		l.cfg.Brand.Code,
		l.cfg.Brand.AppID,
		l.cfg.Brand.FCMProjectID,
		bindState,
	)
}

func (l *Listener) disconnectLocked() {
	l.stateMu.Lock()
	sess := l.session
	l.session = nil
	l.bindingPending = false
	l.bindingNextRetryAt = nil
	l.bindingBackoffIndex = 0
	l.stateMu.Unlock()

	if sess != nil {
		sess.Stop()
	}
}

func (l *Listener) reconnectLocked(ctx context.Context) bool {
	l.disconnectLocked()
	if l.stopping.Load() {
		return false
	}
	l.connectLocked(ctx)
	if l.stopping.Load() {
		l.disconnectLocked()
		return false
	}
	l.stateMu.Lock()
	l.phase = PhaseVerifying
	l.stateMu.Unlock()
	return true
}

func (l *Listener) markHealthyLocked() {
	l.stateMu.Lock()
	recovered := l.phase == PhaseVerifying || l.phase == PhaseOpen
	l.phase = PhaseHealthy
	l.nextProbeAt = nil
	l.backoffIndex = 0
	if !l.bindingPending {
		l.lastErrorClass = ""
	}
	l.stateMu.Unlock()

	if recovered {
		l.cfg.Logf("fcm[%s]: push receiver recovered", l.cfg.AccountID)
	}
}

func (l *Listener) openCircuitLocked(now time.Time) {
	if l.stopping.Load() {
		return
	}
	l.stateMu.Lock()
	delay := l.cfg.RetryBackoffs[l.backoffIndex]
	if l.backoffIndex < len(l.cfg.RetryBackoffs)-1 {
		l.backoffIndex++
	}
	next := now.Add(delay)
	l.nextProbeAt = &next
	l.phase = PhaseOpen
	l.stateMu.Unlock()

	l.cfg.Logf("fcm[%s]: circuit open; next recovery probe in %s", l.cfg.AccountID, delay)
}

func (l *Listener) retryPendingBindingLocked(ctx context.Context, now time.Time) {
	l.stateMu.RLock()
	pending := l.bindingPending
	token := l.fcmToken
	nextRetry := l.bindingNextRetryAt
	l.stateMu.RUnlock()

	if !pending || token == "" || l.stopping.Load() || l.cfg.Binder == nil {
		return
	}
	if nextRetry != nil && now.Before(*nextRetry) {
		return
	}

	err := l.cfg.Binder.RegisterPushDevice(ctx, token)
	if l.stopping.Load() {
		return
	}
	if err == nil {
		l.stateMu.Lock()
		l.bindingPending = false
		l.bindingNextRetryAt = nil
		l.bindingBackoffIndex = 0
		l.lastErrorClass = ""
		l.stateMu.Unlock()
		l.cfg.Logf("fcm[%s]: operator push binding restored", l.cfg.AccountID)
		return
	}

	l.stateMu.Lock()
	delay := l.cfg.RetryBackoffs[l.bindingBackoffIndex]
	if l.bindingBackoffIndex < len(l.cfg.RetryBackoffs)-1 {
		l.bindingBackoffIndex++
	}
	next := now.Add(delay)
	l.bindingNextRetryAt = &next
	l.lastErrorClass = "bind_error"
	l.stateMu.Unlock()

	l.cfg.Logf("fcm[%s]: operator push binding retry failed (%s); next retry in %s", l.cfg.AccountID, classifyError(err), delay)
}

func (l *Listener) setLastErrorClass(class string) {
	l.stateMu.Lock()
	l.lastErrorClass = class
	l.stateMu.Unlock()
}

func (l *Listener) dispatchEvent(ev DoorbellEvent) {
	if l.stopping.Load() || l.cfg.OnEvent == nil {
		return
	}
	l.cfg.OnEvent(ev)
}

// --- Persistent MTalk Socket Session --------------------------------------- //

type mtalkSession struct {
	listener   *Listener
	creds      *Credentials
	privKeyRaw []byte
	authSecret []byte

	started atomic.Bool
	closed  atomic.Bool

	connMu  sync.Mutex
	writeMu sync.Mutex
	conn    net.Conn

	done   chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	streamMu      sync.Mutex
	lastStreamID  int32
	lastMessage   time.Time
	persistentIDs []string
}

func newMTalkSession(l *Listener, creds *Credentials) (*mtalkSession, error) {
	privRaw, err := creds.PrivateKeyBytes()
	if err != nil {
		return nil, err
	}
	authSecret, err := creds.AuthSecretBytes()
	if err != nil {
		return nil, err
	}
	sessCtx, sessCancel := context.WithCancel(context.Background())
	return &mtalkSession{
		listener:   l,
		creds:      creds,
		privKeyRaw: privRaw,
		authSecret: authSecret,
		done:       make(chan struct{}),
		ctx:        sessCtx,
		cancel:     sessCancel,
	}, nil
}

func (s *mtalkSession) IsStarted() bool {
	return s.started.Load()
}

func (s *mtalkSession) Start(ctx context.Context) error {
	conn, err := s.dialAndLogin(ctx)
	if err != nil {
		return err
	}

	s.connMu.Lock()
	s.conn = conn
	s.connMu.Unlock()

	s.started.Store(true)
	s.wg.Add(2)
	go s.readLoop()
	go s.heartbeatLoop()
	return nil
}

func (s *mtalkSession) Stop() {
	if !s.closed.CompareAndSwap(false, true) {
		s.cancel()
		s.wg.Wait()
		return
	}
	s.started.Store(false)
	s.cancel()
	close(s.done)
	s.closeCurrentConn()
	s.wg.Wait()
}

func (s *mtalkSession) terminate() {
	s.started.Store(false)
	s.cancel()
	if s.closed.CompareAndSwap(false, true) {
		close(s.done)
	}
	s.closeCurrentConn()
}

func (s *mtalkSession) closeCurrentConn() {
	s.connMu.Lock()
	c := s.conn
	s.conn = nil
	s.connMu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

func (s *mtalkSession) currentConn() net.Conn {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	return s.conn
}

func (s *mtalkSession) writeFrame(conn net.Conn, tag byte, payload []byte) error {
	if conn == nil {
		return net.ErrClosed
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return WriteMCSFrame(conn, tag, payload)
}

func (s *mtalkSession) dialAndLogin(ctx context.Context) (net.Conn, error) {
	conn, err := s.listener.cfg.Dialer(ctx, s.listener.cfg.MTalkAddr)
	if err != nil {
		return nil, fmt.Errorf("dial: %w", err)
	}

	if ctx != nil {
		if deadline, ok := ctx.Deadline(); ok {
			_ = conn.SetDeadline(deadline)
		} else {
			_ = conn.SetDeadline(time.Now().Add(DefaultDialTimeout))
		}
	}

	androidStr := strconv.FormatUint(s.creds.AndroidID, 10)
	secStr := strconv.FormatUint(s.creds.SecurityToken, 10)
	loginReq := LoginRequest{
		ID:                   DefaultChromeVersion,
		Domain:               MCSDomain,
		User:                 androidStr,
		Resource:             androidStr,
		AuthToken:            secStr,
		DeviceID:             "android-" + strconv.FormatUint(s.creds.AndroidID, 16),
		Setting:              []MCSSetting{{Name: "new_vc", Value: "1"}},
		ReceivedPersistentID: s.snapshotPersistentIDs(),
		AdaptiveHeartbeat:    false,
		NetworkType:          1,
		UseRMQ2:              true,
		AuthService:          MCSAuthServiceAndroidID,
	}

	if err := WriteMCSVersion(conn); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("login write version: %w", err)
	}
	if err := WriteMCSFrame(conn, MCSTagLoginRequest, loginReq.Marshal()); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("login write frame: %w", err)
	}

	if err := ReadMCSVersion(conn); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("login read version: %w", err)
	}
	tag, payload, err := ReadMCSFrame(conn)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("login read response: %w", err)
	}
	if tag != MCSTagLoginResponse {
		_ = conn.Close()
		return nil, fmt.Errorf("login unexpected tag: %d", tag)
	}
	var loginResp LoginResponse
	if err := loginResp.Unmarshal(payload); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("login decode response: %w", err)
	}
	if loginResp.Error != nil && loginResp.Error.Code != 0 {
		_ = conn.Close()
		return nil, fmt.Errorf("login rejected: code=%d", loginResp.Error.Code)
	}

	s.streamMu.Lock()
	s.persistentIDs = nil
	s.lastStreamID = 1 // LoginResponse counts as the first inbound message.
	s.lastMessage = time.Now()
	s.streamMu.Unlock()

	// Clear handshake deadline for long-lived push socket.
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func (s *mtalkSession) readLoop() {
	defer s.wg.Done()

	sequentialErrors := 0
	abortLimit := s.listener.cfg.AbortAfterErrors

	for {
		select {
		case <-s.done:
			return
		default:
		}

		conn := s.currentConn()
		if conn == nil {
			s.terminate()
			return
		}

		tag, payload, err := ReadMCSFrame(conn)
		if err != nil {
			if s.closed.Load() {
				return
			}
			sequentialErrors++
			s.listener.setLastErrorClass("stream_error")
			s.closeCurrentConn()
			if sequentialErrors >= abortLimit {
				s.listener.cfg.Logf("fcm[%s]: aborting socket after %d sequential errors", s.listener.cfg.AccountID, sequentialErrors)
				s.terminate()
				return
			}
			if !s.reconnectSocket(&sequentialErrors, abortLimit) {
				s.terminate()
				return
			}
			continue
		}

		s.streamMu.Lock()
		s.lastStreamID++
		lastID := s.lastStreamID
		s.lastMessage = time.Now()
		s.streamMu.Unlock()
		switch tag {
		case MCSTagHeartbeatPing:
			sequentialErrors = 0
			ack := HeartbeatAck{LastStreamIDReceived: lastID}
			_ = s.writeFrame(conn, MCSTagHeartbeatAck, ack.Marshal())

		case MCSTagHeartbeatAck:
			sequentialErrors = 0

		case MCSTagDataMessageStanza:
			var stanza DataMessageStanza
			if err := stanza.Unmarshal(payload); err != nil {
				sequentialErrors++
				s.listener.setLastErrorClass("proto_error")
				if sequentialErrors >= abortLimit {
					s.terminate()
					return
				}
				continue
			}
			if err := s.handleDataStanza(conn, &stanza); err != nil {
				sequentialErrors++
				s.listener.setLastErrorClass(classifyError(err))
				s.listener.cfg.Logf("fcm[%s]: data stanza handling failed (%s)", s.listener.cfg.AccountID, classifyError(err))
				if sequentialErrors >= abortLimit {
					s.listener.cfg.Logf("fcm[%s]: aborting socket after %d sequential errors", s.listener.cfg.AccountID, sequentialErrors)
					s.terminate()
					return
				}
				continue
			}
			sequentialErrors = 0

		case MCSTagClose:
			s.listener.setLastErrorClass("server_close")
			s.terminate()
			return

		case MCSTagIqStanza:
			// Recognized MCS control frames; keep stream alive.
			sequentialErrors = 0

		default:
			// Ignore unknown non-fatal MCS tags without resetting error counter.
		}
	}
}

func (s *mtalkSession) reconnectSocket(sequentialErrors *int, abortLimit int) bool {
	for *sequentialErrors < abortLimit {
		select {
		case <-s.done:
			return false
		case <-time.After(s.listener.cfg.ReconnectDelay):
		}

		dialCtx, cancel := context.WithTimeout(s.ctx, DefaultDialTimeout)
		conn, err := s.dialAndLogin(dialCtx)
		cancel()
		if s.closed.Load() {
			if conn != nil {
				_ = conn.Close()
			}
			return false
		}
		if err != nil {
			*sequentialErrors++
			s.listener.setLastErrorClass(classifyError(err))
			continue
		}
		s.connMu.Lock()
		if s.closed.Load() {
			s.connMu.Unlock()
			_ = conn.Close()
			return false
		}
		s.conn = conn
		s.connMu.Unlock()
		return true
	}
	return false
}

func (s *mtalkSession) handleDataStanza(conn net.Conn, stanza *DataMessageStanza) error {
	appData := make(map[string]string, len(stanza.AppData))
	var cryptoKey, rawEncryption, encryption, contentEncoding string
	for _, item := range stanza.AppData {
		kLower := strings.ToLower(item.Key)
		switch kLower {
		case "crypto-key":
			cryptoKey = NormalizePushHeader(item.Value, "dh")
			appData[item.Key] = cryptoKey
		case "encryption":
			rawEncryption = item.Value
			encryption = NormalizePushHeader(item.Value, "salt")
			appData[item.Key] = encryption
		case "content-encoding":
			contentEncoding = strings.TrimSpace(item.Value)
			appData[item.Key] = item.Value
		default:
			appData[item.Key] = item.Value
		}
	}

	var rawJSON []byte
	if len(stanza.RawData) > 0 {
		trimmed := bytes.TrimSpace(stanza.RawData)
		encLower := strings.ToLower(contentEncoding)
		needsDecrypt := cryptoKey != "" ||
			encryption != "" ||
			encLower == "aesgcm" ||
			encLower == "aes128gcm" ||
			(len(trimmed) > 0 && trimmed[0] != '{')
		if needsDecrypt {
			plain, err := DecryptWebPush(stanza.RawData, cryptoKey, rawEncryption, s.privKeyRaw, s.authSecret)
			if err != nil {
				return err
			}
			rawJSON = plain
		} else {
			rawJSON = trimmed
		}
	}

	// Acknowledge receipt only after successful decryption so failed payloads
	// are not silently dropped without visibility.
	if stanza.PersistentID != "" {
		s.recordPersistentID(stanza.PersistentID)
	}
	if ev, ok := ParseNotification(s.listener.cfg.AccountID, rawJSON, appData); ok {
		s.listener.dispatchEvent(*ev)
	}
	return s.writeFrame(conn, MCSTagIqStanza, selectiveAckIQ(stanza.PersistentID))
}

func (s *mtalkSession) heartbeatLoop() {
	defer s.wg.Done()
	interval := s.listener.cfg.HeartbeatInterval
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-timer.C:
		}
		conn := s.currentConn()
		if conn == nil {
			timer.Reset(interval)
			continue
		}
		s.streamMu.Lock()
		lastID, lastMessage := s.lastStreamID, s.lastMessage
		s.streamMu.Unlock()
		if remaining := interval - time.Since(lastMessage); remaining > 0 {
			timer.Reset(remaining)
			continue
		}
		// A silent socket must reconnect even when writing the ping succeeds.
		deadline := time.Now().Add(heartbeatAckTimeout)
		_ = conn.SetWriteDeadline(deadline)
		ping := HeartbeatPing{LastStreamIDReceived: lastID}
		err := s.writeFrame(conn, MCSTagHeartbeatPing, ping.Marshal())
		_ = conn.SetWriteDeadline(time.Time{})
		if err != nil {
			_ = conn.Close()
			timer.Reset(interval)
			continue
		}
		timer.Reset(time.Until(deadline))
		select {
		case <-s.done:
			return
		case <-timer.C:
		}
		s.streamMu.Lock()
		latest := s.lastMessage
		s.streamMu.Unlock()
		if latest.Equal(lastMessage) {
			_ = conn.Close()
			timer.Reset(interval)
			continue
		}
		timer.Reset(interval - time.Since(latest))
	}
}

func (s *mtalkSession) recordPersistentID(pid string) {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	s.persistentIDs = append(s.persistentIDs, pid)
	if len(s.persistentIDs) > maxPersistentIDHistory {
		s.persistentIDs = append([]string(nil), s.persistentIDs[len(s.persistentIDs)-maxPersistentIDHistory:]...)
	}
}

func (s *mtalkSession) snapshotPersistentIDs() []string {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	if len(s.persistentIDs) == 0 {
		return nil
	}
	out := make([]string, len(s.persistentIDs))
	copy(out, s.persistentIDs)
	return out
}

// classifyError converts arbitrary errors into safe, fixed error class names
// that never expose tokens, keys, or upstream payload bodies in logs/status.
func classifyError(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, context.Canceled):
		return "context_canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, ErrCheckinFailed):
		return "checkin_error"
	case errors.Is(err, ErrGCMRegisterFailed):
		return "gcm_register_error"
	case errors.Is(err, ErrFISFailed):
		return "fis_error"
	case errors.Is(err, ErrFCMRegisterFailed):
		return "fcm_register_error"
	case errors.Is(err, ErrInvalidPushHeader), errors.Is(err, ErrInvalidPushKey),
		errors.Is(err, ErrInvalidPushPayload), errors.Is(err, ErrDecryptFailed):
		return "decrypt_error"
	case errors.Is(err, ErrInvalidCreds):
		return "credentials_error"
	case errors.Is(err, ErrTruncatedProto), errors.Is(err, ErrInvalidWireType),
		errors.Is(err, ErrFrameTooLarge), errors.Is(err, ErrInvalidVersion):
		return "proto_error"
	default:
		msg := err.Error()
		switch {
		case strings.HasPrefix(msg, "dial:"):
			return "dial_error"
		case strings.HasPrefix(msg, "login"):
			return "login_error"
		default:
			return "transport_error"
		}
	}
}
