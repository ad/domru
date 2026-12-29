package go2rtc

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ad/domru/config"
)

const (
	// DefaultRTSPPort is the standard go2rtc RTSP listener port.
	DefaultRTSPPort = 8554

	// DefaultStreamAPITimeout bounds each HTTP call to go2rtc.
	DefaultStreamAPITimeout = 10 * time.Second

	// DefaultRTSPProbeTimeout bounds the TCP handshake check during Validate.
	DefaultRTSPProbeTimeout = 3 * time.Second

	// DefaultCallStreamName is the combined video+audio go2rtc stream name used
	// during active two-way intercom calls.
	DefaultCallStreamName = "eg_intercom_call"

	// StreamPrefix namespaces all camera streams owned by this manager.
	StreamPrefix = "eg_"

	maxResponseBytes = 4 << 20 // 4 MiB safety cap on JSON responses
)

// DialFunc dials a network address with a context (injectable for tests).
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// ClientConfig configures a go2rtc HTTP/RTSP Client.
type ClientConfig struct {
	BaseURL          string
	RTSPHost         string // Derived from BaseURL if empty; may include :port.
	RTSPPort         int    // Defaults to DefaultRTSPPort (8554).
	Username         string
	Password         string
	HTTPClient       *http.Client
	DialContext      DialFunc
	RTSPProbeTimeout time.Duration // Defaults to DefaultRTSPProbeTimeout (3s).
}

// ClientConfigFromSettings converts persisted config.Go2RTCSettings into a ClientConfig.
func ClientConfigFromSettings(s config.Go2RTCSettings) ClientConfig {
	return ClientConfig{
		BaseURL:  s.BaseURL,
		RTSPHost: s.RTSPHost,
		RTSPPort: DefaultRTSPPort,
		Username: s.Username,
		Password: s.Password,
	}
}

// ProducerInfo contains sanitized runtime metrics for one go2rtc stream producer.
// Raw operator stream URLs and transport details are intentionally excluded.
type ProducerInfo struct {
	BytesRecv *int64 `json:"bytes_recv,omitempty"`
}

// StreamInfo holds sanitized producer and consumer metadata for one go2rtc stream.
// Raw operator source URLs are never retained.
type StreamInfo struct {
	Producers      []ProducerInfo `json:"producers"`
	ConsumerCount  int            `json:"consumer_count"`
	ProducerActive bool           `json:"producer_active"`
}

// ValidationResult reports the outcome of validating go2rtc HTTP API, stream
// writability, and RTSP TCP reachability.
type ValidationResult struct {
	OK       bool   `json:"ok"`
	Error    string `json:"error,omitempty"`
	RTSPHost string `json:"rtsp_host,omitempty"`
	RTSPPort int    `json:"rtsp_port,omitempty"`
}

// RequestError represents a sanitized go2rtc transport or HTTP failure.
// Its Error() string never includes stream source URLs or credentials.
type RequestError struct {
	Operation string
	Category  string
}

func (e *RequestError) Error() string {
	if e == nil {
		return "go2rtc request failed"
	}
	return fmt.Sprintf("go2rtc %s failed: %s", e.Operation, e.Category)
}

// Client communicates with a go2rtc HTTP API and builds stable RTSP URLs.
type Client struct {
	baseURL          string
	sanitizedBaseURL string
	rtspHost         string
	rtspPort         int
	defaultRTSPPort  int
	username         string
	password         string
	authHeader       string
	httpClient       *http.Client
	dialContext      DialFunc
	rtspProbeTimeout time.Duration
}

// NewClient creates a go2rtc Client from cfg with safe defaults.
func NewClient(cfg ClientConfig) *Client {
	baseURL := NormalizeBaseURL(cfg.BaseURL)
	defaultPort := cfg.RTSPPort
	if defaultPort <= 0 {
		defaultPort = DefaultRTSPPort
	}
	rtspHost, rtspPort := resolveRTSPAddress(cfg.RTSPHost, baseURL, defaultPort)

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: DefaultStreamAPITimeout}
	}

	dialFn := cfg.DialContext
	if dialFn == nil {
		d := &net.Dialer{Timeout: DefaultRTSPProbeTimeout}
		dialFn = d.DialContext
	}

	probeTimeout := cfg.RTSPProbeTimeout
	if probeTimeout <= 0 {
		probeTimeout = DefaultRTSPProbeTimeout
	}

	return &Client{
		baseURL:          baseURL,
		sanitizedBaseURL: sanitizeBaseURL(baseURL),
		rtspHost:         rtspHost,
		rtspPort:         rtspPort,
		defaultRTSPPort:  defaultPort,
		username:         cfg.Username,
		password:         cfg.Password,
		authHeader:       basicAuthHeader(cfg.Username, cfg.Password),
		httpClient:       httpClient,
		dialContext:      dialFn,
		rtspProbeTimeout: probeTimeout,
	}
}

