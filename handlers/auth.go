package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ad/domru/config"
	"github.com/ad/domru/fcm"
	"github.com/ad/domru/go2rtc"
	"github.com/ad/domru/proptech"
	"github.com/google/uuid"
)

// RegisterRoutes attaches all HTTP handlers to mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", h.HomeHandler)
	mux.HandleFunc("GET /login", h.LoginHandler)
	mux.HandleFunc("POST /login", h.LoginHandler)
	mux.HandleFunc("POST /login/password", h.LoginPasswordHandler)
	mux.HandleFunc("POST /login/token", h.LoginTokenHandler)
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

func (h *Handler) storeLoginSession(sess *loginSession) string {
	h.loginMu.Lock()
	defer h.loginMu.Unlock()

	now := time.Now()
	for id, s := range h.loginSessions {
		if now.Sub(s.CreatedAt) > loginSessionTTL {
			delete(h.loginSessions, id)
		}
	}

	sessionID := uuid.New().String()
	cp := *sess
	cp.CreatedAt = now
	if len(sess.Accounts) > 0 {
		cp.Accounts = make([]Account, len(sess.Accounts))
		copy(cp.Accounts, sess.Accounts)
	}
	if len(sess.Contracts) > 0 {
		cp.Contracts = make([]proptech.Contract, len(sess.Contracts))
		copy(cp.Contracts, sess.Contracts)
	}
	if sess.Selected != nil {
		sel := *sess.Selected
		cp.Selected = &sel
	}
	if sess.SelectedContract != nil {
		selC := *sess.SelectedContract
		cp.SelectedContract = &selC
	}

	h.loginSessions[sessionID] = &cp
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
	if len(s.Accounts) > 0 {
		cp.Accounts = make([]Account, len(s.Accounts))
		copy(cp.Accounts, s.Accounts)
	}
	if len(s.Contracts) > 0 {
		cp.Contracts = make([]proptech.Contract, len(s.Contracts))
		copy(cp.Contracts, s.Contracts)
	}
	if s.Selected != nil {
		sel := *s.Selected
		cp.Selected = &sel
	}
	if s.SelectedContract != nil {
		selC := *s.SelectedContract
		cp.SelectedContract = &selC
	}
	return &cp, true
}

func (h *Handler) setLoginSessionSelected(sessionID string, account Account, contract *proptech.Contract) bool {
	h.loginMu.Lock()
	defer h.loginMu.Unlock()

	s, ok := h.loginSessions[sessionID]
	if !ok {
		return false
	}
	sel := account
	s.Selected = &sel
	if contract != nil {
		selC := *contract
		s.SelectedContract = &selC
	}
	return true
}

func (h *Handler) deleteLoginSession(sessionID string) {
	h.loginMu.Lock()
	defer h.loginMu.Unlock()
	delete(h.loginSessions, sessionID)
}

func escapeAuthPathSegment(s string) string {
	const upperHex = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(upperHex[c>>4])
			b.WriteByte(upperHex[c&0x0F])
		}
	}
	return b.String()
}

func contractToLegacyAccount(c proptech.Contract) Account {
	var subID int64
	if c.SubscriberID != "" {
		subID, _ = strconv.ParseInt(c.SubscriberID, 10, 64)
	}
	var placeID int64
	if c.PlaceID != nil {
		placeID = *c.PlaceID
	}
	return Account{
		OperatorID:   int64(c.OperatorID),
		SubscriberID: subID,
		AccountID:    c.AccountID,
		PlaceID:      placeID,
		Address:      c.Address,
		ProfileID:    c.ProfileID,
	}
}

func contractsToLegacyAccounts(contracts []proptech.Contract) []Account {
	out := make([]Account, 0, len(contracts))
	for _, c := range contracts {
		out = append(out, contractToLegacyAccount(c))
	}
	return out
}

func brandDisplayName(code string) string {
	if strings.EqualFold(strings.TrimSpace(code), proptech.BrandMyHome.Code) {
		return "Электронный город"
	}
	return "Дом.ру"
}

func operatorDisplayName(operatorID int) string {
	if b, ok := proptech.BrandForOperator(operatorID); ok {
		return brandDisplayName(b.Code)
	}
	return "Дом.ру"
}

