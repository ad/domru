package sip

import (
	"fmt"
	"strconv"
	"strings"
)

const crlf = "\r\n"

// RFC 3261 §7.3.3 compact SIP header forms -> canonical lowercase names.
var compactHeaderNames = map[string]string{
	"v": "via",
	"f": "from",
	"t": "to",
	"i": "call-id",
	"m": "contact",
	"l": "content-length",
	"c": "content-type",
	"s": "subject",
	"k": "supported",
	"e": "content-encoding",
}

// NormalizeHeaderName lowercases name and expands RFC 3261 compact forms.
func NormalizeHeaderName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if full, ok := compactHeaderNames[n]; ok {
		return full
	}
	return n
}

// HeaderLine stores one SIP header in arrival order with its verbatim raw line
// so multi-valued headers (Via, Record-Route) can be echoed identically.
type HeaderLine struct {
	Name string
	Raw  string
}

// Message represents a parsed SIP request or response preserving multi-valued
// header ordering and exact raw header text.
type Message struct {
	StartLine string
	Headers   []HeaderLine
	Body      string
}

// ParseMessage parses a raw SIP message string into a Message.
func ParseMessage(raw string) *Message {
	head := raw
	body := ""
	if idx := strings.Index(raw, "\r\n\r\n"); idx >= 0 {
		head = raw[:idx]
		body = raw[idx+4:]
	} else if idx := strings.Index(raw, "\n\n"); idx >= 0 {
		head = raw[:idx]
		body = raw[idx+2:]
	}

	head = strings.ReplaceAll(head, "\r\n", "\n")
	lines := strings.Split(head, "\n")
	startLine := ""
	if len(lines) > 0 {
		startLine = strings.TrimRight(lines[0], "\r")
	}

	var headers []HeaderLine
	for i := 1; i < len(lines); i++ {
		ln := strings.TrimRight(lines[i], "\r")
		colon := strings.IndexByte(ln, ':')
		if colon <= 0 {
			continue
		}
		name := NormalizeHeaderName(ln[:colon])
		headers = append(headers, HeaderLine{
			Name: name,
			Raw:  ln,
		})
	}

	return &Message{
		StartLine: startLine,
		Headers:   headers,
		Body:      body,
	}
}

// IsResponse reports whether the message is a SIP response ("SIP/2.0 ...").
func (m *Message) IsResponse() bool {
	return m != nil && strings.HasPrefix(m.StartLine, "SIP/2.0 ")
}

// StatusCode returns the numeric SIP response status code, or 0 for requests/invalid start lines.
func (m *Message) StatusCode() int {
	if !m.IsResponse() {
		return 0
	}
	parts := strings.SplitN(m.StartLine, " ", 3)
	if len(parts) < 2 {
		return 0
	}
	code, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0
	}
	return code
}

// Method returns the SIP request method (e.g. "INVITE", "REGISTER"), or "" for responses.
func (m *Message) Method() string {
	if m == nil || m.IsResponse() || m.StartLine == "" {
		return ""
	}
	parts := strings.SplitN(m.StartLine, " ", 2)
	return strings.TrimSpace(parts[0])
}

// RawLines returns all verbatim header lines matching name (case-insensitive and compact-aware).
func (m *Message) RawLines(name string) []string {
	if m == nil {
		return nil
	}
	nn := NormalizeHeaderName(name)
	var out []string
	for _, h := range m.Headers {
		if h.Name == nn {
			out = append(out, h.Raw)
		}
	}
	return out
}

// Values returns the trimmed value portions of all headers matching name.
func (m *Message) Values(name string) []string {
	if m == nil {
		return nil
	}
	nn := NormalizeHeaderName(name)
	var out []string
	for _, h := range m.Headers {
		if h.Name != nn {
			continue
		}
		if _, val, ok := strings.Cut(h.Raw, ":"); ok {
			out = append(out, strings.TrimSpace(val))
		}
	}
	return out
}

// First returns the trimmed value of the first header matching name, or "".
func (m *Message) First(name string) string {
	if m == nil {
		return ""
	}
	nn := NormalizeHeaderName(name)
	for _, h := range m.Headers {
		if h.Name != nn {
			continue
		}
		if _, val, ok := strings.Cut(h.Raw, ":"); ok {
			return strings.TrimSpace(val)
		}
	}
	return ""
}

// AddHeader appends a header line preserving multi-valued headers.
func (m *Message) AddHeader(name, value string) {
	m.Headers = append(m.Headers, HeaderLine{
		Name: NormalizeHeaderName(name),
		Raw:  fmt.Sprintf("%s: %s", name, value),
	})
}

// SetHeader replaces existing headers matching name, or appends if absent.
func (m *Message) SetHeader(name, value string) {
	nn := NormalizeHeaderName(name)
	line := HeaderLine{
		Name: nn,
		Raw:  fmt.Sprintf("%s: %s", name, value),
	}
	replaced := false
	out := m.Headers[:0]
	for _, h := range m.Headers {
		if h.Name == nn {
			if !replaced {
				out = append(out, line)
				replaced = true
			}
			continue
		}
		out = append(out, h)
	}
	if !replaced {
		out = append(out, line)
	}
	m.Headers = out
}

// Serialize encodes the SIP message using CRLF framing and ensures an accurate
// Content-Length header matching the byte length of Body.
func (m *Message) Serialize() string {
	var b strings.Builder
	b.WriteString(m.StartLine)
	b.WriteString(crlf)

	hasContentLength := false
	bodyLen := len(m.Body)
	for _, h := range m.Headers {
		if h.Name == "content-length" {
			if !hasContentLength {
				fmt.Fprintf(&b, "Content-Length: %d%s", bodyLen, crlf)
				hasContentLength = true
			}
			continue
		}
		b.WriteString(h.Raw)
		b.WriteString(crlf)
	}
	if !hasContentLength {
		fmt.Fprintf(&b, "Content-Length: %d%s", bodyLen, crlf)
	}
	b.WriteString(crlf)
	b.WriteString(m.Body)
	return b.String()
}

// Bytes returns the serialized UTF-8 wire representation of the SIP message.
func (m *Message) Bytes() []byte {
	return []byte(m.Serialize())
}
