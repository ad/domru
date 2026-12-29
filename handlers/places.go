package handlers

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sync"

	"github.com/ad/domru/config"
)

// PlacesForAccount fetches raw places JSON for the given account and updates
// the place-to-account ownership cache.
func (h *Handler) PlacesForAccount(ctx context.Context, acc config.Account) (string, error) {
	status, body, err := h.doAccountRequest(
		ctx,
		acc,
		http.MethodGet,
		h.apiURL(API_SUBSCRIBER_PLACES),
		nil,
		0,
		"application/json; charset=UTF-8",
	)
	if err != nil {
		return "", err
	}
	if status == http.StatusConflict {
		return ErrTokenExpired.Error(), nil
	}

	var parsed Places
	if jsonErr := json.Unmarshal(body, &parsed); jsonErr == nil {
		h.recordPlaces(acc.ID, parsed)
	}

	return string(body), nil
}

// GetAggregatedPlaces fetches places from all enabled accounts in deterministic
// account order.
func (h *Handler) GetAggregatedPlaces(ctx context.Context) ([]AggregatedPlace, error) {
	accounts := h.Store.Enabled()
	if len(accounts) == 0 {
		return []AggregatedPlace{}, nil
	}

	perAccount := make([][]AggregatedPlace, len(accounts))
	errs := make([]error, len(accounts))

	var wg sync.WaitGroup
	for i, acc := range accounts {
		wg.Add(1)
		go func(idx int, a config.Account) {
			defer wg.Done()
			raw, err := h.PlacesForAccount(ctx, a)
			if err != nil {
				log.Printf("aggregated places failed for account %s: %v", a.ID, err)
				errs[idx] = err
				return
			}
			if raw == ErrTokenExpired.Error() {
				log.Printf("aggregated places: token expired for account %s", a.ID)
				errs[idx] = ErrTokenExpired
				return
			}
			var parsed Places
			if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
				log.Printf("aggregated places unmarshal failed for account %s: %v", a.ID, err)
				errs[idx] = err
				return
			}
			items := make([]AggregatedPlace, 0, len(parsed.Data))
			for _, place := range parsed.Data {
				items = append(items, AggregatedPlace{
					PlaceItem:   place,
					AccountID:   a.ID,
					AccountName: a.Name,
				})
			}
			perAccount[idx] = items
		}(i, acc)
	}
	wg.Wait()

	result := make([]AggregatedPlace, 0)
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

// PlacesHandler serves GET /places.
// Supports optional ?accountID=<id> or ?accountID=all / ?all=1.
// Defaults to the primary account in the original Dom.ru JSON schema.
func (h *Handler) PlacesHandler(w http.ResponseWriter, r *http.Request) {
	if wantsAllAccounts(r) {
		places, err := h.GetAggregatedPlaces(r.Context())
		if err != nil {
			log.Println("placesHandler aggregated:", err.Error())
			writeJSONError(w, http.StatusBadGateway, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(places); err != nil {
			log.Println("placesHandler encode:", err.Error())
		}
		return
	}

	acc, err := h.resolveAccount(r, "", "")
	if err != nil {
		writeJSONError(w, httpStatusForAccountErr(err), err.Error())
		return
	}

	data, err := h.PlacesForAccount(r.Context(), acc)
	if err != nil {
		log.Println("placesHandler:", err.Error())
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write([]byte(data)); err != nil {
		log.Println("placesHandler:", err.Error())
	}
}
