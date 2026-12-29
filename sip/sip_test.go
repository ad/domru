package sip

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ad/domru/fcm"
	"github.com/ad/domru/proptech"
)

// --- 1. SIP Message unit tests --------------------------------------------- //

func TestParseAndSerializeMessage_MultiHeadersAndCompactForms(t *testing.T) {
	raw := strings.Join([]string{
		"INVITE sip:user1@127.0.0.1:5066 SIP/2.0",
		"v: SIP/2.0/UDP 10.0.0.1:5060;branch=z9hG4bK-1",
		"Via: SIP/2.0/UDP 10.0.0.2:5060;branch=z9hG4bK-2",
		"Record-Route: <sip:10.0.0.1;lr>",
		"Record-Route: <sip:10.0.0.2;lr>",
		"f: \"Door\" <sip:door@example.test>;tag=remote1",
		"t: <sip:user1@example.test>",
		"i: call-abc-123@example.test",
		"CSeq: 1 INVITE",
		"m: <sip:door@10.0.0.2:5060>",
		"c: application/sdp",
		"l: 999",
		"",
		"v=0\r\n",
	}, "\r\n")

	msg := ParseMessage(raw)
	if msg.IsResponse() {
		t.Fatalf("expected request, got response")
	}
	if got := msg.Method(); got != "INVITE" {
		t.Fatalf("Method() = %q, want INVITE", got)
	}
	vias := msg.RawLines("Via")
	if len(vias) != 2 || vias[0] != "v: SIP/2.0/UDP 10.0.0.1:5060;branch=z9hG4bK-1" || vias[1] != "Via: SIP/2.0/UDP 10.0.0.2:5060;branch=z9hG4bK-2" {
		t.Fatalf("Via raw lines mismatch: %#v", vias)
	}
	rrs := msg.Values("record-route")
	if len(rrs) != 2 || rrs[0] != "<sip:10.0.0.1;lr>" || rrs[1] != "<sip:10.0.0.2;lr>" {
		t.Fatalf("Record-Route values mismatch: %#v", rrs)
	}
	if got := msg.First("Call-ID"); got != "call-abc-123@example.test" {
		t.Fatalf("Call-ID = %q", got)
	}
	if got := msg.First("contact"); got != "<sip:door@10.0.0.2:5060>" {
		t.Fatalf("Contact = %q", got)
	}

	serialized := msg.Serialize()
	if !strings.Contains(serialized, "Content-Length: 5\r\n\r\nv=0\r\n") {
		t.Fatalf("Serialize() did not fix Content-Length or CRLF framing:\n%q", serialized)
	}
	reparsed := ParseMessage(serialized)
	if reparsed.Body != "v=0\r\n" || len(reparsed.RawLines("via")) != 2 {
		t.Fatalf("reparse failed: body=%q vias=%d", reparsed.Body, len(reparsed.RawLines("via")))
	}
}

func TestParseResponseStatusCode(t *testing.T) {
	msg := ParseMessage("SIP/2.0 401 Unauthorized\r\nCSeq: 1 REGISTER\r\nContent-Length: 0\r\n\r\n")
	if !msg.IsResponse() || msg.StatusCode() != 401 || msg.Method() != "" {
		t.Fatalf("unexpected response parse: isResp=%v code=%d method=%q", msg.IsResponse(), msg.StatusCode(), msg.Method())
	}
}

// --- 2. Digest MD5 unit tests ---------------------------------------------- //

func TestDigestAuth_QopAndLegacy(t *testing.T) {
	// ParseChallenge with qop="auth,auth-int" selects "auth".
	ch, err := ParseChallenge(`Digest realm="sip.example.test", nonce="dcd98b7102dd2f0e8b11d0f600bfb0c093", qop="auth-int, auth", algorithm=MD5`)
	if err != nil {
		t.Fatalf("ParseChallenge error: %v", err)
	}
	if ch.Realm != "sip.example.test" || ch.Nonce != "dcd98b7102dd2f0e8b11d0f600bfb0c093" || ch.Qop != "auth" {
		t.Fatalf("unexpected challenge: %+v", ch)
	}

	// RFC 2617 §3.5 test vector verification (qop=auth).
	gotQop := DigestResponse("Mufasa", "Circle Of Life", "testrealm@host.com",
		"dcd98b7102dd2f0e8b11d0f600bfb0c093", "GET", "/dir/index.html",
		"auth", "0a4f113b", "00000001")
	wantQop := "6629fae49393a05397450978507c4ef1"
	if gotQop != wantQop {
		t.Fatalf("RFC 2617 DigestResponse = %s, want %s", gotQop, wantQop)
	}

	// Legacy MD5 (no qop).
	ha1 := MD5Hex("alice:example.test:secret")
	ha2 := MD5Hex("REGISTER:sip:example.test")
	wantLegacy := MD5Hex(ha1 + ":nonce123:" + ha2)
	gotLegacy := DigestResponse("alice", "secret", "example.test", "nonce123", "REGISTER", "sip:example.test", "", "", "")
	if gotLegacy != wantLegacy {
		t.Fatalf("legacy DigestResponse = %s, want %s", gotLegacy, wantLegacy)
	}

	// BuildRegisterAuthorization (qop=auth) produces verifiable Authorization header.
	authHdr := BuildRegisterAuthorization("alice", "secret", "example.test", "nonce123", "sip:example.test", "auth")
	parsed, err := ParseChallenge(authHdr) // same key=val grammar
	if err != nil {
		t.Fatalf("failed to parse generated Authorization: %v", err)
	}
	if parsed.Realm != "example.test" || parsed.Qop != "auth" {
		t.Fatalf("unexpected Authorization params: %+v", parsed)
	}
	if !strings.Contains(authHdr, `nc=00000001, cnonce="`) {
		t.Fatalf("missing nc/cnonce in Authorization: %s", authHdr)
	}

	if _, err := ParseChallenge(`Digest realm="only"`); err == nil {
		t.Fatalf("expected error for challenge missing nonce")
	}
}

// --- 3. SDP unit tests ----------------------------------------------------- //

func TestSDP_ParseAndBuildAnswer(t *testing.T) {
	offer := strings.Join([]string{
		"v=0",
		"o=FreeSWITCH 123 456 IN IP4 192.168.1.10",
		"s=FreeSWITCH",
		"c=IN IP4 192.168.1.10",
		"t=0 0",
		"m=video badport RTP/AVP 96",  // malformed port: must be skipped safely
		"m=truncated",                 // truncated: must be skipped safely
		"m=audio 24500 RTP/AVP 0 8 101",
		"a=rtpmap:0 PCMU/8000",
		"a=rtpmap:8 PCMA/8000",
		"a=ptime:20",
		"",
	}, "\r\n")

	ao, ok := ExtractAudioOffer(offer)
	if !ok {
		t.Fatalf("ExtractAudioOffer failed on valid offer")
	}
	if ao.PayloadType != 0 || ao.Codec != "PCMU/8000" || ao.RemoteIP != "192.168.1.10" || ao.RemotePort != 24500 {
		t.Fatalf("unexpected AudioOffer: %+v", ao)
	}

	ans := BuildG711Answer("192.168.1.50", 40016, PayloadTypePCMU, "PCMU/8000", 42)
	for _, want := range []string{
		"v=0\r\n",
		"c=IN IP4 192.168.1.50\r\n",
		"m=audio 40016 RTP/AVP 0\r\n",
		"a=rtpmap:0 PCMU/8000\r\n",
		"a=ptime:20\r\n",
		"a=sendrecv\r\n",
	} {
		if !strings.Contains(ans, want) {
			t.Fatalf("SDP answer missing %q:\n%s", want, ans)
		}
	}

	if _, ok := ExtractAudioOffer("v=0\r\nc=IN IP4 1.2.3.4\r\nm=audio 0 RTP/AVP 0\r\n"); ok {
		t.Fatalf("expected ExtractAudioOffer to reject port 0")
	}

	// Prefer PCMU(0) over PCMA(8) even when 8 is listed first: m=audio ... 8 0.
	offer80 := strings.Join([]string{
		"v=0",
		"c=IN IP4 192.168.1.20",
		"m=audio 25000 RTP/AVP 8 0 101",
		"a=rtpmap:8 PCMA/8000",
		"a=rtpmap:0 PCMU/8000",
		"",
	}, "\r\n")
	ao80, ok := ExtractAudioOffer(offer80)
	if !ok || ao80.PayloadType != PayloadTypePCMU || ao80.Codec != "PCMU/8000" {
		t.Fatalf("expected m=audio ... 8 0 to prefer PCMU(0), got %+v ok=%v", ao80, ok)
	}

	// Fall back to PCMA(8) when PCMU(0) is absent.
	offer8Only := strings.Join([]string{
		"v=0",
		"c=IN IP4 192.168.1.21",
		"m=audio 25002 RTP/AVP 8 101",
		"a=rtpmap:8 PCMA/8000",
		"",
	}, "\r\n")
	ao8, ok := ExtractAudioOffer(offer8Only)
	if !ok || ao8.PayloadType != PayloadTypePCMA || ao8.Codec != "PCMA/8000" {
		t.Fatalf("expected PCMA-only offer to select PCMA(8), got %+v ok=%v", ao8, ok)
	}
}

