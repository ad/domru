package sip

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultSIPPort is the standard UDP SIP registrar port.
	DefaultSIPPort = 5060
	// DefaultSIPUserAgent mirrors the mobile app User-Agent (call-answer-model.md).
	DefaultSIPUserAgent = "Myhome/Myhome-android"
	// DefaultRegisterTimeout caps waiting for REGISTER 200 OK.
	DefaultRegisterTimeout = 5 * time.Second
	// DefaultInviteTimeout caps waiting for forked INVITE after REGISTER.
	DefaultInviteTimeout = 8 * time.Second
	// DefaultACKTimeout caps waiting for ACK on 200 OK before sending BYE on held End.
	DefaultACKTimeout = 2 * time.Second
	// DefaultAnswerRetransmitT1 is the RFC 3261 T1 initial retransmit interval for 200 OK.
	DefaultAnswerRetransmitT1 = 500 * time.Millisecond
	// defaultFallbackSDPPort is used in End() on a held call when no RTP socket is opened.
	defaultFallbackSDPPort = 40016
	// maxRegisterAuthAttempts prevents infinite 401/407 challenge loops.
	maxRegisterAuthAttempts = 2
)

var (
	// ErrManagerBusy indicates the SipManager already has an active or held call.
	ErrManagerBusy = errors.New("sip manager already has an active or held call")
	// ErrNoHeldCall indicates Accept was called without a held INVITE.
	ErrNoHeldCall = errors.New("no held SIP call to accept")
	// ErrInvalidOffer indicates the INVITE SDP offer lacked usable audio media.
	ErrInvalidOffer = errors.New("invalid or unsupported SDP audio offer")
	// ErrRegisterTimeout indicates REGISTER did not receive 200 OK in time.
	ErrRegisterTimeout = errors.New("sip REGISTER timed out")
	// ErrInviteTimeout indicates forked INVITE did not arrive in time after REGISTER.
	ErrInviteTimeout = errors.New("sip INVITE timed out")
)

// Credentials holds minted SIP account credentials for one doorbell call.
// Password and Realm are secrets and must never be logged or placed in errors.
type Credentials struct {
	Login         string
	Password      string
	Realm         string
	RegistrarAddr string // optional host:port override (defaults to Realm:5060)
}

// ManagerConfig configures a SipManager. Zero values select production defaults.
type ManagerConfig struct {
	LocalIP            string
	SIPLocalPort       int // 0 binds an ephemeral OS-chosen UDP port
	RTPLocalPort       int // 0 binds an ephemeral OS-chosen UDP port
	UserAgent          string
	RegisterTimeout    time.Duration
	InviteTimeout      time.Duration
	ACKTimeout         time.Duration
	AnswerRetransmitT1 time.Duration
	OnEnded            func()
	OnCancelled        func()
}

// SipManager implements register-on-ring UDP SIP-UAS call handling:
// REGISTER (with MD5 Digest) -> forked INVITE -> 100 Trying (hold) ->
// Accept (200 OK + RTP) or End (200 OK + T1 retransmit -> ACK -> BYE / active BYE)
// or panel CANCEL (200 OK + 487 + OnCancelled) or SilentHangup.
type SipManager struct {
	cfg ManagerConfig

	mu          sync.Mutex
	onEnded     func()
	onCancelled func()
	held        *sipSession
	active      *activeSession
}

type activeSession struct {
	sip         *sipSession
	rtp         *RTPSession
	payloadType int
}

// NewManager creates a SipManager with defaults applied for unset fields.
func NewManager(cfg ManagerConfig) *SipManager {
	if cfg.UserAgent == "" {
		cfg.UserAgent = DefaultSIPUserAgent
	}
	if cfg.RegisterTimeout <= 0 {
		cfg.RegisterTimeout = DefaultRegisterTimeout
	}
	if cfg.InviteTimeout <= 0 {
		cfg.InviteTimeout = DefaultInviteTimeout
	}
	if cfg.ACKTimeout <= 0 {
		cfg.ACKTimeout = DefaultACKTimeout
	}
	if cfg.AnswerRetransmitT1 <= 0 {
		cfg.AnswerRetransmitT1 = DefaultAnswerRetransmitT1
	}
	return &SipManager{
		cfg:         cfg,
		onEnded:     cfg.OnEnded,
		onCancelled: cfg.OnCancelled,
	}
}

