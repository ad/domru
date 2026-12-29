package go2rtc

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ad/domru/config"
)

const (
	// DefaultRefreshInterval proactively refreshes operator URLs before their
	// ~30-minute signature expiry (matches reference stream_manager.py 28:30).
	DefaultRefreshInterval = 28*time.Minute + 30*time.Second

	// DefaultReconcileInterval checks go2rtc state every minute when keep_warm is enabled.
	DefaultReconcileInterval = 1 * time.Minute

	// DefaultStartupJitterMax caps deterministic cold-start refresh jitter (<60s).
	DefaultStartupJitterMax = 60 * time.Second

	// DefaultPolicyEnableStagger staggers newly enabled cameras when keep_warm turns on.
	DefaultPolicyEnableStagger = 500 * time.Millisecond

	// DefaultRetryInitial is the first failure backoff delay.
	DefaultRetryInitial = 15 * time.Second

	// DefaultRetryMax is the maximum exponential backoff delay on repeated failures.
	DefaultRetryMax = 300 * time.Second

	// DefaultOpenReuseWindow deduplicates rapid sequential on-demand opens for a
	// camera that just succeeded (matches reference HA_OPEN_REUSE_SECONDS = 10s).
	DefaultOpenReuseWindow = 10 * time.Second

	defaultRefreshOpTimeout = 30 * time.Second
	defaultStopTimeout      = 5 * time.Second
)

var (
	// ErrDisabled is returned when go2rtc integration is disabled or unconfigured.
	ErrDisabled = errors.New("go2rtc integration is disabled")

	// ErrNoFetcher is returned when StreamManager has no StreamURLFetcher configured.
	ErrNoFetcher = errors.New("go2rtc stream url fetcher is not configured")

	// ErrStopped is returned when EnsureStream is called after Stop.
	ErrStopped = errors.New("go2rtc stream manager is stopped")

	// ErrEmptySource is returned when the operator stream fetcher returns an empty URL.
	ErrEmptySource = errors.New("go2rtc operator returned empty stream url")
)

// CameraTarget describes one camera managed by StreamManager.
type CameraTarget struct {
	CameraID  string `json:"camera_id"`
	AccountID string `json:"account_id,omitempty"`
	PlaceID   string `json:"place_id,omitempty"`
	Hidden    bool   `json:"hidden,omitempty"`
	Name      string `json:"name,omitempty"`
}

// StreamURLFetcher fetches a fresh operator stream URL for target.
type StreamURLFetcher func(ctx context.Context, target CameraTarget) (string, error)

// ManagerOptions configures a StreamManager. Zero durations use production
// defaults; negative values disable optional jitter/stagger/reuse windows.
type ManagerOptions struct {
	Settings            config.Go2RTCSettings
	Client              *Client
	Fetcher             StreamURLFetcher
	RefreshInterval     time.Duration
	ReconcileInterval   time.Duration
	StartupJitterMax    time.Duration
	PolicyEnableStagger time.Duration
	RetryInitial        time.Duration
	RetryMax            time.Duration
	OpenReuseWindow     time.Duration
	Now                 func() time.Time
	JitterSeed          string
}

// CameraStatus is a sanitized snapshot of one managed camera stream.
// Raw operator stream URLs and credentials are never included.
type CameraStatus struct {
	CameraID       string         `json:"camera_id"`
	AccountID      string         `json:"account_id,omitempty"`
	PlaceID        string         `json:"place_id,omitempty"`
	Name           string         `json:"name,omitempty"`
	StreamName     string         `json:"stream_name"`
	RTSPURL        string         `json:"rtsp_url,omitempty"`
	Hidden         bool           `json:"hidden"`
	Eligible       bool           `json:"eligible"`
	Present        bool           `json:"present"`
	Preloaded      bool           `json:"preloaded"`
	ProducerActive bool           `json:"producer_active"`
	Producers      []ProducerInfo `json:"producers,omitempty"`
	ConsumerCount  int            `json:"consumer_count"`
	LastSuccess    *time.Time     `json:"last_success,omitempty"`
	FailureCount   int            `json:"failure_count"`
	Status         string         `json:"status"`
	CleanupPending bool           `json:"cleanup_pending,omitempty"`
}

// ManagerStatus is a sanitized snapshot of the entire go2rtc StreamManager.
type ManagerStatus struct {
	Enabled        bool           `json:"enabled"`
	Configured     bool           `json:"configured"`
	BaseURL        string         `json:"base_url,omitempty"`
	RTSPHost       string         `json:"rtsp_host,omitempty"`
	RTSPPort       int            `json:"rtsp_port,omitempty"`
	AuthConfigured bool           `json:"auth_configured"`
	KeepWarm       bool           `json:"keep_warm"`
	KeepWarmHidden bool           `json:"keep_warm_hidden"`
	Connected      bool           `json:"connected"`
	LastError      string         `json:"last_error,omitempty"`
	CallStream     string         `json:"call_stream,omitempty"`
	CallRTSPURL    string         `json:"call_rtsp_url,omitempty"`
	Cameras        []CameraStatus `json:"cameras"`
}

type refreshReason string

const (
	reasonOpen          refreshReason = "open"
	reasonBackgroundDue refreshReason = "background_due"
	reasonReconcile     refreshReason = "reconcile"
)

type cameraState struct {
	target         CameraTarget
	streamName     string
	eligible       bool
	present        bool
	preloaded      bool
	producerActive bool
	producers      []ProducerInfo
	consumerCount  int
	lastSuccess    time.Time
	nextDue        time.Time
	failureCount   int
	status         string
	cleanupPending bool
}

type inflightRefresh struct {
	done    chan struct{}
	rtspURL string
	err     error
}

