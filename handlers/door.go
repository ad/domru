package handlers

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
)

// Door opens the access control specified by placeID and accessControlID,
// routing to the account specified by ?accountID, cached place owner, or primary.
func (h *Handler) Door(r *http.Request) (string, error) {
	type doorData struct {
		Name string `json:"name"`
	}

	payload, err := json.Marshal(&doorData{Name: "accessControlOpen"})
	if err != nil {
		return "", err
	}

	query := r.URL.Query()
	placeID := query.Get("placeID")
	accessControlID := query.Get("accessControlID")

	acc, err := h.resolveAccount(r, placeID, "")
	if err != nil {
		return "", err
	}

	placeIDInt, _ := strconv.ParseInt(placeID, 10, 64)
	targetURL := h.apiURL(fmt.Sprintf(API_OPEN_DOOR, placeID, accessControlID))

	status, body, err := h.doAccountRequest(
		r.Context(),
		acc,
		http.MethodPost,
		targetURL,
		payload,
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

// DoorHandler serves GET/POST /door.
func (h *Handler) DoorHandler(w http.ResponseWriter, r *http.Request) {
	data, err := h.Door(r)
	if err != nil {
		log.Println("doorHandler:", err.Error())
		writeJSONError(w, httpStatusForAccountErr(err), err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write([]byte(data)); err != nil {
		log.Println("doorHandler:", err.Error())
	}
}
