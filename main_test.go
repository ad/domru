package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ad/domru/config"
	"github.com/ad/domru/handlers"
)

func makeTestJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func newTestServer(t *testing.T, upstream http.Handler) (*config.Store, *handlers.Handler, *http.ServeMux, func()) {
	t.Helper()
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			upstream.ServeHTTP(rec, req)
			return rec.Result(), nil
		}),
	}
	store := config.NewStore(filepath.Join(t.TempDir(), "account.json"))
	h := handlers.NewHandlers(store, templateFs)
	h.SetAPIBaseURL("https://mock.domru.test")
	h.SetHTTPClient(client)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	return store, h, mux, func() {}
}

func TestHomePage_RedirectsWhenEmptyAndRendersMultiAccount(t *testing.T) {
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch r.URL.Path {
		case handlers.API_CAMERAS:
			if auth == "Bearer tok-a" {
				_, _ = w.Write([]byte(`{"data":[{"ID":101,"Name":"Cam A","IsActive":1}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"ID":202,"Name":"Cam B","IsActive":1}]}`))
		case handlers.API_SUBSCRIBER_PLACES:
			if auth == "Bearer tok-a" {
				_, _ = w.Write([]byte(`{"data":[{"id":1,"place":{"id":1001,"address":{"visibleAddress":"Addr A"},"accessControls":[{"id":11,"name":"Подъезд A"}]}}]}`))
				return
			}
			// Account B has empty accessControls to verify template doesn't panic.
			_, _ = w.Write([]byte(`{"data":[{"id":2,"place":{"id":2002,"address":{"visibleAddress":"Addr B"},"accessControls":[]}}]}`))
		case handlers.API_FINANCES:
			if auth == "Bearer tok-a" {
				_, _ = w.Write([]byte(`{"balance":150.5,"blockType":"NONE","blocked":false}`))
				return
			}
			// Simulate partial error for Account B finances.
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`internal error`))
		default:
			http.NotFound(w, r)
		}
	})

	store, _, mux, cleanup := newTestServer(t, upstream)
	defer cleanup()

	// 0 accounts -> redirects to /login.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Fatalf("expected 303 -> /login, got %d %q", rec.Code, rec.Header().Get("Location"))
	}

	accA, err := store.Add(config.Account{ID: "aaaa1111-2222-3333-4444-555566667777", Name: "Home A", Login: 79111111111, Operator: 2, Token: "tok-a", RefreshToken: "ref-a", UUID: "uuid-a", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	accB, err := store.Add(config.Account{ID: "bbbb1111-2222-3333-4444-555566667777", Name: "Office B", Login: 79222222222, Operator: 3, Token: "tok-b", RefreshToken: "ref-b", UUID: "uuid-b", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}

	req = httptest.NewRequest(http.MethodGet, "/", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"Home A",
		"Office B",
		"Addr A",
		"Addr B",
		"Cam A",
		"Cam B",
		"domru_open_door_aaaa1111_1001_11:",
		"snapshot?placeID=1001&amp;accessControlID=11&amp;accountID=" + accA.ID,
		"stream?cameraID=101&amp;placeID=1001&amp;accountID=" + accA.ID,
		"stream?cameraID=202&amp;accountID=" + accB.ID,
		"+ Добавить аккаунт",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("home.html missing %q", want)
		}
	}
	// Ensure UUID hyphens never leak into Home Assistant rest_command slug.
	if strings.Contains(body, "domru_open_door_aaaa1111-") {
		t.Errorf("HA rest_command slug contains invalid hyphen")
	}
}

func TestConcurrentPerAccountCredentialIsolation(t *testing.T) {
	var mismatch atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		op := r.Header.Get("Operator")
		ua := r.Header.Get("User-Agent")

		switch auth {
		case "Bearer tok-a":
			if op != "10" || !strings.Contains(ua, "| 10 | uuid-a |") {
				mismatch.Add(1)
			}
			switch r.URL.Path {
			case handlers.API_CAMERAS:
				_, _ = w.Write([]byte(`{"data":[{"ID":101,"Name":"Cam A","IsActive":1}]}`))
			case handlers.API_SUBSCRIBER_PLACES:
				_, _ = w.Write([]byte(`{"data":[{"id":1,"place":{"id":1001,"address":{"visibleAddress":"Addr A"}}}]}`))
			case handlers.API_FINANCES:
				_, _ = w.Write([]byte(`{"balance":100}`))
			}
		case "Bearer tok-b":
			if op != "20" || !strings.Contains(ua, "| 20 | uuid-b |") {
				mismatch.Add(1)
			}
			switch r.URL.Path {
			case handlers.API_CAMERAS:
				_, _ = w.Write([]byte(`{"data":[{"ID":202,"Name":"Cam B","IsActive":1}]}`))
			case handlers.API_SUBSCRIBER_PLACES:
				_, _ = w.Write([]byte(`{"data":[{"id":2,"place":{"id":2002,"address":{"visibleAddress":"Addr B"}}}]}`))
			case handlers.API_FINANCES:
				_, _ = w.Write([]byte(`{"balance":200}`))
			}
		default:
			mismatch.Add(1)
			http.Error(w, "unexpected auth: "+auth, http.StatusUnauthorized)
		}
	})

	store, _, mux, cleanup := newTestServer(t, upstream)
	defer cleanup()

	accA, _ := store.Add(config.Account{Name: "A", Login: 79111111111, Operator: 10, Token: "tok-a", UUID: "uuid-a", Enabled: true})
	accB, _ := store.Add(config.Account{Name: "B", Login: 79222222222, Operator: 20, Token: "tok-b", UUID: "uuid-b", Enabled: true})

	// Fire concurrent requests across both accounts and aggregated endpoints.
	var wg sync.WaitGroup
	paths := []string{
		"/cameras",
		"/cameras?accountID=" + accA.ID,
		"/cameras?accountID=" + accB.ID,
		"/cameras?accountID=all",
		"/places?accountID=all",
		"/finances?accountID=all",
	}
	for range 20 {
		for _, p := range paths {
			wg.Add(1)
			go func(path string) {
				defer wg.Done()
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				if rec.Code != http.StatusOK {
					t.Errorf("%s failed: %d %s", path, rec.Code, rec.Body.String())
				}
			}(p)
		}
	}
	wg.Wait()

	if mismatch.Load() != 0 {
		t.Fatalf("detected %d cross-account header mismatches!", mismatch.Load())
	}

	// Verify backward-compatible default /cameras returns {"data":[...]} for primary (A).
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/cameras", nil))
	var legacyCams handlers.Cameras
	if err := json.Unmarshal(rec.Body.Bytes(), &legacyCams); err != nil || len(legacyCams.Data) != 1 || legacyCams.Data[0].ID != 101 {
		t.Fatalf("expected legacy primary cameras response, got %s", rec.Body.String())
	}

	// Verify /cameras?accountID=all returns deterministic ordered array [A, B].
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/cameras?accountID=all", nil))
	var aggCams []handlers.AggregatedCamera
	if err := json.Unmarshal(rec.Body.Bytes(), &aggCams); err != nil {
		t.Fatalf("unmarshal agg cameras: %v", err)
	}
	if len(aggCams) != 2 || aggCams[0].AccountID != accA.ID || aggCams[1].AccountID != accB.ID {
		t.Fatalf("unexpected aggregated cameras: %+v", aggCams)
	}
}