// StreamManager owns the lifecycle of `eg_<camera_id>` streams in go2rtc,
// including on-demand registration, proactive 28:30 refresh, opt-in keep_warm
// preloading with 1-minute reconciliation, and `eg_intercom_call` call streams.
type StreamManager struct {
	fetcher             StreamURLFetcher
	refreshInterval     time.Duration
	reconcileInterval   time.Duration
	startupJitterMax    time.Duration
	policyEnableStagger time.Duration
	retryInitial        time.Duration
	retryMax            time.Duration
	openReuseWindow     time.Duration
	now                 func() time.Time
	jitterSeed          string

	// Transport defaults inherited when rebuilding Client on UpdateConfig.
	baseHTTPClient   *http.Client
	baseDialContext  DialFunc
	baseProbeTimeout time.Duration
	baseRTSPPort     int

	reconcileMu sync.Mutex

	mu               sync.Mutex
	settings         config.Go2RTCSettings
	client           *Client
	started          bool
	stopping         bool
	runCtx           context.Context
	runCancel        context.CancelFunc
	reconcileCancel  context.CancelFunc
	targets          map[string]CameraTarget
	states           map[string]*cameraState
	inflight         map[string]*inflightRefresh
	dueTimers        map[string]*time.Timer
	ownedPreloads    map[string]struct{}
	activeCallStream string
	lastError        string

	wg sync.WaitGroup
}

// NewStreamManager constructs a StreamManager from opts. Call Start to enable
// background keep_warm refresh and reconciliation loops.
func NewStreamManager(opts ManagerOptions) *StreamManager {
	refreshInterval := opts.RefreshInterval
	if refreshInterval <= 0 {
		refreshInterval = DefaultRefreshInterval
	}
	reconcileInterval := opts.ReconcileInterval
	if reconcileInterval <= 0 {
		reconcileInterval = DefaultReconcileInterval
	}
	startupJitterMax := opts.StartupJitterMax
	if startupJitterMax == 0 {
		startupJitterMax = DefaultStartupJitterMax
	} else if startupJitterMax < 0 {
		startupJitterMax = 0
	}
	policyStagger := opts.PolicyEnableStagger
	if policyStagger == 0 {
		policyStagger = DefaultPolicyEnableStagger
	} else if policyStagger < 0 {
		policyStagger = 0
	}
	retryInitial := opts.RetryInitial
	if retryInitial <= 0 {
		retryInitial = DefaultRetryInitial
	}
	retryMax := opts.RetryMax
	if retryMax <= 0 {
		retryMax = DefaultRetryMax
	}
	if retryMax < retryInitial {
		retryMax = retryInitial
	}
	openReuseWindow := opts.OpenReuseWindow
	if openReuseWindow == 0 {
		openReuseWindow = DefaultOpenReuseWindow
	} else if openReuseWindow < 0 {
		openReuseWindow = 0
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	client := opts.Client
	if client == nil && opts.Settings.Enabled && NormalizeBaseURL(opts.Settings.BaseURL) != "" {
		client = NewClient(ClientConfigFromSettings(opts.Settings))
	}

	runCtx, runCancel := context.WithCancel(context.Background())

	m := &StreamManager{
		fetcher:             opts.Fetcher,
		refreshInterval:     refreshInterval,
		reconcileInterval:   reconcileInterval,
		startupJitterMax:    startupJitterMax,
		policyEnableStagger: policyStagger,
		retryInitial:        retryInitial,
		retryMax:            retryMax,
		openReuseWindow:     openReuseWindow,
		now:                 nowFn,
		jitterSeed:          opts.JitterSeed,
		settings:            opts.Settings,
		client:              client,
		runCtx:              runCtx,
		runCancel:           runCancel,
		targets:             make(map[string]CameraTarget),
		states:              make(map[string]*cameraState),
		inflight:            make(map[string]*inflightRefresh),
		dueTimers:           make(map[string]*time.Timer),
		ownedPreloads:       make(map[string]struct{}),
	}

	if client != nil {
		m.baseHTTPClient = client.httpClient
		m.baseDialContext = client.dialContext
		m.baseProbeTimeout = client.rtspProbeTimeout
		m.baseRTSPPort = client.defaultRTSPPort
	} else {
		m.baseRTSPPort = DefaultRTSPPort
	}

	return m
}

// Client returns the currently active go2rtc Client, or nil if disabled.
func (m *StreamManager) Client() *Client {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.client
}

// Start activates background reconciliation and proactive refresh loops.
// It is safe to call when keep_warm is false or go2rtc is disabled.
func (m *StreamManager) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return nil
	}
	m.started = true
	m.stopping = false
	if m.runCancel == nil {
		m.runCtx, m.runCancel = context.WithCancel(context.Background())
	}
	enabled := m.settings.Enabled && m.client != nil
	keepWarm := m.settings.KeepWarm
	m.mu.Unlock()

	if !enabled {
		return nil
	}

	if !keepWarm {
		// Clean up any idle manager-owned streams left over while preserving
		// streams that still have active viewers.
		_ = m.reconcile(ctx, false)
		return nil
	}

	m.ensureReconcileLoop()
	_ = m.reconcile(ctx, false)

	m.mu.Lock()
	if m.started && !m.stopping && m.settings.Enabled && m.settings.KeepWarm {
		m.scheduleEligibleLocked(func(_ int, cameraID string) time.Duration {
			return m.startupOffset(cameraID)
		}, false)
	}
	m.mu.Unlock()

	return nil
}

