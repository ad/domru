package fcm

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/ad/domru/config"
	"github.com/ad/domru/proptech"
)

// --- 1. Protobuf & MCS Framing Tests --------------------------------------- //

func TestProtobufRoundTrips(t *testing.T) {
	t.Run("AndroidCheckinRequest", func(t *testing.T) {
		in := AndroidCheckinRequest{
			ID: 1234567890123456789,
			Checkin: AndroidCheckinProto{
				Type: DeviceTypeChromeBrowser,
				ChromeBuild: &ChromeBuildProto{
					Platform:      ChromePlatformLinux,
					ChromeVersion: DefaultChromeVersion,
					Channel:       ChromeChannelStable,
				},
			},
			SecurityToken: 9876543210987654321,
			Version:       3,
			Fragment:      1,
		}
		raw := in.Marshal()
		var out AndroidCheckinRequest
		if err := out.Unmarshal(raw); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		if out.ID != in.ID || out.SecurityToken != in.SecurityToken || out.Version != in.Version || out.Fragment != in.Fragment {
			t.Fatalf("mismatch: got %+v want %+v", out, in)
		}
		if out.Checkin.Type != in.Checkin.Type || out.Checkin.ChromeBuild == nil {
			t.Fatalf("checkin nested mismatch: %+v", out.Checkin)
		}
		if *out.Checkin.ChromeBuild != *in.Checkin.ChromeBuild {
			t.Fatalf("chrome_build mismatch: got %+v want %+v", *out.Checkin.ChromeBuild, *in.Checkin.ChromeBuild)
		}
	})

	t.Run("AndroidCheckinResponse", func(t *testing.T) {
		in := AndroidCheckinResponse{
			StatsOK:       true,
			TimeMsec:      1735476000000,
			Digest:        "1-abc",
			AndroidID:     4611686018427387905,
			SecurityToken: 8123456789012345678,
			VersionInfo:   "v3",
		}
		// Append an unknown field (field 99, wire type 2) to verify skipping.
		raw := appendBytesField(in.Marshal(), 99, []byte("ignored"))
		var out AndroidCheckinResponse
		if err := out.Unmarshal(raw); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		if out != in {
			t.Fatalf("mismatch: got %+v want %+v", out, in)
		}
	})

	t.Run("LoginRequest", func(t *testing.T) {
		in := LoginRequest{
			ID:                   "chrome-63.0.3234.0",
			Domain:               MCSDomain,
			User:                 "12345",
			Resource:             "12345",
			AuthToken:            "67890",
			DeviceID:             "android-3039",
			LastRMQID:            42,
			Setting:              []MCSSetting{{Name: "new_vc", Value: "1"}, {Name: "k", Value: "v"}},
			ReceivedPersistentID: []string{"pid-1", "pid-2"},
			AdaptiveHeartbeat:    true,
			UseRMQ2:              true,
			AuthService:          MCSAuthServiceAndroidID,
			NetworkType:          1,
		}
		var out LoginRequest
		if err := out.Unmarshal(in.Marshal()); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		if out.ID != in.ID || out.Domain != in.Domain || out.User != in.User ||
			out.Resource != in.Resource || out.AuthToken != in.AuthToken ||
			out.DeviceID != in.DeviceID || out.LastRMQID != in.LastRMQID ||
			out.AdaptiveHeartbeat != in.AdaptiveHeartbeat || out.UseRMQ2 != in.UseRMQ2 ||
			out.AuthService != in.AuthService || out.NetworkType != in.NetworkType {
			t.Fatalf("scalar mismatch: got %+v want %+v", out, in)
		}
		if len(out.Setting) != 2 || out.Setting[0] != in.Setting[0] || out.Setting[1] != in.Setting[1] {
			t.Fatalf("setting mismatch: %+v", out.Setting)
		}
		if len(out.ReceivedPersistentID) != 2 || out.ReceivedPersistentID[0] != "pid-1" || out.ReceivedPersistentID[1] != "pid-2" {
			t.Fatalf("persistent ids mismatch: %+v", out.ReceivedPersistentID)
		}
	})

	t.Run("LoginResponse", func(t *testing.T) {
		in := LoginResponse{
			ID:                   "resp-1",
			JID:                  "12345@mcs.android.com",
			Error:                &MCSErrorInfo{Code: 7, Message: "retry", Type: "temp"},
			Setting:              []MCSSetting{{Name: "hb", Value: "60"}},
			StreamID:             1,
			LastStreamIDReceived: 2,
			ServerTimestamp:      1735476000123,
		}
		var out LoginResponse
		if err := out.Unmarshal(in.Marshal()); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		if out.ID != in.ID || out.JID != in.JID || out.ServerTimestamp != in.ServerTimestamp ||
			out.StreamID != in.StreamID || out.LastStreamIDReceived != in.LastStreamIDReceived {
			t.Fatalf("mismatch: got %+v want %+v", out, in)
		}
		if out.Error == nil || *out.Error != *in.Error {
			t.Fatalf("error mismatch: got %+v want %+v", out.Error, in.Error)
		}
	})

	t.Run("HeartbeatPingAck", func(t *testing.T) {
		pIn := HeartbeatPing{StreamID: 3, LastStreamIDReceived: 2, Status: 99}
		var pOut HeartbeatPing
		if err := pOut.Unmarshal(pIn.Marshal()); err != nil {
			t.Fatalf("ping unmarshal: %v", err)
		}
		if pOut != pIn {
			t.Fatalf("ping mismatch: got %+v want %+v", pOut, pIn)
		}

		aIn := HeartbeatAck{StreamID: 4, LastStreamIDReceived: 3, Status: 100}
		var aOut HeartbeatAck
		if err := aOut.Unmarshal(aIn.Marshal()); err != nil {
			t.Fatalf("ack unmarshal: %v", err)
		}
		if aOut != aIn {
			t.Fatalf("ack mismatch: got %+v want %+v", aOut, aIn)
		}
	})

	t.Run("DataMessageStanza", func(t *testing.T) {
		in := DataMessageStanza{
			ID:                   "m1",
			From:                 "1024394110794",
			To:                   "dev1",
			Category:             "com.ertelecom.smarthome",
			Token:                "tok",
			AppData:              []AppData{{Key: "crypto-key", Value: "dh=AAA"}, {Key: "encryption", Value: "salt=BBB"}},
			PersistentID:         "0:1735476000%abc",
			StreamID:             5,
			LastStreamIDReceived: 4,
			Sent:                 1735476000,
			RawData:              []byte{0x01, 0x02, 0x03, 0xff},
			ImmediateAck:         true,
		}
		var out DataMessageStanza
		if err := out.Unmarshal(in.Marshal()); err != nil {
			t.Fatalf("stanza unmarshal: %v", err)
		}
		if out.ID != in.ID || out.From != in.From || out.To != in.To ||
			out.Category != in.Category || out.Token != in.Token ||
			out.PersistentID != in.PersistentID || out.Sent != in.Sent ||
			out.StreamID != in.StreamID || out.ImmediateAck != in.ImmediateAck ||
			!bytes.Equal(out.RawData, in.RawData) || len(out.AppData) != 2 {
			t.Fatalf("stanza mismatch: got %+v want %+v", out, in)
		}
	})

	t.Run("MCSFraming", func(t *testing.T) {
		var buf bytes.Buffer
		if err := WriteMCSVersion(&buf); err != nil {
			t.Fatalf("write version: %v", err)
		}
		payload := (HeartbeatPing{StreamID: 7}).Marshal()
		if err := WriteMCSFrame(&buf, MCSTagHeartbeatPing, payload); err != nil {
			t.Fatalf("write frame: %v", err)
		}
		if err := WriteMCSFrame(&buf, MCSTagClose, nil); err != nil {
			t.Fatalf("write close: %v", err)
		}

		if err := ReadMCSVersion(&buf); err != nil {
			t.Fatalf("read version: %v", err)
		}
		tag, body, err := ReadMCSFrame(&buf)
		if err != nil || tag != MCSTagHeartbeatPing || !bytes.Equal(body, payload) {
			t.Fatalf("read frame 1: tag=%d err=%v", tag, err)
		}
		tag, body, err = ReadMCSFrame(&buf)
		if err != nil || tag != MCSTagClose || len(body) != 0 {
			t.Fatalf("read frame 2: tag=%d len=%d err=%v", tag, len(body), err)
		}

		for _, v := range []byte{38, 41, 42} {
			if err := ReadMCSVersion(bytes.NewReader([]byte{v})); err != nil {
				t.Errorf("version %d: %v", v, err)
			}
		}
		// Invalid version error
		if err := ReadMCSVersion(bytes.NewReader([]byte{40})); !errors.Is(err, ErrInvalidVersion) {
			t.Fatalf("expected ErrInvalidVersion, got %v", err)
		}
	})
}

