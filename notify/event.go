package notify

import (
	"time"

	"github.com/ad/domru/fcm"
	"github.com/ad/domru/sip"
)

const (
	EventRing       = "ring"
	EventConnecting = "connecting"
	EventActive     = "active"
	EventEnded      = "ended"
	EventError      = "error"
)

// Event is a structured doorbell or intercom call-state event fanned out by
// EventHub to SSE, WebSocket, Home Assistant Supervisor API, and webhooks.
type Event struct {
	EventType       string    `json:"event_type"`
	AccountID       string    `json:"account_id,omitempty"`
	PlaceID         string    `json:"place_id,omitempty"`
	AccessControlID string    `json:"access_control_id,omitempty"`
	CameraID        string    `json:"camera_id,omitempty"`
	CallID          string    `json:"call_id,omitempty"`
	GateName        string    `json:"gate_name,omitempty"`
	Apartment       string    `json:"apartment,omitempty"`
	AllowOpen       bool      `json:"allow_open"`
	Go2RTCStream    string    `json:"go2rtc_stream,omitempty"`
	Reason          string    `json:"reason,omitempty"`
	Error           string    `json:"error,omitempty"`
	Timestamp       time.Time `json:"timestamp"`
}

// EventFromDoorbell converts an FCM DoorbellEvent into a notify.Event.
func EventFromDoorbell(ev fcm.DoorbellEvent, cameraID string) Event {
	ts := ev.ReceivedAt.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	return Event{
		EventType:       ev.EventType,
		AccountID:       ev.AccountID,
		PlaceID:         ev.PlaceID,
		AccessControlID: ev.AccessControlID,
		CameraID:        cameraID,
		CallID:          ev.CallID,
		GateName:        ev.GateName,
		Apartment:       ev.Apartment,
		AllowOpen:       ev.AllowOpen,
		Reason:          ev.Reason,
		Timestamp:       ts,
	}
}

// EventFromCallState converts a SIP CallStateSnapshot into a notify.Event.
// Idle or unrecognized phases return (Event{}, false).
func EventFromCallState(snap sip.CallStateSnapshot) (Event, bool) {
	var eventType string
	switch snap.Phase {
	case sip.PhaseRinging:
		eventType = EventRing
	case sip.PhaseConnecting:
		eventType = EventConnecting
	case sip.PhaseActive:
		eventType = EventActive
	case sip.PhaseEnded:
		eventType = EventEnded
	case sip.PhaseError:
		eventType = EventError
	default:
		return Event{}, false
	}

	ts := snap.UpdatedAt.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	return Event{
		EventType:       eventType,
		AccountID:       snap.AccountID,
		PlaceID:         snap.PlaceID,
		AccessControlID: snap.AccessControlID,
		CameraID:        snap.CameraID,
		CallID:          snap.CallID,
		GateName:        snap.GateName,
		Apartment:       snap.Apartment,
		AllowOpen:       snap.AllowOpen,
		Go2RTCStream:    snap.Go2RTCStream,
		Timestamp:       ts,
	}, true
}
