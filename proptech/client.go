package proptech

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const (
	// DefaultBaseURL is the production Proptech mobile API base URL.
	DefaultBaseURL = "https://myhome.proptech.ru"

	// DefaultRESTTimeout matches http.py _REST_TIMEOUT (30s total).
	DefaultRESTTimeout = 30 * time.Second
	// DefaultBinaryTimeout matches http.py _BINARY_TIMEOUT (60s total).
	DefaultBinaryTimeout = 60 * time.Second
	// DefaultConnectTimeout matches http.py connect timeout (10s).
	DefaultConnectTimeout = 10 * time.Second
)

// DefaultRetryDelays defines the application-level retry schedule for idempotent
// non-auth GET requests on 502/503/504 or transient transport errors.
var DefaultRetryDelays = []time.Duration{
	500 * time.Millisecond,
	1000 * time.Millisecond,
}

var preAuthPathPrefixes = []string{
	"/auth/",
	"/api/mh-customer-device/mobile/public/",
}

// Logger is an optional logging hook for redacted debug/warning messages.
type Logger interface {
	Debugf(format string, args ...any)
	Warnf(format string, args ...any)
}

// Credentials holds account/device identity used to build request headers.
// It is immutable per request; placeID is passed per call so concurrent requests
// across multiple places never race.
type Credentials struct {
	AccessToken  string
	RefreshToken string
	AccountID    string
	OperatorID   int
	UUID         string
	Brand        *AppBrand
	Device       DeviceProfile
}

// EffectiveBrand returns the explicit Brand if set, otherwise the operator-derived
// brand, falling back to BrandMyHome ("ntk") when operator is unknown.
func (c Credentials) EffectiveBrand() AppBrand {
	if c.Brand != nil && c.Brand.Code != "" {
		return *c.Brand
	}
	if b, ok := BrandForOperator(c.OperatorID); ok {
		return b
	}
	return BrandMyHome
}

// EffectiveDevice returns c.Device when populated or deterministically picks one from DevicePool.
func (c Credentials) EffectiveDevice() DeviceProfile {
	if strings.TrimSpace(c.Device.Manufacturer) != "" && strings.TrimSpace(c.Device.Model) != "" {
		return c.Device
	}
	return PickDevice(c.UUID)
}

// UserAgent formats the 9.13.0 User-Agent header for a specific placeID (or "null" if empty).
func (c Credentials) UserAgent(placeID string) string {
	return FormatUserAgent(
		c.EffectiveDevice(),
		c.EffectiveBrand(),
		c.AccountID,
		FormatOperatorID(c.OperatorID),
		c.UUID,
		placeID,
	)
}

// OperatorResponseError represents a non-2xx/non-accepted HTTP response from the operator.
// Its Error() output contains only the method, redacted path (without query), and status code;
// raw server status text, headers, tokens, and ErrorBody are never included in Error().
type OperatorResponseError struct {
	Status    int
	Method    string
	Endpoint  string
	ErrorBody map[string]any
}

func (e *OperatorResponseError) Error() string {
	if e == nil {
		return "operator response error"
	}
	return fmt.Sprintf("operator %s %s failed with status %d", e.Method, e.Endpoint, e.Status)
}

// ErrorStatus extracts the HTTP status code from *ServicePipeBlockError or
// *OperatorResponseError (or wrapped equivalents). Returns 0 if unavailable.
func ErrorStatus(err error) int {
	var spErr *ServicePipeBlockError
	if errors.As(err, &spErr) {
		return spErr.Status
	}
	var opErr *OperatorResponseError
	if errors.As(err, &opErr) {
		return opErr.Status
	}
	return 0
}

// IsUnauthorized reports whether err represents an HTTP 401 rejection.
func IsUnauthorized(err error) bool {
	return ErrorStatus(err) == http.StatusUnauthorized
}

// Response holds the decoded HTTP status, headers, and body bytes of a successful request.
type Response struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