// NormalizeBaseURL trims surrounding whitespace and trailing slashes.
func NormalizeBaseURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

// DeriveRTSPHost extracts the hostname from an http(s):// base URL.
func DeriveRTSPHost(baseURL string) string {
	baseURL = NormalizeBaseURL(baseURL)
	if baseURL == "" {
		return ""
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// StreamName returns the canonical go2rtc stream name for a camera ID ("eg_<camera_id>").
func StreamName(cameraID string) string {
	return StreamPrefix + cameraID
}

// StreamName returns the canonical go2rtc stream name for a camera ID ("eg_<camera_id>").
func (c *Client) StreamName(cameraID string) string {
	return StreamName(cameraID)
}

// BaseURL returns the normalized base URL without any embedded userinfo.
func (c *Client) BaseURL() string {
	return c.sanitizedBaseURL
}

// RTSPHost returns the resolved RTSP hostname.
func (c *Client) RTSPHost() string {
	return c.rtspHost
}

// RTSPPort returns the resolved RTSP port (default 8554).
func (c *Client) RTSPPort() int {
	return c.rtspPort
}

// HasCredentials reports whether HTTP Basic / RTSP credentials are configured.
func (c *Client) HasCredentials() bool {
	return c.username != "" && c.password != ""
}

// MatchesConfig reports whether settings use the same transport and auth
// configuration as this client (so policy-only updates can apply in place).
func (c *Client) MatchesConfig(settings config.Go2RTCSettings) bool {
	if c == nil {
		return false
	}
	normBase := NormalizeBaseURL(settings.BaseURL)
	host, port := resolveRTSPAddress(settings.RTSPHost, normBase, c.defaultRTSPPort)
	return c.baseURL == normBase &&
		c.rtspHost == host &&
		c.rtspPort == port &&
		c.username == settings.Username &&
		c.password == settings.Password
}

// RTSPURL builds the stable RTSP URL for streamName, including percent-encoded
// userinfo when both Username and Password are configured.
func (c *Client) RTSPURL(streamName string) string {
	return c.RTSPURLWithCredentials(streamName, true)
}

// SanitizedRTSPURL builds the stable RTSP URL for streamName without credentials.
func (c *Client) SanitizedRTSPURL(streamName string) string {
	return c.RTSPURLWithCredentials(streamName, false)
}

// RTSPURLWithCredentials builds a local RTSP URL, optionally including userinfo.
func (c *Client) RTSPURLWithCredentials(streamName string, includeCredentials bool) string {
	if c.rtspHost == "" {
		return ""
	}
	auth := ""
	if includeCredentials && c.username != "" && c.password != "" {
		auth = url.UserPassword(c.username, c.password).String() + "@"
	}
	hostPort := net.JoinHostPort(c.rtspHost, strconv.Itoa(c.rtspPort))
	return fmt.Sprintf("rtsp://%s%s/%s", auth, hostPort, url.PathEscape(streamName))
}

// PatchStream creates or updates an in-memory go2rtc stream via PATCH /api/streams.
func (c *Client) PatchStream(ctx context.Context, name, src string) error {
	if name == "" || src == "" {
		return &RequestError{Operation: "patch", Category: "invalid_argument"}
	}
	query := encodeQueryPairs([][2]string{
		{"name", name},
		{"src", src},
	})
	return c.doVoid(ctx, http.MethodPatch, "/api/streams?"+query, "patch", statusIn(200, 201, 204))
}

// PutStream replaces a named go2rtc stream with one or more sources via PUT /api/streams.
func (c *Client) PutStream(ctx context.Context, name string, srcs []string) error {
	if name == "" || len(srcs) == 0 {
		return &RequestError{Operation: "put", Category: "invalid_argument"}
	}
	pairs := make([][2]string, 0, 1+len(srcs))
	pairs = append(pairs, [2]string{"name", name})
	for _, src := range srcs {
		if src == "" {
			continue
		}
		pairs = append(pairs, [2]string{"src", src})
	}
	if len(pairs) <= 1 {
		return &RequestError{Operation: "put", Category: "invalid_argument"}
	}
	query := encodeQueryPairs(pairs)
	return c.doVoid(ctx, http.MethodPut, "/api/streams?"+query, "put", statusIn(200, 201, 204))
}

// DeleteStream removes a named stream via DELETE /api/streams?src=<name>.
// HTTP 404 is treated as success (already absent).
func (c *Client) DeleteStream(ctx context.Context, name string) error {
	if name == "" {
		return nil
	}
	query := encodeQueryPairs([][2]string{{"src", name}})
	return c.doVoid(ctx, http.MethodDelete, "/api/streams?"+query, "delete", statusIn(200, 201, 204, 404))
}

// GetStreams returns a sanitized snapshot of all go2rtc streams.
// Raw producer source URLs are discarded at the parser boundary.
func (c *Client) GetStreams(ctx context.Context) (map[string]StreamInfo, error) {
	body, err := c.doGetJSON(ctx, "/api/streams", "list")
	if err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return nil, &RequestError{Operation: "list", Category: "invalid_response"}
	}
	result := make(map[string]StreamInfo, len(raw))
	for name, item := range raw {
		info, ok := parseStreamInfo(item)
		if ok {
			result[name] = info
		}
	}
	return result, nil
}

// GetStream returns sanitized metadata for one named stream, or (nil, nil) if absent.
func (c *Client) GetStream(ctx context.Context, name string) (*StreamInfo, error) {
	if name == "" {
		return nil, nil
	}
	query := encodeQueryPairs([][2]string{{"src", name}})
	body, err := c.doGetJSON(ctx, "/api/streams?"+query, "get")
	if err != nil {
		return nil, err
	}
	info, ok := parseStreamInfo(body)
	if !ok {
		return nil, nil
	}
	return &info, nil
}

// ListPreloads returns the set of stream names that currently have go2rtc preloads.
func (c *Client) ListPreloads(ctx context.Context) (map[string]struct{}, error) {
	body, err := c.doGetJSON(ctx, "/api/preload", "preload_list")
	if err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return nil, &RequestError{Operation: "preload_list", Category: "invalid_response"}
	}
	names := make(map[string]struct{}, len(raw))
	for name := range raw {
		names[name] = struct{}{}
	}
	return names, nil
}

