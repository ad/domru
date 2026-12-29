package proptech

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type captureLogger struct {
	mu      sync.Mutex
	entries []string
}

func (l *captureLogger) Debugf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, "DEBUG: "+fmt.Sprintf(format, args...))
}

func (l *captureLogger) Warnf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, "WARN: "+fmt.Sprintf(format, args...))
}

func (l *captureLogger) Text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.entries, "\n")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

const mockBaseURL = "https://mock.proptech.test"

// newMockHTTPClient runs an http.Handler in-memory via httptest.ResponseRecorder,
// preserving full http.Client redirect/context behavior without binding TCP ports.
func newMockHTTPClient(handler http.Handler) *http.Client {
	return &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			type result struct {
				resp *http.Response
			}
			ch := make(chan result, 1)
			go func() {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				resp := rec.Result()
				resp.Request = req
				ch <- result{resp: resp}
			}()
			select {
			case <-req.Context().Done():
				return nil, req.Context().Err()
			case res := <-ch:
				return res.resp, nil
			}
		}),
	}
}

func newTestClient(handler http.Handler, extra ...Option) *Client {
	opts := []Option{
		WithBaseURL(mockBaseURL),
		WithHTTPClient(newMockHTTPClient(handler)),
	}
	opts = append(opts, extra...)
	return NewClient(opts...)
}

type truncatedReader struct {
	data []byte
	pos  int
}

func (r *truncatedReader) Read(p []byte) (int, error) {
	if r.pos < len(r.data) {
		n := copy(p, r.data[r.pos:])
		r.pos += n
		return n, nil
	}
	return 0, io.ErrUnexpectedEOF
}

func (r *truncatedReader) Close() error { return nil }

// --- Brand tests ----------------------------------------------------------- //

func TestBrandProfilesAndLookup(t *testing.T) {
	if BrandMyHome.Code != "ntk" || BrandMyHome.AppID != 2 || BrandMyHome.SIPPushAppID != "com.novotelecom.domophone" ||
		BrandMyHome.FCMProjectID != "ntk-myhome" || BrandMyHome.FCMAppID != "1:369367231553:android:323a999f9f228a40" ||
		BrandMyHome.FCMAPIKey != "AIzaSyB_26K8ZB7iu7qZBpBf5c4NLgvTC3Yrgpk" || BrandMyHome.FCMSenderID != "369367231553" ||
		BrandMyHome.FCMBundleID != "ru.inetra.intercom" {
		t.Fatalf("BrandMyHome mismatch: %+v", BrandMyHome)
	}
	if BrandSmartDomru.Code != "erth" || BrandSmartDomru.AppID != 4 || BrandSmartDomru.SIPPushAppID != "erth" ||
		BrandSmartDomru.FCMProjectID != "myhome-3b9cc" || BrandSmartDomru.FCMAppID != "1:1024394110794:android:aeead8f4e9e57a23" ||
		BrandSmartDomru.FCMAPIKey != "AIzaSyDzAFxlGvy2IUkW896Kxpq3CZ-SqlUBy9s" || BrandSmartDomru.FCMSenderID != "1024394110794" ||
		BrandSmartDomru.FCMBundleID != "com.ertelecom.smarthome" {
		t.Fatalf("BrandSmartDomru mismatch: %+v", BrandSmartDomru)
	}

	for _, b := range []AppBrand{BrandMyHome, BrandSmartDomru} {
		parts := strings.Split(b.FCMAppID, ":")
		if len(parts) < 2 || parts[1] != b.FCMSenderID {
			t.Fatalf("brand %s FCMAppID sender mismatch: %s vs %s", b.Code, b.FCMAppID, b.FCMSenderID)
		}
	}

	if b, ok := BrandByCode("ntk"); !ok || b != BrandMyHome {
		t.Fatalf("BrandByCode(ntk) = %+v, %v", b, ok)
	}
	if b, ok := BrandByCode("ERTH"); !ok || b != BrandSmartDomru {
		t.Fatalf("BrandByCode(ERTH) = %+v, %v", b, ok)
	}
	if _, ok := BrandByCode("unknown"); ok {
		t.Fatalf("expected unknown code to fail")
	}

	if b, ok := BrandForOperator(1); !ok || b != BrandMyHome {
		t.Fatalf("BrandForOperator(1) = %+v, %v", b, ok)
	}
	if b, ok := BrandForOperator(2); !ok || b != BrandSmartDomru {
		t.Fatalf("BrandForOperator(2) = %+v, %v", b, ok)
	}
	if b, ok := BrandForOperator(74); !ok || b != BrandSmartDomru {
		t.Fatalf("BrandForOperator(74) = %+v, %v", b, ok)
	}
	if _, ok := BrandForOperator(0); ok {
		t.Fatalf("BrandForOperator(0) should be false")
	}
	if _, ok := BrandForOperator(-1); ok {
		t.Fatalf("BrandForOperator(-1) should be false")
	}
	if b, ok := BrandForOperatorString("1"); !ok || b != BrandMyHome {
		t.Fatalf("BrandForOperatorString(1) failed")
	}
	if _, ok := BrandForOperatorString("null"); ok {
		t.Fatalf("BrandForOperatorString(null) should be false")
	}
}

func TestBrandForPlaces(t *testing.T) {
	op1 := 1
	op3 := 3
	makePlace := func(op *int) SubscriberPlace {
		return SubscriberPlace{Place: &PlaceRef{ID: 1, OperatorID: op}}
	}

	if b, ok := BrandForPlaces([]SubscriberPlace{makePlace(&op1), makePlace(&op1)}); !ok || b != BrandMyHome {
		t.Fatalf("expected BrandMyHome, got %+v, %v", b, ok)
	}
	if b, ok := BrandForPlaces([]SubscriberPlace{makePlace(&op3)}); !ok || b != BrandSmartDomru {
		t.Fatalf("expected BrandSmartDomru, got %+v, %v", b, ok)
	}
	if _, ok := BrandForPlaces([]SubscriberPlace{makePlace(&op1), makePlace(&op3)}); ok {
		t.Fatalf("mixed operators must not resolve to a brand")
	}
	if _, ok := BrandForPlaces(nil); ok {
		t.Fatalf("nil places must not resolve to a brand")
	}
	if _, ok := BrandForPlaces([]SubscriberPlace{{Place: &PlaceRef{ID: 1}}}); ok {
		t.Fatalf("places without operatorId must not resolve")
	}
}

// --- User-Agent tests ------------------------------------------------------ //