// RequestOptions controls per-request overrides without mutating Client state.
type RequestOptions struct {
	PlaceID     string
	Binary      bool
	NoRedirect  bool
	Credentials *Credentials
	Headers     http.Header
}

// Option configures a Client created by NewClient.
type Option func(*Client)

// WithBaseURL overrides the default Proptech API base URL.
func WithBaseURL(baseURL string) Option {
	return func(c *Client) {
		if trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/"); trimmed != "" {
			c.BaseURL = trimmed
		}
	}
}

// WithHTTPClient injects a custom *http.Client (useful for testing or custom TLS/proxy).
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) {
		if hc != nil {
			c.HTTPClient = hc
		}
	}
}

// WithCredentials binds default account credentials to the client.
func WithCredentials(creds Credentials) Option {
	return func(c *Client) {
		c.creds = creds
	}
}

// WithRetryDelays overrides the retry backoff delays for idempotent non-auth GETs.
func WithRetryDelays(delays []time.Duration) Option {
	return func(c *Client) {
		cp := make([]time.Duration, len(delays))
		copy(cp, delays)
		c.RetryDelays = cp
	}
}

// WithRESTTimeout overrides the per-attempt timeout for REST requests.
func WithRESTTimeout(d time.Duration) Option {
	return func(c *Client) {
		if d > 0 {
			c.RESTTimeout = d
		}
	}
}

// WithBinaryTimeout overrides the per-attempt timeout for binary requests (snapshots).
func WithBinaryTimeout(d time.Duration) Option {
	return func(c *Client) {
		if d > 0 {
			c.BinaryTimeout = d
		}
	}
}

// WithLogger sets an optional structured logger (all outputs are redacted).
func WithLogger(logger Logger) Option {
	return func(c *Client) {
		c.Logger = logger
	}
}

// WithClock overrides the clock used for password auth timestamps (for deterministic tests).
func WithClock(fn func() time.Time) Option {
	return func(c *Client) {
		if fn != nil {
			c.nowFn = fn
		}
	}
}

// Client is a concurrency-safe 9.13.0 HTTP client for myhome.proptech.ru.
type Client struct {
	BaseURL       string
	HTTPClient    *http.Client
	RESTTimeout   time.Duration
	BinaryTimeout time.Duration
	RetryDelays   []time.Duration
	Logger        Logger

	creds Credentials
	nowFn func() time.Time
}

// NewClient creates a new Proptech HTTP client with production defaults.
func NewClient(opts ...Option) *Client {
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   DefaultConnectTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   DefaultConnectTimeout,
		ExpectContinueTimeout: 1 * time.Second,
	}

	retryDelays := make([]time.Duration, len(DefaultRetryDelays))
	copy(retryDelays, DefaultRetryDelays)

	c := &Client{
		BaseURL:       DefaultBaseURL,
		HTTPClient:    &http.Client{Transport: transport},
		RESTTimeout:   DefaultRESTTimeout,
		BinaryTimeout: DefaultBinaryTimeout,
		RetryDelays:   retryDelays,
		nowFn:         func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// WithCredentials returns a shallow copy of Client bound to creds, sharing the
// underlying HTTPClient, BaseURL, timeouts, retry schedule, and logger.
func (c *Client) WithCredentials(creds Credentials) *Client {
	cp := *c
	cp.creds = creds
	return &cp
}

// Credentials returns a copy of the client's bound Credentials.
func (c *Client) Credentials() Credentials {
	return c.creds
}

func (c *Client) now() time.Time {
	if c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now().UTC()
}

type placeIDContextKey struct{}

// ContextWithPlaceID attaches a placeID to ctx for stateless per-request User-Agent formatting.
func ContextWithPlaceID(ctx context.Context, placeID string) context.Context {
	return context.WithValue(ctx, placeIDContextKey{}, placeID)
}

func placeIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(placeIDContextKey{}).(string); ok {
		return v
	}
	return ""
}