// EnablePreload attaches a persistent preload consumer to the named stream.
func (c *Client) EnablePreload(ctx context.Context, name string) error {
	if name == "" {
		return &RequestError{Operation: "preload_enable", Category: "invalid_argument"}
	}
	query := encodeQueryPairs([][2]string{{"src", name}})
	return c.doVoid(ctx, http.MethodPut, "/api/preload?"+query, "preload_enable", statusIn(200, 201, 204))
}

// DeletePreload removes the preload consumer from the named stream.
// HTTP 404 is treated as success.
func (c *Client) DeletePreload(ctx context.Context, name string) error {
	if name == "" {
		return nil
	}
	query := encodeQueryPairs([][2]string{{"src", name}})
	return c.doVoid(ctx, http.MethodDelete, "/api/preload?"+query, "preload_disable", statusIn(200, 201, 204, 404))
}

// PutCallStream creates/replaces a combined intercom call stream (default
// "eg_intercom_call") via PUT /api/streams with the loopback video source
// `rtsp://127.0.0.1:<rtspPort>/eg_<cameraID>#media=video` (when cameraID is
// non-empty) and the HTTP audio bridge URL. Credentials and operator tokens
// are never included in PUT sources because go2rtc persists PUT streams.
func (c *Client) PutCallStream(ctx context.Context, callStreamName, cameraID, audioBridgeURL string) error {
	if callStreamName == "" {
		callStreamName = DefaultCallStreamName
	}
	srcs := make([]string, 0, 2)
	if cameraID != "" {
		videoSrc := fmt.Sprintf(
			"rtsp://127.0.0.1:%d/%s#media=video",
			c.rtspPort,
			url.PathEscape(StreamName(cameraID)),
		)
		srcs = append(srcs, videoSrc)
	}
	if audioBridgeURL != "" {
		srcs = append(srcs, audioBridgeURL)
	}
	if len(srcs) == 0 {
		return &RequestError{Operation: "call_stream_put", Category: "invalid_argument"}
	}
	pairs := make([][2]string, 0, 1+len(srcs))
	pairs = append(pairs, [2]string{"name", callStreamName})
	for _, src := range srcs {
		pairs = append(pairs, [2]string{"src", src})
	}
	query := encodeQueryPairs(pairs)
	return c.doVoid(ctx, http.MethodPut, "/api/streams?"+query, "call_stream_put", statusIn(200, 201, 204))
}

// RemoveCallStream removes the combined call stream (idempotent; 404 is ok).
func (c *Client) RemoveCallStream(ctx context.Context, callStreamName string) error {
	if callStreamName == "" {
		callStreamName = DefaultCallStreamName
	}
	return c.DeleteStream(ctx, callStreamName)
}

