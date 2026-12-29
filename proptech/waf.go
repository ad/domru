package proptech

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// MaxBlockBodyBytes caps how many bytes are inspected for ServicePipe WAF pages
// and operator JSON error bodies (64 KiB).
const MaxBlockBodyBytes = 65536

// Linear-time RE2 patterns matching both ServicePipe WAF HTML shapes (http.py).
var (
	spShape1Re        = regexp.MustCompile(`(?i)<p\b[^<>]*\bid\s*=\s*["']REQUEST-ID["']`)
	spPTagRe          = regexp.MustCompile(`(?i)<p\b[^<>]*>`)
	spRequestIDAttrRe = regexp.MustCompile(`(?i)\bid\s*=\s*["']REQUEST-ID["']`)
	spShape1IDTextRe  = regexp.MustCompile(`(?i)^\s*(?:ID:\s*)?([^<\r\n]+)`)

	spShape2InfoRe     = regexp.MustCompile(`(?i)\bid\s*=\s*["']info["']`)
	spShape2DatetimeRe = regexp.MustCompile(`(?i)\bdatetime\s*:`)
	spShape2IPRe       = regexp.MustCompile(`(?i)\bip\s*:`)
	spShape2IDRe       = regexp.MustCompile(`(?i)(?:<br\s*/?>|\n)[ \t]*id:\s*([^\s<]+)`)
)

// ServicePipeBlockError is returned when a request is intercepted by ServicePipe WAF.
// Its Error() output never includes URLs, headers, client IPs, timestamps, or HTML.
type ServicePipeBlockError struct {
	Status    int
	RequestID string
}

// NewServicePipeBlockError creates a ServicePipeBlockError with a redacted request ID.
func NewServicePipeBlockError(status int, rawRequestID string) *ServicePipeBlockError {
	return &ServicePipeBlockError{
		Status:    status,
		RequestID: RedactRequestID(rawRequestID),
	}
}

func (e *ServicePipeBlockError) Error() string {
	if e == nil {
		return "ServicePipe WAF block"
	}
	if e.RequestID != "" {
		return fmt.Sprintf("ServicePipe WAF block (status=%d, request_id=%s)", e.Status, e.RequestID)
	}
	return fmt.Sprintf("ServicePipe WAF block (status=%d)", e.Status)
}

// IsServicePipeBlock reports whether err (or any wrapped error in its chain)
// is a *ServicePipeBlockError.
func IsServicePipeBlock(err error) bool {
	var target *ServicePipeBlockError
	return errors.As(err, &target)
}

func shape1RequestID(body string) string {
	locs := spPTagRe.FindAllStringIndex(body, -1)
	for _, loc := range locs {
		tag := body[loc[0]:loc[1]]
		if !spRequestIDAttrRe.MatchString(tag) {
			continue
		}
		rest := body[loc[1]:]
		if m := spShape1IDTextRe.FindStringSubmatch(rest); len(m) > 1 {
			if id := strings.TrimSpace(m[1]); id != "" {
				return id
			}
		}
	}
	return ""
}

// DetectServicePipe inspects a bounded HTML body (<= 64 KiB) for known ServicePipe
// WAF signatures in guaranteed linear time.
func DetectServicePipe(status int, spCRID string, body string) (bool, string) {
	if len(body) > MaxBlockBodyBytes {
		body = body[:MaxBlockBodyBytes]
	}
	if body != "" && spShape1Re.MatchString(body) {
		rawID := shape1RequestID(body)
		if rawID == "" {
			rawID = spCRID
		}
		return true, rawID
	}

	if body != "" &&
		spShape2InfoRe.MatchString(body) &&
		spShape2DatetimeRe.MatchString(body) &&
		spShape2IPRe.MatchString(body) {
		rawID := ""
		if m := spShape2IDRe.FindStringSubmatch(body); len(m) > 1 {
			rawID = strings.TrimSpace(m[1])
		}
		if rawID == "" {
			rawID = spCRID
		}
		return true, rawID
	}

	if status == 403 && body != "" && strings.Contains(strings.ToLower(body), "if you are not a bot") {
		return true, spCRID
	}

	return false, ""
}

func shouldInspectForServicePipe(status int, contentType string, spCRID string) bool {
	mimeType := parseMimeType(contentType)
	if status >= 200 && status < 300 {
		return mimeType == "text/html"
	}
	return strings.Contains(mimeType, "html") || (mimeType == "" && spCRID != "")
}

func parseMimeType(contentType string) string {
	mime := contentType
	if idx := strings.IndexByte(mime, ';'); idx >= 0 {
		mime = mime[:idx]
	}
	return strings.ToLower(strings.TrimSpace(mime))
}

// readBounded reads up to limit bytes from r. When allowPartial is true, any bytes
// already read before an error are returned alongside nil error so truncated WAF
// responses (e.g. abrupt close before Content-Length) are still detected.
func readBounded(r io.Reader, limit int, allowPartial bool) ([]byte, error) {
	if limit <= 0 {
		return nil, nil
	}
	buf := make([]byte, 0, min(limit, 8192))
	tmp := make([]byte, 4096)
	for len(buf) < limit {
		need := limit - len(buf)
		if need > len(tmp) {
			need = len(tmp)
		}
		n, err := r.Read(tmp[:need])
		if n > 0 {
			buf = append(buf, tmp[:n]...)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return buf, nil
			}
			if allowPartial && len(buf) > 0 {
				return buf, nil
			}
			return buf, err
		}
	}
	return buf, nil
}