func TestActionEndpoints_ExplicitAndImplicitMultiAccountRouting(t *testing.T) {
	testJPG := makeTestJPEG(t)
	var mu sync.Mutex
	var lastStreamQuery string
	var lastStreamUA string
	var lastStreamAuth string

	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch {
		case r.URL.Path == handlers.API_SUBSCRIBER_PLACES:
			if auth == "Bearer tok-a" {
				_, _ = w.Write([]byte(`{"data":[{"id":1,"place":{"id":1001}}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":2,"place":{"id":2002}}]}`))
		case r.URL.Path == handlers.API_CAMERAS:
			if auth == "Bearer tok-a" {
				_, _ = w.Write([]byte(`{"data":[{"ID":101,"Name":"A"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"ID":202,"Name":"B"}]}`))
		case r.URL.Path == "/rest/v1/places/2002/accesscontrols/22/actions":
			if auth != "Bearer tok-b" {
				http.Error(w, "wrong account for door", http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"status":"opened-by-b"}`))
		case r.URL.Path == "/rest/v1/places/2002/accesscontrols/22/videosnapshots":
			if auth != "Bearer tok-b" {
				http.Error(w, "wrong account for snapshot", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(testJPG)
		case r.URL.Path == "/rest/v1/forpost/cameras/202/video":
			mu.Lock()
			lastStreamQuery = r.URL.RawQuery
			lastStreamUA = r.Header.Get("User-Agent")
			lastStreamAuth = auth
			mu.Unlock()
			if auth != "Bearer tok-b" {
				http.Error(w, "wrong account for stream", http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"data":{"URL":"https://stream.example/cam202.m3u8"}}`))
		case r.URL.Path == "/rest/v1/places/2002/events":
			if auth != "Bearer tok-b" {
				http.Error(w, "wrong account for events", http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"ev-1","placeId":2002,"message":"Ring"}]}`))
		default:
			http.NotFound(w, r)
		}
	})

	store, _, mux, cleanup := newTestServer(t, upstream)
	defer cleanup()

	_, _ = store.Add(config.Account{Name: "A", Login: 79111111111, Operator: 10, Token: "tok-a", UUID: "uuid-a", Enabled: true})
	accB, _ := store.Add(config.Account{Name: "B", Login: 79222222222, Operator: 20, Token: "tok-b", UUID: "uuid-b", Enabled: true})

	// Explicit ?accountID=<B> on /door, /snapshot, /stream, /events, /events/last.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/door?placeID=2002&accessControlID=22&accountID="+accB.ID, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "opened-by-b") {
		t.Fatalf("explicit door failed: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/snapshot?placeID=2002&accessControlID=22&accountID="+accB.ID, nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), testJPG) {
		t.Fatalf("explicit snapshot failed: %d len=%d", rec.Code, rec.Body.Len())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stream?cameraID=202&placeID=2002&accountID="+accB.ID+"&quality=hd", nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://stream.example/cam202.m3u8" {
		t.Fatalf("explicit stream failed: %d loc=%q body=%s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	mu.Lock()
	if strings.Contains(lastStreamQuery, "placeID") || strings.Contains(lastStreamQuery, "accountID") || !strings.Contains(lastStreamQuery, "quality=hd") {
		t.Fatalf("unexpected upstream stream query: %q", lastStreamQuery)
	}
	if !strings.Contains(lastStreamUA, "| 20 | uuid-b | 2002") || lastStreamAuth != "Bearer tok-b" {
		t.Fatalf("unexpected upstream stream headers: auth=%q ua=%q", lastStreamAuth, lastStreamUA)
	}
	mu.Unlock()

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/events/last?placeID=2002&accountID="+accB.ID, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ev-1"`) {
		t.Fatalf("explicit last event failed: %d %s", rec.Code, rec.Body.String())
	}

	// Warm ownership cache via ?accountID=all, then call /door and /stream WITHOUT accountID!
	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/places?accountID=all", nil))
	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/cameras?accountID=all", nil))

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/door?placeID=2002&accessControlID=22", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "opened-by-b") {
		t.Fatalf("implicit door routing to B failed: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stream?cameraID=202", nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://stream.example/cam202.m3u8" {
		t.Fatalf("implicit stream routing to B failed: %d %s", rec.Code, rec.Body.String())
	}
}

