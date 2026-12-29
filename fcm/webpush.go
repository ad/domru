package fcm

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	defaultWebPushRecordSize = 4096
	aesGCMTagSize            = 16
	p256UncompressedSize     = 65
	webPushSaltSize          = 16
	webPushAuthSecretSize    = 16
)

var (
	ErrInvalidPushHeader  = errors.New("fcm: invalid web push header")
	ErrInvalidPushKey     = errors.New("fcm: invalid web push key")
	ErrInvalidPushPayload = errors.New("fcm: invalid web push payload")
	ErrDecryptFailed      = errors.New("fcm: web push decryption failed")
)

// b64Pad pads a base64url string with '=' to a multiple of 4, matching
// _b64_pad in fcm.py.
func b64Pad(value string) string {
	rem := len(value) % 4
	if rem == 0 {
		return value
	}
	return value + strings.Repeat("=", 4-rem)
}

// NormalizePushHeader reduces a semicolon-separated Web Push header
// (`crypto-key` or `encryption`) to a single `label=<padded-b64url>` segment,
// matching `_normalize_push_header` in reference `fcm.py`.
//
// In production, Dom.ru/Elektronny Gorod VAPID-signed pushes arrive with:
//   - `crypto-key: dh=<87 chars>; p256ecdsa=<87 chars>` (unpadded `dh`)
//   - `encryption: salt=<24 chars>`
func NormalizePushHeader(header, label string) string {
	for _, segment := range strings.Split(header, ";") {
		seg := strings.TrimSpace(segment)
		idx := strings.IndexByte(seg, '=')
		if idx >= 0 {
			name := seg[:idx]
			payload := seg[idx+1:]
			if name == label {
				return label + "=" + b64Pad(strings.TrimSpace(payload))
			}
		}
	}
	bare := strings.TrimSpace(header)
	if bare == "" || strings.Contains(strings.TrimRight(bare, "="), "=") {
		return header
	}
	return label + "=" + b64Pad(bare)
}

// extractPushParam extracts and base64url-decodes the parameter named label
// from a Web Push header after normalizing it with NormalizePushHeader.
func extractPushParam(header, label string) ([]byte, error) {
	norm := NormalizePushHeader(header, label)
	prefix := label + "="
	if !strings.HasPrefix(norm, prefix) {
		return nil, fmt.Errorf("%w: missing %s parameter", ErrInvalidPushHeader, label)
	}
	val := strings.TrimSpace(norm[len(prefix):])
	if val == "" {
		return nil, fmt.Errorf("%w: empty %s parameter", ErrInvalidPushHeader, label)
	}
	decoded, err := decodeBase64URLFlexible(val)
	if err != nil {
		return nil, fmt.Errorf("%w: %s decode failed", ErrInvalidPushHeader, label)
	}
	return decoded, nil
}

func extractRecordSizeParam(encryptionHeader string) int {
	for _, segment := range strings.Split(encryptionHeader, ";") {
		seg := strings.TrimSpace(segment)
		idx := strings.IndexByte(seg, '=')
		if idx >= 0 && strings.TrimSpace(seg[:idx]) == "rs" {
			if rs, err := strconv.Atoi(strings.TrimSpace(seg[idx+1:])); err == nil && rs >= 2 {
				return rs
			}
		}
	}
	return defaultWebPushRecordSize
}

func decodeBase64URLFlexible(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	// Accept URL-safe or standard base64 with or without padding.
	s = strings.ReplaceAll(s, "+", "-")
	s = strings.ReplaceAll(s, "/", "_")
	s = strings.TrimRight(s, "=")
	return base64.RawURLEncoding.DecodeString(s)
}

