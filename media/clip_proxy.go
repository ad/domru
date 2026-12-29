package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ad/domru/proptech"
)

const (
	// DefaultPrepareBudget is the maximum total wait time for clip preparation
	// across mint ErrorCode 102 / HTTP 423 polling and incomplete-MP4 retries.
	DefaultPrepareBudget = 30 * time.Second

	// DefaultCacheTTL is how long completed MP4 clips remain cached in memory.
	DefaultCacheTTL = 10 * time.Minute

	// DefaultMaxClipBytes is the maximum size of a single cached clip (32 MiB).
	// Clips larger than MaxClipBytes are served without being stored in cache.
	DefaultMaxClipBytes int64 = 32 * 1024 * 1024

	// DefaultMaxCacheBytes is the maximum total memory budget for cached clips (128 MiB).
	DefaultMaxCacheBytes int64 = 128 * 1024 * 1024

	// DefaultMaxUpstreamBytes is the hard safety cap on reading a single upstream
	// clip response into memory so an unexpectedly huge stream cannot OOM the server.
	DefaultMaxUpstreamBytes int64 = 256 * 1024 * 1024

	// DefaultMaxConcurrentDownloads bounds simultaneous upstream clip fetches.
	DefaultMaxConcurrentDownloads = 2

	// DefaultUpstreamTimeout matches aiohttp ClientTimeout(total=120).
	DefaultUpstreamTimeout = 120 * time.Second
	// DefaultConnectTimeout matches aiohttp ClientTimeout(sock_connect=10).
	DefaultConnectTimeout = 10 * time.Second
	// DefaultResponseHeaderTimeout matches aiohttp ClientTimeout(sock_read=30)
	// for waiting on upstream storage response headers.
	DefaultResponseHeaderTimeout = 30 * time.Second

	errorCodePreparing = "102"

	isoBoxHeaderSize      = 8
	isoBoxLargeHeaderSize = 16
)

// DefaultPrepareBackoff matches the mobile app / reference clip_proxy.py
// escalating backoff sequence [1s, 2s, 3s, 4s].
var DefaultPrepareBackoff = []time.Duration{
	1 * time.Second,
	2 * time.Second,
	3 * time.Second,
	4 * time.Second,
}

// Sentinel errors returned by ClipProxy.GetClip and mapped by ClipProxy.ServeClip.
var (
	// ErrClipPreparing indicates the operator is still preparing the MP4 clip
	// after the prepare budget expired (mapped to HTTP 503 Service Unavailable).
	ErrClipPreparing = errors.New("recording is being prepared")

	// ErrClipUnavailable indicates the operator refused the clip with a
	// non-preparing business error (mapped to HTTP 404 Not Found).
	ErrClipUnavailable = errors.New("recording is not available")

	// ErrClipTooLarge indicates the upstream clip exceeded MaxUpstreamBytes
	// (mapped to HTTP 502 Bad Gateway).
	ErrClipTooLarge = errors.New("recording is too large to play")

	// ErrUpstreamUnavailable indicates a transport, HTTP status, or empty-body
	// failure while fetching the clip (mapped to HTTP 502 Bad Gateway).
	ErrUpstreamUnavailable = errors.New("archive is temporarily unavailable")
)

// Logger is an optional redacted logging hook. Implementations must never be
// passed signed download or stream URLs.
type Logger interface {
	Debugf(format string, args ...any)
	Warnf(format string, args ...any)
}

// MintFunc mints a signed operator MP4 download URL for an event.
type MintFunc func(ctx context.Context) (string, error)

// MintFromProptech builds a MintFunc backed by proptech.Client.QueryEventDownload.
func MintFromProptech(client *proptech.Client, creds proptech.Credentials, placeID, eventID string) MintFunc {
	return func(ctx context.Context) (string, error) {
		return client.QueryEventDownload(ctx, creds, placeID, eventID)
	}
}