func isPreAuthPath(endpoint string) bool {
	for _, prefix := range preAuthPathPrefixes {
		if strings.HasPrefix(endpoint, prefix) {
			return true
		}
	}
	return false
}

func isRetryableGet(method, endpoint string) bool {
	return method == http.MethodGet && !IsAuthPath(endpoint)
}

func isTransientStatus(status int) bool {
	return status == http.StatusBadGateway ||
		status == http.StatusServiceUnavailable ||
		status == http.StatusGatewayTimeout
}

// GenerateTraceparent generates a W3C traceparent header value:
// 00-<32 lowercase hex>-<16 lowercase hex>-01.
func GenerateTraceparent() string {
	var traceID [16]byte
	var parentID [8]byte
	_, _ = rand.Read(traceID[:])
	_, _ = rand.Read(parentID[:])

	if isAllZero(traceID[:]) {
		traceID[len(traceID)-1] = 1
	}
	if isAllZero(parentID[:]) {
		parentID[len(parentID)-1] = 1
	}
	return fmt.Sprintf("00-%x-%x-01", traceID, parentID)
}

func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func (c *Client) buildHeaders(method, endpoint string, hasBody bool, creds Credentials, placeID string) http.Header {
	h := make(http.Header)
	h.Set("Accept-Encoding", "gzip")
	h.Set("User-Agent", creds.UserAgent(placeID))
	h.Set("traceparent", GenerateTraceparent())
	if creds.OperatorID > 0 {
		h.Set("operator", FormatOperatorID(creds.OperatorID))
	}
	if (method == http.MethodPost || method == http.MethodDelete) && hasBody {
		h.Set("Content-Type", "application/json; charset=UTF-8")
	}
	if creds.AccessToken != "" && !isPreAuthPath(endpoint) {
		h.Set("Authorization", "Bearer "+creds.AccessToken)
	}
	return h
}

func (c *Client) logRequest(url, method string, headers http.Header, bodySize int) {
	if c.Logger == nil {
		return
	}
	var bodyMarker string
	switch {
	case IsAuthPath(url):
		bodyMarker = "<auth-path-redacted>"
	case bodySize > 0:
		bodyMarker = fmt.Sprintf("<%d bytes>", bodySize)
	default:
		bodyMarker = "<none>"
	}
	c.Logger.Debugf("Request %s %s headers=%v body=%s", method, RedactPath(url), RedactHeaders(headers), bodyMarker)
}

func (c *Client) logResponse(method, url string, resp *http.Response) {
	if c.Logger == nil {
		return
	}
	if IsAuthPath(url) {
		c.Logger.Debugf("Response %s %s [%d]", method, RedactPath(url), resp.StatusCode)
		return
	}
	cl := resp.Header.Get("Content-Length")
	if cl == "" {
		cl = "?"
	}
	c.Logger.Debugf("Response %s %s [%d] content-length=%s", method, url, resp.StatusCode, cl)
}

func (c *Client) debugf(format string, args ...any) {
	if c.Logger != nil {
		c.Logger.Debugf(format, args...)
	}
}

func (c *Client) warnf(format string, args ...any) {
	if c.Logger != nil {
		c.Logger.Warnf(format, args...)
	}
}

func (c *Client) httpClientForRequest(noRedirect bool) *http.Client {
	hc := c.HTTPClient
	if hc == nil {
		hc = http.DefaultClient
	}
	if !noRedirect {
		return hc
	}
	cloned := *hc
	cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &cloned
}

// Get sends a GET request to endpoint.
func (c *Client) Get(ctx context.Context, endpoint string, opts RequestOptions) (*Response, error) {
	return c.Do(ctx, http.MethodGet, endpoint, nil, opts)
}

// Post sends a POST request with an optional body (pass nil for empty body without Content-Type).
func (c *Client) Post(ctx context.Context, endpoint string, body []byte, opts RequestOptions) (*Response, error) {
	return c.Do(ctx, http.MethodPost, endpoint, body, opts)
}