// Stop idempotently cancels all background loops and timers, waits for active
// background work to finish, and best-effort removes manager-owned preloads
// (and any active call stream) without failing if go2rtc is unreachable.
func (m *StreamManager) Stop(ctx context.Context) error {
	m.mu.Lock()
	m.started = false
	m.stopping = true
	m.stopBackgroundTrackingLocked()
	runCancel := m.runCancel
	m.runCancel = nil
	m.mu.Unlock()

	if runCancel != nil {
		runCancel()
	}

	// Wait for all background goroutines (reconcile loop, due timers) to exit.
	m.wg.Wait()

	// Ensure any external Reconcile() call finishes before removing preloads.
	m.reconcileMu.Lock()
	m.mu.Lock()
	client := m.client
	preloads := make([]string, 0, len(m.ownedPreloads))
	for name := range m.ownedPreloads {
		preloads = append(preloads, name)
	}
	m.ownedPreloads = make(map[string]struct{})
	callStream := m.activeCallStream
	m.activeCallStream = ""
	m.mu.Unlock()
	m.reconcileMu.Unlock()

	if client == nil {
		return nil
	}

	stopCtx := ctx
	var cancel context.CancelFunc
	if stopCtx == nil {
		stopCtx, cancel = context.WithTimeout(context.Background(), defaultStopTimeout)
		defer cancel()
	}

	sort.Strings(preloads)
	var cleanupWG sync.WaitGroup
	for _, streamName := range preloads {
		cleanupWG.Add(1)
		go func(name string) {
			defer cleanupWG.Done()
			err := client.DeletePreload(stopCtx, name)
			m.mu.Lock()
			defer m.mu.Unlock()
			for _, st := range m.states {
				if st.streamName != name {
					continue
				}
				if err != nil {
					st.status = go2rtcErrorStatus("preload_disable", err)
					st.cleanupPending = true
				} else {
					st.preloaded = false
					st.producerActive = false
				}
				break
			}
		}(streamName)
	}
	if callStream != "" {
		cleanupWG.Add(1)
		go func(name string) {
			defer cleanupWG.Done()
			_ = client.RemoveCallStream(stopCtx, name)
		}(callStream)
	}
	cleanupWG.Wait()

	return nil
}

// UpdateConfig applies new Go2RTCSettings at runtime. When transport and auth
// settings are unchanged, keep_warm/keep_warm_hidden policy updates apply in
// place without recreating the Client or disrupting active viewers.
func (m *StreamManager) UpdateConfig(ctx context.Context, settings config.Go2RTCSettings) error {
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.Lock()
	oldClient := m.client
	oldSettings := m.settings
	started := m.started && !m.stopping

	transportUnchanged := settings.Enabled &&
		oldSettings.Enabled &&
		oldClient != nil &&
		oldClient.MatchesConfig(settings)

	if transportUnchanged {
		policyUnchanged := oldSettings.KeepWarm == settings.KeepWarm &&
			oldSettings.KeepWarmHidden == settings.KeepWarmHidden
		m.settings = settings
		for cid, st := range m.states {
			if target, ok := m.targets[cid]; ok {
				st.eligible = m.isTargetEligibleLocked(target)
			}
		}
		if policyUnchanged {
			m.mu.Unlock()
			return nil
		}
		if !settings.KeepWarm {
			m.stopBackgroundTrackingLocked()
			m.mu.Unlock()
			_ = m.reconcile(ctx, false)
			return nil
		}
		m.mu.Unlock()

		if started {
			m.ensureReconcileLoop()
		}
		_ = m.reconcile(ctx, false)

		if started {
			m.mu.Lock()
			if m.started && !m.stopping && m.settings.Enabled && m.settings.KeepWarm {
				m.scheduleEligibleLocked(func(idx int, _ string) time.Duration {
					return time.Duration(idx) * m.policyEnableStagger
				}, true)
			}
			m.mu.Unlock()
		}
		return nil
	}

	// Transport, auth, or enabled state changed.
	m.stopBackgroundTrackingLocked()
	oldPreloads := make([]string, 0, len(m.ownedPreloads))
	for name := range m.ownedPreloads {
		oldPreloads = append(oldPreloads, name)
	}
	m.ownedPreloads = make(map[string]struct{})

	var newClient *Client
	if settings.Enabled && NormalizeBaseURL(settings.BaseURL) != "" {
		cfg := ClientConfigFromSettings(settings)
		cfg.HTTPClient = m.baseHTTPClient
		cfg.DialContext = m.baseDialContext
		cfg.RTSPProbeTimeout = m.baseProbeTimeout
		if m.baseRTSPPort > 0 {
			cfg.RTSPPort = m.baseRTSPPort
		}
		newClient = NewClient(cfg)
	}
	m.settings = settings
	m.client = newClient
	m.lastError = ""

	for cid, st := range m.states {
		st.present = false
		st.preloaded = false
		st.producerActive = false
		st.producers = nil
		st.consumerCount = 0
		st.cleanupPending = false
		if target, ok := m.targets[cid]; ok {
			st.eligible = m.isTargetEligibleLocked(target)
		} else {
			st.eligible = false
		}
	}
	m.mu.Unlock()

	// Best-effort remove owned preloads from the previous go2rtc server without
	// disconnecting any external viewers.
	if oldClient != nil && len(oldPreloads) > 0 {
		for _, name := range oldPreloads {
			_ = oldClient.DeletePreload(ctx, name)
		}
	}

	if !started || !settings.Enabled || newClient == nil {
		return nil
	}

	if !settings.KeepWarm {
		_ = m.reconcile(ctx, false)
		return nil
	}

	m.ensureReconcileLoop()
	_ = m.reconcile(ctx, false)

	m.mu.Lock()
	if m.started && !m.stopping && m.settings.Enabled && m.settings.KeepWarm {
		m.scheduleEligibleLocked(func(_ int, cameraID string) time.Duration {
			return m.startupOffset(cameraID)
		}, false)
	}
	m.mu.Unlock()

	return nil
}

