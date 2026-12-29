package fcm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
)

// MCS protocol constants (mtalk.google.com:5228).
const (
	MCSVersion byte = 41

	MCSTagHeartbeatPing      byte = 0
	MCSTagHeartbeatAck       byte = 1
	MCSTagLoginRequest       byte = 2
	MCSTagLoginResponse      byte = 3
	MCSTagClose              byte = 4
	MCSTagIqStanza           byte = 7
	MCSTagDataMessageStanza  byte = 8
	mcsSelectiveAckExtension      = 12

	// MaxMCSFrameSize bounds incoming MCS protobuf frames to prevent OOM on corrupt streams.
	MaxMCSFrameSize = 4 << 20 // 4 MiB

	// AndroidCheckin ChromeBuild constants (matching firebase-messaging).
	DeviceTypeChromeBrowser int32 = 3
	ChromePlatformLinux     int32 = 3
	ChromeChannelStable     int32 = 1
	DefaultChromeVersion          = "94.0.4606.51"

	// LoginRequest AuthService constant for ANDROID_ID.
	MCSAuthServiceAndroidID int32 = 2
	MCSDomain                     = "mcs.android.com"
)

// Protobuf wire types.
const (
	wireVarint  = 0
	wireFixed64 = 1
	wireBytes   = 2
	wireFixed32 = 5
)

var (
	ErrTruncatedProto  = errors.New("fcm: truncated protobuf message")
	ErrInvalidWireType = errors.New("fcm: invalid protobuf wire type")
	ErrFrameTooLarge   = errors.New("fcm: mcs frame exceeds maximum size")
	ErrInvalidVersion  = errors.New("fcm: unexpected mcs protocol version")
)

// --- Low-level protobuf wire helpers --------------------------------------- //

func appendTag(dst []byte, fieldNum uint32, wireType byte) []byte {
	return binary.AppendUvarint(dst, uint64(fieldNum)<<3|uint64(wireType))
}

func appendVarintField(dst []byte, fieldNum uint32, v uint64) []byte {
	dst = appendTag(dst, fieldNum, wireVarint)
	return binary.AppendUvarint(dst, v)
}

func appendBoolField(dst []byte, fieldNum uint32, v bool) []byte {
	if v {
		return appendVarintField(dst, fieldNum, 1)
	}
	return appendVarintField(dst, fieldNum, 0)
}

func appendFixed64Field(dst []byte, fieldNum uint32, v uint64) []byte {
	dst = appendTag(dst, fieldNum, wireFixed64)
	return binary.LittleEndian.AppendUint64(dst, v)
}

func appendBytesField(dst []byte, fieldNum uint32, b []byte) []byte {
	dst = appendTag(dst, fieldNum, wireBytes)
	dst = binary.AppendUvarint(dst, uint64(len(b)))
	return append(dst, b...)
}

func appendStringField(dst []byte, fieldNum uint32, s string) []byte {
	dst = appendTag(dst, fieldNum, wireBytes)
	dst = binary.AppendUvarint(dst, uint64(len(s)))
	return append(dst, s...)
}

func consumeTag(b []byte) (fieldNum uint32, wireType byte, n int, err error) {
	v, m := binary.Uvarint(b)
	if m <= 0 {
		return 0, 0, 0, ErrTruncatedProto
	}
	fn := v >> 3
	if fn == 0 || fn > math.MaxUint32 {
		return 0, 0, 0, ErrInvalidWireType
	}
	return uint32(fn), byte(v & 0x7), m, nil
}

func consumeVarint(b []byte) (uint64, int, error) {
	v, m := binary.Uvarint(b)
	if m <= 0 {
		return 0, 0, ErrTruncatedProto
	}
	return v, m, nil
}

func consumeFixed64(b []byte) (uint64, int, error) {
	if len(b) < 8 {
		return 0, 0, ErrTruncatedProto
	}
	return binary.LittleEndian.Uint64(b[:8]), 8, nil
}

func consumeFixed32(b []byte) (uint32, int, error) {
	if len(b) < 4 {
		return 0, 0, ErrTruncatedProto
	}
	return binary.LittleEndian.Uint32(b[:4]), 4, nil
}