// InCall reports whether an answered SIP+RTP conversation is currently active.
func (m *SipManager) InCall() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active != nil
}

// Holding reports whether an unanswered INVITE is currently held via 100 Trying.
func (m *SipManager) Holding() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.held != nil
}

// PayloadType returns the negotiated G.711 RTP payload type (PayloadTypePCMU or
// PayloadTypePCMA) for the active or held SIP call, defaulting to PayloadTypePCMU.
func (m *SipManager) PayloadType() int {
	m.mu.Lock()
	active := m.active
	held := m.held
	m.mu.Unlock()

	if active != nil {
		return active.payloadType
	}
	if held != nil {
		if inv, _ := held.getInvite(); inv != nil {
			if offer, ok := ExtractAudioOffer(inv.Body); ok && offer.PayloadType == PayloadTypePCMA {
				return PayloadTypePCMA
			}
		}
	}
	return PayloadTypePCMU
}

// Detach clears OnEnded/OnCancelled callbacks so a displaced call cannot notify
// the controller after caller switching.
func (m *SipManager) Detach() {
	m.mu.Lock()
	m.onEnded = nil
	m.onCancelled = nil
	m.mu.Unlock()
}

// RegisterAndHold binds a UDP SIP socket, sends REGISTER (handling 401/407 MD5
// Digest challenges), waits for the forked INVITE, replies 100 Trying, and holds
// the session until Accept, End, SilentHangup, or panel CANCEL.
func (m *SipManager) RegisterAndHold(ctx context.Context, creds Credentials, push PushParams) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if creds.Login == "" || creds.Realm == "" {
		return errors.New("sip credentials missing login or realm")
	}

	m.mu.Lock()
	if m.active != nil || m.held != nil {
		m.mu.Unlock()
		return ErrManagerBusy
	}
	m.mu.Unlock()

	regAddrStr := creds.RegistrarAddr
	if regAddrStr == "" {
		regAddrStr = net.JoinHostPort(creds.Realm, strconv.Itoa(DefaultSIPPort))
	}
	registrarAddr, err := net.ResolveUDPAddr("udp4", regAddrStr)
	if err != nil {
		return errors.New("failed to resolve SIP registrar address")
	}

	localIP := m.cfg.LocalIP
	if localIP == "" {
		localIP = outboundIP(registrarAddr)
	}

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{
		IP:   net.IPv4zero,
		Port: m.cfg.SIPLocalPort,
	})
	if err != nil {
		return fmt.Errorf("failed to bind SIP UDP socket: %w", err)
	}
	localPort := conn.LocalAddr().(*net.UDPAddr).Port

	sess := newSipSession(m, conn, registrarAddr, creds, push, localIP, localPort, m.cfg.UserAgent)
	sess.start()

	committed := false
	defer func() {
		if !committed {
			sess.close()
		}
	}()

	if err := sess.sendRegister("", ""); err != nil {
		return fmt.Errorf("failed to send SIP REGISTER: %w", err)
	}

	// Wait for REGISTER 200 OK.
	regTimer := time.NewTimer(m.cfg.RegisterTimeout)
	select {
	case <-sess.registeredCh:
		regTimer.Stop()
	case <-regTimer.C:
		return ErrRegisterTimeout
	case <-ctx.Done():
		regTimer.Stop()
		return ctx.Err()
	}

	// Wait for forked INVITE.
	invTimer := time.NewTimer(m.cfg.InviteTimeout)
	select {
	case <-sess.inviteCh:
		invTimer.Stop()
	case <-invTimer.C:
		return ErrInviteTimeout
	case <-ctx.Done():
		invTimer.Stop()
		return ctx.Err()
	}

	// Reply 100 Trying to hold the call ringing without auto-answering.
	if err := sess.sendTrying(); err != nil {
		return fmt.Errorf("failed to send 100 Trying: %w", err)
	}

	m.mu.Lock()
	if m.active != nil || m.held != nil {
		m.mu.Unlock()
		return ErrManagerBusy
	}
	if sess.isCancelled() {
		// CANCEL raced right after INVITE arrived.
		m.mu.Unlock()
		return errors.New("sip call cancelled while holding")
	}
	m.held = sess
	committed = true
	m.mu.Unlock()
	return nil
}