func TestUserAgentFormatAndDeterministicDevicePool(t *testing.T) {
	if len(DevicePool) != 16 {
		t.Fatalf("expected 16 Pixel devices, got %d", len(DevicePool))
	}
	if DevicePool[0].Model != "Pixel 6" || DevicePool[len(DevicePool)-1].Model != "Pixel 10 Pro XL" {
		t.Fatalf("unexpected device pool bounds: first=%+v last=%+v", DevicePool[0], DevicePool[len(DevicePool)-1])
	}

	d1 := PickDevice("uuid-1234")
	d2 := PickDevice("uuid-1234")
	if d1 != d2 {
		t.Fatalf("PickDevice not deterministic: %+v vs %+v", d1, d2)
	}

	got := FormatUserAgent(
		DeviceProfile{Manufacturer: "Google", Model: "Pixel 9 Pro"},
		BrandSmartDomru,
		"1000001",
		"74",
		"11111111-2222-3333-4444-555555555555",
		"98765",
	)
	want := "Google Pixel 9 Pro | Android 16 | erth | 9.13.0 (91300000) | 1000001 | 74 | 11111111-2222-3333-4444-555555555555 | 98765"
	if got != want {
		t.Fatalf("UA mismatch:\n got: %s\nwant: %s", got, want)
	}

	// Defaults: unset brand -> ntk, unset operator/place -> null, empty account -> "".
	gotDefault := FormatUserAgent(
		DeviceProfile{Manufacturer: "Google", Model: "Pixel 6"},
		AppBrand{},
		"",
		"",
		"aaaa",
		"",
	)
	wantDefault := "Google Pixel 6 | Android 16 | ntk | 9.13.0 (91300000) |  | null | aaaa | null"
	if gotDefault != wantDefault {
		t.Fatalf("default UA mismatch:\n got: %s\nwant: %s", gotDefault, wantDefault)
	}
}

// --- Redaction tests ------------------------------------------------------- //