func consumeBytes(b []byte) ([]byte, int, error) {
	length, m := binary.Uvarint(b)
	if m <= 0 {
		return nil, 0, ErrTruncatedProto
	}
	if length > uint64(len(b)-m) {
		return nil, 0, ErrTruncatedProto
	}
	end := m + int(length)
	out := make([]byte, int(length))
	copy(out, b[m:end])
	return out, end, nil
}

func skipField(b []byte, wireType byte) (int, error) {
	switch wireType {
	case wireVarint:
		_, n, err := consumeVarint(b)
		return n, err
	case wireFixed64:
		_, n, err := consumeFixed64(b)
		return n, err
	case wireBytes:
		length, m := binary.Uvarint(b)
		if m <= 0 || length > uint64(len(b)-m) {
			return 0, ErrTruncatedProto
		}
		return m + int(length), nil
	case wireFixed32:
		_, n, err := consumeFixed32(b)
		return n, err
	default:
		return 0, ErrInvalidWireType
	}
}

// --- Android Checkin protobuf messages ------------------------------------- //

// ChromeBuildProto is nested inside AndroidCheckinProto (field 13).
type ChromeBuildProto struct {
	Platform      int32  // field 1
	ChromeVersion string // field 2
	Channel       int32  // field 3
}

func (m ChromeBuildProto) Marshal() []byte {
	var out []byte
	if m.Platform != 0 {
		out = appendVarintField(out, 1, uint64(m.Platform))
	}
	if m.ChromeVersion != "" {
		out = appendStringField(out, 2, m.ChromeVersion)
	}
	if m.Channel != 0 {
		out = appendVarintField(out, 3, uint64(m.Channel))
	}
	return out
}

func (m *ChromeBuildProto) Unmarshal(b []byte) error {
	for len(b) > 0 {
		fn, wt, n, err := consumeTag(b)
		if err != nil {
			return err
		}
		b = b[n:]
		switch {
		case fn == 1 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.Platform = int32(v)
			b = b[k:]
		case fn == 2 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.ChromeVersion = string(raw)
			b = b[k:]
		case fn == 3 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.Channel = int32(v)
			b = b[k:]
		default:
			k, err := skipField(b, wt)
			if err != nil {
				return err
			}
			b = b[k:]
		}
	}
	return nil
}

// AndroidCheckinProto is nested inside AndroidCheckinRequest (field 4).
type AndroidCheckinProto struct {
	ChromeBuild *ChromeBuildProto // field 13
	Type        int32             // field 12 (DEVICE_CHROME_BROWSER = 3)
}

func (m AndroidCheckinProto) Marshal() []byte {
	var out []byte
	if m.Type != 0 {
		out = appendVarintField(out, 12, uint64(m.Type))
	}
	if m.ChromeBuild != nil {
		out = appendBytesField(out, 13, m.ChromeBuild.Marshal())
	}
	return out
}

func (m *AndroidCheckinProto) Unmarshal(b []byte) error {
	for len(b) > 0 {
		fn, wt, n, err := consumeTag(b)
		if err != nil {
			return err
		}
		b = b[n:]
		switch {
		case fn == 13 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			cb := &ChromeBuildProto{}
			if err := cb.Unmarshal(raw); err != nil {
				return err
			}
			m.ChromeBuild = cb
			b = b[k:]
		case fn == 12 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.Type = int32(v)
			b = b[k:]
		default:
			k, err := skipField(b, wt)
			if err != nil {
				return err
			}
			b = b[k:]
		}
	}
	return nil
}

// AndroidCheckinRequest is sent to https://android.clients.google.com/checkin.
type AndroidCheckinRequest struct {
	ID            uint64              // field 2 (int64 varint)
	Checkin       AndroidCheckinProto // field 4
	SecurityToken uint64              // field 13 (fixed64)
	Version       int32               // field 14 (int32 varint, 3)
	Fragment      int32               // field 20 (int32 varint)
}

func (m AndroidCheckinRequest) Marshal() []byte {
	var out []byte
	if m.ID != 0 {
		out = appendVarintField(out, 2, m.ID)
	}
	out = appendBytesField(out, 4, m.Checkin.Marshal())
	if m.SecurityToken != 0 {
		out = appendFixed64Field(out, 13, m.SecurityToken)
	}
	if m.Version != 0 {
		out = appendVarintField(out, 14, uint64(m.Version))
	}
	if m.Fragment != 0 {
		out = appendVarintField(out, 20, uint64(m.Fragment))
	}
	return appendVarintField(out, 22, 0) // user_serial_number
}