// SyncCameras updates the managed camera catalog, cleans up removed or newly
// ineligible cameras, and schedules eligible cameras when keep_warm is active.
func (m *StreamManager) SyncCameras(ctx context.Context, targets []CameraTarget) error {
	return m.SyncCameraDiscovery(ctx, targets, nil)
}

// SyncCameraDiscovery retains missing cameras for accounts whose discovery failed.
func (m *StreamManager) SyncCameraDiscovery(ctx context.Context, targets []CameraTarget, incomplete map[string]bool) error {
	if ctx == nil {
		ctx = context.Background()
	}

	nextTargets := make(map[string]CameraTarget, len(targets))
	for _, t := range targets {
		if t.CameraID == "" {
			continue
		}
		nextTargets[t.CameraID] = t
	}

	m.mu.Lock()
	for cid, old := range m.targets {
		if _, exists := nextTargets[cid]; !exists {
			if incomplete[old.AccountID] {
				nextTargets[cid] = old
				continue
			}
			m.cancelDueLocked(cid)
			if st, ok := m.states[cid]; ok {
				st.eligible = false
			}
		}
	}
	m.targets = nextTargets
	for cid, t := range nextTargets {
		st := m.stateForLocked(t)
		st.target = t
		st.eligible = m.isTargetEligibleLocked(t)
		if !st.eligible {
			m.cancelDueLocked(cid)
		}
	}
	started := m.started && !m.stopping
	enabled := m.settings.Enabled && m.client != nil
	keepWarm := m.settings.KeepWarm
	m.mu.Unlock()

	if !enabled {
		return nil
	}

	_ = m.reconcile(ctx, false)

	if started && keepWarm {
		m.mu.Lock()
		if m.started && !m.stopping && m.settings.Enabled && m.settings.KeepWarm {
			m.scheduleEligibleLocked(func(_ int, cameraID string) time.Duration {
				return m.startupOffset(cameraID)
			}, true)
		}
		m.mu.Unlock()
	}

	return nil
}

// Reconcile compares live go2rtc state with the desired camera catalog,
// restoring missing streams or inactive producers for eligible cameras and
// cleaning up ineligible idle streams while preserving active viewers.
func (m *StreamManager) Reconcile(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return m.reconcile(ctx, true)
}

// EnsureStream ensures `eg_<camera_id>` is registered in go2rtc with a fresh
// operator stream URL, deduplicating concurrent calls for the same camera and
// enabling preload when keep_warm is enabled and the camera is eligible.
// Returns the stable RTSP URL for the camera stream.
func (m *StreamManager) EnsureStream(ctx context.Context, target CameraTarget) (string, error) {
	return m.EnsureStreamWithURL(ctx, target, "")
}

// EnsureStreamWithURL registers `eg_<camera_id>` in go2rtc using preFetchedURL
// when non-empty (avoiding a duplicate operator stream fetch) or fetching via
// the configured Fetcher when empty. Safe when keep_warm is false (registers
// on-demand without enabling preload).
func (m *StreamManager) EnsureStreamWithURL(ctx context.Context, target CameraTarget, preFetchedURL string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if target.CameraID == "" {
		return "", &RequestError{Operation: "ensure", Category: "invalid_argument"}
	}

	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return "", ErrStopped
	}
	if !m.settings.Enabled || m.client == nil {
		m.mu.Unlock()
		return "", ErrDisabled
	}
	if existing, ok := m.targets[target.CameraID]; ok {
		merged := mergeTarget(existing, target)
		m.targets[target.CameraID] = merged
		target = merged
	} else {
		m.targets[target.CameraID] = target
	}
	st := m.stateForLocked(target)
	st.target = target
	st.eligible = m.isTargetEligibleLocked(target)
	m.mu.Unlock()

	return m.refreshCameraWithSource(ctx, target.CameraID, reasonOpen, preFetchedURL)
}

// PutCallStream registers the combined intercom call stream (`eg_intercom_call`)
// by ensuring `eg_<cameraID>` is available (when cameraID != "") and issuing a
// single PUT with loopback video (`rtsp://127.0.0.1:<port>/eg_<id>#media=video`)
// plus audioBridgeURL. Returns the stable RTSP URL for `eg_intercom_call`.
func (m *StreamManager) PutCallStream(ctx context.Context, cameraID, audioBridgeURL string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return "", ErrStopped
	}
	if !m.settings.Enabled || m.client == nil {
		m.mu.Unlock()
		return "", ErrDisabled
	}
	client := m.client
	target, hasTarget := m.targets[cameraID]
	m.mu.Unlock()

	effectiveCameraID := cameraID
	if cameraID != "" && m.fetcher != nil {
		if !hasTarget {
			target = CameraTarget{CameraID: cameraID}
		}
		if _, err := m.EnsureStream(ctx, target); err != nil {
			if audioBridgeURL == "" {
				return "", err
			}
			// Match reference call_camera.py: fall back to audio-only call stream
			// rather than passing a raw operator URL into go2rtc PUT config.
			effectiveCameraID = ""
		}
	}

	if err := client.PutCallStream(ctx, DefaultCallStreamName, effectiveCameraID, audioBridgeURL); err != nil {
		return "", err
	}

	m.mu.Lock()
	m.activeCallStream = DefaultCallStreamName
	m.mu.Unlock()

	return client.RTSPURL(DefaultCallStreamName), nil
}

// RemoveCallStream removes the `eg_intercom_call` stream (best-effort; 404 ok).
func (m *StreamManager) RemoveCallStream(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	client := m.client
	name := m.activeCallStream
	if name == "" {
		name = DefaultCallStreamName
	}
	m.activeCallStream = ""
	m.mu.Unlock()

	if client == nil {
		return nil
	}
	return client.RemoveCallStream(ctx, name)
}

