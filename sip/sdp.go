package sip

import (
	"fmt"
	"strconv"
	"strings"
)

// MediaDesc describes one SDP m= line (e.g. m=audio 12345 RTP/AVP 0 8 101).
type MediaDesc struct {
	Type    string
	Port    int
	Proto   string
	Formats []string
	ConnIP  string
}

// SDP holds parsed session/media fields from an SDP offer or answer.
type SDP struct {
	ConnIP string
	Media  []MediaDesc
	RTPMap map[string]string
	PTime  int
}

// AudioOffer represents the selected audio media parameters from a remote SDP offer.
type AudioOffer struct {
	PayloadType int
	Codec       string
	RemoteIP    string
	RemotePort  int
}

// ParseSDP parses an untrusted SDP body defensively, skipping malformed lines
// (truncated m= lines or non-numeric ports) rather than failing.
func ParseSDP(body string) *SDP {
	sdp := &SDP{
		RTPMap: make(map[string]string),
	}
	normalized := strings.ReplaceAll(body, "\r\n", "\n")
	inMedia := -1

	for _, ln := range strings.Split(normalized, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		switch {
		case strings.HasPrefix(ln, "c=IN IP4 "):
			parts := strings.Fields(ln)
			if len(parts) >= 3 {
				ip := parts[2]
				// Strip optional TTL/address count suffix (e.g. 224.2.1.1/127).
				if slash := strings.IndexByte(ip, '/'); slash >= 0 {
					ip = ip[:slash]
				}
				if inMedia >= 0 {
					sdp.Media[inMedia].ConnIP = ip
				}
				if sdp.ConnIP == "" || inMedia < 0 {
					sdp.ConnIP = ip
				}
			}
		case strings.HasPrefix(ln, "m="):
			parts := strings.Fields(ln[2:])
			if len(parts) < 3 {
				continue
			}
			port, err := strconv.Atoi(parts[1])
			if err != nil || port < 0 || port > 65535 {
				continue
			}
			sdp.Media = append(sdp.Media, MediaDesc{
				Type:    parts[0],
				Port:    port,
				Proto:   parts[2],
				Formats: parts[3:],
			})
			inMedia = len(sdp.Media) - 1
		case strings.HasPrefix(ln, "a=rtpmap:"):
			rest := ln[len("a=rtpmap:"):]
			pt, codec, ok := strings.Cut(rest, " ")
			if ok && pt != "" {
				sdp.RTPMap[strings.TrimSpace(pt)] = strings.TrimSpace(codec)
			}
		case strings.HasPrefix(ln, "a=ptime:"):
			if v, err := strconv.Atoi(strings.TrimSpace(ln[len("a=ptime:"):])); err == nil && v > 0 {
				sdp.PTime = v
			}
		}
	}
	return sdp
}

// ExtractAudioOffer extracts remote RTP IP, port, and G.711 payload type
// (preferring PCMU=0 whenever offered, falling back to PCMA=8 when PCMU is
// absent, or first numeric payload type otherwise) from an SDP offer body.
// Returns (nil, false) if unusable.
func ExtractAudioOffer(body string) (*AudioOffer, bool) {
	sdp := ParseSDP(body)
	var audio *MediaDesc
	for i := range sdp.Media {
		if sdp.Media[i].Type == "audio" {
			audio = &sdp.Media[i]
			break
		}
	}
	if audio == nil || len(audio.Formats) == 0 || audio.Port <= 0 {
		return nil, false
	}

	remoteIP := audio.ConnIP
	if remoteIP == "" {
		remoteIP = sdp.ConnIP
	}
	if remoteIP == "" {
		return nil, false
	}

	// Prefer PCMU(0) whenever present in audio.Formats, falling back to PCMA(8)
	// when PCMU is absent, and otherwise the first valid numeric payload type.
	var (
		hasPCMU  bool
		hasPCMA  bool
		firstPT  int
		hasFirst bool
	)
	for _, f := range audio.Formats {
		cand, err := strconv.Atoi(f)
		if err != nil {
			continue
		}
		if !hasFirst {
			firstPT = cand
			hasFirst = true
		}
		if cand == PayloadTypePCMU {
			hasPCMU = true
			break
		}
		if cand == PayloadTypePCMA {
			hasPCMA = true
		}
	}
	if !hasFirst {
		return nil, false
	}
	pt := firstPT
	switch {
	case hasPCMU:
		pt = PayloadTypePCMU
	case hasPCMA:
		pt = PayloadTypePCMA
	}

	codec := sdp.RTPMap[strconv.Itoa(pt)]
	if codec == "" {
		if pt == PayloadTypePCMA {
			codec = "PCMA/8000"
		} else {
			codec = "PCMU/8000"
		}
	}

	return &AudioOffer{
		PayloadType: pt,
		Codec:       codec,
		RemoteIP:    remoteIP,
		RemotePort:  audio.Port,
	}, true
}

// BuildG711Answer builds an audio-only G.711 SDP answer for 200 OK.
func BuildG711Answer(mediaIP string, mediaPort int, payloadType int, codec string, sessionID int64) string {
	if codec == "" {
		if payloadType == PayloadTypePCMA {
			codec = "PCMA/8000"
		} else {
			codec = "PCMU/8000"
		}
	}
	lines := []string{
		"v=0",
		fmt.Sprintf("o=- %d 1 IN IP4 %s", sessionID, mediaIP),
		"s=elektronny_gorod",
		fmt.Sprintf("c=IN IP4 %s", mediaIP),
		"t=0 0",
		fmt.Sprintf("m=audio %d RTP/AVP %d", mediaPort, payloadType),
		fmt.Sprintf("a=rtpmap:%d %s", payloadType, codec),
		"a=ptime:20",
		"a=sendrecv",
		"",
	}
	return strings.Join(lines, crlf)
}