func parseP256PrivateKey(privKeyRaw []byte) (*ecdh.PrivateKey, error) {
	if len(privKeyRaw) == 32 {
		k, err := ecdh.P256().NewPrivateKey(privKeyRaw)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid raw private key", ErrInvalidPushKey)
		}
		return k, nil
	}
	// Also tolerate PKCS8 DER private keys (e.g. imported from firebase-messaging).
	parsed, err := x509.ParsePKCS8PrivateKey(privKeyRaw)
	if err != nil {
		return nil, fmt.Errorf("%w: unsupported private key format", ErrInvalidPushKey)
	}
	ecKey, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%w: not an ECDSA key", ErrInvalidPushKey)
	}
	k, err := ecKey.ECDH()
	if err != nil || k.Curve() != ecdh.P256() {
		return nil, fmt.Errorf("%w: not a P-256 key", ErrInvalidPushKey)
	}
	return k, nil
}

// hkdfExtract computes HKDF-Extract(salt, ikm) with HMAC-SHA256 (RFC 5869 §2.2).
func hkdfExtract(salt, ikm []byte) []byte {
	if len(salt) == 0 {
		salt = make([]byte, sha256.Size)
	}
	mac := hmac.New(sha256.New, salt)
	mac.Write(ikm)
	return mac.Sum(nil)
}

// hkdfExpand computes HKDF-Expand(prk, info, length) with HMAC-SHA256 (RFC 5869 §2.3).
func hkdfExpand(prk, info []byte, length int) []byte {
	out := make([]byte, 0, length)
	var prev []byte
	for counter := byte(1); len(out) < length; counter++ {
		mac := hmac.New(sha256.New, prk)
		mac.Write(prev)
		mac.Write(info)
		mac.Write([]byte{counter})
		prev = mac.Sum(nil)
		need := length - len(out)
		if need > len(prev) {
			need = len(prev)
		}
		out = append(out, prev[:need]...)
	}
	return out
}

func xorNonce(baseNonce []byte, seq uint64) []byte {
	nonce := make([]byte, 12)
	copy(nonce, baseNonce)
	var seqBuf [8]byte
	binary.BigEndian.PutUint64(seqBuf[:], seq)
	for i := 0; i < 8; i++ {
		nonce[4+i] ^= seqBuf[i]
	}
	return nonce
}

// DecryptWebPush decrypts a Web Push message using RFC 8291.
//
// It supports both:
//   - `aesgcm` (RFC 8291 draft-03 / Google FCM MTalk, when cryptoKeyHeader or
//     encryptionHeader is non-empty), normalizing VAPID multi-parameter headers
//     such as `dh=<87>; p256ecdsa=<87>` and `salt=<24>`.
//   - `aes128gcm` (RFC 8291 final, inline header `salt(16) + rs(4) + idlen(1) + dh(65)`,
//     when both headers are empty).
func DecryptWebPush(rawData []byte, cryptoKeyHeader, encryptionHeader string, privKeyRaw, authSecret []byte) ([]byte, error) {
	if len(rawData) == 0 {
		return nil, ErrInvalidPushPayload
	}
	if len(authSecret) != webPushAuthSecretSize {
		return nil, fmt.Errorf("%w: invalid auth secret length", ErrInvalidPushKey)
	}
	privKey, err := parseP256PrivateKey(privKeyRaw)
	if err != nil {
		return nil, err
	}

	if strings.TrimSpace(cryptoKeyHeader) != "" || strings.TrimSpace(encryptionHeader) != "" {
		return decryptWebPushAESGCM(rawData, cryptoKeyHeader, encryptionHeader, privKey, authSecret)
	}
	return decryptWebPushAES128GCM(rawData, privKey, authSecret)
}