func formatAuthError(err error) string {
	if err == nil {
		return ""
	}
	if proptech.IsServicePipeBlock(err) {
		return "Запрос заблокирован защитой оператора (ServicePipe WAF). Попробуйте позже или используйте вход по токену."
	}
	var authErr *proptech.AuthError
	if errors.As(err, &authErr) {
		switch authErr.Key {
		case proptech.AuthErrInvalidLogin:
			return "Некорректный номер телефона или номер договора."
		case proptech.AuthErrUnregistered:
			return "Номер телефона или договор не найден у оператора."
		case proptech.AuthErrInvalidPassword:
			return "Неверный пароль. Проверьте ввод и попробуйте снова."
		case proptech.AuthErrInvalidCode:
			return "Неверный код из SMS. Попробуйте ввести код ещё раз."
		case proptech.AuthErrLimitExceeded:
			return "Превышен лимит попыток. Подождите несколько минут и повторите."
		case proptech.AuthErrPlannedWork:
			return "На сервере оператора идут технические работы (502–504). Попробуйте позже."
		case proptech.AuthErrUnauthorized:
			return "Недействительный или истёкший токен авторизации (401)."
		case proptech.AuthErrOperatorRefused, proptech.AuthErrContractProblem:
			if authErr.OperatorMessage != "" {
				return "Оператор отклонил запрос: " + authErr.OperatorMessage
			}
			return "Оператор отклонил запрос авторизации."
		case proptech.AuthErrWAFBlocked:
			return "Запрос заблокирован защитой оператора (ServicePipe WAF). Попробуйте позже или используйте вход по токену."
		case proptech.AuthErrNoContracts:
			return "Для этого аккаунта не найдено активных адресов/договоров."
		case proptech.AuthErrUnknownAccount:
			return "Токен относится к нескольким абонентам; не удалось однозначно определить аккаунт."
		case proptech.AuthErrCannotConnect:
			return "Не удалось подключиться к серверу оператора. Проверьте доступ в интернет."
		default:
			if authErr.Status > 0 {
				return fmt.Sprintf("Ошибка авторизации (HTTP %d).", authErr.Status)
			}
			return "Не удалось выполнить авторизацию."
		}
	}

	var opErr *proptech.OperatorResponseError
	if errors.As(err, &opErr) {
		switch opErr.Status {
		case http.StatusBadRequest:
			return "Некорректные данные для входа (HTTP 400)."
		case http.StatusUnauthorized:
			return "Токен недействителен или истёк (HTTP 401)."
		case http.StatusTooManyRequests:
			return "Превышен лимит запросов (HTTP 429). Попробуйте позже."
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return "Сервер оператора временно недоступен. Попробуйте позже."
		default:
			return fmt.Sprintf("Оператор вернул ошибку HTTP %d.", opErr.Status)
		}
	}

	return "Не удалось выполнить вход. Проверьте данные и соединение с сетью."
}

func deriveNumericLogin(rawLogin, contractID, subscriberID string) int {
	tryParse := func(s string) (int, bool) {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			return 0, false
		}
		if v, err := strconv.Atoi(trimmed); err == nil && v > 0 {
			return v, true
		}
		var digits strings.Builder
		for i := 0; i < len(trimmed); i++ {
			if trimmed[i] >= '0' && trimmed[i] <= '9' {
				digits.WriteByte(trimmed[i])
			}
		}
		if digits.Len() > 0 {
			if v, err := strconv.Atoi(digits.String()); err == nil && v > 0 {
				return v, true
			}
		}
		return 0, false
	}

	for _, candidate := range []string{rawLogin, contractID, subscriberID} {
		if v, ok := tryParse(candidate); ok {
			return v
		}
	}

	h := fnv.New32a()
	_, _ = h.Write([]byte(rawLogin + "|" + contractID + "|" + subscriberID))
	v := int(h.Sum32() & 0x7fffffff)
	if v <= 0 {
		return 1
	}
	return v
}

func ingressPathFromRequest(r *http.Request) string {
	return strings.TrimRight(strings.TrimSpace(r.Header.Get("X-Ingress-Path")), "/")
}

// LoginHandler handles GET/POST /login for authorizing a new or existing account.
// Step 1 uses protocol 9.13.0 GET /auth/v2/login/{normalized} with NoRedirect:
//   - 200 (non-array): password flow -> password.html
//   - 200 (JSON array): legacy contract list -> accounts.html
//   - 300: multiple contracts -> accounts.html
//   - 307: single contract auto-selected -> requests SMS immediately -> sms.html
//   - 204 / 400 / WAF / error -> login.html with friendly Russian message
func (h *Handler) LoginHandler(w http.ResponseWriter, r *http.Request) {
	ingressPath := ingressPathFromRequest(r)
	activeTab := r.URL.Query().Get("tab")
	if activeTab != "token" {
		activeTab = "login"
	}

	var loginError string
	var phone string

	if r.Method == http.MethodPost {
		if err := r.ParseForm(); err != nil {
			loginError = "Не удалось прочитать данные формы"
		} else {
			phone = firstNonEmpty(r.FormValue("phone"), r.FormValue("login"))
			if phone == "" {
				loginError = "Введите номер телефона или номер договора"
			} else {
				norm := proptech.NormalizeLogin(phone)
				devUUID := uuid.New().String()
				dev := proptech.PickDevice(devUUID)
				preAuth := h.ProptechClient().WithCredentials(proptech.Credentials{
					UUID:   devUUID,
					Device: dev,
				})
				endpoint := "/auth/v2/login/" + escapeAuthPathSegment(norm)
				resp, err := preAuth.Get(r.Context(), endpoint, proptech.RequestOptions{NoRedirect: true})
				if err != nil {
					loginError = formatAuthError(err)
				} else {
					switch resp.StatusCode {
					case http.StatusOK:
						trimmed := bytes.TrimSpace(resp.Body)
						if len(trimmed) > 0 && trimmed[0] == '[' {
							var legacyAccounts []Account
							if json.Unmarshal(trimmed, &legacyAccounts) == nil && len(legacyAccounts) > 0 {
								sessionID := h.storeLoginSession(&loginSession{
									Phone:           phone,
									NormalizedLogin: norm,
									UUID:            devUUID,
									Device:          dev,
									Mode:            "legacy",
									Accounts:        legacyAccounts,
								})
								h.renderTemplate(w, "accounts.html", AccountsPageData{
									Accounts:      legacyAccounts,
									Phone:         phone,
									SessionID:     sessionID,
									HassioIngress: ingressPath,
								})
								return
							}
						}
						// Modern 9.13.0 HTTP 200 -> password flow.
						sessionID := h.storeLoginSession(&loginSession{
							Phone:           phone,
							NormalizedLogin: norm,
							UUID:            devUUID,
							Device:          dev,
							Mode:            "password",
						})
						h.renderTemplate(w, "password.html", PasswordPageData{
							Phone:         phone,
							SessionID:     sessionID,
							HassioIngress: ingressPath,
						})
						return

					case http.StatusNoContent:
						loginError = "Номер телефона или договор не найден у оператора."

					case http.StatusMultipleChoices:
						var contracts []proptech.Contract
						if err := json.Unmarshal(resp.Body, &contracts); err != nil || len(contracts) == 0 {
							loginError = "Оператор не вернул список договоров."
						} else {
							legacyAccounts := contractsToLegacyAccounts(contracts)
							sessionID := h.storeLoginSession(&loginSession{
								Phone:           phone,
								NormalizedLogin: norm,
								UUID:            devUUID,
								Device:          dev,
								Mode:            "sms",
								Contracts:       contracts,
								Accounts:        legacyAccounts,
							})
							h.renderTemplate(w, "accounts.html", AccountsPageData{
								Accounts:      legacyAccounts,
								Phone:         phone,
								SessionID:     sessionID,
								HassioIngress: ingressPath,
							})
							return
						}

					case http.StatusTemporaryRedirect:
						var contract proptech.Contract
						if err := json.Unmarshal(resp.Body, &contract); err != nil {
							loginError = "Не удалось прочитать договор из ответа оператора (307)."
						} else {
							legacyAcc := contractToLegacyAccount(contract)
							if err := preAuth.RequestSMSCode(r.Context(), norm, contract); err != nil {
								loginError = formatAuthError(err)
							} else {
								sessionID := h.storeLoginSession(&loginSession{
									Phone:            phone,
									NormalizedLogin:  norm,
									UUID:             devUUID,
									Device:           dev,
									Mode:             "sms",
									Contracts:        []proptech.Contract{contract},
									SelectedContract: &contract,
									Accounts:         []Account{legacyAcc},
									Selected:         &legacyAcc,
								})
								h.renderTemplate(w, "sms.html", SMSPageData{
									Phone:         phone,
									Index:         "0",
									SessionID:     sessionID,
									Address:       contract.Address,
									ContractID:    contract.AccountID,
									BrandLabel:    operatorDisplayName(contract.OperatorID),
									HassioIngress: ingressPath,
								})
								return
							}
						}

					default:
						loginError = fmt.Sprintf("Неожиданный ответ оператора (HTTP %d).", resp.StatusCode)
					}
				}
			}
		}
	}

	h.renderTemplate(w, "login.html", LoginPageData{
		LoginError:    loginError,
		Phone:         phone,
		ActiveTab:     activeTab,
		HassioIngress: ingressPath,
	})
}

