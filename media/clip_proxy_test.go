package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ad/domru/proptech"
)

// makeBox builds an ISO-BMFF top-level box with 32-bit size.
func makeBox(kind string, payload []byte) []byte {
	size := uint32(8 + len(payload))
	buf := make([]byte, size)
	binary.BigEndian.PutUint32(buf[0:4], size)
	copy(buf[4:8], kind[:4])
	copy(buf[8:], payload)
	return buf
}

// makeLargeBox builds an ISO-BMFF top-level box with 64-bit extended size (size == 1).
func makeLargeBox(kind string, payload []byte) []byte {
	size := uint64(16 + len(payload))
	buf := make([]byte, size)
	binary.BigEndian.PutUint32(buf[0:4], 1)
	copy(buf[4:8], kind[:4])
	binary.BigEndian.PutUint64(buf[8:16], size)
	copy(buf[16:], payload)
	return buf
}

// makeZeroSizeBox builds an ISO-BMFF box with size == 0 (extends to EOF).
func makeZeroSizeBox(kind string, payload []byte) []byte {
	buf := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(buf[0:4], 0)
	copy(buf[4:8], kind[:4])
	copy(buf[8:], payload)
	return buf
}

// makeCompleteMP4 builds a minimal valid MP4 with ftyp + mdat (of payloadLen) + moov.
func makeCompleteMP4(payloadLen int) []byte {
	ftyp := makeBox("ftyp", []byte("isom\x00\x00\x02\x00"))
	mdatPayload := make([]byte, payloadLen)
	for i := range mdatPayload {
		mdatPayload[i] = byte(i % 251)
	}
	mdat := makeBox("mdat", mdatPayload)
	moov := makeBox("moov", []byte("mvhd_placeholder"))
	out := make([]byte, 0, len(ftyp)+len(mdat)+len(moov))
	out = append(out, ftyp...)
	out = append(out, mdat...)
	out = append(out, moov...)
	return out
}

// makeIncompleteMP4 simulates an operator file where 423 was cleared before moov was written.
func makeIncompleteMP4() []byte {
	ftyp := makeBox("ftyp", []byte("isom\x00\x00\x02\x00"))
	free := makeBox("free", []byte{0, 0, 0, 0})
	mdat := makeZeroSizeBox("mdat", []byte("growing-video-data"))
	out := make([]byte, 0, len(ftyp)+len(free)+len(mdat))
	out = append(out, ftyp...)
	out = append(out, free...)
	out = append(out, mdat...)
	return out
}

type captureLogger struct {
	mu   sync.Mutex
	logs []string
}

func (l *captureLogger) Debugf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.logs = append(l.logs, fmt.Sprintf(format, args...))
}

func (l *captureLogger) Warnf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.logs = append(l.logs, fmt.Sprintf(format, args...))
}

func (l *captureLogger) allText() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.logs, "\n")
}