// --- 4. STUN unit tests ---------------------------------------------------- //

func TestSTUN_BuildAndParseResponses(t *testing.T) {
	var tx [12]byte
	copy(tx[:], []byte("123456789012"))
	req := BuildSTUNBindingRequest(tx)
	if len(req) != 20 || !IsSTUNPacket(req) {
		t.Fatalf("invalid STUN Binding Request: len=%d", len(req))
	}
	if binary.BigEndian.Uint16(req[0:2]) != stunBindingRequest {
		t.Fatalf("wrong STUN message type")
	}
	if !bytes.Equal(req[8:20], tx[:]) {
		t.Fatalf("txID mismatch")
	}

	// Build XOR-MAPPED-ADDRESS response for 203.0.113.42:54321.
	wantIP := net.IPv4(203, 0, 113, 42).To4()
	wantPort := uint16(54321)
	resp := make([]byte, 20+12)
	binary.BigEndian.PutUint16(resp[0:2], stunBindingResponse)
	binary.BigEndian.PutUint16(resp[2:4], 12)
	binary.BigEndian.PutUint32(resp[4:8], stunMagicCookie)
	copy(resp[8:20], tx[:])
	binary.BigEndian.PutUint16(resp[20:22], stunAttrXORMapped)
	binary.BigEndian.PutUint16(resp[22:24], 8)
	resp[25] = 0x01 // IPv4
	binary.BigEndian.PutUint16(resp[26:28], wantPort^uint16(stunMagicCookie>>16))
	rawIP := binary.BigEndian.Uint32(wantIP)
	binary.BigEndian.PutUint32(resp[28:32], rawIP^stunMagicCookie)

	gotIP, gotPort, ok := ParseSTUNBindingResponse(resp)
	if !ok || gotIP != "203.0.113.42" || gotPort != 54321 {
		t.Fatalf("ParseSTUNBindingResponse(XOR) = (%q, %d, %v)", gotIP, gotPort, ok)
	}

	// Legacy MAPPED-ADDRESS (0x0001).
	binary.BigEndian.PutUint16(resp[20:22], stunAttrMapped)
	binary.BigEndian.PutUint16(resp[26:28], wantPort)
	binary.BigEndian.PutUint32(resp[28:32], rawIP)
	gotIP, gotPort, ok = ParseSTUNBindingResponse(resp)
	if !ok || gotIP != "203.0.113.42" || gotPort != 54321 {
		t.Fatalf("ParseSTUNBindingResponse(MAPPED) = (%q, %d, %v)", gotIP, gotPort, ok)
	}

	if _, _, ok := ParseSTUNBindingResponse([]byte("short")); ok {
		t.Fatalf("expected failure on truncated STUN packet")
	}
}

// --- 5. Dialog builders unit tests ----------------------------------------- //

func TestDialogBuilders(t *testing.T) {
	contact := BuildContact("u100", "192.168.1.5", 5066, PushParams{
		FCMToken:  "tok-xyz",
		PushAppID: proptech.BrandMyHome.SIPPushAppID,
		FCMCallID: "fcm-call-9",
	})
	wantContact := "<sip:u100@192.168.1.5:5066;app-id=com.novotelecom.domophone;pn-type=google;Call-Id:%20fcm-call-9;pn-tok=tok-xyz>"
	if contact != wantContact {
		t.Fatalf("BuildContact = %q, want %q", contact, wantContact)
	}

	reg := BuildRegister(RegisterParams{
		Login:     "u100",
		Realm:     "sip.test",
		LocalIP:   "192.168.1.5",
		LocalPort: 5066,
		CallID:    "reg-1@192.168.1.5",
		FromTag:   "ftag",
		CSeq:      1,
		Contact:   contact,
		Branch:    "z9hG4bKabc",
		UserAgent: DefaultSIPUserAgent,
		Expires:   30,
		AcceptSDP: true,
	})
	regMsg := ParseMessage(reg)
	if regMsg.First("expires") != "30" || regMsg.First("accept") != "application/sdp" {
		t.Fatalf("REGISTER missing Expires: 30 or Accept: application/sdp:\n%s", reg)
	}

	invRaw := strings.Join([]string{
		"INVITE sip:u100@192.168.1.5:5066 SIP/2.0",
		"Via: SIP/2.0/UDP 10.0.0.1:5060;branch=z9hG4bK1",
		"Via: SIP/2.0/UDP 10.0.0.2:5060;branch=z9hG4bK2",
		"Record-Route: <sip:10.0.0.1;lr>",
		"Record-Route: <sip:10.0.0.2;lr>",
		"From: <sip:panel@sip.test>;tag=rem1",
		"To: <sip:u100@sip.test>",
		"Call-ID: inv-call-1@sip.test",
		"CSeq: 7 INVITE",
		"Contact: <sip:panel@10.0.0.2:5060>",
		"Content-Length: 0",
		"",
		"",
	}, "\r\n")
	inv := ParseMessage(invRaw)

	trying := ParseMessage(BuildTrying(inv))
	if trying.StatusCode() != 100 || len(trying.RawLines("via")) != 2 || strings.Contains(trying.First("to"), ";tag=") {
		t.Fatalf("invalid 100 Trying: %s", trying.Serialize())
	}

	sdp := BuildG711Answer("192.168.1.5", 40016, 0, "PCMU/8000", 1)
	okMsg := ParseMessage(BuildInviteOK(inv, sdp, "ltag9", "<sip:u100@192.168.1.5:5066;transport=udp>", DefaultSIPUserAgent))
	if okMsg.StatusCode() != 200 || len(okMsg.RawLines("via")) != 2 || len(okMsg.RawLines("record-route")) != 2 {
		t.Fatalf("200 OK did not echo all Via/Record-Route headers:\n%s", okMsg.Serialize())
	}
	if !strings.HasSuffix(okMsg.First("to"), ";tag=ltag9") {
		t.Fatalf("200 OK missing local To tag: %q", okMsg.First("to"))
	}

	dlg := ExtractDialog(inv, "ltag9")
	bye := ParseMessage(BuildBye(dlg, "192.168.1.5", 5066, DefaultSIPUserAgent, 2, "z9hG4bKbye"))
	if bye.StartLine != "BYE sip:panel@10.0.0.2:5060 SIP/2.0" {
		t.Fatalf("unexpected BYE start line: %q", bye.StartLine)
	}
	routes := bye.Values("route")
	if len(routes) != 2 || routes[0] != "<sip:10.0.0.1;lr>" || routes[1] != "<sip:10.0.0.2;lr>" {
		t.Fatalf("BYE Route headers mismatch: %#v", routes)
	}
}

// --- 6. G.711 & UplinkSink unit tests -------------------------------------- //

func TestG711_RoundTripAndSilence(t *testing.T) {
	if got := LinearToULaw(0); got != SilencePCMU {
		t.Fatalf("LinearToULaw(0) = 0x%02X, want 0x%02X", got, SilencePCMU)
	}
	if got := ULawToLinear(SilencePCMU); got != 0 {
		t.Fatalf("ULawToLinear(0xFF) = %d, want 0", got)
	}
	if got := LinearToALaw(0); got != SilencePCMA {
		t.Fatalf("LinearToALaw(0) = 0x%02X, want 0x%02X", got, SilencePCMA)
	}

	testSamples := []int16{-30000, -16000, -4000, -500, -60, 0, 60, 500, 4000, 16000, 30000}
	pcm := make([]byte, len(testSamples)*2+1) // include trailing odd byte to test defensive truncation
	for i, s := range testSamples {
		binary.LittleEndian.PutUint16(pcm[i*2:i*2+2], uint16(s))
	}

	for _, pt := range []int{PayloadTypePCMU, PayloadTypePCMA} {
		encoded, err := PCMToG711(pcm, pt)
		if err != nil {
			t.Fatalf("PCMToG711(pt=%d) err: %v", pt, err)
		}
		if len(encoded) != len(testSamples) {
			t.Fatalf("PCMToG711(pt=%d) len=%d, want %d", pt, len(encoded), len(testSamples))
		}
		decoded, err := G711ToPCM(encoded, pt)
		if err != nil {
			t.Fatalf("G711ToPCM(pt=%d) err: %v", pt, err)
		}
		for i, want := range testSamples {
			got := int16(binary.LittleEndian.Uint16(decoded[i*2 : i*2+2]))
			diff := math.Abs(float64(got) - float64(want))
			// ITU-T G.711 logarithmic quantization step is <= ~4% of amplitude (+16 near zero).
			tol := math.Max(32, math.Abs(float64(want))*0.05)
			if diff > tol {
				t.Fatalf("pt=%d sample[%d]: want=%d got=%d diff=%.1f tol=%.1f", pt, i, want, got, diff, tol)
			}
		}
	}
}