// LoginPasswordHandler handles POST /login/password after step 1 returned HTTP 200.
func (h *Handler) LoginPasswordHandler(w http.ResponseWriter, r *http.Request) {
	ingressPath := ingressPathFromRequest(r)

	if err := r.ParseForm(); err != nil {
		h.renderTemplate(w, "password.html", PasswordPageData{
			HassioIngress: ingressPath,
			LoginError:    "Не удалось прочитать данные формы",
		})
		return
	}

	sessionID := strings.TrimSpace(r.FormValue("session"))
	phone := strings.TrimSpace(r.FormValue("phone"))
	password := r.FormValue("password")

	sess, ok := h.getLoginSession(sessionID)
	if !ok || sess.Mode != "password" {
		h.renderTemplate(w, "login.html", LoginPageData{
			Phone:         phone,
			ActiveTab:     "login",
			HassioIngress: ingressPath,
			LoginError:    "Сессия авторизации истекла, начните вход заново",
		})
		return
	}

	if password == "" {
		h.renderTemplate(w, "password.html", PasswordPageData{
			Phone:         sess.Phone,
			SessionID:     sessionID,
			HassioIngress: ingressPath,
			LoginError:    "Введите пароль",
		})
		return
	}

	pt := h.ProptechClient().WithCredentials(proptech.Credentials{
		UUID:   sess.UUID,
		Device: sess.Device,
	})
	tokens, err := pt.VerifyPassword(r.Context(), sess.NormalizedLogin, password)
	if err != nil {
		h.renderTemplate(w, "password.html", PasswordPageData{
			Phone:         sess.Phone,
			SessionID:     sessionID,
			HassioIngress: ingressPath,
			LoginError:    formatAuthError(err),
		})
		return
	}

	if strings.TrimSpace(tokens.AccessToken) == "" {
		h.renderTemplate(w, "password.html", PasswordPageData{
			Phone:         sess.Phone,
			SessionID:     sessionID,
			HassioIngress: ingressPath,
			LoginError:    "Оператор не вернул access_token",
		})
		return
	}

	operatorID := tokens.OperatorID
	brandCode := ""
	if b, ok := proptech.BrandForOperator(operatorID); ok {
		brandCode = b.Code
	}
	var subscriberID, contractID, name string

	// Resolve subscriber, operator/brand, and human-friendly place address.
	authCreds := proptech.Credentials{
		AccessToken:  tokens.AccessToken,
		RefreshToken: tokens.RefreshToken,
		OperatorID:   operatorID,
		UUID:         sess.UUID,
		Device:       sess.Device,
	}
	if subInfo, subErr := h.ProptechClient().WithCredentials(authCreds).QueryLoginSubscriber(r.Context()); subErr == nil && subInfo != nil {
		subscriberID = subInfo.Subscriber.ID
		contractID = subInfo.Subscriber.AccountID
		if subInfo.OperatorID > 0 {
			operatorID = subInfo.OperatorID
		}
		if subInfo.Brand != nil && subInfo.Brand.Code != "" {
			brandCode = subInfo.Brand.Code
		}
		for _, sp := range subInfo.Places {
			if sp.Place != nil && sp.Place.Address != nil && strings.TrimSpace(sp.Place.Address.VisibleAddress) != "" {
				name = strings.TrimSpace(sp.Place.Address.VisibleAddress)
				break
			}
		}
		if name == "" && strings.TrimSpace(subInfo.Subscriber.Name) != "" {
			name = strings.TrimSpace(subInfo.Subscriber.Name)
		}
	}

	if brandCode == "" {
		if b, ok := proptech.BrandForOperator(operatorID); ok {
			brandCode = b.Code
		}
	}
	if contractID == "" && sess.NormalizedLogin != "" {
		contractID = sess.NormalizedLogin
	}
	loginNum := deriveNumericLogin(sess.Phone, contractID, subscriberID)
	if name == "" {
		name = fmt.Sprintf("Account %d", loginNum)
	}

	saved, err := h.Store.UpsertFromLogin(config.Account{
		Name:               name,
		ContractID:         contractID,
		Login:              loginNum,
		Operator:           operatorID,
		Token:              tokens.AccessToken,
		RefreshToken:       tokens.RefreshToken,
		UUID:               sess.UUID,
		Enabled:            true,
		Brand:              brandCode,
		SubscriberID:       subscriberID,
		DeviceManufacturer: sess.Device.Manufacturer,
		DeviceModel:        sess.Device.Model,
	})
	if err != nil {
		log.Printf("failed to save password-authenticated account: %v", err)
		h.renderTemplate(w, "password.html", PasswordPageData{
			Phone:         sess.Phone,
			SessionID:     sessionID,
			HassioIngress: ingressPath,
			LoginError:    "Не удалось сохранить аккаунт",
		})
		return
	}

	h.deleteLoginSession(sessionID)
	h.onAccountMutated(r.Context(), saved.ID, false)
	http.Redirect(w, r, ingressPath+"/", http.StatusSeeOther)
}

