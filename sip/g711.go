package sip

import (
	"encoding/binary"
	"fmt"
)

const (
	// PayloadTypePCMU is RTP payload type 0 (ITU-T G.711 µ-law, 8 kHz mono).
	PayloadTypePCMU = 0
	// PayloadTypePCMA is RTP payload type 8 (ITU-T G.711 A-law, 8 kHz mono).
	PayloadTypePCMA = 8

	// SilencePCMU is the µ-law encoded zero sample (0xFF).
	SilencePCMU byte = 0xFF
	// SilencePCMA is the A-law encoded zero sample (0xD5).
	SilencePCMA byte = 0xD5

	// G711SampleRate is the fixed G.711 clock rate (8000 Hz).
	G711SampleRate = 8000
	// G711FrameBytes is one 20ms G.711 frame at 8000 Hz (160 bytes).
	G711FrameBytes = 160
)

var (
	ulawDecodeTable [256]int16
	alawDecodeTable [256]int16
)

func init() {
	for i := 0; i < 256; i++ {
		ulawDecodeTable[i] = decodeULawSample(byte(i))
		alawDecodeTable[i] = decodeALawSample(byte(i))
	}
}

func decodeULawSample(u byte) int16 {
	u = ^u
	sign := u & 0x80
	exponent := (u >> 4) & 0x07
	mantissa := u & 0x0F
	t := ((int32(mantissa) << 3) + 0x84) << exponent
	t -= 0x84
	if sign != 0 {
		return int16(-t)
	}
	return int16(t)
}

func decodeALawSample(a byte) int16 {
	a ^= 0x55
	t := int32(a&0x0F) << 4
	seg := (a & 0x70) >> 4
	switch seg {
	case 0:
		t += 8
	case 1:
		t += 0x108
	default:
		t = (t + 0x108) << (seg - 1)
	}
	if a&0x80 != 0 {
		return int16(t)
	}
	return int16(-t)
}

// LinearToULaw encodes a 16-bit signed linear PCM sample to ITU-T G.711 µ-law.
func LinearToULaw(sample int16) byte {
	const (
		bias = 0x84
		clip = 32635
	)
	pcm := int32(sample)
	var sign byte
	if pcm < 0 {
		sign = 0x80
		pcm = -pcm
	}
	if pcm > clip {
		pcm = clip
	}
	pcm += bias

	var exponent byte = 7
	for mask := int32(0x4000); exponent > 0 && (pcm&mask) == 0; mask >>= 1 {
		exponent--
	}
	mantissa := byte((pcm >> (exponent + 3)) & 0x0F)
	return ^(sign | (exponent << 4) | mantissa)
}

// ULawToLinear decodes an ITU-T G.711 µ-law byte to a 16-bit signed linear PCM sample.
func ULawToLinear(u byte) int16 {
	return ulawDecodeTable[u]
}

// LinearToALaw encodes a 16-bit signed linear PCM sample to ITU-T G.711 A-law.
func LinearToALaw(sample int16) byte {
	pcm := int32(sample)
	var sign byte
	if pcm >= 0 {
		sign = 0x80
	} else {
		pcm = -pcm - 1
		if pcm < 0 {
			pcm = 0
		}
	}
	if pcm > 32767 {
		pcm = 32767
	}

	var aval byte
	if pcm >= 256 {
		var exponent byte = 7
		for mask := int32(0x4000); exponent > 1 && (pcm&mask) == 0; mask >>= 1 {
			exponent--
		}
		mantissa := byte((pcm >> (exponent + 3)) & 0x0F)
		aval = (exponent << 4) | mantissa
	} else {
		aval = byte(pcm >> 4)
	}
	return (aval | sign) ^ 0x55
}

// ALawToLinear decodes an ITU-T G.711 A-law byte to a 16-bit signed linear PCM sample.
func ALawToLinear(a byte) int16 {
	return alawDecodeTable[a]
}

// CodecName returns the short SDP/WebSocket codec name ("PCMA" for PT=8, "PCMU" otherwise).
func CodecName(payloadType int) string {
	if payloadType == PayloadTypePCMA {
		return "PCMA"
	}
	return "PCMU"
}

// SilenceByte returns the G.711 silence byte for payloadType (0xFF for PCMU, 0xD5 for PCMA).
func SilenceByte(payloadType int) byte {
	if payloadType == PayloadTypePCMA {
		return SilencePCMA
	}
	return SilencePCMU
}

// SilenceFrame returns a fresh 160-byte (20ms) G.711 silence frame for payloadType.
func SilenceFrame(payloadType int) []byte {
	b := SilenceByte(payloadType)
	frame := make([]byte, G711FrameBytes)
	for i := range frame {
		frame[i] = b
	}
	return frame
}

// PCMToG711 encodes little-endian 16-bit signed linear PCM bytes into G.711
// (µ-law for PT=0, A-law for PT=8). A trailing odd byte is dropped defensively.
func PCMToG711(pcm []byte, payloadType int) ([]byte, error) {
	if payloadType != PayloadTypePCMU && payloadType != PayloadTypePCMA {
		return nil, fmt.Errorf("unsupported G.711 payload type: %d", payloadType)
	}
	n := len(pcm) / 2
	out := make([]byte, n)
	if payloadType == PayloadTypePCMU {
		for i := 0; i < n; i++ {
			s := int16(binary.LittleEndian.Uint16(pcm[i*2 : i*2+2]))
			out[i] = LinearToULaw(s)
		}
	} else {
		for i := 0; i < n; i++ {
			s := int16(binary.LittleEndian.Uint16(pcm[i*2 : i*2+2]))
			out[i] = LinearToALaw(s)
		}
	}
	return out, nil
}

// G711ToPCM decodes G.711 bytes (µ-law for PT=0, A-law for PT=8) into
// little-endian 16-bit signed linear PCM bytes.
func G711ToPCM(data []byte, payloadType int) ([]byte, error) {
	if payloadType != PayloadTypePCMU && payloadType != PayloadTypePCMA {
		return nil, fmt.Errorf("unsupported G.711 payload type: %d", payloadType)
	}
	out := make([]byte, len(data)*2)
	if payloadType == PayloadTypePCMU {
		for i, b := range data {
			binary.LittleEndian.PutUint16(out[i*2:i*2+2], uint16(ulawDecodeTable[b]))
		}
	} else {
		for i, b := range data {
			binary.LittleEndian.PutUint16(out[i*2:i*2+2], uint16(alawDecodeTable[b]))
		}
	}
	return out, nil
}
