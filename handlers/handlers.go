package handlers

import (
	"bytes"
	"compress/gzip"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ad/domru/config"
	"github.com/ad/domru/proptech"
)

const (
	defaultRequestTimeout = 30 * time.Second
	loginSessionTTL       = 15 * time.Minute
	maxAccountBodyBytes   = 1 << 20 // 1 MiB
)

var ErrTokenExpired = errors.New("token can't be refreshed")

type loginSession struct {
	Phone            string
	NormalizedLogin  string
	UUID             string
	Device           proptech.DeviceProfile
	Mode             string // "password", "sms", "legacy"
	Contracts        []proptech.Contract
	SelectedContract *proptech.Contract
	Accounts         []Account
	Selected         *Account
	CreatedAt        time.Time
}

type Handler struct {
	Store      *config.Store
	TemplateFs embed.FS

	httpClient *http.Client
	apiBaseURL string
	haNetURL   string

	templates *template.Template

	loginMu       sync.Mutex
	loginSessions map[string]*loginSession

	ownerMu      sync.RWMutex
	placeOwners  map[string]string
	cameraOwners map[string]string

	refreshMu    sync.Mutex
	refreshLocks map[string]*sync.Mutex

	v2 *v2Runtime
}

func NewHandlers(store *config.Store, templateFs embed.FS) *Handler {
	tmpl, err := template.ParseFS(templateFs, "templates/*.html")
	if err != nil {
		log.Fatalf("failed to parse embedded templates: %v", err)
	}

	return &Handler{
		Store:      store,
		TemplateFs: templateFs,
		httpClient: &http.Client{
			Timeout: defaultRequestTimeout,
		},
		apiBaseURL:    "https://" + API_HOST,
		haNetURL:      API_HA_NETWORK,
		templates:     tmpl,
		loginSessions: make(map[string]*loginSession),
		placeOwners:   make(map[string]string),
		cameraOwners:  make(map[string]string),
		refreshLocks:  make(map[string]*sync.Mutex),
		v2:            newV2Runtime(),
	}
}

// SetHTTPClient replaces the HTTP client used for upstream requests (primarily for tests).
func (h *Handler) SetHTTPClient(client *http.Client) {
	if client != nil {
		h.httpClient = client
		h.syncProptechTransportLocked()
	}
}

// SetAPIBaseURL overrides the Dom.ru API base URL (primarily for tests).
func (h *Handler) SetAPIBaseURL(baseURL string) {
	h.apiBaseURL = strings.TrimRight(baseURL, "/")
	h.syncProptechTransportLocked()
}

// SetHANetworkURL overrides the Home Assistant supervisor URL (primarily for tests).
func (h *Handler) SetHANetworkURL(rawURL string) {
	h.haNetURL = rawURL
}

func (h *Handler) apiURL(path string) string {
	return h.apiBaseURL + path
}

func (h *Handler) accountRefreshLock(accountID string) *sync.Mutex {
	h.refreshMu.Lock()
	defer h.refreshMu.Unlock()
	mu, ok := h.refreshLocks[accountID]
	if !ok {
		mu = &sync.Mutex{}
		h.refreshLocks[accountID] = mu
	}
	return mu
}

// doAccountRequest sends an authenticated request for acc using per-request
// headers (never mutating shared http.Client or Transport state). If the
// upstream responds with 409 Conflict and the account has a refresh token, it
// refreshes the account's token once (serialized per account) and retries.
func (h *Handler) doAccountRequest(
	ctx context.Context,
	acc config.Account,
	method string,
	urlStr string,
	bodyBytes []byte,
	placeID int64,
	contentType string,
) (int, []byte, error) {
	status, body, err := h.execAccountRequest(ctx, acc, method, urlStr, bodyBytes, placeID, contentType)
	if err != nil {
		return status, body, err
	}

	if status == http.StatusConflict && acc.ID != "" && acc.RefreshToken != "" {
		refreshedAcc, refreshErr := h.refreshAccountOnConflict(ctx, acc)
		if refreshErr != nil {
			log.Printf("token refresh failed for account %s: %v", acc.ID, refreshErr)
			return status, body, nil
		}
		return h.execAccountRequest(ctx, refreshedAcc, method, urlStr, bodyBytes, placeID, contentType)
	}

	return status, body, nil
}

func (h *Handler) execAccountRequest(
	ctx context.Context,
	acc config.Account,
	method string,
	urlStr string,
	bodyBytes []byte,
	placeID int64,
	contentType string,
) (int, []byte, error) {
	reqCtx, cancel := context.WithTimeout(ctx, defaultRequestTimeout)
	defer cancel()

	var bodyReader io.Reader
	if bodyBytes != nil {
		bodyReader = bytes.NewReader(bodyBytes)
	}

	req, err := http.NewRequestWithContext(reqCtx, method, urlStr, bodyReader)
	if err != nil {
		return 0, nil, err
	}

	if h.apiBaseURL == "https://"+API_HOST {
		req.Host = API_HOST
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("User-Agent", GenerateUserAgent(acc.Operator, acc.UUID, placeID))
	req.Header.Set("Operator", strconv.Itoa(acc.Operator))
	req.Header.Set("Authorization", "Bearer "+acc.Token)

	resp, err := h.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			log.Printf("close response body: %v", closeErr)
		}
	}()

	body, err := ReadResponseBody(resp)
	if err != nil {
		return resp.StatusCode, nil, err
	}

	return resp.StatusCode, body, nil
}

