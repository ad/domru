package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ad/domru/config"
	"github.com/google/uuid"
)

// RegisterRoutes attaches all HTTP handlers to mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", h.HomeHandler)
	mux.HandleFunc("GET /login", h.LoginHandler)
	mux.HandleFunc("POST /login", h.LoginHandler)
	mux.HandleFunc("GET /login/address", h.LoginAddressHandler)
	mux.HandleFunc("POST /login/address", h.LoginAddressHandler)
	mux.HandleFunc("POST /sms", h.LoginSMSHandler)

	mux.HandleFunc("GET /cameras", h.CamerasHandler)
	mux.HandleFunc("/door", h.DoorHandler)
	mux.HandleFunc("GET /events/last", h.LastEventHandler)
	mux.HandleFunc("GET /events", h.EventsHandler)
	mux.HandleFunc("GET /finances", h.FinancesHandler)
	mux.HandleFunc("GET /operators", h.OperatorsHandler)
	mux.HandleFunc("GET /places", h.PlacesHandler)
	mux.HandleFunc("GET /snapshot", h.SnapshotHandler)
	mux.HandleFunc("GET /stream", h.StreamHandler)

	mux.HandleFunc("GET /accounts", h.handleListAccounts)
	mux.HandleFunc("POST /accounts", h.handleAddAccount)
	mux.HandleFunc("GET /accounts/{id}", h.handleGetAccount)
	mux.HandleFunc("PUT /accounts/{id}", h.handleUpdateAccount)
	mux.HandleFunc("DELETE /accounts/{id}", h.handleDeleteAccount)
	mux.HandleFunc("POST /accounts/{id}/enable", h.handleEnableAccount)
	mux.HandleFunc("POST /accounts/{id}/disable", h.handleDisableAccount)
	mux.HandleFunc("POST /accounts/{id}/primary", h.handleSetPrimaryAccount)
	mux.HandleFunc("POST /accounts/{id}/delete", h.handleDeleteAccountForm)

	h.registerV2Routes(mux)
}