// Accept answers a held INVITE with 200 OK + G.711 SDP and starts bidirectional
// UDP RTP audio (downlink dispatched to onDownlink, uplink sourced from uplinkProvider).
func (m *SipManager) Accept(ctx context.Context, onDownlink func([]byte), uplinkProvider func() []byte) error {
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.Lock()
	held := m.held
	m.held = nil
	m.mu.Unlock()

	if held == nil {
		return ErrNoHeldCall
	}

	committed := false
	var rtpSess *RTPSession
	defer func() {
		if !committed {
			if rtpSess != nil {
				rtpSess.Stop()
			}
			held.close()
		}
	}()

	inviteMsg, inviteAddr := held.getInvite()
	if inviteMsg == nil || inviteAddr == nil {
		return ErrNoHeldCall
	}

	offer, ok := ExtractAudioOffer(inviteMsg.Body)
	if !ok {
		return ErrInvalidOffer
	}

	remoteRTPAddr, err := net.ResolveUDPAddr("udp4", net.JoinHostPort(offer.RemoteIP, strconv.Itoa(offer.RemotePort)))
	if err != nil {
		return fmt.Errorf("invalid remote RTP address: %w", err)
	}

	rtpSess, err = NewRTPSession(m.cfg.RTPLocalPort, offer.PayloadType, onDownlink)
	if err != nil {
		return fmt.Errorf("failed to start RTP session: %w", err)
	}

	mediaPort := rtpSess.LocalPort()
	if err := held.sendAnswer(held.localIP, mediaPort, offer.PayloadType, offer.Codec); err != nil {
		return fmt.Errorf("failed to send 200 OK: %w", err)
	}

	// Start RTP with an independent background context so Accept's request ctx
	// expiring does not kill an active call; Stop() cancels RTP cleanly.
	if err := rtpSess.Start(context.Background(), remoteRTPAddr, uplinkProvider); err != nil {
		return fmt.Errorf("failed to run RTP session: %w", err)
	}

	m.mu.Lock()
	m.active = &activeSession{sip: held, rtp: rtpSess, payloadType: rtpSess.payloadType}
	committed = true
	m.mu.Unlock()
	return nil
}

// Answer performs fallback register-on-answer (RegisterAndHold + Accept) when
// no held call exists.
func (m *SipManager) Answer(ctx context.Context, creds Credentials, push PushParams, onDownlink func([]byte), uplinkProvider func() []byte) error {
	if err := m.RegisterAndHold(ctx, creds, push); err != nil {
		return err
	}
	if err := m.Accept(ctx, onDownlink, uplinkProvider); err != nil {
		m.SilentHangup()
		return err
	}
	return nil
}

// End terminates the call on the intercom panel:
//   - On an active call: stops RTP and sends in-dialog BYE.
//   - On a held call: sends 200 OK (retransmitting with T1 doubling up to
//     ACKTimeout while awaiting matching ACK), then sends BYE and closes sockets.
//   - When idle: no-op.
func (m *SipManager) End(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.Lock()
	active := m.active
	m.active = nil
	held := m.held
	m.held = nil
	m.mu.Unlock()

	if active != nil {
		active.rtp.Stop()
		err := active.sip.sendBye()
		active.sip.close()
		return err
	}
	if held == nil {
		return nil
	}

	defer held.close()

	inviteMsg, _ := held.getInvite()
	if inviteMsg == nil {
		return nil
	}
	offer, ok := ExtractAudioOffer(inviteMsg.Body)
	if !ok {
		return nil
	}

	sdpPort := m.cfg.RTPLocalPort
	if sdpPort <= 0 {
		sdpPort = defaultFallbackSDPPort
	}

	// Always send BYE once 200 OK has been attempted so the panel releases the call.
	defer func() {
		_ = held.sendBye()
	}()

	if err := held.sendAnswer(held.localIP, sdpPort, offer.PayloadType, offer.Codec); err != nil {
		return err
	}

	m.awaitACK(ctx, held)
	return nil
}