func TestUplinkSink_Resample48kTo8kAndJitterBuffer(t *testing.T) {
	sink := NewUplinkSink(PayloadTypePCMU)

	// Empty sink returns 160 bytes of µ-law silence (0xFF).
	sil := sink.NextFrame()
	if len(sil) != G711FrameBytes || sil[0] != SilencePCMU || sil[G711FrameBytes-1] != SilencePCMU {
		t.Fatalf("empty NextFrame did not return 160B PCMU silence")
	}

	// Generate 40ms of 1 kHz sine wave at 48 kHz (1920 samples = 3840 bytes).
	const (
		inRate = 48000
		freq   = 1000.0
		amp    = 12000.0
		nSamp  = 1920
	)
	pcm48 := make([]byte, nSamp*2)
	for i := 0; i < nSamp; i++ {
		val := int16(math.Round(amp * math.Sin(2*math.Pi*freq*float64(i)/float64(inRate))))
		binary.LittleEndian.PutUint16(pcm48[i*2:i*2+2], uint16(val))
	}

	// Feed in two arbitrary chunks to verify stateful seamless resampling across chunk boundaries.
	sink.Feed(pcm48[:1500], inRate)
	sink.Feed(pcm48[1500:], inRate)

	if got := sink.BufferedFrames(); got != 2 {
		t.Fatalf("BufferedFrames = %d, want 2 (40ms at 20ms/frame)", got)
	}

	f1, ok1 := sink.TryNextFrame()
	f2, ok2 := sink.TryNextFrame()
	if !ok1 || !ok2 || len(f1) != G711FrameBytes || len(f2) != G711FrameBytes {
		t.Fatalf("expected 2 valid 160B frames")
	}

	// Decode frames back to 8 kHz PCM and verify signal energy & peak amplitude match.
	combined := append(append([]byte(nil), f1...), f2...)
	decPCM, err := G711ToPCM(combined, PayloadTypePCMU)
	if err != nil {
		t.Fatalf("G711ToPCM failed: %v", err)
	}
	var maxAbs float64
	zeroCrossings := 0
	var prev int16
	for i := 0; i < len(decPCM)/2; i++ {
		s := int16(binary.LittleEndian.Uint16(decPCM[i*2 : i*2+2]))
		if a := math.Abs(float64(s)); a > maxAbs {
			maxAbs = a
		}
		if i > 0 && ((prev < 0 && s >= 0) || (prev >= 0 && s < 0)) {
			zeroCrossings++
		}
		prev = s
	}
	if maxAbs < 8000 || maxAbs > 14000 {
		t.Fatalf("unexpected decoded peak amplitude: %.1f (want ~11000)", maxAbs)
	}
	// 40ms of 1 kHz sine has 40 full cycles -> ~80 zero crossings.
	if zeroCrossings < 70 || zeroCrossings > 90 {
		t.Fatalf("unexpected zero crossings: %d (want ~80 for 40ms @ 1kHz)", zeroCrossings)
	}

	// Overflow test: feeding > UplinkMaxFrames drops oldest and caps at UplinkMaxFrames.
	chunk8k := make([]byte, G711FrameBytes*2) // 1 frame @ 8kHz
	for i := 0; i < UplinkMaxFrames+15; i++ {
		binary.LittleEndian.PutUint16(chunk8k[0:2], uint16(int16(i*100)))
		sink.Feed(chunk8k, G711SampleRate)
	}
	if got := sink.BufferedFrames(); got != UplinkMaxFrames {
		t.Fatalf("BufferedFrames after overflow = %d, want %d", got, UplinkMaxFrames)
	}
	sink.Clear()
	if got := sink.BufferedFrames(); got != 0 {
		t.Fatalf("BufferedFrames after Clear = %d, want 0", got)
	}
}

// --- 7. Real loopback UDP mock SIP+RTP server & SipManager tests ----------- //

type mockSIPServer struct {
	t        *testing.T
	sipConn  *net.UDPConn
	rtpConn  *net.UDPConn
	realm    string
	login    string
	password string
	nonce    string
	callID   string

	mu            sync.Mutex
	clientSIPAddr *net.UDPAddr
	clientRTPAddr *net.UDPAddr
	inviteMsg     string
	seenRegister  []*Message
	seenTrying    int
	seenOK        []*Message
	seen487       int
	seenCancelOK  int
	seenBye       []*Message
	dropFirstOK   bool
	autoACK       bool
	offerFormats  string // defaults to "0 8"

	tryingCh   chan struct{}
	okCh       chan *Message
	byeCh      chan *Message
	cancel487C chan struct{}
	cancelOKC  chan struct{}
	stopCh     chan struct{}
	wg         sync.WaitGroup
}

func newMockSIPServer(t *testing.T, login, password, realm string) *mockSIPServer {
	t.Helper()
	sipConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("listen mock SIP UDP: %v", err)
	}
	rtpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		_ = sipConn.Close()
		t.Fatalf("listen mock RTP UDP: %v", err)
	}

	s := &mockSIPServer{
		t:          t,
		sipConn:    sipConn,
		rtpConn:    rtpConn,
		realm:      realm,
		login:      login,
		password:   password,
		nonce:      "mocknonce998877",
		callID:     "panel-call-123@mock.test",
		tryingCh:   make(chan struct{}, 4),
		okCh:       make(chan *Message, 8),
		byeCh:      make(chan *Message, 4),
		cancel487C: make(chan struct{}, 4),
		cancelOKC:  make(chan struct{}, 4),
		stopCh:     make(chan struct{}),
	}
	s.wg.Add(1)
	go s.serveSIP()
	return s
}

func (s *mockSIPServer) sipAddrStr() string {
	return s.sipConn.LocalAddr().String()
}

func (s *mockSIPServer) rtpPort() int {
	return s.rtpConn.LocalAddr().(*net.UDPAddr).Port
}

func (s *mockSIPServer) setOptions(dropFirstOK, autoACK bool) {
	s.mu.Lock()
	s.dropFirstOK = dropFirstOK
	s.autoACK = autoACK
	s.mu.Unlock()
}

func (s *mockSIPServer) close() {
	close(s.stopCh)
	_ = s.sipConn.Close()
	_ = s.rtpConn.Close()
	s.wg.Wait()
}

func (s *mockSIPServer) serveSIP() {
	defer s.wg.Done()
	buf := make([]byte, 8192)
	for {
		n, addr, err := s.sipConn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		msg := ParseMessage(string(buf[:n]))
		if !msg.IsResponse() {
			s.handleReq(msg, addr)
		} else {
			s.handleResp(msg, addr)
		}
	}
}

func (s *mockSIPServer) handleReq(msg *Message, addr *net.UDPAddr) {
	switch msg.Method() {
	case "REGISTER":
		s.mu.Lock()
		s.clientSIPAddr = addr
		s.seenRegister = append(s.seenRegister, msg)
		s.mu.Unlock()

		authHdr := msg.First("authorization")
		if authHdr == "" {
			resp := strings.Join([]string{
				"SIP/2.0 401 Unauthorized",
				msg.RawLines("via")[0],
				msg.RawLines("from")[0],
				msg.RawLines("to")[0] + ";tag=srv1",
				msg.RawLines("call-id")[0],
				msg.RawLines("cseq")[0],
				fmt.Sprintf(`WWW-Authenticate: Digest realm="%s", nonce="%s", qop="auth", algorithm=MD5`, s.realm, s.nonce),
				"Content-Length: 0",
				"",
				"",
			}, "\r\n")
			_, _ = s.sipConn.WriteToUDP([]byte(resp), addr)
			return
		}

		// Verify client's MD5 digest response.
		params := parseAuthParams(strings.TrimPrefix(authHdr, "Digest "))
		expected := DigestResponse(
			s.login, s.password, s.realm, s.nonce,
			"REGISTER", "sip:"+s.realm,
			params["qop"], params["cnonce"], params["nc"],
		)
		if params["response"] != expected {
			return
		}

		okResp := strings.Join([]string{
			"SIP/2.0 200 OK",
			msg.RawLines("via")[0],
			msg.RawLines("from")[0],
			msg.RawLines("to")[0] + ";tag=srv1",
			msg.RawLines("call-id")[0],
			msg.RawLines("cseq")[0],
			"Expires: 30",
			"Content-Length: 0",
			"",
			"",
		}, "\r\n")
		_, _ = s.sipConn.WriteToUDP([]byte(okResp), addr)

		// Immediately fork INVITE to the registered client.
		s.sendForkedInvite(addr)

	case "BYE":
		s.mu.Lock()
		s.seenBye = append(s.seenBye, msg)
		s.mu.Unlock()
		_, _ = s.sipConn.WriteToUDP([]byte(BuildSimpleResponse(msg, 200, "OK", "")), addr)
		select {
		case s.byeCh <- msg:
		default:
		}
	}
}