func (m *AndroidCheckinRequest) Unmarshal(b []byte) error {
	for len(b) > 0 {
		fn, wt, n, err := consumeTag(b)
		if err != nil {
			return err
		}
		b = b[n:]
		switch {
		case fn == 2 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.ID = v
			b = b[k:]
		case fn == 4 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			if err := m.Checkin.Unmarshal(raw); err != nil {
				return err
			}
			b = b[k:]
		case fn == 13 && wt == wireFixed64:
			v, k, err := consumeFixed64(b)
			if err != nil {
				return err
			}
			m.SecurityToken = v
			b = b[k:]
		case fn == 13 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.SecurityToken = v
			b = b[k:]
		case fn == 14 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.Version = int32(v)
			b = b[k:]
		case fn == 20 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.Fragment = int32(v)
			b = b[k:]
		default:
			k, err := skipField(b, wt)
			if err != nil {
				return err
			}
			b = b[k:]
		}
	}
	return nil
}

// AndroidCheckinResponse is returned by https://android.clients.google.com/checkin.
type AndroidCheckinResponse struct {
	StatsOK       bool   // field 1
	TimeMsec      int64  // field 3
	Digest        string // field 4
	AndroidID     uint64 // field 7 (fixed64)
	SecurityToken uint64 // field 8 (fixed64)
	VersionInfo   string // field 11
}

func (m AndroidCheckinResponse) Marshal() []byte {
	var out []byte
	if m.StatsOK {
		out = appendBoolField(out, 1, true)
	}
	if m.TimeMsec != 0 {
		out = appendVarintField(out, 3, uint64(m.TimeMsec))
	}
	if m.Digest != "" {
		out = appendStringField(out, 4, m.Digest)
	}
	if m.AndroidID != 0 {
		out = appendFixed64Field(out, 7, m.AndroidID)
	}
	if m.SecurityToken != 0 {
		out = appendFixed64Field(out, 8, m.SecurityToken)
	}
	if m.VersionInfo != "" {
		out = appendStringField(out, 11, m.VersionInfo)
	}
	return out
}

func (m *AndroidCheckinResponse) Unmarshal(b []byte) error {
	for len(b) > 0 {
		fn, wt, n, err := consumeTag(b)
		if err != nil {
			return err
		}
		b = b[n:]
		switch {
		case fn == 1 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.StatsOK = v != 0
			b = b[k:]
		case fn == 3 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.TimeMsec = int64(v)
			b = b[k:]
		case fn == 4 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.Digest = string(raw)
			b = b[k:]
		case fn == 7 && wt == wireFixed64:
			v, k, err := consumeFixed64(b)
			if err != nil {
				return err
			}
			m.AndroidID = v
			b = b[k:]
		case fn == 7 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.AndroidID = v
			b = b[k:]
		case fn == 8 && wt == wireFixed64:
			v, k, err := consumeFixed64(b)
			if err != nil {
				return err
			}
			m.SecurityToken = v
			b = b[k:]
		case fn == 8 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.SecurityToken = v
			b = b[k:]
		case fn == 11 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.VersionInfo = string(raw)
			b = b[k:]
		default:
			k, err := skipField(b, wt)
			if err != nil {
				return err
			}
			b = b[k:]
		}
	}
	return nil
}

// --- MCS protobuf messages ------------------------------------------------- //

// MCSSetting is a key-value Setting in LoginRequest/LoginResponse.
type MCSSetting struct {
	Name  string // field 1
	Value string // field 2
}

func (m MCSSetting) Marshal() []byte {
	var out []byte
	if m.Name != "" {
		out = appendStringField(out, 1, m.Name)
	}
	if m.Value != "" {
		out = appendStringField(out, 2, m.Value)
	}
	return out
}

func (m *MCSSetting) Unmarshal(b []byte) error {
	for len(b) > 0 {
		fn, wt, n, err := consumeTag(b)
		if err != nil {
			return err
		}
		b = b[n:]
		switch {
		case fn == 1 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.Name = string(raw)
			b = b[k:]
		case fn == 2 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.Value = string(raw)
			b = b[k:]
		default:
			k, err := skipField(b, wt)
			if err != nil {
				return err
			}
			b = b[k:]
		}
	}
	return nil
}