func (h *Handler) renderTemplate(w http.ResponseWriter, name string, data any) {
	var buf bytes.Buffer
	if err := h.templates.ExecuteTemplate(&buf, name, data); err != nil {
		log.Printf("execute template %s: %v", name, err)
		http.Error(w, "template render error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, err := w.Write(buf.Bytes()); err != nil {
		log.Printf("write template %s: %v", name, err)
	}
}

func (h *Handler) createLoginSession(phone, devUUID string, accounts []Account) string {
	h.loginMu.Lock()
	defer h.loginMu.Unlock()

	now := time.Now()
	for id, s := range h.loginSessions {
		if now.Sub(s.CreatedAt) > loginSessionTTL {
			delete(h.loginSessions, id)
		}
	}

	sessionID := uuid.New().String()
	accCopy := make([]Account, len(accounts))
	copy(accCopy, accounts)

	h.loginSessions[sessionID] = &loginSession{
		Phone:     phone,
		UUID:      devUUID,
		Accounts:  accCopy,
		CreatedAt: now,
	}
	return sessionID
}

func (h *Handler) getLoginSession(sessionID string) (*loginSession, bool) {
	h.loginMu.Lock()
	defer h.loginMu.Unlock()

	s, ok := h.loginSessions[sessionID]
	if !ok {
		return nil, false
	}
	if time.Since(s.CreatedAt) > loginSessionTTL {
		delete(h.loginSessions, sessionID)
		return nil, false
	}
	cp := *s
	cp.Accounts = make([]Account, len(s.Accounts))
	copy(cp.Accounts, s.Accounts)
	if s.Selected != nil {
		sel := *s.Selected
		cp.Selected = &sel
	}
	return &cp, true
}

func (h *Handler) setLoginSessionSelected(sessionID string, account Account) bool {
	h.loginMu.Lock()
	defer h.loginMu.Unlock()

	s, ok := h.loginSessions[sessionID]
	if !ok {
		return false
	}
	sel := account
	s.Selected = &sel
	return true
}

func (h *Handler) deleteLoginSession(sessionID string) {
	h.loginMu.Lock()
	defer h.loginMu.Unlock()
	delete(h.loginSessions, sessionID)
}

// LoginHandler handles GET/POST /login for authorizing a new or existing account.
func (h *Handler) LoginHandler(w http.ResponseWriter, r *http.Request) {
	ingressPath := r.Header.Get("X-Ingress-Path")

	var loginError string
	var phone string

	if r.Method == http.MethodPost {
		if err := r.ParseForm(); err != nil {
			loginError = fmt.Sprintf("ParseForm() err: %v", err)
		} else {
			phone = strings.TrimSpace(r.FormValue("phone"))
			if phone == "" {
				loginError = "Введите номер телефона"
			} else {
				devUUID := uuid.New().String()
				accounts, err := h.Accounts(r.Context(), phone, devUUID)
				if err != nil {
					loginError = fmt.Sprintf("login error: %v", err)
				} else {
					sessionID := h.createLoginSession(phone, devUUID, accounts)
					data := AccountsPageData{
						Accounts:      accounts,
						Phone:         phone,
						SessionID:     sessionID,
						HassioIngress: ingressPath,
					}
					h.renderTemplate(w, "accounts.html", data)
					return
				}
			}
		}
	}

	if loginError != "" {
		log.Println(loginError)
	}

	data := LoginPageData{
		LoginError:    loginError,
		Phone:         phone,
		HassioIngress: ingressPath,
	}
	h.renderTemplate(w, "login.html", data)
}

// LoginAddressHandler selects a Dom.ru contract/address and requests an SMS code.
func (h *Handler) LoginAddressHandler(w http.ResponseWriter, r *http.Request) {
	ingressPath := r.Header.Get("X-Ingress-Path")

	var loginError, phone, index, sessionID string

	if err := r.ParseForm(); err != nil {
		loginError = fmt.Sprintf("ParseForm() err: %v", err)
	} else {
		phone = strings.TrimSpace(r.FormValue("phone"))
		index = strings.TrimSpace(r.FormValue("index"))
		sessionID = strings.TrimSpace(r.FormValue("session"))

		sess, ok := h.getLoginSession(sessionID)
		if !ok {
			loginError = "Сессия авторизации истекла, начните вход заново"
		} else if accountIndex, err := strconv.Atoi(index); err != nil {
			loginError = fmt.Sprintf("Некорректный индекс аккаунта: %v", err)
		} else if accountIndex < 0 || accountIndex >= len(sess.Accounts) {
			loginError = "Выбран несуществующий аккаунт"
		} else {
			if phone == "" {
				phone = sess.Phone
			}
			account := sess.Accounts[accountIndex]
			h.setLoginSessionSelected(sessionID, account)

			result, err := h.RequestCode(r.Context(), phone, account, sess.UUID)
			if err != nil {
				loginError = fmt.Sprintf("loginAddress error: %v", err)
			} else if !result {
				loginError = "Error on sms send"
			}
		}
	}

	if loginError != "" {
		log.Println(loginError)
	}

	data := SMSPageData{
		Phone:         phone,
		Index:         index,
		SessionID:     sessionID,
		HassioIngress: ingressPath,
		LoginError:    loginError,
	}
	h.renderTemplate(w, "sms.html", data)
}

// LoginSMSHandler confirms the SMS code and persists the account into Store.
func (h *Handler) LoginSMSHandler(w http.ResponseWriter, r *http.Request) {
	ingressPath := r.Header.Get("X-Ingress-Path")

	if err := r.ParseForm(); err != nil {
		h.renderTemplate(w, "sms.html", SMSPageData{
			HassioIngress: ingressPath,
			LoginError:    fmt.Sprintf("ParseForm() err: %v", err),
		})
		return
	}

	sessionID := strings.TrimSpace(r.FormValue("session"))
	index := strings.TrimSpace(r.FormValue("index"))
	phone := strings.TrimSpace(r.FormValue("phone"))
	code := strings.TrimSpace(r.FormValue("code"))

	sess, ok := h.getLoginSession(sessionID)
	if !ok {
		h.renderTemplate(w, "sms.html", SMSPageData{
			Phone:         phone,
			Index:         index,
			SessionID:     sessionID,
			HassioIngress: ingressPath,
			LoginError:    "Сессия авторизации истекла, начните вход заново",
		})
		return
	}

	if sess.Selected == nil {
		if idx, err := strconv.Atoi(index); err == nil && idx >= 0 && idx < len(sess.Accounts) {
			sel := sess.Accounts[idx]
			sess.Selected = &sel
		}
	}

	if sess.Selected == nil {
		h.renderTemplate(w, "sms.html", SMSPageData{
			Phone:         sess.Phone,
			Index:         index,
			SessionID:     sessionID,
			HassioIngress: ingressPath,
			LoginError:    "Не выбран адрес/договор, начните вход заново",
		})
		return
	}

	access, refresh, err := h.SendCode(r.Context(), sess, code)
	if err != nil {
		log.Printf("sms confirmation failed: %v", err)
		h.renderTemplate(w, "sms.html", SMSPageData{
			Phone:         sess.Phone,
			Index:         index,
			SessionID:     sessionID,
			HassioIngress: ingressPath,
			LoginError:    err.Error(),
		})
		return
	}

	loginNum, err := strconv.Atoi(sess.Phone)
	if err != nil || loginNum <= 0 {
		h.renderTemplate(w, "sms.html", SMSPageData{
			Phone:         sess.Phone,
			Index:         index,
			SessionID:     sessionID,
			HassioIngress: ingressPath,
			LoginError:    "Некорректный формат номера телефона",
		})
		return
	}

	name := strings.TrimSpace(sess.Selected.Address)
	if name == "" {
		name = fmt.Sprintf("Account %d", loginNum)
	}

	saved, err := h.Store.UpsertFromLogin(config.Account{
		Name:         name,
		ContractID:   sess.Selected.AccountID,
		Login:        loginNum,
		Operator:     int(sess.Selected.OperatorID),
		Token:        access,
		RefreshToken: refresh,
		UUID:         sess.UUID,
		Enabled:      true,
	})
	if err != nil {
		log.Printf("failed to save authenticated account: %v", err)
		h.renderTemplate(w, "sms.html", SMSPageData{
			Phone:         sess.Phone,
			Index:         index,
			SessionID:     sessionID,
			HassioIngress: ingressPath,
			LoginError:    fmt.Sprintf("Не удалось сохранить аккаунт: %v", err),
		})
		return
	}

	h.deleteLoginSession(sessionID)
	h.onAccountMutated(r.Context(), saved.ID, false)
	http.Redirect(w, r, ingressPath+"/", http.StatusSeeOther)
}

// HomeHandler renders the multi-account dashboard at /.
func (h *Handler) HomeHandler(w http.ResponseWriter, r *http.Request) {
	ingressPath := r.Header.Get("X-Ingress-Path")

	allAccounts := h.Store.List()
	if len(allAccounts) == 0 {
		http.Redirect(w, r, ingressPath+"/login", http.StatusSeeOther)
		return
	}

	hostIP, err := h.HANetwork()
	if err != nil {
		hostIP = "localhost"
	}

	primaryID := h.Store.PrimaryID()
	summaries := make([]AccountSummary, 0, len(allAccounts))
	enabledAccounts := make([]config.Account, 0, len(allAccounts))
	for _, acc := range allAccounts {
		summaries = append(summaries, toAccountSummary(acc, primaryID))
		if acc.Enabled {
			enabledAccounts = append(enabledAccounts, acc)
		}
	}

	dashboards := make([]AccountDashboard, len(enabledAccounts))
	var wg sync.WaitGroup
	for i, acc := range enabledAccounts {
		wg.Add(1)
		go func(idx int, a config.Account) {
			defer wg.Done()
			dashboards[idx] = h.fetchAccountDashboard(r.Context(), a, a.ID == primaryID)
		}(i, acc)
	}
	wg.Wait()

	data := HomePageData{
		HassioIngress: ingressPath,
		HostIP:        hostIP,
		Port:          strconv.Itoa(h.Store.Port()),
		Accounts:      dashboards,
		AllAccounts:   summaries,
	}

	h.renderTemplate(w, "home.html", data)
}

func (h *Handler) fetchAccountDashboard(ctx context.Context, acc config.Account, isPrimary bool) AccountDashboard {
	dash := AccountDashboard{
		Account:   acc,
		IsPrimary: isPrimary,
		Slug:      slugifyAccountID(acc.ID),
	}

	var (
		wg          sync.WaitGroup
		mu          sync.Mutex
		errMessages []string
	)

	addErr := func(msg string) {
		mu.Lock()
		errMessages = append(errMessages, msg)
		mu.Unlock()
	}

	wg.Add(3)
	go func() {
		defer wg.Done()
		raw, err := h.CamerasForAccount(ctx, acc)
		if err != nil {
			addErr("cameras: " + err.Error())
			return
		}
		if raw == ErrTokenExpired.Error() {
			addErr("cameras: " + ErrTokenExpired.Error())
			return
		}
		var cams Cameras
		if err := json.Unmarshal([]byte(raw), &cams); err != nil {
			addErr("cameras parse: " + err.Error())
			return
		}
		mu.Lock()
		dash.Cameras = cams
		mu.Unlock()
	}()

	go func() {
		defer wg.Done()
		raw, err := h.PlacesForAccount(ctx, acc)
		if err != nil {
			addErr("places: " + err.Error())
			return
		}
		if raw == ErrTokenExpired.Error() {
			addErr("places: " + ErrTokenExpired.Error())
			return
		}
		var places Places
		if err := json.Unmarshal([]byte(raw), &places); err != nil {
			addErr("places parse: " + err.Error())
			return
		}
		mu.Lock()
		dash.Places = places
		mu.Unlock()
	}()

	go func() {
		defer wg.Done()
		fin, err := h.GetFinancesForAccount(ctx, acc)
		if err != nil {
			addErr("finances: " + err.Error())
			return
		}
		if fin != nil {
			mu.Lock()
			dash.Finances = *fin
			mu.Unlock()
		}
	}()

	wg.Wait()

	if len(errMessages) > 0 {
		dash.Error = strings.Join(errMessages, "; ")
	}
	return dash
}

// Accounts queries Dom.ru for contracts/addresses registered to username.
func (h *Handler) Accounts(ctx context.Context, username, devUUID string) ([]Account, error) {
	reqCtx, cancel := context.WithTimeout(ctx, defaultRequestTimeout)
	defer cancel()

	targetURL := h.apiURL(fmt.Sprintf(API_AUTH_LOGIN, username))
	request, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}

	if h.apiBaseURL == "https://"+API_HOST {
		request.Host = API_HOST
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Connection", "keep-alive")
	request.Header.Set("Accept", "*/*")
	request.Header.Set("User-Agent", GenerateUserAgent(0, devUUID, 0))
	request.Header.Set("Authorization", "")
	request.Header.Set("Accept-Language", "en-us")
	request.Header.Set("Accept-Encoding", "gzip, deflate, br")

	resp, err := h.httpClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			log.Printf("close accounts response body: %v", closeErr)
		}
	}()

	if resp.StatusCode == http.StatusConflict {
		return nil, ErrTokenExpired
	}

	body, err := ReadResponseBody(resp)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, string(body))
	}

	var accounts []Account
	if err := json.Unmarshal(body, &accounts); err != nil {
		return nil, err
	}

	return accounts, nil
}