func (h *Handler) refreshAccountOnConflict(ctx context.Context, staleAcc config.Account) (config.Account, error) {
	mu := h.accountRefreshLock(staleAcc.ID)
	mu.Lock()
	defer mu.Unlock()

	latest, ok := h.Store.Get(staleAcc.ID)
	if !ok {
		return config.Account{}, config.ErrAccountNotFound
	}
	// If another goroutine already refreshed the token, reuse it directly.
	if latest.Token != "" && latest.Token != staleAcc.Token {
		return latest, nil
	}

	access, refresh, err := h.RefreshAccount(ctx, latest)
	if err != nil {
		return config.Account{}, err
	}
	if err := h.Store.UpdateTokens(latest.ID, access, refresh); err != nil {
		return config.Account{}, fmt.Errorf("persist refreshed tokens: %w", err)
	}

	latest.Token = access
	latest.RefreshToken = refresh
	return latest, nil
}

// resolveAccount selects the target account for an incoming HTTP request:
// 1. Explicit ?accountID=<id> query parameter (404 if missing, 400 if disabled).
// 2. Cached owner of placeID or cameraID (populated by /places, /cameras, /).
// 3. Primary enabled account.
func (h *Handler) resolveAccount(r *http.Request, placeID, cameraID string) (config.Account, error) {
	if accountID := r.URL.Query().Get("accountID"); accountID != "" {
		acc, ok := h.Store.Get(accountID)
		if !ok {
			return config.Account{}, config.ErrAccountNotFound
		}
		if !acc.Enabled {
			return config.Account{}, config.ErrAccountDisabled
		}
		return acc, nil
	}

	if placeID != "" {
		if ownerID := h.ownerForPlace(placeID); ownerID != "" {
			if acc, ok := h.Store.Get(ownerID); ok && acc.Enabled {
				return acc, nil
			}
		}
	}

	if cameraID != "" {
		if ownerID := h.ownerForCamera(cameraID); ownerID != "" {
			if acc, ok := h.Store.Get(ownerID); ok && acc.Enabled {
				return acc, nil
			}
		}
	}

	acc, ok := h.Store.Primary()
	if !ok {
		return config.Account{}, config.ErrNoAccounts
	}
	return acc, nil
}

func (h *Handler) recordPlaces(accountID string, places Places) {
	if accountID == "" || len(places.Data) == 0 {
		return
	}
	h.ownerMu.Lock()
	defer h.ownerMu.Unlock()
	for _, p := range places.Data {
		if p.Place.ID > 0 {
			h.placeOwners[strconv.Itoa(p.Place.ID)] = accountID
		}
	}
}

func (h *Handler) recordCameras(accountID string, cameras Cameras) {
	if accountID == "" || len(cameras.Data) == 0 {
		return
	}
	h.ownerMu.Lock()
	defer h.ownerMu.Unlock()
	for _, c := range cameras.Data {
		if c.ID > 0 {
			h.cameraOwners[strconv.Itoa(c.ID)] = accountID
		}
	}
}

func (h *Handler) ownerForPlace(placeID string) string {
	h.ownerMu.RLock()
	defer h.ownerMu.RUnlock()
	return h.placeOwners[placeID]
}

func (h *Handler) ownerForCamera(cameraID string) string {
	h.ownerMu.RLock()
	defer h.ownerMu.RUnlock()
	return h.cameraOwners[cameraID]
}

func (h *Handler) clearAccountOwnership(accountID string) {
	h.ownerMu.Lock()
	for k, v := range h.placeOwners {
		if v == accountID {
			delete(h.placeOwners, k)
		}
	}
	for k, v := range h.cameraOwners {
		if v == accountID {
			delete(h.cameraOwners, k)
		}
	}
	h.ownerMu.Unlock()
	h.clearV2AccountOwnership(accountID)
}

func wantsAllAccounts(r *http.Request) bool {
	q := r.URL.Query()
	return strings.EqualFold(q.Get("accountID"), "all") || q.Get("all") == "1" || strings.EqualFold(q.Get("all"), "true")
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":%q}`, msg)
}

func httpStatusForAccountErr(err error) int {
	switch {
	case errors.Is(err, config.ErrAccountNotFound):
		return http.StatusNotFound
	case errors.Is(err, config.ErrAccountDisabled), errors.Is(err, config.ErrInvalidAccount):
		return http.StatusBadRequest
	case errors.Is(err, config.ErrNoAccounts):
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

const maxResponseBodyBytes = 32 << 20 // 32 MiB

// ReadResponseBody читает тело ответа с поддержкой gzip декомпрессии
func ReadResponseBody(resp *http.Response) ([]byte, error) {
	var reader io.Reader = resp.Body

	// Проверяем, сжат ли ответ gzip
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Encoding")), "gzip") {
		gzipReader, err := gzip.NewReader(resp.Body)
		if err != nil {
			return nil, err
		}
		defer func() {
			_ = gzipReader.Close()
		}()
		reader = gzipReader
	}

	body, err := io.ReadAll(io.LimitReader(reader, maxResponseBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxResponseBodyBytes {
		return nil, fmt.Errorf("response body exceeds %d bytes", maxResponseBodyBytes)
	}
	return body, nil
}