// --- 2. VAPID Header Normalization Tests ----------------------------------- //

func TestNormalizePushHeader(t *testing.T) {
	a87 := strings.Repeat("a", 87)
	b87 := strings.Repeat("b", 87)
	c22 := strings.Repeat("c", 22)

	cases := []struct {
		name     string
		header   string
		label    string
		expected string
	}{
		{"prod_vapid_dh_unpadded", "dh=" + a87 + "; p256ecdsa=" + b87, "dh", "dh=" + a87 + "="},
		{"select_vapid_segment", "dh=AAA; p256ecdsa=BBB", "p256ecdsa", "p256ecdsa=BBB="},
		{"reversed_order", "p256ecdsa=BBB;dh=AAA", "dh", "dh=AAA="},
		{"single_segment_unpadded", "dh=AAA", "dh", "dh=AAA="},
		{"missing_label_with_other_param", "p256ecdsa=BBB", "dh", "p256ecdsa=BBB"},
		{"padded_salt_unchanged", "salt=" + c22 + "==", "salt", "salt=" + c22 + "=="},
		{"bare_dh_value", a87, "dh", "dh=" + a87 + "="},
		{"bare_salt_value", c22 + "==", "salt", "salt=" + c22 + "=="},
		{"unknown_params_unchanged", "foo=bar; baz=qux", "dh", "foo=bar; baz=qux"},
		{"empty", "", "dh", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizePushHeader(tc.header, tc.label)
			if got != tc.expected {
				t.Fatalf("NormalizePushHeader(%q, %q) = %q, want %q", tc.header, tc.label, got, tc.expected)
			}
		})
	}
}

// --- 3. RFC 8291 Web Push Encrypt -> Normalize -> Decrypt Tests ------------ //

func TestWebPushAESGCMWithVAPIDHeaders(t *testing.T) {
	clientPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	_, _ = rand.Read(authSecret)

	wantJSON := `{"data":{"PushType":"CALL_INCOMING","PlaceId":"P1","AccessControlId":"AC1","GateName":"Подъезд 1","Call-ID":"C1","AllowOpen":"true"}}`
	ct, serverPub, salt, err := EncryptWebPushAESGCM([]byte(wantJSON), clientPriv.PublicKey().Bytes(), authSecret, nil, nil)
	if err != nil {
		t.Fatalf("encrypt aesgcm: %v", err)
	}

	// Reproduce exact 2026-08-13 production VAPID header shape:
	// crypto-key: dh=<87 unpadded>; p256ecdsa=<87 unpadded>
	// encryption: salt=<24 padded>
	vapidPub := make([]byte, 65)
	_, _ = rand.Read(vapidPub)
	dhUnpadded := base64.RawURLEncoding.EncodeToString(serverPub)
	vapidUnpadded := base64.RawURLEncoding.EncodeToString(vapidPub)
	saltPadded := base64.URLEncoding.EncodeToString(salt)

	if len(dhUnpadded)%4 != 3 || len(saltPadded)%4 != 0 {
		t.Fatalf("unexpected prod lengths: dh=%d salt=%d", len(dhUnpadded), len(saltPadded))
	}

	cryptoKeyHeader := fmt.Sprintf("dh=%s; p256ecdsa=%s", dhUnpadded, vapidUnpadded)
	encryptionHeader := fmt.Sprintf("salt=%s", saltPadded)

	// Decrypt directly with multi-param VAPID header (normalizes internally).
	got, err := DecryptWebPush(ct, cryptoKeyHeader, encryptionHeader, clientPriv.Bytes(), authSecret)
	if err != nil {
		t.Fatalf("decrypt aesgcm failed: %v", err)
	}
	if string(got) != wantJSON {
		t.Fatalf("plaintext mismatch: got %q want %q", got, wantJSON)
	}

	// Also test reversed VAPID order and PKCS8 DER private key support.
	reversedHeader := fmt.Sprintf("p256ecdsa=%s; dh=%s", vapidUnpadded, dhUnpadded)
	pkcs8, err := x509.MarshalPKCS8PrivateKey(clientPriv)
	if err != nil {
		t.Fatalf("marshal pkcs8: %v", err)
	}
	got2, err := DecryptWebPush(ct, reversedHeader, encryptionHeader, pkcs8, authSecret)
	if err != nil {
		t.Fatalf("decrypt with reversed header + pkcs8 failed: %v", err)
	}
	if string(got2) != wantJSON {
		t.Fatalf("plaintext2 mismatch: got %q want %q", got2, wantJSON)
	}

	// Tampered ciphertext must fail.
	tampered := append([]byte(nil), ct...)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := DecryptWebPush(tampered, cryptoKeyHeader, encryptionHeader, clientPriv.Bytes(), authSecret); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("expected ErrDecryptFailed on tampered data, got %v", err)
	}
}

