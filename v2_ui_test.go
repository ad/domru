package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ad/domru/config"
	"github.com/ad/domru/proptech"
)

func extractHiddenInput(t *testing.T, htmlBody, name string) string {
	t.Helper()
	re := regexp.MustCompile(`name="` + regexp.QuoteMeta(name) + `"\s+value="([^"]+)"`)
	m := re.FindStringSubmatch(htmlBody)
	if len(m) < 2 {
		t.Fatalf("hidden input %q not found in HTML:\n%s", name, htmlBody)
	}
	return m[1]
}

func assertNoExternalCDN(t *testing.T, htmlBody string) {
	t.Helper()
	cdnRe := regexp.MustCompile(`(?i)<(?:script|link)[^>]+(?:src|href)\s*=\s*["']https?://`)
	if loc := cdnRe.FindString(htmlBody); loc != "" {
		t.Fatalf("template must not reference external CDN assets, found: %s", loc)
	}
}

func TestUILogin_GETAndZeroCDN(t *testing.T) {
	_, _, mux := newV2TestEnv(t, http.NotFoundHandler())

	req := httptest.NewRequest(http.MethodGet, "/login", nil)
	req.Header.Set("X-Ingress-Path", "/api/hassio_ingress/tok123/")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /login status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	assertNoExternalCDN(t, body)

	for _, want := range []string{
		`<meta name="domru-base" content="/api/hassio_ingress/tok123">`,
		`action="/api/hassio_ingress/tok123/login"`,
		`action="/api/hassio_ingress/tok123/login/token"`,
		`href="/api/hassio_ingress/tok123/"`,
		"Телефон / Договор",
		"По токену",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("login.html missing %q", want)
		}
	}
	if strings.Contains(body, "/api/hassio_ingress/tok123//") {
		t.Errorf("login.html contains double slash after Ingress prefix")
	}
}