// LoginTokenHandler handles POST /login/token for direct access_token login.
func (h *Handler) LoginTokenHandler(w http.ResponseWriter, r *http.Request) {
	ingressPath := ingressPathFromRequest(r)

	if err := r.ParseForm(); err != nil {
		h.renderTemplate(w, "login.html", LoginPageData{
			ActiveTab:     "token",
			TokenError:    "Не удалось прочитать данные формы",
			HassioIngress: ingressPath,
		})
		return
	}

	rawToken := strings.TrimSpace(r.FormValue("token"))
	if len(rawToken) > 7 && strings.EqualFold(rawToken[:7], "Bearer ") {
		rawToken = strings.TrimSpace(rawToken[7:])
	}
	refreshToken := strings.TrimSpace(r.FormValue("refresh_token"))
	customName := strings.TrimSpace(r.FormValue("name"))

	if rawToken == "" {
		h.renderTemplate(w, "login.html", LoginPageData{
			ActiveTab:     "token",
			TokenError:    "Введите access_token",
			HassioIngress: ingressPath,
		})
		return
	}

	devUUID := uuid.New().String()
	dev := proptech.PickDevice(devUUID)
	pt := h.ProptechClient().WithCredentials(proptech.Credentials{
		AccessToken:  rawToken,
		RefreshToken: refreshToken,
		UUID:         devUUID,
		Device:       dev,
	})

	subInfo, err := pt.QueryLoginSubscriber(r.Context())
	if err != nil {
		h.renderTemplate(w, "login.html", LoginPageData{
			ActiveTab:     "token",
			TokenError:    formatAuthError(err),
			HassioIngress: ingressPath,
		})
		return
	}

	operatorID := subInfo.OperatorID
	brandCode := ""
	if subInfo.Brand != nil {
		brandCode = subInfo.Brand.Code
	} else if b, ok := proptech.BrandForOperator(operatorID); ok {
		brandCode = b.Code
	}

	subscriberID := subInfo.Subscriber.ID
	contractID := subInfo.Subscriber.AccountID
	name := customName
	if name == "" {
		for _, sp := range subInfo.Places {
			if sp.Place != nil && sp.Place.Address != nil && strings.TrimSpace(sp.Place.Address.VisibleAddress) != "" {
				name = strings.TrimSpace(sp.Place.Address.VisibleAddress)
				break
			}
		}
	}
	if name == "" && strings.TrimSpace(subInfo.Subscriber.Name) != "" {
		name = strings.TrimSpace(subInfo.Subscriber.Name)
	}

	loginNum := deriveNumericLogin("", contractID, subscriberID)
	if name == "" {
		name = fmt.Sprintf("Account %d", loginNum)
	}

	saved, err := h.Store.UpsertFromLogin(config.Account{
		Name:               name,
		ContractID:         contractID,
		Login:              loginNum,
		Operator:           operatorID,
		Token:              rawToken,
		RefreshToken:       refreshToken,
		UUID:               devUUID,
		Enabled:            true,
		Brand:              brandCode,
		SubscriberID:       subscriberID,
		DeviceManufacturer: dev.Manufacturer,
		DeviceModel:        dev.Model,
	})
	if err != nil {
		log.Printf("failed to save token-authenticated account: %v", err)
		h.renderTemplate(w, "login.html", LoginPageData{
			ActiveTab:     "token",
			TokenError:    "Не удалось сохранить аккаунт",
			HassioIngress: ingressPath,
		})
		return
	}

	h.onAccountMutated(r.Context(), saved.ID, false)
	http.Redirect(w, r, ingressPath+"/", http.StatusSeeOther)
}