// RequestCode requests an SMS confirmation code for the selected Dom.ru account.
func (h *Handler) RequestCode(ctx context.Context, username string, account Account, devUUID string) (bool, error) {
	reqCtx, cancel := context.WithTimeout(ctx, defaultRequestTimeout)
	defer cancel()

	b, err := json.Marshal(account)
	if err != nil {
		return false, err
	}

	targetURL := h.apiURL(fmt.Sprintf(API_AUTH_CONFIRMATION, username))
	request, err := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, bytes.NewReader(b))
	if err != nil {
		return false, err
	}

	if h.apiBaseURL == "https://"+API_HOST {
		request.Host = API_HOST
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", GenerateUserAgent(int(account.OperatorID), devUUID, account.PlaceID))
	request.Header.Set("Connection", "keep-alive")
	request.Header.Set("Accept", "*/*")
	request.Header.Set("Accept-Language", "en-us")
	request.Header.Set("Accept-Encoding", "gzip, deflate, br")
	request.Header.Set("Authorization", "")

	resp, err := h.httpClient.Do(request)
	if err != nil {
		return false, err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			log.Printf("close requestCode response body: %v", closeErr)
		}
	}()

	if resp.StatusCode == http.StatusConflict {
		return false, ErrTokenExpired
	}
	if resp.StatusCode == http.StatusOK {
		return true, nil
	}

	body, err := ReadResponseBody(resp)
	if err != nil {
		return false, err
	}

	return false, fmt.Errorf("status %d\n%s", resp.StatusCode, string(body))
}