// MCSErrorInfo is nested in LoginResponse (field 3).
type MCSErrorInfo struct {
	Code    int32  // field 1
	Message string // field 2
	Type    string // field 3
}

func (m MCSErrorInfo) Marshal() []byte {
	var out []byte
	if m.Code != 0 {
		out = appendVarintField(out, 1, uint64(m.Code))
	}
	if m.Message != "" {
		out = appendStringField(out, 2, m.Message)
	}
	if m.Type != "" {
		out = appendStringField(out, 3, m.Type)
	}
	return out
}

func (m *MCSErrorInfo) Unmarshal(b []byte) error {
	for len(b) > 0 {
		fn, wt, n, err := consumeTag(b)
		if err != nil {
			return err
		}
		b = b[n:]
		switch {
		case fn == 1 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.Code = int32(v)
			b = b[k:]
		case fn == 2 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.Message = string(raw)
			b = b[k:]
		case fn == 3 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.Type = string(raw)
			b = b[k:]
		default:
			k, err := skipField(b, wt)
			if err != nil {
				return err
			}
			b = b[k:]
		}
	}
	return nil
}

// HeartbeatPing (MCS tag 0).
type HeartbeatPing struct {
	StreamID             int32 // field 1
	LastStreamIDReceived int32 // field 2
	Status               int64 // field 3
}

func (m HeartbeatPing) Marshal() []byte {
	var out []byte
	if m.StreamID != 0 {
		out = appendVarintField(out, 1, uint64(m.StreamID))
	}
	if m.LastStreamIDReceived != 0 {
		out = appendVarintField(out, 2, uint64(m.LastStreamIDReceived))
	}
	if m.Status != 0 {
		out = appendVarintField(out, 3, uint64(m.Status))
	}
	return out
}

func (m *HeartbeatPing) Unmarshal(b []byte) error {
	for len(b) > 0 {
		fn, wt, n, err := consumeTag(b)
		if err != nil {
			return err
		}
		b = b[n:]
		switch {
		case fn == 1 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.StreamID = int32(v)
			b = b[k:]
		case fn == 2 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.LastStreamIDReceived = int32(v)
			b = b[k:]
		case fn == 3 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.Status = int64(v)
			b = b[k:]
		default:
			k, err := skipField(b, wt)
			if err != nil {
				return err
			}
			b = b[k:]
		}
	}
	return nil
}

// HeartbeatAck (MCS tag 1).
type HeartbeatAck struct {
	StreamID             int32 // field 1
	LastStreamIDReceived int32 // field 2
	Status               int64 // field 3
}

func (m HeartbeatAck) Marshal() []byte {
	var out []byte
	if m.StreamID != 0 {
		out = appendVarintField(out, 1, uint64(m.StreamID))
	}
	if m.LastStreamIDReceived != 0 {
		out = appendVarintField(out, 2, uint64(m.LastStreamIDReceived))
	}
	if m.Status != 0 {
		out = appendVarintField(out, 3, uint64(m.Status))
	}
	return out
}

func (m *HeartbeatAck) Unmarshal(b []byte) error {
	for len(b) > 0 {
		fn, wt, n, err := consumeTag(b)
		if err != nil {
			return err
		}
		b = b[n:]
		switch {
		case fn == 1 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.StreamID = int32(v)
			b = b[k:]
		case fn == 2 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.LastStreamIDReceived = int32(v)
			b = b[k:]
		case fn == 3 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.Status = int64(v)
			b = b[k:]
		default:
			k, err := skipField(b, wt)
			if err != nil {
				return err
			}
			b = b[k:]
		}
	}
	return nil
}

// LoginRequest (MCS tag 2).
type LoginRequest struct {
	ID                   string       // field 1
	Domain               string       // field 2
	User                 string       // field 3
	Resource             string       // field 4
	AuthToken            string       // field 5
	DeviceID             string       // field 6
	LastRMQID            int64        // field 7
	Setting              []MCSSetting // field 8
	ReceivedPersistentID []string     // field 10
	AdaptiveHeartbeat    bool         // field 12
	UseRMQ2              bool         // field 14
	AuthService          int32        // field 16
	NetworkType          int32        // field 17
}