// ClipProxyOptions configures a ClipProxy instance. Zero values use production defaults.
type ClipProxyOptions struct {
	HTTPClient             *http.Client
	PrepareBackoff         []time.Duration
	PrepareBudget          time.Duration
	CacheTTL               time.Duration
	MaxClipBytes           int64
	MaxCacheBytes          int64
	MaxUpstreamBytes       int64
	MaxConcurrentDownloads int
	Now                    func() time.Time
	Logger                 Logger
}

type clipKey struct {
	accountID string
	eventID   string
}

type cachedClip struct {
	data       []byte
	created    time.Time
	lastAccess time.Time
}

type keyLock struct {
	sem  chan struct{}
	refs int
}

// ClipProxy proxies operator MP4 event clips with single-mint enforcement,
// 423/ErrorCode-102 prepare polling, ISO-BMFF moov completeness validation,
// bounded in-memory caching, and full HTTP Range (200/206/416) support.
type ClipProxy struct {
	httpClient       *http.Client
	prepareBackoff   []time.Duration
	prepareBudget    time.Duration
	cacheTTL         time.Duration
	maxClipBytes     int64
	maxCacheBytes    int64
	maxUpstreamBytes int64
	downloadSem      chan struct{}
	now              func() time.Time
	logger           Logger

	mu         sync.Mutex
	cache      map[clipKey]*cachedClip
	cacheBytes int64
	locks      map[clipKey]*keyLock
}