// Status returns a sanitized snapshot of manager configuration, go2rtc
// connectivity, and per-camera stream/producer/consumer metadata and RTSP URLs.
// Raw operator source URLs and credentials are NEVER included.
func (m *StreamManager) Status(ctx context.Context) ManagerStatus {
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.Lock()
	settings := m.settings
	client := m.client
	callStream := m.activeCallStream
	lastErr := m.lastError
	m.mu.Unlock()

	status := ManagerStatus{
		Enabled:        settings.Enabled,
		Configured:     client != nil,
		KeepWarm:       settings.KeepWarm,
		KeepWarmHidden: settings.KeepWarmHidden,
		LastError:      lastErr,
		CallStream:     callStream,
		Cameras:        make([]CameraStatus, 0),
	}

	var liveStreams map[string]StreamInfo
	var livePreloads map[string]struct{}

	if client != nil {
		status.BaseURL = client.BaseURL()
		status.RTSPHost = client.RTSPHost()
		status.RTSPPort = client.RTSPPort()
		status.AuthConfigured = client.HasCredentials()
		if callStream != "" {
			status.CallRTSPURL = client.SanitizedRTSPURL(callStream)
		}

		if settings.Enabled {
			streams, err := client.GetStreams(ctx)
			if err == nil {
				liveStreams = streams
				status.Connected = true
				status.LastError = ""
				if preloads, pErr := client.ListPreloads(ctx); pErr == nil {
					livePreloads = preloads
				}
			} else {
				status.Connected = false
				status.LastError = sanitizeErrorString(err)
			}
		}
	}

	m.mu.Lock()
	ids := make([]string, 0, len(m.states))
	for cid := range m.states {
		ids = append(ids, cid)
	}
	sort.Strings(ids)

	for _, cid := range ids {
		st := m.states[cid]
		target := st.target
		if t, ok := m.targets[cid]; ok {
			target = t
		}

		present := st.present
		preloaded := st.preloaded
		producerActive := st.producerActive
		consumerCount := st.consumerCount
		producers := cloneProducers(st.producers)

		if liveStreams != nil {
			if info, ok := liveStreams[st.streamName]; ok {
				present = true
				producerActive = info.ProducerActive
				consumerCount = info.ConsumerCount
				producers = cloneProducers(info.Producers)
				st.present = true
				st.producerActive = info.ProducerActive
				st.consumerCount = info.ConsumerCount
				st.producers = cloneProducers(info.Producers)
			} else {
				present = false
				producerActive = false
				consumerCount = 0
				producers = nil
				st.present = false
				st.producerActive = false
				st.consumerCount = 0
				st.producers = nil
			}
		}
		if livePreloads != nil {
			_, preloaded = livePreloads[st.streamName]
			st.preloaded = preloaded
		}

		var lastSuccess *time.Time
		if !st.lastSuccess.IsZero() {
			ts := st.lastSuccess.UTC()
			lastSuccess = &ts
		}

		rtspURL := ""
		if client != nil {
			rtspURL = client.SanitizedRTSPURL(st.streamName)
		}

		status.Cameras = append(status.Cameras, CameraStatus{
			CameraID:       cid,
			AccountID:      target.AccountID,
			PlaceID:        target.PlaceID,
			Name:           target.Name,
			StreamName:     st.streamName,
			RTSPURL:        rtspURL,
			Hidden:         target.Hidden,
			Eligible:       st.eligible,
			Present:        present,
			Preloaded:      preloaded,
			ProducerActive: producerActive,
			Producers:      producers,
			ConsumerCount:  consumerCount,
			LastSuccess:    lastSuccess,
			FailureCount:   st.failureCount,
			Status:         st.status,
			CleanupPending: st.cleanupPending,
		})
	}
	m.mu.Unlock()

	return status
}

func (m *StreamManager) refreshCamera(ctx context.Context, cameraID string, reason refreshReason) (string, error) {
	return m.refreshCameraWithSource(ctx, cameraID, reason, "")
}