func TestWebLoginFlow_AddsMultipleAccounts(t *testing.T) {
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/auth/v2/login/"):
			phone := strings.TrimPrefix(r.URL.Path, "/auth/v2/login/")
			ua := r.Header.Get("User-Agent")
			if strings.Contains(ua, "| | 1") {
				t.Errorf("empty UUID sent in User-Agent during login: %q", ua)
			}
			_, _ = fmt.Fprintf(w, `[{"operatorId":2,"subscriberId":10,"accountId":"ctr-%s","placeId":500,"address":"Addr %s","profileId":"prof-%s"}]`, phone, phone, phone)
		case strings.HasPrefix(r.URL.Path, "/auth/v2/confirmation/"):
			w.WriteHeader(http.StatusOK)
		case strings.HasPrefix(r.URL.Path, "/auth/v2/auth/") && strings.HasSuffix(r.URL.Path, "/confirmation"):
			body, _ := io.ReadAll(r.Body)
			var req handlers.ConfirmRequest
			_ = json.Unmarshal(body, &req)
			_, _ = fmt.Fprintf(w, `{"operatorId":2,"tokenType":"Bearer","accessToken":"access-%s","refreshToken":"refresh-%s"}`, req.Login, req.Login)
		default:
			http.NotFound(w, r)
		}
	})

	store, _, mux, cleanup := newTestServer(t, upstream)
	defer cleanup()

	sessionRe := regexp.MustCompile(`session=([0-9a-f-]+)`)
	inputSessionRe := regexp.MustCompile(`name="session"\s+value="([0-9a-f-]+)"`)

	doLogin := func(phone string) {
		form := url.Values{"phone": {phone}}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /login failed: %d %s", rec.Code, rec.Body.String())
		}
		m := sessionRe.FindStringSubmatch(rec.Body.String())
		if len(m) < 2 {
			t.Fatalf("session ID not found in accounts.html: %s", rec.Body.String())
		}
		sessionID := m[1]

		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/login/address?phone="+phone+"&index=0&session="+sessionID, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /login/address failed: %d %s", rec.Code, rec.Body.String())
		}
		if sm := inputSessionRe.FindStringSubmatch(rec.Body.String()); len(sm) < 2 || sm[1] != sessionID {
			t.Fatalf("session input missing in sms.html: %s", rec.Body.String())
		}

		smsForm := url.Values{"phone": {phone}, "index": {"0"}, "session": {sessionID}, "code": {"1234"}}
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, "/sms", strings.NewReader(smsForm.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
			t.Fatalf("POST /sms expected 303 -> /, got %d loc=%q body=%s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
		}
	}

	doLogin("79111111111")
	doLogin("79222222222")

	accounts := store.List()
	if len(accounts) != 2 {
		t.Fatalf("expected 2 saved accounts, got %d", len(accounts))
	}
	if accounts[0].Token != "access-79111111111" || accounts[1].Token != "access-79222222222" {
		t.Fatalf("unexpected saved tokens: %+v", accounts)
	}
	if accounts[0].UUID == "" || accounts[1].UUID == "" || accounts[0].UUID == accounts[1].UUID {
		t.Fatalf("expected unique non-empty UUIDs: %+v", accounts)
	}
}

