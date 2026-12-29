package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sync"

	"github.com/ad/domru/config"
)

type Finances struct {
	Balance     float64 `json:"balance"`
	BlockType   string  `json:"blockType"`
	AmountSum   float64 `json:"amountSum"`
	TargetDate  string  `json:"targetDate"`
	PaymentLink string  `json:"paymentLink"`
	Blocked     bool    `json:"blocked"`
}

// FinancesForAccount fetches raw finances JSON for the given account.
func (h *Handler) FinancesForAccount(ctx context.Context, acc config.Account) ([]byte, error) {
	status, body, err := h.doAccountRequest(
		ctx,
		acc,
		http.MethodGet,
		h.apiURL(API_FINANCES),
		nil,
		0,
		"application/json; charset=UTF-8",
	)
	if err != nil {
		return nil, err
	}
	if status == http.StatusConflict {
		return []byte(ErrTokenExpired.Error()), nil
	}
	return body, nil
}

// GetFinancesForAccount fetches and parses Finances for the given account.
func (h *Handler) GetFinancesForAccount(ctx context.Context, acc config.Account) (*Finances, error) {
	finances := &Finances{}
	data, err := h.FinancesForAccount(ctx, acc)
	if err != nil {
		return finances, err
	}
	if string(data) == ErrTokenExpired.Error() {
		return finances, ErrTokenExpired
	}
	if err := json.Unmarshal(data, finances); err != nil {
		return finances, fmt.Errorf("error on unmarshal Finances: %w", err)
	}
	return finances, nil
}

// GetAggregatedFinances fetches finances from all enabled accounts in
// deterministic account order.
func (h *Handler) GetAggregatedFinances(ctx context.Context) ([]AggregatedFinance, error) {
	accounts := h.Store.Enabled()
	if len(accounts) == 0 {
		return []AggregatedFinance{}, nil
	}

	perAccount := make([]*AggregatedFinance, len(accounts))
	errs := make([]error, len(accounts))

	var wg sync.WaitGroup
	for i, acc := range accounts {
		wg.Add(1)
		go func(idx int, a config.Account) {
			defer wg.Done()
			fin, err := h.GetFinancesForAccount(ctx, a)
			if err != nil {
				log.Printf("aggregated finances failed for account %s: %v", a.ID, err)
				errs[idx] = err
				return
			}
			perAccount[idx] = &AggregatedFinance{
				Finances:    *fin,
				AccountID:   a.ID,
				AccountName: a.Name,
			}
		}(i, acc)
	}
	wg.Wait()

	result := make([]AggregatedFinance, 0, len(accounts))
	var firstErr error
	for i := range accounts {
		if errs[i] != nil && firstErr == nil {
			firstErr = errs[i]
		}
		if perAccount[i] != nil {
			result = append(result, *perAccount[i])
		}
	}

	if len(result) == 0 && firstErr != nil {
		return result, firstErr
	}
	return result, nil
}

// FinancesHandler serves GET /finances.
// Supports optional ?accountID=<id> or ?accountID=all / ?all=1.
// Defaults to the primary account in the original Dom.ru JSON schema.
func (h *Handler) FinancesHandler(w http.ResponseWriter, r *http.Request) {
	if wantsAllAccounts(r) {
		finances, err := h.GetAggregatedFinances(r.Context())
		if err != nil {
			log.Println("financesHandler aggregated:", err.Error())
			writeJSONError(w, http.StatusBadGateway, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(finances); err != nil {
			log.Println("financesHandler encode:", err.Error())
		}
		return
	}

	acc, err := h.resolveAccount(r, "", "")
	if err != nil {
		writeJSONError(w, httpStatusForAccountErr(err), err.Error())
		return
	}

	data, err := h.FinancesForAccount(r.Context(), acc)
	if err != nil {
		log.Println("financesHandler:", err.Error())
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(data); err != nil {
		log.Println("financesHandler:", err.Error())
	}
}