func (m *StreamManager) refreshCameraWithSource(ctx context.Context, cameraID string, reason refreshReason, preFetchedURL string) (string, error) {
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return "", ErrStopped
	}
	client := m.client
	if !m.settings.Enabled || client == nil {
		m.mu.Unlock()
		return "", ErrDisabled
	}

	// Join an already-running refresh for this camera.
	if flight, ok := m.inflight[cameraID]; ok {
		m.mu.Unlock()
		select {
		case <-flight.done:
			return flight.rtspURL, flight.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	target, hasTarget := m.targets[cameraID]
	if !hasTarget {
		target = CameraTarget{CameraID: cameraID}
	}
	st := m.stateForLocked(target)
	st.eligible = m.isTargetEligibleLocked(target)

	// Short reuse window for rapid sequential on-demand opens.
	if reason == reasonOpen &&
		m.openReuseWindow > 0 &&
		st.present &&
		st.status == "ready" &&
		!st.lastSuccess.IsZero() &&
		m.now().Sub(st.lastSuccess) < m.openReuseWindow {
		rtspURL := client.RTSPURL(st.streamName)
		m.mu.Unlock()
		return rtspURL, nil
	}

	flight := &inflightRefresh{done: make(chan struct{})}
	m.inflight[cameraID] = flight
	baseCtx := m.runCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	m.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		opCtx, cancel := context.WithTimeout(baseCtx, defaultRefreshOpTimeout)
		defer cancel()

		rtspURL, err := m.runRefreshOwner(opCtx, cameraID, target, client, reason, preFetchedURL)

		m.mu.Lock()
		flight.rtspURL = rtspURL
		flight.err = err
		if m.inflight[cameraID] == flight {
			delete(m.inflight, cameraID)
		}
		close(flight.done)
		m.mu.Unlock()
	}()

	select {
	case <-flight.done:
		return flight.rtspURL, flight.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (m *StreamManager) runRefreshOwner(
	ctx context.Context,
	cameraID string,
	target CameraTarget,
	client *Client,
	reason refreshReason,
	preFetchedURL string,
) (string, error) {
	streamName := StreamName(cameraID)

	// 1. Fetch fresh operator stream URL (kept local to this stack frame only).
	sourceURL := strings.TrimSpace(preFetchedURL)
	if sourceURL == "" {
		if m.fetcher == nil {
			m.recordFailure(cameraID, "no_fetcher")
			return "", ErrNoFetcher
		}
		var err error
		sourceURL, err = m.fetcher(ctx, target)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return "", context.Canceled
			}
			m.recordFailure(cameraID, "operator_error")
			return "", &RequestError{Operation: "fetch", Category: "operator_error"}
		}
		sourceURL = strings.TrimSpace(sourceURL)
	}
	if sourceURL == "" {
		m.recordFailure(cameraID, "empty_source")
		return "", ErrEmptySource
	}

	// Re-check eligibility for background refreshes after network wait.
	if reason == reasonBackgroundDue || reason == reasonReconcile {
		m.mu.Lock()
		stillEligible := !m.stopping && m.settings.Enabled && m.isTargetEligibleLocked(target)
		if !stillEligible {
			if st, ok := m.states[cameraID]; ok {
				st.eligible = false
				st.status = "excluded"
			}
			m.mu.Unlock()
			return "", nil
		}
		m.mu.Unlock()
	}

	// 2. PATCH go2rtc stream with ffmpeg wrapper matching reference stream_manager.py.
	streamSrc := buildFFmpegSource(sourceURL)
	if err := client.PatchStream(ctx, streamName, streamSrc); err != nil {
		if errors.Is(err, context.Canceled) {
			return "", context.Canceled
		}
		m.recordFailure(cameraID, go2rtcErrorStatus("patch", err))
		return "", err
	}

	m.mu.Lock()
	st := m.stateForLocked(target)
	st.present = true
	st.eligible = m.isTargetEligibleLocked(target)
	needsPreload := st.eligible && (!st.preloaded || !st.producerActive)
	if needsPreload {
		// Claim ownership before the network PUT so Stop() cleans it up even if
		// cancellation races with a completed server-side PUT.
		m.ownedPreloads[streamName] = struct{}{}
	}
	m.mu.Unlock()

	// 3. Enable preload if keep_warm is active and this camera is eligible.
	if needsPreload {
		if err := client.EnablePreload(ctx, streamName); err != nil {
			m.mu.Lock()
			delete(m.ownedPreloads, streamName)
			if st, ok := m.states[cameraID]; ok {
				st.preloaded = false
				st.producerActive = false
			}
			m.mu.Unlock()
			if errors.Is(err, context.Canceled) {
				return "", context.Canceled
			}
			m.recordFailure(cameraID, go2rtcErrorStatus("preload", err))
			return "", err
		}
		m.mu.Lock()
		if st, ok := m.states[cameraID]; ok {
			st.preloaded = true
			st.producerActive = true
		}
		m.mu.Unlock()
	}

	// 4. Finalize success and schedule next proactive refresh (28m30s).
	completed := m.now().UTC()
	m.mu.Lock()
	st = m.stateForLocked(target)
	st.lastSuccess = completed
	st.failureCount = 0
	st.status = "ready"
	st.eligible = m.isTargetEligibleLocked(target)
	if m.started && !m.stopping && m.settings.Enabled && m.settings.KeepWarm && st.eligible {
		m.scheduleDueLocked(cameraID, m.refreshInterval)
	}
	rtspURL := client.RTSPURL(streamName)
	m.mu.Unlock()

	return rtspURL, nil
}

func (m *StreamManager) recordFailure(cameraID, status string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	st, ok := m.states[cameraID]
	if !ok {
		return
	}
	st.failureCount++
	st.status = status
	if m.started && !m.stopping && m.settings.Enabled && m.settings.KeepWarm && st.eligible {
		delay := cappedBackoff(st.failureCount, m.retryInitial, m.retryMax)
		m.scheduleDueLocked(cameraID, delay)
	}
}

