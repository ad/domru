package handlers

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ad/domru/config"
	"github.com/ad/domru/fcm"
	"github.com/ad/domru/go2rtc"
	"github.com/ad/domru/media"
	"github.com/ad/domru/notify"
	"github.com/ad/domru/proptech"
	"github.com/ad/domru/sip"
)

const (
	appVersion          = "0.5.0"
	maxV2RequestBytes   = 1 << 20 // 1 MiB
	defaultShutdownWait = 15 * time.Second
)

// FCMListenerFactory builds an *fcm.Listener for an account (overridable in tests).
type FCMListenerFactory func(cfg fcm.ListenerConfig) *fcm.Listener

type managedFCM struct {
	listener  *fcm.Listener
	brandCode string
	lastCreds proptech.Credentials
}

type v2Runtime struct {
	mu sync.Mutex

	started   bool
	closed    bool
	runCtx    context.Context
	runCancel context.CancelFunc

	proptechClient *proptech.Client
	customProptech bool

	clipProxy      *media.ClipProxy
	archiveHLS     *media.ArchiveHLS
	streamManager  *go2rtc.StreamManager
	eventHub       *notify.EventHub
	callController *sip.CallController
	unsubCallState func()

	fcmFactory      FCMListenerFactory
	sipOptsModifier func(*sip.ControllerOptions)
	fcmListeners    map[string]*managedFCM

	trustedIngressProxies map[string]struct{}

	dndMu    sync.Mutex
	dndLocks map[string]*sync.Mutex

	ownerMu      sync.RWMutex
	acOwners     map[string]string // accessControlID -> accountID
	acPlaces     map[string]string // accessControlID -> placeID
	acCameras    map[string]string // accessControlID -> cameraID
	cameraPlaces map[string]string // cameraID -> placeID

	bgWG sync.WaitGroup
}

func newV2Runtime() *v2Runtime {
	return &v2Runtime{
		fcmListeners: make(map[string]*managedFCM),
		trustedIngressProxies: map[string]struct{}{
			defaultTrustedIngressProxyIP: {},
		},
		dndLocks:     make(map[string]*sync.Mutex),
		acOwners:     make(map[string]string),
		acPlaces:     make(map[string]string),
		acCameras:    make(map[string]string),
		cameraPlaces: make(map[string]string),
	}
}

type proptechStdLogger struct{}

func (proptechStdLogger) Debugf(string, ...any) {}
func (proptechStdLogger) Warnf(format string, args ...any) {
	log.Printf("proptech: "+format, args...)
}

// ProptechClient returns the 9.13.0 Proptech client bound to Handler's current
// base URL and HTTP client unless a custom client was injected.
func (h *Handler) ProptechClient() *proptech.Client {
	rt := h.v2
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.proptechClient == nil {
		rt.proptechClient = proptech.NewClient(
			proptech.WithBaseURL(h.apiBaseURL),
			proptech.WithHTTPClient(h.httpClient),
			proptech.WithLogger(proptechStdLogger{}),
		)
	}
	return rt.proptechClient
}

// SetProptechClient injects a custom *proptech.Client (primarily for tests).
func (h *Handler) SetProptechClient(c *proptech.Client) {
	rt := h.v2
	rt.mu.Lock()
	rt.proptechClient = c
	rt.customProptech = c != nil
	rt.mu.Unlock()
}

func (h *Handler) syncProptechTransportLocked() {
	rt := h.v2
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.customProptech {
		return
	}
	rt.proptechClient = proptech.NewClient(
		proptech.WithBaseURL(h.apiBaseURL),
		proptech.WithHTTPClient(h.httpClient),
		proptech.WithLogger(proptechStdLogger{}),
	)
}

// ClipProxy returns the lazy-initialized MP4 ClipProxy.
func (h *Handler) ClipProxy() *media.ClipProxy {
	rt := h.v2
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.clipProxy == nil {
		rt.clipProxy = media.NewClipProxy(media.ClipProxyOptions{})
	}
	return rt.clipProxy
}

// SetClipProxy injects a custom *media.ClipProxy (primarily for tests).
func (h *Handler) SetClipProxy(p *media.ClipProxy) {
	rt := h.v2
	rt.mu.Lock()
	rt.clipProxy = p
	rt.mu.Unlock()
}

// ArchiveHLS returns the lazy-initialized FLV-to-HLS archive session manager.
func (h *Handler) ArchiveHLS() *media.ArchiveHLS {
	rt := h.v2
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.archiveHLS == nil {
		rt.archiveHLS = media.NewArchiveHLS(media.ArchiveHLSOptions{})
	}
	return rt.archiveHLS
}

// SetArchiveHLS injects a custom *media.ArchiveHLS (primarily for tests).
func (h *Handler) SetArchiveHLS(m *media.ArchiveHLS) {
	rt := h.v2
	rt.mu.Lock()
	old := rt.archiveHLS
	rt.archiveHLS = m
	rt.mu.Unlock()
	if old != nil && old != m {
		_ = old.Close()
	}
}

