package sip

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"time"
)

const (
	// RTPVersionByte encodes RTP v2 with no padding, extension, or CSRCs.
	RTPVersionByte byte = 0x80
	// RTPHeaderLen is the fixed 12-byte RTP v2 header size.
	RTPHeaderLen = 12
	// RTPPTime is the 20ms G.711 packetization interval.
	RTPPTime = 20 * time.Millisecond
	// DefaultSTUNKeepaliveInterval is how often optional STUN keepalives are sent.
	DefaultSTUNKeepaliveInterval = 15 * time.Second
)

// RTPPacket represents a parsed RTP v2 packet.
type RTPPacket struct {
	Version     uint8
	Padding     bool
	Extension   bool
	Marker      bool
	PayloadType uint8
	Sequence    uint16
	Timestamp   uint32
	SSRC        uint32
	Payload     []byte
}

// BuildRTPPacket builds a 12-byte RTP v2 header followed by payload.
func BuildRTPPacket(payloadType int, seq uint16, timestamp uint32, ssrc uint32, payload []byte, marker bool) []byte {
	pkt := make([]byte, RTPHeaderLen+len(payload))
	pkt[0] = RTPVersionByte
	b1 := byte(payloadType & 0x7F)
	if marker {
		b1 |= 0x80
	}
	pkt[1] = b1
	binary.BigEndian.PutUint16(pkt[2:4], seq)
	binary.BigEndian.PutUint32(pkt[4:8], timestamp)
	binary.BigEndian.PutUint32(pkt[8:12], ssrc)
	copy(pkt[RTPHeaderLen:], payload)
	return pkt
}

// ParseRTPPacket parses an RTP v2 packet (handling CSRC list, header extension,
// and padding per RFC 3550).
func ParseRTPPacket(data []byte) (*RTPPacket, bool) {
	if len(data) <= RTPHeaderLen {
		return nil, false
	}
	ver := (data[0] >> 6) & 0x03
	if ver != 2 {
		return nil, false
	}
	padding := (data[0] & 0x20) != 0
	extension := (data[0] & 0x10) != 0
	cc := int(data[0] & 0x0F)

	offset := RTPHeaderLen + cc*4
	if offset > len(data) {
		return nil, false
	}
	if extension {
		if offset+4 > len(data) {
			return nil, false
		}
		extWords := int(binary.BigEndian.Uint16(data[offset+2 : offset+4]))
		offset += 4 + extWords*4
		if offset > len(data) {
			return nil, false
		}
	}

	end := len(data)
	if padding {
		padLen := int(data[len(data)-1])
		if padLen == 0 || end-padLen < offset {
			return nil, false
		}
		end -= padLen
	}
	if offset >= end {
		return nil, false
	}

	payload := make([]byte, end-offset)
	copy(payload, data[offset:end])

	return &RTPPacket{
		Version:     ver,
		Padding:     padding,
		Extension:   extension,
		Marker:      (data[1] & 0x80) != 0,
		PayloadType: data[1] & 0x7F,
		Sequence:    binary.BigEndian.Uint16(data[2:4]),
		Timestamp:   binary.BigEndian.Uint32(data[4:8]),
		SSRC:        binary.BigEndian.Uint32(data[8:12]),
		Payload:     payload,
	}, true
}

// ParseRTPPayload extracts the audio payload from an RTP v2 packet.
func ParseRTPPayload(data []byte) ([]byte, bool) {
	pkt, ok := ParseRTPPacket(data)
	if !ok {
		return nil, false
	}
	return pkt.Payload, true
}

// RTPSession manages a bidirectional G.711 UDP RTP stream with drift-compensated
// 20ms uplink pacing, optional periodic STUN keepalive, and downlink dispatch.
type RTPSession struct {
	payloadType int
	onDownlink  func([]byte)
	conn        *net.UDPConn
	silence     []byte
	ssrc        uint32

	mu       sync.Mutex
	stopped  bool
	cancel   context.CancelFunc
	stunAddr *net.UDPAddr
	wg       sync.WaitGroup
}

// NewRTPSession binds a local UDP socket on localPort (0 for an OS-chosen ephemeral
// port) ready for RTP uplink and downlink traffic.
func NewRTPSession(localPort int, payloadType int, onDownlink func([]byte)) (*RTPSession, error) {
	if payloadType != PayloadTypePCMA {
		payloadType = PayloadTypePCMU
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{
		IP:   net.IPv4zero,
		Port: localPort,
	})
	if err != nil {
		return nil, err
	}
	return &RTPSession{
		payloadType: payloadType,
		onDownlink:  onDownlink,
		conn:        conn,
		silence:     SilenceFrame(payloadType),
		ssrc:        randomUint32(),
	}, nil
}