func TestWebPushAES128GCMRoundTripAndMultiRecord(t *testing.T) {
	clientPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	_, _ = rand.Read(authSecret)

	// Single record with RFC 8291 §5 sample plaintext.
	sample := []byte("When I grow up, I want to be a watermelon")
	framed, err := EncryptWebPushAES128GCM(sample, clientPriv.PublicKey().Bytes(), authSecret, nil, nil)
	if err != nil {
		t.Fatalf("encrypt aes128gcm: %v", err)
	}
	got, err := DecryptWebPush(framed, "", "", clientPriv.Bytes(), authSecret)
	if err != nil {
		t.Fatalf("decrypt aes128gcm: %v", err)
	}
	if !bytes.Equal(got, sample) {
		t.Fatalf("mismatch: got %q want %q", got, sample)
	}

	// Multi-record (> 4096 bytes) for both aes128gcm and aesgcm.
	big := bytes.Repeat([]byte("domru-doorbell-payload-"), 300) // ~6900 bytes
	framedBig, err := EncryptWebPushAES128GCM(big, clientPriv.PublicKey().Bytes(), authSecret, nil, nil)
	if err != nil {
		t.Fatalf("encrypt big aes128gcm: %v", err)
	}
	gotBig, err := DecryptWebPush(framedBig, "", "", clientPriv.Bytes(), authSecret)
	if err != nil || !bytes.Equal(gotBig, big) {
		t.Fatalf("decrypt big aes128gcm failed: err=%v len=%d", err, len(gotBig))
	}

	ctBig, sPub, salt, err := EncryptWebPushAESGCM(big, clientPriv.PublicKey().Bytes(), authSecret, nil, nil)
	if err != nil {
		t.Fatalf("encrypt big aesgcm: %v", err)
	}
	gotBig2, err := DecryptWebPush(
		ctBig,
		"dh="+base64.RawURLEncoding.EncodeToString(sPub),
		"salt="+base64.RawURLEncoding.EncodeToString(salt),
		clientPriv.Bytes(),
		authSecret,
	)
	if err != nil || !bytes.Equal(gotBig2, big) {
		t.Fatalf("decrypt big aesgcm failed: err=%v len=%d", err, len(gotBig2))
	}
}

// --- 4. Payload Parsing Tests ---------------------------------------------- //

func TestParseNotification(t *testing.T) {
	t.Run("CALL_INCOMING_standard", func(t *testing.T) {
		raw := []byte(`{"data":{
			"PushType":"CALL_INCOMING",
			"PlaceId":"P1",
			"AccessControlId":"AC1",
			"GateName":"Подъезд 1",
			"Apartment":"57",
			"Call-ID":"C1",
			"AllowOpen":"true",
			"CallStarted":"2026-12-29T12:00:00Z",
			"CallInvalidated":"2026-12-29T12:00:40Z"
		}}`)
		ev, ok := ParseNotification("acc-1", raw, nil)
		if !ok || ev == nil {
			t.Fatalf("expected valid event")
		}
		if ev.AccountID != "acc-1" || ev.EventType != "ring" || ev.PushType != "CALL_INCOMING" ||
			ev.PlaceID != "P1" || ev.AccessControlID != "AC1" || ev.GateName != "Подъезд 1" ||
			ev.Apartment != "57" || ev.CallID != "C1" || !ev.AllowOpen ||
			ev.CallStarted != "2026-12-29T12:00:00Z" || ev.CallInvalidated != "2026-12-29T12:00:40Z" {
			t.Fatalf("unexpected event: %+v", ev)
		}
	})

	t.Run("CALL_END_ANSWERED_MOBILE", func(t *testing.T) {
		raw := []byte(`{"data":{
			"PushType":"CALL_END_ANSWERED_MOBILE",
			"PlaceId":42,
			"AccessControlId":77,
			"CallId":"C2"
		}}`)
		ev, ok := ParseNotification("acc-2", raw, nil)
		if !ok || ev == nil {
			t.Fatalf("expected ended event")
		}
		if ev.EventType != "ended" || ev.Reason != "answered_elsewhere" ||
			ev.PlaceID != "42" || ev.AccessControlID != "77" || ev.CallID != "C2" {
			t.Fatalf("unexpected ended event: %+v", ev)
		}
	})

	t.Run("nested_json_string_and_camelcase", func(t *testing.T) {
		nested := `{"pushType":"CALL_INCOMING","placeId":"100","accessControlId":"200","gateName":"Калитка","apartment":"12","callId":"call-9","allowOpen":true,"callInvalidated":"2026-12-29T12:01:00Z"}`
		envelope, _ := json.Marshal(map[string]string{"data": nested})
		ev, ok := ParseNotification("acc-3", envelope, nil)
		if !ok || ev == nil {
			t.Fatalf("expected nested string event")
		}
		if ev.EventType != "ring" || ev.PlaceID != "100" || ev.AccessControlID != "200" ||
			ev.GateName != "Калитка" || ev.CallID != "call-9" || !ev.AllowOpen {
			t.Fatalf("unexpected nested event: %+v", ev)
		}
	})

	t.Run("unknown_push_type_ignored", func(t *testing.T) {
		ev, ok := ParseNotification("acc-1", []byte(`{"data":{"PushType":"SOMETHING_ELSE"}}`), nil)
		if ok || ev != nil {
			t.Fatalf("expected unknown push type to be ignored, got %+v", ev)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newHandlerHTTPClient(h http.Handler) *http.Client {
	return &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if err := req.Context().Err(); err != nil {
				return nil, err
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			return rec.Result(), nil
		}),
	}
}

// --- 5. Mock HTTP Registration & Brand Mismatch Re-Registration ------------ //

func TestGCMRetryReusesRegistration(t *testing.T) {
	var first string
	attempts := 0
	r := NewRegistrar(newHandlerHTTPClient(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		attempts++
		body, _ := io.ReadAll(req.Body)
		if req.Header.Get("Authorization") != "AidLogin 123:456" {
			t.Fatal("wrong authorization")
		}
		if attempts == 1 {
			first = string(body)
			_, _ = io.WriteString(w, "Error=PHONE_REGISTRATION_ERROR")
			return
		}
		if string(body) != first {
			t.Fatal("registration changed on retry")
		}
		_, _ = io.WriteString(w, "token=ok")
	})))
	token, err := r.GCMRegister(t.Context(), proptech.BrandSmartDomru, 123, 456)
	if err != nil || token != "ok" || attempts != 2 {
		t.Fatalf("attempts=%d err=%v", attempts, err)
	}
}