func decryptWebPushAESGCM(rawData []byte, cryptoKeyHeader, encryptionHeader string, privKey *ecdh.PrivateKey, authSecret []byte) ([]byte, error) {
	serverPubBytes, err := extractPushParam(cryptoKeyHeader, "dh")
	if err != nil {
		return nil, err
	}
	if len(serverPubBytes) != p256UncompressedSize {
		return nil, fmt.Errorf("%w: invalid server public key length", ErrInvalidPushKey)
	}
	salt, err := extractPushParam(encryptionHeader, "salt")
	if err != nil {
		return nil, err
	}
	if len(salt) != webPushSaltSize {
		return nil, fmt.Errorf("%w: invalid salt length", ErrInvalidPushHeader)
	}

	serverPub, err := ecdh.P256().NewPublicKey(serverPubBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid server EC point", ErrInvalidPushKey)
	}
	sharedSecret, err := privKey.ECDH(serverPub)
	if err != nil {
		return nil, fmt.Errorf("%w: ecdh failed", ErrDecryptFailed)
	}

	clientPubBytes := privKey.PublicKey().Bytes()

	// RFC 8291 draft-03 / http_ece aesgcm key schedule.
	prkKey := hkdfExtract(authSecret, sharedSecret)
	ikm := hkdfExpand(prkKey, []byte("Content-Encoding: auth\x00"), 32)

	ctxBuf := make([]byte, 0, 6+2+len(clientPubBytes)+2+len(serverPubBytes))
	ctxBuf = append(ctxBuf, []byte("P-256\x00")...)
	ctxBuf = binary.BigEndian.AppendUint16(ctxBuf, uint16(len(clientPubBytes)))
	ctxBuf = append(ctxBuf, clientPubBytes...)
	ctxBuf = binary.BigEndian.AppendUint16(ctxBuf, uint16(len(serverPubBytes)))
	ctxBuf = append(ctxBuf, serverPubBytes...)

	prk := hkdfExtract(salt, ikm)

	cekInfo := append([]byte("Content-Encoding: aesgcm\x00"), ctxBuf...)
	cek := hkdfExpand(prk, cekInfo, 16)

	nonceInfo := append([]byte("Content-Encoding: nonce\x00"), ctxBuf...)
	baseNonce := hkdfExpand(prk, nonceInfo, 12)

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, ErrDecryptFailed
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, ErrDecryptFailed
	}

	rs := extractRecordSizeParam(encryptionHeader)
	chunkSize := rs + aesGCMTagSize

	var plaintext []byte
	for seq := uint64(0); len(rawData) > 0; seq++ {
		end := len(rawData)
		if end > chunkSize {
			end = chunkSize
		}
		chunk := rawData[:end]
		rawData = rawData[end:]

		if len(chunk) < 2+aesGCMTagSize {
			return nil, ErrInvalidPushPayload
		}
		nonce := xorNonce(baseNonce, seq)
		dec, err := gcm.Open(nil, nonce, chunk, nil)
		if err != nil {
			return nil, ErrDecryptFailed
		}
		if len(dec) < 2 {
			return nil, ErrInvalidPushPayload
		}
		padLen := int(binary.BigEndian.Uint16(dec[:2]))
		if 2+padLen > len(dec) {
			return nil, ErrInvalidPushPayload
		}
		for i := 0; i < padLen; i++ {
			if dec[2+i] != 0 {
				return nil, ErrInvalidPushPayload
			}
		}
		plaintext = append(plaintext, dec[2+padLen:]...)
	}
	return plaintext, nil
}