// LocalAddr returns the bound local UDP address of the RTP socket.
func (s *RTPSession) LocalAddr() *net.UDPAddr {
	if s.conn == nil {
		return nil
	}
	addr, _ := s.conn.LocalAddr().(*net.UDPAddr)
	return addr
}

// LocalPort returns the bound local UDP port of the RTP socket.
func (s *RTPSession) LocalPort() int {
	if addr := s.LocalAddr(); addr != nil {
		return addr.Port
	}
	return 0
}

// SetSTUNKeepaliveAddr configures an optional STUN target to receive periodic
// RFC 5389 Binding Requests for NAT pinhole keepalive.
func (s *RTPSession) SetSTUNKeepaliveAddr(addr *net.UDPAddr) {
	s.mu.Lock()
	s.stunAddr = addr
	s.mu.Unlock()
}

// SendSTUNKeepalive sends a single RFC 5389 STUN Binding Request to addr from
// the RTP UDP socket.
func (s *RTPSession) SendSTUNKeepalive(addr *net.UDPAddr) error {
	if s.conn == nil || addr == nil {
		return errors.New("rtp session or stun address is nil")
	}
	req := BuildSTUNBindingRequest([12]byte{})
	_, err := s.conn.WriteToUDP(req, addr)
	return err
}

// Start launches the downlink UDP receive goroutine and drift-compensated 20ms
// uplink sender targeting remoteAddr. uplinkProvider may be nil (sends silence
// keepalive frames for NAT RTP latching).
func (s *RTPSession) Start(ctx context.Context, remoteAddr *net.UDPAddr, uplinkProvider func() []byte) error {
	if remoteAddr == nil {
		return errors.New("nil remote RTP address")
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return errors.New("rtp session already stopped")
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.wg.Add(2)
	s.mu.Unlock()

	go s.recvLoop(runCtx)
	go s.uplinkLoop(runCtx, remoteAddr, uplinkProvider)
	return nil
}

func (s *RTPSession) recvLoop(ctx context.Context) {
	defer s.wg.Done()
	buf := make([]byte, 2048)
	for {
		n, _, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			default:
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return
		}
		if n <= 0 {
			continue
		}
		raw := buf[:n]
		if IsSTUNPacket(raw) {
			continue
		}
		payload, ok := ParseRTPPayload(raw)
		if !ok || len(payload) == 0 {
			continue
		}
		if s.onDownlink != nil {
			s.onDownlink(payload)
		}
	}
}

func (s *RTPSession) uplinkLoop(ctx context.Context, remoteAddr *net.UDPAddr, uplinkProvider func() []byte) {
	defer s.wg.Done()

	var (
		seq          uint16
		timestamp    uint32
		first        = true
		nextDeadline = time.Now()
		lastSTUN     time.Time
		timer        *time.Timer
	)
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		var frame []byte
		if uplinkProvider != nil {
			frame = uplinkProvider()
		}
		if len(frame) == 0 {
			frame = s.silence
		}

		pkt := BuildRTPPacket(s.payloadType, seq, timestamp, s.ssrc, frame, first)
		if _, err := s.conn.WriteToUDP(pkt, remoteAddr); err != nil {
			return
		}
		seq++
		timestamp += G711FrameBytes
		first = false

		// Optional periodic STUN binding request for NAT pinhole maintenance.
		s.mu.Lock()
		stunAddr := s.stunAddr
		s.mu.Unlock()
		if stunAddr != nil && (lastSTUN.IsZero() || time.Since(lastSTUN) >= DefaultSTUNKeepaliveInterval) {
			_ = s.SendSTUNKeepalive(stunAddr)
			lastSTUN = time.Now()
		}

		// Drift-compensated fixed 20ms grid: next deadline = prev + 20ms.
		nextDeadline = nextDeadline.Add(RTPPTime)
		sleep := time.Until(nextDeadline)
		if sleep <= 0 {
			// If we fell far behind (e.g. scheduler pause > 200ms), re-anchor
			// to avoid a huge burst of back-to-back packets.
			if sleep < -10*RTPPTime {
				nextDeadline = time.Now()
			}
			continue
		}

		if timer == nil {
			timer = time.NewTimer(sleep)
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(sleep)
		}

		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}

// Stop closes the RTP socket, cancels uplink/downlink loops, and waits for all
// goroutines to exit. Idempotent.
func (s *RTPSession) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	cancel := s.cancel
	conn := s.conn
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if conn != nil {
		_ = conn.Close()
	}
	s.wg.Wait()
}

func randomUint32() uint32 {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return binary.BigEndian.Uint32(b[:])
}