func TestRedactionInvariants(t *testing.T) {
	if len(SensitiveKeys) != 19 {
		t.Fatalf("expected 19 SensitiveKeys, got %d", len(SensitiveKeys))
	}

	orig := map[string]any{
		"access_token":      "SECRET_AT",
		"Refresh-Token":     "SECRET_RT",
		"User-Agent":        "SECRET_UA",
		"AUTHORIZATION":     "Bearer SECRET",
		"confirm1":          "1234",
		"confirm2":          "1234",
		"hash1":             "SECRET_H1",
		"hash2":             "SECRET_H2",
		"pushToken":         "SECRET_PUSH",
		"sharedLinkMessage": "https://invite.secret",
		"link":              "https://home.secret",
		"realm":             "sip.secret",
		"safe":              "visible",
		"nested": map[string]any{
			"password": "SECRET_PW",
			"ok":       42,
		},
		"list": []any{
			map[string]any{"go2rtc-password": "SECRET_G2R", "name": "cam1"},
		},
	}

	redacted := RedactMap(orig)
	if orig["access_token"] != "SECRET_AT" {
		t.Fatalf("RedactMap mutated input map")
	}
	for _, k := range []string{
		"access_token", "Refresh-Token", "User-Agent", "AUTHORIZATION",
		"confirm1", "confirm2", "hash1", "hash2", "pushToken",
		"sharedLinkMessage", "link", "realm",
	} {
		if redacted[k] != Redacted {
			t.Fatalf("key %q not redacted: %v", k, redacted[k])
		}
	}
	if redacted["safe"] != "visible" {
		t.Fatalf("safe key unexpectedly modified: %v", redacted["safe"])
	}
	nested := redacted["nested"].(map[string]any)
	if nested["password"] != Redacted || nested["ok"] != 42 {
		t.Fatalf("nested redaction failed: %+v", nested)
	}
	listItem := redacted["list"].([]any)[0].(map[string]any)
	if listItem["go2rtc-password"] != Redacted || listItem["name"] != "cam1" {
		t.Fatalf("list redaction failed: %+v", listItem)
	}

	hdrs := http.Header{
		"Authorization": []string{"Bearer SECRET_BEARER"},
		"User-Agent":    []string{"Pixel 8 | secret-account"},
		"Operator":      []string{"1"},
	}
	rh := RedactHeaders(hdrs)
	if rh.Get("Authorization") != Redacted || rh.Get("User-Agent") != Redacted || rh.Get("Operator") != "1" {
		t.Fatalf("RedactHeaders mismatch: %+v", rh)
	}
	if hdrs.Get("Authorization") != "Bearer SECRET_BEARER" {
		t.Fatalf("RedactHeaders mutated original headers")
	}

	pathCases := []struct {
		in   string
		want string
	}{
		{"/auth/v2/login/1000001", "/auth/v2/login/***"},
		{"/auth/v2/auth/+79991234567/password", "/auth/v2/auth/***/password"},
		{"/auth/v3/auth/79991234567/confirmation", "/auth/v3/auth/***/confirmation"},
		{"https://myhome.proptech.ru/auth/v2/login/9990000001?a=1", "https://myhome.proptech.ru/auth/v2/login/***?a=1"},
		{"/rest/v1/places/12345/accesscontrols", "/rest/v1/places/12345/accesscontrols"},
	}
	for _, tc := range pathCases {
		if got := RedactPath(tc.in); got != tc.want {
			t.Errorf("RedactPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	reqIDCases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"<!@#>", ""},
		{"short", "***"},
		{"12345678", "***"},
		{"12345678901:2", "1234...01:2"},
		{"sp-req-1234567890ab", "sp-r...90ab"},
		{"***", "***"},
	}
	for _, tc := range reqIDCases {
		if got := RedactRequestID(tc.in); got != tc.want {
			t.Errorf("RedactRequestID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// --- NormalizeLogin & Password hash golden vectors ------------------------- //

func TestNormalizeLogin(t *testing.T) {
	cases := []struct {
		typed string
		want  string
	}{
		{"+7 (999) 000-00-01", "9990000001"},
		{"8 999 000 00 01", "9990000001"},
		{"79990000001", "9990000001"},
		{"9990000001", "9990000001"},
		{"\t999-000-00-01 ", "9990000001"},
		{"12345678901", "12345678901"},
		{"7 (999) 000-00-0", "7 (999) 000-00-0"},
		{"8-999-000-00-0", "8-999-000-00-0"},
		{"abc9990000001", "abc9990000001"},
		{"999.000.00.01", "999.000.00.01"},
		{" 1000001 ", "1000001"},
		{"+7 999 000", "+7 999 000"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := NormalizeLogin(tc.typed); got != tc.want {
			t.Errorf("NormalizeLogin(%q) = %q, want %q", tc.typed, got, tc.want)
		}
	}
}

func TestPasswordHashGoldenVectors(t *testing.T) {
	pwCases := []struct {
		password string
		want     string
	}{
		{"password123", "y/2sYAj5yrQIN4TL0YdPdmGNKpc="},
		{"", "2jmj7l5rSw0yVb/vlWAYkK/YBwk="},
		{"Пароль!", "t6fUQ0YP3j7aNGLaPdw96pe2vb8="},
	}
	for _, tc := range pwCases {
		if got := HashPassword(tc.password); got != tc.want {
			t.Errorf("HashPassword(%q) = %q, want %q", tc.password, got, tc.want)
		}
	}

	gotHash2 := HashPasswordTimestamp("+79990000000", "password123", "20260101120000")
	if gotHash2 != "3c522969fcbfc59b17273139c404d8c1" {
		t.Fatalf("HashPasswordTimestamp mismatch: %s", gotHash2)
	}

	iso, simple := FormatPasswordTimestamp(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	if iso != "2026-01-01T12:00:00.000Z" || simple != "20260101120000" {
		t.Fatalf("FormatPasswordTimestamp mismatch: iso=%q simple=%q", iso, simple)
	}
}

// --- ServicePipe WAF tests ------------------------------------------------- //

const (
	fixtureShape1 = `<!DOCTYPE html><html><body>
<h1>ServicePipe Protection</h1>
<p id="REQUEST-ID">ID: sp-req-1234567890ab</p>
<p>Client IP: 198.51.100.42</p>
<p>Time: 2026-11-26T12:00:00Z</p>
</body></html>`

	fixtureShape2 = `<!DOCTYPE html><html><body>
<div id="info">
  ip: 198.51.100.42<br>
  datetime: 2026-11-26 12:00:00<br/>
  id: sp-info-9876543210
</div>
</body></html>`

	fixture403Bot = `<!DOCTYPE html><html><body>
<h1>Forbidden</h1>
<p>If you are not a bot, please disable VPN or proxy and try again.</p>
</body></html>`
)

func TestServicePipeWAFDetectionAndRedaction(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		contentType string
		spCRID      string
		body        string
		wantWAF     bool
		wantID      string
	}{
		{"shape1-403", 403, "text/html; charset=utf-8", "", fixtureShape1, true, "sp-r...90ab"},
		{"shape1-200", 200, "text/html", "", fixtureShape1, true, "sp-r...90ab"},
		{"shape1-multiline", 403, "text/html", "", "<html>\n<p class='x'\n id=\"REQUEST-ID\" data-a='1'>\n  ID: sp-req-aaaa1111bbbb</p>", true, "sp-r...bbbb"},
		{"shape1-empty-first-tag", 403, "text/html", "", `<p id="REQUEST-ID">` + "\n</p>\n" + `<p id="REQUEST-ID">ID: sp-req-eeee4444ffff</p>`, true, "sp-r...ffff"},
		{"shape2-403", 403, "text/html; charset=utf-8", "", fixtureShape2, true, "sp-i...3210"},
		{"shape2-200", 200, "text/html", "", fixtureShape2, true, "sp-i...3210"},
		{"shape2-br-crlf", 403, "text/html", "", "<div id='info'>ip: 0<br>datetime: 0<br>\r\n\t id: sp-info-cccc2222</div>", true, "sp-i...2222"},
		{"shape2-self-closing-br", 403, "text/html", "", "<div id='info'>ip: 0<br>datetime: 0<br />id: sp-info-dddd3333</div>", true, "sp-i...3333"},
		{"403-bot-with-crid", 403, "text/html", "12345678901:2", fixture403Bot, true, "1234...01:2"},
		{"403-bot-no-ct-with-crid", 403, "", "12345678901:2", fixture403Bot, true, "1234...01:2"},
		{"403-bot-no-crid", 403, "text/html", "", fixture403Bot, true, ""},
		{"generic-403-with-crid", 403, "text/html", "12345678901:2", "<html><body>403 Forbidden</body></html>", false, ""},
		{"marker-after-64kib", 403, "text/html", "", strings.Repeat("x", 70000) + fixtureShape1, false, ""},
		{"marker-within-64kib-with-tail", 403, "text/html", "", fixtureShape1 + strings.Repeat("z", 70000), true, "sp-r...90ab"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hc := &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					hdr := make(http.Header)
					if tc.contentType != "" {
						hdr.Set("Content-Type", tc.contentType)
					}
					if tc.spCRID != "" {
						hdr.Set("X-SP-CRID", tc.spCRID)
					}
					return &http.Response{
						StatusCode: tc.status,
						Header:     hdr,
						Body:       io.NopCloser(strings.NewReader(tc.body)),
						Request:    req,
					}, nil
				}),
			}

			logger := &captureLogger{}
			c := NewClient(
				WithBaseURL(mockBaseURL),
				WithHTTPClient(hc),
				WithCredentials(Credentials{AccessToken: "SECRET_TOKEN", OperatorID: 1, UUID: "u1"}),
				WithRetryDelays([]time.Duration{time.Millisecond}),
				WithLogger(logger),
			)

			_, err := c.Get(context.Background(), "/auth/v2/login/+79991112233", RequestOptions{})
			if tc.wantWAF {
				if !IsServicePipeBlock(err) {
					t.Fatalf("expected ServicePipeBlockError, got %v", err)
				}
				var spErr *ServicePipeBlockError
				if !errors.As(err, &spErr) {
					t.Fatalf("errors.As failed")
				}
				if spErr.Status != tc.status || spErr.RequestID != tc.wantID {
					t.Fatalf("got status=%d id=%q, want status=%d id=%q", spErr.Status, spErr.RequestID, tc.status, tc.wantID)
				}
				if ErrorStatus(err) != tc.status {
					t.Fatalf("ErrorStatus = %d, want %d", ErrorStatus(err), tc.status)
				}
				rendered := spErr.Error() + "\n" + logger.Text()
				for _, forbidden := range []string{
					"198.51.100.42", "2026-11-26T12:00:00Z", "REQUEST-ID",
					"ServicePipe Protection", "sp-req-1234567890ab", "+79991112233", "SECRET_TOKEN",
				} {
					if strings.Contains(rendered, forbidden) {
						t.Fatalf("secret/PII leaked: %q in:\n%s", forbidden, rendered)
					}
				}
			} else {
				if IsServicePipeBlock(err) {
					t.Fatalf("unexpected ServicePipeBlockError: %v", err)
				}
			}
		})
	}
}

func TestServicePipeLinearTimeOnHostileBodies(t *testing.T) {
	shape2Prefix := "<div id='info'>ip: 0<br>datetime: 0"
	hostile := []struct {
		name    string
		body    string
		isBlock bool
	}{
		{"shape1-open-tags", strings.Repeat("<p", 32768), false},
		{"shape1-open-tags-spaced", strings.Repeat("<p ", 21845), false},
		{"shape1-id-unclosed", strings.Repeat("<p id='REQUEST-ID'", 3640), true},
		{"shape1-one-tag-repeated-id", "<p " + strings.Repeat(" id='REQUEST-ID'", 4000), true},
		{"shape2-newlines", shape2Prefix + strings.Repeat("\n", 65536-len(shape2Prefix)), true},
		{"shape2-indented-newlines", shape2Prefix + strings.Repeat("\n ", (65536-len(shape2Prefix))/2), true},
	}

	for _, tc := range hostile {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			matched, _ := DetectServicePipe(200, "", tc.body)
			elapsed := time.Since(start)
			if matched != tc.isBlock {
				t.Fatalf("DetectServicePipe matched=%v, want %v", matched, tc.isBlock)
			}
			if elapsed > 250*time.Millisecond {
				t.Fatalf("DetectServicePipe took too long: %s", elapsed)
			}
		})
	}
}

func TestTruncated503ServicePipeDoesNotRetry(t *testing.T) {
	var hits atomic.Int32
	hc := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			hits.Add(1)
			hdr := make(http.Header)
			hdr.Set("Content-Type", "text/html; charset=utf-8")
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     hdr,
				Body:       &truncatedReader{data: []byte(fixtureShape1)},
				Request:    req,
			}, nil
		}),
	}

	c := NewClient(
		WithBaseURL(mockBaseURL),
		WithHTTPClient(hc),
		WithRetryDelays([]time.Duration{time.Millisecond, time.Millisecond}),
	)

	_, err := c.Get(context.Background(), "/rest/v3/subscriber-places", RequestOptions{})
	if !IsServicePipeBlock(err) {
		t.Fatalf("expected ServicePipeBlockError, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("WAF 503 must never be retried, got %d requests", hits.Load())
	}
}

