package go2rtc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ad/domru/config"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type mockStream struct {
	srcs           []string
	producerActive bool
	bytesRecv      *int64
	externalUsers  int // non-preload viewers
}

type mockRequest struct {
	Method string
	Path   string
	Query  string
	Auth   string
}

type mockGo2RTC struct {
	baseURL string

	mu              sync.Mutex
	closed          bool
	username        string
	password        string
	apiStatus       int
	putStreamStatus int
	streams         map[string]*mockStream
	preloads        map[string]bool
	requests        []mockRequest
}

func newMockGo2RTC(username, password string) *mockGo2RTC {
	return &mockGo2RTC{
		baseURL:   "http://127.0.0.1:1984",
		username:  username,
		password:  password,
		apiStatus: http.StatusOK,
		streams:   make(map[string]*mockStream),
		preloads:  make(map[string]bool),
	}
}

func (m *mockGo2RTC) close() {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
}

func (m *mockGo2RTC) httpClient() *http.Client {
	return &http.Client{
		Timeout: DefaultStreamAPITimeout,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if err := req.Context().Err(); err != nil {
				return nil, err
			}
			m.mu.Lock()
			isClosed := m.closed
			m.mu.Unlock()
			if isClosed {
				return nil, fmt.Errorf("dial tcp 127.0.0.1:1984: connect: connection refused for %s", req.URL.String())
			}
			rec := httptest.NewRecorder()
			m.serveHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		}),
	}
}

func (m *mockGo2RTC) newClient(rtspHost string, rtspPort int, dial DialFunc) *Client {
	return NewClient(ClientConfig{
		BaseURL:     m.baseURL,
		RTSPHost:    rtspHost,
		RTSPPort:    rtspPort,
		Username:    m.username,
		Password:    m.password,
		HTTPClient:  m.httpClient(),
		DialContext: dial,
	})
}

func (m *mockGo2RTC) expectedAuth() string {
	if m.username == "" || m.password == "" {
		return ""
	}
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(m.username+":"+m.password))
}