func TestUILogin_PasswordFlow_HTTP200(t *testing.T) {
	var sawPasswordReq atomic.Bool
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/auth/v2/login/55001234":
			if r.Header.Get("Authorization") != "" {
				t.Errorf("pre-auth GET /auth/v2/login must not send Authorization")
			}
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPost && r.URL.Path == "/auth/v2/auth/55001234/password":
			if r.Header.Get("Authorization") != "" {
				t.Errorf("pre-auth POST password must not send Authorization")
			}
			raw, _ := io.ReadAll(r.Body)
			var payload struct {
				Login     string `json:"login"`
				Timestamp string `json:"timestamp"`
				Hash1     string `json:"hash1"`
				Hash2     string `json:"hash2"`
			}
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Fatalf("unmarshal password payload: %v", err)
			}
			if payload.Hash1 == proptech.HashPassword("bad-secret-pass") {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotAcceptable)
				_, _ = w.Write([]byte(`{"errorCode":"3001"}`))
				return
			}
			if payload.Login != "55001234" || payload.Hash1 != proptech.HashPassword("good-secret-pass") || payload.Hash2 == "" || payload.Timestamp == "" {
				t.Errorf("unexpected password payload: %+v", payload)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			sawPasswordReq.Store(true)
			w.Header().Set("Content-Type", "application/json")
			// Password flow often returns refreshToken: null.
			_, _ = w.Write([]byte(`{"operatorId":1,"tokenType":"Bearer","accessToken":"pw-access-tok","refreshToken":null}`))

		case r.Method == http.MethodGet && r.URL.Path == "/rest/v3/subscriber-places":
			if r.Header.Get("Authorization") != "Bearer pw-access-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":1,"place":{"id":701,"operatorId":1,"address":{"visibleAddress":"ул. Ленина, 10"}},"subscriber":{"id":"88001","name":"Иван","accountId":"55001234"}}]}`))

		default:
			http.NotFound(w, r)
		}
	})

	store, _, mux := newV2TestEnv(t, upstream)

	// Step 1: POST /login -> 200 -> password.html
	form := url.Values{"phone": {"55001234"}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST /login status = %d, want 200", rec.Code)
	}
	pwHTML := rec.Body.String()
	assertNoExternalCDN(t, pwHTML)
	if !strings.Contains(pwHTML, `action="/login/password"`) {
		t.Fatalf("expected password.html form, got:\n%s", pwHTML)
	}
	sessionID := extractHiddenInput(t, pwHTML, "session")

	// Step 2a: Wrong password -> re-renders password.html with error and NO secret leak.
	badForm := url.Values{"session": {sessionID}, "phone": {"55001234"}, "password": {"bad-secret-pass"}}
	req = httptest.NewRequest(http.MethodPost, "/login/password", strings.NewReader(badForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("wrong password status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Неверный пароль") {
		t.Fatalf("expected Russian invalid password error, got:\n%s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "bad-secret-pass") {
		t.Fatalf("password leaked into rendered password.html!")
	}

	// Step 2b: Valid password -> redirects 303 -> / and persists account with ntk brand.
	okForm := url.Values{"session": {sessionID}, "phone": {"55001234"}, "password": {"good-secret-pass"}}
	req = httptest.NewRequest(http.MethodPost, "/login/password", strings.NewReader(okForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("POST /login/password got %d loc=%q body=%s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if !sawPasswordReq.Load() {
		t.Fatalf("expected POST /auth/v2/auth/55001234/password to be called")
	}

	accounts := store.List()
	if len(accounts) != 1 {
		t.Fatalf("expected 1 saved account, got %d", len(accounts))
	}
	acc := accounts[0]
	if acc.Token != "pw-access-tok" || acc.RefreshToken != "" || acc.Brand != "ntk" || acc.Operator != 1 || acc.SubscriberID != "88001" || acc.Name != "ул. Ленина, 10" {
		t.Fatalf("unexpected saved password account: %+v", acc)
	}
}

func TestUILogin_MultiContractPicker_HTTP300_AndSMSv3(t *testing.T) {
	var sawConfirmBody []byte
	var sawSMSv3Body []byte

	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/auth/v2/login/9135551234":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusMultipleChoices)
			_, _ = w.Write([]byte(`[
				{"operatorId":1,"accountId":"EG-100","address":"Новосибирск, ул. Мира 1","subscriberId":"1001"},
				{"operatorId":74,"accountId":"DR-200","address":"Пермь, ул. Попова 5","subscriberId":"2002"}
			]`))

		case r.Method == http.MethodPost && r.URL.Path == "/auth/v2/confirmation/9135551234":
			sawConfirmBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPost && r.URL.Path == "/auth/v3/auth/9135551234/confirmation":
			raw, _ := io.ReadAll(r.Body)
			var payload map[string]any
			_ = json.Unmarshal(raw, &payload)
			if payload["confirm1"] == "0000" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotAcceptable)
				_, _ = w.Write([]byte(`{"errorCode":"3002"}`))
				return
			}
			sawSMSv3Body = raw
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"operatorId":74,"tokenType":"Bearer","accessToken":"sms300-tok","refreshToken":"sms300-tok"}`))

		default:
			http.NotFound(w, r)
		}
	})

	store, _, mux := newV2TestEnv(t, upstream)

	// Step 1: Formatted 11-digit phone -> normalized to 10 digits -> 300 -> accounts.html
	form := url.Values{"phone": {"+7 (913) 555-12-34"}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST /login 300 status = %d", rec.Code)
	}
	accHTML := rec.Body.String()
	assertNoExternalCDN(t, accHTML)
	for _, want := range []string{"EG-100", "DR-200", "Электронный город", "Дом.ру", "Новосибирск, ул. Мира 1", "Пермь, ул. Попова 5"} {
		if !strings.Contains(accHTML, want) {
			t.Errorf("accounts.html missing %q", want)
		}
	}

	sessionRe := regexp.MustCompile(`session=([0-9a-f-]+)`)
	m := sessionRe.FindStringSubmatch(accHTML)
	if len(m) < 2 {
		t.Fatalf("session not found in accounts.html")
	}
	sessionID := m[1]

	// Step 2: Select contract index 1 via POST /login/address -> sms.html
	addrForm := url.Values{"phone": {"+7 (913) 555-12-34"}, "index": {"1"}, "session": {sessionID}}
	req = httptest.NewRequest(http.MethodPost, "/login/address", strings.NewReader(addrForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST /login/address status = %d", rec.Code)
	}
	if strings.Contains(string(sawConfirmBody), `"profileId"`) {
		t.Errorf("confirmation request should omit empty profileId, got: %s", string(sawConfirmBody))
	}
	smsHTML := rec.Body.String()
	assertNoExternalCDN(t, smsHTML)
	if !strings.Contains(smsHTML, "Пермь, ул. Попова 5") || !strings.Contains(smsHTML, `action="/sms"`) {
		t.Fatalf("unexpected sms.html:\n%s", smsHTML)
	}

	// Step 3a: Bad SMS code -> error on sms.html
	badSMS := url.Values{"session": {sessionID}, "index": {"1"}, "code": {"0000"}}
	req = httptest.NewRequest(http.MethodPost, "/sms", strings.NewReader(badSMS.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Неверный код из SMS") {
		t.Fatalf("expected invalid SMS code message, got %d: %s", rec.Code, rec.Body.String())
	}

	// Step 3b: Valid SMS code -> v3 confirmation with confirm1==confirm2 & string subscriberId
	okSMS := url.Values{"session": {sessionID}, "index": {"1"}, "code": {"4321"}}
	req = httptest.NewRequest(http.MethodPost, "/sms", strings.NewReader(okSMS.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("POST /sms got %d loc=%q body=%s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	var v3Payload map[string]any
	if err := json.Unmarshal(sawSMSv3Body, &v3Payload); err != nil {
		t.Fatalf("unmarshal v3 sms body: %v", err)
	}
	if v3Payload["confirm1"] != "4321" || v3Payload["confirm2"] != "4321" || v3Payload["subscriberId"] != "2002" {
		t.Fatalf("unexpected v3 sms confirmation payload: %+v", v3Payload)
	}

	accounts := store.List()
	if len(accounts) != 1 || accounts[0].Brand != "erth" || accounts[0].Operator != 74 || accounts[0].Token != "sms300-tok" {
		t.Fatalf("unexpected saved 300 account: %+v", accounts)
	}
}

func TestUILogin_SingleContractAutoSkip_HTTP307(t *testing.T) {
	var redirectFollowed atomic.Bool
	var smsRequested atomic.Bool

	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/auth/v2/login/9131112233":
			w.Header().Set("Location", "/should-not-follow")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTemporaryRedirect)
			_, _ = w.Write([]byte(`{"operatorId":1,"accountId":"EG-SINGLE","address":"ул. Красный проспект, 1","subscriberId":"777"}`))

		case r.URL.Path == "/should-not-follow":
			redirectFollowed.Store(true)
			w.WriteHeader(http.StatusInternalServerError)

		case r.Method == http.MethodPost && r.URL.Path == "/auth/v2/confirmation/9131112233":
			smsRequested.Store(true)
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPost && r.URL.Path == "/auth/v3/auth/9131112233/confirmation":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"operatorId":1,"tokenType":"Bearer","accessToken":"sms307-tok","refreshToken":"sms307-tok"}`))

		default:
			http.NotFound(w, r)
		}
	})

	store, _, mux := newV2TestEnv(t, upstream)

	// Step 1: POST /login -> 307 skips accounts.html directly to sms.html!
	form := url.Values{"phone": {"9131112233"}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST /login 307 status = %d", rec.Code)
	}
	if redirectFollowed.Load() {
		t.Fatalf("307 redirect must NOT be followed")
	}
	if !smsRequested.Load() {
		t.Fatalf("307 auto-skip must immediately request SMS code")
	}
	smsHTML := rec.Body.String()
	if !strings.Contains(smsHTML, `action="/sms"`) || !strings.Contains(smsHTML, "ул. Красный проспект, 1") {
		t.Fatalf("expected direct sms.html after 307, got:\n%s", smsHTML)
	}
	sessionID := extractHiddenInput(t, smsHTML, "session")

	// Step 2: Confirm SMS
	smsForm := url.Values{"session": {sessionID}, "index": {"0"}, "code": {"9999"}}
	req = httptest.NewRequest(http.MethodPost, "/sms", strings.NewReader(smsForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("POST /sms after 307 got %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}
	accounts := store.List()
	if len(accounts) != 1 || accounts[0].Brand != "ntk" || accounts[0].ContractID != "EG-SINGLE" {
		t.Fatalf("unexpected saved 307 account: %+v", accounts)
	}
}

func TestUILogin_DirectTokenAndErrors(t *testing.T) {
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/v3/subscriber-places":
			if r.Header.Get("Authorization") == "Bearer valid-secret-bearer-token" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[{"id":1,"place":{"id":900,"operatorId":1,"address":{"visibleAddress":"ул. Советская, 5"}},"subscriber":{"id":"5001","name":"Абонент","accountId":"NTK-5001"}}]}`))
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		case "/auth/v2/login/9000000000":
			w.WriteHeader(http.StatusNoContent)
		case "/auth/v2/login/9000000001":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<html><body><p id="REQUEST-ID">ID: sp-req-12345</p></body></html>`))
		default:
			http.NotFound(w, r)
		}
	})

	store, _, mux := newV2TestEnv(t, upstream)

	// Invalid token -> stays on login.html (token tab) and NEVER leaks token into HTML.
	badTokForm := url.Values{"token": {"super-invalid-token-secret-xyz"}, "refresh_token": {"super-invalid-refresh-xyz"}}
	req := httptest.NewRequest(http.MethodPost, "/login/token", strings.NewReader(badTokForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("invalid token status = %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "super-invalid-token-secret-xyz") || strings.Contains(body, "super-invalid-refresh-xyz") {
		t.Fatalf("token secret leaked into error HTML!")
	}
	if !strings.Contains(body, "401") {
		t.Errorf("expected 401/unauthorized error message in HTML")
	}

	// Valid token (with Bearer prefix) -> saves account and redirects 303 -> /
	okTokForm := url.Values{"token": {"Bearer valid-secret-bearer-token"}, "name": {"Мой Дом (токен)"}}
	req = httptest.NewRequest(http.MethodPost, "/login/token", strings.NewReader(okTokForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("valid token login got %d loc=%q body=%s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	accounts := store.List()
	if len(accounts) != 1 || accounts[0].Name != "Мой Дом (токен)" || accounts[0].Brand != "ntk" || accounts[0].Token != "valid-secret-bearer-token" {
		t.Fatalf("unexpected token-login account: %+v", accounts)
	}

	// Unregistered 204 & WAF 403 error messages on POST /login.
	for _, tc := range []struct {
		phone string
		want  string
	}{
		{"9000000000", "не найден"},
		{"9000000001", "ServicePipe WAF"},
	} {
		f := url.Values{"phone": {tc.phone}}
		r := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(f.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), tc.want) {
			t.Errorf("POST /login (%s) expected %q, got %d", tc.phone, tc.want, w.Code)
		}
	}
}

func TestUIHome_V2Dashboard_AllFeatures_Ingress_AndNoSecretLeak(t *testing.T) {
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/rest/v3/subscriber-places":
			if auth == "Bearer secret-tok-ntk" {
				_, _ = w.Write([]byte(`{"data":[{"id":1,"place":{"id":501,"operatorId":1,"address":{"visibleAddress":"ул. Гоголя, 15"}},"subscriber":{"id":"11","name":"NTK","accountId":"C-NTK"}}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":2,"place":{"id":602,"operatorId":74,"address":{"visibleAddress":"пр. Мира, 20"}},"subscriber":{"id":"22","name":"ERTH","accountId":"C-ERTH"}}]}`))

		case "/api/mh-payment/mobile/v1/finance":
			if r.URL.Query().Get("placeId") == "501" {
				// Nullable amountSum == null (9.11.0+ real-world shape).
				_, _ = w.Write([]byte(`{"data":{"balance":320.5,"amountSum":null,"blocked":false,"blockType":"NONE","company":"Новотелеком"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"balance":125.0,"amountSum":450.0,"targetDate":"2027-01-01","blocked":false,"blockType":"NONE"}}`))

		case "/rest/v1/places/501/accesscontrols":
			_, _ = w.Write([]byte(`{"data":[{"id":51,"name":"Подъезд 1","allowOpen":true,"entrances":[
				{"id":901,"name":"Главный вход","allowOpen":true,"externalCameraId":"cam-intercom-1"},
				{"id":902,"name":"Калитка","allowOpen":true,"externalCameraId":"cam-intercom-2"}
			]}]}`))
		case "/rest/v1/places/602/accesscontrols":
			_, _ = w.Write([]byte(`{"data":[{"id":62,"name":"Ворота","allowOpen":true,"externalCameraId":"cam-erth-1"}]}`))

		case "/rest/v1/places/501/cameras":
			_, _ = w.Write([]byte(`{"data":[{"id":"cam-place-1","name":"Квартира холл","previewAvailable":true}]}`))
		case "/rest/v2/places/501/public/cameras":
			_, _ = w.Write([]byte(`{"data":[{"id":"cam-public-1","name":"Двор парковка","previewAvailable":true}]}`))
		case "/rest/v1/places/501/screen-sections":
			_, _ = w.Write([]byte(`{"sections":[{"type":"ACCESS_CONTROL_CAMERA","entities":[{"accessControlId":999,"name":"Соседний подъезд 2","externalCameraId":"cam-neighbor-1","allowVideo":true,"serviceActivated":true}]}]}`))
		case "/api/mh-customer/mobile/v1/customers/places/501/settings/screens":
			_, _ = w.Write([]byte(`{"screens":[{"type":"PUBLIC_CAMERAS","hidden":[{"id":"cam-public-1"}]}]}`))

		case "/rest/v1/places/602/cameras", "/rest/v2/places/602/public/cameras":
			_, _ = w.Write([]byte(`{"data":[]}`))
		case "/rest/v1/places/602/screen-sections":
			_, _ = w.Write([]byte(`{"sections":[]}`))
		case "/api/mh-customer/mobile/v1/customers/places/602/settings/screens":
			_, _ = w.Write([]byte(`{"screens":[]}`))

		case "/api/mh-customer/mobile/v1/customers/places/501/settings/do_not_disturb":
			_, _ = w.Write([]byte(`{"do_not_disturb":[
				{"type":"DO_NOT_DISTURB_ROOT","name":"Не беспокоить","status":true,"hint":"Отключить звонки","editable":true},
				{"type":"INTERCOM_CALLS","name":"Домофон","status":false,"hint":"","editable":true},
				{"type":"MANAGEMENT_COMPANY_CALLS","name":"УК","status":true,"hint":"","editable":true}
			]}`))
		case "/api/mh-customer/mobile/v1/customers/places/602/settings/do_not_disturb":
			_, _ = w.Write([]byte(`{"do_not_disturb":[]}`))

		default:
			http.NotFound(w, r)
		}
	})

	store, _, mux := newV2TestEnv(t, upstream)

	// Configure settings with secrets to verify ZERO secret leakage.
	_, err := store.UpdateSettings(func(s *config.Settings) {
		s.APIKey = "super-secret-api-key-999"
		s.Go2RTC = config.Go2RTCSettings{
			Enabled:  true,
			BaseURL:  "http://127.0.0.1:1984",
			RTSPHost: "192.168.1.50:8554",
			Username: "g2user",
			Password: "super-secret-go2rtc-password-888",
			KeepWarm: true,
		}
		s.Notifications = config.NotificationSettings{
			WebhookURL:      "https://hooks.example.test/domru",
			WebhookSecret:   "super-secret-webhook-hmac-777",
			HAEventsEnabled: boolPtr(true),
		}
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = store.Add(config.Account{
		ID:           "1111aaaa-2222-3333-4444-555566667777",
		Name:         "Квартира ЭГ",
		Login:        79131112233,
		Operator:     1,
		Brand:        "ntk",
		Token:        "secret-tok-ntk",
		RefreshToken: "secret-ref-ntk",
		UUID:         "uuid-ntk",
		Enabled:      true,
		FCMCredentials: &config.FCMCredentials{
			ProjectID: "ntk-myhome",
			Data:      json.RawMessage(`{"fcm_token":"super-secret-fcm-token-666"}`),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.Add(config.Account{
		ID:           "2222bbbb-2222-3333-4444-555566667777",
		Name:         "Офис Дом.ру",
		Login:        79221112233,
		Operator:     74,
		Brand:        "erth",
		Token:        "secret-tok-erth",
		RefreshToken: "secret-ref-erth",
		UUID:         "uuid-erth",
		Enabled:      true,
		FCMEnabled:   boolPtr(false),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Render via HA Ingress (trailing slash normalized; client API key bar hidden).
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Ingress-Path", "/api/hassio_ingress/ingress99/")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d: %s", rec.Code, rec.Body.String())
	}
	html := rec.Body.String()
	assertNoExternalCDN(t, html)

	// Verify ZERO secrets leaked anywhere in HTML!
	for _, secret := range []string{
		"secret-tok-ntk",
		"secret-ref-ntk",
		"secret-tok-erth",
		"secret-ref-erth",
		"super-secret-api-key-999",
		"super-secret-go2rtc-password-888",
		"super-secret-webhook-hmac-777",
		"super-secret-fcm-token-666",
	} {
		if strings.Contains(html, secret) {
			t.Fatalf("rendered home.html leaked secret %q!", secret)
		}
	}

	// Verify all required v2 UI features, controls, Ingress paths, and live call screen JS.
	for _, want := range []string{
		// Ingress base & links
		`<meta name="domru-base" content="/api/hassio_ingress/ingress99">`,
		`href="/api/hassio_ingress/ingress99/login"`,
		`/api/hassio_ingress/ingress99/v2/places/501/accesscontrols/51/snapshot?entranceID=901`,
		// Brand & FCM badges
		"Электронный город",
		"Дом.ру",
		"FCM выключен",
		// Finances (nullable amountSum on 501 + 450 on 602)
		"320.5₽",
		"125₽",
		"450₽",
		// Multi-entrance controls & on-demand emergency code
		`data-entrance-id="901"`,
		`data-entrance-id="902"`,
		"Главный вход",
		"Калитка",
		"Аварийный код",
		// All 4 camera types + hidden badge + go2rtc RTSP
		"cam-intercom-1",
		"Квартира холл",
		"Двор парковка",
		"Соседний подъезд 2",
		"Скрыта",
		"rtsp://192.168.1.50:8554/eg_cam-intercom-1",
		// DND switches
		`data-dnd-type="DO_NOT_DISTURB_ROOT"`,
		`data-dnd-type="INTERCOM_CALLS"`,
		`data-dnd-type="MANAGEMENT_COMPANY_CALLS"`,
		// Guest invites, temp passes, paginated events + MP4 clip playback
		"Приглашение в дом",
		"Временные пропуска",
		"История событий",
		"/v2/events/",
		"/download",
		// Archive / HLS controls
		"/archive/stream",
		"/archive/hls",
		// Global settings panel
		"Настройки интеграции",
		"http://127.0.0.1:1984",
		"https://hooks.example.test/domru",
		"g2user",
		// Updated HA YAML generator (v2 + event trigger + go2rtc)
		"event_type: domru_doorbell_call",
		"/v2/door?placeID=501&amp;accessControlID=51&amp;entranceID=901",
		"/v2/calls/answer",
		// Live incoming-call overlay + WS + Web Audio u-law & A-law + getUserMedia uplink
		`id="call-card"`,
		"/v2/ws",
		"/v2/calls/state",
		"/v2/ws/call/downlink",
		"/v2/ws/call/uplink?rate=",
		"ALAW_TABLE",
		"PCMA",
		"/v2/auth/session",
		"formatTTLSeconds",
		"data.cameras",
		"getUserMedia",
		"AudioContext",
		"call-answer-btn",
		"call-open-btn",
		"call-mute-btn",
		"call-hangup-btn",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("home.html missing expected v2 feature/marker: %q", want)
		}
	}

	// Regression checks for fixed UI bugs: go2rtc status/sync must use data.cameras
	// (not data.streams) and temp-pass TTLs must be formatted from seconds (not raw " мин").
	for _, forbidden := range []string{
		"data.streams",
		`escHtml(t) + ' мин'`,
	} {
		if strings.Contains(html, forbidden) {
			t.Errorf("home.html contains regression pattern %q", forbidden)
		}
	}

	if strings.Contains(html, `id="client-apikey-bar"`) {
		t.Errorf("client API key bar should not render under HA Ingress")
	}
	if strings.Contains(html, "/api/hassio_ingress/ingress99//") {
		t.Errorf("home.html contains double slash after Ingress prefix")
	}

	// 2. Render directly outside Ingress -> client API key helper bar IS rendered, still zero secrets.
	reqLAN := httptest.NewRequest(http.MethodGet, "/", nil)
	recLAN := httptest.NewRecorder()
	mux.ServeHTTP(recLAN, reqLAN)
	if recLAN.Code != http.StatusOK {
		t.Fatalf("GET / (LAN) status = %d", recLAN.Code)
	}
	lanHTML := recLAN.Body.String()
	if !strings.Contains(lanHTML, `id="client-apikey-bar"`) {
		t.Errorf("expected client API key bar when API key is enabled outside Ingress")
	}
	if strings.Contains(lanHTML, "super-secret-api-key-999") {
		t.Fatalf("LAN home.html leaked API key!")
	}
}

// Sanity-check that HTML never leaks operator credentials on malformed template inputs.
func TestUIHome_DoesNotPanicOnEmptyPlacesOrCameras(t *testing.T) {
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/rest/v3/subscriber-places":
			_, _ = w.Write([]byte(`{"data":[]}`))
		default:
			_, _ = fmt.Fprint(w, `{"data":[]}`)
		}
	})
	store, _, mux := newV2TestEnv(t, upstream)
	_, err := store.Add(config.Account{
		Name:     "Empty",
		Login:    79110000000,
		Operator: 2,
		Token:    "tok-empty",
		UUID:     "uuid-empty",
		Enabled:  true,
	})
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / empty places status = %d: %s", rec.Code, rec.Body.String())
	}
	html := rec.Body.String()
	if !strings.Contains(html, "Оператор не вернул камер") {
		t.Fatal("missing empty camera state")
	}
	btn, out, form := strings.Index(html, `id="go2rtc-sync-btn"`), strings.Index(html, `id="go2rtc-status-out"`), strings.Index(html, `id="settings-form"`)
	if btn < 0 || out <= btn || form <= out {
		t.Fatal("go2rtc result must follow buttons before settings form")
	}
	if strings.Contains(rec.Body.String(), "tok-empty") {
		t.Fatalf("leaked token on empty dashboard")
	}
}