func TestMP4Complete(t *testing.T) {
	complete64 := append(makeBox("ftyp", []byte("isom")), makeLargeBox("mdat", []byte("abc"))...)
	complete64 = append(complete64, makeLargeBox("moov", []byte("xyz"))...)

	moovEOF := append(makeBox("ftyp", []byte("isom")), makeZeroSizeBox("moov", []byte("tail"))...)

	truncatedMoov := makeCompleteMP4(16)
	truncatedMoov = truncatedMoov[:len(truncatedMoov)-4]

	badSmallSize := make([]byte, 16)
	binary.BigEndian.PutUint32(badSmallSize[0:4], 4) // < 8
	copy(badSmallSize[4:8], "ftyp")

	truncLargeHeader := append(makeBox("ftyp", []byte("isom")), []byte{0, 0, 0, 1, 'm', 'o', 'o', 'v', 0, 0}...)

	overflowLarge := make([]byte, 16)
	binary.BigEndian.PutUint32(overflowLarge[0:4], 1)
	copy(overflowLarge[4:8], "moov")
	binary.BigEndian.PutUint64(overflowLarge[8:16], math.MaxUint64)

	smallLarge := make([]byte, 16)
	binary.BigEndian.PutUint32(smallLarge[0:4], 1)
	copy(smallLarge[4:8], "moov")
	binary.BigEndian.PutUint64(smallLarge[8:16], 12) // < 16

	tests := []struct {
		name string
		data []byte
		want bool
	}{
		{name: "empty", data: nil, want: false},
		{name: "too short", data: []byte("1234567"), want: false},
		{name: "complete standard", data: makeCompleteMP4(32), want: true},
		{name: "complete 64-bit boxes", data: complete64, want: true},
		{name: "moov size=0 to EOF", data: moovEOF, want: true},
		{name: "incomplete mdat size=0 no moov", data: makeIncompleteMP4(), want: false},
		{name: "truncated moov", data: truncatedMoov, want: false},
		{name: "invalid box size < 8", data: badSmallSize, want: false},
		{name: "truncated 64-bit header", data: truncLargeHeader, want: false},
		{name: "overflow 64-bit size", data: overflowLarge, want: false},
		{name: "invalid 64-bit size < 16", data: smallLarge, want: false},
		{name: "plain json error", data: []byte(`{"ErrorCode":102}`), want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := MP4Complete(tc.data); got != tc.want {
				t.Fatalf("MP4Complete(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestClipProxy_SingleMintAcross423AndIncompleteMP4AndConcurrentCallers(t *testing.T) {
	validMP4 := makeCompleteMP4(128)
	incompleteMP4 := makeIncompleteMP4()

	var mintCalls atomic.Int32
	var storageCalls atomic.Int32
	var sawAuthHeader atomic.Bool
	var sawRangeHeader atomic.Bool

	const secretToken = "SUPER_SECRET_SIGNED_TOKEN_XYZ"
	storageClient := newHandlerClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			sawAuthHeader.Store(true)
		}
		if r.Header.Get("Range") != "" {
			sawRangeHeader.Store(true)
		}
		n := storageCalls.Add(1)
		switch n {
		case 1:
			w.WriteHeader(http.StatusLocked) // 423
		case 2:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ErrorCode": 102}`))
		case 3:
			// Operator prematurely cleared 423 and returned incomplete MP4 (no moov)
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(incompleteMP4)
		default:
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", `attachment; filename="clip.mp4"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(validMP4)
		}
	}))

	signedURL := "https://storage.example.test/clip.mp4?sig=" + secretToken
	logger := &captureLogger{}

	proxy := NewClipProxy(ClipProxyOptions{
		HTTPClient:     storageClient,
		PrepareBackoff: []time.Duration{5 * time.Millisecond, 5 * time.Millisecond},
		PrepareBudget:  2 * time.Second,
		Logger:         logger,
	})

	mint := func(ctx context.Context) (string, error) {
		mintCalls.Add(1)
		return signedURL, nil
	}

	// Launch 5 concurrent HTTP requests for the same (accountID, eventID),
	// sending Authorization and Range headers from clients to ensure neither leaks upstream.
	const callers = 5
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/v2/events/ev1/download", nil)
			req.Header.Set("Authorization", "Bearer client-secret")
			if idx%2 == 1 {
				req.Header.Set("Range", "bytes=0-15")
			}
			rec := httptest.NewRecorder()
			proxy.ServeClip(rec, req, "acc-1", "ev1", mint)

			if idx%2 == 1 {
				if rec.Code != http.StatusPartialContent {
					errs <- fmt.Errorf("caller %d: status=%d want 206", idx, rec.Code)
					return
				}
				if !bytes.Equal(rec.Body.Bytes(), validMP4[:16]) {
					errs <- fmt.Errorf("caller %d: range body mismatch", idx)
					return
				}
			} else {
				if rec.Code != http.StatusOK {
					errs <- fmt.Errorf("caller %d: status=%d want 200", idx, rec.Code)
					return
				}
				if !bytes.Equal(rec.Body.Bytes(), validMP4) {
					errs <- fmt.Errorf("caller %d: full body mismatch", idx)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	if got := mintCalls.Load(); got != 1 {
		t.Fatalf("mintCalls = %d, want 1 (single-mint enforcement)", got)
	}
	if got := storageCalls.Load(); got != 4 {
		t.Fatalf("storageCalls = %d, want 4 (423 + ErrorCode 102 + incomplete MP4 + complete MP4)", got)
	}
	if sawAuthHeader.Load() {
		t.Fatal("upstream storage received Authorization header")
	}
	if sawRangeHeader.Load() {
		t.Fatal("upstream storage received Range header")
	}
	if strings.Contains(logger.allText(), secretToken) {
		t.Fatalf("signed URL secret leaked in logs: %s", logger.allText())
	}
}

func TestClipProxy_MintErrorCode102ThenSingleStoragePoll(t *testing.T) {
	validMP4 := makeCompleteMP4(64)
	var mintCalls atomic.Int32
	var storageCalls atomic.Int32

	const baseURL = "https://api.example.test"
	mockClient := newHandlerClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/rest/v1/forpost/events/"):
			n := mintCalls.Add(1)
			if n == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusLocked)
				_, _ = w.Write([]byte(`{"errorCode":"102"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"data":%q}`, baseURL+"/storage/clip.mp4?token=TOPSECRET")
		case r.URL.Path == "/storage/clip.mp4":
			n := storageCalls.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusLocked)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(validMP4)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	ptClient := proptech.NewClient(
		proptech.WithBaseURL(baseURL),
		proptech.WithHTTPClient(mockClient),
		proptech.WithRetryDelays([]time.Duration{time.Millisecond}),
	)
	creds := proptech.Credentials{AccessToken: "tok", AccountID: "1", OperatorID: 1, UUID: "u1"}

	proxy := NewClipProxy(ClipProxyOptions{
		HTTPClient:     mockClient,
		PrepareBackoff: []time.Duration{5 * time.Millisecond},
		PrepareBudget:  time.Second,
	})

	req := httptest.NewRequest(http.MethodGet, "/v2/events/777/download", nil)
	rec := httptest.NewRecorder()
	proxy.ServeClip(rec, req, "acc-1", "777", MintFromProptech(ptClient, creds, "10", "777"))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), validMP4) {
		t.Fatal("returned MP4 bytes mismatch")
	}
	if mintCalls.Load() != 2 {
		t.Fatalf("mintCalls = %d, want 2 (1x 423/102 + 1x minted url, no re-mint on storage 423)", mintCalls.Load())
	}
	if storageCalls.Load() != 2 {
		t.Fatalf("storageCalls = %d, want 2", storageCalls.Load())
	}
}