func (m *StreamManager) reconcile(ctx context.Context, refreshMissing bool) error {
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()

	m.mu.Lock()
	if m.stopping || !m.settings.Enabled || m.client == nil {
		m.mu.Unlock()
		return nil
	}
	client := m.client
	m.mu.Unlock()

	streams, err := client.GetStreams(ctx)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			m.mu.Lock()
			m.lastError = sanitizeErrorString(err)
			m.mu.Unlock()
		}
		return err
	}
	preloads, err := client.ListPreloads(ctx)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			m.mu.Lock()
			m.lastError = sanitizeErrorString(err)
			m.mu.Unlock()
		}
		return err
	}

	var toRefresh []string
	var toCleanup []string

	m.mu.Lock()
	m.lastError = ""
	if m.stopping || m.client != client {
		m.mu.Unlock()
		return nil
	}

	allIDs := make(map[string]struct{}, len(m.targets)+len(m.states))
	for cid := range m.targets {
		allIDs[cid] = struct{}{}
	}
	for cid := range m.states {
		allIDs[cid] = struct{}{}
	}

	sortedIDs := make([]string, 0, len(allIDs))
	for cid := range allIDs {
		sortedIDs = append(sortedIDs, cid)
	}
	sort.Strings(sortedIDs)

	for _, cid := range sortedIDs {
		target, hasTarget := m.targets[cid]
		var st *cameraState
		if hasTarget {
			st = m.stateForLocked(target)
			st.target = target
			st.eligible = m.isTargetEligibleLocked(target)
		} else {
			st = m.states[cid]
			if st == nil {
				continue
			}
			st.eligible = false
		}

		info, present := streams[st.streamName]
		_, preloaded := preloads[st.streamName]
		if preloaded {
			m.ownedPreloads[st.streamName] = struct{}{}
		}

		st.present = present
		st.preloaded = preloaded
		if present {
			st.consumerCount = info.ConsumerCount
			st.producerActive = info.ProducerActive
			st.producers = cloneProducers(info.Producers)
		} else {
			st.consumerCount = 0
			st.producerActive = false
			st.producers = nil
		}

		if st.eligible {
			st.cleanupPending = false
			needsRecovery := !present || !preloaded || !st.producerActive
			if needsRecovery && refreshMissing {
				if st.preloaded && !st.producerActive {
					// Re-arm preload after fresh PATCH.
					st.preloaded = false
				}
				toRefresh = append(toRefresh, cid)
			} else if !present {
				st.status = "missing"
			} else if !preloaded {
				st.status = "preload_missing"
			} else if !st.producerActive {
				st.status = "producer_inactive"
			} else if st.status == "idle" {
				st.status = "present"
			}
			continue
		}

		// Ineligible or removed camera.
		m.cancelDueLocked(cid)
		if !present && !preloaded {
			st.cleanupPending = false
			if !hasTarget {
				delete(m.states, cid)
			}
			continue
		}
		toCleanup = append(toCleanup, cid)
	}
	m.mu.Unlock()

	// Clean up ineligible cameras (removing preload first, then deleting stream
	// only if no external consumers remain).
	for _, cid := range toCleanup {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		m.cleanupStream(ctx, client, cid)
	}

	// Refresh missing/inactive eligible cameras concurrently.
	if len(toRefresh) > 0 {
		var wg sync.WaitGroup
		for _, cid := range toRefresh {
			wg.Add(1)
			go func(cameraID string) {
				defer wg.Done()
				_, _ = m.refreshCamera(ctx, cameraID, reasonReconcile)
			}(cid)
		}
		wg.Wait()
	}

	return nil
}

func (m *StreamManager) cleanupStream(ctx context.Context, client *Client, cameraID string) {
	m.mu.Lock()
	st := m.states[cameraID]
	if st == nil {
		m.mu.Unlock()
		return
	}
	streamName := st.streamName
	wasPreloaded := st.preloaded
	wasPresent := st.present
	m.mu.Unlock()

	if wasPreloaded {
		if err := client.DeletePreload(ctx, streamName); err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			m.mu.Lock()
			if cur := m.states[cameraID]; cur != nil {
				cur.status = go2rtcErrorStatus("preload_disable", err)
				cur.cleanupPending = true
			}
			m.mu.Unlock()
			return
		}
		m.mu.Lock()
		delete(m.ownedPreloads, streamName)
		if cur := m.states[cameraID]; cur != nil {
			cur.preloaded = false
		}
		m.mu.Unlock()
	}

	if !wasPresent {
		m.markExcluded(cameraID, false)
		return
	}

	// Re-check stream consumers AFTER removing preload so active viewers are preserved.
	info, err := client.GetStream(ctx, streamName)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		m.mu.Lock()
		if cur := m.states[cameraID]; cur != nil {
			cur.status = go2rtcErrorStatus("cleanup_get", err)
			cur.cleanupPending = true
		}
		m.mu.Unlock()
		return
	}
	if info == nil {
		m.markExcluded(cameraID, true)
		return
	}

	if info.ConsumerCount > 0 {
		m.mu.Lock()
		if cur := m.states[cameraID]; cur != nil {
			cur.consumerCount = info.ConsumerCount
			cur.producerActive = info.ProducerActive
			cur.producers = cloneProducers(info.Producers)
			cur.cleanupPending = true
			cur.status = "cleanup_pending"
		}
		m.mu.Unlock()
		return
	}

	if err := client.DeleteStream(ctx, streamName); err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		m.mu.Lock()
		if cur := m.states[cameraID]; cur != nil {
			cur.status = go2rtcErrorStatus("delete", err)
			cur.cleanupPending = true
		}
		m.mu.Unlock()
		return
	}
	m.markExcluded(cameraID, true)
}

func (m *StreamManager) markExcluded(cameraID string, clearStream bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.states[cameraID]
	if st == nil {
		return
	}
	if clearStream {
		st.present = false
		st.preloaded = false
		st.producers = nil
	}
	st.consumerCount = 0
	st.producerActive = false
	st.cleanupPending = false
	st.status = "excluded"
	if _, stillTracked := m.targets[cameraID]; !stillTracked && !st.present && !st.preloaded {
		delete(m.states, cameraID)
	}
}

func (m *StreamManager) ensureReconcileLoop() {
	m.mu.Lock()
	if !m.started || m.stopping || m.reconcileCancel != nil {
		m.mu.Unlock()
		return
	}
	loopCtx, cancel := context.WithCancel(m.runCtx)
	m.reconcileCancel = cancel
	interval := m.reconcileInterval
	m.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				_ = m.reconcile(loopCtx, true)
			}
		}
	}()
}

func (m *StreamManager) stopBackgroundTrackingLocked() {
	if m.reconcileCancel != nil {
		m.reconcileCancel()
		m.reconcileCancel = nil
	}
	for cid, timer := range m.dueTimers {
		timer.Stop()
		delete(m.dueTimers, cid)
	}
	for _, st := range m.states {
		st.nextDue = time.Time{}
	}
}