// Delete sends a DELETE request with an optional body.
func (c *Client) Delete(ctx context.Context, endpoint string, body []byte, opts RequestOptions) (*Response, error) {
	return c.Do(ctx, http.MethodDelete, endpoint, body, opts)
}

// Do executes an HTTP request against BaseURL + endpoint with full 9.13.0 transport rules:
// W3C traceparent, gzip Accept-Encoding/decompression, pre-auth Bearer stripping,
// per-request timeouts, bounded ServicePipe WAF detection, and idempotent non-auth GET retries.
func (c *Client) Do(ctx context.Context, method, endpoint string, body []byte, opts RequestOptions) (*Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	creds := c.creds
	if opts.Credentials != nil {
		creds = *opts.Credentials
	}
	placeID := opts.PlaceID
	if placeID == "" {
		placeID = placeIDFromContext(ctx)
	}

	baseURL := strings.TrimRight(c.BaseURL, "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	fullURL := baseURL + endpoint

	timeout := c.RESTTimeout
	if opts.Binary {
		timeout = c.BinaryTimeout
	}
	if timeout <= 0 {
		if opts.Binary {
			timeout = DefaultBinaryTimeout
		} else {
			timeout = DefaultRESTTimeout
		}
	}

	maxRetries := 0
	if isRetryableGet(method, endpoint) {
		maxRetries = len(c.RetryDelays)
	}

	hc := c.httpClientForRequest(opts.NoRedirect)

	for attempt := 0; ; attempt++ {
		canRetry := attempt < maxRetries
		headers := c.buildHeaders(method, endpoint, body != nil, creds, placeID)
		for k, vals := range opts.Headers {
			if len(vals) == 0 {
				continue
			}
			cp := make([]string, len(vals))
			copy(cp, vals)
			headers[http.CanonicalHeaderKey(k)] = cp
		}
		c.logRequest(fullURL, method, headers, len(body))

		resp, retryReason, err := c.executeAttempt(ctx, hc, method, endpoint, fullURL, headers, body, timeout, opts.Binary, canRetry)
		if err == nil && retryReason == "" {
			return resp, nil
		}
		if retryReason != "" && canRetry {
			delay := c.RetryDelays[attempt]
			c.debugf("API GET retry %d/%d in %s (%s): %s", attempt+1, maxRetries, delay, retryReason, RedactPath(endpoint))
			if sleepErr := sleepWithContext(ctx, delay); sleepErr != nil {
				return nil, sleepErr
			}
			continue
		}
		return nil, err
	}
}

func (c *Client) executeAttempt(
	parentCtx context.Context,
	hc *http.Client,
	method, endpoint, fullURL string,
	headers http.Header,
	body []byte,
	timeout time.Duration,
	binary bool,
	canRetry bool,
) (*Response, string, error) {
	attemptCtx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}

	req, err := http.NewRequestWithContext(attemptCtx, method, fullURL, bodyReader)
	if err != nil {
		return nil, "", err
	}
	req.Header = headers

	httpResp, err := hc.Do(req)
	if err != nil {
		if parentCtx.Err() != nil {
			return nil, "", parentCtx.Err()
		}
		if canRetry {
			return nil, fmt.Sprintf("transport error: %T", err), err
		}
		return nil, "", err
	}
	defer func() {
		_ = httpResp.Body.Close()
	}()

	if !binary {
		c.logResponse(method, fullURL, httpResp)
	}

	reader, closeDecomp, err := wrapDecompression(httpResp)
	if err != nil {
		if parentCtx.Err() != nil {
			return nil, "", parentCtx.Err()
		}
		if canRetry {
			return nil, "gzip decode error", err
		}
		return nil, "", err
	}
	defer closeDecomp()

	contentType := httpResp.Header.Get("Content-Type")
	spCRID := httpResp.Header.Get("X-SP-CRID")

	var prefix []byte
	if shouldInspectForServicePipe(httpResp.StatusCode, contentType, spCRID) {
		var readErr error
		prefix, readErr = readBounded(reader, MaxBlockBodyBytes, true)
		if readErr == nil || len(prefix) > 0 {
			if matched, rawID := DetectServicePipe(httpResp.StatusCode, spCRID, string(prefix)); matched {
				spErr := NewServicePipeBlockError(httpResp.StatusCode, rawID)
				c.debugf("API request blocked by ServicePipe WAF: %s [%d] request_id=%s", RedactPath(endpoint), httpResp.StatusCode, spErr.RequestID)
				return nil, "", spErr
			}
		}
	}

	isOK := httpResp.StatusCode >= 200 && httpResp.StatusCode < 400
	if binary {
		isOK = httpResp.StatusCode >= 200 && httpResp.StatusCode < 300
	}

	if !isOK {
		if canRetry && isTransientStatus(httpResp.StatusCode) {
			return nil, fmt.Sprintf("HTTP %d", httpResp.StatusCode), nil
		}
		errBody := readErrorJSON(contentType, prefix, reader)
		c.debugf("API request failed: %s [%d]", RedactPath(endpoint), httpResp.StatusCode)
		return nil, "", buildOperatorResponseError(httpResp.StatusCode, method, endpoint, errBody)
	}

	maxBodyBytes := int64(16 << 20) // 16 MiB for JSON/REST responses
	if binary {
		maxBodyBytes = 32 << 20 // 32 MiB for binary snapshots
	}
	remaining := maxBodyBytes - int64(len(prefix))
	if remaining < 0 {
		remaining = 0
	}
	tail, err := io.ReadAll(io.LimitReader(reader, remaining+1))
	if err != nil {
		if parentCtx.Err() != nil {
			return nil, "", parentCtx.Err()
		}
		if canRetry {
			return nil, "payload read error", err
		}
		return nil, "", err
	}
	if int64(len(prefix))+int64(len(tail)) > maxBodyBytes {
		return nil, "", fmt.Errorf("proptech: response body exceeds %d bytes", maxBodyBytes)
	}

	fullBody := tail
	if len(prefix) > 0 {
		fullBody = make([]byte, len(prefix)+len(tail))
		copy(fullBody, prefix)
		copy(fullBody[len(prefix):], tail)
	}

	return &Response{
		StatusCode: httpResp.StatusCode,
		Header:     httpResp.Header.Clone(),
		Body:       fullBody,
	}, "", nil
}