func TestClipProxy_BudgetExhaustionReturns503(t *testing.T) {
	var mintCalls atomic.Int32
	var storageCalls atomic.Int32

	storageClient := newHandlerClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		storageCalls.Add(1)
		w.WriteHeader(http.StatusLocked)
	}))

	proxy := NewClipProxy(ClipProxyOptions{
		HTTPClient:     storageClient,
		PrepareBackoff: []time.Duration{10 * time.Millisecond, 10 * time.Millisecond},
		PrepareBudget:  35 * time.Millisecond,
	})

	mint := func(ctx context.Context) (string, error) {
		mintCalls.Add(1)
		return "https://storage.example.test/always-423.mp4", nil
	}

	req := httptest.NewRequest(http.MethodGet, "/v2/events/slow/download", nil)
	rec := httptest.NewRecorder()
	proxy.ServeClip(rec, req, "acc-1", "slow", mint)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%s", rec.Code, rec.Body.String())
	}
	if mintCalls.Load() != 1 {
		t.Fatalf("mintCalls = %d, want 1", mintCalls.Load())
	}
	if storageCalls.Load() < 2 {
		t.Fatalf("expected multiple storage polls before budget expiry, got %d", storageCalls.Load())
	}

	// Also verify typed ErrClipPreparing from GetClip directly.
	_, err := proxy.GetClip(context.Background(), "acc-1", "slow", mint)
	if !errors.Is(err, ErrClipPreparing) {
		t.Fatalf("GetClip err = %v, want ErrClipPreparing", err)
	}
}

