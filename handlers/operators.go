package handlers

import (
	"context"
	"log"
	"net/http"
)

// Operators returns the public Dom.ru operators list.
func (h *Handler) Operators(ctx context.Context) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, defaultRequestTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(reqCtx, http.MethodGet, h.apiURL(API_OPERATORS), nil)
	if err != nil {
		return "", err
	}

	var operator int
	var devUUID string
	if acc, ok := h.Store.Primary(); ok {
		operator = acc.Operator
		devUUID = acc.UUID
	}

	if h.apiBaseURL == "https://"+API_HOST {
		request.Host = API_HOST
	}
	request.Header.Set("Content-Type", "application/json; charset=UTF-8")
	request.Header.Set("User-Agent", GenerateUserAgent(operator, devUUID, 0))

	resp, err := h.httpClient.Do(request)
	if err != nil {
		return "", err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			log.Printf("close operators response body: %v", closeErr)
		}
	}()

	body, err := ReadResponseBody(resp)
	if err != nil {
		return "", err
	}

	return string(body), nil
}

// OperatorsHandler serves GET /operators.
func (h *Handler) OperatorsHandler(w http.ResponseWriter, r *http.Request) {
	data, err := h.Operators(r.Context())
	if err != nil {
		log.Println("operatorsHandler", err.Error())
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write([]byte(data)); err != nil {
		log.Println("operatorsHandler", err.Error())
	}
}