func TestRegistrarFullFlowReuseAndBrandMismatch(t *testing.T) {
	var checkinCount, gcmCount, fisCount, fcmRegCount atomic.Int32
	var lastCheckinID atomic.Uint64
	var lastProjectPath atomic.Value

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/checkin":
			body, _ := io.ReadAll(r.Body)
			// Serialized by firebase-messaging 0.4.5, independent of our encoder.
			if checkinCount.Load() == 0 && hex.EncodeToString(body) != "221660036a120803120c39342e302e343630362e353118017003b00100" {
				t.Errorf("wrong initial checkin: %x", body)
			}
			var req AndroidCheckinRequest
			if err := req.Unmarshal(body); err != nil {
				http.Error(w, "bad proto", http.StatusBadRequest)
				return
			}
			if req.Version != 3 || req.Checkin.Type != DeviceTypeChromeBrowser {
				http.Error(w, "bad checkin fields", http.StatusBadRequest)
				return
			}
			checkinCount.Add(1)
			lastCheckinID.Store(req.ID)
			aid := req.ID
			sec := req.SecurityToken
			if aid == 0 {
				aid = 555000000 + uint64(checkinCount.Load())
				sec = 999000000 + uint64(checkinCount.Load())
			}
			resp := AndroidCheckinResponse{
				StatsOK:       true,
				TimeMsec:      time.Now().UnixMilli(),
				AndroidID:     aid,
				SecurityToken: sec,
			}
			w.Header().Set("Content-Type", "application/x-protobuf")
			_, _ = w.Write(resp.Marshal())

		case r.URL.Path == "/c2dm/register3":
			if !strings.HasPrefix(r.Header.Get("Authorization"), "AidLogin ") {
				http.Error(w, "missing AidLogin", http.StatusUnauthorized)
				return
			}
			if err := r.ParseForm(); err != nil || r.Form.Get("sender") == "" || r.Form.Get("device") == "" {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			n := gcmCount.Add(1)
			bundle := "com.ertelecom.smarthome"
			if n == 2 {
				bundle = "ru.inetra.intercom"
			}
			subtype, id, _ := strings.Cut(r.Form.Get("X-subtype"), "#")
			parsed, err := uuid.Parse(id)
			if err != nil || parsed.Version() != 4 || subtype != "wp:"+bundle || r.Form.Get("app") != "org.chromium.linux" || r.Form.Get("sender") != "BDOU99-h67HcA6JeFXHbSNMu7e2yNNu3RzoMj8TM4W88jITfq7ZmPvIM1Iv-4_l2LxQcYwhqby2xGpWwzjfAnG4" {
				t.Error("unexpected Chrome registration form")
			}
			_, _ = fmt.Fprintf(w, "token=gcm-tok-%d", n)

		case strings.HasSuffix(r.URL.Path, "/installations"):
			if r.Header.Get("x-goog-api-key") == "" {
				http.Error(w, "missing api key", http.StatusUnauthorized)
				return
			}
			var install map[string]string
			if err := json.NewDecoder(r.Body).Decode(&install); err != nil {
				t.Error(err)
			}
			fid, err := base64.StdEncoding.DecodeString(install["fid"])
			hb, _ := base64.StdEncoding.DecodeString(r.Header.Get("x-firebase-client"))
			if err != nil || len(fid) != 17 || fid[0]>>4 != 7 || install["sdkVersion"] != "w:0.6.6" || string(hb) != `{"heartbeats": [], "version": 2}` {
				t.Error("wrong Firebase installation request")
			}
			n := fisCount.Add(1)
			lastProjectPath.Store(r.URL.Path)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"fid":       fmt.Sprintf("fid-%d", n),
				"authToken": map[string]any{"token": fmt.Sprintf("fis-auth-%d", n)},
			})

		case strings.HasSuffix(r.URL.Path, "/registrations"):
			if r.Header.Get("x-goog-firebase-installations-auth") == "" {
				http.Error(w, "missing fis auth", http.StatusUnauthorized)
				return
			}
			var payload struct {
				Web struct {
					Endpoint          string          `json:"endpoint"`
					ApplicationPubKey json.RawMessage `json:"applicationPubKey"`
					Auth              string          `json:"auth"`
					P256DH            string          `json:"p256dh"`
				} `json:"web"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			if !strings.Contains(payload.Web.Endpoint, "gcm-tok-") || payload.Web.Auth == "" || payload.Web.P256DH == "" {
				http.Error(w, "incomplete web sub", http.StatusBadRequest)
				return
			}
			if string(payload.Web.ApplicationPubKey) != "null" || !strings.HasSuffix(payload.Web.Auth, "==") || !strings.HasSuffix(payload.Web.P256DH, "=") {
				t.Error("wrong Web Push subscription")
			}
			n := fcmRegCount.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"token": fmt.Sprintf("fcm-token-%d", n),
			})

		default:
			http.NotFound(w, r)
		}
	})

	reg := &Registrar{
		HTTPClient:     newHandlerHTTPClient(handler),
		CheckinURL:     "https://mock.google/checkin",
		GCMRegisterURL: "https://mock.google/c2dm/register3",
		FISBaseURL:     "https://mock.google/fis/v1",
		FCMRegBaseURL:  "https://mock.google/fcm/v1",
	}

	// Persist through real config.Store to verify end-to-end persistence.
	storePath := filepath.Join(t.TempDir(), "account.json")
	cfgStore := config.NewStore(storePath)
	acc, err := cfgStore.Add(config.Account{
		Login:   79001234567,
		Token:   "tok",
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("add account: %v", err)
	}
	credStore := StoreCredentials{Store: cfgStore, AccountID: acc.ID}

	// 1. Fresh registration for SMART_DOMRU (myhome-3b9cc).
	creds1, err := reg.CheckinOrRegister(context.Background(), proptech.BrandSmartDomru, credStore)
	if err != nil {
		t.Fatalf("first register: %v", err)
	}
	if creds1.ProjectID != proptech.BrandSmartDomru.FCMProjectID || creds1.FCMToken != "fcm-token-1" {
		t.Fatalf("unexpected creds1: %+v", creds1)
	}
	if checkinCount.Load() != 1 || gcmCount.Load() != 1 || fisCount.Load() != 1 || fcmRegCount.Load() != 1 {
		t.Fatalf("unexpected step counts after fresh reg: %d/%d/%d/%d",
			checkinCount.Load(), gcmCount.Load(), fisCount.Load(), fcmRegCount.Load())
	}

	// 2. Second call for SAME brand reuses token and only performs re-checkin.
	creds2, err := reg.CheckinOrRegister(context.Background(), proptech.BrandSmartDomru, credStore)
	if err != nil {
		t.Fatalf("second checkin: %v", err)
	}
	if creds2.FCMToken != "fcm-token-1" || lastCheckinID.Load() != creds1.AndroidID {
		t.Fatalf("expected re-checkin reuse; got token=%s checkinID=%d", creds2.FCMToken, lastCheckinID.Load())
	}
	if checkinCount.Load() != 2 || gcmCount.Load() != 1 || fisCount.Load() != 1 || fcmRegCount.Load() != 1 {
		t.Fatalf("re-checkin should not re-register: %d/%d/%d/%d",
			checkinCount.Load(), gcmCount.Load(), fisCount.Load(), fcmRegCount.Load())
	}

	// 3. Brand change to MY_HOME (ntk-myhome) MUST discard old credentials and re-register fresh!
	creds3, err := reg.CheckinOrRegister(context.Background(), proptech.BrandMyHome, credStore)
	if err != nil {
		t.Fatalf("brand mismatch re-register: %v", err)
	}
	if creds3.ProjectID != proptech.BrandMyHome.FCMProjectID || creds3.FCMToken != "fcm-token-2" {
		t.Fatalf("expected fresh ntk-myhome token, got %+v", creds3)
	}
	if gotPath, _ := lastProjectPath.Load().(string); !strings.Contains(gotPath, proptech.BrandMyHome.FCMProjectID) {
		t.Fatalf("expected FIS path for ntk-myhome, got %q", gotPath)
	}
	if checkinCount.Load() != 3 || gcmCount.Load() != 2 || fisCount.Load() != 2 || fcmRegCount.Load() != 2 {
		t.Fatalf("brand switch should run full registration: %d/%d/%d/%d",
			checkinCount.Load(), gcmCount.Load(), fisCount.Load(), fcmRegCount.Load())
	}
}

// --- 6. Loopback MTalk Server End-to-End Test ------------------------------ //

type memCredStore struct {
	mu    sync.Mutex
	creds *config.FCMCredentials
}

func (m *memCredStore) Load() *config.FCMCredentials {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.creds
}

func (m *memCredStore) Save(c *config.FCMCredentials) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.creds = c
	return nil
}

type mockBinder struct {
	mu            sync.Mutex
	registerErrs  []error
	registerCalls int
	lastToken     string
	unregisterCnt int
	unregisterErr error
}

func (b *mockBinder) RegisterPushDevice(_ context.Context, token string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.registerCalls++
	b.lastToken = token
	if len(b.registerErrs) > 0 {
		err := b.registerErrs[0]
		b.registerErrs = b.registerErrs[1:]
		return err
	}
	return nil
}

func (b *mockBinder) UnregisterPushDevice(_ context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.unregisterCnt++
	return b.unregisterErr
}

func newStaticCredsAndMockCheckin(t *testing.T, brand proptech.AppBrand) (*Credentials, *memCredStore, *Registrar) {
	t.Helper()
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	creds := &Credentials{
		ProjectID:     brand.FCMProjectID,
		AndroidID:     112233445566,
		SecurityToken: 778899001122,
		FCMToken:      "SUPER-SECRET-FCM-TOKEN",
		FID:           "fid-static",
		AuthToken:     "fis-static",
		PrivateKeyB64: base64.RawURLEncoding.EncodeToString(priv.Bytes()),
		PublicKeyB64:  base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes()),
		AuthSecretB64: base64.RawURLEncoding.EncodeToString(auth),
		GcmToken:      "gcm-static",
	}
	cfgCreds, err := creds.ToConfig()
	if err != nil {
		t.Fatal(err)
	}
	store := &memCredStore{creds: cfgCreds}

	checkinHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/checkin" {
			resp := AndroidCheckinResponse{
				StatsOK:       true,
				AndroidID:     creds.AndroidID,
				SecurityToken: creds.SecurityToken,
			}
			_, _ = w.Write(resp.Marshal())
			return
		}
		http.NotFound(w, r)
	})

	reg := &Registrar{
		HTTPClient: newHandlerHTTPClient(checkinHandler),
		CheckinURL: "https://mock.google/checkin",
	}
	return creds, store, reg
}

func TestLoopbackMTalkReceivesEncryptedDoorbellEventsAndHeartbeats(t *testing.T) {
	creds, store, reg := newStaticCredsAndMockCheckin(t, proptech.BrandSmartDomru)
	clientPub, _ := creds.PublicKeyBytes()
	authSecret, _ := creds.AuthSecretBytes()

	eventsCh := make(chan DoorbellEvent, 4)
	serverErrCh := make(chan error, 1)
	ackCount := atomic.Int32{}

	serveConn := func(conn net.Conn) {
		defer func() { _ = conn.Close() }()

		// 1. Handshake: read version + LoginRequest.
		if err := ReadMCSVersion(conn); err != nil {
			serverErrCh <- fmt.Errorf("read version: %w", err)
			return
		}
		tag, body, err := ReadMCSFrame(conn)
		if err != nil || tag != MCSTagLoginRequest {
			serverErrCh <- fmt.Errorf("read login: tag=%d err=%v", tag, err)
			return
		}
		// Golden LoginRequest and IQ frames from firebase-messaging 0.4.5.
		if hex.EncodeToString(body) != "0a0c39342e302e343630362e3531120f6d63732e616e64726f69642e636f6d1a0c313132323333343435353636220c3131323233333434353536362a0c3737383839393030313132323212616e64726f69642d31613231613237386265420b0a066e65775f766312013160006a070a00100118904e7001800102880101" {
			t.Errorf("unexpected login: %x", body)
		}
		var loginReq LoginRequest
		if err := loginReq.Unmarshal(body); err != nil {
			serverErrCh <- fmt.Errorf("unmarshal login: %w", err)
			return
		}
		if loginReq.Domain != MCSDomain || loginReq.User != "112233445566" ||
			loginReq.AuthToken != "778899001122" || !loginReq.UseRMQ2 ||
			loginReq.AuthService != MCSAuthServiceAndroidID {
			serverErrCh <- fmt.Errorf("unexpected login req: %+v", loginReq)
			return
		}

		// 2. Reply version + LoginResponse.
		if err := WriteMCSVersion(conn); err != nil {
			serverErrCh <- err
			return
		}
		loginResp := LoginResponse{ID: "srv-1", JID: "112233445566@mcs.android.com", ServerTimestamp: time.Now().UnixMilli()}
		if err := WriteMCSFrame(conn, MCSTagLoginResponse, loginResp.Marshal()); err != nil {
			serverErrCh <- err
			return
		}

		// 3. Send HeartbeatPing and expect HeartbeatAck.
		if err := WriteMCSFrame(conn, MCSTagHeartbeatPing, (HeartbeatPing{StreamID: 1}).Marshal()); err != nil {
			serverErrCh <- err
			return
		}
		tag, body, err = ReadMCSFrame(conn)
		if err != nil || tag != MCSTagHeartbeatAck || !bytes.Equal(body, []byte{0x10, 0x02}) {
			serverErrCh <- fmt.Errorf("expected heartbeat ack, got tag=%d err=%v", tag, err)
			return
		}
		ackCount.Add(1)

		// 4. Send VAPID-signed aesgcm CALL_INCOMING push.
		ringJSON := `{"data":{"PushType":"CALL_INCOMING","PlaceId":"P99","AccessControlId":"AC88","GateName":"Подъезд 2","Apartment":"14","Call-ID":"CALL-XYZ","AllowOpen":"true"}}`
		ct, sPub, salt, err := EncryptWebPushAESGCM([]byte(ringJSON), clientPub, authSecret, nil, nil)
		if err != nil {
			serverErrCh <- err
			return
		}
		vapidFake := make([]byte, 65)
		_, _ = rand.Read(vapidFake)
		ringStanza := DataMessageStanza{
			ID:           "stanza-1",
			From:         proptech.BrandSmartDomru.FCMSenderID,
			Category:     proptech.BrandSmartDomru.FCMBundleID,
			PersistentID: "0:ring-1",
			StreamID:     2,
			AppData: []AppData{
				{Key: "crypto-key", Value: "dh=" + base64.RawURLEncoding.EncodeToString(sPub) + "; p256ecdsa=" + base64.RawURLEncoding.EncodeToString(vapidFake)},
				{Key: "encryption", Value: "salt=" + base64.URLEncoding.EncodeToString(salt)},
			},
			RawData: ct,
		}
		if err := WriteMCSFrame(conn, MCSTagDataMessageStanza, ringStanza.Marshal()); err != nil {
			serverErrCh <- err
			return
		}
		// Expect ACK frame.
		tag, body, err = ReadMCSFrame(conn)
		if err != nil || tag != 7 || hex.EncodeToString(body) != "10011a003a0e080c120a0a08303a72696e672d31" {
			serverErrCh <- fmt.Errorf("expected selective ack after ring, got tag=%d err=%v", tag, err)
			return
		}
		ackCount.Add(1)

		// 5. Send aes128gcm CALL_END_ANSWERED_MOBILE push.
		endJSON := `{"data":{"PushType":"CALL_END_ANSWERED_MOBILE","PlaceId":"P99","AccessControlId":"AC88","Call-ID":"CALL-XYZ"}}`
		framedEnd, err := EncryptWebPushAES128GCM([]byte(endJSON), clientPub, authSecret, nil, nil)
		if err != nil {
			serverErrCh <- err
			return
		}
		endStanza := DataMessageStanza{
			ID:           "stanza-2",
			From:         proptech.BrandSmartDomru.FCMSenderID,
			Category:     proptech.BrandSmartDomru.FCMBundleID,
			PersistentID: "0:end-1",
			StreamID:     3,
			ImmediateAck: true,
			AppData:      []AppData{{Key: "content-encoding", Value: "aes128gcm"}},
			RawData:      framedEnd,
		}
		if err := WriteMCSFrame(conn, MCSTagDataMessageStanza, endStanza.Marshal()); err != nil {
			serverErrCh <- err
			return
		}
		tag, body, err = ReadMCSFrame(conn)
		if err != nil || tag != 7 || hex.EncodeToString(body) != "10011a003a0d080c12090a07303a656e642d31" {
			serverErrCh <- fmt.Errorf("expected selective ack after end, got tag=%d err=%v", tag, err)
			return
		}
		ackCount.Add(1)
		serverErrCh <- nil

		// Keep socket open until client closes it on Stop().
		_, _ = io.Copy(io.Discard, conn)
	}

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	binder := &mockBinder{}

	listener := NewListener(ListenerConfig{
		AccountID: "acc-loopback",
		Brand:     proptech.BrandSmartDomru,
		Binder:    binder,
		Store:     store,
		Registrar: reg,
		MTalkAddr: "mock-mtalk:5228",
		Dialer: func(_ context.Context, _ string) (net.Conn, error) {
			c1, c2 := net.Pipe()
			go serveConn(c2)
			return c1, nil
		},
		OnEvent: func(ev DoorbellEvent) {
			eventsCh <- ev
		},
		Logf: func(format string, args ...any) {
			logMu.Lock()
			fmt.Fprintf(&logBuf, format+"\n", args...)
			logMu.Unlock()
		},
		DisableAutoWatchdog: true,
	})

	if err := listener.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	if got := listener.FCMToken(); got != creds.FCMToken {
		t.Fatalf("expected FCMToken %q, got %q", creds.FCMToken, got)
	}

	// Wait for both events.
	select {
	case ev1 := <-eventsCh:
		if ev1.EventType != "ring" || ev1.PlaceID != "P99" || ev1.AccessControlID != "AC88" ||
			ev1.GateName != "Подъезд 2" || ev1.Apartment != "14" || ev1.CallID != "CALL-XYZ" || !ev1.AllowOpen {
			t.Fatalf("unexpected ring event: %+v", ev1)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ring event")
	}

	select {
	case ev2 := <-eventsCh:
		if ev2.EventType != "ended" || ev2.Reason != "answered_elsewhere" || ev2.CallID != "CALL-XYZ" {
			t.Fatalf("unexpected ended event: %+v", ev2)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ended event")
	}

	if err := <-serverErrCh; err != nil {
		t.Fatalf("mock mtalk server error: %v", err)
	}
	if ackCount.Load() != 3 {
		t.Fatalf("expected 3 acks, got %d", ackCount.Load())
	}

	st := listener.Status()
	if !st.Connected || st.Phase != PhaseHealthy || st.BindingPending || st.Brand != "erth" || st.ProjectID != "myhome-3b9cc" {
		t.Fatalf("unexpected status: %+v", st)
	}

	if err := listener.Stop(context.Background(), true); err != nil {
		t.Fatalf("stop: %v", err)
	}
	// Stop is idempotent.
	if err := listener.Stop(context.Background(), false); err != nil {
		t.Fatalf("second stop: %v", err)
	}
	if binder.unregisterCnt != 1 {
		t.Fatalf("expected 1 unregister call, got %d", binder.unregisterCnt)
	}

	// Verify no secrets leaked into logs or Status JSON.
	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	statusJSON, _ := json.Marshal(st)
	for _, secret := range []string{creds.FCMToken, creds.PrivateKeyB64, creds.AuthSecretB64, creds.GcmToken, "778899001122"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("secret leaked in logs: %s", secret)
		}
		if strings.Contains(string(statusJSON), secret) {
			t.Fatalf("secret leaked in status JSON: %s", secret)
		}
	}
}

func TestMTalkAbortsAfterSequentialErrors(t *testing.T) {
	_, store, reg := newStaticCredsAndMockCheckin(t, proptech.BrandMyHome)

	var logins atomic.Int32
	dialer := func(_ context.Context, _ string) (net.Conn, error) {
		c1, c2 := net.Pipe()
		go func() {
			defer func() { _ = c2.Close() }()
			// Accept login then immediately drop socket (connect -> login -> EOF loop).
			// LoginResponse must NOT reset sequentialErrors, so listener aborts after 3!
			_ = ReadMCSVersion(c2)
			_, _, _ = ReadMCSFrame(c2)
			_ = WriteMCSVersion(c2)
			_ = WriteMCSFrame(c2, MCSTagLoginResponse, (LoginResponse{ID: "x"}).Marshal())
			logins.Add(1)
		}()
		return c1, nil
	}

	listener := NewListener(ListenerConfig{
		AccountID:           "acc-abort",
		Brand:               proptech.BrandMyHome,
		Store:               store,
		Registrar:           reg,
		MTalkAddr:           "mock-mtalk:5228",
		Dialer:              dialer,
		AbortAfterErrors:    3,
		ReconnectDelay:      10 * time.Millisecond,
		Logf:                func(string, ...any) {},
		DisableAutoWatchdog: true,
	})
	defer func() {
		if err := listener.Stop(context.Background(), false); err != nil {
			t.Errorf("stop listener: %v", err)
		}
	}()

	_ = listener.Start(context.Background())

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !listener.Status().Connected {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if listener.Status().Connected {
		t.Fatalf("expected session to abort after %d sequential errors", DefaultAbortAfterErrors)
	}
	if got := logins.Load(); got != 3 {
		t.Fatalf("expected exactly 3 login attempts before abort, got %d", got)
	}
}

// --- 7. Circuit-Breaker State Machine & Pending-Binding Retry Tests -------- //

func newHealthyPipeDialer(allowDial *atomic.Bool, attempts *atomic.Int32) MTalkDialer {
	return func(_ context.Context, _ string) (net.Conn, error) {
		if attempts != nil {
			attempts.Add(1)
		}
		if allowDial != nil && !allowDial.Load() {
			return nil, errors.New("SECRET-UPSTREAM-DIAL-ERROR")
		}
		c1, c2 := net.Pipe()
		go func() {
			defer func() { _ = c2.Close() }()
			_ = ReadMCSVersion(c2)
			_, _, _ = ReadMCSFrame(c2)
			_ = WriteMCSVersion(c2)
			_ = WriteMCSFrame(c2, MCSTagLoginResponse, (LoginResponse{ID: "ok"}).Marshal())
			_, _ = io.Copy(io.Discard, c2)
		}()
		return c1, nil
	}
}

func TestCircuitBreakerTransitionsBackoffAndRecovery(t *testing.T) {
	_, store, reg := newStaticCredsAndMockCheckin(t, proptech.BrandSmartDomru)

	var allowDial atomic.Bool // initially false (Google down)
	var dialAttempts atomic.Int32

	var logLines []string
	var logMu sync.Mutex
	listener := NewListener(ListenerConfig{
		AccountID: "acc-cb",
		Brand:     proptech.BrandSmartDomru,
		Store:     store,
		Registrar: reg,
		MTalkAddr: "mock-mtalk:5228",
		Dialer:    newHealthyPipeDialer(&allowDial, &dialAttempts),
		Logf: func(format string, args ...any) {
			logMu.Lock()
			logLines = append(logLines, fmt.Sprintf(format, args...))
			logMu.Unlock()
		},
		DisableAutoWatchdog: true,
	})
	defer func() {
		if err := listener.Stop(context.Background(), false); err != nil {
			t.Errorf("stop listener: %v", err)
		}
	}()

	base := time.Date(2026, 8, 10, 9, 0, 0, 0, time.UTC)

	// Initial start fails gracefully; phase stays HEALTHY, Connected=false.
	if err := listener.Start(context.Background()); err != nil {
		t.Fatalf("start should degrade gracefully: %v", err)
	}
	if st := listener.Status(); st.Connected || st.Phase != PhaseHealthy {
		t.Fatalf("expected degraded healthy after failed start, got %+v", st)
	}
	if dialAttempts.Load() != 1 {
		t.Fatalf("expected 1 dial attempt on start, got %d", dialAttempts.Load())
	}

	// Tick 1: HEALTHY -> SUSPECT (observe only, NO dial!).
	listener.WatchdogTick(context.Background(), base)
	if st := listener.Status(); st.Phase != PhaseSuspect {
		t.Fatalf("tick 1: expected SUSPECT, got %+v", st)
	}
	if dialAttempts.Load() != 1 {
		t.Fatalf("SUSPECT tick must not reconnect, got %d attempts", dialAttempts.Load())
	}

	// Tick 2: SUSPECT -> VERIFYING (performs 1 reconnect attempt).
	listener.WatchdogTick(context.Background(), base.Add(2*time.Minute))
	if st := listener.Status(); st.Phase != PhaseVerifying {
		t.Fatalf("tick 2: expected VERIFYING, got %+v", st)
	}
	if dialAttempts.Load() != 2 {
		t.Fatalf("SUSPECT->VERIFYING should attempt 1 reconnect, got %d", dialAttempts.Load())
	}

	// Tick 3: VERIFYING (still inactive) -> OPEN with 15m backoff.
	t3 := base.Add(4 * time.Minute)
	listener.WatchdogTick(context.Background(), t3)
	st := listener.Status()
	if st.Phase != PhaseOpen || st.NextProbeAt == nil || !st.NextProbeAt.Equal(t3.Add(15*time.Minute)) {
		t.Fatalf("tick 3: expected OPEN + 15m, got %+v", st)
	}

	// Quiet tick before deadline: zero dials and zero new log lines!
	logMu.Lock()
	logsBefore := len(logLines)
	logMu.Unlock()
	listener.WatchdogTick(context.Background(), t3.Add(14*time.Minute))
	if dialAttempts.Load() != 2 {
		t.Fatalf("OPEN tick before deadline must not dial")
	}
	logMu.Lock()
	logsAfter := len(logLines)
	logMu.Unlock()
	if logsAfter != logsBefore {
		t.Fatalf("OPEN tick before deadline must be quiet, added %d logs", logsAfter-logsBefore)
	}

	// Advance through remaining backoff steps: 1h, 6h, 24h, 24h (capped).
	expectedDelays := []time.Duration{1 * time.Hour, 6 * time.Hour, 24 * time.Hour, 24 * time.Hour}
	probeAt := *st.NextProbeAt
	for i, wantDelay := range expectedDelays {
		// At deadline: OPEN -> VERIFYING (probe attempt fails).
		listener.WatchdogTick(context.Background(), probeAt)
		if listener.Status().Phase != PhaseVerifying {
			t.Fatalf("step %d: expected VERIFYING on probe", i)
		}
		// Next tick: VERIFYING -> OPEN with next backoff delay.
		checkAt := probeAt.Add(2 * time.Minute)
		listener.WatchdogTick(context.Background(), checkAt)
		st = listener.Status()
		if st.Phase != PhaseOpen || st.NextProbeAt == nil || !st.NextProbeAt.Equal(checkAt.Add(wantDelay)) {
			t.Fatalf("step %d: expected OPEN + %s, got %+v", i, wantDelay, st)
		}
		probeAt = *st.NextProbeAt
	}

	// Now allow MTalk server to succeed on the next probe!
	allowDial.Store(true)
	listener.WatchdogTick(context.Background(), probeAt)
	st = listener.Status()
	if st.Phase != PhaseVerifying || !st.Connected {
		t.Fatalf("expected VERIFYING + Connected after successful probe, got %+v", st)
	}

	// Following healthy tick confirms recovery -> HEALTHY and resets backoff.
	listener.WatchdogTick(context.Background(), probeAt.Add(2*time.Minute))
	st = listener.Status()
	if st.Phase != PhaseHealthy || !st.Connected || st.NextProbeAt != nil {
		t.Fatalf("expected HEALTHY with cleared NextProbeAt, got %+v", st)
	}

	// Confirm raw upstream error string was never logged.
	logMu.Lock()
	allLogs := strings.Join(logLines, "\n")
	logMu.Unlock()
	if strings.Contains(allLogs, "SECRET-UPSTREAM-DIAL-ERROR") {
		t.Fatalf("raw error text leaked into logs: %s", allLogs)
	}
}

func TestPendingOperatorBindingRetrySchedule(t *testing.T) {
	_, store, reg := newStaticCredsAndMockCheckin(t, proptech.BrandSmartDomru)

	// Fail on start (1), fail on first healthy tick (2), fail at +15m (3), succeed at +1h15m (4).
	binder := &mockBinder{
		registerErrs: []error{
			errors.New("operator 503 #1"),
			errors.New("operator 503 #2"),
			errors.New("operator 503 #3"),
			nil,
		},
	}

	listener := NewListener(ListenerConfig{
		AccountID:           "acc-bind",
		Brand:               proptech.BrandSmartDomru,
		Binder:              binder,
		Store:               store,
		Registrar:           reg,
		MTalkAddr:           "mock-mtalk:5228",
		Dialer:              newHealthyPipeDialer(nil, nil),
		Logf:                func(string, ...any) {},
		DisableAutoWatchdog: true,
	})
	defer func() {
		if err := listener.Stop(context.Background(), false); err != nil {
			t.Errorf("stop listener: %v", err)
		}
	}()

	if err := listener.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	// Socket must stay connected even though operator binding failed!
	if st := listener.Status(); !st.Connected || !st.BindingPending {
		t.Fatalf("expected connected with binding_pending=true, got %+v", st)
	}
	if binder.registerCalls != 1 {
		t.Fatalf("expected 1 bind attempt on start, got %d", binder.registerCalls)
	}

	now := time.Date(2026, 8, 10, 9, 0, 0, 0, time.UTC)

	// Healthy tick 1: retries immediately, fails -> next retry in 15m.
	listener.WatchdogTick(context.Background(), now)
	if binder.registerCalls != 2 || !listener.Status().BindingPending || !listener.Status().Connected {
		t.Fatalf("after tick 1: calls=%d status=%+v", binder.registerCalls, listener.Status())
	}

	// Within 15m backoff: no extra bind calls.
	listener.WatchdogTick(context.Background(), now.Add(2*time.Minute))
	listener.WatchdogTick(context.Background(), now.Add(14*time.Minute))
	if binder.registerCalls != 2 {
		t.Fatalf("should not retry binding before 15m backoff, calls=%d", binder.registerCalls)
	}

	// At +15m: retries, fails -> next retry in 1h (+75m).
	listener.WatchdogTick(context.Background(), now.Add(15*time.Minute))
	if binder.registerCalls != 3 {
		t.Fatalf("expected 3rd bind call at +15m, got %d", binder.registerCalls)
	}
	listener.WatchdogTick(context.Background(), now.Add(74*time.Minute))
	if binder.registerCalls != 3 {
		t.Fatalf("should not retry binding before +75m, calls=%d", binder.registerCalls)
	}

	// At +75m: succeeds! Further healthy ticks must NOT call RegisterPushDevice again.
	listener.WatchdogTick(context.Background(), now.Add(75*time.Minute))
	if binder.registerCalls != 4 || listener.Status().BindingPending {
		t.Fatalf("expected binding restored at +75m: calls=%d status=%+v", binder.registerCalls, listener.Status())
	}
	listener.WatchdogTick(context.Background(), now.Add(77*time.Minute))
	if binder.registerCalls != 4 {
		t.Fatalf("binding should not retry after success, calls=%d", binder.registerCalls)
	}
}

func TestListenerStopDuringConnectAndHeartbeatLoop(t *testing.T) {
	_, store, reg := newStaticCredsAndMockCheckin(t, proptech.BrandSmartDomru)

	// 1. Stop during in-flight operator bind leaves listener cleanly stopped without dialing MTalk.
	bindEntered := make(chan struct{})
	releaseBind := make(chan struct{})
	var dialCalled atomic.Bool

	gatedBinder := &gatedPushBinder{
		onRegister: func(_ context.Context, _ string) error {
			close(bindEntered)
			<-releaseBind
			return nil
		},
	}

	l1 := NewListener(ListenerConfig{
		AccountID: "acc-stop-race",
		Brand:     proptech.BrandSmartDomru,
		Binder:    gatedBinder,
		Store:     store,
		Registrar: reg,
		MTalkAddr: "mock-mtalk:5228",
		Dialer: func(_ context.Context, _ string) (net.Conn, error) {
			dialCalled.Store(true)
			return nil, errors.New("should not dial")
		},
		Logf: func(string, ...any) {},
	})

	startDone := make(chan struct{})
	go func() {
		_ = l1.Start(context.Background())
		close(startDone)
	}()

	<-bindEntered
	stopDone := make(chan struct{})
	go func() {
		_ = l1.Stop(context.Background(), false)
		close(stopDone)
	}()
	time.Sleep(10 * time.Millisecond)
	close(releaseBind)
	<-startDone
	<-stopDone

	if dialCalled.Load() {
		t.Fatal("MTalk dial must not be called if Stop arrived during bind")
	}
	if l1.Status().Connected {
		t.Fatal("stopped listener must not report Connected")
	}

	// 2. Client-initiated HeartbeatPing is sent periodically and answered with HeartbeatAck.
	pingReceived := make(chan struct{}, 2)
	l2 := NewListener(ListenerConfig{
		AccountID:         "acc-hb",
		Brand:             proptech.BrandSmartDomru,
		Store:             store,
		Registrar:         reg,
		MTalkAddr:         "mock-mtalk:5228",
		HeartbeatInterval: 20 * time.Millisecond,
		Dialer: func(_ context.Context, _ string) (net.Conn, error) {
			c1, c2 := net.Pipe()
			go func() {
				defer func() { _ = c2.Close() }()
				_ = ReadMCSVersion(c2)
				_, _, _ = ReadMCSFrame(c2)
				_ = WriteMCSVersion(c2)
				_ = WriteMCSFrame(c2, MCSTagLoginResponse, (LoginResponse{ID: "ok"}).Marshal())
				for {
					tag, _, err := ReadMCSFrame(c2)
					if err != nil {
						return
					}
					if tag == MCSTagHeartbeatPing {
						select {
						case pingReceived <- struct{}{}:
						default:
						}
						_ = WriteMCSFrame(c2, MCSTagHeartbeatAck, (HeartbeatAck{StreamID: 1}).Marshal())
					}
				}
			}()
			return c1, nil
		},
		Logf:                func(string, ...any) {},
		DisableAutoWatchdog: true,
	})
	defer func() {
		if err := l2.Stop(context.Background(), false); err != nil {
			t.Errorf("stop listener: %v", err)
		}
	}()

	if err := l2.Start(context.Background()); err != nil {
		t.Fatalf("start l2: %v", err)
	}
	select {
	case <-pingReceived:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for client HeartbeatPing")
	}
}

type gatedPushBinder struct {
	onRegister func(context.Context, string) error
}

func (g *gatedPushBinder) RegisterPushDevice(ctx context.Context, token string) error {
	if g.onRegister != nil {
		return g.onRegister(ctx, token)
	}
	return nil
}

func (g *gatedPushBinder) UnregisterPushDevice(context.Context) error { return nil }

func TestHeartbeatClosesSilentConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, server := net.Pipe()
		defer func() { _ = server.Close() }()
		s := &mtalkSession{listener: NewListener(ListenerConfig{}), conn: client, done: make(chan struct{}), lastMessage: time.Now(), lastStreamID: 1}
		s.wg.Add(1)
		go s.heartbeatLoop()
		defer func() { close(s.done); _ = client.Close(); s.wg.Wait() }()
		start := time.Now()
		tag, body, err := ReadMCSFrame(server)
		if err != nil || tag != MCSTagHeartbeatPing || !bytes.Equal(body, []byte{0x10, 1}) || time.Since(start) != 20*time.Second {
			t.Fatalf("unexpected heartbeat %d %x %v after %v", tag, body, err, time.Since(start))
		}
		if _, _, err := ReadMCSFrame(server); !errors.Is(err, io.EOF) || time.Since(start) != 25*time.Second {
			t.Fatalf("silent connection: %v after %v", err, time.Since(start))
		}
	})
}