// Validate checks:
//  1. GET {base_url}/api returns 200 (401 -> go2rtc_auth_failed)
//  2. PUT {base_url}/api/streams writable check + best-effort DELETE cleanup
//  3. TCP probe on rtspHost:rtspPort with a 3s timeout
func (c *Client) Validate(ctx context.Context) ValidationResult {
	if c.baseURL == "" {
		return ValidationResult{OK: false, Error: "go2rtc_required_fields"}
	}
	if c.rtspHost == "" {
		return ValidationResult{OK: false, Error: "go2rtc_invalid_url"}
	}

	// 1. Ping GET /api
	status, err := c.doStatus(ctx, http.MethodGet, "/api")
	if err != nil {
		return ValidationResult{
			OK:       false,
			Error:    "go2rtc_unreachable",
			RTSPHost: c.rtspHost,
			RTSPPort: c.rtspPort,
		}
	}
	if status == http.StatusUnauthorized {
		return ValidationResult{
			OK:       false,
			Error:    "go2rtc_auth_failed",
			RTSPHost: c.rtspHost,
			RTSPPort: c.rtspPort,
		}
	}
	if status != http.StatusOK {
		return ValidationResult{
			OK:       false,
			Error:    "go2rtc_unreachable",
			RTSPHost: c.rtspHost,
			RTSPPort: c.rtspPort,
		}
	}

	// 2. Check /api/streams is writable via temporary PUT + best-effort DELETE
	testName := "domru_check_" + randomHex(4)
	testQuery := encodeQueryPairs([][2]string{
		{"name", testName},
		{"src", "rtsp://127.0.0.1:8554/does_not_exist"},
	})
	putStatus, putErr := c.doStatus(ctx, http.MethodPut, "/api/streams?"+testQuery)
	// Always attempt best-effort cleanup even if PUT returned an error status.
	cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), DefaultStreamAPITimeout)
	_ = c.DeleteStream(cleanupCtx, testName)
	cleanupCancel()

	if putErr != nil {
		return ValidationResult{
			OK:       false,
			Error:    "go2rtc_streams_api_failed",
			RTSPHost: c.rtspHost,
			RTSPPort: c.rtspPort,
		}
	}
	if putStatus == http.StatusUnauthorized {
		return ValidationResult{
			OK:       false,
			Error:    "go2rtc_auth_failed",
			RTSPHost: c.rtspHost,
			RTSPPort: c.rtspPort,
		}
	}
	if putStatus != http.StatusOK && putStatus != http.StatusCreated && putStatus != http.StatusNoContent {
		return ValidationResult{
			OK:       false,
			Error:    "go2rtc_streams_api_failed",
			RTSPHost: c.rtspHost,
			RTSPPort: c.rtspPort,
		}
	}

	// 3. TCP probe on RTSP port (3s timeout)
	if !c.probeRTSPPort(ctx) {
		return ValidationResult{
			OK:       false,
			Error:    "go2rtc_rtsp_port_closed",
			RTSPHost: c.rtspHost,
			RTSPPort: c.rtspPort,
		}
	}

	return ValidationResult{
		OK:       true,
		RTSPHost: c.rtspHost,
		RTSPPort: c.rtspPort,
	}
}