func TestAutoRefreshOn409AndStartupRefresh(t *testing.T) {
	var refreshCalls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case handlers.API_REFRESH_SESSION:
			refreshCalls.Add(1)
			if r.Header.Get("Bearer") == "expired-ref" {
				w.WriteHeader(http.StatusConflict)
				return
			}
			_, _ = w.Write([]byte(`{"accessToken":"fresh-tok","refreshToken":"fresh-ref"}`))
		case handlers.API_CAMERAS:
			if r.Header.Get("Authorization") != "Bearer fresh-tok" {
				w.WriteHeader(http.StatusConflict)
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"ID":77,"Name":"Refreshed Cam","IsActive":1}]}`))
		default:
			http.NotFound(w, r)
		}
	})

	store, h, mux, cleanup := newTestServer(t, upstream)
	defer cleanup()

	acc, _ := store.Add(config.Account{Name: "A", Login: 79111111111, Operator: 2, Token: "stale-tok", RefreshToken: "valid-ref", UUID: "uuid-a", Enabled: true})

	// Concurrent requests hitting 409 should trigger only ONE refresh and succeed.
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/cameras?accountID="+acc.ID, nil))
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Refreshed Cam") {
				t.Errorf("auto-refresh request failed: %d %s", rec.Code, rec.Body.String())
			}
		}()
	}
	wg.Wait()

	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 refresh call under concurrent 409s, got %d", got)
	}
	updated, _ := store.Get(acc.ID)
	if updated.Token != "fresh-tok" || updated.RefreshToken != "fresh-ref" {
		t.Fatalf("expected refreshed tokens persisted, got %+v", updated)
	}

	// Failed refresh (409) during RefreshAllAccounts must NOT corrupt stored tokens.
	accBad, _ := store.Add(config.Account{Name: "Bad", Login: 79222222222, Operator: 2, Token: "keep-tok", RefreshToken: "expired-ref", UUID: "uuid-b", Enabled: true})
	h.RefreshAllAccounts(context.Background())
	afterBad, _ := store.Get(accBad.ID)
	if afterBad.Token != "keep-tok" || afterBad.RefreshToken != "expired-ref" {
		t.Fatalf("failed refresh corrupted tokens: %+v", afterBad)
	}
}

func TestAccountsRESTAPI(t *testing.T) {
	store, _, mux, cleanup := newTestServer(t, http.NotFoundHandler())
	defer cleanup()

	// Empty list returns [] (not null).
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/accounts", nil))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("expected [], got %d %q", rec.Code, rec.Body.String())
	}

	// POST /accounts defaults enabled=true, auto-generates uuid, hides tokens.
	createBody := `{"name":"Main","login":79111111111,"operator":2,"token":"secret-tok","refresh_token":"secret-ref"}`
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/accounts", strings.NewReader(createBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "secret-tok") || strings.Contains(rec.Body.String(), "secret-ref") {
		t.Fatalf("API leaked secrets: %s", rec.Body.String())
	}
	var created handlers.AccountSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if !created.Enabled || !created.Primary || created.UUID == "" {
		t.Fatalf("unexpected created account summary: %+v", created)
	}

	// PUT /accounts/{id} renames in place keeping Primary=true.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/accounts/"+created.ID, strings.NewReader(`{"name":"Renamed"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on PUT, got %d %s", rec.Code, rec.Body.String())
	}
	var updated handlers.AccountSummary
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if updated.Name != "Renamed" || !updated.Primary {
		t.Fatalf("unexpected updated summary: %+v", updated)
	}

	// Disable and re-enable via POST /accounts/{id}/disable & /enable.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/accounts/"+created.ID+"/disable", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("disable failed: %d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/accounts/"+created.ID+"/enable", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("enable failed: %d", rec.Code)
	}

	// DELETE /accounts/{id} -> 204.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/accounts/"+created.ID, nil))
	if rec.Code != http.StatusNoContent || len(store.List()) != 0 {
		t.Fatalf("delete failed: %d len=%d", rec.Code, len(store.List()))
	}
}