// --- Transport rules: headers, gzip, pre-auth guard, retries, concurrency -- //

func TestTransportHeadersGzipPreAuthAndBinary(t *testing.T) {
	traceparentRe := regexp.MustCompile(`^00-[0-9a-f]{32}-[0-9a-f]{16}-01$`)
	largeJPEG := append([]byte{0xff, 0xd8, 0xff, 0xe0}, bytes.Repeat([]byte("A"), 70629)...)

	var mu sync.Mutex
	seenHeaders := make(map[string]http.Header)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenHeaders[r.Method+" "+r.URL.Path] = r.Header.Clone()
		mu.Unlock()

		switch r.URL.Path {
		case "/rest/v1/gzip":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			_, _ = gz.Write([]byte(`{"ok":true}`))
			_ = gz.Close()
		case "/rest/v1/jpg-html":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(largeJPEG)
		case "/rest/v1/json403":
			w.Header().Set("Content-Type", `application/json; profile="https://example.invalid/text/html"`)
			w.Header().Set("X-SP-CRID", "12345678901:2")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errorCode":"11005","sharedLinkMessage":"SECRET_LINK"}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	})

	c := newTestClient(handler, WithCredentials(Credentials{
		AccessToken: "MY_BEARER_TOKEN",
		AccountID:   "1000001",
		OperatorID:  74,
		UUID:        "uuid-abc",
	}))

	// 1. Gzip decompression + traceparent + Bearer + operator + UA.
	resp, err := c.Get(context.Background(), "/rest/v1/gzip", RequestOptions{PlaceID: "555"})
	if err != nil {
		t.Fatalf("gzip GET failed: %v", err)
	}
	if string(resp.Body) != `{"ok":true}` {
		t.Fatalf("gzip body mismatch: %q", string(resp.Body))
	}
	h := seenHeaders["GET /rest/v1/gzip"]
	if h.Get("Accept-Encoding") != "gzip" {
		t.Fatalf("missing Accept-Encoding: gzip")
	}
	if !traceparentRe.MatchString(h.Get("traceparent")) {
		t.Fatalf("invalid traceparent: %q", h.Get("traceparent"))
	}
	if h.Get("Authorization") != "Bearer MY_BEARER_TOKEN" {
		t.Fatalf("missing Bearer on post-auth GET: %q", h.Get("Authorization"))
	}
	if h.Get("operator") != "74" {
		t.Fatalf("expected operator header 74, got %q", h.Get("operator"))
	}
	if !strings.Contains(h.Get("User-Agent"), "| erth | 9.13.0 (91300000) | 1000001 | 74 | uuid-abc | 555") {
		t.Fatalf("unexpected UA: %q", h.Get("User-Agent"))
	}

	// 2. Public cameras endpoint MUST still carry Bearer.
	if _, err := c.Get(context.Background(), "/rest/v2/places/555/public/cameras", RequestOptions{}); err != nil {
		t.Fatalf("public cameras GET failed: %v", err)
	}
	if got := seenHeaders["GET /rest/v2/places/555/public/cameras"].Get("Authorization"); got != "Bearer MY_BEARER_TOKEN" {
		t.Fatalf("public cameras must include Bearer, got %q", got)
	}

	// 3. Pre-auth paths MUST strip Bearer even after post-auth calls.
	if _, err := c.Get(context.Background(), "/auth/v2/login/9990000001", RequestOptions{}); err != nil {
		t.Fatalf("auth GET failed: %v", err)
	}
	if got := seenHeaders["GET /auth/v2/login/9990000001"].Get("Authorization"); got != "" {
		t.Fatalf("Bearer leaked on /auth/ path: %q", got)
	}
	if _, err := c.Post(context.Background(), "/api/mh-customer-device/mobile/public/v1/customers/device-installations", []byte(`{}`), RequestOptions{}); err != nil {
		t.Fatalf("device-installations POST failed: %v", err)
	}
	if got := seenHeaders["POST /api/mh-customer-device/mobile/public/v1/customers/device-installations"].Get("Authorization"); got != "" {
		t.Fatalf("Bearer leaked on public device-installations: %q", got)
	}

	// 4. POST/DELETE Content-Type present ONLY when body != nil.
	if _, err := c.Post(context.Background(), "/api/mh-auth/mobile/v1/guests/link", nil, RequestOptions{}); err != nil {
		t.Fatalf("nil-body POST failed: %v", err)
	}
	if ct := seenHeaders["POST /api/mh-auth/mobile/v1/guests/link"].Get("Content-Type"); ct != "" {
		t.Fatalf("nil-body POST must not send Content-Type, got %q", ct)
	}
	if _, err := c.Delete(context.Background(), "/rest/v1/sub", []byte(`{"x":1}`), RequestOptions{}); err != nil {
		t.Fatalf("DELETE with body failed: %v", err)
	}
	if ct := seenHeaders["DELETE /rest/v1/sub"].Get("Content-Type"); ct != "application/json; charset=UTF-8" {
		t.Fatalf("DELETE with body Content-Type mismatch: %q", ct)
	}

	// 5. Binary 200 text/html >64KiB preserves exact bytes.
	binResp, err := c.Get(context.Background(), "/rest/v1/jpg-html", RequestOptions{Binary: true})
	if err != nil {
		t.Fatalf("binary GET failed: %v", err)
	}
	if !bytes.Equal(binResp.Body, largeJPEG) {
		t.Fatalf("binary response corrupted: got %d bytes, want %d", len(binResp.Body), len(largeJPEG))
	}

	// 6. 403 JSON with text/html parameter & X-SP-CRID stays OperatorResponseError with ErrorBody sanitized out of Error().
	_, err = c.Get(context.Background(), "/rest/v1/json403?secret=1", RequestOptions{})
	if IsServicePipeBlock(err) {
		t.Fatalf("403 JSON misclassified as WAF")
	}
	var opErr *OperatorResponseError
	if !errors.As(err, &opErr) {
		t.Fatalf("expected OperatorResponseError, got %v", err)
	}
	if opErr.Status != 403 || opErr.ErrorBody["errorCode"] != "11005" {
		t.Fatalf("unexpected opErr: %+v", opErr)
	}
	if strings.Contains(opErr.Error(), "SECRET_LINK") || strings.Contains(opErr.Error(), "secret=1") {
		t.Fatalf("OperatorResponseError leaked sensitive info: %s", opErr.Error())
	}
}

func TestConcurrentStatelessPlaceIDsRaceFree(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"ua":%q}`, r.Header.Get("User-Agent"))
	})

	c := newTestClient(handler, WithCredentials(Credentials{
		AccessToken: "TOK",
		AccountID:   "acc-1",
		OperatorID:  1,
		UUID:        "uuid-race",
	}))

	var wg sync.WaitGroup
	for i := 1; i <= 20; i++ {
		wg.Add(1)
		go func(placeNum int) {
			defer wg.Done()
			placeID := fmt.Sprintf("place-%d", placeNum)
			resp, err := c.Get(context.Background(), "/rest/v1/places/"+placeID, RequestOptions{PlaceID: placeID})
			if err != nil {
				t.Errorf("place %s failed: %v", placeID, err)
				return
			}
			var body struct {
				UA string `json:"ua"`
			}
			if err := json.Unmarshal(resp.Body, &body); err != nil {
				t.Errorf("unmarshal failed: %v", err)
				return
			}
			if !strings.HasSuffix(body.UA, "| "+placeID) {
				t.Errorf("expected UA ending with %q, got %q", placeID, body.UA)
			}
		}(i)
	}
	wg.Wait()
}

func TestRetryPolicy(t *testing.T) {
	// 1. Transient 502/503/504 on non-auth GET retries up to 2 times and succeeds on 3rd attempt.
	for _, status := range []int{502, 503, 504} {
		t.Run(fmt.Sprintf("get-retries-%d", status), func(t *testing.T) {
			var attempts atomic.Int32
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := attempts.Add(1)
				if n <= 2 {
					w.WriteHeader(status)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"recovered":true}`))
			})

			c := newTestClient(handler, WithRetryDelays([]time.Duration{time.Millisecond, 2 * time.Millisecond}))
			resp, err := c.Get(context.Background(), "/rest/v3/subscriber-places", RequestOptions{})
			if err != nil {
				t.Fatalf("expected recovery after retries, got %v", err)
			}
			if attempts.Load() != 3 || string(resp.Body) != `{"recovered":true}` {
				t.Fatalf("attempts=%d body=%q", attempts.Load(), string(resp.Body))
			}
		})
	}

	// 2. Persistent 503 stops after budget (3 total attempts) and returns OperatorResponseError.
	t.Run("get-persistent-503-exhausts-budget", func(t *testing.T) {
		var attempts atomic.Int32
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		})

		c := newTestClient(handler, WithRetryDelays([]time.Duration{time.Millisecond, time.Millisecond}))
		_, err := c.Get(context.Background(), "/rest/v3/subscriber-places", RequestOptions{})
		if ErrorStatus(err) != 503 {
			t.Fatalf("expected 503, got %v", err)
		}
		if attempts.Load() != 3 {
			t.Fatalf("expected 3 attempts, got %d", attempts.Load())
		}
	})

	// 3. Transport timeout on non-auth GET retries and recovers.
	t.Run("get-retries-timeout", func(t *testing.T) {
		var attempts atomic.Int32
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) == 1 {
				select {
				case <-time.After(100 * time.Millisecond):
				case <-r.Context().Done():
					return
				}
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		})

		c := newTestClient(
			handler,
			WithRESTTimeout(25*time.Millisecond),
			WithRetryDelays([]time.Duration{time.Millisecond, time.Millisecond}),
		)
		resp, err := c.Get(context.Background(), "/rest/v3/subscriber-places", RequestOptions{})
		if err != nil {
			t.Fatalf("expected recovery after timeout, got %v", err)
		}
		if attempts.Load() != 2 || string(resp.Body) != `{"ok":true}` {
			t.Fatalf("unexpected attempts=%d body=%q", attempts.Load(), string(resp.Body))
		}
	})

	// 4. Non-transient statuses (4xx, 500, 531) are NEVER retried.
	for _, status := range []int{400, 401, 403, 404, 429, 500, 531} {
		t.Run(fmt.Sprintf("never-retry-%d", status), func(t *testing.T) {
			var attempts atomic.Int32
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.WriteHeader(status)
			})

			c := newTestClient(handler, WithRetryDelays([]time.Duration{time.Millisecond, time.Millisecond}))
			_, err := c.Get(context.Background(), "/rest/v1/forpost/cameras/1/snapshots", RequestOptions{Binary: status == 531})
			if ErrorStatus(err) != status {
				t.Fatalf("expected status %d, got %v", status, err)
			}
			if attempts.Load() != 1 {
				t.Fatalf("status %d must not retry, got %d attempts", status, attempts.Load())
			}
		})
	}

	// 5. POST, DELETE, and /auth/* GET/POST are NEVER retried on 503.
	nonRetryable := []struct {
		method   string
		endpoint string
		body     []byte
	}{
		{http.MethodPost, "/rest/v1/places/1/accesscontrols/2/actions", []byte(`{"name":"accessControlOpen"}`)},
		{http.MethodDelete, "/api/mh-temp-pass/mobile/v1/rest/v1/temp-passes/7", []byte(`{"placeId":1}`)},
		{http.MethodGet, "/auth/v2/login/9990000001", nil},
		{http.MethodPost, "/auth/v2/confirmation/9990000001", []byte(`{}`)},
	}
	for _, tc := range nonRetryable {
		t.Run("never-retry-"+tc.method+"-"+tc.endpoint, func(t *testing.T) {
			var attempts atomic.Int32
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
			})

			c := newTestClient(handler, WithRetryDelays([]time.Duration{time.Millisecond, time.Millisecond}))
			_, err := c.Do(context.Background(), tc.method, tc.endpoint, tc.body, RequestOptions{})
			if ErrorStatus(err) != 503 {
				t.Fatalf("expected 503, got %v", err)
			}
			if attempts.Load() != 1 {
				t.Fatalf("%s %s must not retry, got %d attempts", tc.method, tc.endpoint, attempts.Load())
			}
		})
	}

	// 6. Caller context cancellation interrupts retry backoff immediately.
	t.Run("cancel-during-backoff", func(t *testing.T) {
		var attempts atomic.Int32
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		})

		c := newTestClient(handler, WithRetryDelays([]time.Duration{5 * time.Second}))
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		_, err := c.Get(ctx, "/rest/v3/subscriber-places", RequestOptions{})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
		if attempts.Load() != 1 {
			t.Fatalf("expected 1 attempt before cancel, got %d", attempts.Load())
		}
	})
}