func decryptWebPushAES128GCM(rawData []byte, privKey *ecdh.PrivateKey, authSecret []byte) ([]byte, error) {
	// RFC 8188 header: salt(16) || rs(4) || idlen(1) || keyid(idlen)
	if len(rawData) < 21 {
		return nil, ErrInvalidPushPayload
	}
	salt := rawData[:16]
	rs := int(binary.BigEndian.Uint32(rawData[16:20]))
	idLen := int(rawData[20])
	if rs < 18 || idLen != p256UncompressedSize || len(rawData) < 21+idLen+1+aesGCMTagSize {
		return nil, ErrInvalidPushPayload
	}
	serverPubBytes := rawData[21 : 21+idLen]
	ciphertext := rawData[21+idLen:]

	serverPub, err := ecdh.P256().NewPublicKey(serverPubBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid server EC point", ErrInvalidPushKey)
	}
	sharedSecret, err := privKey.ECDH(serverPub)
	if err != nil {
		return nil, fmt.Errorf("%w: ecdh failed", ErrDecryptFailed)
	}

	clientPubBytes := privKey.PublicKey().Bytes()

	// RFC 8291 §3.3 & §3.4 key schedule.
	prkKey := hkdfExtract(authSecret, sharedSecret)
	keyInfo := make([]byte, 0, len("WebPush: info\x00")+len(clientPubBytes)+len(serverPubBytes))
	keyInfo = append(keyInfo, []byte("WebPush: info\x00")...)
	keyInfo = append(keyInfo, clientPubBytes...)
	keyInfo = append(keyInfo, serverPubBytes...)
	ikm := hkdfExpand(prkKey, keyInfo, 32)

	prk := hkdfExtract(salt, ikm)
	cek := hkdfExpand(prk, []byte("Content-Encoding: aes128gcm\x00"), 16)
	baseNonce := hkdfExpand(prk, []byte("Content-Encoding: nonce\x00"), 12)

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, ErrDecryptFailed
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, ErrDecryptFailed
	}

	var plaintext []byte
	for seq := uint64(0); len(ciphertext) > 0; seq++ {
		end := len(ciphertext)
		if end > rs {
			end = rs
		}
		chunk := ciphertext[:end]
		ciphertext = ciphertext[end:]
		isLast := len(ciphertext) == 0

		if len(chunk) < 1+aesGCMTagSize {
			return nil, ErrInvalidPushPayload
		}
		nonce := xorNonce(baseNonce, seq)
		dec, err := gcm.Open(nil, nonce, chunk, nil)
		if err != nil {
			return nil, ErrDecryptFailed
		}
		// Strip trailing 0x00 padding and validate delimiter byte (0x02 final, 0x01 intermediate).
		idx := len(dec) - 1
		for idx >= 0 && dec[idx] == 0x00 {
			idx--
		}
		if idx < 0 {
			return nil, ErrInvalidPushPayload
		}
		expectedDelim := byte(0x01)
		if isLast {
			expectedDelim = 0x02
		}
		if dec[idx] != expectedDelim {
			return nil, ErrInvalidPushPayload
		}
		plaintext = append(plaintext, dec[:idx]...)
	}
	return plaintext, nil
}

// EncryptWebPushAESGCM encrypts plaintext using RFC 8291 draft-03 (`aesgcm`),
// returning the ciphertext, server uncompressed public key (65 bytes), and
// 16-byte salt. Used primarily for unit testing and loopback mock servers.
func EncryptWebPushAESGCM(plaintext, clientPubRaw, authSecret []byte, serverPriv *ecdh.PrivateKey, salt []byte) (ciphertext, serverPubRaw, usedSalt []byte, err error) {
	if len(authSecret) != webPushAuthSecretSize {
		return nil, nil, nil, ErrInvalidPushKey
	}
	clientPub, err := ecdh.P256().NewPublicKey(clientPubRaw)
	if err != nil {
		return nil, nil, nil, err
	}
	if serverPriv == nil {
		serverPriv, err = ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	if len(salt) == 0 {
		salt = make([]byte, webPushSaltSize)
		if _, err := rand.Read(salt); err != nil {
			return nil, nil, nil, err
		}
	} else if len(salt) != webPushSaltSize {
		return nil, nil, nil, ErrInvalidPushHeader
	}

	sharedSecret, err := serverPriv.ECDH(clientPub)
	if err != nil {
		return nil, nil, nil, err
	}
	serverPubRaw = serverPriv.PublicKey().Bytes()

	prkKey := hkdfExtract(authSecret, sharedSecret)
	ikm := hkdfExpand(prkKey, []byte("Content-Encoding: auth\x00"), 32)

	ctxBuf := make([]byte, 0, 6+2+len(clientPubRaw)+2+len(serverPubRaw))
	ctxBuf = append(ctxBuf, []byte("P-256\x00")...)
	ctxBuf = binary.BigEndian.AppendUint16(ctxBuf, uint16(len(clientPubRaw)))
	ctxBuf = append(ctxBuf, clientPubRaw...)
	ctxBuf = binary.BigEndian.AppendUint16(ctxBuf, uint16(len(serverPubRaw)))
	ctxBuf = append(ctxBuf, serverPubRaw...)

	prk := hkdfExtract(salt, ikm)
	cek := hkdfExpand(prk, append([]byte("Content-Encoding: aesgcm\x00"), ctxBuf...), 16)
	baseNonce := hkdfExpand(prk, append([]byte("Content-Encoding: nonce\x00"), ctxBuf...), 12)

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, nil, nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, nil, err
	}

	maxDataPerRecord := defaultWebPushRecordSize - 2
	var out []byte
	remaining := plaintext
	for seq := uint64(0); ; seq++ {
		take := len(remaining)
		if take > maxDataPerRecord {
			take = maxDataPerRecord
		}
		record := make([]byte, 2+take)
		// 0 bytes padding (big-endian uint16 = 0)
		copy(record[2:], remaining[:take])
		remaining = remaining[take:]

		nonce := xorNonce(baseNonce, seq)
		out = append(out, gcm.Seal(nil, nonce, record, nil)...)
		if len(remaining) == 0 {
			break
		}
	}
	return out, serverPubRaw, salt, nil
}