func (m *SipManager) awaitACK(ctx context.Context, sess *sipSession) bool {
	deadline := time.Now().Add(m.cfg.ACKTimeout)
	interval := m.cfg.AnswerRetransmitT1
	ackedCh := sess.ackedChannel()
	if ackedCh == nil {
		return false
	}

	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false
		}
		wait := interval
		if wait > remaining {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ackedCh:
			timer.Stop()
			return true
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
		if interval >= remaining {
			return false
		}
		_ = sess.resendAnswer()
		interval *= 2
	}
}

// SilentHangup closes UDP SIP and RTP sockets cleanly without sending 200 OK
// or BYE (used on shutdown/unload, hold timeout, and FCM ended).
func (m *SipManager) SilentHangup() {
	m.mu.Lock()
	active := m.active
	m.active = nil
	held := m.held
	m.held = nil
	m.mu.Unlock()

	if active != nil {
		active.rtp.Stop()
		active.sip.close()
	}
	if held != nil {
		held.close()
	}
}

func (m *SipManager) handleRemoteBye(sess *sipSession) {
	m.mu.Lock()
	var active *activeSession
	if m.active != nil && m.active.sip == sess {
		active = m.active
		m.active = nil
	}
	onEnded := m.onEnded
	m.mu.Unlock()

	if active != nil {
		active.rtp.Stop()
		// Close SIP socket asynchronously so the read loop can unwind cleanly.
		go active.sip.close()
		if onEnded != nil {
			go onEnded()
		}
	}
}

func (m *SipManager) handleRemoteCancel(sess *sipSession) {
	m.mu.Lock()
	var held *sipSession
	if m.held == sess {
		held = m.held
		m.held = nil
	}
	onCancelled := m.onCancelled
	m.mu.Unlock()

	if held != nil {
		go held.close()
		if onCancelled != nil {
			go onCancelled()
		}
	}
}

// --- sipSession: single UDP SIP dialog transport --------------------------- //

type sipSession struct {
	mgr           *SipManager
	conn          *net.UDPConn
	registrarAddr *net.UDPAddr
	creds         Credentials
	push          PushParams
	localIP       string
	localPort     int
	userAgent     string

	callID   string
	fromTag  string
	localTag string

	registeredCh   chan struct{}
	registeredOnce sync.Once
	inviteCh       chan struct{}
	inviteOnce     sync.Once

	mu           sync.Mutex
	cseq         int
	authAttempts int
	inviteMsg    *Message
	inviteAddr   *net.UDPAddr
	dialog       *DialogState
	ackedCh      chan struct{}
	ackedOnce    sync.Once
	lastAnswer   []byte
	lastAnsAddr  *net.UDPAddr
	cancelled    bool
	closed       bool

	wg sync.WaitGroup
}

func newSipSession(
	mgr *SipManager,
	conn *net.UDPConn,
	registrarAddr *net.UDPAddr,
	creds Credentials,
	push PushParams,
	localIP string,
	localPort int,
	userAgent string,
) *sipSession {
	return &sipSession{
		mgr:           mgr,
		conn:          conn,
		registrarAddr: registrarAddr,
		creds:         creds,
		push:          push,
		localIP:       localIP,
		localPort:     localPort,
		userAgent:     userAgent,
		callID:        fmt.Sprintf("%s@%s", randomHex(16), localIP),
		fromTag:       randomHex(4),
		localTag:      randomHex(4),
		registeredCh:  make(chan struct{}),
		inviteCh:      make(chan struct{}),
	}
}

func (s *sipSession) start() {
	s.wg.Add(1)
	go s.readLoop()
}