// LoginAddressHandler selects a Dom.ru contract/address and requests an SMS code.
func (h *Handler) LoginAddressHandler(w http.ResponseWriter, r *http.Request) {
	ingressPath := ingressPathFromRequest(r)

	var loginError, phone, index, sessionID, address, contractID, brandLabel string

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
			address = account.Address
			contractID = account.AccountID
			brandLabel = operatorDisplayName(int(account.OperatorID))

			var selectedContract *proptech.Contract
			if accountIndex < len(sess.Contracts) {
				c := sess.Contracts[accountIndex]
				selectedContract = &c
			}
			h.setLoginSessionSelected(sessionID, account, selectedContract)

			if sess.Mode == "legacy" || selectedContract == nil {
				result, err := h.RequestCode(r.Context(), phone, account, sess.UUID)
				if err != nil {
					loginError = fmt.Sprintf("loginAddress error: %v", err)
				} else if !result {
					loginError = "Error on sms send"
				}
			} else {
				pt := h.ProptechClient().WithCredentials(proptech.Credentials{
					UUID:   sess.UUID,
					Device: sess.Device,
				})
				if err := pt.RequestSMSCode(r.Context(), sess.NormalizedLogin, *selectedContract); err != nil {
					loginError = formatAuthError(err)
				}
			}
		}
	}

	if loginError != "" {
		log.Println("loginAddress failed")
	}

	data := SMSPageData{
		Phone:         phone,
		Index:         index,
		SessionID:     sessionID,
		Address:       address,
		ContractID:    contractID,
		BrandLabel:    brandLabel,
		HassioIngress: ingressPath,
		LoginError:    loginError,
	}
	h.renderTemplate(w, "sms.html", data)
}

// LoginSMSHandler confirms the SMS code and persists the account into Store.
func (h *Handler) LoginSMSHandler(w http.ResponseWriter, r *http.Request) {
	ingressPath := ingressPathFromRequest(r)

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
			if idx < len(sess.Contracts) {
				selC := sess.Contracts[idx]
				sess.SelectedContract = &selC
			}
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

	smsPageBase := SMSPageData{
		Phone:         sess.Phone,
		Index:         index,
		SessionID:     sessionID,
		Address:       sess.Selected.Address,
		ContractID:    sess.Selected.AccountID,
		BrandLabel:    operatorDisplayName(int(sess.Selected.OperatorID)),
		HassioIngress: ingressPath,
	}

	if code == "" {
		smsPageBase.LoginError = "Введите код из SMS"
		h.renderTemplate(w, "sms.html", smsPageBase)
		return
	}

	var (
		access       string
		refresh      string
		operatorID   = int(sess.Selected.OperatorID)
		subscriberID string
		brandCode    string
	)

	if sess.Mode == "legacy" || sess.SelectedContract == nil {
		var err error
		access, refresh, err = h.SendCode(r.Context(), sess, code)
		if err != nil {
			log.Printf("sms confirmation failed")
			smsPageBase.LoginError = err.Error()
			h.renderTemplate(w, "sms.html", smsPageBase)
			return
		}
		if sess.Selected.SubscriberID > 0 {
			subscriberID = strconv.FormatInt(sess.Selected.SubscriberID, 10)
		}
	} else {
		pt := h.ProptechClient().WithCredentials(proptech.Credentials{
			UUID:   sess.UUID,
			Device: sess.Device,
		})
		tokens, err := pt.VerifySMSCode(r.Context(), sess.NormalizedLogin, *sess.SelectedContract, code)
		if err != nil {
			smsPageBase.LoginError = formatAuthError(err)
			h.renderTemplate(w, "sms.html", smsPageBase)
			return
		}
		access = tokens.AccessToken
		refresh = tokens.RefreshToken
		if tokens.OperatorID > 0 {
			operatorID = tokens.OperatorID
		}
		subscriberID = sess.SelectedContract.SubscriberID
	}

	if b, ok := proptech.BrandForOperator(operatorID); ok {
		brandCode = b.Code
	}

	loginNum := deriveNumericLogin(sess.Phone, sess.Selected.AccountID, subscriberID)
	name := strings.TrimSpace(sess.Selected.Address)
	if name == "" {
		name = fmt.Sprintf("Account %d", loginNum)
	}

	saved, err := h.Store.UpsertFromLogin(config.Account{
		Name:               name,
		ContractID:         sess.Selected.AccountID,
		Login:              loginNum,
		Operator:           operatorID,
		Token:              access,
		RefreshToken:       refresh,
		UUID:               sess.UUID,
		Enabled:            true,
		Brand:              brandCode,
		SubscriberID:       subscriberID,
		DeviceManufacturer: sess.Device.Manufacturer,
		DeviceModel:        sess.Device.Model,
	})
	if err != nil {
		log.Printf("failed to save authenticated account: %v", err)
		smsPageBase.LoginError = fmt.Sprintf("Не удалось сохранить аккаунт: %v", err)
		h.renderTemplate(w, "sms.html", smsPageBase)
		return
	}

	h.deleteLoginSession(sessionID)
	h.onAccountMutated(r.Context(), saved.ID, false)
	http.Redirect(w, r, ingressPath+"/", http.StatusSeeOther)
}

