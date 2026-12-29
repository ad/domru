package proptech

import (
	"net/http"
	"regexp"
	"strings"
)

// Redacted is the replacement string used when masking secrets and PII.
const Redacted = "***"

// SensitiveKeys is the exact set of normalized sensitive keys from _logging.py.
// Keys are compared case-insensitively and dash-insensitively (e.g. "User-Agent"
// matches "user_agent", "Authorization" matches "authorization").
var SensitiveKeys = map[string]struct{}{
	"access_token":      {},
	"refresh_token":     {},
	"accesstoken":       {},
	"refreshtoken":      {},
	"password":          {},
	"go2rtc_password":   {},
	"go2rtc_username":   {},
	"user_agent":        {},
	"authorization":     {},
	"sms":               {},
	"confirm1":          {},
	"confirm2":          {},
	"hash1":             {},
	"hash2":             {},
	"fcm_credentials":   {},
	"pushtoken":         {},
	"realm":             {},
	"link":              {},
	"sharedlinkmessage": {},
}

var authPathIDPattern = regexp.MustCompile(`(?i)(/auth/v\d+/[a-z]+/)[^/?#]+`)

func normalizeSensitiveKey(name string) string {
	return strings.ReplaceAll(strings.ToLower(name), "-", "_")
}

// IsSensitiveKey reports whether name matches SensitiveKeys case- and dash-insensitively.
func IsSensitiveKey(name string) bool {
	_, ok := SensitiveKeys[normalizeSensitiveKey(name)]
	return ok
}

// RedactMap returns a deep copy of m with all sensitive key values replaced by Redacted.
// The input map is never mutated.
func RedactMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		if IsSensitiveKey(k) {
			out[k] = Redacted
			continue
		}
		out[k] = redactValue(v)
	}
	return out
}

func redactValue(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		return RedactMap(tv)
	case []any:
		out := make([]any, len(tv))
		for i, item := range tv {
			out[i] = redactValue(item)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(tv))
		for i, item := range tv {
			out[i] = RedactMap(item)
		}
		return out
	default:
		return v
	}
}

// RedactHeaders returns a cloned http.Header with sensitive header values replaced by Redacted.
func RedactHeaders(h http.Header) http.Header {
	if h == nil {
		return nil
	}
	out := make(http.Header, len(h))
	for k, vals := range h {
		if IsSensitiveKey(k) || strings.EqualFold(k, "Bearer") {
			out[k] = []string{Redacted}
			continue
		}
		cp := make([]string, len(vals))
		copy(cp, vals)
		out[k] = cp
	}
	return out
}

// IsAuthPath reports whether urlOrPath belongs to an authentication flow whose
// request/response bodies and path identifiers must never be logged.
func IsAuthPath(urlOrPath string) bool {
	return strings.Contains(urlOrPath, "/auth/")
}

// RedactPath masks the login identifier segment in /auth/v*/*/{login} paths.
// Non-auth paths are returned unchanged.
func RedactPath(urlOrPath string) string {
	if !IsAuthPath(urlOrPath) {
		return urlOrPath
	}
	return authPathIDPattern.ReplaceAllString(urlOrPath, "${1}"+Redacted)
}

// RedactRequestID sanitizes a ServicePipe correlation ID to safe ASCII characters
// and masks the middle when longer than 8 characters (keeping 4 prefix + 4 suffix),
// or returns Redacted for shorter non-empty IDs and "" for empty/invalid inputs.
func RedactRequestID(raw string) string {
	stripped := strings.TrimSpace(raw)
	if stripped == "" {
		return ""
	}
	if stripped == Redacted {
		return Redacted
	}
	var b strings.Builder
	b.Grow(len(stripped))
	for i := 0; i < len(stripped); i++ {
		c := stripped[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == ':' || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
		}
	}
	cleaned := b.String()
	if cleaned == "" {
		return ""
	}
	if len(cleaned) > 8 {
		return cleaned[:4] + "..." + cleaned[len(cleaned)-4:]
	}
	return Redacted
}