func TestClipProxy_OperatorNon102ErrorReturns404(t *testing.T) {
	proxy := NewClipProxy(ClipProxyOptions{
		PrepareBackoff: []time.Duration{5 * time.Millisecond},
		PrepareBudget:  50 * time.Millisecond,
	})

	mint := func(ctx context.Context) (string, error) {
		return "", &proptech.ForpostDownloadError{ErrorCode: "11005", Status: http.StatusInternalServerError}
	}

	req := httptest.NewRequest(http.MethodGet, "/v2/events/gone/download", nil)
	rec := httptest.NewRecorder()
	proxy.ServeClip(rec, req, "acc-1", "gone", mint)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}
}

func TestClipProxy_ByteRangeSlicing(t *testing.T) {
	validMP4 := makeCompleteMP4(100)
	total := len(validMP4)

	storageClient := newHandlerClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(validMP4)
	}))

	proxy := NewClipProxy(ClipProxyOptions{HTTPClient: storageClient})
	mint := func(ctx context.Context) (string, error) {
		return "https://storage.example.test/clip.mp4", nil
	}

	cases := []struct {
		name             string
		method           string
		rangeHeader      string
		wantStatus       int
		wantContentRange string
		wantBody         []byte
		wantLength       int
	}{
		{
			name:        "full 200",
			method:      http.MethodGet,
			rangeHeader: "",
			wantStatus:  http.StatusOK,
			wantBody:    validMP4,
			wantLength:  total,
		},
		{
			name:        "HEAD full 200",
			method:      http.MethodHead,
			rangeHeader: "",
			wantStatus:  http.StatusOK,
			wantBody:    nil,
			wantLength:  total,
		},
		{
			name:             "prefix range 0-9",
			method:           http.MethodGet,
			rangeHeader:      "bytes=0-9",
			wantStatus:       http.StatusPartialContent,
			wantContentRange: fmt.Sprintf("bytes 0-9/%d", total),
			wantBody:         validMP4[0:10],
			wantLength:       10,
		},
		{
			name:             "middle range 10-29",
			method:           http.MethodGet,
			rangeHeader:      "bytes=10-29",
			wantStatus:       http.StatusPartialContent,
			wantContentRange: fmt.Sprintf("bytes 10-29/%d", total),
			wantBody:         validMP4[10:30],
			wantLength:       20,
		},
		{
			name:             "open-ended range start-",
			method:           http.MethodGet,
			rangeHeader:      fmt.Sprintf("bytes=%d-", total-15),
			wantStatus:       http.StatusPartialContent,
			wantContentRange: fmt.Sprintf("bytes %d-%d/%d", total-15, total-1, total),
			wantBody:         validMP4[total-15:],
			wantLength:       15,
		},
		{
			name:             "suffix range -12",
			method:           http.MethodGet,
			rangeHeader:      "bytes=-12",
			wantStatus:       http.StatusPartialContent,
			wantContentRange: fmt.Sprintf("bytes %d-%d/%d", total-12, total-1, total),
			wantBody:         validMP4[total-12:],
			wantLength:       12,
		},
		{
			name:             "clamped end past EOF",
			method:           http.MethodGet,
			rangeHeader:      fmt.Sprintf("bytes=%d-999999", total-5),
			wantStatus:       http.StatusPartialContent,
			wantContentRange: fmt.Sprintf("bytes %d-%d/%d", total-5, total-1, total),
			wantBody:         validMP4[total-5:],
			wantLength:       5,
		},
		{
			name:             "unsatisfiable start >= total",
			method:           http.MethodGet,
			rangeHeader:      fmt.Sprintf("bytes=%d-", total),
			wantStatus:       http.StatusRequestedRangeNotSatisfiable,
			wantContentRange: fmt.Sprintf("bytes */%d", total),
		},
		{
			name:             "unsatisfiable start > end",
			method:           http.MethodGet,
			rangeHeader:      "bytes=20-10",
			wantStatus:       http.StatusRequestedRangeNotSatisfiable,
			wantContentRange: fmt.Sprintf("bytes */%d", total),
		},
		{
			name:             "unsatisfiable zero suffix",
			method:           http.MethodGet,
			rangeHeader:      "bytes=-0",
			wantStatus:       http.StatusRequestedRangeNotSatisfiable,
			wantContentRange: fmt.Sprintf("bytes */%d", total),
		},
		{
			name:        "invalid syntax ignored -> 200",
			method:      http.MethodGet,
			rangeHeader: "bytes=abc-def",
			wantStatus:  http.StatusOK,
			wantBody:    validMP4,
			wantLength:  total,
		},
		{
			name:        "multi-range ignored -> 200",
			method:      http.MethodGet,
			rangeHeader: "bytes=0-5, 10-15",
			wantStatus:  http.StatusOK,
			wantBody:    validMP4,
			wantLength:  total,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/v2/events/e1/download", nil)
			if tc.rangeHeader != "" {
				req.Header.Set("Range", tc.rangeHeader)
			}
			rec := httptest.NewRecorder()
			proxy.ServeClip(rec, req, "acc-1", "e1", mint)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if got := rec.Header().Get("Accept-Ranges"); got != "bytes" {
				t.Fatalf("Accept-Ranges = %q, want bytes", got)
			}
			if tc.wantContentRange != "" {
				if got := rec.Header().Get("Content-Range"); got != tc.wantContentRange {
					t.Fatalf("Content-Range = %q, want %q", got, tc.wantContentRange)
				}
			}
			if tc.wantStatus != http.StatusRequestedRangeNotSatisfiable {
				if got := rec.Header().Get("Content-Type"); got != "video/mp4" {
					t.Fatalf("Content-Type = %q, want video/mp4", got)
				}
				if got := rec.Header().Get("Content-Length"); got != fmt.Sprintf("%d", tc.wantLength) {
					t.Fatalf("Content-Length = %q, want %d", got, tc.wantLength)
				}
				if !bytes.Equal(rec.Body.Bytes(), tc.wantBody) {
					t.Fatalf("body len=%d mismatch want len=%d", rec.Body.Len(), len(tc.wantBody))
				}
			}
		})
	}
}