// EventHub returns the lazy-initialized realtime EventHub.
func (h *Handler) EventHub() *notify.EventHub {
	rt := h.v2
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.eventHub == nil {
		rt.eventHub = notify.NewEventHub(notify.Options{
			Settings:    h.Store.Settings().Notifications,
			CheckOrigin: h.checkWSOrigin,
		})
	}
	return rt.eventHub
}

// CloseSubscribers closes all active SSE and WebSocket subscriber streams on
// EventHub (if initialized) so http.Server.Shutdown drains promptly while
// leaving external notification delivery workers running until Shutdown.
func (h *Handler) CloseSubscribers() {
	rt := h.v2
	rt.mu.Lock()
	hub := rt.eventHub
	rt.mu.Unlock()
	if hub != nil {
		hub.CloseSubscribers()
	}
}

// SetEventHub injects a custom *notify.EventHub (primarily for tests).
func (h *Handler) SetEventHub(hub *notify.EventHub) {
	rt := h.v2
	rt.mu.Lock()
	old := rt.eventHub
	rt.eventHub = hub
	rt.mu.Unlock()
	if old != nil && old != hub {
		old.Close()
	}
}

// StreamManager returns the lazy-initialized go2rtc StreamManager.
func (h *Handler) StreamManager() *go2rtc.StreamManager {
	rt := h.v2
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.streamManager == nil {
		rt.streamManager = go2rtc.NewStreamManager(go2rtc.ManagerOptions{
			Settings: h.Store.Settings().Go2RTC,
			Fetcher:  h.fetchStreamURLForGo2RTC,
		})
	}
	return rt.streamManager
}

// SetStreamManager injects a custom *go2rtc.StreamManager (primarily for tests).
func (h *Handler) SetStreamManager(sm *go2rtc.StreamManager) {
	rt := h.v2
	rt.mu.Lock()
	rt.streamManager = sm
	rt.mu.Unlock()
}

// SetFCMFactory overrides how per-account fcm.Listener instances are built (primarily for tests).
func (h *Handler) SetFCMFactory(factory FCMListenerFactory) {
	rt := h.v2
	rt.mu.Lock()
	rt.fcmFactory = factory
	rt.mu.Unlock()
}

// SetSIPControllerOptionsModifier lets tests customize sip.ControllerOptions
// (such as RegistrarAddrOverride, ManagerFactory, BridgeFactory, timeouts)
// before CallController is initialized.
func (h *Handler) SetSIPControllerOptionsModifier(fn func(*sip.ControllerOptions)) {
	rt := h.v2
	rt.mu.Lock()
	rt.sipOptsModifier = fn
	rt.mu.Unlock()
}

// CallController returns the lazy-initialized multi-account SIP CallController.
func (h *Handler) CallController() *sip.CallController {
	rt := h.v2
	rt.mu.Lock()
	if rt.callController != nil {
		cc := rt.callController
		rt.mu.Unlock()
		return cc
	}

	opts := sip.ControllerOptions{
		MintSipDevice:  h.mintSipDeviceForCall,
		FCMToken:       h.fcmTokenForAccount,
		PushAppID:      h.pushAppIDForAccount,
		CameraResolver: h.resolveCameraForAccessControl,
		Go2RTC:         &dynamicCallStreamManager{h: h},
		BridgeFactory: func(hostIP string, payloadType int) *sip.AudioBridge {
			return sip.NewAudioBridge(hostIP, payloadType, sip.WithProcessRunner(func(ctx context.Context, name string, args ...string) (sip.Process, error) {
				if !h.isGo2RTCEnabled() {
					return nil, go2rtc.ErrDisabled
				}
				return sip.DefaultProcessRunner(ctx, name, args...)
			}))
		},
	}
	if rt.sipOptsModifier != nil {
		rt.sipOptsModifier(&opts)
	}
	cc := sip.NewCallController(opts)
	rt.callController = cc
	rt.unsubCallState = cc.OnStateChange(h.onCallStateChange)
	rt.mu.Unlock()
	return cc
}

// SetCallController injects a custom *sip.CallController (primarily for tests).
func (h *Handler) SetCallController(cc *sip.CallController) {
	rt := h.v2
	rt.mu.Lock()
	oldUnsub := rt.unsubCallState
	rt.unsubCallState = nil
	rt.callController = cc
	if cc != nil {
		rt.unsubCallState = cc.OnStateChange(h.onCallStateChange)
	}
	rt.mu.Unlock()
	if oldUnsub != nil {
		oldUnsub()
	}
}

func (h *Handler) onCallStateChange(snap sip.CallStateSnapshot) {
	ev, ok := notify.EventFromCallState(snap)
	if !ok {
		return
	}
	h.EventHub().Publish(ev)
}

func (h *Handler) isGo2RTCEnabled() bool {
	s := h.Store.Settings().Go2RTC
	return s.Enabled && go2rtc.NormalizeBaseURL(s.BaseURL) != ""
}

type dynamicCallStreamManager struct {
	h *Handler
}