// --- Auth flows: QueryContracts, Password, SMS v3, Subscriber -------------- //

func TestQueryContractsAllBranches(t *testing.T) {
	t.Run("200-password-flow", func(t *testing.T) {
		var gotPath string
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			w.WriteHeader(http.StatusOK)
		})

		c := newTestClient(handler)
		res, err := c.QueryContracts(context.Background(), " 1000001 ")
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if gotPath != "/auth/v2/login/1000001" || !res.Password || len(res.Contracts) != 0 {
			t.Fatalf("unexpected result: path=%q res=%+v", gotPath, res)
		}
	})

	t.Run("300-multiple-contracts", func(t *testing.T) {
		var gotPath string
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusMultipleChoices)
			_, _ = w.Write([]byte(`[
				{"operatorId": 1, "accountId": "1000001", "address": "ул. Ленина 1", "profileId": null, "subscriberId": 555, "placeId": 99},
				{"operatorId": 74, "accountId": null, "address": "пр. Мира 2", "subscriberId": "777", "placeId": null}
			]`))
		})

		c := newTestClient(handler)
		res, err := c.QueryContracts(context.Background(), "+7 (999) 000-00-01")
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if gotPath != "/auth/v2/login/9990000001" {
			t.Fatalf("expected normalized phone path, got %q", gotPath)
		}
		if res.Password || res.Single || len(res.Contracts) != 2 {
			t.Fatalf("unexpected res: %+v", res)
		}
		if res.Contracts[0].OperatorID != 1 || res.Contracts[0].SubscriberID != "555" || res.Contracts[0].PlaceID == nil || *res.Contracts[0].PlaceID != 99 {
			t.Fatalf("unexpected contract[0]: %+v", res.Contracts[0])
		}
		if res.Contracts[1].OperatorID != 74 || res.Contracts[1].AccountID != "" || res.Contracts[1].SubscriberID != "777" || res.Contracts[1].PlaceID != nil {
			t.Fatalf("unexpected contract[1]: %+v", res.Contracts[1])
		}
	})

	t.Run("307-single-contract-without-following-redirect", func(t *testing.T) {
		var redirectFollowed atomic.Bool
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/should-not-be-followed" {
				redirectFollowed.Store(true)
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Location", "/should-not-be-followed")
			w.WriteHeader(http.StatusTemporaryRedirect)
			_, _ = w.Write([]byte(`{"operatorId": 74, "accountId": "2000002", "address": "ул. Гагарина 10", "subscriberId": 888}`))
		})

		c := newTestClient(handler)
		res, err := c.QueryContracts(context.Background(), "8 999 000 00 01")
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if redirectFollowed.Load() {
			t.Fatalf("307 redirect MUST NOT be followed")
		}
		if !res.Single || res.Password || len(res.Contracts) != 1 || res.Contracts[0].OperatorID != 74 {
			t.Fatalf("unexpected 307 res: %+v", res)
		}
	})

	t.Run("204-unregistered-and-400-invalid-login", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "9990000002") {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"errorCode":"400"}`))
		})

		c := newTestClient(handler)
		_, err := c.QueryContracts(context.Background(), "9990000002")
		_ = assertAuthErrorKey(t, err, AuthErrUnregistered)

		_, err = c.QueryContracts(context.Background(), "badlogin")
		_ = assertAuthErrorKey(t, err, AuthErrInvalidLogin)
	})

	t.Run("300-and-307-invalid-contract-payloads", func(t *testing.T) {
		invalidBodies := []struct {
			status int
			body   string
		}{
			{300, `null`},
			{300, `[{"operatorId": "1", "address": "a"}]`},
			{300, `[{"operatorId": true, "address": "a"}]`},
			{300, `[{"operatorId": 1}]`},
			{307, `{"operatorId": 1, "address": null}`},
		}
		for _, tc := range invalidBodies {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			c := newTestClient(handler)
			_, err := c.QueryContracts(context.Background(), "9990000001")
			_ = assertAuthErrorKey(t, err, AuthErrUnknownStatus)
		}
	})
}

func TestVerifyPasswordFlow(t *testing.T) {
	fixedTime := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	var gotPath string
	var gotPayload map[string]any
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotPayload)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"operatorId":1,"tokenType":"Bearer","accessToken":"ACCESS_PW","refreshToken":null}`))
	})

	logger := &captureLogger{}
	c := newTestClient(
		handler,
		WithClock(func() time.Time { return fixedTime }),
		WithLogger(logger),
	)

	tokens, err := c.VerifyPassword(context.Background(), "1000001", "password123")
	if err != nil {
		t.Fatalf("VerifyPassword failed: %v", err)
	}
	if gotPath != "/auth/v2/auth/1000001/password" {
		t.Fatalf("unexpected path: %q", gotPath)
	}
	if gotPayload["login"] != "1000001" ||
		gotPayload["timestamp"] != "2026-01-01T12:00:00.000Z" ||
		gotPayload["hash1"] != HashPassword("password123") ||
		gotPayload["hash2"] != HashPasswordTimestamp("1000001", "password123", "20260101120000") {
		t.Fatalf("unexpected password payload: %+v", gotPayload)
	}
	if tokens.AccessToken != "ACCESS_PW" || tokens.RefreshToken != "" || tokens.OperatorID != 1 {
		t.Fatalf("unexpected tokens: %+v", tokens)
	}

	// Ensure zero secrets leaked into debug logs.
	logText := logger.Text()
	for _, secret := range []string{"password123", "1000001", "ACCESS_PW", HashPassword("password123")} {
		if strings.Contains(logText, secret) {
			t.Fatalf("secret %q leaked into logs:\n%s", secret, logText)
		}
	}

	// Verify 400 and 406 map to invalid_password.
	for _, st := range []int{400, 406} {
		errHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(st)
			_, _ = w.Write([]byte(`{"errorCode":"3001"}`))
		})
		ec := newTestClient(errHandler)
		_, err := ec.VerifyPassword(context.Background(), "1000001", "wrongpw")
		_ = assertAuthErrorKey(t, err, AuthErrInvalidPassword)
	}
}