func TestClipProxy_CacheTTLEvictionAndOversizeNonCaching(t *testing.T) {
	smallClip := makeCompleteMP4(64)   // ~112 bytes
	oversizeClip := makeCompleteMP4(300) // ~348 bytes

	var mu sync.Mutex
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	var fetchCounts sync.Map
	storageClient := newHandlerClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/")
		val, _ := fetchCounts.LoadOrStore(id, new(atomic.Int32))
		val.(*atomic.Int32).Add(1)

		w.WriteHeader(http.StatusOK)
		if id == "huge" {
			_, _ = w.Write(oversizeClip)
		} else {
			_, _ = w.Write(smallClip)
		}
	}))

	maxClip := int64(len(smallClip) + 10)
	maxCache := int64(len(smallClip) * 2) // holds at most 2 small clips

	proxy := NewClipProxy(ClipProxyOptions{
		HTTPClient:    storageClient,
		CacheTTL:      10 * time.Minute,
		MaxClipBytes:  maxClip,
		MaxCacheBytes: maxCache,
		Now:           nowFn,
	})

	mintFor := func(id string) MintFunc {
		return func(ctx context.Context) (string, error) {
			return "https://storage.example.test/" + id, nil
		}
	}
	getCount := func(id string) int32 {
		val, ok := fetchCounts.Load(id)
		if !ok {
			return 0
		}
		return val.(*atomic.Int32).Load()
	}

	// 1. Oversize clip (> maxClipBytes) is served cleanly but NOT cached.
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/download", nil)
		proxy.ServeClip(rec, req, "acc-1", "huge", mintFor("huge"))
		if rec.Code != http.StatusOK {
			t.Fatalf("oversize call %d: status=%d want 200", i, rec.Code)
		}
		if !bytes.Equal(rec.Body.Bytes(), oversizeClip) {
			t.Fatalf("oversize call %d: body mismatch", i)
		}
	}
	if getCount("huge") != 2 {
		t.Fatalf("oversize clip fetch count = %d, want 2 (must not be cached)", getCount("huge"))
	}
	if entries, _ := proxy.CacheStats(); entries != 0 {
		t.Fatalf("cache entries = %d, want 0 after oversize clip", entries)
	}

	// 2. Cache evicts least-recently-used entry when exceeding maxCacheBytes.
	if _, err := proxy.GetClip(context.Background(), "acc-1", "c1", mintFor("c1")); err != nil {
		t.Fatal(err)
	}
	advance(1 * time.Second)
	if _, err := proxy.GetClip(context.Background(), "acc-1", "c2", mintFor("c2")); err != nil {
		t.Fatal(err)
	}
	advance(1 * time.Second)
	// Touch c1 so c2 becomes LRU!
	if _, err := proxy.GetClip(context.Background(), "acc-1", "c1", mintFor("c1")); err != nil {
		t.Fatal(err)
	}
	if getCount("c1") != 1 {
		t.Fatalf("c1 should be served from cache, fetch count = %d", getCount("c1"))
	}
	advance(1 * time.Second)
	// Insert c3 -> exceeds maxCacheBytes (2 clips), must evict c2 (LRU), keeping c1 and c3.
	if _, err := proxy.GetClip(context.Background(), "acc-1", "c3", mintFor("c3")); err != nil {
		t.Fatal(err)
	}
	entries, totalBytes := proxy.CacheStats()
	if entries != 2 || totalBytes > maxCache {
		t.Fatalf("CacheStats = (%d, %d), want (2, <=%d)", entries, totalBytes, maxCache)
	}

	// c1 still cached, c2 evicted (re-fetched).
	if _, err := proxy.GetClip(context.Background(), "acc-1", "c1", mintFor("c1")); err != nil {
		t.Fatal(err)
	}
	if getCount("c1") != 1 {
		t.Fatalf("c1 should still be cached, fetch count = %d", getCount("c1"))
	}
	if _, err := proxy.GetClip(context.Background(), "acc-1", "c2", mintFor("c2")); err != nil {
		t.Fatal(err)
	}
	if getCount("c2") != 2 {
		t.Fatalf("c2 should have been evicted and re-fetched, fetch count = %d", getCount("c2"))
	}

	// 3. TTL expiry forces re-fetch after 10m.
	advance(10*time.Minute + time.Second)
	if entries, _ := proxy.CacheStats(); entries != 0 {
		t.Fatalf("expected 0 entries after TTL expiry, got %d", entries)
	}
	if _, err := proxy.GetClip(context.Background(), "acc-1", "c1", mintFor("c1")); err != nil {
		t.Fatal(err)
	}
	if getCount("c1") != 2 {
		t.Fatalf("c1 should have expired and re-fetched, fetch count = %d", getCount("c1"))
	}

	// 4. ReleaseAccount drops clips for that account only.
	if _, err := proxy.GetClip(context.Background(), "acc-2", "c1", mintFor("other")); err != nil {
		t.Fatal(err)
	}
	proxy.ReleaseAccount("acc-1")
	if entries, _ := proxy.CacheStats(); entries != 1 {
		t.Fatalf("expected 1 entry remaining for acc-2, got %d", entries)
	}
}

