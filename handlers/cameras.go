package handlers

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sync"

	"github.com/ad/domru/config"
)

// CamerasForAccount fetches raw cameras JSON for the given account and updates
// the camera-to-account ownership cache.
func (h *Handler) CamerasForAccount(ctx context.Context, acc config.Account) (string, error) {
	status, body, err := h.doAccountRequest(
		ctx,
		acc,
		http.MethodGet,
		h.apiURL(API_CAMERAS),
		nil,
		0,
		"application/json; charset=UTF-8",
	)
	if err != nil {
		log.Printf("cameras request failed for account %s: %v", acc.ID, err)
		return "", err
	}
	if status == http.StatusConflict {
		return ErrTokenExpired.Error(), nil
	}

	var parsed Cameras
	if jsonErr := json.Unmarshal(body, &parsed); jsonErr == nil {
		h.recordCameras(acc.ID, parsed)
	}

	return string(body), nil
}

// GetAggregatedCameras fetches cameras from all enabled accounts in deterministic
// account order.
func (h *Handler) GetAggregatedCameras(ctx context.Context) ([]AggregatedCamera, error) {
	accounts := h.Store.Enabled()
	if len(accounts) == 0 {
		return []AggregatedCamera{}, nil
	}

	perAccount := make([][]AggregatedCamera, len(accounts))
	errs := make([]error, len(accounts))

	var wg sync.WaitGroup
	for i, acc := range accounts {
		wg.Add(1)
		go func(idx int, a config.Account) {
			defer wg.Done()
			raw, err := h.CamerasForAccount(ctx, a)
			if err != nil {
				log.Printf("aggregated cameras failed for account %s: %v", a.ID, err)
				errs[idx] = err
				return
			}
			if raw == ErrTokenExpired.Error() {
				log.Printf("aggregated cameras: token expired for account %s", a.ID)
				errs[idx] = ErrTokenExpired
				return
			}
			var parsed Cameras
			if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
				log.Printf("aggregated cameras unmarshal failed for account %s: %v", a.ID, err)
				errs[idx] = err
				return
			}
			items := make([]AggregatedCamera, 0, len(parsed.Data))
			for _, cam := range parsed.Data {
				items = append(items, AggregatedCamera{
					ID:          cam.ID,
					Name:        cam.Name,
					IsActive:    cam.IsActive,
					AccountID:   a.ID,
					AccountName: a.Name,
				})
			}
			perAccount[idx] = items
		}(i, acc)
	}
	wg.Wait()

	result := make([]AggregatedCamera, 0)
	var firstErr error
	for i := range accounts {
		if errs[i] != nil && firstErr == nil {
			firstErr = errs[i]
		}
		result = append(result, perAccount[i]...)
	}

	if len(result) == 0 && firstErr != nil {
		return result, firstErr
	}
	return result, nil
}

// CamerasHandler serves GET /cameras.
// Supports optional ?accountID=<id> (specific account) or ?accountID=all / ?all=1
// (aggregated across all enabled accounts). Defaults to the primary account in
// the original Dom.ru JSON schema for backward compatibility.
func (h *Handler) CamerasHandler(w http.ResponseWriter, r *http.Request) {
	if wantsAllAccounts(r) {
		cameras, err := h.GetAggregatedCameras(r.Context())
		if err != nil {
			log.Println("camerasHandler aggregated:", err.Error())
			writeJSONError(w, http.StatusBadGateway, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(cameras); err != nil {
			log.Println("camerasHandler encode:", err.Error())
		}
		return
	}

	acc, err := h.resolveAccount(r, "", "")
	if err != nil {
		writeJSONError(w, httpStatusForAccountErr(err), err.Error())
		return
	}

	data, err := h.CamerasForAccount(r.Context(), acc)
	if err != nil {
		log.Println("camerasHandler:", err.Error())
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write([]byte(data)); err != nil {
		log.Println("camerasHandler:", err.Error())
	}
}