func (d *dynamicCallStreamManager) PutCallStream(ctx context.Context, cameraID, audioBridgeURL string) (string, error) {
	if !d.h.isGo2RTCEnabled() {
		return "", go2rtc.ErrDisabled
	}
	return d.h.StreamManager().PutCallStream(ctx, cameraID, audioBridgeURL)
}

func (d *dynamicCallStreamManager) RemoveCallStream(ctx context.Context) error {
	sm := d.h.v2.getStreamManagerIfInit()
	if sm == nil {
		return nil
	}
	return sm.RemoveCallStream(ctx)
}

func (rt *v2Runtime) getStreamManagerIfInit() *go2rtc.StreamManager {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.streamManager
}

// Start activates background v2 services: EventHub, CallController, go2rtc
// StreamManager, and per-account FCM push listeners. Safe to call once.
func (h *Handler) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	// Ensure core managers are created before marking started.
	_ = h.EventHub()
	_ = h.CallController()
	sm := h.StreamManager()

	rt := h.v2
	rt.mu.Lock()
	if rt.started {
		rt.mu.Unlock()
		return nil
	}
	rt.started = true
	rt.closed = false
	rt.runCtx, rt.runCancel = context.WithCancel(context.Background())
	runCtx := rt.runCtx
	rt.mu.Unlock()

	if err := sm.Start(ctx); err != nil {
		log.Printf("go2rtc start warning: %v", err)
	}

	h.ReconcileAccounts(ctx)

	if h.isGo2RTCEnabled() {
		rt.mu.Lock()
		if rt.started && !rt.closed {
			rt.bgWG.Add(1)
			rt.mu.Unlock()
			go func() {
				defer rt.bgWG.Done()
				syncCtx, cancel := context.WithTimeout(runCtx, 30*time.Second)
				defer cancel()
				if _, err := h.syncGo2RTCCameras(syncCtx); err != nil && !errors.Is(err, context.Canceled) {
					log.Printf("initial go2rtc camera sync warning: %v", err)
				}
			}()
		} else {
			rt.mu.Unlock()
		}
	}

	return nil
}