func (s *mockSIPServer) sendForkedInvite(addr *net.UDPAddr) {
	s.mu.Lock()
	formats := s.offerFormats
	s.mu.Unlock()
	if formats == "" {
		formats = "0 8"
	}
	offerLines := []string{
		"v=0",
		"o=mockpanel 1 1 IN IP4 127.0.0.1",
		"s=MockPanel",
		"c=IN IP4 127.0.0.1",
		"t=0 0",
		fmt.Sprintf("m=audio %d RTP/AVP %s", s.rtpPort(), formats),
	}
	for _, f := range strings.Fields(formats) {
		switch f {
		case "0":
			offerLines = append(offerLines, "a=rtpmap:0 PCMU/8000")
		case "8":
			offerLines = append(offerLines, "a=rtpmap:8 PCMA/8000")
		}
	}
	offerLines = append(offerLines, "a=sendrecv", "")
	offerSDP := strings.Join(offerLines, "\r\n")
	inv := strings.Join([]string{
		fmt.Sprintf("INVITE sip:%s@%s SIP/2.0", s.login, addr.String()),
		"Via: SIP/2.0/UDP 127.0.0.1:5060;branch=z9hG4bK-hop1",
		"Via: SIP/2.0/UDP 127.0.0.1:5070;branch=z9hG4bK-hop2",
		"Record-Route: <sip:127.0.0.1:5060;lr>",
		"Record-Route: <sip:127.0.0.1:5070;lr>",
		fmt.Sprintf("From: <sip:panel@%s>;tag=paneltag", s.realm),
		fmt.Sprintf("To: <sip:%s@%s>", s.login, s.realm),
		"Call-ID: " + s.callID,
		"CSeq: 1 INVITE",
		fmt.Sprintf("Contact: <sip:panel@%s>", s.sipAddrStr()),
		"Content-Type: application/sdp",
		fmt.Sprintf("Content-Length: %d", len(offerSDP)),
		"",
		offerSDP,
	}, "\r\n")

	s.mu.Lock()
	s.inviteMsg = inv
	s.mu.Unlock()
	_, _ = s.sipConn.WriteToUDP([]byte(inv), addr)
}

func (s *mockSIPServer) handleResp(msg *Message, addr *net.UDPAddr) {
	code := msg.StatusCode()
	cseq := msg.First("cseq")
	switch {
	case code == 100 && strings.Contains(cseq, "INVITE"):
		s.mu.Lock()
		s.seenTrying++
		s.mu.Unlock()
		select {
		case s.tryingCh <- struct{}{}:
		default:
		}
	case code == 200 && strings.Contains(cseq, "INVITE"):
		s.mu.Lock()
		s.seenOK = append(s.seenOK, msg)
		okCount := len(s.seenOK)
		dropFirst := s.dropFirstOK
		autoACK := s.autoACK
		if offer, ok := ExtractAudioOffer(msg.Body); ok {
			s.clientRTPAddr = &net.UDPAddr{IP: net.ParseIP(offer.RemoteIP), Port: offer.RemotePort}
		}
		s.mu.Unlock()

		select {
		case s.okCh <- msg:
		default:
		}

		if dropFirst && okCount == 1 {
			return // simulate UDP packet loss to trigger T1 retransmit
		}
		if autoACK {
			s.sendACK(addr, msg.First("to"))
		}
	case code == 200 && strings.Contains(cseq, "CANCEL"):
		s.mu.Lock()
		s.seenCancelOK++
		s.mu.Unlock()
		select {
		case s.cancelOKC <- struct{}{}:
		default:
		}
	case code == 487 && strings.Contains(cseq, "INVITE"):
		s.mu.Lock()
		s.seen487++
		s.mu.Unlock()
		select {
		case s.cancel487C <- struct{}{}:
		default:
		}
	}
}

func (s *mockSIPServer) sendACK(addr *net.UDPAddr, toHdr string) {
	ack := strings.Join([]string{
		fmt.Sprintf("ACK sip:%s@%s SIP/2.0", s.login, addr.String()),
		"Via: SIP/2.0/UDP 127.0.0.1:5060;branch=z9hG4bK-ack1",
		fmt.Sprintf("From: <sip:panel@%s>;tag=paneltag", s.realm),
		"To: " + toHdr,
		"Call-ID: " + s.callID,
		"CSeq: 1 ACK",
		"Content-Length: 0",
		"",
		"",
	}, "\r\n")
	_, _ = s.sipConn.WriteToUDP([]byte(ack), addr)
}

func (s *mockSIPServer) sendCancel() {
	s.mu.Lock()
	addr := s.clientSIPAddr
	s.mu.Unlock()
	if addr == nil {
		return
	}
	cancel := strings.Join([]string{
		fmt.Sprintf("CANCEL sip:%s@%s SIP/2.0", s.login, addr.String()),
		"Via: SIP/2.0/UDP 127.0.0.1:5060;branch=z9hG4bK-hop1",
		fmt.Sprintf("From: <sip:panel@%s>;tag=paneltag", s.realm),
		fmt.Sprintf("To: <sip:%s@%s>", s.login, s.realm),
		"Call-ID: " + s.callID,
		"CSeq: 1 CANCEL",
		"Content-Length: 0",
		"",
		"",
	}, "\r\n")
	_, _ = s.sipConn.WriteToUDP([]byte(cancel), addr)
}