func (m LoginRequest) Marshal() []byte {
	var out []byte
	if m.ID != "" {
		out = appendStringField(out, 1, m.ID)
	}
	if m.Domain != "" {
		out = appendStringField(out, 2, m.Domain)
	}
	if m.User != "" {
		out = appendStringField(out, 3, m.User)
	}
	if m.Resource != "" {
		out = appendStringField(out, 4, m.Resource)
	}
	if m.AuthToken != "" {
		out = appendStringField(out, 5, m.AuthToken)
	}
	if m.DeviceID != "" {
		out = appendStringField(out, 6, m.DeviceID)
	}
	if m.LastRMQID != 0 {
		out = appendVarintField(out, 7, uint64(m.LastRMQID))
	}
	for _, s := range m.Setting {
		out = appendBytesField(out, 8, s.Marshal())
	}
	for _, pid := range m.ReceivedPersistentID {
		out = appendStringField(out, 10, pid)
	}
	out = appendBoolField(out, 12, m.AdaptiveHeartbeat)
	// firebase-messaging requests a server heartbeat every ten seconds.
	heartbeat := appendStringField(nil, 1, "")
	heartbeat = appendBoolField(heartbeat, 2, true)
	heartbeat = appendVarintField(heartbeat, 3, 10000)
	out = appendBytesField(out, 13, heartbeat)
	if m.UseRMQ2 {
		out = appendBoolField(out, 14, true)
	}
	if m.AuthService != 0 {
		out = appendVarintField(out, 16, uint64(m.AuthService))
	}
	if m.NetworkType != 0 {
		out = appendVarintField(out, 17, uint64(m.NetworkType))
	}
	return out
}

func (m *LoginRequest) Unmarshal(b []byte) error {
	for len(b) > 0 {
		fn, wt, n, err := consumeTag(b)
		if err != nil {
			return err
		}
		b = b[n:]
		switch {
		case fn == 1 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.ID = string(raw)
			b = b[k:]
		case fn == 2 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.Domain = string(raw)
			b = b[k:]
		case fn == 3 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.User = string(raw)
			b = b[k:]
		case fn == 4 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.Resource = string(raw)
			b = b[k:]
		case fn == 5 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.AuthToken = string(raw)
			b = b[k:]
		case fn == 6 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.DeviceID = string(raw)
			b = b[k:]
		case fn == 7 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.LastRMQID = int64(v)
			b = b[k:]
		case fn == 8 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			var s MCSSetting
			if err := s.Unmarshal(raw); err != nil {
				return err
			}
			m.Setting = append(m.Setting, s)
			b = b[k:]
		case fn == 10 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.ReceivedPersistentID = append(m.ReceivedPersistentID, string(raw))
			b = b[k:]
		case fn == 12 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.AdaptiveHeartbeat = v != 0
			b = b[k:]
		case fn == 14 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.UseRMQ2 = v != 0
			b = b[k:]
		case fn == 16 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.AuthService = int32(v)
			b = b[k:]
		case fn == 17 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.NetworkType = int32(v)
			b = b[k:]
		default:
			k, err := skipField(b, wt)
			if err != nil {
				return err
			}
			b = b[k:]
		}
	}
	return nil
}

// LoginResponse (MCS tag 3).
type LoginResponse struct {
	ID                   string        // field 1
	JID                  string        // field 2
	Error                *MCSErrorInfo // field 3
	Setting              []MCSSetting  // field 4
	StreamID             int32         // field 5
	LastStreamIDReceived int32         // field 6
	ServerTimestamp      int64         // field 8
}

func (m LoginResponse) Marshal() []byte {
	var out []byte
	if m.ID != "" {
		out = appendStringField(out, 1, m.ID)
	}
	if m.JID != "" {
		out = appendStringField(out, 2, m.JID)
	}
	if m.Error != nil {
		out = appendBytesField(out, 3, m.Error.Marshal())
	}
	for _, s := range m.Setting {
		out = appendBytesField(out, 4, s.Marshal())
	}
	if m.StreamID != 0 {
		out = appendVarintField(out, 5, uint64(m.StreamID))
	}
	if m.LastStreamIDReceived != 0 {
		out = appendVarintField(out, 6, uint64(m.LastStreamIDReceived))
	}
	if m.ServerTimestamp != 0 {
		out = appendVarintField(out, 8, uint64(m.ServerTimestamp))
	}
	return out
}