func (m *mockGo2RTC) serveHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.requests = append(m.requests, mockRequest{
		Method: r.Method,
		Path:   r.URL.Path,
		Query:  r.URL.RawQuery,
		Auth:   r.Header.Get("Authorization"),
	})
	wantAuth := m.expectedAuth()
	apiStatus := m.apiStatus
	putStreamStatus := m.putStreamStatus
	m.mu.Unlock()

	if wantAuth != "" && r.Header.Get("Authorization") != wantAuth {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	switch r.URL.Path {
	case "/api":
		if apiStatus != http.StatusOK {
			w.WriteHeader(apiStatus)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"1.9.8"}`))

	case "/api/streams":
		switch r.Method {
		case http.MethodGet:
			src := r.URL.Query().Get("src")
			w.Header().Set("Content-Type", "application/json")
			m.mu.Lock()
			if src != "" {
				st, ok := m.streams[src]
				if !ok {
					m.mu.Unlock()
					_, _ = w.Write([]byte(`{}`))
					return
				}
				payload := m.buildStreamPayloadLocked(src, st)
				m.mu.Unlock()
				_ = json.NewEncoder(w).Encode(payload)
				return
			}
			all := make(map[string]any, len(m.streams))
			for name, st := range m.streams {
				all[name] = m.buildStreamPayloadLocked(name, st)
			}
			m.mu.Unlock()
			_ = json.NewEncoder(w).Encode(all)

		case http.MethodPatch:
			name := r.URL.Query().Get("name")
			src := r.URL.Query().Get("src")
			m.mu.Lock()
			st, ok := m.streams[name]
			if !ok {
				bytesVal := int64(4096)
				st = &mockStream{producerActive: true, bytesRecv: &bytesVal}
				m.streams[name] = st
			}
			st.srcs = []string{src}
			st.producerActive = true
			m.mu.Unlock()
			w.WriteHeader(http.StatusOK)

		case http.MethodPut:
			if putStreamStatus != 0 && putStreamStatus != http.StatusOK {
				w.WriteHeader(putStreamStatus)
				return
			}
			name := r.URL.Query().Get("name")
			srcs := r.URL.Query()["src"]
			m.mu.Lock()
			bytesVal := int64(1024)
			m.streams[name] = &mockStream{
				srcs:           append([]string(nil), srcs...),
				producerActive: true,
				bytesRecv:      &bytesVal,
			}
			m.mu.Unlock()
			w.WriteHeader(http.StatusOK)

		case http.MethodDelete:
			src := r.URL.Query().Get("src")
			m.mu.Lock()
			_, existed := m.streams[src]
			delete(m.streams, src)
			m.mu.Unlock()
			if !existed {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)

		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}

	case "/api/preload":
		switch r.Method {
		case http.MethodGet:
			m.mu.Lock()
			out := make(map[string]string, len(m.preloads))
			for name := range m.preloads {
				out[name] = ""
			}
			m.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)

		case http.MethodPut:
			src := r.URL.Query().Get("src")
			m.mu.Lock()
			m.preloads[src] = true
			if st, ok := m.streams[src]; ok {
				st.producerActive = true
			}
			m.mu.Unlock()
			w.WriteHeader(http.StatusOK)

		case http.MethodDelete:
			src := r.URL.Query().Get("src")
			m.mu.Lock()
			_, existed := m.preloads[src]
			delete(m.preloads, src)
			m.mu.Unlock()
			if !existed {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)

		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}

	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (m *mockGo2RTC) buildStreamPayloadLocked(name string, st *mockStream) map[string]any {
	producers := make([]map[string]any, 0, len(st.srcs))
	for _, s := range st.srcs {
		p := map[string]any{"url": s}
		if st.producerActive {
			p["remote_addr"] = "10.0.0.1:554"
			if st.bytesRecv != nil {
				p["bytes_recv"] = *st.bytesRecv
			}
		}
		producers = append(producers, p)
	}
	totalConsumers := st.externalUsers
	if m.preloads[name] {
		totalConsumers++
	}
	consumers := make([]map[string]any, totalConsumers)
	for i := range consumers {
		consumers[i] = map[string]any{"id": i + 1}
	}
	return map[string]any{
		"producers": producers,
		"consumers": consumers,
	}
}

func (m *mockGo2RTC) hasStream(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.streams[name]
	return ok
}

func (m *mockGo2RTC) hasPreload(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.preloads[name]
}

func (m *mockGo2RTC) streamSrcs(name string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.streams[name]
	if !ok {
		return nil
	}
	return append([]string(nil), st.srcs...)
}

func (m *mockGo2RTC) setProducerActive(name string, active bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.streams[name]; ok {
		st.producerActive = active
	}
}

func (m *mockGo2RTC) setExternalUsers(name string, count int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.streams[name]; ok {
		st.externalUsers = count
	}
}

func (m *mockGo2RTC) deleteStreamDirect(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.streams, name)
}

func openTCPDialer(wantAddr string) DialFunc {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "tcp" {
			return nil, fmt.Errorf("unexpected network %q", network)
		}
		if wantAddr != "" && address != wantAddr {
			return nil, fmt.Errorf("unexpected address %q, want %q", address, wantAddr)
		}
		c1, c2 := net.Pipe()
		go func() { _ = c2.Close() }()
		return c1, nil
	}
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

func TestClientValidate(t *testing.T) {
	t.Run("http_ok_and_tcp_ok", func(t *testing.T) {
		srv := newMockGo2RTC("admin", "s3cr3t!")
		client := NewClient(ClientConfig{
			BaseURL:     srv.baseURL,
			RTSPHost:    "127.0.0.1",
			RTSPPort:    8554,
			Username:    "admin",
			Password:    "s3cr3t!",
			HTTPClient:  srv.httpClient(),
			DialContext: openTCPDialer("127.0.0.1:8554"),
		})
		res := client.Validate(context.Background())
		if !res.OK || res.Error != "" {
			t.Fatalf("expected OK validation, got %+v", res)
		}
		if res.RTSPHost != "127.0.0.1" || res.RTSPPort != 8554 {
			t.Fatalf("unexpected RTSP host/port: %+v", res)
		}
		// Ensure temporary validation stream was cleaned up.
		srv.mu.Lock()
		remaining := len(srv.streams)
		srv.mu.Unlock()
		if remaining != 0 {
			t.Fatalf("expected temporary validation stream to be deleted, found %d streams", remaining)
		}
	})

	t.Run("auth_failed", func(t *testing.T) {
		srv := newMockGo2RTC("admin", "correct-pass")
		client := NewClient(ClientConfig{
			BaseURL:     srv.baseURL,
			Username:    "admin",
			Password:    "wrong-pass",
			HTTPClient:  srv.httpClient(),
			DialContext: openTCPDialer("127.0.0.1:8554"),
		})
		res := client.Validate(context.Background())
		if res.OK || res.Error != "go2rtc_auth_failed" {
			t.Fatalf("expected go2rtc_auth_failed, got %+v", res)
		}
	})

	t.Run("http_unreachable_status", func(t *testing.T) {
		srv := newMockGo2RTC("", "")
		srv.apiStatus = http.StatusBadGateway
		client := srv.newClient("", 0, openTCPDialer("127.0.0.1:8554"))
		res := client.Validate(context.Background())
		if res.OK || res.Error != "go2rtc_unreachable" {
			t.Fatalf("expected go2rtc_unreachable, got %+v", res)
		}
	})

	t.Run("http_unreachable_transport", func(t *testing.T) {
		srv := newMockGo2RTC("", "")
		srv.close()
		client := srv.newClient("", 0, openTCPDialer("127.0.0.1:8554"))
		res := client.Validate(context.Background())
		if res.OK || res.Error != "go2rtc_unreachable" {
			t.Fatalf("expected go2rtc_unreachable, got %+v", res)
		}
	})

	t.Run("streams_api_failed", func(t *testing.T) {
		srv := newMockGo2RTC("", "")
		srv.putStreamStatus = http.StatusInternalServerError
		client := srv.newClient("", 0, openTCPDialer("127.0.0.1:8554"))
		res := client.Validate(context.Background())
		if res.OK || res.Error != "go2rtc_streams_api_failed" {
			t.Fatalf("expected go2rtc_streams_api_failed, got %+v", res)
		}
	})

	t.Run("tcp_rtsp_port_closed", func(t *testing.T) {
		srv := newMockGo2RTC("", "")
		dialCalled := false
		client := NewClient(ClientConfig{
			BaseURL:    srv.baseURL,
			RTSPHost:   "127.0.0.1",
			RTSPPort:   18554,
			HTTPClient: srv.httpClient(),
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				dialCalled = true
				if address != "127.0.0.1:18554" {
					t.Errorf("unexpected probe address %q", address)
				}
				return nil, errors.New("connection refused")
			},
			RTSPProbeTimeout: 200 * time.Millisecond,
		})
		res := client.Validate(context.Background())
		if !dialCalled {
			t.Fatal("expected DialContext to be invoked for RTSP probe")
		}
		if res.OK || res.Error != "go2rtc_rtsp_port_closed" {
			t.Fatalf("expected go2rtc_rtsp_port_closed, got %+v", res)
		}
	})

	t.Run("tcp_rtsp_probe_timeout", func(t *testing.T) {
		srv := newMockGo2RTC("", "")
		client := NewClient(ClientConfig{
			BaseURL:    srv.baseURL,
			HTTPClient: srv.httpClient(),
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
			RTSPProbeTimeout: 40 * time.Millisecond,
		})
		start := time.Now()
		res := client.Validate(context.Background())
		elapsed := time.Since(start)
		if res.OK || res.Error != "go2rtc_rtsp_port_closed" {
			t.Fatalf("expected go2rtc_rtsp_port_closed on timeout, got %+v", res)
		}
		if elapsed > time.Second {
			t.Fatalf("RTSP probe took too long: %v", elapsed)
		}
	})

	t.Run("empty_base_url", func(t *testing.T) {
		client := NewClient(ClientConfig{})
		res := client.Validate(context.Background())
		if res.OK || res.Error != "go2rtc_required_fields" {
			t.Fatalf("expected go2rtc_required_fields, got %+v", res)
		}
	})
}

func TestClientStreamsPreloadBasicAuthAndSanitization(t *testing.T) {
	srv := newMockGo2RTC("user:name", "p@ss/word")
	client := NewClient(ClientConfig{
		BaseURL:    srv.baseURL + "/",
		Username:   "user:name",
		Password:   "p@ss/word",
		HTTPClient: srv.httpClient(),
	})

	if client.RTSPHost() != "127.0.0.1" {
		t.Fatalf("expected derived RTSP host 127.0.0.1, got %q", client.RTSPHost())
	}
	if client.RTSPPort() != DefaultRTSPPort {
		t.Fatalf("expected default RTSP port %d, got %d", DefaultRTSPPort, client.RTSPPort())
	}
	if got := client.StreamName("42"); got != "eg_42" {
		t.Fatalf("expected eg_42, got %q", got)
	}

	gotRTSP := client.RTSPURL("eg_42")
	wantRTSP := "rtsp://user%3Aname:p%40ss%2Fword@127.0.0.1:8554/eg_42"
	if gotRTSP != wantRTSP {
		t.Fatalf("RTSPURL = %q, want %q", gotRTSP, wantRTSP)
	}
	gotSanitized := client.SanitizedRTSPURL("eg_42")
	if gotSanitized != "rtsp://127.0.0.1:8554/eg_42" {
		t.Fatalf("SanitizedRTSPURL = %q", gotSanitized)
	}

	ctx := context.Background()
	secretOpURL := "rtsp://operator.example/live?token=TOP_SECRET_TOKEN_999"
	if err := client.PatchStream(ctx, "eg_42", "ffmpeg:"+secretOpURL+"#video=copy#audio=aac#audio=opus"); err != nil {
		t.Fatalf("PatchStream: %v", err)
	}
	if err := client.EnablePreload(ctx, "eg_42"); err != nil {
		t.Fatalf("EnablePreload: %v", err)
	}

	streams, err := client.GetStreams(ctx)
	if err != nil {
		t.Fatalf("GetStreams: %v", err)
	}
	info, ok := streams["eg_42"]
	if !ok {
		t.Fatalf("eg_42 missing from GetStreams: %+v", streams)
	}
	if !info.ProducerActive || info.ConsumerCount != 1 || len(info.Producers) != 1 {
		t.Fatalf("unexpected StreamInfo: %+v", info)
	}
	if info.Producers[0].BytesRecv == nil || *info.Producers[0].BytesRecv != 4096 {
		t.Fatalf("expected BytesRecv=4096, got %+v", info.Producers[0])
	}
	// Verify JSON of StreamInfo never contains raw operator URL or secret token.
	rawJSON, _ := json.Marshal(streams)
	if strings.Contains(string(rawJSON), "TOP_SECRET_TOKEN_999") || strings.Contains(string(rawJSON), "operator.example") {
		t.Fatalf("GetStreams leaked raw operator source URL: %s", rawJSON)
	}

	// Inactive producer detection (only "url" field present in producer object).
	srv.setProducerActive("eg_42", false)
	single, err := client.GetStream(ctx, "eg_42")
	if err != nil || single == nil {
		t.Fatalf("GetStream: %v, %+v", err, single)
	}
	if single.ProducerActive {
		t.Fatalf("expected ProducerActive=false when producer only has url field")
	}

	if err := client.PutStream(ctx, "eg_multi", []string{"rtsp://127.0.0.1:8554/eg_42#media=video", "http://127.0.0.1:12345"}); err != nil {
		t.Fatalf("PutStream: %v", err)
	}
	if srcs := srv.streamSrcs("eg_multi"); len(srcs) != 2 || srcs[0] != "rtsp://127.0.0.1:8554/eg_42#media=video" || srcs[1] != "http://127.0.0.1:12345" {
		t.Fatalf("unexpected PutStream srcs: %+v", srcs)
	}

	if err := client.DeletePreload(ctx, "eg_42"); err != nil {
		t.Fatalf("DeletePreload: %v", err)
	}
	// Idempotent 404 delete preload & stream.
	if err := client.DeletePreload(ctx, "eg_42"); err != nil {
		t.Fatalf("second DeletePreload (404) should succeed: %v", err)
	}
	if err := client.DeleteStream(ctx, "eg_42"); err != nil {
		t.Fatalf("DeleteStream: %v", err)
	}
	if err := client.DeleteStream(ctx, "eg_42"); err != nil {
		t.Fatalf("second DeleteStream (404) should succeed: %v", err)
	}

	// Verify Basic Auth was sent on every request.
	srv.mu.Lock()
	defer srv.mu.Unlock()
	wantHeader := srv.expectedAuth()
	for _, req := range srv.requests {
		if req.Auth != wantHeader {
			t.Errorf("request %s %s missing/wrong Authorization header: %q", req.Method, req.Path, req.Auth)
		}
	}
}

func TestClientErrorSanitization(t *testing.T) {
	srv := newMockGo2RTC("", "")
	srv.close()

	client := srv.newClient("", 0, nil)
	secretURL := "rtsp://secret.operator.local/cam?auth=NEVER_LEAK_THIS"
	err := client.PatchStream(context.Background(), "eg_1", "ffmpeg:"+secretURL+"#video=copy")
	if err == nil {
		t.Fatal("expected error against closed server")
	}
	if strings.Contains(err.Error(), "NEVER_LEAK_THIS") || strings.Contains(err.Error(), "secret.operator.local") {
		t.Fatalf("error string leaked operator URL: %q", err.Error())
	}
}

func TestEnsureStreamDedupAndFormatting(t *testing.T) {
	srv := newMockGo2RTC("u", "p")
	var fetchCalls atomic.Int32
	fetchStarted := make(chan struct{}, 1)
	releaseFetch := make(chan struct{})

	settings := config.Go2RTCSettings{
		Enabled:  true,
		BaseURL:  srv.baseURL,
		RTSPHost: "10.1.2.3:9554",
		Username: "u",
		Password: "p",
		KeepWarm: false,
	}
	mgr := NewStreamManager(ManagerOptions{
		Settings: settings,
		Client:   srv.newClient("10.1.2.3:9554", 0, nil),
		Fetcher: func(ctx context.Context, target CameraTarget) (string, error) {
			fetchCalls.Add(1)
			select {
			case fetchStarted <- struct{}{}:
			default:
			}
			<-releaseFetch
			return fmt.Sprintf("rtsp://op.invalid/stream/%s?tok=secret", target.CameraID), nil
		},
		OpenReuseWindow: 5 * time.Second,
	})
	defer func() { _ = mgr.Stop(context.Background()) }()

	const callers = 6
	results := make([]string, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = mgr.EnsureStream(context.Background(), CameraTarget{
				CameraID: "cam1",
				Name:     "Front Door",
			})
		}(i)
	}

	<-fetchStarted
	time.Sleep(25 * time.Millisecond)
	close(releaseFetch)
	wg.Wait()

	if got := fetchCalls.Load(); got != 1 {
		t.Fatalf("expected 1 deduplicated fetch call, got %d", got)
	}
	wantURL := "rtsp://u:p@10.1.2.3:9554/eg_cam1"
	for i := 0; i < callers; i++ {
		if errs[i] != nil {
			t.Fatalf("caller %d error: %v", i, errs[i])
		}
		if results[i] != wantURL {
			t.Fatalf("caller %d url = %q, want %q", i, results[i], wantURL)
		}
	}

	srcs := srv.streamSrcs("eg_cam1")
	wantSrc := "ffmpeg:rtsp://op.invalid/stream/cam1?tok=secret#video=copy#audio=aac#audio=opus"
	if len(srcs) != 1 || srcs[0] != wantSrc {
		t.Fatalf("patched stream srcs = %+v, want [%q]", srcs, wantSrc)
	}
	if srv.hasPreload("eg_cam1") {
		t.Fatal("preload should NOT be enabled when keep_warm=false")
	}

	// Rapid sequential call within OpenReuseWindow should reuse without re-minting.
	u2, err := mgr.EnsureStream(context.Background(), CameraTarget{CameraID: "cam1"})
	if err != nil || u2 != wantURL {
		t.Fatalf("reuse EnsureStream got (%q, %v)", u2, err)
	}
	if got := fetchCalls.Load(); got != 1 {
		t.Fatalf("expected reuse without second fetch, got %d fetches", got)
	}
}

func TestStartupJitterAndBackoffMath(t *testing.T) {
	mgr := NewStreamManager(ManagerOptions{
		JitterSeed: "entry-1",
	})
	d1 := mgr.startupOffset("1001")
	d2 := mgr.startupOffset("1001")
	if d1 != d2 {
		t.Fatalf("startupOffset not deterministic: %v vs %v", d1, d2)
	}
	for _, cid := range []string{"1", "2", "1001", "cam-a", "cam-b", "999999"} {
		d := mgr.startupOffset(cid)
		if d < 0 || d >= 60*time.Second {
			t.Fatalf("startupOffset(%q) = %v, want in [0, 60s)", cid, d)
		}
	}

	expected := []struct {
		failures int
		want     time.Duration
	}{
		{1, 15 * time.Second},
		{2, 30 * time.Second},
		{3, 60 * time.Second},
		{4, 120 * time.Second},
		{5, 240 * time.Second},
		{6, 300 * time.Second},
		{7, 300 * time.Second},
		{10000, 300 * time.Second},
	}
	for _, tc := range expected {
		if got := cappedBackoff(tc.failures, DefaultRetryInitial, DefaultRetryMax); got != tc.want {
			t.Errorf("cappedBackoff(%d) = %v, want %v", tc.failures, got, tc.want)
		}
	}
}

func TestProactiveRefreshAndFailureBackoff(t *testing.T) {
	srv := newMockGo2RTC("", "")
	var attempts atomic.Int32
	var successes atomic.Int32

	mgr := NewStreamManager(ManagerOptions{
		Settings: config.Go2RTCSettings{
			Enabled:  true,
			BaseURL:  srv.baseURL,
			KeepWarm: true,
		},
		Client: srv.newClient("", 0, nil),
		Fetcher: func(ctx context.Context, target CameraTarget) (string, error) {
			n := attempts.Add(1)
			if n <= 2 {
				return "", errors.New("temporary operator error")
			}
			s := successes.Add(1)
			return fmt.Sprintf("rtsp://op.invalid/%s/v%d", target.CameraID, s), nil
		},
		RefreshInterval:   60 * time.Millisecond,
		ReconcileInterval: 10 * time.Second, // keep reconcile out of the way
		StartupJitterMax:  -1,               // immediate start
		RetryInitial:      25 * time.Millisecond,
		RetryMax:          80 * time.Millisecond,
	})
	defer func() { _ = mgr.Stop(context.Background()) }()

	ctx := context.Background()
	if err := mgr.SyncCameras(ctx, []CameraTarget{{CameraID: "c1", Name: "Cam 1"}}); err != nil {
		t.Fatalf("SyncCameras: %v", err)
	}
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Wait for 2 failures + initial recovery + at least 1 proactive refresh (2 successes total).
	waitForCondition(t, 2*time.Second, "backoff recovery and proactive refresh", func() bool {
		return successes.Load() >= 2 && srv.hasPreload("eg_c1")
	})

	st := mgr.Status(ctx)
	if len(st.Cameras) != 1 || st.Cameras[0].FailureCount != 0 || st.Cameras[0].Status != "ready" {
		t.Fatalf("expected recovered ready camera with FailureCount=0, got %+v", st.Cameras)
	}
}

func TestKeepWarmHiddenFilteringAndReconcile(t *testing.T) {
	srv := newMockGo2RTC("", "")
	var fetchByCam sync.Map

	mgr := NewStreamManager(ManagerOptions{
		Settings: config.Go2RTCSettings{
			Enabled:        true,
			BaseURL:        srv.baseURL,
			KeepWarm:       true,
			KeepWarmHidden: false,
		},
		Client: srv.newClient("", 0, nil),
		Fetcher: func(ctx context.Context, target CameraTarget) (string, error) {
			val, _ := fetchByCam.LoadOrStore(target.CameraID, new(atomic.Int32))
			n := val.(*atomic.Int32).Add(1)
			return fmt.Sprintf("rtsp://op.invalid/%s/%d", target.CameraID, n), nil
		},
		RefreshInterval:     10 * time.Second,
		ReconcileInterval:   50 * time.Millisecond,
		StartupJitterMax:    -1,
		PolicyEnableStagger: -1,
	})
	defer func() { _ = mgr.Stop(context.Background()) }()

	ctx := context.Background()
	targets := []CameraTarget{
		{CameraID: "vis", Name: "Visible", Hidden: false},
		{CameraID: "hid", Name: "Hidden", Hidden: true},
	}
	if err := mgr.SyncCameras(ctx, targets); err != nil {
		t.Fatalf("SyncCameras: %v", err)
	}
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	waitForCondition(t, 1*time.Second, "visible camera preloaded", func() bool {
		return srv.hasStream("eg_vis") && srv.hasPreload("eg_vis")
	})
	if srv.hasStream("eg_hid") || srv.hasPreload("eg_hid") {
		t.Fatal("hidden camera must not be preloaded when keep_warm_hidden=false")
	}

	// Simulate go2rtc losing the stream: 1-min (50ms in test) reconcile must restore it.
	srv.deleteStreamDirect("eg_vis")
	waitForCondition(t, 1*time.Second, "reconcile restores missing stream", func() bool {
		return srv.hasStream("eg_vis") && srv.hasPreload("eg_vis")
	})

	// Simulate producer going inactive: reconcile must re-PATCH and re-arm preload.
	beforeCount := func() int32 {
		v, _ := fetchByCam.Load("vis")
		return v.(*atomic.Int32).Load()
	}()
	srv.setProducerActive("eg_vis", false)
	waitForCondition(t, 1*time.Second, "reconcile restores inactive producer", func() bool {
		v, _ := fetchByCam.Load("vis")
		return v.(*atomic.Int32).Load() > beforeCount && srv.hasPreload("eg_vis")
	})

	// Enable keep_warm_hidden in place: client must be reused and hidden camera preloaded.
	origClient := mgr.Client()
	if err := mgr.UpdateConfig(ctx, config.Go2RTCSettings{
		Enabled:        true,
		BaseURL:        srv.baseURL,
		KeepWarm:       true,
		KeepWarmHidden: true,
	}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	if mgr.Client() != origClient {
		t.Fatal("expected UpdateConfig with unchanged transport/auth to reuse existing Client")
	}
	waitForCondition(t, 1*time.Second, "hidden camera preloaded after keep_warm_hidden=true", func() bool {
		return srv.hasStream("eg_hid") && srv.hasPreload("eg_hid")
	})
}

func TestUpdateConfigPolicyTogglePreservesActiveViewers(t *testing.T) {
	srv := newMockGo2RTC("", "")
	mgr := NewStreamManager(ManagerOptions{
		Settings: config.Go2RTCSettings{
			Enabled:  true,
			BaseURL:  srv.baseURL,
			KeepWarm: true,
		},
		Client: srv.newClient("", 0, nil),
		Fetcher: func(ctx context.Context, target CameraTarget) (string, error) {
			return "rtsp://op.invalid/" + target.CameraID, nil
		},
		RefreshInterval:   10 * time.Second,
		ReconcileInterval: 10 * time.Second,
		StartupJitterMax:  -1,
	})
	defer func() { _ = mgr.Stop(context.Background()) }()

	ctx := context.Background()
	if err := mgr.SyncCameras(ctx, []CameraTarget{
		{CameraID: "idle_cam", Name: "Idle"},
		{CameraID: "viewed_cam", Name: "Viewed"},
	}); err != nil {
		t.Fatalf("SyncCameras: %v", err)
	}
	if _, err := mgr.EnsureStream(ctx, CameraTarget{CameraID: "idle_cam"}); err != nil {
		t.Fatalf("EnsureStream idle_cam: %v", err)
	}
	if _, err := mgr.EnsureStream(ctx, CameraTarget{CameraID: "viewed_cam"}); err != nil {
		t.Fatalf("EnsureStream viewed_cam: %v", err)
	}
	if !srv.hasPreload("eg_idle_cam") || !srv.hasPreload("eg_viewed_cam") {
		t.Fatal("expected both cameras to be preloaded")
	}

	// Simulate an active external viewer on viewed_cam.
	srv.setExternalUsers("eg_viewed_cam", 1)

	origClient := mgr.Client()
	// Toggle keep_warm off in place.
	if err := mgr.UpdateConfig(ctx, config.Go2RTCSettings{
		Enabled:  true,
		BaseURL:  srv.baseURL,
		KeepWarm: false,
	}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	if mgr.Client() != origClient {
		t.Fatal("expected Client to stay identical on policy-only UpdateConfig")
	}

	// Both preloads removed.
	if srv.hasPreload("eg_idle_cam") || srv.hasPreload("eg_viewed_cam") {
		t.Fatal("expected all preloads removed when keep_warm disabled")
	}
	// Idle stream deleted, active-viewer stream preserved!
	if srv.hasStream("eg_idle_cam") {
		t.Fatal("expected idle stream eg_idle_cam to be deleted")
	}
	if !srv.hasStream("eg_viewed_cam") {
		t.Fatal("expected active-viewer stream eg_viewed_cam to be preserved without disrupting viewer")
	}

	st := mgr.Status(ctx)
	var viewedStatus *CameraStatus
	for i := range st.Cameras {
		if st.Cameras[i].CameraID == "viewed_cam" {
			viewedStatus = &st.Cameras[i]
		}
	}
	if viewedStatus == nil || !viewedStatus.CleanupPending || viewedStatus.ConsumerCount != 1 {
		t.Fatalf("expected viewed_cam cleanup_pending=true consumer_count=1, got %+v", viewedStatus)
	}

	// Now change transport/auth: Client must be rebuilt and old preloads (if any) cleared.
	if err := mgr.UpdateConfig(ctx, config.Go2RTCSettings{
		Enabled:  true,
		BaseURL:  "http://127.0.0.1:2984",
		RTSPHost: "10.9.8.7",
		Username: "newuser",
		Password: "newpass",
		KeepWarm: false,
	}); err != nil {
		t.Fatalf("UpdateConfig transport change: %v", err)
	}
	if mgr.Client() == origClient {
		t.Fatal("expected new Client instance when transport/auth changed")
	}
	if mgr.Client().RTSPHost() != "10.9.8.7" {
		t.Fatalf("expected updated RTSPHost 10.9.8.7, got %q", mgr.Client().RTSPHost())
	}
}

func TestPutAndRemoveCallStream(t *testing.T) {
	t.Run("video_and_audio_mux", func(t *testing.T) {
		srv := newMockGo2RTC("admin", "secret-pass")
		mgr := NewStreamManager(ManagerOptions{
			Settings: config.Go2RTCSettings{
				Enabled:  true,
				BaseURL:  srv.baseURL,
				RTSPHost: "192.168.1.50",
				Username: "admin",
				Password: "secret-pass",
			},
			Client: srv.newClient("192.168.1.50", 0, nil),
			Fetcher: func(ctx context.Context, target CameraTarget) (string, error) {
				return "rtsp://op.secret.host/live?token=OP_SECRET_42", nil
			},
		})
		defer func() { _ = mgr.Stop(context.Background()) }()

		ctx := context.Background()
		callURL, err := mgr.PutCallStream(ctx, "777", "http://192.168.1.10:41234")
		if err != nil {
			t.Fatalf("PutCallStream: %v", err)
		}
		wantCallURL := "rtsp://admin:secret-pass@192.168.1.50:8554/eg_intercom_call"
		if callURL != wantCallURL {
			t.Fatalf("callURL = %q, want %q", callURL, wantCallURL)
		}

		// Verify camera stream was patched and call stream was PUT with loopback video + bridge audio (no creds/tokens!).
		if !srv.hasStream("eg_777") {
			t.Fatal("expected eg_777 to be registered before eg_intercom_call")
		}
		callSrcs := srv.streamSrcs(DefaultCallStreamName)
		if len(callSrcs) != 2 {
			t.Fatalf("expected 2 sources in eg_intercom_call, got %+v", callSrcs)
		}
		if callSrcs[0] != "rtsp://127.0.0.1:8554/eg_777#media=video" || callSrcs[1] != "http://192.168.1.10:41234" {
			t.Fatalf("unexpected eg_intercom_call srcs: %+v", callSrcs)
		}
		for _, s := range callSrcs {
			if strings.Contains(s, "secret-pass") || strings.Contains(s, "OP_SECRET_42") {
				t.Fatalf("call stream PUT leaked secret into go2rtc config: %q", s)
			}
		}

		if err := mgr.RemoveCallStream(ctx); err != nil {
			t.Fatalf("RemoveCallStream: %v", err)
		}
		if srv.hasStream(DefaultCallStreamName) {
			t.Fatal("expected eg_intercom_call to be removed")
		}
		// Second removal (404) is idempotent.
		if err := mgr.RemoveCallStream(ctx); err != nil {
			t.Fatalf("idempotent RemoveCallStream: %v", err)
		}
	})

	t.Run("audio_only_fallback_when_video_fetch_fails", func(t *testing.T) {
		srv := newMockGo2RTC("", "")
		mgr := NewStreamManager(ManagerOptions{
			Settings: config.Go2RTCSettings{
				Enabled: true,
				BaseURL: srv.baseURL,
			},
			Client: srv.newClient("", 0, nil),
			Fetcher: func(ctx context.Context, target CameraTarget) (string, error) {
				return "", errors.New("operator stream unavailable")
			},
		})
		defer func() { _ = mgr.Stop(context.Background()) }()

		callURL, err := mgr.PutCallStream(context.Background(), "777", "http://192.168.1.10:41235")
		if err != nil {
			t.Fatalf("expected audio-only fallback to succeed, got %v", err)
		}
		if callURL != "rtsp://127.0.0.1:8554/eg_intercom_call" {
			t.Fatalf("unexpected callURL: %q", callURL)
		}
		callSrcs := srv.streamSrcs(DefaultCallStreamName)
		if len(callSrcs) != 1 || callSrcs[0] != "http://192.168.1.10:41235" {
			t.Fatalf("expected audio-only source, got %+v", callSrcs)
		}
	})
}

func TestStatusSanitization(t *testing.T) {
	srv := newMockGo2RTC("secret_user", "SUPER_SECRET_PASSWORD")
	mgr := NewStreamManager(ManagerOptions{
		Settings: config.Go2RTCSettings{
			Enabled:  true,
			BaseURL:  srv.baseURL,
			RTSPHost: "10.20.30.40",
			Username: "secret_user",
			Password: "SUPER_SECRET_PASSWORD",
			KeepWarm: true,
		},
		Client: srv.newClient("10.20.30.40", 0, nil),
		Fetcher: func(ctx context.Context, target CameraTarget) (string, error) {
			return "rtsp://operator.secret.example/cam?token=RAW_OPERATOR_TOKEN_XYZ", nil
		},
	})
	defer func() { _ = mgr.Stop(context.Background()) }()

	ctx := context.Background()
	if _, err := mgr.EnsureStream(ctx, CameraTarget{
		CameraID:  "55",
		AccountID: "acc-1",
		PlaceID:   "place-9",
		Name:      "Gate",
	}); err != nil {
		t.Fatalf("EnsureStream: %v", err)
	}
	if _, err := mgr.PutCallStream(ctx, "55", "http://127.0.0.1:45555"); err != nil {
		t.Fatalf("PutCallStream: %v", err)
	}

	status := mgr.Status(ctx)
	if !status.Enabled || !status.Configured || !status.Connected || !status.AuthConfigured {
		t.Fatalf("unexpected status flags: %+v", status)
	}
	if status.CallStream != DefaultCallStreamName || status.CallRTSPURL != "rtsp://10.20.30.40:8554/eg_intercom_call" {
		t.Fatalf("unexpected call stream status: %q / %q", status.CallStream, status.CallRTSPURL)
	}
	if len(status.Cameras) != 1 {
		t.Fatalf("expected 1 camera in status, got %d", len(status.Cameras))
	}
	cam := status.Cameras[0]
	if cam.RTSPURL != "rtsp://10.20.30.40:8554/eg_55" {
		t.Fatalf("expected sanitized RTSP URL, got %q", cam.RTSPURL)
	}
	if !cam.Present || !cam.Preloaded || !cam.ProducerActive || cam.ConsumerCount != 1 {
		t.Fatalf("unexpected camera live metadata: %+v", cam)
	}

	raw, err := json.Marshal(status)
	if err != nil {
		t.Fatalf("marshal status: %v", err)
	}
	jsonStr := string(raw)
	for _, forbidden := range []string{
		"SUPER_SECRET_PASSWORD",
		"secret_user",
		"RAW_OPERATOR_TOKEN_XYZ",
		"operator.secret.example",
	} {
		if strings.Contains(jsonStr, forbidden) {
			t.Fatalf("Status JSON leaked secret %q: %s", forbidden, jsonStr)
		}
	}
}

func TestStopPreloadCleanupAndUnreachableTolerance(t *testing.T) {
	t.Run("removes_owned_preloads_and_call_stream", func(t *testing.T) {
		srv := newMockGo2RTC("", "")
		mgr := NewStreamManager(ManagerOptions{
			Settings: config.Go2RTCSettings{
				Enabled:  true,
				BaseURL:  srv.baseURL,
				KeepWarm: true,
			},
			Client: srv.newClient("", 0, nil),
			Fetcher: func(ctx context.Context, target CameraTarget) (string, error) {
				return "rtsp://op.invalid/" + target.CameraID, nil
			},
			RefreshInterval:   50 * time.Millisecond,
			ReconcileInterval: 50 * time.Millisecond,
			StartupJitterMax:  -1,
		})

		ctx := context.Background()
		if err := mgr.SyncCameras(ctx, []CameraTarget{{CameraID: "c1"}, {CameraID: "c2"}}); err != nil {
			t.Fatalf("SyncCameras: %v", err)
		}
		if err := mgr.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		waitForCondition(t, 1*time.Second, "both preloads active", func() bool {
			return srv.hasPreload("eg_c1") && srv.hasPreload("eg_c2")
		})
		if _, err := mgr.PutCallStream(ctx, "c1", "http://127.0.0.1:49999"); err != nil {
			t.Fatalf("PutCallStream: %v", err)
		}

		if err := mgr.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if srv.hasPreload("eg_c1") || srv.hasPreload("eg_c2") {
			t.Fatal("expected Stop to remove all manager-owned preloads")
		}
		if srv.hasStream(DefaultCallStreamName) {
			t.Fatal("expected Stop to remove active call stream")
		}
		// Idempotent second Stop.
		if err := mgr.Stop(ctx); err != nil {
			t.Fatalf("second Stop: %v", err)
		}
	})

	t.Run("tolerates_unreachable_go2rtc_on_stop", func(t *testing.T) {
		srv := newMockGo2RTC("", "")
		mgr := NewStreamManager(ManagerOptions{
			Settings: config.Go2RTCSettings{
				Enabled:  true,
				BaseURL:  srv.baseURL,
				KeepWarm: true,
			},
			Client: srv.newClient("", 0, nil),
			Fetcher: func(ctx context.Context, target CameraTarget) (string, error) {
				return "rtsp://op.invalid/" + target.CameraID, nil
			},
			RefreshInterval:   10 * time.Second,
			ReconcileInterval: 10 * time.Second,
			StartupJitterMax:  -1,
		})

		ctx := context.Background()
		if _, err := mgr.EnsureStream(ctx, CameraTarget{CameraID: "down1"}); err != nil {
			t.Fatalf("EnsureStream: %v", err)
		}
		if !srv.hasPreload("eg_down1") {
			t.Fatal("expected preload before server shutdown")
		}

		// Shut down go2rtc before Stop().
		srv.close()

		stopCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := mgr.Stop(stopCtx); err != nil {
			t.Fatalf("Stop should tolerate unreachable go2rtc without error, got: %v", err)
		}
	})
}
