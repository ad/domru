package handlers

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
)

type EventsInputModel struct {
	Data []struct {
		ID            string `json:"id,omitempty"`
		PlaceID       int    `json:"placeId,omitempty"`
		EventTypeName string `json:"eventTypeName,omitempty"`
		Timestamp     string `json:"timestamp,omitempty"`
		Message       string `json:"message,omitempty"`
		Source        struct {
			Type string `json:"type,omitempty"`
			ID   int    `json:"id,omitempty"`
		} `json:"source,omitempty"`
		Value struct {
			Type  string `json:"type,omitempty"`
			Value bool   `json:"value,omitempty"`
		} `json:"value,omitempty"`
		EventStatusValue any   `json:"eventStatusValue,omitempty"`
		Actions          []any `json:"actions,omitempty"`
	} `json:"data,omitempty"`
}

// Events fetches raw events JSON for placeID using ?accountID, cached place
// owner, or primary account.
func (h *Handler) Events(r *http.Request) (string, error) {
	placeID := r.URL.Query().Get("placeID")
	if placeID == "" {
		return "", fmt.Errorf("provide placeID")
	}

	acc, err := h.resolveAccount(r, placeID, "")
	if err != nil {
		return "", err
	}

	placeIDInt, _ := strconv.ParseInt(placeID, 10, 64)
	targetURL := h.apiURL(fmt.Sprintf(API_EVENTS, placeID))

	status, body, err := h.doAccountRequest(
		r.Context(),
		acc,
		http.MethodGet,
		targetURL,
		nil,
		placeIDInt,
		"application/json; charset=UTF-8",
	)
	if err != nil {
		return "", err
	}
	if status == http.StatusConflict {
		return ErrTokenExpired.Error(), nil
	}

	return string(body), nil
}

// LastEvent fetches and parses the events list for placeID.
func (h *Handler) LastEvent(r *http.Request) (EventsInputModel, error) {
	var events EventsInputModel

	raw, err := h.Events(r)
	if err != nil {
		return events, err
	}
	if raw == ErrTokenExpired.Error() {
		return events, ErrTokenExpired
	}

	if err := json.Unmarshal([]byte(raw), &events); err != nil {
		return events, fmt.Errorf("json parse error: %w", err)
	}

	return events, nil
}

// EventsHandler serves GET /events.
func (h *Handler) EventsHandler(w http.ResponseWriter, r *http.Request) {
	data, err := h.Events(r)
	if err != nil {
		log.Println("eventsHandler:", err.Error())
		status := httpStatusForAccountErr(err)
		if r.URL.Query().Get("placeID") == "" {
			status = http.StatusBadRequest
		}
		writeJSONError(w, status, err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write([]byte(data)); err != nil {
		log.Println("eventsHandler:", err.Error())
	}
}

// LastEventHandler serves GET /events/last.
func (h *Handler) LastEventHandler(w http.ResponseWriter, r *http.Request) {
	data, err := h.LastEvent(r)
	if err != nil {
		log.Println("lastEventHandler:", err.Error())
		status := httpStatusForAccountErr(err)
		if r.URL.Query().Get("placeID") == "" {
			status = http.StatusBadRequest
		}
		writeJSONError(w, status, err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")

	if len(data.Data) > 0 {
		b, err := json.Marshal(data.Data[0])
		if err != nil {
			log.Println("lastEventHandler:", err.Error())
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if _, err := w.Write(b); err != nil {
			log.Println("lastEventHandler:", err.Error())
		}
		return
	}

	if _, err := w.Write([]byte(`{"error": "events not found"}`)); err != nil {
		log.Println("lastEventHandler:", err.Error())
	}
}