// NewClipProxy constructs a ClipProxy with sane production defaults for any unset options.
func NewClipProxy(opts ClipProxyOptions) *ClipProxy {
	client := opts.HTTPClient
	if client == nil {
		client = newDefaultStorageClient()
	}

	backoff := opts.PrepareBackoff
	if len(backoff) == 0 {
		backoff = append([]time.Duration(nil), DefaultPrepareBackoff...)
	} else {
		backoff = append([]time.Duration(nil), backoff...)
	}

	budget := opts.PrepareBudget
	if budget <= 0 {
		budget = DefaultPrepareBudget
	}

	cacheTTL := opts.CacheTTL
	if cacheTTL <= 0 {
		cacheTTL = DefaultCacheTTL
	}

	maxClipBytes := opts.MaxClipBytes
	if maxClipBytes <= 0 {
		maxClipBytes = DefaultMaxClipBytes
	}

	maxCacheBytes := opts.MaxCacheBytes
	if maxCacheBytes <= 0 {
		maxCacheBytes = DefaultMaxCacheBytes
	}

	maxUpstreamBytes := opts.MaxUpstreamBytes
	if maxUpstreamBytes <= 0 {
		maxUpstreamBytes = DefaultMaxUpstreamBytes
		if maxCacheBytes > maxUpstreamBytes {
			maxUpstreamBytes = maxCacheBytes
		}
		if maxClipBytes > maxUpstreamBytes {
			maxUpstreamBytes = maxClipBytes
		}
	}

	maxConcurrent := opts.MaxConcurrentDownloads
	if maxConcurrent <= 0 {
		maxConcurrent = DefaultMaxConcurrentDownloads
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &ClipProxy{
		httpClient:       client,
		prepareBackoff:   backoff,
		prepareBudget:    budget,
		cacheTTL:         cacheTTL,
		maxClipBytes:     maxClipBytes,
		maxCacheBytes:    maxCacheBytes,
		maxUpstreamBytes: maxUpstreamBytes,
		downloadSem:      make(chan struct{}, maxConcurrent),
		now:              nowFn,
		logger:           opts.Logger,
		cache:            make(map[clipKey]*cachedClip),
		locks:            make(map[clipKey]*keyLock),
	}
}

func newDefaultStorageClient() *http.Client {
	return &http.Client{
		Timeout: DefaultUpstreamTimeout,
		Transport: &http.Transport{
			DialContext: (&net.Dialer{
				Timeout:   DefaultConnectTimeout,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ResponseHeaderTimeout: DefaultResponseHeaderTimeout,
			MaxIdleConns:          16,
			IdleConnTimeout:       60 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			// Never forward auth or Range headers to upstream storage hosts.
			req.Header.Del("Authorization")
			req.Header.Del("Range")
			return nil
		},
	}
}

// MP4Complete walks top-level ISO-BMFF boxes and returns true only when a
// complete top-level `moov` box is present in data.
//
// The operator occasionally clears HTTP 423 before finishing MP4 recording and
// serves an unfinished file (ftyp, free, mdat with size=0) without a moov index.
func MP4Complete(data []byte) bool {
	total := uint64(len(data))
	var offset uint64
	for offset+isoBoxHeaderSize <= total {
		size := uint64(binary.BigEndian.Uint32(data[offset : offset+4]))
		kind := data[offset+4 : offset+8]
		header := uint64(isoBoxHeaderSize)
		if size == 1 {
			header = isoBoxLargeHeaderSize
			if offset+header > total {
				return false
			}
			size = binary.BigEndian.Uint64(data[offset+8 : offset+16])
		} else if size == 0 {
			return bytes.Equal(kind, []byte("moov"))
		}
		if size < header || size > total-offset {
			return false
		}
		if bytes.Equal(kind, []byte("moov")) {
			return true
		}
		offset += size
	}
	return false
}

// GetClip returns the validated MP4 bytes for (accountID, eventID), serving from
// cache when fresh or minting once and polling upstream storage until ready.
func (p *ClipProxy) GetClip(ctx context.Context, accountID, eventID string, mint MintFunc) ([]byte, error) {
	if mint == nil {
		return nil, ErrUpstreamUnavailable
	}
	key := clipKey{accountID: accountID, eventID: eventID}

	if data, ok := p.cacheGet(key); ok {
		return data, nil
	}

	release, err := p.acquireKeyLock(ctx, key)
	if err != nil {
		return nil, err
	}
	defer release()

	if data, ok := p.cacheGet(key); ok {
		return data, nil
	}

	return p.download(ctx, key, mint)
}

// ServeClip fetches (or reads from cache) the MP4 clip for (accountID, eventID)
// and writes a Range-capable video/mp4 HTTP response (200, 206, or 416).
func (p *ClipProxy) ServeClip(w http.ResponseWriter, r *http.Request, accountID, eventID string, mint MintFunc) {
	data, err := p.GetClip(r.Context(), accountID, eventID, mint)
	if err != nil {
		switch {
		case errors.Is(err, ErrClipPreparing):
			writeJSONError(w, http.StatusServiceUnavailable, "Recording is being prepared, try again shortly")
		case errors.Is(err, ErrClipUnavailable):
			writeJSONError(w, http.StatusNotFound, "Recording is not available")
		case errors.Is(err, ErrClipTooLarge):
			writeJSONError(w, http.StatusBadGateway, "Recording is too large to play")
		case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
			if r.Context().Err() != nil {
				return
			}
			writeJSONError(w, http.StatusBadGateway, "Archive is temporarily unavailable")
		default:
			writeJSONError(w, http.StatusBadGateway, "Archive is temporarily unavailable")
		}
		return
	}

	serveBytesWithRange(w, r, data)
}

// ReleaseAccount evicts all cached clips belonging to accountID without waiting for TTL.
func (p *ClipProxy) ReleaseAccount(accountID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, entry := range p.cache {
		if k.accountID == accountID {
			p.cacheBytes -= int64(len(entry.data))
			delete(p.cache, k)
		}
	}
	if p.cacheBytes < 0 {
		p.cacheBytes = 0
	}
}

// CacheStats returns the number of currently live (non-expired) cached clips and total cached bytes.
func (p *ClipProxy) CacheStats() (entries int, totalBytes int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.purgeExpiredLocked(p.now())
	return len(p.cache), p.cacheBytes
}

func (p *ClipProxy) download(ctx context.Context, key clipKey, mint MintFunc) ([]byte, error) {
	deadline := p.now().Add(p.prepareBudget)

	// Mint ONCE: repeated minting restarts preparation on the operator side.
	sourceURL, err := p.mintClipURL(ctx, key.eventID, mint, deadline)
	if err != nil {
		return nil, err
	}

	// Acquire bounded download semaphore before fetching from storage.
	select {
	case p.downloadSem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-p.downloadSem }()

	// sourceURL is a signed operator link and must NEVER be logged or returned in errors.
	data, err := p.fetchUpstreamClip(ctx, sourceURL, key.eventID, deadline)
	if err != nil {
		return nil, err
	}

	p.cachePut(key, data)
	return data, nil
}

func (p *ClipProxy) mintClipURL(ctx context.Context, eventID string, mint MintFunc, deadline time.Time) (string, error) {
	attempt := 0
	for {
		sourceURL, err := mint(ctx)
		if err == nil {
			if strings.TrimSpace(sourceURL) == "" {
				p.warnf("clip proxy: mint returned empty url for event_id=%s", eventID)
				return "", ErrClipUnavailable
			}
			return sourceURL, nil
		}

		if isPreparingMintError(err) {
			if err := p.sleepBeforeRetry(ctx, attempt, deadline); err != nil {
				return "", err
			}
			attempt++
			continue
		}

		if ctx.Err() != nil {
			return "", ctx.Err()
		}

		var dlErr *proptech.ForpostDownloadError
		if errors.As(err, &dlErr) {
			p.warnf("clip proxy: operator refused clip event_id=%s (%s)", eventID, dlErr.Error())
			return "", ErrClipUnavailable
		}

		p.debugf("clip proxy: mint failed for event_id=%s (%T)", eventID, err)
		return "", ErrUpstreamUnavailable
	}
}

func (p *ClipProxy) fetchUpstreamClip(ctx context.Context, sourceURL, eventID string, deadline time.Time) ([]byte, error) {
	attempt := 0
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceURL, nil)
		if err != nil {
			p.debugf("clip proxy: invalid upstream request for event_id=%s", eventID)
			return nil, ErrUpstreamUnavailable
		}
		// Explicitly guarantee no Authorization or Range headers are sent upstream.
		req.Header.Del("Authorization")
		req.Header.Del("Range")

		resp, err := p.httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// Never log err directly because *url.Error includes the signed sourceURL.
			p.debugf("clip proxy: upstream fetch failed for event_id=%s (%T)", eventID, err)
			return nil, ErrUpstreamUnavailable
		}

		if resp.StatusCode == http.StatusLocked {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			p.debugf("clip proxy: storage preparing (423) event_id=%s — waiting", eventID)
		} else if resp.StatusCode != http.StatusOK {
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if hasPreparingErrorCode(snippet) {
				p.debugf("clip proxy: storage preparing (errorCode 102) event_id=%s — waiting", eventID)
			} else {
				p.debugf("clip proxy: upstream rejected event_id=%s (status=%d)", eventID, resp.StatusCode)
				return nil, ErrUpstreamUnavailable
			}
		} else {
			if resp.ContentLength > p.maxUpstreamBytes {
				_ = resp.Body.Close()
				p.debugf("clip proxy: refused oversized event_id=%s (%d bytes)", eventID, resp.ContentLength)
				return nil, ErrClipTooLarge
			}
			data, readErr := p.readBoundedBody(resp.Body)
			_ = resp.Body.Close()
			if readErr != nil {
				if errors.Is(readErr, ErrClipTooLarge) {
					p.debugf("clip proxy: aborted oversized event_id=%s", eventID)
					return nil, ErrClipTooLarge
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				p.debugf("clip proxy: read failed for event_id=%s (%T)", eventID, readErr)
				return nil, ErrUpstreamUnavailable
			}
			if len(data) == 0 {
				p.debugf("clip proxy: empty body for event_id=%s", eventID)
				return nil, ErrUpstreamUnavailable
			}
			if MP4Complete(data) {
				p.debugf("clip proxy: fetched complete clip event_id=%s (%d bytes)", eventID, len(data))
				return data, nil
			}
			p.debugf("clip proxy: unfinished mp4 for event_id=%s (%d bytes) — waiting", eventID, len(data))
		}

		if err := p.sleepBeforeRetry(ctx, attempt, deadline); err != nil {
			return nil, err
		}
		attempt++
	}
}

func (p *ClipProxy) readBoundedBody(r io.Reader) ([]byte, error) {
	limited := io.LimitReader(r, p.maxUpstreamBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > p.maxUpstreamBytes {
		return nil, ErrClipTooLarge
	}
	return data, nil
}

func (p *ClipProxy) prepareDelay(attempt int) time.Duration {
	idx := attempt
	if idx >= len(p.prepareBackoff) {
		idx = len(p.prepareBackoff) - 1
	}
	return p.prepareBackoff[idx]
}

func (p *ClipProxy) sleepBeforeRetry(ctx context.Context, attempt int, deadline time.Time) error {
	now := p.now()
	if !now.Before(deadline) {
		return ErrClipPreparing
	}
	delay := p.prepareDelay(attempt)
	remaining := deadline.Sub(now)
	if delay > remaining {
		delay = remaining
	}
	if delay <= 0 {
		return ErrClipPreparing
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (p *ClipProxy) acquireKeyLock(ctx context.Context, key clipKey) (func(), error) {
	p.mu.Lock()
	kl := p.locks[key]
	if kl == nil {
		kl = &keyLock{sem: make(chan struct{}, 1)}
		p.locks[key] = kl
	}
	kl.refs++
	p.mu.Unlock()

	select {
	case kl.sem <- struct{}{}:
		return func() {
			<-kl.sem
			p.releaseKeyRef(key, kl)
		}, nil
	case <-ctx.Done():
		p.releaseKeyRef(key, kl)
		return nil, ctx.Err()
	}
}

func (p *ClipProxy) releaseKeyRef(key clipKey, kl *keyLock) {
	p.mu.Lock()
	kl.refs--
	if kl.refs == 0 && p.locks[key] == kl {
		delete(p.locks, key)
	}
	p.mu.Unlock()
}

func (p *ClipProxy) cacheGet(key clipKey) ([]byte, bool) {
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.cache[key]
	if !ok {
		return nil, false
	}
	if now.Sub(entry.created) > p.cacheTTL {
		p.cacheBytes -= int64(len(entry.data))
		if p.cacheBytes < 0 {
			p.cacheBytes = 0
		}
		delete(p.cache, key)
		return nil, false
	}
	entry.lastAccess = now
	return entry.data, true
}

func (p *ClipProxy) cachePut(key clipKey, data []byte) {
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()

	p.purgeExpiredLocked(now)

	size := int64(len(data))
	// Clips larger than maxClipBytes (or maxCacheBytes) are served without caching.
	if size > p.maxClipBytes || size > p.maxCacheBytes {
		return
	}

	if existing, ok := p.cache[key]; ok {
		p.cacheBytes -= int64(len(existing.data))
		delete(p.cache, key)
	}

	p.cache[key] = &cachedClip{
		data:       data,
		created:    now,
		lastAccess: now,
	}
	p.cacheBytes += size

	// Evict least-recently-used entries until within maxCacheBytes.
	for p.cacheBytes > p.maxCacheBytes && len(p.cache) > 1 {
		var oldestKey clipKey
		var oldestTime time.Time
		first := true
		for k, item := range p.cache {
			if k == key {
				continue
			}
			if first || item.lastAccess.Before(oldestTime) {
				oldestKey = k
				oldestTime = item.lastAccess
				first = false
			}
		}
		if first {
			break
		}
		evicted := p.cache[oldestKey]
		p.cacheBytes -= int64(len(evicted.data))
		delete(p.cache, oldestKey)
	}
}

func (p *ClipProxy) purgeExpiredLocked(now time.Time) {
	for k, item := range p.cache {
		if now.Sub(item.created) > p.cacheTTL {
			p.cacheBytes -= int64(len(item.data))
			delete(p.cache, k)
		}
	}
	if p.cacheBytes < 0 {
		p.cacheBytes = 0
	}
}

func (p *ClipProxy) debugf(format string, args ...any) {
	if p.logger != nil {
		p.logger.Debugf(format, args...)
	}
}

func (p *ClipProxy) warnf(format string, args ...any) {
	if p.logger != nil {
		p.logger.Warnf(format, args...)
	}
}

func isPreparingMintError(err error) bool {
	var dlErr *proptech.ForpostDownloadError
	if errors.As(err, &dlErr) {
		if dlErr.ErrorCode == errorCodePreparing || dlErr.Status == http.StatusLocked {
			return true
		}
	}
	return proptech.ErrorStatus(err) == http.StatusLocked
}

func hasPreparingErrorCode(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return false
	}
	for _, field := range []string{"errorCode", "ErrorCode"} {
		raw, ok := payload[field]
		if !ok {
			continue
		}
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
			continue
		}
		if raw[0] == '"' {
			var s string
			if err := json.Unmarshal(raw, &s); err == nil && strings.TrimSpace(s) == errorCodePreparing {
				return true
			}
			continue
		}
		var n json.Number
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&n); err == nil && n.String() == errorCodePreparing {
			return true
		}
	}
	return false
}

type rangeStatus int

const (
	rangeOK rangeStatus = iota
	rangeIgnore
	rangeUnsatisfiable
)

// parseByteRange parses a single RFC 9110 §14.2 byte-range header.
// Syntactically invalid or multi-range headers are ignored (serving 200 OK);
// syntactically valid but out-of-bounds ranges return rangeUnsatisfiable (416).
func parseByteRange(header string, total int64) (start, end int64, status rangeStatus) {
	spec := strings.TrimSpace(header)
	unit, rest, ok := strings.Cut(spec, "=")
	if !ok || strings.ToLower(strings.TrimSpace(unit)) != "bytes" || strings.Contains(rest, ",") {
		return 0, 0, rangeIgnore
	}
	first, last, hasDash := strings.Cut(strings.TrimSpace(rest), "-")
	if !hasDash {
		return 0, 0, rangeIgnore
	}
	first = strings.TrimSpace(first)
	last = strings.TrimSpace(last)
	if first == "" {
		if last == "" || !isASCIIDigits(last) {
			return 0, 0, rangeIgnore
		}
		suffix, err := strconv.ParseInt(last, 10, 64)
		if err != nil {
			return 0, 0, rangeIgnore
		}
		if suffix <= 0 || total <= 0 {
			return 0, 0, rangeUnsatisfiable
		}
		if suffix >= total {
			return 0, total - 1, rangeOK
		}
		return total - suffix, total - 1, rangeOK
	}
	if !isASCIIDigits(first) {
		return 0, 0, rangeIgnore
	}
	s, err := strconv.ParseInt(first, 10, 64)
	if err != nil {
		return 0, 0, rangeIgnore
	}
	var e int64
	if last == "" {
		e = total - 1
	} else {
		if !isASCIIDigits(last) {
			return 0, 0, rangeIgnore
		}
		e, err = strconv.ParseInt(last, 10, 64)
		if err != nil {
			return 0, 0, rangeIgnore
		}
	}
	if total <= 0 || s > e || s >= total {
		return 0, 0, rangeUnsatisfiable
	}
	if e >= total {
		e = total - 1
	}
	return s, e, rangeOK
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func serveBytesWithRange(w http.ResponseWriter, r *http.Request, data []byte) {
	total := int64(len(data))
	start, end := int64(0), total-1
	status := http.StatusOK

	if rangeHeader := r.Header.Get("Range"); rangeHeader != "" {
		rs, re, rstat := parseByteRange(rangeHeader, total)
		switch rstat {
		case rangeUnsatisfiable:
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", total))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		case rangeOK:
			start, end = rs, re
			status = http.StatusPartialContent
		case rangeIgnore:
			// Per RFC 9110 §14.2, ignore invalid/unsupported Range headers and serve 200 OK.
		}
	}

	var body []byte
	if total > 0 {
		body = data[start : end+1]
	}

	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("Cache-Control", "private, no-store")
	if status == http.StatusPartialContent {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
	}
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}