func TestClipProxy_ConcurrencySemaphoreAndHardUpstreamCap(t *testing.T) {
	validMP4 := makeCompleteMP4(32)
	var inFlight atomic.Int32
	var maxSeen atomic.Int32

	storageClient := newHandlerClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/too-big" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte("A"), 500))
			return
		}
		cur := inFlight.Add(1)
		for {
			prev := maxSeen.Load()
			if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
		inFlight.Add(-1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(validMP4)
	}))

	proxy := NewClipProxy(ClipProxyOptions{
		HTTPClient:             storageClient,
		MaxConcurrentDownloads: 2,
		MaxUpstreamBytes:       256,
	})

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ev := fmt.Sprintf("ev-%d", id)
			_, err := proxy.GetClip(context.Background(), "acc-1", ev, func(ctx context.Context) (string, error) {
				return "https://storage.example.test/" + ev, nil
			})
			if err != nil {
				t.Errorf("GetClip %s: %v", ev, err)
			}
		}(i)
	}
	wg.Wait()

	if maxSeen.Load() > 2 {
		t.Fatalf("max concurrent upstream downloads = %d, want <= 2", maxSeen.Load())
	}

	// Hard upstream cap returns 502 / ErrClipTooLarge.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/download", nil)
	proxy.ServeClip(rec, req, "acc-1", "too-big", func(ctx context.Context) (string, error) {
		return "https://storage.example.test/too-big", nil
	})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 for hard upstream cap", rec.Code)
	}
}

