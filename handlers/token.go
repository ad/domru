package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"

	"github.com/ad/domru/config"
)

// RefreshAccount refreshes the access and refresh tokens for a single account.
func (h *Handler) RefreshAccount(ctx context.Context, acc config.Account) (string, string, error) {
	if acc.RefreshToken == "" {
		return "", "", fmt.Errorf("refresh token is empty")
	}

	reqCtx, cancel := context.WithTimeout(ctx, defaultRequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, h.apiURL(API_REFRESH_SESSION), nil)
	if err != nil {
		return "", "", err
	}

	if h.apiBaseURL == "https://"+API_HOST {
		req.Host = API_HOST
	}
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	req.Header.Set("User-Agent", GenerateUserAgent(acc.Operator, acc.UUID, 0))
	req.Header.Set("Operator", strconv.Itoa(acc.Operator))
	req.Header.Set("Bearer", acc.RefreshToken)

	resp, err := h.httpClient.Do(req)
	if err != nil {
		return "", "", err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			log.Printf("close refresh response body: %v", closeErr)
		}
	}()

	if resp.StatusCode == http.StatusConflict {
		return "", "", ErrTokenExpired
	}

	body, err := ReadResponseBody(resp)
	if err != nil {
		return "", "", err
	}

	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("refresh status %d: %s", resp.StatusCode, string(body))
	}

	var authResp ConfirmResponse
	if err := json.Unmarshal(body, &authResp); err != nil {
		return "", "", fmt.Errorf("unmarshal refresh response: %w", err)
	}
	if authResp.AccessToken == "" {
		return "", "", fmt.Errorf("empty access token in refresh response")
	}

	refreshToken := authResp.RefreshToken
	if refreshToken == "" {
		refreshToken = acc.RefreshToken
	}

	return authResp.AccessToken, refreshToken, nil
}

// RefreshAllAccounts refreshes tokens for every enabled account with a refresh token.
func (h *Handler) RefreshAllAccounts(ctx context.Context) {
	accounts := h.Store.Enabled()
	if len(accounts) == 0 {
		log.Println("no enabled accounts configured; open /login to authorize")
		return
	}

	for _, acc := range accounts {
		if acc.RefreshToken == "" || acc.RefreshToken == acc.Token {
			if acc.Token == "" {
				log.Printf("account %s (%s): missing access and refresh tokens", acc.ID, acc.Name)
			}
			continue
		}

		access, refresh, err := h.RefreshAccount(ctx, acc)
		if err != nil {
			log.Printf("account %s (%s): token refresh failed: %v", acc.ID, acc.Name, err)
			continue
		}

		if err := h.Store.UpdateTokens(acc.ID, access, refresh); err != nil {
			log.Printf("account %s (%s): failed to save refreshed tokens: %v", acc.ID, acc.Name, err)
			continue
		}
		log.Printf("account %s (%s): token refreshed", acc.ID, acc.Name)
	}
}