func TestSMSRequestAndVerifyV3(t *testing.T) {
	var (
		smsReqPath string
		smsReqBody map[string]any
		smsReqUA   string

		confirmPath string
		confirmBody map[string]any
		confirmUA   string
	)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch {
		case strings.HasPrefix(r.URL.Path, "/auth/v2/confirmation/"):
			smsReqPath = r.URL.Path
			smsReqUA = r.Header.Get("User-Agent")
			_ = json.Unmarshal(raw, &smsReqBody)
			w.WriteHeader(http.StatusOK)
		case strings.HasPrefix(r.URL.Path, "/auth/v3/auth/"):
			confirmPath = r.URL.Path
			confirmUA = r.Header.Get("User-Agent")
			_ = json.Unmarshal(raw, &confirmBody)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"operatorId":74,"tokenType":"Bearer","accessToken":"SAME_TOK","refreshToken":"SAME_TOK"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	logger := &captureLogger{}
	c := newTestClient(
		handler,
		WithCredentials(Credentials{UUID: "uuid-sms"}),
		WithLogger(logger),
	)

	contract := Contract{
		OperatorID:   74,
		AccountID:    "2000002",
		Address:      "ул. Пушкина 1",
		ProfileID:    "", // must be omitted!
		SubscriberID: "123456",
		PlaceID:      nil, // must be omitted!
	}

	if err := c.RequestSMSCode(context.Background(), "+7 (999) 111-22-33", contract); err != nil {
		t.Fatalf("RequestSMSCode failed: %v", err)
	}
	if smsReqPath != "/auth/v2/confirmation/9991112233" {
		t.Fatalf("unexpected SMS request path: %q", smsReqPath)
	}
	if _, hasProfile := smsReqBody["profileId"]; hasProfile {
		t.Fatalf("profileId must be omitted when empty: %+v", smsReqBody)
	}
	if _, hasPlace := smsReqBody["placeId"]; hasPlace {
		t.Fatalf("placeId must be omitted when nil: %+v", smsReqBody)
	}
	if subStr, ok := smsReqBody["subscriberId"].(string); !ok || subStr != "123456" {
		t.Fatalf("subscriberId must be JSON string, got %T %v", smsReqBody["subscriberId"], smsReqBody["subscriberId"])
	}
	if !strings.Contains(smsReqUA, "| erth |") {
		t.Fatalf("expected erth brand UA for operator 74, got %q", smsReqUA)
	}

	tokens, err := c.VerifySMSCode(context.Background(), "+7 (999) 111-22-33", contract, "5432")
	if err != nil {
		t.Fatalf("VerifySMSCode failed: %v", err)
	}
	if confirmPath != "/auth/v3/auth/9991112233/confirmation" {
		t.Fatalf("unexpected confirm path: %q", confirmPath)
	}
	if _, hasProfile := confirmBody["profileId"]; hasProfile {
		t.Fatalf("profileId must be omitted in confirm body: %+v", confirmBody)
	}
	if confirmBody["confirm1"] != "5432" || confirmBody["confirm2"] != "5432" || confirmBody["login"] != "9991112233" {
		t.Fatalf("unexpected confirm body: %+v", confirmBody)
	}
	if subStr, ok := confirmBody["subscriberId"].(string); !ok || subStr != "123456" {
		t.Fatalf("confirm subscriberId must be string: %T %v", confirmBody["subscriberId"], confirmBody["subscriberId"])
	}
	if !strings.Contains(confirmUA, "| erth |") {
		t.Fatalf("expected erth brand UA on confirm, got %q", confirmUA)
	}
	if tokens.AccessToken != "SAME_TOK" || tokens.RefreshToken != "SAME_TOK" || tokens.OperatorID != 74 {
		t.Fatalf("unexpected SMS tokens: %+v", tokens)
	}

	logText := logger.Text()
	for _, secret := range []string{"9991112233", "5432", "SAME_TOK"} {
		if strings.Contains(logText, secret) {
			t.Fatalf("secret %q leaked into SMS logs:\n%s", secret, logText)
		}
	}
}

func TestAuthErrorMappingPrecedenceAndSanitization(t *testing.T) {
	longMsg := "  Доступ\x00запрещён\n\t" + strings.Repeat("а", 250)
	longMsgJSON, _ := json.Marshal(map[string]string{"errorCode": "403", "errorMessage": longMsg})
	cases := []struct {
		name        string
		status      int
		contentType string
		body        string
		wantKey     string
		wantHasMsg  bool
	}{
		{"406-invalid-code", 406, "application/json", `{"errorCode":"3001"}`, AuthErrInvalidCode, false},
		{"406-text-plain-json", 406, "text/plain; charset=utf-8", `{"errorCode":"3001"}`, AuthErrInvalidCode, false},
		{"errorCode-3002-beats-400", 400, "application/json", `{"errorCode":"3002"}`, AuthErrInvalidCode, false},
		{"errorCode-3002-beats-409", 409, "application/json", `{"errorCode":"3002"}`, AuthErrInvalidCode, false},
		{"503-planned-work-beats-3002", 503, "application/json", `{"errorCode":"3002"}`, AuthErrPlannedWork, false},
		{"502-planned-work", 502, "application/json", `{}`, AuthErrPlannedWork, false},
		{"504-planned-work", 504, "application/json", `{}`, AuthErrPlannedWork, false},
		{"400-invalid-login", 400, "application/json", `{"errorCode":"400"}`, AuthErrInvalidLogin, false},
		{"429-limit-exceeded", 429, "application/json", `{}`, AuthErrLimitExceeded, false},
		{"401-unauthorized", 401, "text/plain", `Unauthorized`, AuthErrUnauthorized, false},
		{"403-operator-refused-with-sanitized-msg", 403, "application/json", string(longMsgJSON), AuthErrOperatorRefused, true},
		{"409-contract-problem-with-msg", 409, "application/json", `{"errorCode":"409","errorMessage":"Договор\r\nзаблокирован"}`, AuthErrContractProblem, true},
		{"waf-blocked", 403, "text/html", fixtureShape1, AuthErrWAFBlocked, false},
	}

	contract := Contract{OperatorID: 1, Address: "Addr", SubscriberID: "1"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})

			c := newTestClient(handler)
			_, err := c.VerifySMSCode(context.Background(), "9990000001", contract, "1111")
			ae := assertAuthErrorKey(t, err, tc.wantKey)
			if tc.wantHasMsg {
				if ae.OperatorMessage == "" {
					t.Fatalf("expected sanitized OperatorMessage, got empty")
				}
				if len([]rune(ae.OperatorMessage)) > operatorTextLimit {
					t.Fatalf("OperatorMessage exceeds %d runes: %d", operatorTextLimit, len([]rune(ae.OperatorMessage)))
				}
				if strings.ContainsAny(ae.OperatorMessage, "\x00\r\n\t") {
					t.Fatalf("OperatorMessage contains control chars: %q", ae.OperatorMessage)
				}
			} else if ae.OperatorMessage != "" {
				t.Fatalf("unexpected OperatorMessage for key %s: %q", ae.Key, ae.OperatorMessage)
			}
		})
	}

	// Transport failure maps to cannot_connect.
	failClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return nil, errors.New("dial tcp: connection refused")
		}),
	}
	c := NewClient(WithBaseURL(mockBaseURL), WithHTTPClient(failClient))
	_, err := c.VerifySMSCode(context.Background(), "9990000001", contract, "1111")
	_ = assertAuthErrorKey(t, err, AuthErrCannotConnect)
}