func wrapDecompression(resp *http.Response) (io.Reader, func(), error) {
	if !strings.EqualFold(strings.TrimSpace(resp.Header.Get("Content-Encoding")), "gzip") {
		return resp.Body, func() {}, nil
	}
	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		return nil, func() {}, err
	}
	return gz, func() { _ = gz.Close() }, nil
}

func readErrorJSON(contentType string, prefix []byte, reader io.Reader) map[string]any {
	mimeType := parseMimeType(contentType)
	if mimeType != "application/json" && mimeType != "text/plain" && !strings.HasSuffix(mimeType, "+json") {
		return nil
	}
	raw := prefix
	if remaining := MaxBlockBodyBytes - len(raw); remaining > 0 {
		more, err := readBounded(reader, remaining, false)
		if err != nil && len(more) == 0 && len(raw) == 0 {
			return nil
		}
		if len(more) > 0 {
			combined := make([]byte, len(raw)+len(more))
			copy(combined, raw)
			copy(combined[len(raw):], more)
			raw = combined
		}
	}
	if len(raw) == 0 {
		return nil
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil || payload == nil {
		return nil
	}
	return payload
}

func buildOperatorResponseError(status int, method, endpoint string, errorBody map[string]any) *OperatorResponseError {
	pathOnly := endpoint
	if idx := strings.IndexByte(pathOnly, '?'); idx >= 0 {
		pathOnly = pathOnly[:idx]
	}
	return &OperatorResponseError{
		Status:    status,
		Method:    method,
		Endpoint:  RedactPath(pathOnly),
		ErrorBody: errorBody,
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			return nil
		}
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