func fcmBadge(acc config.Account, st *fcm.Status) (phase string, connected bool, badgeClass, badgeLabel, notice string) {
	if !acc.Enabled || !acc.IsFCMEnabled() {
		return "disabled", false, "badge-muted", "FCM выключен", ""
	}
	if st == nil {
		return "idle", false, "badge-muted", "FCM не запущен", "Аддон пока не принимает уведомления о звонках через FCM."
	}
	phase = string(st.Phase)
	switch {
	case st.Connected && !st.BindingPending:
		return phase, true, "badge-active", "FCM подключён", ""
	case st.Connected:
		return phase, true, "badge-warn", "FCM ждёт привязки", "Аддон подключился к Google, но оператор ещё не подтвердил привязку для уведомлений о звонках."
	case st.Phase == "open":
		notice = "Аддон приостановил подключение после нескольких ошибок. "
		if st.NextProbeAt != nil {
			notice += "Следующая попытка " + st.NextProbeAt.UTC().Format("02.01 в 15:04 UTC") + "."
		} else {
			notice += "Аддон повторит попытку автоматически."
		}
		return phase, false, "badge-warn", "FCM на паузе", "Уведомления о звонках через FCM недоступны. " + notice
	case st.LastErrorClass == "checkin_error" || st.LastErrorClass == "gcm_register_error" || st.LastErrorClass == "fis_error" || st.LastErrorClass == "fcm_register_error":
		return phase, false, "badge-disabled", "Ошибка регистрации FCM", "Аддон не смог зарегистрироваться в Google для получения уведомлений о звонках. Он повторит попытку автоматически."
	case st.LastErrorClass != "" || phase == "suspect" || phase == "verifying":
		return phase, false, "badge-warn", "FCM нет связи", "Уведомления о звонках через FCM недоступны. Аддон повторит попытку автоматически."
	default:
		return phase, false, "badge-info", "FCM подключается", ""
	}
}

func (h *Handler) toAccountUISummary(acc config.Account, primaryID string) AccountUISummary {
	brand := h.brandForAccount(acc)
	phase, connected, badgeClass, badgeLabel, _ := fcmBadge(acc, h.fcmStatusForAccount(acc.ID))
	return AccountUISummary{
		AccountSummary: toAccountSummary(acc, primaryID),
		BrandCode:      brand.Code,
		BrandLabel:     brandDisplayName(brand.Code),
		FCMEnabled:     acc.IsFCMEnabled(),
		FCMPhase:       phase,
		FCMConnected:   connected,
		FCMBadgeClass:  badgeClass,
		FCMBadgeLabel:  badgeLabel,
		SIPEnabled:     acc.IsSIPEnabled(),
	}
}