func TestSipManager_FullLoopbackCallAndBidirectionalRTP(t *testing.T) {
	srv := newMockSIPServer(t, "sipuser", "supersecret", "sip.mock.test")
	defer srv.close()
	srv.setOptions(false, true)

	mgr := NewManager(ManagerConfig{
		LocalIP: "127.0.0.1",
	})
	defer mgr.SilentHangup()

	creds := Credentials{
		Login:         "sipuser",
		Password:      "supersecret",
		Realm:         "sip.mock.test",
		RegistrarAddr: srv.sipAddrStr(),
	}
	push := PushParams{
		FCMToken:  "fcm-token-abc",
		PushAppID: proptech.BrandMyHome.SIPPushAppID,
		FCMCallID: "fcm-call-77",
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := mgr.RegisterAndHold(ctx, creds, push); err != nil {
		t.Fatalf("RegisterAndHold failed: %v", err)
	}
	if !mgr.Holding() || mgr.InCall() {
		t.Fatalf("expected Holding=true InCall=false, got Holding=%v InCall=%v", mgr.Holding(), mgr.InCall())
	}

	select {
	case <-srv.tryingCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("mock server did not receive 100 Trying")
	}

	// Verify REGISTER wire format (401 challenge + authenticated retry).
	srv.mu.Lock()
	regs := append([]*Message(nil), srv.seenRegister...)
	srv.mu.Unlock()
	if len(regs) != 2 {
		t.Fatalf("expected 2 REGISTER requests (initial + digest), got %d", len(regs))
	}
	if regs[0].First("expires") != "30" || regs[0].First("accept") != "application/sdp" {
		t.Fatalf("REGISTER missing Expires=30 / Accept: application/sdp")
	}
	contact := regs[0].First("contact")
	if !strings.Contains(contact, "app-id=com.novotelecom.domophone") || !strings.Contains(contact, "pn-tok=fcm-token-abc") || !strings.Contains(contact, "Call-Id:%20fcm-call-77") {
		t.Fatalf("REGISTER Contact missing expected push params: %q", contact)
	}
	if regs[1].First("authorization") == "" {
		t.Fatalf("second REGISTER missing Authorization header")
	}

	// Prepare downlink receiver and custom uplink frame pattern.
	downlinkCh := make(chan []byte, 8)
	uplinkPattern := bytes.Repeat([]byte{0x5A}, G711FrameBytes)
	if err := mgr.Accept(ctx, func(frame []byte) {
		select {
		case downlinkCh <- frame:
		default:
		}
	}, func() []byte {
		return uplinkPattern
	}); err != nil {
		t.Fatalf("Accept failed: %v", err)
	}
	if !mgr.InCall() || mgr.Holding() {
		t.Fatalf("expected InCall=true Holding=false after Accept")
	}

	// Verify 200 OK echoed both Via and Record-Route headers + SDP answer.
	var okMsg *Message
	select {
	case okMsg = <-srv.okCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("mock server did not receive 200 OK")
	}
	if len(okMsg.RawLines("via")) != 2 || len(okMsg.RawLines("record-route")) != 2 {
		t.Fatalf("200 OK did not echo all Via/Record-Route headers: vias=%d rrs=%d",
			len(okMsg.RawLines("via")), len(okMsg.RawLines("record-route")))
	}
	if !strings.Contains(okMsg.First("to"), ";tag=") {
		t.Fatalf("200 OK To missing local tag: %q", okMsg.First("to"))
	}

	// 1) Verify UPLINK RTP PCMU packets arrive at mock RTP peer with +160 timestamp step.
	_ = srv.rtpConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 2048)
	var prevTS uint32
	for i := 0; i < 2; i++ {
		n, _, err := srv.rtpConn.ReadFromUDP(buf)
		if err != nil {
			t.Fatalf("failed to read uplink RTP packet %d: %v", i, err)
		}
		pkt, ok := ParseRTPPacket(buf[:n])
		if !ok {
			t.Fatalf("invalid uplink RTP packet %d", i)
		}
		if pkt.PayloadType != PayloadTypePCMU || !bytes.Equal(pkt.Payload, uplinkPattern) {
			t.Fatalf("unexpected uplink RTP PT=%d len=%d", pkt.PayloadType, len(pkt.Payload))
		}
		if i == 0 && !pkt.Marker {
			t.Fatalf("expected marker bit on first uplink RTP packet")
		}
		if i == 1 && pkt.Timestamp-prevTS != G711FrameBytes {
			t.Fatalf("uplink timestamp increment = %d, want %d", pkt.Timestamp-prevTS, G711FrameBytes)
		}
		prevTS = pkt.Timestamp
	}

	// 2) Verify DOWNLINK RTP PCMU packet sent by mock peer arrives at onDownlink callback.
	srv.mu.Lock()
	clientRTP := srv.clientRTPAddr
	srv.mu.Unlock()
	if clientRTP == nil {
		t.Fatalf("client RTP address missing from 200 OK SDP")
	}
	downlinkPayload := bytes.Repeat([]byte{0x3C}, G711FrameBytes)
	dlPkt := BuildRTPPacket(PayloadTypePCMU, 1, 160, 0x11223344, downlinkPayload, true)
	if _, err := srv.rtpConn.WriteToUDP(dlPkt, clientRTP); err != nil {
		t.Fatalf("failed to send downlink RTP: %v", err)
	}
	select {
	case got := <-downlinkCh:
		if !bytes.Equal(got, downlinkPayload) {
			t.Fatalf("downlink payload mismatch: len=%d", len(got))
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("did not receive downlink RTP frame")
	}

	// 3) End active call -> must send BYE with Record-Route -> Route headers.
	if err := mgr.End(ctx); err != nil {
		t.Fatalf("End failed: %v", err)
	}
	select {
	case bye := <-srv.byeCh:
		routes := bye.Values("route")
		if len(routes) != 2 || routes[0] != "<sip:127.0.0.1:5060;lr>" || routes[1] != "<sip:127.0.0.1:5070;lr>" {
			t.Fatalf("BYE Route headers mismatch: %#v", routes)
		}
		if bye.First("call-id") != srv.callID {
			t.Fatalf("BYE Call-ID = %q, want %q", bye.First("call-id"), srv.callID)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("mock server did not receive BYE")
	}
}

func TestSipManager_HeldCancelFiresCallbackAndSends200And487(t *testing.T) {
	srv := newMockSIPServer(t, "sipuser", "pw", "sip.cancel.test")
	defer srv.close()

	cancelledCh := make(chan struct{}, 1)
	mgr := NewManager(ManagerConfig{
		LocalIP: "127.0.0.1",
		OnCancelled: func() {
			select {
			case cancelledCh <- struct{}{}:
			default:
			}
		},
	})
	defer mgr.SilentHangup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := mgr.RegisterAndHold(ctx, Credentials{
		Login:         "sipuser",
		Password:      "pw",
		Realm:         "sip.cancel.test",
		RegistrarAddr: srv.sipAddrStr(),
	}, PushParams{
		FCMToken:  "tok",
		PushAppID: proptech.BrandSmartDomru.SIPPushAppID,
	})
	if err != nil {
		t.Fatalf("RegisterAndHold failed: %v", err)
	}
	select {
	case <-srv.tryingCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("did not receive 100 Trying")
	}

	// Panel sends CANCEL while call is held.
	srv.sendCancel()

	select {
	case <-srv.cancelOKC:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected 200 OK to CANCEL")
	}
	select {
	case <-srv.cancel487C:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected 487 Request Terminated to held INVITE")
	}
	select {
	case <-cancelledCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected OnCancelled callback to fire")
	}
	if mgr.Holding() || mgr.InCall() {
		t.Fatalf("expected manager idle after CANCEL")
	}
}

func TestSipManager_HeldEndRetransmits200UntilACKThenSendsBYE(t *testing.T) {
	srv := newMockSIPServer(t, "sipuser", "pw", "sip.end.test")
	defer srv.close()
	srv.setOptions(true, true) // drop first 200 OK so client must retransmit with T1 doubling

	mgr := NewManager(ManagerConfig{
		LocalIP:            "127.0.0.1",
		AnswerRetransmitT1: 40 * time.Millisecond,
		ACKTimeout:         600 * time.Millisecond,
	})
	defer mgr.SilentHangup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := mgr.RegisterAndHold(ctx, Credentials{
		Login:         "sipuser",
		Password:      "pw",
		Realm:         "sip.end.test",
		RegistrarAddr: srv.sipAddrStr(),
	}, PushParams{
		FCMToken:  "tok",
		PushAppID: proptech.BrandSmartDomru.SIPPushAppID,
	})
	if err != nil {
		t.Fatalf("RegisterAndHold failed: %v", err)
	}
	select {
	case <-srv.tryingCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("did not receive 100 Trying")
	}

	// End held call (door-open hangup): must send 200 OK, retransmit, receive ACK, then send BYE.
	if err := mgr.End(ctx); err != nil {
		t.Fatalf("End on held call failed: %v", err)
	}

	select {
	case <-srv.byeCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected BYE after 200 OK -> ACK sequence")
	}

	srv.mu.Lock()
	okCount := len(srv.seenOK)
	srv.mu.Unlock()
	if okCount < 2 {
		t.Fatalf("expected >= 2 200 OK transmissions (initial + T1 retransmit), got %d", okCount)
	}
}

// --- 8. AudioBridge 188-byte TS alignment + reconnect survival test -------- //

type fakeFFmpegProcess struct {
	stdinR  *io.PipeReader
	stdinW  *io.PipeWriter
	stdoutR *io.PipeReader
	stdoutW *io.PipeWriter
	doneCh  chan struct{}
	once    sync.Once
}

func newFakeFFmpegProcess() *fakeFFmpegProcess {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	return &fakeFFmpegProcess{
		stdinR:  inR,
		stdinW:  inW,
		stdoutR: outR,
		stdoutW: outW,
		doneCh:  make(chan struct{}),
	}
}

func (p *fakeFFmpegProcess) Stdin() io.WriteCloser { return p.stdinW }
func (p *fakeFFmpegProcess) Stdout() io.ReadCloser { return p.stdoutR }
func (p *fakeFFmpegProcess) Wait() error {
	<-p.doneCh
	return nil
}
func (p *fakeFFmpegProcess) Kill() error {
	p.finish()
	return nil
}
func (p *fakeFFmpegProcess) finish() {
	p.once.Do(func() {
		_ = p.stdinR.Close()
		_ = p.stdoutW.Close()
		close(p.doneCh)
	})
}

func makeTSPacket(seq byte) []byte {
	pkt := make([]byte, TSPacketSize)
	pkt[0] = 0x47
	pkt[1] = seq
	for i := 2; i < TSPacketSize; i++ {
		pkt[i] = seq ^ byte(i)
	}
	return pkt
}

func TestAudioBridge_TSAlignmentSilenceKeepaliveAndReconnect(t *testing.T) {
	var (
		capturedName string
		capturedArgs []string
		stdinCount   atomic.Int64
		sawSilence   atomic.Bool
	)
	fakeProc := newFakeFFmpegProcess()

	// Drain stdin and verify silence keepalive frames arrive.
	go func() {
		defer fakeProc.finish()
		buf := make([]byte, 512)
		for {
			n, err := fakeProc.stdinR.Read(buf)
			if n > 0 {
				stdinCount.Add(int64(n))
				if bytes.Contains(buf[:n], []byte{SilencePCMU, SilencePCMU, SilencePCMU, SilencePCMU}) {
					sawSilence.Store(true)
				}
			}
			if err != nil {
				return
			}
		}
	}()

	bridge := NewAudioBridge("127.0.0.1", PayloadTypePCMU,
		WithListenAddr("127.0.0.1:0"),
		WithKeepaliveGap(30*time.Millisecond),
		WithProcessRunner(func(ctx context.Context, name string, args ...string) (Process, error) {
			capturedName = name
			capturedArgs = append([]string(nil), args...)
			return fakeProc, nil
		}),
	)

	if err := bridge.Start(context.Background()); err != nil {
		t.Fatalf("bridge.Start failed: %v", err)
	}
	defer func() { _ = bridge.Stop() }()

	if capturedName != "ffmpeg" {
		t.Fatalf("runner binary = %q, want ffmpeg", capturedName)
	}
	wantArgs := "-hide_banner -loglevel error -f mulaw -ar 8000 -ac 1 -i pipe:0 -c:a aac -f mpegts pipe:1"
	if got := strings.Join(capturedArgs, " "); got != wantArgs {
		t.Fatalf("ffmpeg args = %q, want %q", got, wantArgs)
	}
	if bridge.Port() <= 0 || !strings.HasPrefix(bridge.Go2RTCSrc(), "http://127.0.0.1:") {
		t.Fatalf("unexpected bridge URL: %q", bridge.Go2RTCSrc())
	}

	// Wait briefly for startup silence keepalive to write 0xFF frames to stdin.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) && !sawSilence.Load() {
		time.Sleep(10 * time.Millisecond)
	}
	if !sawSilence.Load() {
		t.Fatalf("expected silence keepalive (0xFF) to be written to ffmpeg stdin")
	}

	// Helper to connect a raw HTTP consumer and read headers.
	connectClient := func() (net.Conn, *bufio.Reader) {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", bridge.Port()), time.Second)
		if err != nil {
			t.Fatalf("dial bridge HTTP: %v", err)
		}
		_, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"))
		if err != nil {
			t.Fatalf("write HTTP request: %v", err)
		}
		br := bufio.NewReader(conn)
		statusLine, err := br.ReadString('\n')
		if err != nil || !strings.Contains(statusLine, "200 OK") {
			t.Fatalf("unexpected HTTP status: %q err=%v", statusLine, err)
		}
		for {
			ln, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("read HTTP headers: %v", err)
			}
			if ln == "\r\n" {
				break
			}
		}
		return conn, br
	}

	// Client 1 connects; emit deliberately unaligned TS fragments (100B + 276B = 2*188B).
	c1, r1 := connectClient()
	// Ensure client is registered in bridge.clients before writing.
	time.Sleep(25 * time.Millisecond)

	pkt1 := makeTSPacket(1)
	pkt2 := makeTSPacket(2)
	twoPkts := append(append([]byte(nil), pkt1...), pkt2...)
	_, _ = fakeProc.stdoutW.Write(twoPkts[:100])
	_, _ = fakeProc.stdoutW.Write(twoPkts[100:])

	_ = c1.SetReadDeadline(time.Now().Add(2 * time.Second))
	got1 := make([]byte, TSPacketSize*2)
	if _, err := io.ReadFull(r1, got1); err != nil {
		t.Fatalf("client 1 read failed: %v", err)
	}
	if got1[0] != 0x47 || got1[TSPacketSize] != 0x47 || !bytes.Equal(got1, twoPkts) {
		t.Fatalf("client 1 did not receive intact 188-byte aligned TS packets")
	}

	// Disconnect Client 1 abruptly; ffmpeg must survive and serve Client 2 on reconnect.
	_ = c1.Close()
	time.Sleep(25 * time.Millisecond)

	c2, r2 := connectClient()
	defer func() { _ = c2.Close() }()
	time.Sleep(25 * time.Millisecond)

	// Write misaligned split across another packet boundary (50B + 138B = 188B).
	pkt3 := makeTSPacket(3)
	_, _ = fakeProc.stdoutW.Write(pkt3[:50])
	_, _ = fakeProc.stdoutW.Write(pkt3[50:])

	_ = c2.SetReadDeadline(time.Now().Add(2 * time.Second))
	got2 := make([]byte, TSPacketSize)
	if _, err := io.ReadFull(r2, got2); err != nil {
		t.Fatalf("client 2 read after reconnect failed: %v", err)
	}
	if got2[0] != 0x47 || !bytes.Equal(got2, pkt3) {
		t.Fatalf("client 2 did not receive aligned TS packet starting with 0x47")
	}

	if err := bridge.Stop(); err != nil {
		t.Fatalf("bridge.Stop failed: %v", err)
	}
}