func (m *LoginResponse) Unmarshal(b []byte) error {
	for len(b) > 0 {
		fn, wt, n, err := consumeTag(b)
		if err != nil {
			return err
		}
		b = b[n:]
		switch {
		case fn == 1 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.ID = string(raw)
			b = b[k:]
		case fn == 2 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.JID = string(raw)
			b = b[k:]
		case fn == 3 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			ei := &MCSErrorInfo{}
			if err := ei.Unmarshal(raw); err != nil {
				return err
			}
			m.Error = ei
			b = b[k:]
		case fn == 4 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			var s MCSSetting
			if err := s.Unmarshal(raw); err != nil {
				return err
			}
			m.Setting = append(m.Setting, s)
			b = b[k:]
		case fn == 5 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.StreamID = int32(v)
			b = b[k:]
		case fn == 6 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.LastStreamIDReceived = int32(v)
			b = b[k:]
		case fn == 8 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.ServerTimestamp = int64(v)
			b = b[k:]
		default:
			k, err := skipField(b, wt)
			if err != nil {
				return err
			}
			b = b[k:]
		}
	}
	return nil
}

// Close (MCS tag 4) is an empty message signaling connection close.
type Close struct{}

func (Close) Marshal() []byte           { return nil }
func (*Close) Unmarshal(_ []byte) error { return nil }

// AppData is a key-value entry in DataMessageStanza.AppData.
type AppData struct {
	Key   string // field 1
	Value string // field 2
}

func (m AppData) Marshal() []byte {
	var out []byte
	if m.Key != "" {
		out = appendStringField(out, 1, m.Key)
	}
	if m.Value != "" {
		out = appendStringField(out, 2, m.Value)
	}
	return out
}

func (m *AppData) Unmarshal(b []byte) error {
	for len(b) > 0 {
		fn, wt, n, err := consumeTag(b)
		if err != nil {
			return err
		}
		b = b[n:]
		switch {
		case fn == 1 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.Key = string(raw)
			b = b[k:]
		case fn == 2 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.Value = string(raw)
			b = b[k:]
		default:
			k, err := skipField(b, wt)
			if err != nil {
				return err
			}
			b = b[k:]
		}
	}
	return nil
}

// DataMessageStanza (MCS tag 8) carries an incoming FCM push notification.
type DataMessageStanza struct {
	ID                   string    // field 2
	From                 string    // field 3
	To                   string    // field 4
	Category             string    // field 5
	Token                string    // field 6
	AppData              []AppData // field 7
	PersistentID         string    // field 9
	StreamID             int32     // field 10
	LastStreamIDReceived int32     // field 11
	Sent                 int64     // field 18
	RawData              []byte    // field 21
	ImmediateAck         bool      // field 24
}

func (m DataMessageStanza) Marshal() []byte {
	var out []byte
	if m.ID != "" {
		out = appendStringField(out, 2, m.ID)
	}
	if m.From != "" {
		out = appendStringField(out, 3, m.From)
	}
	if m.To != "" {
		out = appendStringField(out, 4, m.To)
	}
	if m.Category != "" {
		out = appendStringField(out, 5, m.Category)
	}
	if m.Token != "" {
		out = appendStringField(out, 6, m.Token)
	}
	for _, ad := range m.AppData {
		out = appendBytesField(out, 7, ad.Marshal())
	}
	if m.PersistentID != "" {
		out = appendStringField(out, 9, m.PersistentID)
	}
	if m.StreamID != 0 {
		out = appendVarintField(out, 10, uint64(m.StreamID))
	}
	if m.LastStreamIDReceived != 0 {
		out = appendVarintField(out, 11, uint64(m.LastStreamIDReceived))
	}
	if m.Sent != 0 {
		out = appendVarintField(out, 18, uint64(m.Sent))
	}
	if len(m.RawData) > 0 {
		out = appendBytesField(out, 21, m.RawData)
	}
	if m.ImmediateAck {
		out = appendBoolField(out, 24, true)
	}
	return out
}