// SendCode submits the SMS confirmation code and returns access/refresh tokens.
func (h *Handler) SendCode(ctx context.Context, sess *loginSession, code string) (string, string, error) {
	if sess == nil || sess.Selected == nil {
		return "", "", fmt.Errorf("missing login session")
	}

	reqCtx, cancel := context.WithTimeout(ctx, defaultRequestTimeout)
	defer cancel()

	c := ConfirmRequest{
		Confirm:      code,
		SubscriberID: sess.Selected.SubscriberID,
		Login:        sess.Phone,
		OperatorID:   sess.Selected.OperatorID,
		AccountID:    sess.Selected.AccountID,
		ProfileID:    sess.Selected.ProfileID,
	}

	b, err := json.Marshal(c)
	if err != nil {
		return "", "", err
	}

	targetURL := h.apiURL(fmt.Sprintf(API_AUTH_CONFIRMATION_SMS, sess.Phone))
	request, err := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, bytes.NewReader(b))
	if err != nil {
		return "", "", err
	}

	if h.apiBaseURL == "https://"+API_HOST {
		request.Host = API_HOST
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", GenerateUserAgent(int(sess.Selected.OperatorID), sess.UUID, sess.Selected.PlaceID))
	request.Header.Set("Connection", "keep-alive")
	request.Header.Set("Accept", "*/*")
	request.Header.Set("Accept-Language", "en-us")
	request.Header.Set("Accept-Encoding", "gzip, deflate, br")
	request.Header.Set("Authorization", "")

	resp, err := h.httpClient.Do(request)
	if err != nil {
		return "", "", err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			log.Printf("close sendCode response body: %v", closeErr)
		}
	}()

	if resp.StatusCode == http.StatusConflict {
		return "", "", ErrTokenExpired
	}

	body, err := ReadResponseBody(resp)
	if err != nil {
		return "", "", err
	}

	if resp.StatusCode == http.StatusOK {
		var authResp ConfirmResponse
		if err := json.Unmarshal(body, &authResp); err != nil {
			return "", "", err
		}
		return authResp.AccessToken, authResp.RefreshToken, nil
	}

	return "", "", fmt.Errorf("unknown error with status %d\n%s", resp.StatusCode, string(body))
}