// --- 9. CallController full lifecycle test --------------------------------- //

type mockGo2RTCCallStreams struct {
	mu       sync.Mutex
	putCalls []struct{ cam, url string }
	remCalls int
}

func (m *mockGo2RTCCallStreams) PutCallStream(_ context.Context, cameraID, audioBridgeURL string) (string, error) {
	m.mu.Lock()
	m.putCalls = append(m.putCalls, struct{ cam, url string }{cameraID, audioBridgeURL})
	m.mu.Unlock()
	return "rtsp://127.0.0.1:8554/" + DefaultCallStreamName, nil
}

func (m *mockGo2RTCCallStreams) RemoveCallStream(_ context.Context) error {
	m.mu.Lock()
	m.remCalls++
	m.mu.Unlock()
	return nil
}

func TestCallController_FullLifecycleAndDoorOpenHangup(t *testing.T) {
	srv := newMockSIPServer(t, "ctrluser", "ctrlpass", "sip.ctrl.test")
	defer srv.close()
	srv.setOptions(false, true)

	mockG2R := &mockGo2RTCCallStreams{}

	var (
		phasesMu sync.Mutex
		phases   []string
	)

	ctrl := NewCallController(ControllerOptions{
		MintSipDevice: func(_ context.Context, accountID, placeID, acID string) (*proptech.SipDevice, error) {
			return &proptech.SipDevice{
				ID:       "dev-1",
				Login:    "ctrluser",
				Password: "ctrlpass",
				Realm:    "sip.ctrl.test",
			}, nil
		},
		FCMToken:       func(string) string { return "fcm-tok-ctrl" },
		PushAppID:      func(string) string { return proptech.BrandMyHome.SIPPushAppID },
		CameraResolver: func(_, _, _ string) string { return "cam-99" },
		Go2RTC:         mockG2R,
		ManagerConfig: ManagerConfig{
			LocalIP: "127.0.0.1",
		},
		RegistrarAddrOverride: srv.sipAddrStr(),
		DetectLANIP:           func() string { return "127.0.0.1" },
		BridgeFactory: func(hostIP string, payloadType int) *AudioBridge {
			return NewAudioBridge(hostIP, payloadType,
				WithListenAddr("127.0.0.1:0"),
				WithProcessRunner(func(_ context.Context, _ string, _ ...string) (Process, error) {
					p := newFakeFFmpegProcess()
					go func() {
						defer p.finish()
						_, _ = io.Copy(io.Discard, p.stdinR)
					}()
					return p, nil
				}),
			)
		},
		IdleResetDelay: 80 * time.Millisecond,
	})
	defer ctrl.Shutdown()

	ctrl.OnStateChange(func(snap CallStateSnapshot) {
		phasesMu.Lock()
		phases = append(phases, snap.Phase)
		phasesMu.Unlock()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1) FCM ring -> transitions to ringing and starts RegisterAndHold.
	ctrl.HandleDoorbellEvent(ctx, fcm.DoorbellEvent{
		AccountID:       "acc-1",
		EventType:       "ring",
		PushType:        "CALL_INCOMING",
		PlaceID:         "place-10",
		AccessControlID: "ac-20",
		GateName:        "Main Entrance",
		Apartment:       "42",
		CallID:          "call-001",
		AllowOpen:       true,
		CallInvalidated: time.Now().UTC().Add(30 * time.Second).Format(time.RFC3339),
	})

	if st := ctrl.State(); st.Phase != PhaseRinging || st.CallID != "call-001" || st.CameraID != "cam-99" {
		t.Fatalf("expected ringing snapshot, got %+v", st)
	}

	// Wait until SipManager has completed RegisterAndHold (mock saw 100 Trying).
	select {
	case <-srv.tryingCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("controller did not complete RegisterAndHold")
	}
	// Give holdCurrent a moment to install manager under lock.
	time.Sleep(30 * time.Millisecond)

	// 2) Answer -> connecting -> active, starts UplinkSink + AudioBridge + go2rtc eg_intercom_call.
	if err := ctrl.Answer(ctx, "call-001"); err != nil {
		t.Fatalf("Answer failed: %v", err)
	}
	select {
	case <-srv.okCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("mock server did not receive 200 OK")
	}
	st := ctrl.State()
	if st.Phase != PhaseActive || st.Go2RTCStream != DefaultCallStreamName {
		t.Fatalf("expected active snapshot with go2rtc stream, got %+v", st)
	}

	mockG2R.mu.Lock()
	if len(mockG2R.putCalls) != 1 || mockG2R.putCalls[0].cam != "cam-99" || !strings.HasPrefix(mockG2R.putCalls[0].url, "http://127.0.0.1:") {
		t.Fatalf("unexpected go2rtc PutCallStream calls: %+v", mockG2R.putCalls)
	}
	mockG2R.mu.Unlock()

	// 3) FCM ended (CALL_END_ANSWERED_MOBILE) while in active SIP talk must be IGNORED.
	ctrl.HandleDoorbellEvent(ctx, fcm.DoorbellEvent{
		AccountID:       "acc-1",
		EventType:       "ended",
		PushType:        "CALL_END_ANSWERED_MOBILE",
		PlaceID:         "place-10",
		AccessControlID: "ac-20",
		CallID:          "call-001",
	})
	if ctrl.State().Phase != PhaseActive {
		t.Fatalf("FCM ended during active SIP talk should be ignored, got %s", ctrl.State().Phase)
	}

	// 4) Multi-sink downlink fan-out + onEnd notification.
	sink1Ch := make(chan []byte, 4)
	sink2Ch := make(chan []byte, 4)
	var ended1, ended2 atomic.Bool
	unsub1 := ctrl.AddDownlinkSink(func(b []byte) { sink1Ch <- b }, func() { ended1.Store(true) })
	defer unsub1()
	unsub2 := ctrl.AddDownlinkSink(func(b []byte) { sink2Ch <- b }, func() { ended2.Store(true) })
	defer unsub2()

	srv.mu.Lock()
	clientRTP := srv.clientRTPAddr
	srv.mu.Unlock()
	if clientRTP == nil {
		t.Fatalf("client RTP addr not captured")
	}
	dlFrame := bytes.Repeat([]byte{0x44}, G711FrameBytes)
	_, _ = srv.rtpConn.WriteToUDP(BuildRTPPacket(PayloadTypePCMU, 1, 160, 99, dlFrame, true), clientRTP)

	for idx, ch := range []chan []byte{sink1Ch, sink2Ch} {
		select {
		case got := <-ch:
			if !bytes.Equal(got, dlFrame) {
				t.Fatalf("sink %d received wrong downlink frame", idx+1)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("sink %d did not receive downlink frame", idx+1)
		}
	}

	// 5) FeedUplink (48 kHz Int16 PCM) -> verify non-silence PCMU reaches mock RTP peer.
	pcm48 := make([]byte, 1920*2)
	for i := 0; i < 1920; i++ {
		val := int16(10000 * math.Sin(2*math.Pi*1000*float64(i)/48000))
		binary.LittleEndian.PutUint16(pcm48[i*2:i*2+2], uint16(val))
	}
	if !ctrl.FeedUplink(pcm48, 48000) {
		t.Fatalf("FeedUplink returned false during active call")
	}

	sawVoice := false
	_ = srv.rtpConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	rtpBuf := make([]byte, 2048)
	for i := 0; i < 20 && !sawVoice; i++ {
		n, _, err := srv.rtpConn.ReadFromUDP(rtpBuf)
		if err != nil {
			break
		}
		if pkt, ok := ParseRTPPacket(rtpBuf[:n]); ok && len(pkt.Payload) == G711FrameBytes {
			for _, b := range pkt.Payload {
				if b != SilencePCMU {
					sawVoice = true
					break
				}
			}
		}
	}
	if !sawVoice {
		t.Fatalf("mock RTP peer never received non-silence uplink PCMU from FeedUplink")
	}

	// 6) OnDoorOpened for a DIFFERENT access control must NOT hang up active call.
	ctrl.OnDoorOpened(ctx, "acc-1", "ac-other")
	if ctrl.State().Phase != PhaseActive {
		t.Fatalf("OnDoorOpened for unrelated door interrupted active call")
	}

	// 7) OnDoorOpened for matching panel -> ended -> BYE -> RemoveCallStream -> onEnd -> idle.
	ctrl.OnDoorOpened(ctx, "acc-1", "ac-20")

	if got := ctrl.State().Phase; got != PhaseEnded && got != PhaseIdle {
		t.Fatalf("expected ended/idle after OnDoorOpened, got %s", got)
	}
	if !ended1.Load() || !ended2.Load() {
		t.Fatalf("expected downlink sinks onEnd callbacks to fire")
	}
	if ctrl.FeedUplink(pcm48, 48000) {
		t.Fatalf("FeedUplink should return false after hangup")
	}

	select {
	case <-srv.byeCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected BYE on OnDoorOpened")
	}

	mockG2R.mu.Lock()
	remCalls := mockG2R.remCalls
	mockG2R.mu.Unlock()
	if remCalls != 1 {
		t.Fatalf("expected RemoveCallStream to be called once, got %d", remCalls)
	}

	// Wait for idle reset timer (80ms).
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && ctrl.State().Phase != PhaseIdle {
		time.Sleep(15 * time.Millisecond)
	}
	if ctrl.State().Phase != PhaseIdle {
		t.Fatalf("expected controller to reset to idle, got %s", ctrl.State().Phase)
	}

	phasesMu.Lock()
	gotPhases := strings.Join(phases, "->")
	phasesMu.Unlock()
	wantPhases := "ringing->connecting->active->ended->idle"
	if gotPhases != wantPhases {
		t.Fatalf("phase sequence = %q, want %q", gotPhases, wantPhases)
	}
}

func TestCallController_ErrorPaths(t *testing.T) {
	ctrl := NewCallController(ControllerOptions{
		IdleResetDelay: 50 * time.Millisecond,
	})
	defer ctrl.Shutdown()

	if err := ctrl.Answer(context.Background(), ""); !errors.Is(err, ErrNoActiveCall) {
		t.Fatalf("Answer when idle = %v, want ErrNoActiveCall", err)
	}
	if ctrl.FeedUplink([]byte{0, 0}, 8000) {
		t.Fatalf("FeedUplink when idle should return false")
	}

	// Stale FCM ring (deadline in the past) must be ignored.
	ctrl.HandleDoorbellEvent(context.Background(), fcm.DoorbellEvent{
		AccountID:       "acc-1",
		EventType:       "ring",
		PlaceID:         "p1",
		AccessControlID: "ac1",
		CallID:          "stale-1",
		CallInvalidated: time.Now().UTC().Add(-5 * time.Second).Format(time.RFC3339),
	})
	if ctrl.State().Phase != PhaseIdle {
		t.Fatalf("stale ring should not transition from idle, got %s", ctrl.State().Phase)
	}
}

func TestCallController_PanelCancelAndSilentHangup(t *testing.T) {
	srv := newMockSIPServer(t, "canceluser", "cancelpass", "sip.cancelctrl.test")
	defer srv.close()

	ctrl := NewCallController(ControllerOptions{
		MintSipDevice: func(_ context.Context, _, _, _ string) (*proptech.SipDevice, error) {
			return &proptech.SipDevice{
				ID:       "dev-c",
				Login:    "canceluser",
				Password: "cancelpass",
				Realm:    "sip.cancelctrl.test",
			}, nil
		},
		FCMToken:              func(string) string { return "fcm-tok-cancel" },
		PushAppID:             func(string) string { return proptech.BrandSmartDomru.SIPPushAppID },
		ManagerConfig:         ManagerConfig{LocalIP: "127.0.0.1"},
		RegistrarAddrOverride: srv.sipAddrStr(),
		IdleResetDelay:        60 * time.Millisecond,
	})
	defer ctrl.Shutdown()

	ctrl.HandleDoorbellEvent(context.Background(), fcm.DoorbellEvent{
		AccountID:       "acc-1",
		EventType:       "ring",
		PushType:        "CALL_INCOMING",
		PlaceID:         "p1",
		AccessControlID: "ac1",
		CallID:          "call-cancel-1",
		CallInvalidated: time.Now().UTC().Add(30 * time.Second).Format(time.RFC3339),
	})
	select {
	case <-srv.tryingCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("did not receive 100 Trying")
	}
	time.Sleep(25 * time.Millisecond)

	// Panel sends CANCEL -> controller immediately dismisses to ended, then resets to idle.
	srv.sendCancel()
	select {
	case <-srv.cancel487C:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected 487 Request Terminated")
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && ctrl.State().Phase != PhaseIdle {
		time.Sleep(15 * time.Millisecond)
	}
	if ctrl.State().Phase != PhaseIdle {
		t.Fatalf("expected idle after panel CANCEL reset, got %s", ctrl.State().Phase)
	}
}

func TestCallController_MaxActiveCallGuard(t *testing.T) {
	srv := newMockSIPServer(t, "maxuser", "maxpass", "sip.max.test")
	defer srv.close()
	srv.setOptions(false, true)

	ctrl := NewCallController(ControllerOptions{
		MintSipDevice: func(_ context.Context, _, _, _ string) (*proptech.SipDevice, error) {
			return &proptech.SipDevice{
				ID:       "dev-m",
				Login:    "maxuser",
				Password: "maxpass",
				Realm:    "sip.max.test",
			}, nil
		},
		FCMToken:              func(string) string { return "fcm-tok-max" },
		PushAppID:             func(string) string { return proptech.BrandSmartDomru.SIPPushAppID },
		ManagerConfig:         ManagerConfig{LocalIP: "127.0.0.1"},
		RegistrarAddrOverride: srv.sipAddrStr(),
		MaxActiveCall:         90 * time.Millisecond,
		IdleResetDelay:        60 * time.Millisecond,
	})
	defer ctrl.Shutdown()

	ctx := context.Background()
	ctrl.HandleDoorbellEvent(ctx, fcm.DoorbellEvent{
		AccountID:       "acc-1",
		EventType:       "ring",
		PlaceID:         "p1",
		AccessControlID: "ac1",
		CallID:          "call-max-1",
		CallInvalidated: time.Now().UTC().Add(30 * time.Second).Format(time.RFC3339),
	})
	select {
	case <-srv.tryingCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("did not receive 100 Trying")
	}
	time.Sleep(25 * time.Millisecond)

	if err := ctrl.Answer(ctx, "call-max-1"); err != nil {
		t.Fatalf("Answer failed: %v", err)
	}

	// MaxActiveCall guard (90ms) should automatically send BYE and transition to ended -> idle.
	select {
	case <-srv.byeCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected MaxActiveCall guard to send BYE")
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && ctrl.State().Phase != PhaseIdle {
		time.Sleep(15 * time.Millisecond)
	}
	if ctrl.State().Phase != PhaseIdle {
		t.Fatalf("expected idle after MaxActiveCall guard, got %s", ctrl.State().Phase)
	}
}

func TestCallController_PCMAOnlyNegotiationEndToEnd(t *testing.T) {
	srv := newMockSIPServer(t, "pcmauser", "pcmapass", "sip.pcma.test")
	defer srv.close()
	srv.setOptions(false, true)
	srv.mu.Lock()
	srv.offerFormats = "8"
	srv.mu.Unlock()

	mockG2R := &mockGo2RTCCallStreams{}
	var (
		bridgeMu   sync.Mutex
		bridgePT   int
		bridgeArgs []string
		sawALawSil atomic.Bool
	)

	ctrl := NewCallController(ControllerOptions{
		MintSipDevice: func(_ context.Context, _, _, _ string) (*proptech.SipDevice, error) {
			return &proptech.SipDevice{
				ID:       "dev-pcma",
				Login:    "pcmauser",
				Password: "pcmapass",
				Realm:    "sip.pcma.test",
			}, nil
		},
		FCMToken:              func(string) string { return "fcm-tok-pcma" },
		PushAppID:             func(string) string { return proptech.BrandMyHome.SIPPushAppID },
		CameraResolver:        func(_, _, _ string) string { return "cam-pcma" },
		Go2RTC:                mockG2R,
		ManagerConfig:         ManagerConfig{LocalIP: "127.0.0.1"},
		RegistrarAddrOverride: srv.sipAddrStr(),
		DetectLANIP:           func() string { return "127.0.0.1" },
		BridgeFactory: func(hostIP string, payloadType int) *AudioBridge {
			bridgeMu.Lock()
			bridgePT = payloadType
			bridgeMu.Unlock()
			return NewAudioBridge(hostIP, payloadType,
				WithListenAddr("127.0.0.1:0"),
				WithKeepaliveGap(25*time.Millisecond),
				WithProcessRunner(func(_ context.Context, _ string, args ...string) (Process, error) {
					bridgeMu.Lock()
					bridgeArgs = append([]string(nil), args...)
					bridgeMu.Unlock()
					p := newFakeFFmpegProcess()
					go func() {
						defer p.finish()
						buf := make([]byte, 512)
						for {
							n, err := p.stdinR.Read(buf)
							if n > 0 && bytes.Contains(buf[:n], []byte{SilencePCMA, SilencePCMA, SilencePCMA, SilencePCMA}) {
								sawALawSil.Store(true)
							}
							if err != nil {
								return
							}
						}
					}()
					return p, nil
				}),
			)
		},
		IdleResetDelay: 50 * time.Millisecond,
	})
	defer ctrl.Shutdown()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ctrl.HandleDoorbellEvent(ctx, fcm.DoorbellEvent{
		AccountID:       "acc-1",
		EventType:       "ring",
		PushType:        "CALL_INCOMING",
		PlaceID:         "p1",
		AccessControlID: "ac1",
		CallID:          "call-pcma-1",
		CallInvalidated: time.Now().UTC().Add(30 * time.Second).Format(time.RFC3339),
	})
	select {
	case <-srv.tryingCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("did not receive 100 Trying")
	}
	time.Sleep(30 * time.Millisecond)

	if err := ctrl.Answer(ctx, "call-pcma-1"); err != nil {
		t.Fatalf("Answer PCMA-only failed: %v", err)
	}

	st := ctrl.State()
	if st.Phase != PhaseActive || st.PayloadType != PayloadTypePCMA || st.Codec != "PCMA" {
		t.Fatalf("expected active PCMA(8) state, got %+v", st)
	}

	bridgeMu.Lock()
	gotPT := bridgePT
	gotArgs := strings.Join(bridgeArgs, " ")
	bridgeMu.Unlock()
	if gotPT != PayloadTypePCMA || !strings.Contains(gotArgs, "-f alaw") {
		t.Fatalf("expected AudioBridge PT=8 with -f alaw, got pt=%d args=%q", gotPT, gotArgs)
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) && !sawALawSil.Load() {
		time.Sleep(10 * time.Millisecond)
	}
	if !sawALawSil.Load() {
		t.Fatalf("expected AudioBridge to write A-law silence (0xD5) to ffmpeg stdin")
	}

	// Feed uplink PCM and verify peer receives RTP packets with PT=8 and non-0xD5 A-law voice.
	pcm8 := make([]byte, 160*2)
	for i := 0; i < 160; i++ {
		val := int16(12000 * math.Sin(2*math.Pi*1000*float64(i)/8000))
		binary.LittleEndian.PutUint16(pcm8[i*2:i*2+2], uint16(val))
	}
	if !ctrl.FeedUplink(pcm8, 8000) {
		t.Fatalf("FeedUplink returned false")
	}

	sawPCMAVoice := false
	_ = srv.rtpConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 2048)
	for i := 0; i < 20 && !sawPCMAVoice; i++ {
		n, _, err := srv.rtpConn.ReadFromUDP(buf)
		if err != nil {
			break
		}
		if pkt, ok := ParseRTPPacket(buf[:n]); ok && pkt.PayloadType == PayloadTypePCMA && len(pkt.Payload) == G711FrameBytes {
			for _, b := range pkt.Payload {
				if b != SilencePCMA {
					sawPCMAVoice = true
					break
				}
			}
		}
	}
	if !sawPCMAVoice {
		t.Fatalf("mock RTP peer never received PT=8 non-silence A-law uplink")
	}

	// Hangup cleanly, then verify AddDownlinkSink on ended/idle immediately invokes onEnd.
	if err := ctrl.Hangup(ctx, "call-pcma-1"); err != nil {
		t.Fatalf("Hangup failed: %v", err)
	}

	var immediateEnd atomic.Bool
	unsub := ctrl.AddDownlinkSink(nil, func() { immediateEnd.Store(true) })
	unsub()
	if !immediateEnd.Load() {
		t.Fatalf("AddDownlinkSink on ended call must immediately invoke onEnd")
	}
}