// HomeHandler renders the multi-account dashboard at /.
func (h *Handler) HomeHandler(w http.ResponseWriter, r *http.Request) {
	ingressPath := ingressPathFromRequest(r)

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
	summaries := make([]AccountUISummary, 0, len(allAccounts))
	enabledAccounts := make([]config.Account, 0, len(allAccounts))
	for _, acc := range allAccounts {
		summaries = append(summaries, h.toAccountUISummary(acc, primaryID))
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

	settings := h.Store.Settings()
	maskedSettings := buildMaskedSettingsResponse(settings)

	data := HomePageData{
		Version:       appVersion,
		HassioIngress: ingressPath,
		IsIngress:     strings.TrimSpace(ingressPath) != "",
		HostIP:        hostIP,
		Port:          strconv.Itoa(h.Store.Port()),
		APIKeyEnabled: settings.APIKey != "",
		Settings:      maskedSettings,
		Accounts:      dashboards,
		AllAccounts:   summaries,
	}

	h.renderTemplate(w, "home.html", data)
}

func formatMoney(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func cameraSourceLabel(src string) string {
	switch src {
	case proptech.CameraSourceIntercom:
		return "Домофон"
	case proptech.CameraSourcePlace:
		return "Квартира"
	case proptech.CameraSourcePublic:
		return "Двор / Общая"
	case proptech.CameraSourceNeighbor:
		return "Соседний подъезд"
	default:
		return "Камера"
	}
}

func (h *Handler) fetchAccountDashboard(ctx context.Context, acc config.Account, isPrimary bool) AccountDashboard {
	brand := h.brandForAccount(acc)
	phase, connected, badgeClass, badgeLabel, notice := fcmBadge(acc, h.fcmStatusForAccount(acc.ID))

	dash := AccountDashboard{
		Account: toAccountSummary(acc, func() string {
			if isPrimary {
				return acc.ID
			}
			return ""
		}()),
		BrandCode:     brand.Code,
		BrandLabel:    brandDisplayName(brand.Code),
		FCMEnabled:    acc.IsFCMEnabled(),
		FCMPhase:      phase,
		FCMConnected:  connected,
		FCMBadgeClass: badgeClass,
		FCMBadgeLabel: badgeLabel,
		FCMNotice:     notice,
		SIPEnabled:    acc.IsSIPEnabled(),
		IsPrimary:     isPrimary,
		Slug:          slugifyAccountID(acc.ID),
	}

	// Try modern v2 9.13.0 endpoints first.
	v2Places, v2Err := withProptechRefresh(ctx, h, acc, func(creds proptech.Credentials) ([]proptech.SubscriberPlace, error) {
		return h.ProptechClient().QueryPlaces(ctx, creds, "")
	})
	if v2Err == nil {
		h.populateV2AccountDashboard(ctx, acc, v2Places, &dash)
		return dash
	}

	// Only fall back when the operator does not support the modern endpoint.
	status := proptech.ErrorStatus(v2Err)
	if !proptech.IsServicePipeBlock(v2Err) && (status == http.StatusNotFound || status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented) {
		h.populateLegacyAccountDashboard(ctx, acc, &dash)
	} else {
		dash.Error = dashboardError(v2Err)
	}
	return dash
}

func dashboardError(err error) string {
	status := proptech.ErrorStatus(err)
	if proptech.IsServicePipeBlock(err) {
		return fmt.Sprintf("Защита оператора ServicePipe заблокировала запрос (HTTP %d). Попробуйте позже.", status)
	}
	switch status {
	case http.StatusUnauthorized, http.StatusConflict:
		return fmt.Sprintf("Оператор не подтвердил авторизацию (HTTP %d). Войдите в аккаунт заново.", status)
	case http.StatusForbidden:
		return "Оператор отказал в доступе (HTTP 403)."
	case http.StatusTooManyRequests:
		return "Слишком много запросов (HTTP 429). Попробуйте позже."
	case 0:
		var syntax *json.SyntaxError
		var mismatch *json.UnmarshalTypeError
		if errors.As(err, &syntax) || errors.As(err, &mismatch) {
			return "Не удалось распознать ответ оператора. Попробуйте позже."
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return "Оператор не ответил вовремя. Попробуйте позже."
		}
		return "Не удалось получить данные от оператора. Проверьте подключение к интернету."
	default:
		return fmt.Sprintf("Оператор вернул ошибку HTTP %d. Попробуйте позже.", status)
	}
}

func (h *Handler) populateV2AccountDashboard(ctx context.Context, acc config.Account, v2Places []proptech.SubscriberPlace, dash *AccountDashboard) {
	h.recordV2Places(acc.ID, v2Places)

	var g2Client *go2rtc.Client
	if h.isGo2RTCEnabled() {
		g2Client = h.StreamManager().Client()
	}

	places := make([]DashboardPlace, len(v2Places))
	perPlaceCams := make([][]proptech.AggregatedCamera, len(v2Places))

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

	for i, sp := range v2Places {
		if sp.Place == nil || sp.Place.ID <= 0 {
			continue
		}
		placeID := sp.Place.ID
		placeIDStr := strconv.FormatInt(placeID, 10)
		addr := fmt.Sprintf("Адрес #%d", placeID)
		if sp.Place.Address != nil && strings.TrimSpace(sp.Place.Address.VisibleAddress) != "" {
			addr = strings.TrimSpace(sp.Place.Address.VisibleAddress)
		}

		places[i] = DashboardPlace{
			ID:       placeID,
			Address:  addr,
			Blocked:  sp.Blocked,
			Provider: sp.Provider,
		}

		wg.Add(4)
		// 1. Finances (nullable amountSum)
		go func(idx int, pid string) {
			defer wg.Done()
			bal, err := withProptechRefresh(ctx, h, acc, func(creds proptech.Credentials) (*proptech.BalanceInfo, error) {
				return h.ProptechClient().QueryBalance(ctx, creds, pid)
			})
			if err != nil {
				return
			}
			if bal != nil {
				df := DashboardFinances{
					Available:   true,
					Blocked:     bal.Blocked,
					BlockType:   bal.BlockType,
					BalanceText: "—",
					TargetDate:  bal.TargetDate,
					Company:     bal.Company,
					DaysToBlock: bal.DaysToBlock,
				}
				if bal.Balance != nil {
					df.BalanceText = formatMoney(*bal.Balance)
				}
				if bal.AmountSum != nil {
					df.AmountSumText = formatMoney(*bal.AmountSum)
				}
				mu.Lock()
				places[idx].Finances = df
				mu.Unlock()
			}
		}(i, placeIDStr)

		// 2. Access Controls (multi-entrance)
		go func(idx int, pid string) {
			defer wg.Done()
			controls, err := withProptechRefresh(ctx, h, acc, func(creds proptech.Credentials) ([]proptech.AccessControl, error) {
				return h.ProptechClient().QueryAccessControls(ctx, creds, pid)
			})
			if err != nil {
				addErr("Точки доступа. " + dashboardError(err))
				return
			}
			h.recordV2AccessControls(acc.ID, pid, controls)
			out := make([]DashboardAccessControl, 0, len(controls))
			for _, ac := range controls {
				dac := DashboardAccessControl{
					ID:               ac.ID,
					Name:             ac.Name,
					AllowOpen:        ac.AllowOpen,
					ExternalCameraID: ac.ExternalCameraID,
				}
				if dac.Name == "" {
					dac.Name = fmt.Sprintf("Домофон #%d", ac.ID)
				}
				for _, ent := range ac.Entrances {
					eName := ent.Name
					if eName == "" {
						eName = fmt.Sprintf("Вход #%d", ent.ID)
					}
					dac.Entrances = append(dac.Entrances, DashboardEntrance{
						ID:               ent.ID,
						Name:             eName,
						AllowOpen:        ent.AllowOpen,
						ExternalCameraID: ent.ExternalCameraID,
					})
				}
				out = append(out, dac)
			}
			mu.Lock()
			places[idx].AccessControls = out
			mu.Unlock()
		}(i, placeIDStr)

		// 3. Full Camera Discovery (intercom/place/public/neighbor + hidden)
		go func(idx int, pid string) {
			defer wg.Done()
			cams, complete, err := h.discoverCameraSources(ctx, acc, pid)
			mu.Lock()
			if err != nil || !complete {
				dash.CamerasIncomplete = true
			}
			perPlaceCams[idx] = cams
			mu.Unlock()
		}(i, placeIDStr)

		// 4. DND
		go func(idx int, pid string) {
			defer wg.Done()
			items, err := withProptechRefresh(ctx, h, acc, func(creds proptech.Credentials) ([]proptech.DNDItem, error) {
				return h.ProptechClient().QueryDND(ctx, creds, pid)
			})
			if err != nil || len(items) == 0 {
				return
			}
			dndItems := make([]DashboardDNDItem, 0, len(items))
			rootOn := false
			for _, it := range items {
				isRoot := it.Type == proptech.DNDTypeRoot
				if isRoot {
					rootOn = it.Status
				}
				name := it.Name
				if name == "" {
					switch it.Type {
					case proptech.DNDTypeRoot:
						name = "Не беспокоить (общий)"
					case proptech.DNDTypeIntercomCalls:
						name = "Звонки с домофона"
					case proptech.DNDTypeManagementCompanyCalls:
						name = "Звонки от УК"
					default:
						name = it.Type
					}
				}
				dndItems = append(dndItems, DashboardDNDItem{
					Type:     it.Type,
					Name:     name,
					Hint:     it.Hint,
					Status:   it.Status,
					Editable: it.Editable,
					IsRoot:   isRoot,
				})
			}
			mu.Lock()
			places[idx].DND = dndItems
			places[idx].DNDRootOn = rootOn
			mu.Unlock()
		}(i, placeIDStr)
	}
	wg.Wait()

	var validPlaces []DashboardPlace
	var combinedCams []proptech.AggregatedCamera
	for i, p := range places {
		if p.ID > 0 {
			validPlaces = append(validPlaces, p)
		}
		combinedCams = append(combinedCams, perPlaceCams[i]...)
	}

	deduped := proptech.DedupeCameras(combinedCams)
	dashCams := make([]DashboardCamera, 0, len(deduped))
	for _, cam := range deduped {
		dc := DashboardCamera{
			ID:               cam.ID,
			Name:             cam.Name,
			PlaceID:          cam.PlaceID,
			Source:           cam.Source,
			SourceLabel:      cameraSourceLabel(cam.Source),
			Hidden:           cam.Hidden,
			Archive:          cam.Archive,
			PreviewAvailable: cam.PreviewAvailable,
		}
		if dc.Name == "" {
			dc.Name = "Камера " + cam.ID
		}
		if g2Client != nil && cam.ID != "" {
			sname := go2rtc.StreamName(cam.ID)
			dc.Go2RTCStream = sname
			dc.RTSPURL = g2Client.SanitizedRTSPURL(sname)
		}
		dashCams = append(dashCams, dc)
	}

	dash.Places = validPlaces
	dash.Cameras = dashCams
	if len(dashCams) > 0 {
		dash.FirstCameraID = dashCams[0].ID
	}
	if len(errMessages) > 0 {
		dash.Error = strings.Join(errMessages, "; ")
	}
}

// Keep legacy HTTP routes unchanged while checking status before decoding dashboard data.
func (h *Handler) legacyDashboardGet(ctx context.Context, acc config.Account, path string, dst any) error {
	status, body, err := h.doAccountRequest(ctx, acc, http.MethodGet, h.apiURL(path), nil, 0, "application/json; charset=UTF-8")
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return &proptech.OperatorResponseError{Status: status, Method: http.MethodGet, Endpoint: path}
	}
	return json.Unmarshal(body, dst)
}

func (h *Handler) populateLegacyAccountDashboard(ctx context.Context, acc config.Account, dash *AccountDashboard) {
	var legacyPl Places
	var legacyCams Cameras
	var legacyFin *Finances
	var wg sync.WaitGroup
	var placesErr, camsErr, finErr error
	wg.Go(func() { placesErr = h.legacyDashboardGet(ctx, acc, API_SUBSCRIBER_PLACES, &legacyPl) })
	wg.Go(func() { camsErr = h.legacyDashboardGet(ctx, acc, API_CAMERAS, &legacyCams) })
	wg.Go(func() { finErr = h.legacyDashboardGet(ctx, acc, API_FINANCES, &legacyFin) })
	wg.Wait()

	if placesErr == nil {
		h.recordPlaces(acc.ID, legacyPl)
	} else {
		legacyPl = Places{}
	}
	if camsErr == nil {
		h.recordCameras(acc.ID, legacyCams)
	} else {
		legacyCams = Cameras{}
		dash.CamerasIncomplete = true
	}
	if finErr != nil {
		legacyFin = nil
	}

	var errMessages []string
	for _, err := range []error{placesErr, camsErr, finErr} {
		if err != nil {
			msg := dashboardError(err)
			if !slices.Contains(errMessages, msg) {
				errMessages = append(errMessages, msg)
			}
		}
	}

	if legacyFin != nil {
		dash.Finances = DashboardFinances{
			Available:   true,
			Blocked:     legacyFin.Blocked,
			BlockType:   legacyFin.BlockType,
			BalanceText: formatMoney(legacyFin.Balance),
		}
	}

	for _, p := range legacyPl.Data {
		dp := DashboardPlace{
			ID:      int64(p.Place.ID),
			Address: p.Place.Address.VisibleAddress,
			Blocked: p.Blocked,
			Legacy:  true,
		}
		for _, ac := range p.Place.AccessControls {
			dp.AccessControls = append(dp.AccessControls, DashboardAccessControl{
				ID:        int64(ac.ID),
				Name:      ac.Name,
				AllowOpen: true,
			})
		}
		dash.Places = append(dash.Places, dp)
	}

	for _, cam := range legacyCams.Data {
		idStr := strconv.Itoa(cam.ID)
		dash.Cameras = append(dash.Cameras, DashboardCamera{
			ID:          idStr,
			Name:        cam.Name,
			Source:      "legacy",
			SourceLabel: "Камера",
		})
	}
	if len(dash.Cameras) > 0 {
		dash.FirstCameraID = dash.Cameras[0].ID
	}
	if len(errMessages) > 0 {
		dash.Error = strings.Join(errMessages, "; ")
	}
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
	http.Redirect(w, r, ingressPathFromRequest(r)+"/", http.StatusSeeOther)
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
		http.Redirect(w, r, ingressPathFromRequest(r)+"/", http.StatusSeeOther)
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
		http.Redirect(w, r, ingressPathFromRequest(r)+"/", http.StatusSeeOther)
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
		http.Redirect(w, r, ingressPathFromRequest(r)+"/", http.StatusSeeOther)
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