func (m *DataMessageStanza) Unmarshal(b []byte) error {
	for len(b) > 0 {
		fn, wt, n, err := consumeTag(b)
		if err != nil {
			return err
		}
		b = b[n:]
		switch {
		case fn == 2 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.ID = string(raw)
			b = b[k:]
		case fn == 3 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.From = string(raw)
			b = b[k:]
		case fn == 4 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.To = string(raw)
			b = b[k:]
		case fn == 5 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.Category = string(raw)
			b = b[k:]
		case fn == 6 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.Token = string(raw)
			b = b[k:]
		case fn == 7 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			var ad AppData
			if err := ad.Unmarshal(raw); err != nil {
				return err
			}
			m.AppData = append(m.AppData, ad)
			b = b[k:]
		case fn == 9 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.PersistentID = string(raw)
			b = b[k:]
		case fn == 10 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.StreamID = int32(v)
			b = b[k:]
		case fn == 11 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.LastStreamIDReceived = int32(v)
			b = b[k:]
		case fn == 18 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.Sent = int64(v)
			b = b[k:]
		case fn == 21 && wt == wireBytes:
			raw, k, err := consumeBytes(b)
			if err != nil {
				return err
			}
			m.RawData = raw
			b = b[k:]
		case fn == 24 && wt == wireVarint:
			v, k, err := consumeVarint(b)
			if err != nil {
				return err
			}
			m.ImmediateAck = v != 0
			b = b[k:]
		default:
			k, err := skipField(b, wt)
			if err != nil {
				return err
			}
			b = b[k:]
		}
	}
	return nil
}

// --- MCS wire framing helpers ---------------------------------------------- //

// selectiveAckIQ wraps a SelectiveAck in the extension of an IQ SET stanza.
func selectiveAckIQ(persistentID string) []byte {
	ack := appendStringField(nil, 1, persistentID)
	extension := appendVarintField(nil, 1, mcsSelectiveAckExtension)
	extension = appendBytesField(extension, 2, ack)
	iq := appendVarintField(nil, 2, 1) // SET
	iq = appendStringField(iq, 3, "")
	return appendBytesField(iq, 7, extension)
}

// WriteMCSVersion writes the single-byte MCS version prefix (41).
func WriteMCSVersion(w io.Writer) error {
	_, err := w.Write([]byte{MCSVersion})
	return err
}

// ReadMCSVersion reads and validates the single-byte MCS version prefix (41).
func ReadMCSVersion(r io.Reader) error {
	var buf [1]byte
	if _, err := io.ReadFull(r, buf[:]); err != nil {
		return err
	}
	if buf[0] < MCSVersion && buf[0] != 38 {
		return fmt.Errorf("%w: got %d", ErrInvalidVersion, buf[0])
	}
	return nil
}

// WriteMCSFrame writes [tag:1][size:varint][payload].
func WriteMCSFrame(w io.Writer, tag byte, payload []byte) error {
	header := make([]byte, 0, 1+binary.MaxVarintLen64)
	header = append(header, tag)
	header = binary.AppendUvarint(header, uint64(len(payload)))
	if _, err := w.Write(header); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

// ReadMCSFrame reads [tag:1][size:varint][payload], enforcing MaxMCSFrameSize.
func ReadMCSFrame(r io.Reader) (byte, []byte, error) {
	var tagBuf [1]byte
	if _, err := io.ReadFull(r, tagBuf[:]); err != nil {
		return 0, nil, err
	}
	size, err := readVarint(r)
	if err != nil {
		return 0, nil, err
	}
	if size > MaxMCSFrameSize {
		return 0, nil, fmt.Errorf("%w: %d bytes", ErrFrameTooLarge, size)
	}
	payload := make([]byte, size)
	if size > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
	}
	return tagBuf[0], payload, nil
}

func readVarint(r io.Reader) (uint64, error) {
	var x uint64
	var s uint
	var buf [1]byte
	for i := 0; i < binary.MaxVarintLen64; i++ {
		if _, err := io.ReadFull(r, buf[:]); err != nil {
			return 0, err
		}
		b := buf[0]
		if b < 0x80 {
			if i == binary.MaxVarintLen64-1 && b > 1 {
				return 0, ErrTruncatedProto
			}
			return x | uint64(b)<<s, nil
		}
		x |= uint64(b&0x7f) << s
		s += 7
	}
	return 0, ErrTruncatedProto
}