func (s *sipSession) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	conn := s.conn
	s.mu.Unlock()

	if conn != nil {
		_ = conn.Close()
	}
	s.wg.Wait()
}

func (s *sipSession) getInvite() (*Message, *net.UDPAddr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inviteMsg, s.inviteAddr
}

func (s *sipSession) isCancelled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cancelled
}

func (s *sipSession) ackedChannel() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ackedCh
}

func (s *sipSession) writeUDP(data []byte, addr *net.UDPAddr) error {
	s.mu.Lock()
	closed := s.closed
	conn := s.conn
	s.mu.Unlock()
	if closed || conn == nil {
		return net.ErrClosed
	}
	if addr == nil {
		addr = s.registrarAddr
	}
	_, err := conn.WriteToUDP(data, addr)
	return err
}

func (s *sipSession) sendRegister(authHeader, proxyAuthHeader string) error {
	s.mu.Lock()
	s.cseq++
	cseq := s.cseq
	s.mu.Unlock()

	branch := "z9hG4bK" + randomHex(8)
	contact := BuildContact(s.creds.Login, s.localIP, s.localPort, s.push)
	reg := BuildRegister(RegisterParams{
		Login:              s.creds.Login,
		Realm:              s.creds.Realm,
		LocalIP:            s.localIP,
		LocalPort:          s.localPort,
		CallID:             s.callID,
		FromTag:            s.fromTag,
		CSeq:               cseq,
		Contact:            contact,
		Branch:             branch,
		UserAgent:          s.userAgent,
		Expires:            DefaultRegisterExpires,
		Authorization:      authHeader,
		ProxyAuthorization: proxyAuthHeader,
		AcceptSDP:          true,
	})
	return s.writeUDP([]byte(reg), s.registrarAddr)
}

func (s *sipSession) sendTrying() error {
	inv, addr := s.getInvite()
	if inv == nil {
		return ErrNoHeldCall
	}
	return s.writeUDP([]byte(BuildTrying(inv)), addr)
}

func (s *sipSession) send487() error {
	inv, addr := s.getInvite()
	if inv == nil {
		return nil
	}
	resp := BuildSimpleResponse(inv, 487, "Request Terminated", s.localTag)
	return s.writeUDP([]byte(resp), addr)
}

func (s *sipSession) sendAnswer(mediaIP string, mediaPort int, payloadType int, codec string) error {
	s.mu.Lock()
	inv := s.inviteMsg
	addr := s.inviteAddr
	if inv == nil || addr == nil {
		s.mu.Unlock()
		return ErrNoHeldCall
	}
	sdpBody := BuildG711Answer(mediaIP, mediaPort, payloadType, codec, 0)
	contact := fmt.Sprintf("<sip:%s@%s:%d;transport=udp>", s.creds.Login, s.localIP, s.localPort)
	okMsg := BuildInviteOK(inv, sdpBody, s.localTag, contact, s.userAgent)
	raw := []byte(okMsg)

	s.dialog = ExtractDialog(inv, s.localTag)
	if s.ackedCh == nil {
		s.ackedCh = make(chan struct{})
	}
	s.lastAnswer = raw
	s.lastAnsAddr = addr
	s.mu.Unlock()

	return s.writeUDP(raw, addr)
}

func (s *sipSession) resendAnswer() error {
	s.mu.Lock()
	raw := s.lastAnswer
	addr := s.lastAnsAddr
	s.mu.Unlock()
	if len(raw) == 0 {
		return nil
	}
	return s.writeUDP(raw, addr)
}

func (s *sipSession) sendBye() error {
	s.mu.Lock()
	dialog := s.dialog
	if dialog == nil {
		s.mu.Unlock()
		return nil
	}
	s.cseq++
	cseq := s.cseq
	addr := s.inviteAddr
	if addr == nil {
		addr = s.registrarAddr
	}
	s.mu.Unlock()

	branch := "z9hG4bK" + randomHex(8)
	bye := BuildBye(dialog, s.localIP, s.localPort, s.userAgent, cseq, branch)
	return s.writeUDP([]byte(bye), addr)
}

