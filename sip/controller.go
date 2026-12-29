package sip

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ad/domru/fcm"
	"github.com/ad/domru/go2rtc"
	"github.com/ad/domru/proptech"
)

const (
	PhaseIdle       = "idle"
	PhaseRinging    = "ringing"
	PhaseConnecting = "connecting"
	PhaseActive     = "active"
	PhaseEnded      = "ended"
	PhaseError      = "error"

	// DefaultCallStreamName matches go2rtc.DefaultCallStreamName ("eg_intercom_call").
	DefaultCallStreamName = go2rtc.DefaultCallStreamName

	DefaultMintTimeout        = 8 * time.Second
	DefaultHoldMax            = 40 * time.Second
	DefaultCallWindowFallback = 35 * time.Second
	DefaultRingGrace          = 3 * time.Second
	DefaultMaxActiveCall      = 120 * time.Second
	DefaultIdleResetDelay     = 6 * time.Second
)

var (
	// ErrCallAlreadyActive is returned by Answer when a SIP call is already in progress.
	ErrCallAlreadyActive = errors.New("intercom call is already active")
	// ErrNoActiveCall is returned by Answer when there is no ringing call within its window.
	ErrNoActiveCall = errors.New("no active ringing intercom call")
	// ErrCallIDMismatch is returned when Answer/Hangup specifies a different call ID.
	ErrCallIDMismatch = errors.New("call id does not match active call")
	// ErrMissingFCMToken is returned when fallback Answer cannot obtain an FCM token.
	ErrMissingFCMToken = errors.New("fcm push token is not ready for SIP registration")
	// ErrMissingMinter is returned when MintSipDevice is not configured.
	ErrMissingMinter = errors.New("sip credential minter is not configured")
)

// CallStreamManager is the subset of *go2rtc.StreamManager used by CallController
// to register and clean up the combined intercom call stream (`eg_intercom_call`).
type CallStreamManager interface {
	PutCallStream(ctx context.Context, cameraID, audioBridgeURL string) (string, error)
	RemoveCallStream(ctx context.Context) error
}