func TestQueryLoginSubscriber(t *testing.T) {
	t.Run("single-subscriber-resolves-brand", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/rest/v3/subscriber-places" || r.URL.RawQuery != "" {
				t.Fatalf("unexpected path/query: %s?%s", r.URL.Path, r.URL.RawQuery)
			}
			if r.Header.Get("Authorization") != "Bearer TOKEN_123" {
				t.Fatalf("missing Bearer header")
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[
				{"id":10,"place":{"id":100,"operatorId":74},"subscriber":{"id":500,"name":"Иван","accountId":"ACC-1"}},
				{"id":11,"place":{"id":101,"operatorId":74},"subscriber":{"id":500,"name":"Иван","accountId":"ACC-1"}}
			]}`))
		})

		c := newTestClient(handler, WithCredentials(Credentials{AccessToken: "TOKEN_123", UUID: "u"}))
		res, err := c.QueryLoginSubscriber(context.Background())
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if res.Subscriber.ID != "500" || res.Subscriber.Name != "Иван" || res.Subscriber.AccountID != "ACC-1" {
			t.Fatalf("unexpected subscriber: %+v", res.Subscriber)
		}
		if res.OperatorID != 74 || res.Brand == nil || *res.Brand != BrandSmartDomru {
			t.Fatalf("unexpected brand resolution: op=%d brand=%+v", res.OperatorID, res.Brand)
		}
		if len(res.Places) != 2 {
			t.Fatalf("expected 2 places, got %d", len(res.Places))
		}
	})

	t.Run("no-contracts-when-empty", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[]}`))
		})

		c := newTestClient(handler, WithCredentials(Credentials{AccessToken: "T"}))
		_, err := c.QueryLoginSubscriber(context.Background())
		_ = assertAuthErrorKey(t, err, AuthErrNoContracts)
	})

	t.Run("unknown-account-when-multiple-subscribers", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[
				{"id":10,"place":{"id":100,"operatorId":1},"subscriber":{"id":500,"name":"A"}},
				{"id":11,"place":{"id":101,"operatorId":1},"subscriber":{"id":501,"name":"B"}}
			]}`))
		})

		c := newTestClient(handler, WithCredentials(Credentials{AccessToken: "T"}))
		_, err := c.QueryLoginSubscriber(context.Background())
		_ = assertAuthErrorKey(t, err, AuthErrUnknownAccount)
	})

	t.Run("401-maps-to-unauthorized", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		})

		c := newTestClient(handler, WithCredentials(Credentials{AccessToken: "BAD"}))
		_, err := c.QueryLoginSubscriber(context.Background())
		_ = assertAuthErrorKey(t, err, AuthErrUnauthorized)
		if !IsUnauthorized(err) {
			t.Fatalf("expected IsUnauthorized(err) to be true through AuthError unwrap")
		}
	})
}

func assertAuthErrorKey(t *testing.T, err error, wantKey string) *AuthError {
	t.Helper()
	if err == nil {
		t.Fatalf("expected AuthError(%q), got nil", wantKey)
	}
	var ae *AuthError
	if !errors.As(err, &ae) {
		t.Fatalf("expected *AuthError, got %T: %v", err, err)
	}
	if ae.Key != wantKey {
		t.Fatalf("AuthError.Key = %q, want %q (err=%v)", ae.Key, wantKey, err)
	}
	return ae
}

func TestRefreshSession(t *testing.T) {
	traceparentRe := regexp.MustCompile(`^00-[0-9a-f]{32}-[0-9a-f]{16}-01$`)

	t.Run("success-with-brand-ua-gzip-and-bearer-header", func(t *testing.T) {
		var captured http.Header
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != refreshSessionPath {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}
			captured = r.Header.Clone()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			_, _ = gz.Write([]byte(`{"operatorId":1,"tokenType":"Bearer","accessToken":"fresh-access-123","refreshToken":"fresh-refresh-456"}`))
			_ = gz.Close()
		})

		logger := &captureLogger{}
		c := newTestClient(handler, WithLogger(logger))
		brand := BrandMyHome
		tokens, err := c.RefreshSession(context.Background(), Credentials{
			AccessToken:  "old-access-secret",
			RefreshToken: "old-refresh-secret",
			AccountID:    "ACC-99",
			OperatorID:   1,
			UUID:         "uuid-refresh-1",
			Brand:        &brand,
			Device:       DeviceProfile{Manufacturer: "Google", Model: "Pixel 9"},
		})
		if err != nil {
			t.Fatalf("RefreshSession failed: %v", err)
		}
		if tokens.AccessToken != "fresh-access-123" || tokens.RefreshToken != "fresh-refresh-456" {
			t.Fatalf("unexpected tokens: %+v", tokens)
		}
		if captured.Get("Bearer") != "old-refresh-secret" {
			t.Fatalf("expected Bearer refresh header, got %q", captured.Get("Bearer"))
		}
		if captured.Get("Authorization") != "" {
			t.Fatalf("refresh path must not send Authorization header, got %q", captured.Get("Authorization"))
		}
		if captured.Get("Operator") != "1" {
			t.Fatalf("expected Operator: 1, got %q", captured.Get("Operator"))
		}
		if captured.Get("Accept-Encoding") != "gzip" {
			t.Fatalf("expected Accept-Encoding: gzip, got %q", captured.Get("Accept-Encoding"))
		}
		if !traceparentRe.MatchString(captured.Get("traceparent")) {
			t.Fatalf("invalid traceparent: %q", captured.Get("traceparent"))
		}
		if !strings.Contains(captured.Get("User-Agent"), "Google Pixel 9 | Android 16 | ntk | 9.13.0 (91300000) | ACC-99 | 1 | uuid-refresh-1 | null") {
			t.Fatalf("unexpected 9.13.0 UA: %q", captured.Get("User-Agent"))
		}
		logText := logger.Text()
		for _, secret := range []string{"old-access-secret", "old-refresh-secret", "fresh-access-123", "fresh-refresh-456"} {
			if strings.Contains(logText, secret) {
				t.Fatalf("secret %q leaked into logs:\n%s", secret, logText)
			}
		}
	})

	t.Run("skips-when-refresh-empty-or-equal-to-access", func(t *testing.T) {
		var hits atomic.Int32
		c := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))

		for _, creds := range []Credentials{
			{AccessToken: "tok", RefreshToken: ""},
			{AccessToken: "same-tok", RefreshToken: "same-tok"},
		} {
			if _, err := c.RefreshSession(context.Background(), creds); !errors.Is(err, ErrTokenExpired) {
				t.Fatalf("expected ErrTokenExpired, got %v", err)
			}
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 network calls when refresh token unavailable, got %d", hits.Load())
		}
	})

	t.Run("409-returns-ErrTokenExpired", func(t *testing.T) {
		c := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"errorMessage":"sensitive-raw-body-leak-check"}`))
		}))
		_, err := c.RefreshSession(context.Background(), Credentials{
			AccessToken:  "old-access",
			RefreshToken: "expired-refresh-secret",
			OperatorID:   74,
			UUID:         "u-409",
		})
		if !errors.Is(err, ErrTokenExpired) {
			t.Fatalf("expected ErrTokenExpired on 409, got %v", err)
		}
		if strings.Contains(err.Error(), "sensitive-raw-body-leak-check") || strings.Contains(err.Error(), "expired-refresh-secret") {
			t.Fatalf("409 error leaked raw body or token: %v", err)
		}
	})

	t.Run("waf-detection-and-no-body-leak-on-500", func(t *testing.T) {
		cWAF := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(fixtureShape1))
		}))
		_, err := cWAF.RefreshSession(context.Background(), Credentials{
			AccessToken:  "old-access",
			RefreshToken: "ref-waf-secret",
			OperatorID:   74,
			UUID:         "u-waf",
		})
		if !IsServicePipeBlock(err) {
			t.Fatalf("expected ServicePipeBlockError, got %v", err)
		}
		if strings.Contains(err.Error(), "ref-waf-secret") {
			t.Fatalf("WAF error leaked refresh token: %v", err)
		}

		c500 := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"detail":"SUPER_SECRET_INTERNAL_TRACE_XYZ"}`))
		}))
		_, err = c500.RefreshSession(context.Background(), Credentials{
			AccessToken:  "old-access",
			RefreshToken: "ref-500-secret",
			OperatorID:   74,
			UUID:         "u-500",
		})
		if err == nil || ErrorStatus(err) != http.StatusInternalServerError {
			t.Fatalf("expected 500 error, got %v", err)
		}
		if strings.Contains(err.Error(), "SUPER_SECRET_INTERNAL_TRACE_XYZ") || strings.Contains(err.Error(), "ref-500-secret") {
			t.Fatalf("500 error leaked body or token: %v", err)
		}
	})
}