func TestDashboardIncompleteCameras(t *testing.T) {
	store, _, mux := newV2TestEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/rest/v3/subscriber-places":
			_, _ = fmt.Fprint(w, `{"data":[{"id":1,"place":{"id":501,"operatorId":1}}]}`)
		case "/rest/v1/places/501/cameras":
			w.WriteHeader(http.StatusBadGateway)
		default:
			_, _ = fmt.Fprint(w, `{"data":[]}`)
		}
	}))
	if _, err := store.Add(config.Account{Name: "Partial", Login: 79110000000, Operator: 2, Token: "test-token", UUID: "test-uuid", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	html := rec.Body.String()
	if !strings.Contains(html, "Не удалось загрузить полный список камер") || strings.Contains(html, "Оператор не вернул камер") {
		t.Fatal("camera source failure must not look like an empty catalog")
	}
}

func TestCallSnapshotDoesNotReusePreviousCamera(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("requires Node.js")
	}
	page, err := templateFs.ReadFile("templates/home.html")
	if err != nil {
		t.Fatal(err)
	}
	_, script, ok := strings.Cut(string(page), "let callState =")
	script, _, end := strings.Cut(script, "btnAnswer.addEventListener")
	if !ok || !end {
		t.Fatal("missing call state script")
	}
	js := `
 const el={classList:{toggle(){},remove(){}},style:{},dataset:{},removeAttribute(k){delete this[k]}};
 const callCard=el,callSnapImg=el,callStagePh=el,callGateEl=el,callMetaEl=el,callPhaseBadge=el,callGo2rtcInfo=el,callAudioNotice=el,callErrorNotice=el;
 const btnAnswer={},btnHangup={},btnMute={},btnMic={},btnOpen={},micUplink={stop(){}},downlinkPlayer={stop(){}};
 const getClientApiKey=()=>'',apiUrl=p=>p,setInterval=()=>1,clearInterval=()=>{};
 let callState =` + script + `
 applyCallState({event_type:'ring',call_id:'1',place_id:'10',access_control_id:'15',camera_id:'100'});
 if(!callSnapImg.src.startsWith('/v2/cameras/100/')) throw Error(callSnapImg.src);
 applyCallState({event_type:'ended',call_id:'1'});
 applyCallState({event_type:'ring',call_id:'2',place_id:'10',access_control_id:'16'});
 if(!callSnapImg.src.startsWith('/v2/places/10/accesscontrols/16/snapshot')) throw Error(callSnapImg.src);
 `
	if out, err := exec.Command(node, "-e", js).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

func TestDashboardOperatorErrors(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body, want string
		fallback   bool
	}{
		{"unauthorized", 401, "Access denied", "Войдите в аккаунт заново", false},
		{"expired", 409, "Access expired", "Войдите в аккаунт заново", false},
		{"forbidden", 403, "Access denied", "Оператор отказал в доступе", false},
		{"servicepipe", 403, "<html>If you are not a bot</html>", "ServicePipe", false},
		{"rate limit", 429, "Access restricted", "Слишком много запросов", false},
		{"operator error", 500, "Application error", "HTTP 500", false},
		{"plain text", 200, "Access denied", "Не удалось распознать ответ оператора", false},
		{"legacy denied", 403, "Access denied", "Оператор отказал в доступе", true},
		{"legacy plain text", 200, "Access denied", "Не удалось распознать ответ оператора", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var legacy atomic.Int32
			store, _, mux := newV2TestEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/rest/v3/subscriber-places" {
					if tc.fallback {
						http.NotFound(w, r)
						return
					}
				} else {
					legacy.Add(1)
				}
				if strings.HasPrefix(tc.body, "<html>") {
					w.Header().Set("Content-Type", "text/html")
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body+" private-upstream-data")
			}))
			if _, err := store.Add(config.Account{Login: 79110000000, Token: "test-token", Operator: 2, Enabled: true}); err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			html := rec.Body.String()
			if rec.Code != 200 || strings.Count(html, tc.want) != 1 {
				t.Errorf("want one %q, HTTP %d", tc.want, rec.Code)
			}
			if tc.status != 200 && !strings.Contains(html, fmt.Sprintf("HTTP %d", tc.status)) {
				t.Error("missing operator status")
			}
			for _, bad := range []string{"invalid character", "unmarshal", "private-upstream-data", "test-token"} {
				if strings.Contains(html, bad) {
					t.Errorf("dashboard contains %q", bad)
				}
			}
			if (!tc.fallback && legacy.Load() != 0) || (tc.fallback && legacy.Load() != 3) {
				t.Errorf("legacy requests: %d", legacy.Load())
			}
		})
	}
}