// Shutdown gracefully stops all running v2 managers (FCM listeners, SIP
// CallController, go2rtc StreamManager, ArchiveHLS sessions, and EventHub).
// Safe to call multiple times or even when Start was never invoked.
func (h *Handler) Shutdown(ctx context.Context) error {
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), defaultShutdownWait)
		defer cancel()
	}

	rt := h.v2
	rt.mu.Lock()
	rt.started = false
	rt.closed = true
	runCancel := rt.runCancel
	rt.runCancel = nil

	listeners := make([]*managedFCM, 0, len(rt.fcmListeners))
	for id, m := range rt.fcmListeners {
		listeners = append(listeners, m)
		delete(rt.fcmListeners, id)
	}

	unsubCall := rt.unsubCallState
	rt.unsubCallState = nil
	cc := rt.callController
	sm := rt.streamManager
	hls := rt.archiveHLS
	hub := rt.eventHub
	rt.mu.Unlock()

	if runCancel != nil {
		runCancel()
	}
	rt.bgWG.Wait()

	var errs []error

	// Stop FCM listeners without unregistering push devices on normal server shutdown.
	var fcmWG sync.WaitGroup
	for _, m := range listeners {
		fcmWG.Add(1)
		go func(l *fcm.Listener) {
			defer fcmWG.Done()
			_ = l.Stop(ctx, false)
		}(m.listener)
	}
	fcmWG.Wait()

	if unsubCall != nil {
		unsubCall()
	}
	if cc != nil {
		cc.Shutdown()
	}
	if sm != nil {
		if err := sm.Stop(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if hls != nil {
		if err := hls.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if hub != nil {
		if err := hub.Shutdown(ctx); err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// ReconcileAccounts aligns running per-account FCM listeners with h.Store.
// No-op if Start has not been called.
func (h *Handler) ReconcileAccounts(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	rt := h.v2
	rt.mu.Lock()
	if !rt.started || rt.closed {
		rt.mu.Unlock()
		return
	}
	runCtx := rt.runCtx
	factory := rt.fcmFactory
	rt.mu.Unlock()

	accounts := h.Store.List()
	desired := make(map[string]config.Account, len(accounts))
	for _, acc := range accounts {
		if acc.Enabled && acc.IsFCMEnabled() && acc.Token != "" {
			desired[acc.ID] = acc
		}
	}

	type stopItem struct {
		listener   *fcm.Listener
		unregister bool
	}
	type startItem struct {
		accountID string
		managed   *managedFCM
	}

	var toStop []stopItem
	var toStart []startItem

	// Obtain ProptechClient before acquiring rt.mu to avoid re-entrant locking.
	ptClient := h.ProptechClient()

	rt.mu.Lock()
	if !rt.started || rt.closed {
		rt.mu.Unlock()
		return
	}

	// Find listeners to stop (deleted, disabled, fcm_enabled=false, or brand changed).
	for id, existing := range rt.fcmListeners {
		acc, want := desired[id]
		if !want {
			delete(rt.fcmListeners, id)
			toStop = append(toStop, stopItem{listener: existing.listener, unregister: true})
			continue
		}
		brand := h.brandForAccount(acc)
		if existing.brandCode != brand.Code {
			delete(rt.fcmListeners, id)
			toStop = append(toStop, stopItem{listener: existing.listener, unregister: false})
		}
	}

	// Find accounts needing a new listener.
	for id, acc := range desired {
		if _, exists := rt.fcmListeners[id]; exists {
			continue
		}
		brand := h.brandForAccount(acc)
		initialCreds := h.proptechCreds(acc)
		m := &managedFCM{
			brandCode: brand.Code,
			lastCreds: initialCreds,
		}
		cfg := fcm.ListenerConfig{
			AccountID: acc.ID,
			Brand:     brand,
			Binder: fcm.ProptechBinder{
				Client: ptClient,
				Creds: func() proptech.Credentials {
					if latest, ok := h.Store.Get(acc.ID); ok && latest.Token != "" {
						creds := h.proptechCreds(latest)
						rt.mu.Lock()
						m.lastCreds = creds
						rt.mu.Unlock()
						return creds
					}
					rt.mu.Lock()
					defer rt.mu.Unlock()
					return m.lastCreds
				},
			},
			Store: fcm.StoreCredentials{
				Store:     h.Store,
				AccountID: acc.ID,
			},
			OnEvent: func(ev fcm.DoorbellEvent) {
				h.handleFCMDoorbellEvent(runCtx, ev)
			},
		}
		if factory != nil {
			m.listener = factory(cfg)
		} else {
			m.listener = fcm.NewListener(cfg)
		}
		rt.fcmListeners[id] = m
		toStart = append(toStart, startItem{accountID: id, managed: m})
	}
	rt.mu.Unlock()

	for _, s := range toStop {
		stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_ = s.listener.Stop(stopCtx, s.unregister)
		cancel()
	}

	if len(toStart) > 0 {
		var readyToLaunch []*fcm.Listener
		rt.mu.Lock()
		if rt.started && !rt.closed {
			for _, item := range toStart {
				if rt.fcmListeners[item.accountID] == item.managed {
					readyToLaunch = append(readyToLaunch, item.managed.listener)
				}
			}
			if len(readyToLaunch) > 0 {
				rt.bgWG.Add(len(readyToLaunch))
			}
		}
		rt.mu.Unlock()

		for _, l := range readyToLaunch {
			go func(listener *fcm.Listener) {
				defer rt.bgWG.Done()
				startCtx, cancel := context.WithTimeout(runCtx, 20*time.Second)
				defer cancel()
				_ = listener.Start(startCtx)
			}(l)
		}
	}
}

// onAccountMutated reconciles background managers and releases cached clips
// after an account is added, updated, enabled, disabled, or deleted.
func (h *Handler) onAccountMutated(ctx context.Context, accountID string, removedOrDisabled bool) {
	if removedOrDisabled && accountID != "" {
		rt := h.v2
		rt.mu.Lock()
		cp := rt.clipProxy
		rt.mu.Unlock()
		if cp != nil {
			cp.ReleaseAccount(accountID)
		}
	}
	h.ReconcileAccounts(ctx)
}

func (h *Handler) handleFCMDoorbellEvent(ctx context.Context, ev fcm.DoorbellEvent) {
	acc, ok := h.Store.Get(ev.AccountID)
	if ok && acc.IsSIPEnabled() {
		h.CallController().HandleDoorbellEvent(ctx, ev)
		return
	}
	camID := h.resolveCameraForAccessControl(ev.AccountID, ev.PlaceID, ev.AccessControlID)
	h.EventHub().Publish(notify.EventFromDoorbell(ev, camID))
}

func (h *Handler) fcmTokenForAccount(accountID string) string {
	rt := h.v2
	rt.mu.Lock()
	m := rt.fcmListeners[accountID]
	rt.mu.Unlock()
	if m != nil && m.listener != nil {
		if tok := m.listener.FCMToken(); tok != "" {
			return tok
		}
	}
	if acc, ok := h.Store.Get(accountID); ok && acc.FCMCredentials != nil {
		if creds, err := fcm.CredentialsFromConfig(acc.FCMCredentials); err == nil && creds != nil {
			return creds.FCMToken
		}
	}
	return ""
}

func (h *Handler) fcmStatusForAccount(accountID string) *fcm.Status {
	rt := h.v2
	rt.mu.Lock()
	m := rt.fcmListeners[accountID]
	rt.mu.Unlock()
	if m == nil || m.listener == nil {
		return nil
	}
	st := m.listener.Status()
	return &st
}

func (h *Handler) pushAppIDForAccount(accountID string) string {
	if acc, ok := h.Store.Get(accountID); ok {
		return h.brandForAccount(acc).SIPPushAppID
	}
	return proptech.BrandSmartDomru.SIPPushAppID
}

func (h *Handler) mintSipDeviceForCall(ctx context.Context, accountID, placeID, accessControlID string) (*proptech.SipDevice, error) {
	acc, ok := h.Store.Get(accountID)
	if !ok {
		return nil, config.ErrAccountNotFound
	}
	if !acc.Enabled {
		return nil, config.ErrAccountDisabled
	}
	return withProptechRefresh(ctx, h, acc, func(creds proptech.Credentials) (*proptech.SipDevice, error) {
		return h.ProptechClient().MintSipDevice(ctx, creds, placeID, accessControlID)
	})
}

func (h *Handler) fetchStreamURLForGo2RTC(ctx context.Context, target go2rtc.CameraTarget) (string, error) {
	var acc config.Account
	var ok bool
	if target.AccountID != "" {
		acc, ok = h.Store.Get(target.AccountID)
	}
	if !ok && target.CameraID != "" {
		if ownerID := h.ownerForCamera(target.CameraID); ownerID != "" {
			acc, ok = h.Store.Get(ownerID)
		}
	}
	if !ok && target.PlaceID != "" {
		if ownerID := h.ownerForPlace(target.PlaceID); ownerID != "" {
			acc, ok = h.Store.Get(ownerID)
		}
	}
	if !ok {
		acc, ok = h.Store.Primary()
	}
	if !ok || !acc.Enabled {
		return "", config.ErrNoAccounts
	}

	placeID := target.PlaceID
	if placeID == "" {
		placeID = h.placeForCamera(target.CameraID)
	}

	return withProptechRefresh(ctx, h, acc, func(creds proptech.Credentials) (string, error) {
		return h.ProptechClient().QueryCameraStream(ctx, creds, placeID, target.CameraID)
	})
}

func (h *Handler) brandForAccount(acc config.Account) proptech.AppBrand {
	if acc.Brand != "" {
		if b, ok := proptech.BrandByCode(acc.Brand); ok {
			return b
		}
	}
	if b, ok := proptech.BrandForOperator(acc.Operator); ok {
		return b
	}
	return proptech.BrandSmartDomru
}

func (h *Handler) proptechCreds(acc config.Account) proptech.Credentials {
	brand := h.brandForAccount(acc)
	var dev proptech.DeviceProfile
	if acc.DeviceManufacturer != "" && acc.DeviceModel != "" {
		dev = proptech.DeviceProfile{
			Manufacturer: acc.DeviceManufacturer,
			Model:        acc.DeviceModel,
		}
	}
	accountID := acc.ContractID
	if accountID == "" {
		accountID = acc.SubscriberID
	}
	return proptech.Credentials{
		AccessToken:  acc.Token,
		RefreshToken: acc.RefreshToken,
		AccountID:    accountID,
		OperatorID:   acc.Operator,
		UUID:         acc.UUID,
		Brand:        &brand,
		Device:       dev,
	}
}

// refreshProptechAccountOnConflict refreshes an account's tokens using the
// 9.13.0 proptech.Client (brand UA, device profile, traceparent, gzip, WAF
// detection, redacted errors), serialized per account.
func (h *Handler) refreshProptechAccountOnConflict(ctx context.Context, staleAcc config.Account) (config.Account, error) {
	mu := h.accountRefreshLock(staleAcc.ID)
	mu.Lock()
	defer mu.Unlock()

	latest, ok := h.Store.Get(staleAcc.ID)
	if !ok {
		return config.Account{}, config.ErrAccountNotFound
	}
	if latest.Token != "" && latest.Token != staleAcc.Token {
		return latest, nil
	}
	if latest.RefreshToken == "" || latest.RefreshToken == latest.Token {
		return config.Account{}, proptech.ErrTokenExpired
	}

	tokens, err := h.ProptechClient().RefreshSession(ctx, h.proptechCreds(latest))
	if err != nil {
		return config.Account{}, err
	}
	if err := h.Store.UpdateTokens(latest.ID, tokens.AccessToken, tokens.RefreshToken); err != nil {
		return config.Account{}, fmt.Errorf("persist refreshed tokens: %w", err)
	}

	latest.Token = tokens.AccessToken
	latest.RefreshToken = tokens.RefreshToken
	return latest, nil
}

// withProptechRefresh runs fn with acc's 9.13.0 credentials; if the operator
// responds with HTTP 409 Conflict and the account has a distinct refresh token,
// it refreshes once (serialized per account) via 9.13.0 proptech.Client and retries.
func withProptechRefresh[T any](
	ctx context.Context,
	h *Handler,
	acc config.Account,
	fn func(proptech.Credentials) (T, error),
) (T, error) {
	res, err := fn(h.proptechCreds(acc))
	if err == nil {
		return res, nil
	}
	if proptech.ErrorStatus(err) == http.StatusConflict &&
		acc.ID != "" &&
		acc.RefreshToken != "" &&
		acc.RefreshToken != acc.Token {
		refreshed, refreshErr := h.refreshProptechAccountOnConflict(ctx, acc)
		if refreshErr == nil {
			return fn(h.proptechCreds(refreshed))
		}
		log.Printf("v2 token refresh failed for account %s: %v", acc.ID, refreshErr)
	}
	return res, err
}

// resolveV2Account resolves the target account from ?accountID, cached place,
// camera, or access control ownership, or primary enabled account.
func (h *Handler) resolveV2Account(r *http.Request, placeID, cameraID, accessControlID string) (config.Account, error) {
	if accountID := r.URL.Query().Get("accountID"); accountID != "" {
		acc, ok := h.Store.Get(accountID)
		if !ok {
			return config.Account{}, config.ErrAccountNotFound
		}
		if !acc.Enabled {
			return config.Account{}, config.ErrAccountDisabled
		}
		return acc, nil
	}

	if placeID != "" {
		if ownerID := h.ownerForPlace(placeID); ownerID != "" {
			if acc, ok := h.Store.Get(ownerID); ok && acc.Enabled {
				return acc, nil
			}
		}
	}
	if cameraID != "" {
		if ownerID := h.ownerForCamera(cameraID); ownerID != "" {
			if acc, ok := h.Store.Get(ownerID); ok && acc.Enabled {
				return acc, nil
			}
		}
	}
	if accessControlID != "" {
		if ownerID := h.ownerForAccessControl(accessControlID); ownerID != "" {
			if acc, ok := h.Store.Get(ownerID); ok && acc.Enabled {
				return acc, nil
			}
		}
	}

	acc, ok := h.Store.Primary()
	if !ok {
		return config.Account{}, config.ErrNoAccounts
	}
	return acc, nil
}

func (h *Handler) recordV2Places(accountID string, places []proptech.SubscriberPlace) {
	if accountID == "" || len(places) == 0 {
		return
	}
	h.ownerMu.Lock()
	for _, p := range places {
		if p.Place != nil && p.Place.ID > 0 {
			h.placeOwners[strconv.FormatInt(p.Place.ID, 10)] = accountID
		}
	}
	h.ownerMu.Unlock()
}

func (h *Handler) recordV2AccessControls(accountID, placeID string, controls []proptech.AccessControl) {
	if accountID == "" || len(controls) == 0 {
		return
	}
	if placeID != "" {
		h.ownerMu.Lock()
		h.placeOwners[placeID] = accountID
		h.ownerMu.Unlock()
	}

	rt := h.v2
	rt.ownerMu.Lock()
	defer rt.ownerMu.Unlock()
	for _, ac := range controls {
		if ac.ID <= 0 {
			continue
		}
		acKey := strconv.FormatInt(ac.ID, 10)
		rt.acOwners[acKey] = accountID
		if placeID != "" {
			rt.acPlaces[acKey] = placeID
		}
		camID := ""
		for _, ent := range ac.Entrances {
			if ent.ExternalCameraID != "" {
				camID = ent.ExternalCameraID
				break
			}
		}
		if camID == "" && len(ac.Entrances) == 0 && ac.ExternalCameraID != "" {
			camID = ac.ExternalCameraID
		}
		if camID != "" {
			rt.acCameras[acKey] = camID
			if placeID != "" {
				rt.cameraPlaces[camID] = placeID
			}
		}
	}
}

func (h *Handler) recordV2Cameras(accountID, placeID string, cameras []proptech.AggregatedCamera) {
	if accountID == "" || len(cameras) == 0 {
		return
	}
	h.ownerMu.Lock()
	if placeID != "" {
		h.placeOwners[placeID] = accountID
	}
	for _, cam := range cameras {
		if cam.ID != "" {
			h.cameraOwners[cam.ID] = accountID
		}
	}
	h.ownerMu.Unlock()

	rt := h.v2
	rt.ownerMu.Lock()
	defer rt.ownerMu.Unlock()
	for _, cam := range cameras {
		pid := cam.PlaceID
		if pid == "" {
			pid = placeID
		}
		if cam.ID != "" && pid != "" {
			rt.cameraPlaces[cam.ID] = pid
		}
		if cam.AccessControlID != nil && *cam.AccessControlID > 0 {
			acKey := strconv.FormatInt(*cam.AccessControlID, 10)
			rt.acOwners[acKey] = accountID
			if pid != "" {
				rt.acPlaces[acKey] = pid
			}
			if cam.ID != "" {
				rt.acCameras[acKey] = cam.ID
			}
		}
	}
}

func (h *Handler) ownerForAccessControl(acID string) string {
	rt := h.v2
	rt.ownerMu.RLock()
	defer rt.ownerMu.RUnlock()
	return rt.acOwners[acID]
}

func (h *Handler) placeForAccessControl(acID string) string {
	rt := h.v2
	rt.ownerMu.RLock()
	defer rt.ownerMu.RUnlock()
	return rt.acPlaces[acID]
}

func (h *Handler) placeForCamera(cameraID string) string {
	rt := h.v2
	rt.ownerMu.RLock()
	defer rt.ownerMu.RUnlock()
	return rt.cameraPlaces[cameraID]
}

func (h *Handler) resolveCameraForAccessControl(_, _, acID string) string {
	rt := h.v2
	rt.ownerMu.RLock()
	defer rt.ownerMu.RUnlock()
	return rt.acCameras[acID]
}

func (h *Handler) clearV2AccountOwnership(accountID string) {
	rt := h.v2
	rt.ownerMu.Lock()
	defer rt.ownerMu.Unlock()
	for acID, owner := range rt.acOwners {
		if owner == accountID {
			delete(rt.acOwners, acID)
			delete(rt.acPlaces, acID)
			delete(rt.acCameras, acID)
		}
	}
}

func (h *Handler) dndLockForPlace(accountID, placeID string) *sync.Mutex {
	key := accountID + ":" + placeID
	rt := h.v2
	rt.dndMu.Lock()
	defer rt.dndMu.Unlock()
	mu, ok := rt.dndLocks[key]
	if !ok {
		mu = &sync.Mutex{}
		rt.dndLocks[key] = mu
	}
	return mu
}

// discoverPlaceCameras fetches access controls, place cameras, public cameras,
// screen sections, and screen settings for placeID and returns the deduplicated
// AggregatedCamera slice.
func (h *Handler) discoverPlaceCameras(ctx context.Context, acc config.Account, placeID string) ([]proptech.AggregatedCamera, error) {
	cams, _, err := h.discoverCameraSources(ctx, acc, placeID)
	return cams, err
}

// A partial result is useful to the UI but cannot establish camera removal.
func (h *Handler) discoverCameraSources(ctx context.Context, acc config.Account, placeID string) ([]proptech.AggregatedCamera, bool, error) {
	var (
		wg         sync.WaitGroup
		acs        []proptech.AccessControl
		placeCams  []proptech.PlaceCamera
		publicCams []proptech.PlaceCamera
		sections   *proptech.ScreenSectionsResponse
		screens    *proptech.ScreenSettings

		acErr, placeErr, publicErr, secErr, scrErr error
	)

	wg.Add(5)
	go func() {
		defer wg.Done()
		acs, acErr = withProptechRefresh(ctx, h, acc, func(creds proptech.Credentials) ([]proptech.AccessControl, error) {
			return h.ProptechClient().QueryAccessControls(ctx, creds, placeID)
		})
	}()
	go func() {
		defer wg.Done()
		placeCams, placeErr = withProptechRefresh(ctx, h, acc, func(creds proptech.Credentials) ([]proptech.PlaceCamera, error) {
			return h.ProptechClient().QueryPlaceCameras(ctx, creds, placeID)
		})
	}()
	go func() {
		defer wg.Done()
		publicCams, publicErr = withProptechRefresh(ctx, h, acc, func(creds proptech.Credentials) ([]proptech.PlaceCamera, error) {
			return h.ProptechClient().QueryPublicCameras(ctx, creds, placeID)
		})
	}()
	go func() {
		defer wg.Done()
		sections, secErr = withProptechRefresh(ctx, h, acc, func(creds proptech.Credentials) (*proptech.ScreenSectionsResponse, error) {
			return h.ProptechClient().QueryScreenSections(ctx, creds, placeID)
		})
	}()
	go func() {
		defer wg.Done()
		screens, scrErr = withProptechRefresh(ctx, h, acc, func(creds proptech.Credentials) (*proptech.ScreenSettings, error) {
			return h.ProptechClient().QueryScreenSettings(ctx, creds, placeID)
		})
	}()
	wg.Wait()

	// Propagate auth / WAF failures immediately.
	for _, err := range []error{acErr, placeErr, publicErr, secErr, scrErr} {
		if err != nil && (proptech.IsServicePipeBlock(err) || proptech.IsUnauthorized(err)) {
			return nil, false, err
		}
	}
	// If all three primary camera sources failed, surface the first error.
	if acErr != nil && placeErr != nil && publicErr != nil {
		return nil, false, acErr
	}

	if acErr == nil {
		h.recordV2AccessControls(acc.ID, placeID, acs)
	}

	aggregated := proptech.AggregatePlaceCameras(placeID, acs, placeCams, publicCams, sections, screens)
	h.recordV2Cameras(acc.ID, placeID, aggregated)
	return aggregated, acErr == nil && placeErr == nil && publicErr == nil && secErr == nil && scrErr == nil, nil
}

// syncGo2RTCCameras discovers all cameras across enabled accounts and updates
// the go2rtc StreamManager catalog + reconciles.
func (h *Handler) syncGo2RTCCameras(ctx context.Context) (go2rtc.ManagerStatus, error) {
	if !h.isGo2RTCEnabled() {
		return go2rtc.ManagerStatus{}, go2rtc.ErrDisabled
	}

	incomplete := make(map[string]bool)
	var discoveryErr error
	accounts := h.Store.Enabled()
	targets := make([]go2rtc.CameraTarget, 0)
	seen := make(map[string]struct{})

	for _, acc := range accounts {
		places, err := withProptechRefresh(ctx, h, acc, func(creds proptech.Credentials) ([]proptech.SubscriberPlace, error) {
			return h.ProptechClient().QueryPlaces(ctx, creds, "")
		})
		if err != nil {
			incomplete[acc.ID] = true
			discoveryErr = err
			continue
		}
		h.recordV2Places(acc.ID, places)
		for _, sp := range places {
			if sp.Place == nil || sp.Place.ID <= 0 {
				continue
			}
			pid := strconv.FormatInt(sp.Place.ID, 10)
			cams, complete, err := h.discoverCameraSources(ctx, acc, pid)
			if !complete {
				incomplete[acc.ID] = true
			}
			if err != nil {
				discoveryErr = err
				continue
			}
			for _, cam := range cams {
				if cam.ID == "" {
					continue
				}
				if _, dup := seen[cam.ID]; dup {
					continue
				}
				seen[cam.ID] = struct{}{}
				targets = append(targets, go2rtc.CameraTarget{
					CameraID:  cam.ID,
					AccountID: acc.ID,
					PlaceID:   pid,
					Hidden:    cam.Hidden,
					Name:      cam.Name,
				})
			}
		}
	}

	sm := h.StreamManager()
	if err := sm.SyncCameraDiscovery(ctx, targets, incomplete); err != nil {
		return sm.Status(ctx), err
	}
	if err := sm.Reconcile(ctx); err != nil {
		return sm.Status(ctx), err
	}
	return sm.Status(ctx), discoveryErr
}

// writeProptechError translates proptech / account errors into safe JSON HTTP
// responses without ever exposing tokens, credentials, signed URLs, or raw PII.
func writeProptechError(w http.ResponseWriter, err error) {
	if err == nil {
		return
	}

	var spErr *proptech.ServicePipeBlockError
	if errors.As(err, &spErr) {
		writeJSONPayload(w, http.StatusServiceUnavailable, map[string]any{
			"error":      "waf_blocked",
			"request_id": spErr.RequestID,
		})
		return
	}

	if errors.Is(err, proptech.ErrTemporalCodeUnavailable) {
		writeJSONError(w, http.StatusNotFound, "temporal_code_unavailable")
		return
	}
	if errors.Is(err, proptech.ErrTempPassUnavailable) {
		writeJSONPayload(w, http.StatusNotFound, map[string]any{
			"error":   "temp_pass_unavailable",
			"message": "TEMP_PASS service not enabled",
		})
		return
	}
	if errors.Is(err, proptech.ErrArchiveOutOfRange) {
		writeJSONPayload(w, http.StatusNotFound, map[string]any{
			"error":      "archive_out_of_range",
			"error_code": "11005",
		})
		return
	}

	var streamErr *proptech.ForpostStreamError
	if errors.As(err, &streamErr) {
		status := http.StatusBadGateway
		if streamErr.ErrorCode == "11005" {
			status = http.StatusNotFound
		}
		payload := map[string]any{
			"error": streamErr.Error(),
		}
		if streamErr.ErrorCode != "" {
			payload["error_code"] = streamErr.ErrorCode
		}
		if streamErr.Message != "" {
			payload["message"] = streamErr.Message
		}
		writeJSONPayload(w, status, payload)
		return
	}

	if errors.Is(err, proptech.ErrStreamUnavailable) {
		writeJSONError(w, http.StatusBadGateway, "stream_unavailable")
		return
	}

	var opErr *proptech.OperatorResponseError
	if errors.As(err, &opErr) {
		status := http.StatusBadGateway
		switch opErr.Status {
		case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden,
			http.StatusNotFound, http.StatusNotAcceptable, http.StatusConflict,
			http.StatusTooManyRequests:
			status = opErr.Status
		case http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			status = http.StatusServiceUnavailable
		}
		payload := map[string]any{
			"error": fmt.Sprintf("upstream_http_%d", opErr.Status),
		}
		if opErr.ErrorBody != nil {
			if code, ok := extractSafeErrorField(opErr.ErrorBody, "errorCode", "ErrorCode"); ok {
				payload["error_code"] = code
			}
			if msg, ok := extractSafeErrorField(opErr.ErrorBody, "errorMessage", "Error", "message"); ok {
				payload["message"] = msg
			}
		}
		writeJSONPayload(w, status, payload)
		return
	}

	if errors.Is(err, config.ErrAccountNotFound) ||
		errors.Is(err, config.ErrAccountDisabled) ||
		errors.Is(err, config.ErrInvalidAccount) ||
		errors.Is(err, config.ErrNoAccounts) {
		writeJSONError(w, httpStatusForAccountErr(err), err.Error())
		return
	}

	if errors.Is(err, context.DeadlineExceeded) {
		writeJSONError(w, http.StatusGatewayTimeout, "upstream_timeout")
		return
	}

	writeJSONError(w, http.StatusBadGateway, "upstream_request_failed")
}

func extractSafeErrorField(m map[string]any, keys ...string) (string, bool) {
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		s := strings.TrimSpace(fmt.Sprint(v))
		if s == "" {
			continue
		}
		if len(s) > 200 {
			s = s[:200]
		}
		return s, true
	}
	return "", false
}
