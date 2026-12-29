package sip

import (
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// DigestChallenge holds parsed RFC 2617 Digest parameters from a
// WWW-Authenticate or Proxy-Authenticate header.
type DigestChallenge struct {
	Realm     string
	Nonce     string
	Qop       string
	Algorithm string
	Opaque    string
	Stale     bool
}

// MD5Hex returns the lowercase hexadecimal MD5 digest of s.
func MD5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// ParseChallenge parses a WWW-Authenticate or Proxy-Authenticate Digest header.
// Errors never include secret values (such as realm or credentials).
func ParseChallenge(header string) (*DigestChallenge, error) {
	trimmed := strings.TrimSpace(header)
	if trimmed == "" {
		return nil, errors.New("empty digest challenge header")
	}

	// Strip leading scheme ("Digest ").
	if len(trimmed) >= 6 && strings.EqualFold(trimmed[:6], "digest") {
		rest := trimmed[6:]
		if len(rest) == 0 || rest[0] == ' ' || rest[0] == '\t' {
			trimmed = strings.TrimSpace(rest)
		}
	}

	params := parseAuthParams(trimmed)
	ch := &DigestChallenge{
		Realm:     params["realm"],
		Nonce:     params["nonce"],
		Algorithm: params["algorithm"],
		Opaque:    params["opaque"],
		Stale:     strings.EqualFold(params["stale"], "true"),
	}

	if rawQop := params["qop"]; rawQop != "" {
		// Server may offer comma-separated options (e.g. "auth,auth-int").
		// Prefer "auth" if present; otherwise take the first non-empty option.
		for _, opt := range strings.Split(rawQop, ",") {
			opt = strings.TrimSpace(opt)
			if opt == "" {
				continue
			}
			if ch.Qop == "" {
				ch.Qop = opt
			}
			if strings.EqualFold(opt, "auth") {
				ch.Qop = "auth"
				break
			}
		}
	}

	if ch.Nonce == "" {
		return nil, errors.New("digest challenge missing nonce")
	}
	return ch, nil
}

func parseAuthParams(s string) map[string]string {
	out := make(map[string]string)
	i := 0
	n := len(s)
	for i < n {
		// Skip whitespace and commas.
		for i < n && (s[i] == ' ' || s[i] == '\t' || s[i] == ',') {
			i++
		}
		if i >= n {
			break
		}
		// Read key.
		kStart := i
		for i < n && s[i] != '=' && s[i] != ',' {
			i++
		}
		key := strings.ToLower(strings.TrimSpace(s[kStart:i]))
		if i >= n || s[i] != '=' {
			continue
		}
		i++ // skip '='
		for i < n && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		var val string
		if i < n && s[i] == '"' {
			i++ // skip opening quote
			var vb strings.Builder
			for i < n && s[i] != '"' {
				if s[i] == '\\' && i+1 < n {
					i++
				}
				vb.WriteByte(s[i])
				i++
			}
			if i < n && s[i] == '"' {
				i++
			}
			val = vb.String()
		} else {
			vStart := i
			for i < n && s[i] != ',' {
				i++
			}
			val = strings.TrimSpace(s[vStart:i])
		}
		if key != "" {
			out[key] = val
		}
	}
	return out
}

// DigestResponse computes the RFC 2617 MD5 digest response:
// MD5(HA1:nonce:[nc:cnonce:qop:]HA2).
func DigestResponse(user, password, realm, nonce, method, uri, qop, cnonce, nc string) string {
	ha1 := MD5Hex(user + ":" + realm + ":" + password)
	ha2 := MD5Hex(method + ":" + uri)
	if qop != "" {
		return MD5Hex(ha1 + ":" + nonce + ":" + nc + ":" + cnonce + ":" + qop + ":" + ha2)
	}
	return MD5Hex(ha1 + ":" + nonce + ":" + ha2)
}

// BuildAuthorization formats the SIP Authorization / Proxy-Authorization header value.
func BuildAuthorization(user, realm, nonce, uri, response, qop, cnonce, nc string) string {
	auth := fmt.Sprintf(
		`Digest username="%s", realm="%s", nonce="%s", uri="%s", response="%s", algorithm=MD5`,
		user, realm, nonce, uri, response,
	)
	if qop != "" {
		auth += fmt.Sprintf(`, qop=%s, nc=%s, cnonce="%s"`, qop, nc, cnonce)
	}
	return auth
}

// BuildRegisterAuthorization computes a Digest Authorization header for REGISTER
// supporting both qop="auth" (with random cnonce and nc=00000001) and legacy MD5.
func BuildRegisterAuthorization(user, password, realm, nonce, regURI, qop string) string {
	var cnonce, nc string
	if qop != "" {
		cnonce = randomHex(8)
		nc = "00000001"
	}
	resp := DigestResponse(user, password, realm, nonce, "REGISTER", regURI, qop, cnonce, nc)
	return BuildAuthorization(user, realm, nonce, regURI, resp, qop, cnonce, nc)
}

func randomHex(numBytes int) string {
	buf := make([]byte, numBytes)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}