func toAccountSummary(acc config.Account, primaryID string) AccountSummary {
	return AccountSummary{
		ID:         acc.ID,
		Name:       acc.Name,
		ContractID: acc.ContractID,
		Login:      acc.Login,
		Operator:   acc.Operator,
		UUID:       acc.UUID,
		Enabled:    acc.Enabled,
		Primary:    acc.ID != "" && acc.ID == primaryID,
	}
}

func (h *Handler) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	accounts := h.Store.List()
	primaryID := h.Store.PrimaryID()

	response := make([]AccountSummary, 0, len(accounts))
	for _, acc := range accounts {
		response = append(response, toAccountSummary(acc, primaryID))
	}

	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(response); err != nil {
		log.Printf("encode accounts response: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(buf.Bytes())
}

func (h *Handler) handleAddAccount(w http.ResponseWriter, r *http.Request) {
	type addAccountRequest struct {
		Name         string `json:"name"`
		ContractID   string `json:"contract_id"`
		Login        int    `json:"login"`
		Token        string `json:"token"`
		RefreshToken string `json:"refresh_token"`
		UUID         string `json:"uuid"`
		Operator     int    `json:"operator"`
		Enabled      *bool  `json:"enabled"`
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxAccountBodyBytes)
	var req addAccountRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}

	if req.Login <= 0 {
		writeJSONError(w, http.StatusBadRequest, "login must be a positive integer")
		return
	}
	if req.Operator < 0 {
		writeJSONError(w, http.StatusBadRequest, "operator cannot be negative")
		return
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	created, err := h.Store.Add(config.Account{
		Name:         req.Name,
		ContractID:   req.ContractID,
		Login:        req.Login,
		Operator:     req.Operator,
		Token:        req.Token,
		RefreshToken: req.RefreshToken,
		UUID:         req.UUID,
		Enabled:      enabled,
	})
	if err != nil {
		log.Printf("add account failed: %v", err)
		writeJSONError(w, httpStatusForAccountErr(err), err.Error())
		return
	}
	h.onAccountMutated(r.Context(), created.ID, false)

	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(toAccountSummary(created, h.Store.PrimaryID())); err != nil {
		log.Printf("encode created account: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(buf.Bytes())
}

func (h *Handler) handleGetAccount(w http.ResponseWriter, r *http.Request) {
	accountID := r.PathValue("id")
	acc, ok := h.Store.Get(accountID)
	if !ok {
		writeJSONError(w, http.StatusNotFound, config.ErrAccountNotFound.Error())
		return
	}

	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(toAccountSummary(acc, h.Store.PrimaryID())); err != nil {
		log.Printf("encode account response: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(buf.Bytes())
}

func (h *Handler) handleUpdateAccount(w http.ResponseWriter, r *http.Request) {
	accountID := r.PathValue("id")

	type updateAccountRequest struct {
		Name         *string `json:"name,omitempty"`
		Token        *string `json:"token,omitempty"`
		RefreshToken *string `json:"refresh_token,omitempty"`
		Operator     *int    `json:"operator,omitempty"`
		Enabled      *bool   `json:"enabled,omitempty"`
		Primary      *bool   `json:"primary,omitempty"`
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxAccountBodyBytes)
	var req updateAccountRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}

	if req.Name == nil && req.Token == nil && req.RefreshToken == nil &&
		req.Operator == nil && req.Enabled == nil && req.Primary == nil {
		writeJSONError(w, http.StatusBadRequest, "no fields provided")
		return
	}

	updated, err := h.Store.Update(accountID, config.AccountPatch{
		Name:         req.Name,
		Token:        req.Token,
		RefreshToken: req.RefreshToken,
		Operator:     req.Operator,
		Enabled:      req.Enabled,
		Primary:      req.Primary,
	})
	if err != nil {
		writeJSONError(w, httpStatusForAccountErr(err), err.Error())
		return
	}

	if !updated.Enabled {
		h.clearAccountOwnership(accountID)
	}
	h.onAccountMutated(r.Context(), accountID, !updated.Enabled)

	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(toAccountSummary(updated, h.Store.PrimaryID())); err != nil {
		log.Printf("encode updated account: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(buf.Bytes())
}

func (h *Handler) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	accountID := r.PathValue("id")
	if err := h.Store.Delete(accountID); err != nil {
		writeJSONError(w, httpStatusForAccountErr(err), err.Error())
		return
	}
	h.clearAccountOwnership(accountID)
	h.onAccountMutated(r.Context(), accountID, true)
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleDeleteAccountForm(w http.ResponseWriter, r *http.Request) {
	accountID := r.PathValue("id")
	if err := h.Store.Delete(accountID); err != nil {
		if !errors.Is(err, config.ErrAccountNotFound) {
			log.Printf("delete account %s: %v", accountID, err)
		}
	} else {
		h.clearAccountOwnership(accountID)
		h.onAccountMutated(r.Context(), accountID, true)
	}
	http.Redirect(w, r, r.Header.Get("X-Ingress-Path")+"/", http.StatusSeeOther)
}

func (h *Handler) handleEnableAccount(w http.ResponseWriter, r *http.Request) {
	accountID := r.PathValue("id")
	enabled := true
	updated, err := h.Store.Update(accountID, config.AccountPatch{Enabled: &enabled})
	if err != nil {
		writeJSONError(w, httpStatusForAccountErr(err), err.Error())
		return
	}
	h.onAccountMutated(r.Context(), accountID, false)
	if wantsRedirect(r) {
		http.Redirect(w, r, r.Header.Get("X-Ingress-Path")+"/", http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(toAccountSummary(updated, h.Store.PrimaryID()))
}

func (h *Handler) handleDisableAccount(w http.ResponseWriter, r *http.Request) {
	accountID := r.PathValue("id")
	enabled := false
	updated, err := h.Store.Update(accountID, config.AccountPatch{Enabled: &enabled})
	if err != nil {
		writeJSONError(w, httpStatusForAccountErr(err), err.Error())
		return
	}
	h.clearAccountOwnership(accountID)
	h.onAccountMutated(r.Context(), accountID, true)
	if wantsRedirect(r) {
		http.Redirect(w, r, r.Header.Get("X-Ingress-Path")+"/", http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(toAccountSummary(updated, h.Store.PrimaryID()))
}

func (h *Handler) handleSetPrimaryAccount(w http.ResponseWriter, r *http.Request) {
	accountID := r.PathValue("id")
	if err := h.Store.SetPrimary(accountID); err != nil {
		writeJSONError(w, httpStatusForAccountErr(err), err.Error())
		return
	}
	if wantsRedirect(r) {
		http.Redirect(w, r, r.Header.Get("X-Ingress-Path")+"/", http.StatusSeeOther)
		return
	}
	acc, _ := h.Store.Get(accountID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(toAccountSummary(acc, h.Store.PrimaryID()))
}

func wantsRedirect(r *http.Request) bool {
	if r.URL.Query().Get("redirect") == "1" {
		return true
	}
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

func slugifyAccountID(id string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(id) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			if b.Len() >= 8 {
				break
			}
		}
	}
	if b.Len() == 0 {
		return "acc"
	}
	return b.String()
}