func (m *StreamManager) scheduleEligibleLocked(delayFn func(idx int, cameraID string) time.Duration, skipScheduled bool) {
	ids := make([]string, 0, len(m.targets))
	for cid := range m.targets {
		ids = append(ids, cid)
	}
	sort.Strings(ids)

	scheduledIdx := 0
	for _, cid := range ids {
		target := m.targets[cid]
		st := m.stateForLocked(target)
		st.eligible = m.isTargetEligibleLocked(target)
		if !st.eligible {
			continue
		}
		if skipScheduled {
			if _, ok := m.dueTimers[cid]; ok {
				continue
			}
		}
		m.scheduleDueLocked(cid, delayFn(scheduledIdx, cid))
		scheduledIdx++
	}
}

func (m *StreamManager) scheduleDueLocked(cameraID string, delay time.Duration) {
	if !m.started || m.stopping || !m.settings.KeepWarm {
		return
	}
	if delay < 0 {
		delay = 0
	}
	m.cancelDueLocked(cameraID)

	st := m.states[cameraID]
	if st != nil {
		st.nextDue = m.now().Add(delay)
	}

	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		m.mu.Lock()
		if !m.started || m.stopping || m.dueTimers[cameraID] != timer {
			m.mu.Unlock()
			return
		}
		delete(m.dueTimers, cameraID)
		if cur := m.states[cameraID]; cur != nil {
			cur.nextDue = time.Time{}
		}
		target, ok := m.targets[cameraID]
		eligible := ok && m.settings.Enabled && m.isTargetEligibleLocked(target)
		if !eligible {
			m.mu.Unlock()
			return
		}
		runCtx := m.runCtx
		m.wg.Add(1)
		m.mu.Unlock()

		defer m.wg.Done()
		_, _ = m.refreshCamera(runCtx, cameraID, reasonBackgroundDue)
	})
	m.dueTimers[cameraID] = timer
}

func (m *StreamManager) cancelDueLocked(cameraID string) {
	if timer, ok := m.dueTimers[cameraID]; ok {
		timer.Stop()
		delete(m.dueTimers, cameraID)
	}
	if st := m.states[cameraID]; st != nil {
		st.nextDue = time.Time{}
	}
}

func (m *StreamManager) isTargetEligibleLocked(target CameraTarget) bool {
	if !m.settings.KeepWarm {
		return false
	}
	if target.Hidden && !m.settings.KeepWarmHidden {
		return false
	}
	return true
}

func (m *StreamManager) stateForLocked(target CameraTarget) *cameraState {
	if st, ok := m.states[target.CameraID]; ok {
		if target.Name != "" {
			st.target.Name = target.Name
		}
		return st
	}
	name := target.Name
	if name == "" {
		name = target.CameraID
	}
	t := target
	t.Name = name
	st := &cameraState{
		target:     t,
		streamName: StreamName(target.CameraID),
		status:     "idle",
	}
	m.states[target.CameraID] = st
	return st
}

// startupOffset computes a deterministic cold-start delay strictly less than
// startupJitterMax (default 60s), matching reference stream_manager.py.
func (m *StreamManager) startupOffset(cameraID string) time.Duration {
	if m.startupJitterMax <= 0 {
		return 0
	}
	maxMS := m.startupJitterMax.Milliseconds()
	if maxMS <= 0 {
		return 0
	}
	sum := sha256.Sum256([]byte(m.jitterSeed + ":" + cameraID))
	bucket := binary.BigEndian.Uint64(sum[:8])
	return time.Duration(bucket%uint64(maxMS)) * time.Millisecond
}

// cappedBackoff computes min(initial * 2^(failureCount-1), maximum) without overflow.
func cappedBackoff(failureCount int, initial, maximum time.Duration) time.Duration {
	if failureCount <= 1 || initial <= 0 {
		return initial
	}
	if maximum <= initial {
		return initial
	}
	delay := initial
	steps := failureCount - 1
	for i := 0; i < steps; i++ {
		if delay >= maximum/2 {
			return maximum
		}
		delay *= 2
	}
	if delay > maximum {
		return maximum
	}
	return delay
}

func buildFFmpegSource(operatorURL string) string {
	if strings.HasPrefix(operatorURL, "ffmpeg:") {
		return operatorURL
	}
	return "ffmpeg:" + operatorURL + "#video=copy#audio=aac#audio=opus"
}

func go2rtcErrorStatus(prefix string, err error) string {
	var reqErr *RequestError
	if errors.As(err, &reqErr) && reqErr.Category != "" {
		return prefix + "_" + reqErr.Category
	}
	return prefix + "_unexpected"
}

func sanitizeErrorString(err error) string {
	var reqErr *RequestError
	if errors.As(err, &reqErr) {
		return reqErr.Error()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "go2rtc timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "go2rtc canceled"
	}
	return "go2rtc error"
}

func mergeTarget(existing, incoming CameraTarget) CameraTarget {
	out := existing
	if incoming.AccountID != "" {
		out.AccountID = incoming.AccountID
	}
	if incoming.PlaceID != "" {
		out.PlaceID = incoming.PlaceID
	}
	if incoming.Name != "" {
		out.Name = incoming.Name
	}
	if incoming.Hidden {
		out.Hidden = true
	}
	return out
}

func cloneProducers(in []ProducerInfo) []ProducerInfo {
	if len(in) == 0 {
		return nil
	}
	out := make([]ProducerInfo, len(in))
	for i, p := range in {
		if p.BytesRecv != nil {
			v := *p.BytesRecv
			out[i].BytesRecv = &v
		}
	}
	return out
}