func TestClipProxy_Defaults(t *testing.T) {
	proxy := NewClipProxy(ClipProxyOptions{})
	if proxy.prepareBudget != 30*time.Second {
		t.Fatalf("prepareBudget = %v, want 30s", proxy.prepareBudget)
	}
	wantBackoff := []time.Duration{time.Second, 2 * time.Second, 3 * time.Second, 4 * time.Second}
	if len(proxy.prepareBackoff) != len(wantBackoff) {
		t.Fatalf("prepareBackoff = %v, want %v", proxy.prepareBackoff, wantBackoff)
	}
	for i, d := range wantBackoff {
		if proxy.prepareBackoff[i] != d {
			t.Fatalf("prepareBackoff[%d] = %v, want %v", i, proxy.prepareBackoff[i], d)
		}
	}
	if proxy.cacheTTL != 10*time.Minute {
		t.Fatalf("cacheTTL = %v, want 10m", proxy.cacheTTL)
	}
	if proxy.maxClipBytes != 32*1024*1024 {
		t.Fatalf("maxClipBytes = %d, want 32 MiB", proxy.maxClipBytes)
	}
	if proxy.maxCacheBytes != 128*1024*1024 {
		t.Fatalf("maxCacheBytes = %d, want 128 MiB", proxy.maxCacheBytes)
	}
	if cap(proxy.downloadSem) != 2 {
		t.Fatalf("downloadSem cap = %d, want 2", cap(proxy.downloadSem))
	}
	if proxy.httpClient.Timeout != 120*time.Second {
		t.Fatalf("httpClient.Timeout = %v, want 120s", proxy.httpClient.Timeout)
	}
	tr, ok := proxy.httpClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("unexpected transport type %T", proxy.httpClient.Transport)
	}
	if tr.ResponseHeaderTimeout != 30*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %v, want 30s", tr.ResponseHeaderTimeout)
	}
}

func TestClipProxy_TransportErrorNeverLeaksSignedURL(t *testing.T) {
	const secret = "SIGNED_SECRET_999"
	logger := &captureLogger{}
	proxy := NewClipProxy(ClipProxyOptions{
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("dial failed for %s", req.URL.String())
			}),
		},
		Logger: logger,
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/download", nil)
	proxy.ServeClip(rec, req, "acc-1", "ev-err", func(ctx context.Context) (string, error) {
		return "https://storage.example.invalid/clip.mp4?sig=" + secret, nil
	})

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("secret leaked in HTTP response: %s", rec.Body.String())
	}
	if strings.Contains(logger.allText(), secret) {
		t.Fatalf("secret leaked in logs: %s", logger.allText())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newHandlerClient(h http.Handler) *http.Client {
	return &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		}),
	}
}

var _ io.Reader = (*bytes.Reader)(nil)
