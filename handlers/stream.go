package handlers

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
)

// Stream fetches the camera stream URL for cameraID, using optional placeID
// for User-Agent entrance selection and routing via ?accountID, cached owner,
// or the primary account. Neither placeID nor accountID is forwarded upstream.
func (h *Handler) Stream(r *http.Request) (string, error) {
	query := r.URL.Query()
	cameraID := query.Get("cameraID")
	placeIDStr := query.Get("placeID")

	acc, err := h.resolveAccount(r, placeIDStr, cameraID)
	if err != nil {
		return "", err
	}

	placeIDInt, _ := strconv.ParseInt(placeIDStr, 10, 64)

	targetRawURL := h.apiURL(fmt.Sprintf(API_CAMERA_GET_STREAM, cameraID))
	targetURL, err := url.Parse(targetRawURL)
	if err != nil {
		return "", err
	}

	// placeID и accountID используются локально, наверх их не передаём
	query.Del("placeID")
	query.Del("accountID")
	targetURL.RawQuery = query.Encode()

	status, respBody, err := h.doAccountRequest(
		r.Context(),
		acc,
		http.MethodGet,
		targetURL.String(),
		nil,
		placeIDInt,
		"application/json; charset=UTF-8",
	)
	if err != nil {
		return "", err
	}
	if status == http.StatusConflict {
		return "", ErrTokenExpired
	}

	type streamResponse struct {
		Data struct {
			URL string `json:"URL"`
		} `json:"data"`
	}

	var streamResp streamResponse
	if err := json.Unmarshal(respBody, &streamResp); err != nil {
		return "", fmt.Errorf("json parse error: %w", err)
	}

	return streamResp.Data.URL, nil
}

// StreamHandler serves GET /stream.
func (h *Handler) StreamHandler(w http.ResponseWriter, r *http.Request) {
	streamURL, err := h.Stream(r)
	if err != nil {
		log.Println("streamHandler:", err.Error())
		writeJSONError(w, httpStatusForAccountErr(err), err.Error())
		return
	}

	http.Redirect(w, r, streamURL, http.StatusFound)
}
