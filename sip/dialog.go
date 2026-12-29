package sip

import (
	"fmt"
	"strings"
)

// DefaultRegisterExpires matches reference register.py (30s short registration).
const DefaultRegisterExpires = 30

// PushParams carries the operator mobile app push parameters embedded in the
// REGISTER Contact header to trigger the push-aware forked INVITE flow.
type PushParams struct {
	FCMToken                string
	PushAppID               string
	FCMCallID               string
	IncludeContactTransport bool
}

// RegisterParams contains all fields required to serialize a SIP REGISTER request.
type RegisterParams struct {
	Login              string
	Realm              string
	LocalIP            string
	LocalPort          int
	CallID             string
	FromTag            string
	CSeq               int
	Contact            string
	Branch             string
	UserAgent          string
	Expires            int
	Authorization      string
	ProxyAuthorization string
	AcceptSDP          bool
}

// DialogState captures in-dialog routing state extracted from an INVITE so
// subsequent BYE requests honor remote Contact and Record-Route headers.
type DialogState struct {
	CallID string
	Local  string   // our side (INVITE To + our local tag) -> From in BYE
	Remote string   // remote side (INVITE From) -> To in BYE
	Target string   // remote Contact URI -> Request-URI in BYE
	Route  []string // Record-Route values -> Route headers in BYE
}

// BuildContact formats the REGISTER Contact header with operator push params,
// matching reference register.py:
// <sip:<login>@<host>:<port>[;transport=udp];app-id=<appID>;pn-type=google[;Call-Id:%20<callID>];pn-tok=<fcmToken>>
func BuildContact(login, host string, port int, push PushParams) string {
	transportParam := ""
	if push.IncludeContactTransport {
		transportParam = ";transport=udp"
	}
	callParam := ""
	if push.FCMCallID != "" {
		callParam = ";Call-Id:%20" + push.FCMCallID
	}
	return fmt.Sprintf(
		"<sip:%s@%s:%d%s;app-id=%s;pn-type=google%s;pn-tok=%s>",
		login, host, port, transportParam, push.PushAppID, callParam, push.FCMToken,
	)
}

// BuildRegister builds a SIP REGISTER request (with optional Digest Authorization).
func BuildRegister(p RegisterParams) string {
	expires := p.Expires
	if expires <= 0 {
		expires = DefaultRegisterExpires
	}
	lines := []string{
		fmt.Sprintf("REGISTER sip:%s SIP/2.0", p.Realm),
		fmt.Sprintf("Via: SIP/2.0/UDP %s:%d;branch=%s;rport", p.LocalIP, p.LocalPort, p.Branch),
		"Max-Forwards: 70",
		fmt.Sprintf("From: <sip:%s@%s>;tag=%s", p.Login, p.Realm, p.FromTag),
		fmt.Sprintf("To: <sip:%s@%s>", p.Login, p.Realm),
		fmt.Sprintf("Call-ID: %s", p.CallID),
		fmt.Sprintf("CSeq: %d REGISTER", p.CSeq),
		fmt.Sprintf("Contact: %s", p.Contact),
		fmt.Sprintf("Expires: %d", expires),
		"Supported: replaces, outbound, gruu, path",
	}
	if p.AcceptSDP {
		lines = append(lines, "Accept: application/sdp")
	}
	if p.UserAgent != "" {
		lines = append(lines, fmt.Sprintf("User-Agent: %s", p.UserAgent))
	}
	if p.Authorization != "" {
		lines = append(lines, fmt.Sprintf("Authorization: %s", p.Authorization))
	}
	if p.ProxyAuthorization != "" {
		lines = append(lines, fmt.Sprintf("Proxy-Authorization: %s", p.ProxyAuthorization))
	}
	lines = append(lines, "Content-Length: 0", "", "")
	return strings.Join(lines, crlf)
}

// BuildTrying builds a provisional "100 Trying" response to hold a forked INVITE.
func BuildTrying(invite *Message) string {
	return BuildSimpleResponse(invite, 100, "Trying", "")
}