// CallStateSnapshot is the observable state of the intercom call controller.
type CallStateSnapshot struct {
	Phase           string    `json:"phase"`
	CallID          string    `json:"call_id,omitempty"`
	AccountID       string    `json:"account_id,omitempty"`
	PlaceID         string    `json:"place_id,omitempty"`
	AccessControlID string    `json:"access_control_id,omitempty"`
	CameraID        string    `json:"camera_id,omitempty"`
	GateName        string    `json:"gate_name,omitempty"`
	Apartment       string    `json:"apartment,omitempty"`
	AllowOpen       bool      `json:"allow_open,omitempty"`
	Go2RTCStream    string    `json:"go2rtc_stream,omitempty"`
	PayloadType     int       `json:"payload_type"`
	Codec           string    `json:"codec,omitempty"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// ActiveCall tracks the currently ringing or active doorbell call within its
// CallInvalidated response window.
type ActiveCall struct {
	CallID          string
	AccountID       string
	PlaceID         string
	AccessControlID string
	CameraID        string
	GateName        string
	Apartment       string
	AllowOpen       bool
	Deadline        time.Time
}

func sameActiveCall(a, b *ActiveCall) bool {
	if a == nil || b == nil {
		return false
	}
	return a.CallID == b.CallID &&
		a.AccountID == b.AccountID &&
		a.AccessControlID == b.AccessControlID
}

// ControllerOptions configures CallController dependencies and timing guards.
type ControllerOptions struct {
	MintSipDevice  func(ctx context.Context, accountID, placeID, accessControlID string) (*proptech.SipDevice, error)
	FCMToken       func(accountID string) string
	PushAppID      func(accountID string) string
	CameraResolver func(accountID, placeID, accessControlID string) string
	Go2RTC         CallStreamManager

	// Optional overrides for testing / customization.
	ManagerConfig         ManagerConfig
	RegistrarAddrOverride string
	ManagerFactory        func(cfg ManagerConfig) *SipManager
	BridgeFactory         func(hostIP string, payloadType int) *AudioBridge
	DetectLANIP           func() string
	Now                   func() time.Time

	MintTimeout        time.Duration
	HoldMax            time.Duration
	CallWindowFallback time.Duration
	RingGrace          time.Duration
	MaxActiveCall      time.Duration
	IdleResetDelay     time.Duration
}

type downlinkSink struct {
	id    uint64
	feed  func([]byte)
	onEnd func()
}

type stateListener struct {
	id uint64
	fn func(CallStateSnapshot)
}

// CallController orchestrates the full intercom doorbell call lifecycle:
// FCM ring -> MintSipDevice -> SipManager.RegisterAndHold -> Answer ->
// bidirectional RTP audio (multi-sink downlink + UplinkSink + AudioBridge/go2rtc)
// -> Hangup / OnDoorOpened / panel CANCEL / remote BYE / timeout guards.
type CallController struct {
	opts ControllerOptions

	// opMu serializes hold, Answer, Hangup, releaseHeld, and switchCaller
	// so two SipManagers never race for call ownership.
	opMu sync.Mutex

	mu              sync.Mutex
	snapshot        CallStateSnapshot
	active          *ActiveCall
	ending          *ActiveCall
	manager         *SipManager
	bridge          *AudioBridge
	uplinkSink      *UplinkSink
	downlinkSinks   []*downlinkSink
	downlinkPackets uint64
	stateListeners  []*stateListener
	nextID          uint64
	holdCancel      context.CancelFunc

	callTimer *time.Timer
	holdTimer *time.Timer
	ringTimer *time.Timer
	idleTimer *time.Timer
	closed    bool

	wg sync.WaitGroup
}

// NewCallController constructs a CallController in PhaseIdle.
func NewCallController(opts ControllerOptions) *CallController {
	if opts.MintTimeout <= 0 {
		opts.MintTimeout = DefaultMintTimeout
	}
	if opts.HoldMax <= 0 {
		opts.HoldMax = DefaultHoldMax
	}
	if opts.CallWindowFallback <= 0 {
		opts.CallWindowFallback = DefaultCallWindowFallback
	}
	if opts.RingGrace <= 0 {
		opts.RingGrace = DefaultRingGrace
	}
	if opts.MaxActiveCall <= 0 {
		opts.MaxActiveCall = DefaultMaxActiveCall
	}
	if opts.IdleResetDelay <= 0 {
		opts.IdleResetDelay = DefaultIdleResetDelay
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.DetectLANIP == nil {
		opts.DetectLANIP = DetectLANIP
	}
	if opts.ManagerFactory == nil {
		opts.ManagerFactory = NewManager
	}
	if opts.BridgeFactory == nil {
		opts.BridgeFactory = func(hostIP string, payloadType int) *AudioBridge {
			return NewAudioBridge(hostIP, payloadType)
		}
	}

	now := opts.Now().UTC()
	return &CallController{
		opts: opts,
		snapshot: CallStateSnapshot{
			Phase:     PhaseIdle,
			UpdatedAt: now,
		},
	}
}

// State returns the current CallStateSnapshot.
func (c *CallController) State() CallStateSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshot
}

// DownlinkPackets returns the count of downlink RTP frames dispatched during
// the current or most recent call.
func (c *CallController) DownlinkPackets() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.downlinkPackets
}

// OnStateChange registers a callback invoked whenever CallStateSnapshot changes.
// Returns an idempotent unsubscribe function.
func (c *CallController) OnStateChange(fn func(CallStateSnapshot)) func() {
	if fn == nil {
		return func() {}
	}
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.stateListeners = append(c.stateListeners, &stateListener{id: id, fn: fn})
	c.mu.Unlock()

	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		for i, l := range c.stateListeners {
			if l.id == id {
				c.stateListeners = append(c.stateListeners[:i], c.stateListeners[i+1:]...)
				return
			}
		}
	}
}

// AddDownlinkSink subscribes a consumer to G.711 downlink audio frames for the
// active call. onEnd (if non-nil) is invoked once when the call terminates.
// If the controller is closed or not in PhaseActive/PhaseConnecting, onEnd is
// invoked immediately (outside lock) and a no-op unsubscribe is returned,
// eliminating the TOCTOU window between state inspection and subscription.
func (c *CallController) AddDownlinkSink(feed func([]byte), onEnd func()) func() {
	if feed == nil && onEnd == nil {
		return func() {}
	}
	c.mu.Lock()
	if c.closed || (c.snapshot.Phase != PhaseActive && c.snapshot.Phase != PhaseConnecting) {
		c.mu.Unlock()
		if onEnd != nil {
			onEnd()
		}
		return func() {}
	}
	c.nextID++
	id := c.nextID
	c.downlinkSinks = append(c.downlinkSinks, &downlinkSink{
		id:    id,
		feed:  feed,
		onEnd: onEnd,
	})
	c.mu.Unlock()

	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		for i, s := range c.downlinkSinks {
			if s.id == id {
				c.downlinkSinks = append(c.downlinkSinks[:i], c.downlinkSinks[i+1:]...)
				return
			}
		}
	}
}

// FeedUplink ingests Int16 little-endian PCM from a microphone/WebSocket into
// the active call's UplinkSink. Returns true if an active uplink sink accepted
// the audio, or false when no call is active.
func (c *CallController) FeedUplink(pcm []byte, sampleRate int) bool {
	c.mu.Lock()
	sink := c.uplinkSink
	c.mu.Unlock()
	if sink == nil {
		return false
	}
	sink.Feed(pcm, sampleRate)
	return true
}

// HandleDoorbellEvent processes incoming FCM "ring" and "ended" events.
func (c *CallController) HandleDoorbellEvent(ctx context.Context, ev fcm.DoorbellEvent) {
	if ctx == nil {
		ctx = context.Background()
	}
	switch ev.EventType {
	case "ring":
		c.handleRingEvent(ctx, ev)
	case "ended":
		c.handleEndedEvent(ev)
	}
}

func (c *CallController) handleRingEvent(ctx context.Context, ev fcm.DoorbellEvent) {
	now := c.opts.Now().UTC()
	deadline := c.computeDeadline(ev.CallInvalidated, now)
	if !now.Before(deadline) {
		// Stale FCM replay whose response window has already expired.
		return
	}

	camID := ""
	if c.opts.CameraResolver != nil {
		camID = c.opts.CameraResolver(ev.AccountID, ev.PlaceID, ev.AccessControlID)
	}

	call := &ActiveCall{
		CallID:          ev.CallID,
		AccountID:       ev.AccountID,
		PlaceID:         ev.PlaceID,
		AccessControlID: ev.AccessControlID,
		CameraID:        camID,
		GateName:        ev.GateName,
		Apartment:       ev.Apartment,
		AllowOpen:       ev.AllowOpen,
		Deadline:        deadline,
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	if sameActiveCall(call, c.ending) {
		// Duplicate ring for a call currently hanging up.
		c.mu.Unlock()
		return
	}
	if c.snapshot.Phase == PhaseConnecting {
		// Answer is currently in flight; do not interrupt.
		c.mu.Unlock()
		return
	}
	if c.manager != nil {
		if c.manager.InCall() {
			// Active SIP conversation in progress; ignore rings from other panels.
			c.mu.Unlock()
			return
		}
		if sameActiveCall(call, c.active) {
			// Duplicate ring for the same held call.
			c.mu.Unlock()
			return
		}
	}

	// If holding another panel, detach old manager and switch caller.
	var oldManager *SipManager
	if c.manager != nil {
		oldManager = c.manager
		c.manager = nil
		oldManager.Detach()
	}
	if c.holdCancel != nil {
		c.holdCancel()
		c.holdCancel = nil
	}

	c.active = call
	snap, listeners := c.setPhaseLocked(PhaseRinging, call, "")
	c.scheduleRingTimeoutLocked(call, now)
	c.wg.Add(1)
	c.mu.Unlock()

	notifyStateListeners(snap, listeners)

	go func() {
		defer c.wg.Done()
		if oldManager != nil {
			c.switchCaller(ctx, oldManager, call)
		} else {
			c.holdCurrent(ctx, call)
		}
	}()
}

func (c *CallController) handleEndedEvent(ev fcm.DoorbellEvent) {
	c.mu.Lock()
	if c.closed || c.active == nil {
		c.mu.Unlock()
		return
	}
	// Cross-call guard: ignore ended events belonging to a different call/panel.
	if (ev.CallID != "" && c.active.CallID != "" && ev.CallID != c.active.CallID) ||
		(ev.AccessControlID != "" && ev.AccessControlID != c.active.AccessControlID) ||
		(ev.AccountID != "" && c.active.AccountID != "" && ev.AccountID != c.active.AccountID) {
		c.mu.Unlock()
		return
	}
	// Ignore FCM CALL_END_ANSWERED_MOBILE when already in an active SIP talk:
	// the operator sends this to all devices when we answer; real teardown comes
	// from SIP BYE, Hangup, or the max-call guard.
	if c.manager != nil && c.manager.InCall() {
		c.mu.Unlock()
		return
	}

	call := c.active
	c.active = nil
	if c.holdCancel != nil {
		c.holdCancel()
		c.holdCancel = nil
	}
	needRelease := c.manager != nil && c.manager.Holding()
	snap, listeners := c.setPhaseLocked(PhaseEnded, call, "")
	if needRelease {
		c.wg.Add(1)
	}
	c.mu.Unlock()

	notifyStateListeners(snap, listeners)

	if needRelease {
		go func() {
			defer c.wg.Done()
			c.releaseHeld()
		}()
	}
}

func (c *CallController) switchCaller(ctx context.Context, oldManager *SipManager, call *ActiveCall) {
	c.opMu.Lock()
	c.mu.Lock()
	c.cancelHoldTimerLocked()
	c.mu.Unlock()
	oldManager.SilentHangup()
	c.opMu.Unlock()

	c.holdCurrent(ctx, call)
}

func (c *CallController) holdCurrent(ctx context.Context, call *ActiveCall) {
	c.opMu.Lock()
	defer c.opMu.Unlock()

	c.mu.Lock()
	if c.closed || c.manager != nil || !sameActiveCall(c.active, call) || !c.opts.Now().UTC().Before(call.Deadline) {
		c.mu.Unlock()
		return
	}
	holdCtx, holdCancel := context.WithCancel(ctx)
	c.holdCancel = holdCancel
	c.mu.Unlock()

	defer func() {
		holdCancel()
		c.mu.Lock()
		c.holdCancel = nil
		c.mu.Unlock()
	}()

	fcmToken := c.fcmToken(call.AccountID)
	if fcmToken == "" || c.opts.MintSipDevice == nil {
		return
	}

	creds, err := c.mintCreds(holdCtx, call)
	if err != nil {
		return
	}

	mgr := c.createSipManager()
	push := PushParams{
		FCMToken:                fcmToken,
		PushAppID:               c.pushAppID(call.AccountID),
		FCMCallID:               call.CallID,
		IncludeContactTransport: false,
	}
	if err := mgr.RegisterAndHold(holdCtx, creds, push); err != nil {
		mgr.SilentHangup()
		return
	}

	c.mu.Lock()
	if c.closed || !sameActiveCall(c.active, call) {
		c.mu.Unlock()
		mgr.Detach()
		mgr.SilentHangup()
		return
	}
	c.manager = mgr
	c.scheduleHoldTimeoutLocked()
	c.mu.Unlock()
}

func (c *CallController) releaseHeld() {
	c.opMu.Lock()
	defer c.opMu.Unlock()

	c.mu.Lock()
	mgr := c.manager
	if mgr == nil || !mgr.Holding() {
		c.mu.Unlock()
		return
	}
	c.cancelHoldTimerLocked()
	c.manager = nil
	call := c.active
	c.active = nil
	onEnds := c.clearAudioSinksLocked()
	snap, listeners := c.setPhaseLocked(PhaseEnded, call, "")
	c.mu.Unlock()

	mgr.Detach()
	mgr.SilentHangup()
	invokeOnEnds(onEnds)
	notifyStateListeners(snap, listeners)
}

// Answer accepts the currently held call (or performs register-on-answer fallback),
// starts UplinkSink, starts AudioBridge + registers go2rtc `eg_intercom_call` when
// go2rtc is configured, and enforces the 120s max active call guard.
func (c *CallController) Answer(ctx context.Context, callID string) error {
	if ctx == nil {
		ctx = context.Background()
	}

	c.opMu.Lock()
	defer c.opMu.Unlock()

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrNoActiveCall
	}
	if c.manager != nil && c.manager.InCall() {
		c.mu.Unlock()
		return ErrCallAlreadyActive
	}
	call := c.active
	if call == nil || !c.opts.Now().UTC().Before(call.Deadline) {
		c.mu.Unlock()
		return ErrNoActiveCall
	}
	if callID != "" && call.CallID != "" && callID != call.CallID {
		c.mu.Unlock()
		return ErrCallIDMismatch
	}

	var heldManager *SipManager
	if c.manager != nil && c.manager.Holding() {
		heldManager = c.manager
	}
	fcmToken := c.fcmToken(call.AccountID)
	if heldManager == nil && fcmToken == "" {
		c.mu.Unlock()
		return ErrMissingFCMToken
	}

	c.cancelHoldTimerLocked()
	c.downlinkPackets = 0
	initialPT := PayloadTypePCMU
	if heldManager != nil {
		initialPT = heldManager.PayloadType()
	}
	c.uplinkSink = NewUplinkSink(initialPT)
	snap, listeners := c.setPhaseLockedWithCodec(PhaseConnecting, call, "", initialPT)
	c.mu.Unlock()

	notifyStateListeners(snap, listeners)

	var (
		mgr     *SipManager
		callErr error
	)
	if heldManager != nil {
		mgr = heldManager
		callErr = heldManager.Accept(ctx, c.dispatchDownlink, c.pullUplink)
	} else {
		creds, err := c.mintCreds(ctx, call)
		if err != nil {
			callErr = err
		} else {
			mgr = c.createSipManager()
			push := PushParams{
				FCMToken:                fcmToken,
				PushAppID:               c.pushAppID(call.AccountID),
				FCMCallID:               call.CallID,
				IncludeContactTransport: false,
			}
			callErr = mgr.Answer(ctx, creds, push, c.dispatchDownlink, c.pullUplink)
		}
	}

	if callErr != nil {
		c.mu.Lock()
		if heldManager != nil && c.manager == heldManager {
			c.manager = nil
		}
		onEnds := c.clearAudioSinksLocked()
		var errSnap CallStateSnapshot
		var errListeners []*stateListener
		if !c.closed && c.snapshot.Phase == PhaseConnecting {
			errSnap, errListeners = c.setPhaseLocked(PhaseError, call, "")
		}
		c.mu.Unlock()

		if mgr != nil {
			mgr.Detach()
			mgr.SilentHangup()
		}
		invokeOnEnds(onEnds)
		if errSnap.Phase != "" {
			notifyStateListeners(errSnap, errListeners)
		}
		return callErr
	}

	negotiatedPT := mgr.PayloadType()

	// Check Shutdown race and align UplinkSink to negotiated G.711 codec before
	// launching AudioBridge or go2rtc registration.
	c.mu.Lock()
	if c.closed {
		onEnds := c.clearAudioSinksLocked()
		c.mu.Unlock()
		mgr.Detach()
		mgr.SilentHangup()
		invokeOnEnds(onEnds)
		return ErrNoActiveCall
	}
	if c.uplinkSink != nil {
		c.uplinkSink.SetPayloadType(negotiatedPT)
	}
	c.mu.Unlock()

	// Start optional AudioBridge with the negotiated G.711 payload type when go2rtc is configured.
	bridge := c.startAudioBridge(ctx, negotiatedPT)
	var unsubBridge func()
	if bridge != nil {
		unsubBridge = c.AddDownlinkSink(bridge.FeedDownlink, nil)
	}

	// Best-effort register go2rtc `eg_intercom_call` stream when configured.
	go2rtcStream := ""
	if c.opts.Go2RTC != nil && bridge != nil {
		if _, err := c.opts.Go2RTC.PutCallStream(ctx, call.CameraID, bridge.Go2RTCSrc()); err == nil {
			go2rtcStream = DefaultCallStreamName
		}
	}

	c.mu.Lock()
	if c.closed {
		onEnds := c.clearAudioSinksLocked()
		c.mu.Unlock()
		if unsubBridge != nil {
			unsubBridge()
		}
		mgr.Detach()
		mgr.SilentHangup()
		if bridge != nil {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			c.teardownAudioBridge(cleanupCtx, bridge)
			cancel()
		}
		invokeOnEnds(onEnds)
		return ErrNoActiveCall
	}
	c.manager = mgr
	c.bridge = bridge
	c.active = call
	activeSnap, activeListeners := c.setPhaseLockedWithCodec(PhaseActive, call, go2rtcStream, negotiatedPT)
	c.scheduleCallTimeoutLocked()
	c.mu.Unlock()

	notifyStateListeners(activeSnap, activeListeners)
	return nil
}

// Hangup terminates the current ringing/held or active call, immediately
// transitioning state to PhaseEnded (scheduling 6s reset to PhaseIdle), ending
// the call on the panel via SipManager.End, stopping AudioBridge, removing
// `eg_intercom_call`, and notifying all downlink sinks.
func (c *CallController) Hangup(ctx context.Context, callID string) error {
	return c.hangupInternal(ctx, callID, nil)
}

func (c *CallController) hangupInternal(ctx context.Context, callID string, expected *ActiveCall) error {
	if ctx == nil {
		ctx = context.Background()
	}

	// Cancel any in-flight hold so opMu is released immediately.
	c.mu.Lock()
	if (callID == "" || c.active == nil || c.active.CallID == "" || c.active.CallID == callID) &&
		(expected == nil || sameActiveCall(c.active, expected)) &&
		c.holdCancel != nil {
		c.holdCancel()
		c.holdCancel = nil
	}
	c.mu.Unlock()

	c.opMu.Lock()
	defer c.opMu.Unlock()

	c.mu.Lock()
	if expected != nil && !sameActiveCall(c.active, expected) {
		c.mu.Unlock()
		return nil
	}
	if callID != "" && c.active != nil && c.active.CallID != "" && c.active.CallID != callID {
		c.mu.Unlock()
		return ErrCallIDMismatch
	}

	c.cancelCallTimerLocked()
	c.cancelHoldTimerLocked()

	mgr := c.manager
	c.manager = nil
	bridge := c.bridge
	c.bridge = nil
	call := c.active
	hadCall := mgr != nil || bridge != nil || call != nil
	onEnds := c.clearAudioSinksLocked()

	var snap CallStateSnapshot
	var listeners []*stateListener
	if hadCall {
		c.ending = call
		snap, listeners = c.setPhaseLocked(PhaseEnded, call, "")
	}
	c.mu.Unlock()

	// Notify downlink sinks and state listeners immediately before waiting on SIP End/ACK.
	invokeOnEnds(onEnds)
	if hadCall {
		notifyStateListeners(snap, listeners)
	}

	var endErr error
	if mgr != nil {
		mgr.Detach()
		if mgr.InCall() || call != nil {
			endErr = mgr.End(ctx)
		} else {
			mgr.SilentHangup()
		}
	}

	c.mu.Lock()
	c.ending = nil
	if c.active == call {
		c.active = nil
	}
	c.mu.Unlock()

	c.teardownAudioBridge(ctx, bridge)
	return endErr
}

// OnDoorOpened hangs up an active or held call belonging to the same account
// and access control so the intercom panel drops the call immediately after opening.
func (c *CallController) OnDoorOpened(ctx context.Context, accountID, accessControlID string) {
	if accessControlID == "" {
		return
	}
	c.mu.Lock()
	call := c.active
	if call == nil || call.AccessControlID != accessControlID {
		c.mu.Unlock()
		return
	}
	if accountID != "" && call.AccountID != "" && call.AccountID != accountID {
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()

	_ = c.hangupInternal(ctx, call.CallID, call)
}

// Shutdown cancels all timers, silently releases any SIP/RTP/AudioBridge
// resources without disturbing the panel, and waits for background goroutines.
func (c *CallController) Shutdown() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.cancelCallTimerLocked()
	c.cancelHoldTimerLocked()
	c.cancelRingTimerLocked()
	c.cancelIdleTimerLocked()
	if c.holdCancel != nil {
		c.holdCancel()
		c.holdCancel = nil
	}
	mgr := c.manager
	c.manager = nil
	bridge := c.bridge
	c.bridge = nil
	c.active = nil
	onEnds := c.clearAudioSinksLocked()
	c.mu.Unlock()

	if mgr != nil {
		mgr.Detach()
		mgr.SilentHangup()
	}
	invokeOnEnds(onEnds)
	if bridge != nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		c.teardownAudioBridge(cleanupCtx, bridge)
		cancel()
	}
	c.wg.Wait()
}

// --- Internal helpers ------------------------------------------------------ //

func (c *CallController) createSipManager() *SipManager {
	cfg := c.opts.ManagerConfig
	cfg.OnEnded = c.onRemoteBye
	cfg.OnCancelled = c.onRemoteCancelled
	return c.opts.ManagerFactory(cfg)
}

func (c *CallController) mintCreds(ctx context.Context, call *ActiveCall) (Credentials, error) {
	if c.opts.MintSipDevice == nil {
		return Credentials{}, ErrMissingMinter
	}
	mintCtx, cancel := context.WithTimeout(ctx, c.opts.MintTimeout)
	defer cancel()

	dev, err := c.opts.MintSipDevice(mintCtx, call.AccountID, call.PlaceID, call.AccessControlID)
	if err != nil {
		return Credentials{}, err
	}
	if dev == nil || dev.Login == "" || dev.Realm == "" {
		return Credentials{}, errors.New("minted SIP device is incomplete")
	}
	return Credentials{
		Login:         dev.Login,
		Password:      dev.Password,
		Realm:         dev.Realm,
		RegistrarAddr: c.opts.RegistrarAddrOverride,
	}, nil
}

func (c *CallController) fcmToken(accountID string) string {
	if c.opts.FCMToken == nil {
		return ""
	}
	return c.opts.FCMToken(accountID)
}

func (c *CallController) pushAppID(accountID string) string {
	if c.opts.PushAppID != nil {
		if id := c.opts.PushAppID(accountID); id != "" {
			return id
		}
	}
	return proptech.BrandSmartDomru.SIPPushAppID
}

func (c *CallController) startAudioBridge(ctx context.Context, payloadType int) *AudioBridge {
	if c.opts.Go2RTC == nil {
		return nil
	}
	hostIP := c.opts.DetectLANIP()
	bridge := c.opts.BridgeFactory(hostIP, payloadType)
	if err := bridge.Start(ctx); err != nil {
		_ = bridge.Stop()
		return nil
	}
	return bridge
}

func (c *CallController) teardownAudioBridge(ctx context.Context, bridge *AudioBridge) {
	if bridge != nil {
		_ = bridge.Stop()
	}
	if c.opts.Go2RTC != nil && bridge != nil {
		rmCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = c.opts.Go2RTC.RemoveCallStream(rmCtx)
	}
}

func (c *CallController) pullUplink() []byte {
	c.mu.Lock()
	sink := c.uplinkSink
	c.mu.Unlock()
	if sink == nil {
		return nil
	}
	return sink.NextFrame()
}

func (c *CallController) dispatchDownlink(frame []byte) {
	c.mu.Lock()
	c.downlinkPackets++
	sinks := make([]func([]byte), 0, len(c.downlinkSinks))
	for _, s := range c.downlinkSinks {
		if s.feed != nil {
			sinks = append(sinks, s.feed)
		}
	}
	c.mu.Unlock()

	for _, feed := range sinks {
		feed(frame)
	}
}

func (c *CallController) clearAudioSinksLocked() []func() {
	if c.uplinkSink != nil {
		c.uplinkSink.Clear()
		c.uplinkSink = nil
	}
	sinks := c.downlinkSinks
	c.downlinkSinks = nil
	var onEnds []func()
	for _, s := range sinks {
		if s.onEnd != nil {
			onEnds = append(onEnds, s.onEnd)
		}
	}
	return onEnds
}

func invokeOnEnds(fns []func()) {
	for _, fn := range fns {
		fn()
	}
}

func (c *CallController) onRemoteBye() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.cancelCallTimerLocked()
	c.cancelHoldTimerLocked()
	c.manager = nil
	bridge := c.bridge
	c.bridge = nil
	call := c.active
	c.active = nil
	onEnds := c.clearAudioSinksLocked()
	snap, listeners := c.setPhaseLocked(PhaseEnded, call, "")
	if bridge != nil {
		c.wg.Add(1)
	}
	c.mu.Unlock()

	invokeOnEnds(onEnds)
	notifyStateListeners(snap, listeners)

	if bridge != nil {
		go func() {
			defer c.wg.Done()
			c.teardownAudioBridge(context.Background(), bridge)
		}()
	}
}

func (c *CallController) onRemoteCancelled() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.cancelHoldTimerLocked()
	c.manager = nil
	call := c.active
	c.active = nil
	onEnds := c.clearAudioSinksLocked()
	snap, listeners := c.setPhaseLocked(PhaseEnded, call, "")
	c.mu.Unlock()

	invokeOnEnds(onEnds)
	notifyStateListeners(snap, listeners)
}

func (c *CallController) setPhaseLocked(phase string, call *ActiveCall, go2rtcStream string) (CallStateSnapshot, []*stateListener) {
	return c.setPhaseLockedWithCodec(phase, call, go2rtcStream, -1)
}

func (c *CallController) setPhaseLockedWithCodec(phase string, call *ActiveCall, go2rtcStream string, payloadType int) (CallStateSnapshot, []*stateListener) {
	now := c.opts.Now().UTC()
	snap := CallStateSnapshot{
		Phase:     phase,
		UpdatedAt: now,
	}
	if phase != PhaseIdle {
		if call != nil {
			snap.CallID = call.CallID
			snap.AccountID = call.AccountID
			snap.PlaceID = call.PlaceID
			snap.AccessControlID = call.AccessControlID
			snap.CameraID = call.CameraID
			snap.GateName = call.GateName
			snap.Apartment = call.Apartment
			snap.AllowOpen = call.AllowOpen
		} else {
			// Retain call metadata on terminal transitions if call was already cleared.
			snap.CallID = c.snapshot.CallID
			snap.AccountID = c.snapshot.AccountID
			snap.PlaceID = c.snapshot.PlaceID
			snap.AccessControlID = c.snapshot.AccessControlID
			snap.CameraID = c.snapshot.CameraID
			snap.GateName = c.snapshot.GateName
			snap.Apartment = c.snapshot.Apartment
			snap.AllowOpen = c.snapshot.AllowOpen
		}
		snap.Go2RTCStream = go2rtcStream
		if payloadType >= 0 {
			if payloadType != PayloadTypePCMA {
				payloadType = PayloadTypePCMU
			}
			snap.PayloadType = payloadType
			snap.Codec = CodecName(payloadType)
		} else if phase == PhaseEnded || phase == PhaseError {
			snap.PayloadType = c.snapshot.PayloadType
			snap.Codec = c.snapshot.Codec
		}
	}

	// Deduplicate identical consecutive snapshots (identity-aware for caller switching).
	if c.snapshot.Phase == snap.Phase &&
		c.snapshot.CallID == snap.CallID &&
		c.snapshot.AccountID == snap.AccountID &&
		c.snapshot.PlaceID == snap.PlaceID &&
		c.snapshot.AccessControlID == snap.AccessControlID &&
		c.snapshot.Go2RTCStream == snap.Go2RTCStream &&
		c.snapshot.PayloadType == snap.PayloadType &&
		c.snapshot.Codec == snap.Codec {
		return CallStateSnapshot{}, nil
	}

	c.snapshot = snap

	if phase != PhaseRinging {
		c.cancelRingTimerLocked()
	}
	if phase == PhaseEnded || phase == PhaseError {
		c.scheduleIdleResetLocked()
	} else if phase != PhaseIdle {
		c.cancelIdleTimerLocked()
	}

	listeners := make([]*stateListener, len(c.stateListeners))
	copy(listeners, c.stateListeners)
	return snap, listeners
}

func notifyStateListeners(snap CallStateSnapshot, listeners []*stateListener) {
	if snap.Phase == "" || len(listeners) == 0 {
		return
	}
	for _, l := range listeners {
		l.fn(snap)
	}
}

func (c *CallController) computeDeadline(invalidated string, now time.Time) time.Time {
	s := strings.TrimSpace(invalidated)
	if s != "" {
		layouts := []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02T15:04:05.999999999",
			"2006-01-02T15:04:05",
		}
		for _, layout := range layouts {
			if t, err := time.Parse(layout, s); err == nil {
				return t.UTC()
			}
		}
		if unixSec, err := strconv.ParseInt(s, 10, 64); err == nil && unixSec > 0 {
			if unixSec > 1e12 {
				return time.UnixMilli(unixSec).UTC()
			}
			return time.Unix(unixSec, 0).UTC()
		}
	}
	return now.Add(c.opts.CallWindowFallback)
}

// --- Timers (must be called with c.mu held) -------------------------------- //

func (c *CallController) scheduleCallTimeoutLocked() {
	c.cancelCallTimerLocked()
	c.callTimer = time.AfterFunc(c.opts.MaxActiveCall, func() {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return
		}
		c.wg.Add(1)
		c.mu.Unlock()
		defer c.wg.Done()
		_ = c.Hangup(context.Background(), "")
	})
}

func (c *CallController) cancelCallTimerLocked() {
	if c.callTimer != nil {
		c.callTimer.Stop()
		c.callTimer = nil
	}
}

func (c *CallController) scheduleHoldTimeoutLocked() {
	c.cancelHoldTimerLocked()
	c.holdTimer = time.AfterFunc(c.opts.HoldMax, func() {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return
		}
		c.wg.Add(1)
		c.mu.Unlock()
		defer c.wg.Done()
		c.releaseHeld()
	})
}

func (c *CallController) cancelHoldTimerLocked() {
	if c.holdTimer != nil {
		c.holdTimer.Stop()
		c.holdTimer = nil
	}
}

func (c *CallController) scheduleRingTimeoutLocked(call *ActiveCall, now time.Time) {
	c.cancelRingTimerLocked()
	delay := call.Deadline.Sub(now)
	if delay < 0 {
		delay = 0
	}
	delay += c.opts.RingGrace
	c.ringTimer = time.AfterFunc(delay, func() {
		c.mu.Lock()
		if c.closed || c.snapshot.Phase != PhaseRinging || !sameActiveCall(c.active, call) {
			c.mu.Unlock()
			return
		}
		needRelease := c.manager != nil && c.manager.Holding()
		if needRelease {
			c.wg.Add(1)
			c.mu.Unlock()
			defer c.wg.Done()
			c.releaseHeld()
			return
		}
		c.active = nil
		snap, listeners := c.setPhaseLocked(PhaseEnded, call, "")
		c.mu.Unlock()
		notifyStateListeners(snap, listeners)
	})
}

func (c *CallController) cancelRingTimerLocked() {
	if c.ringTimer != nil {
		c.ringTimer.Stop()
		c.ringTimer = nil
	}
}

func (c *CallController) scheduleIdleResetLocked() {
	c.cancelIdleTimerLocked()
	c.idleTimer = time.AfterFunc(c.opts.IdleResetDelay, func() {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return
		}
		if c.snapshot.Phase != PhaseEnded && c.snapshot.Phase != PhaseError {
			c.mu.Unlock()
			return
		}
		c.active = nil
		snap, listeners := c.setPhaseLocked(PhaseIdle, nil, "")
		c.mu.Unlock()
		notifyStateListeners(snap, listeners)
	})
}

func (c *CallController) cancelIdleTimerLocked() {
	if c.idleTimer != nil {
		c.idleTimer.Stop()
		c.idleTimer = nil
	}
}
