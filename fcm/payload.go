package fcm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// DoorbellEvent represents a decoded intercom call notification received via FCM.
type DoorbellEvent struct {
	AccountID       string    `json:"account_id"`
	EventType       string    `json:"event_type"` // "ring" or "ended"
	PushType        string    `json:"push_type"`
	PlaceID         string    `json:"place_id"`
	AccessControlID string    `json:"access_control_id"`
	GateName        string    `json:"gate_name,omitempty"`
	Apartment       string    `json:"apartment,omitempty"`
	CallID          string    `json:"call_id,omitempty"`
	AllowOpen       bool      `json:"allow_open,omitempty"`
	CallStarted     string    `json:"call_started,omitempty"`
	CallInvalidated string    `json:"call_invalidated,omitempty"`
	Reason          string    `json:"reason,omitempty"`
	ReceivedAt      time.Time `json:"received_at"`
}

var pushTypeEventMap = map[string]string{
	"CALL_INCOMING":            "ring",
	"CALL_END_ANSWERED_MOBILE": "ended",
}

// ParseNotification parses a decrypted FCM JSON payload and/or MCS app_data map
// into a DoorbellEvent. Unknown push types return (nil, false).
func ParseNotification(accountID string, rawJSON []byte, appData map[string]string) (*DoorbellEvent, bool) {
	fields := make(map[string]any)

	// 1. Seed with appData entries (excluding Web Push transport headers).
	for k, v := range appData {
		switch strings.ToLower(k) {
		case "crypto-key", "encryption", "content-encoding":
			continue
		}
		fields[k] = v
	}

	// If appData["data"] itself is a JSON object string, expand it.
	if rawAppData, ok := appData["data"]; ok {
		mergeJSONStringObject(fields, rawAppData)
	}

	// 2. Parse rawJSON if present (top-level and nested "data" object or JSON string).
	if trimmed := bytes.TrimSpace(rawJSON); len(trimmed) > 0 {
		var root map[string]any
		if err := json.Unmarshal(trimmed, &root); err == nil && root != nil {
			for k, v := range root {
				if k != "data" {
					fields[k] = v
				}
			}
			if dataVal, ok := root["data"]; ok && dataVal != nil {
				switch d := dataVal.(type) {
				case map[string]any:
					for k, v := range d {
						fields[k] = v
					}
				case string:
					mergeJSONStringObject(fields, d)
				}
			}
		}
	}

	pushType := firstString(fields, "PushType", "pushType", "eventType", "google.c.a.m_l")
	eventType, ok := pushTypeEventMap[pushType]
	if !ok {
		return nil, false
	}

	ev := &DoorbellEvent{
		AccountID:       accountID,
		EventType:       eventType,
		PushType:        pushType,
		PlaceID:         firstString(fields, "PlaceId", "placeId", "place_id"),
		AccessControlID: firstString(fields, "AccessControlId", "accessControlId", "access_control_id"),
		GateName:        firstString(fields, "GateName", "gateName", "gate_name"),
		Apartment:       firstString(fields, "Apartment", "apartment"),
		CallID:          firstString(fields, "Call-ID", "CallId", "callId", "call_id"),
		AllowOpen:       firstBool(fields, "AllowOpen", "allowOpen", "allow_open"),
		CallStarted:     firstString(fields, "CallStarted", "callStarted", "call_started"),
		CallInvalidated: firstString(fields, "CallInvalidated", "callInvalidated", "call_invalidated"),
		ReceivedAt:      time.Now().UTC(),
	}
	if eventType == "ended" {
		ev.Reason = "answered_elsewhere"
	}
	return ev, true
}

func mergeJSONStringObject(dst map[string]any, raw string) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil {
		return
	}
	for k, v := range m {
		dst[k] = v
	}
}

func firstString(fields map[string]any, keys ...string) string {
	for _, k := range keys {
		v, ok := fields[k]
		if !ok || v == nil {
			continue
		}
		s := stringifyValue(v)
		if s != "" {
			return s
		}
	}
	return ""
}

func firstBool(fields map[string]any, keys ...string) bool {
	for _, k := range keys {
		v, ok := fields[k]
		if !ok || v == nil {
			continue
		}
		switch b := v.(type) {
		case bool:
			return b
		case string:
			switch strings.ToLower(strings.TrimSpace(b)) {
			case "true", "1", "yes":
				return true
			case "false", "0", "no", "":
				return false
			}
		case float64:
			return b != 0
		}
	}
	return false
}

func stringifyValue(v any) string {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	case float64:
		if val == float64(int64(val)) {
			return strconv.FormatInt(int64(val), 10)
		}
		return strconv.FormatFloat(val, 'f', -1, 64)
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case json.Number:
		return val.String()
	case bool:
		return strconv.FormatBool(val)
	default:
		return strings.TrimSpace(fmt.Sprintf("%v", val))
	}
}