// BuildSimpleResponse builds a bodyless SIP response echoing Via, From, To
// (adding localTag when non-empty and not yet present), Call-ID, and CSeq
// in arrival order. Used for 100 Trying, 200 OK (CANCEL/BYE/OPTIONS), and
// 487 Request Terminated.
func BuildSimpleResponse(req *Message, statusCode int, reasonPhrase, localTag string) string {
	lines := []string{fmt.Sprintf("SIP/2.0 %d %s", statusCode, reasonPhrase)}
	if req != nil {
		for _, h := range req.Headers {
			switch h.Name {
			case "via", "from", "to", "call-id", "cseq":
				raw := h.Raw
				if h.Name == "to" && localTag != "" && !hasTagParam(raw) {
					raw = raw + ";tag=" + localTag
				}
				lines = append(lines, raw)
			}
		}
	}
	lines = append(lines, "Content-Length: 0", "", "")
	return strings.Join(lines, crlf)
}

// BuildInviteOK builds a "200 OK" response to an INVITE echoing all Via,
// Record-Route, From, To (+ localTag), Call-ID, and CSeq headers verbatim in
// arrival order, plus Contact, User-Agent, Allow, and SDP body.
func BuildInviteOK(invite *Message, sdpBody, localTag, contact, userAgent string) string {
	lines := []string{"SIP/2.0 200 OK"}
	if invite != nil {
		for _, h := range invite.Headers {
			switch h.Name {
			case "via", "record-route", "from", "to", "call-id", "cseq":
				raw := h.Raw
				if h.Name == "to" && localTag != "" && !hasTagParam(raw) {
					raw = raw + ";tag=" + localTag
				}
				lines = append(lines, raw)
			}
		}
	}
	lines = append(lines,
		fmt.Sprintf("Contact: %s", contact),
		fmt.Sprintf("User-Agent: %s", userAgent),
		"Allow: INVITE, ACK, BYE, CANCEL, OPTIONS",
	)
	if sdpBody != "" {
		lines = append(lines, "Content-Type: application/sdp")
	}
	lines = append(lines,
		fmt.Sprintf("Content-Length: %d", len(sdpBody)),
		"",
		sdpBody,
	)
	return strings.Join(lines, crlf)
}

// ExtractDialog captures the in-dialog state from an incoming INVITE so we can
// send a properly routed in-dialog BYE later.
func ExtractDialog(invite *Message, localTag string) *DialogState {
	if invite == nil {
		return &DialogState{}
	}
	contact := invite.First("contact")
	target := extractURI(contact)
	return &DialogState{
		CallID: invite.First("call-id"),
		Local:  withToTag(invite.First("to"), localTag),
		Remote: invite.First("from"),
		Target: target,
		Route:  invite.Values("record-route"),
	}
}

// BuildBye builds an in-dialog BYE request addressing dialog.Target and
// emitting a Route header for every Record-Route recorded from the INVITE.
func BuildBye(dialog *DialogState, localIP string, localPort int, userAgent string, cseq int, branch string) string {
	lines := []string{
		fmt.Sprintf("BYE %s SIP/2.0", dialog.Target),
		fmt.Sprintf("Via: SIP/2.0/UDP %s:%d;branch=%s;rport", localIP, localPort, branch),
	}
	for _, rr := range dialog.Route {
		lines = append(lines, fmt.Sprintf("Route: %s", rr))
	}
	lines = append(lines,
		"Max-Forwards: 70",
		fmt.Sprintf("From: %s", dialog.Local),
		fmt.Sprintf("To: %s", dialog.Remote),
		fmt.Sprintf("Call-ID: %s", dialog.CallID),
		fmt.Sprintf("CSeq: %d BYE", cseq),
	)
	if userAgent != "" {
		lines = append(lines, fmt.Sprintf("User-Agent: %s", userAgent))
	}
	lines = append(lines, "Content-Length: 0", "", "")
	return strings.Join(lines, crlf)
}

func hasTagParam(s string) bool {
	return strings.Contains(strings.ToLower(s), ";tag=")
}

func withToTag(toVal, localTag string) string {
	if localTag == "" || hasTagParam(toVal) {
		return toVal
	}
	return toVal + ";tag=" + localTag
}

func extractURI(contact string) string {
	start := strings.IndexByte(contact, '<')
	if start >= 0 {
		if end := strings.IndexByte(contact[start+1:], '>'); end >= 0 {
			return contact[start+1 : start+1+end]
		}
	}
	return strings.TrimSpace(contact)
}