func (s *sipSession) readLoop() {
	defer s.wg.Done()
	buf := make([]byte, 8192)
	for {
		n, addr, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return
			}
			continue
		}
		if n <= 0 {
			continue
		}
		msg := ParseMessage(string(buf[:n]))
		if msg.IsResponse() {
			s.onResponse(msg)
		} else {
			s.onRequest(msg, addr)
		}
	}
}

func (s *sipSession) onResponse(msg *Message) {
	cseq := msg.First("cseq")
	if !strings.Contains(strings.ToUpper(cseq), "REGISTER") {
		return
	}
	code := msg.StatusCode()
	switch code {
	case 401, 407:
		s.mu.Lock()
		if s.authAttempts >= maxRegisterAuthAttempts {
			s.mu.Unlock()
			return
		}
		s.authAttempts++
		s.mu.Unlock()

		hdr := msg.First("www-authenticate")
		if hdr == "" {
			hdr = msg.First("proxy-authenticate")
		}
		ch, err := ParseChallenge(hdr)
		if err != nil {
			return
		}
		realm := ch.Realm
		if realm == "" {
			realm = s.creds.Realm
		}
		regURI := "sip:" + s.creds.Realm
		auth := BuildRegisterAuthorization(s.creds.Login, s.creds.Password, realm, ch.Nonce, regURI, ch.Qop)
		if code == 407 {
			_ = s.sendRegister("", auth)
		} else {
			_ = s.sendRegister(auth, "")
		}
	case 200:
		s.registeredOnce.Do(func() {
			close(s.registeredCh)
		})
	}
}

func (s *sipSession) onRequest(msg *Message, addr *net.UDPAddr) {
	switch msg.Method() {
	case "INVITE":
		s.mu.Lock()
		alreadyHadInvite := s.inviteMsg != nil
		hasAnswer := len(s.lastAnswer) > 0
		if !alreadyHadInvite {
			s.inviteMsg = msg
			s.inviteAddr = addr
		}
		s.mu.Unlock()

		if !alreadyHadInvite {
			s.inviteOnce.Do(func() {
				close(s.inviteCh)
			})
		} else if hasAnswer {
			_ = s.resendAnswer()
		} else {
			_ = s.sendTrying()
		}

	case "ACK":
		s.mu.Lock()
		dialog := s.dialog
		ackedCh := s.ackedCh
		s.mu.Unlock()
		if ackedCh != nil && dialog != nil && msg.First("call-id") == dialog.CallID {
			s.ackedOnce.Do(func() {
				close(ackedCh)
			})
		}

	case "CANCEL":
		// Reply 200 OK to CANCEL, then 487 Request Terminated to held INVITE
		// (only if we have not already sent 200 OK / created dialog).
		_ = s.writeUDP([]byte(BuildSimpleResponse(msg, 200, "OK", "")), addr)
		s.mu.Lock()
		answered := s.ackedCh != nil
		s.cancelled = true
		s.mu.Unlock()
		if !answered {
			_ = s.send487()
		}
		s.mgr.handleRemoteCancel(s)

	case "BYE":
		_ = s.writeUDP([]byte(BuildSimpleResponse(msg, 200, "OK", "")), addr)
		s.mgr.handleRemoteBye(s)

	case "OPTIONS", "NOTIFY", "INFO":
		_ = s.writeUDP([]byte(BuildSimpleResponse(msg, 200, "OK", "")), addr)
	}
}

func outboundIP(target *net.UDPAddr) string {
	if target == nil {
		return "127.0.0.1"
	}
	if target.IP != nil && target.IP.IsLoopback() {
		return "127.0.0.1"
	}
	conn, err := net.DialUDP("udp4", nil, target)
	if err != nil {
		return "127.0.0.1"
	}
	defer conn.Close()
	if local, ok := conn.LocalAddr().(*net.UDPAddr); ok && local.IP != nil {
		return local.IP.String()
	}
	return "127.0.0.1"
}
