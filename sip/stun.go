package sip

import (
	"crypto/rand"
	"encoding/binary"
	"net"
)

const (
	stunMagicCookie     uint32 = 0x2112A442
	stunBindingRequest  uint16 = 0x0001
	stunBindingResponse uint16 = 0x0101
	stunAttrMapped      uint16 = 0x0001
	stunAttrXORMapped   uint16 = 0x0020
	stunHeaderLen              = 20
)

// NewSTUNTransactionID returns a random 12-byte RFC 5389 transaction ID.
func NewSTUNTransactionID() [12]byte {
	var tx [12]byte
	_, _ = rand.Read(tx[:])
	return tx
}

// BuildSTUNBindingRequest constructs a 20-byte RFC 5389 STUN Binding Request.
// If txID is all zeros, a random transaction ID is generated.
func BuildSTUNBindingRequest(txID [12]byte) []byte {
	allZero := true
	for _, b := range txID {
		if b != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		txID = NewSTUNTransactionID()
	}
	pkt := make([]byte, stunHeaderLen)
	binary.BigEndian.PutUint16(pkt[0:2], stunBindingRequest)
	binary.BigEndian.PutUint16(pkt[2:4], 0)
	binary.BigEndian.PutUint32(pkt[4:8], stunMagicCookie)
	copy(pkt[8:20], txID[:])
	return pkt
}

// IsSTUNPacket reports whether data looks like a STUN message (first two bits
// are 00 and RFC 5389 magic cookie is present at bytes 4..8).
func IsSTUNPacket(data []byte) bool {
	if len(data) < stunHeaderLen {
		return false
	}
	if data[0]&0xC0 != 0 {
		return false
	}
	return binary.BigEndian.Uint32(data[4:8]) == stunMagicCookie
}

// ParseSTUNBindingResponse parses an RFC 5389 STUN Binding Response and extracts
// the IPv4 address and port from XOR-MAPPED-ADDRESS (0x0020) or legacy
// MAPPED-ADDRESS (0x0001).
func ParseSTUNBindingResponse(data []byte) (string, int, bool) {
	if len(data) < stunHeaderLen {
		return "", 0, false
	}
	msgLen := int(binary.BigEndian.Uint16(data[2:4]))
	end := stunHeaderLen + msgLen
	if end > len(data) || msgLen == 0 {
		end = len(data)
	}

	var fallbackIP string
	var fallbackPort int
	hasFallback := false

	i := stunHeaderLen
	for i+4 <= end {
		atype := binary.BigEndian.Uint16(data[i : i+2])
		alen := int(binary.BigEndian.Uint16(data[i+2 : i+4]))
		i += 4
		if i+alen > len(data) {
			break
		}
		val := data[i : i+alen]
		pad := (4 - (alen % 4)) % 4
		i += alen + pad

		if (atype == stunAttrXORMapped || atype == stunAttrMapped) && len(val) >= 8 {
			// Byte 1 is address family: 0x01 = IPv4.
			if val[1] != 0x01 {
				continue
			}
			rawPort := binary.BigEndian.Uint16(val[2:4])
			rawAddr := binary.BigEndian.Uint32(val[4:8])
			if atype == stunAttrXORMapped {
				port := int(rawPort ^ uint16(stunMagicCookie>>16))
				addr := rawAddr ^ stunMagicCookie
				ip := net.IPv4(byte(addr>>24), byte(addr>>16), byte(addr>>8), byte(addr)).String()
				return ip, port, true
			}
			// Remember legacy MAPPED-ADDRESS in case XOR-MAPPED-ADDRESS follows.
			fallbackPort = int(rawPort)
			fallbackIP = net.IPv4(byte(rawAddr>>24), byte(rawAddr>>16), byte(rawAddr>>8), byte(rawAddr)).String()
			hasFallback = true
		}
	}
	if hasFallback {
		return fallbackIP, fallbackPort, true
	}
	return "", 0, false
}