func (c *Client) probeRTSPPort(ctx context.Context) bool {
	probeCtx, cancel := context.WithTimeout(ctx, c.rtspProbeTimeout)
	defer cancel()
	addr := net.JoinHostPort(c.rtspHost, strconv.Itoa(c.rtspPort))
	conn, err := c.dialContext(probeCtx, "tcp", addr)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func (c *Client) doStatus(ctx context.Context, method, pathWithQuery string) (int, error) {
	req, err := c.newRequest(ctx, method, pathWithQuery)
	if err != nil {
		return 0, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

func (c *Client) doVoid(ctx context.Context, method, pathWithQuery, operation string, accepted map[int]struct{}) error {
	if c.baseURL == "" {
		return &RequestError{Operation: operation, Category: "unconfigured"}
	}
	req, err := c.newRequest(ctx, method, pathWithQuery)
	if err != nil {
		return &RequestError{Operation: operation, Category: "client_error"}
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return classifyTransportError(ctx, operation, err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if _, ok := accepted[resp.StatusCode]; ok {
		return nil
	}
	return &RequestError{Operation: operation, Category: fmt.Sprintf("http_%d", resp.StatusCode)}
}

func (c *Client) doGetJSON(ctx context.Context, pathWithQuery, operation string) ([]byte, error) {
	if c.baseURL == "" {
		return nil, &RequestError{Operation: operation, Category: "unconfigured"}
	}
	req, err := c.newRequest(ctx, http.MethodGet, pathWithQuery)
	if err != nil {
		return nil, &RequestError{Operation: operation, Category: "client_error"}
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, classifyTransportError(ctx, operation, err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, classifyTransportError(ctx, operation, readErr)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &RequestError{Operation: operation, Category: fmt.Sprintf("http_%d", resp.StatusCode)}
	}
	return body, nil
}

func (c *Client) newRequest(ctx context.Context, method, pathWithQuery string) (*http.Request, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+pathWithQuery, nil)
	if err != nil {
		return nil, err
	}
	if c.authHeader != "" {
		req.Header.Set("Authorization", c.authHeader)
	}
	return req, nil
}

func classifyTransportError(ctx context.Context, operation string, err error) error {
	if errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &RequestError{Operation: operation, Category: "timeout"}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return &RequestError{Operation: operation, Category: "timeout"}
	}
	return &RequestError{Operation: operation, Category: "client_error"}
}

// parseStreamInfo extracts sanitized producer/consumer metadata from one go2rtc
// stream JSON object without retaining any producer source URLs.
func parseStreamInfo(data []byte) (StreamInfo, bool) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("{}")) {
		return StreamInfo{}, false
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &raw); err != nil || len(raw) == 0 {
		return StreamInfo{}, false
	}

	producers := make([]ProducerInfo, 0)
	producerActive := false
	if rawProducers, ok := raw["producers"]; ok {
		var items []json.RawMessage
		if err := json.Unmarshal(rawProducers, &items); err == nil {
			for _, item := range items {
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(item, &fields); err != nil || fields == nil {
					continue
				}
				for key := range fields {
					if key != "url" {
						producerActive = true
						break
					}
				}
				var pInfo ProducerInfo
				if rawBytes, hasBytes := fields["bytes_recv"]; hasBytes {
					if n, ok := parseJSONInt64(rawBytes); ok {
						v := n
						pInfo.BytesRecv = &v
					}
				}
				producers = append(producers, pInfo)
			}
		}
	}

	consumerCount := 0
	if rawConsumers, ok := raw["consumers"]; ok {
		var consumers []json.RawMessage
		if err := json.Unmarshal(rawConsumers, &consumers); err == nil {
			consumerCount = len(consumers)
		}
	}

	return StreamInfo{
		Producers:      producers,
		ConsumerCount:  consumerCount,
		ProducerActive: producerActive,
	}, true
}

func parseJSONInt64(raw json.RawMessage) (int64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0, false
	}
	// Reject strings, booleans, null, arrays, objects, and fractional numbers.
	c := trimmed[0]
	if (c < '0' || c > '9') && c != '-' {
		return 0, false
	}
	if bytes.ContainsAny(trimmed, ".eE") {
		return 0, false
	}
	v, err := strconv.ParseInt(string(trimmed), 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func resolveRTSPAddress(rawHost, baseURL string, defaultPort int) (string, int) {
	if defaultPort <= 0 {
		defaultPort = DefaultRTSPPort
	}
	trimmed := strings.TrimSpace(rawHost)
	if trimmed == "" {
		return DeriveRTSPHost(baseURL), defaultPort
	}
	if strings.Contains(trimmed, "://") {
		if u, err := url.Parse(trimmed); err == nil {
			host := u.Hostname()
			port := defaultPort
			if pStr := u.Port(); pStr != "" {
				if p, err := strconv.Atoi(pStr); err == nil && p > 0 {
					port = p
				}
			}
			return host, port
		}
	}
	if host, portStr, err := net.SplitHostPort(trimmed); err == nil {
		if p, err := strconv.Atoi(portStr); err == nil && p > 0 {
			return host, p
		}
		return host, defaultPort
	}
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		return trimmed[1 : len(trimmed)-1], defaultPort
	}
	return trimmed, defaultPort
}

func sanitizeBaseURL(baseURL string) string {
	if baseURL == "" {
		return ""
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	u.User = nil
	return strings.TrimRight(u.String(), "/")
}

func basicAuthHeader(username, password string) string {
	if username == "" || password == "" {
		return ""
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
	return "Basic " + encoded
}

func encodeQueryPairs(pairs [][2]string) string {
	var b strings.Builder
	for i, pair := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(pair[0]))
		b.WriteByte('=')
		b.WriteString(url.QueryEscape(pair[1]))
	}
	return b.String()
}

func statusIn(codes ...int) map[int]struct{} {
	m := make(map[int]struct{}, len(codes))
	for _, code := range codes {
		m[code] = struct{}{}
	}
	return m
}

func randomHex(nBytes int) string {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(buf)
}