func TestGuestAccessPanel(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("requires Node.js")
	}
	page, err := templateFs.ReadFile("templates/home.html")
	if err != nil {
		t.Fatal(err)
	}
	section := func(start, end string) string {
		_, part, ok := strings.Cut(string(page), start)
		part, _, found := strings.Cut(part, end)
		if !ok || !found {
			t.Fatalf("missing guest script %s", start)
		}
		return start + part
	}
	script := section("async function readJsonSafe", "// --- ITU-T") + section("function guestMessage", "async function loadEventsPage") + `
    const assert=require('node:assert/strict');
    const url='https://example.test/guest?invite=abc&from=app';
    const message='Действует 30 минут. '+url+' Обновите приложение.';
    for(const html of [guestMessage('Дом',message),guestMessage('Дом',message,url)]){
        assert.ok(html.includes('data-copy="'+escHtml(url)+'"'));
        assert.ok(html.includes('data-copy="'+escHtml(message)+'"'));
        assert.ok(html.includes('Действует 30 минут. Обновите приложение.'));
        assert.ok(!html.includes('break-all'));
    }
    assert.ok(!guestMessage('Дом','<img onerror=alert(1)>').includes('<img'));
    const els={};
    const box={querySelector:s=>els[s]??(els[s]={style:{}}),querySelectorAll:()=>[]};
    const form=box.querySelector('.js-pass-form');
    let status=200,ttls=[1800],writes=0;
    async function v2Fetch(path,opts){
        if(opts) writes++;
        return {ok:status===200,status,text:async()=>JSON.stringify({ttls,access_controls:[{id:2}],data:[]})};
    }
    (async()=>{
        await loadTempPasses(box,'a','1');
        assert.equal(form.hidden,false);
        assert.match(els['.js-pass-ttl'].innerHTML,/30 мин/);
        await createTempPass(box,'a','1');
        assert.equal(writes,0);
        for(const code of [404,500,200]){
            status=code;ttls=[];
            await loadTempPasses(box,'a','1');
            assert.equal(form.hidden,true);
            assert.match(els['.js-pass-list'].innerHTML,code===404?/не подключён/:code===500?/HTTP 500/:/нельзя выдать/);
        }
    })().catch(e=>{console.error(e);process.exitCode=1});
    `
	if out, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