// EncryptWebPushAES128GCM encrypts plaintext using RFC 8291 final (`aes128gcm`),
// returning the full framed payload including the inline 86-byte header.
func EncryptWebPushAES128GCM(plaintext, clientPubRaw, authSecret []byte, serverPriv *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	if len(authSecret) != webPushAuthSecretSize {
		return nil, ErrInvalidPushKey
	}
	clientPub, err := ecdh.P256().NewPublicKey(clientPubRaw)
	if err != nil {
		return nil, err
	}
	if serverPriv == nil {
		serverPriv, err = ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
	}
	if len(salt) == 0 {
		salt = make([]byte, webPushSaltSize)
		if _, err := rand.Read(salt); err != nil {
			return nil, err
		}
	} else if len(salt) != webPushSaltSize {
		return nil, ErrInvalidPushHeader
	}

	sharedSecret, err := serverPriv.ECDH(clientPub)
	if err != nil {
		return nil, err
	}
	serverPubRaw := serverPriv.PublicKey().Bytes()

	prkKey := hkdfExtract(authSecret, sharedSecret)
	keyInfo := make([]byte, 0, len("WebPush: info\x00")+len(clientPubRaw)+len(serverPubRaw))
	keyInfo = append(keyInfo, []byte("WebPush: info\x00")...)
	keyInfo = append(keyInfo, clientPubRaw...)
	keyInfo = append(keyInfo, serverPubRaw...)
	ikm := hkdfExpand(prkKey, keyInfo, 32)

	prk := hkdfExtract(salt, ikm)
	cek := hkdfExpand(prk, []byte("Content-Encoding: aes128gcm\x00"), 16)
	baseNonce := hkdfExpand(prk, []byte("Content-Encoding: nonce\x00"), 12)

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	rs := uint32(defaultWebPushRecordSize)
	out := make([]byte, 0, 21+len(serverPubRaw)+len(plaintext)+aesGCMTagSize+1)
	out = append(out, salt...)
	out = binary.BigEndian.AppendUint32(out, rs)
	out = append(out, byte(len(serverPubRaw)))
	out = append(out, serverPubRaw...)

	maxDataPerRecord := int(rs) - aesGCMTagSize - 1
	remaining := plaintext
	for seq := uint64(0); ; seq++ {
		take := len(remaining)
		if take > maxDataPerRecord {
			take = maxDataPerRecord
		}
		isLast := take == len(remaining)
		record := make([]byte, take+1)
		copy(record, remaining[:take])
		if isLast {
			record[take] = 0x02
		} else {
			record[take] = 0x01
		}
		remaining = remaining[take:]

		nonce := xorNonce(baseNonce, seq)
		out = append(out, gcm.Seal(nil, nonce, record, nil)...)
		if isLast {
			break
		}
	}
	return out, nil
}
