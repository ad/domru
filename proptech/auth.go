package proptech

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	passwordHashPrefix = "DigitalHomeNTKpassword"
	passwordHashSecret = "789sdgHJs678wertv34712376"

	subscriberPlacesPath = "/rest/v3/subscriber-places"
	refreshSessionPath   = "/auth/v2/session/refresh"

	operatorTextLimit = 200
	errorCodeLogLimit = 32
)

// ErrTokenExpired indicates the refresh token is rejected (HTTP 409) or unusable.
var ErrTokenExpired = errors.New("token can't be refreshed")

// Auth error keys matching the reference 9.13.0 client.
const (
	AuthErrInvalidLogin    = "invalid_login"
	AuthErrUnregistered    = "unregistered"
	AuthErrInvalidPassword = "invalid_password"
	AuthErrInvalidCode     = "invalid_code"
	AuthErrLimitExceeded   = "limit_exceeded"
	AuthErrPlannedWork     = "planned_work"
	AuthErrUnauthorized    = "unauthorized"
	AuthErrOperatorRefused = "operator_refused"
	AuthErrContractProblem = "contract_problem"
	AuthErrWAFBlocked      = "waf_blocked"
	AuthErrCannotConnect   = "cannot_connect"
	AuthErrUnknownStatus   = "unknown_status"
	AuthErrNoContracts     = "no_contracts"
	AuthErrUnknownAccount  = "unknown_account"
)

var phoneInputRe = regexp.MustCompile(`^[\d\s()+\-]+$`)

// NormalizeLogin normalizes Russian phone inputs (10 digits not starting with 7/8,
// or 11 digits starting with 7/8) to 10 bare digits while passing contract IDs
// and other non-phone inputs through verbatim (trimmed).
func NormalizeLogin(typed string) string {
	login := strings.TrimSpace(typed)
	if login == "" || !phoneInputRe.MatchString(login) {
		return login
	}
	var digits strings.Builder
	for i := 0; i < len(login); i++ {
		if login[i] >= '0' && login[i] <= '9' {
			digits.WriteByte(login[i])
		}
	}
	d := digits.String()
	if len(d) == 10 && d[0] != '7' && d[0] != '8' {
		return d
	}
	if len(d) == 11 && (d[0] == '7' || d[0] == '8') {
		return d[1:]
	}
	return login
}

// HashPassword computes base64(sha1(utf8(password))) for password auth hash1.
func HashPassword(password string) string {
	sum := sha1.Sum([]byte(password))
	return base64.StdEncoding.EncodeToString(sum[:])
}

// HashPasswordTimestamp computes md5("DigitalHomeNTKpassword" + login + password + simpleTime + "789sdgHJs678wertv34712376")
// for password auth hash2.
func HashPasswordTimestamp(login, password, simpleTime string) string {
	raw := passwordHashPrefix + login + password + simpleTime + passwordHashSecret
	sum := md5.Sum([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// FormatPasswordTimestamp formats a UTC instant into both the ISO-8601 millisecond
// timestamp sent in the JSON body and the compact YYYYMMDDHHMMSS timestamp hashed in hash2.
func FormatPasswordTimestamp(t time.Time) (iso string, simple string) {
	utc := t.UTC()
	return utc.Format("2006-01-02T15:04:05.000Z"), utc.Format("20060102150405")
}

// escapePathSegment percent-encodes a single URL path segment identically to
// Python urllib.parse.quote(s, safe="") / Retrofit @Path encoding.
func escapePathSegment(s string) string {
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

// AuthError represents a classified authentication failure.
type AuthError struct {
	Key             string
	Status          int
	ErrorCode       string
	OperatorMessage string
	Err             error
}

func (e *AuthError) Error() string {
	if e == nil {
		return "auth error"
	}
	if e.OperatorMessage != "" {
		return fmt.Sprintf("auth error (%s): %s", e.Key, e.OperatorMessage)
	}
	return fmt.Sprintf("auth error: %s", e.Key)
}

func (e *AuthError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Contract represents one contract address returned by GET /auth/v2/login/{login}.
type Contract struct {
	OperatorID   int    `json:"operatorId"`
	AccountID    string `json:"accountId,omitempty"`
	Address      string `json:"address"`
	ProfileID    string `json:"profileId,omitempty"`
	SubscriberID string `json:"subscriberId,omitempty"`
	PlaceID      *int64 `json:"placeId,omitempty"`
}

// UnmarshalJSON validates the required operatorId (integer) and address (string)
// fields while gracefully accepting string, integer, or null for optional IDs.
func (c *Contract) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw == nil {
		return errors.New("contract must be a JSON object")
	}

	opRaw, ok := raw["operatorId"]
	if !ok {
		return errors.New("contract missing operatorId")
	}
	opID, err := parseStrictJSONInt(opRaw)
	if err != nil {
		return fmt.Errorf("contract invalid operatorId: %w", err)
	}

	addrRaw, ok := raw["address"]
	if !ok {
		return errors.New("contract missing address")
	}
	addr, err := parseStrictJSONString(addrRaw)
	if err != nil {
		return fmt.Errorf("contract invalid address: %w", err)
	}

	accountID, err := parseOptionalFlexString(raw["accountId"])
	if err != nil {
		return fmt.Errorf("contract invalid accountId: %w", err)
	}
	profileID, err := parseOptionalFlexString(raw["profileId"])
	if err != nil {
		return fmt.Errorf("contract invalid profileId: %w", err)
	}
	subscriberID, err := parseOptionalFlexString(raw["subscriberId"])
	if err != nil {
		return fmt.Errorf("contract invalid subscriberId: %w", err)
	}
	placeID, err := parseOptionalInt64(raw["placeId"])
	if err != nil {
		return fmt.Errorf("contract invalid placeId: %w", err)
	}

	*c = Contract{
		OperatorID:   opID,
		AccountID:    accountID,
		Address:      addr,
		ProfileID:    profileID,
		SubscriberID: subscriberID,
		PlaceID:      placeID,
	}
	return nil
}

// LoginResult is the parsed outcome of GET /auth/v2/login/{login}.
type LoginResult struct {
	Password  bool       `json:"password"`
	Contracts []Contract `json:"contracts"`
	Single    bool       `json:"single,omitempty"`
}

// AuthTokens holds the token payload returned by password or SMS confirmation.
// RefreshToken may be empty (password flow) or equal to AccessToken (SMS flow).
type AuthTokens struct {
	OperatorID   int    `json:"operatorId,omitempty"`
	TokenType    string `json:"tokenType,omitempty"`
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken,omitempty"`
}

// UnmarshalJSON parses auth token responses tolerant of null refreshToken/operatorId.
func (t *AuthTokens) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("auth tokens must be a JSON object")
	}
	var raw struct {
		OperatorID   *int    `json:"operatorId"`
		TokenType    *string `json:"tokenType"`
		AccessToken  *string `json:"accessToken"`
		RefreshToken *string `json:"refreshToken"`
	}
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return err
	}
	out := AuthTokens{}
	if raw.OperatorID != nil {
		out.OperatorID = *raw.OperatorID
	}
	if raw.TokenType != nil {
		out.TokenType = *raw.TokenType
	}
	if raw.AccessToken != nil {
		out.AccessToken = *raw.AccessToken
	}
	if raw.RefreshToken != nil {
		out.RefreshToken = *raw.RefreshToken
	}
	*t = out
	return nil
}

// LoginSubscriber summarizes the resolved subscriber and brand from /rest/v3/subscriber-places.
type LoginSubscriber struct {
	Subscriber Subscriber
	Places     []SubscriberPlace
	Brand      *AppBrand
	OperatorID int
}

// QueryContracts queries GET /auth/v2/login/{login} without following redirects:
//   - 200: password authentication required (Password=true)
//   - 300: multiple contracts list
//   - 307: single contract auto-selected (Single=true, redirect NOT followed)
//   - 204: unregistered
//   - 400: invalid_login
func (c *Client) QueryContracts(ctx context.Context, login string) (*LoginResult, error) {
	norm := NormalizeLogin(login)
	if norm == "" {
		return nil, &AuthError{Key: AuthErrInvalidLogin}
	}
	endpoint := "/auth/v2/login/" + escapePathSegment(norm)

	resp, err := c.Get(ctx, endpoint, RequestOptions{NoRedirect: true})
	if err != nil {
		return nil, c.mapAuthError(err, "login", endpoint, map[int]string{
			http.StatusBadRequest: AuthErrInvalidLogin,
		}, nil)
	}

	switch resp.StatusCode {
	case http.StatusOK:
		return &LoginResult{Password: true, Contracts: []Contract{}}, nil
	case http.StatusNoContent:
		return nil, &AuthError{Key: AuthErrUnregistered, Status: http.StatusNoContent}
	case http.StatusMultipleChoices:
		var contracts []Contract
		if err := json.Unmarshal(resp.Body, &contracts); err != nil || contracts == nil {
			return nil, &AuthError{Key: AuthErrUnknownStatus, Status: resp.StatusCode, Err: err}
		}
		return &LoginResult{Password: false, Contracts: contracts}, nil
	case http.StatusTemporaryRedirect:
		var contract Contract
		if err := json.Unmarshal(resp.Body, &contract); err != nil {
			return nil, &AuthError{Key: AuthErrUnknownStatus, Status: resp.StatusCode, Err: err}
		}
		return &LoginResult{Password: false, Contracts: []Contract{contract}, Single: true}, nil
	default:
		return nil, &AuthError{Key: AuthErrUnknownStatus, Status: resp.StatusCode}
	}
}

// VerifyPassword authenticates via POST /auth/v2/auth/{login}/password using SHA1+MD5 hashes.
func (c *Client) VerifyPassword(ctx context.Context, login, password string) (*AuthTokens, error) {
	norm := NormalizeLogin(login)
	if norm == "" {
		return nil, &AuthError{Key: AuthErrInvalidLogin}
	}
	if password == "" {
		return nil, &AuthError{Key: AuthErrInvalidPassword}
	}
	iso, simple := FormatPasswordTimestamp(c.now())
	hash1 := HashPassword(password)
	hash2 := HashPasswordTimestamp(norm, password, simple)
	return c.VerifyPasswordWithHashes(ctx, norm, iso, hash1, hash2)
}

// VerifyPasswordWithHashes posts precomputed timestamp/hash1/hash2 to
// POST /auth/v2/auth/{login}/password without altering the caller's login string.
func (c *Client) VerifyPasswordWithHashes(ctx context.Context, login, timestamp, hash1, hash2 string) (*AuthTokens, error) {
	trimmed := strings.TrimSpace(login)
	if trimmed == "" {
		return nil, &AuthError{Key: AuthErrInvalidLogin}
	}
	endpoint := "/auth/v2/auth/" + escapePathSegment(trimmed) + "/password"

	payload := struct {
		Login     string `json:"login"`
		Timestamp string `json:"timestamp"`
		Hash1     string `json:"hash1"`
		Hash2     string `json:"hash2"`
	}{
		Login:     trimmed,
		Timestamp: timestamp,
		Hash1:     hash1,
		Hash2:     hash2,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, &AuthError{Key: AuthErrUnknownStatus, Err: err}
	}

	resp, err := c.Post(ctx, endpoint, body, RequestOptions{})
	if err != nil {
		return nil, c.mapAuthError(err, "password", endpoint, map[int]string{
			http.StatusBadRequest:    AuthErrInvalidPassword,
			http.StatusNotAcceptable: AuthErrInvalidPassword,
		}, nil)
	}

	var tokens AuthTokens
	if err := json.Unmarshal(resp.Body, &tokens); err != nil {
		return nil, &AuthError{Key: AuthErrUnknownStatus, Status: resp.StatusCode, Err: err}
	}
	return &tokens, nil
}

// RequestSMSCode sends POST /auth/v2/confirmation/{login} for the chosen contract,
// omitting null/empty optional fields (such as profileId) to match Moshi serialization.
func (c *Client) RequestSMSCode(ctx context.Context, login string, contract Contract) error {
	norm := NormalizeLogin(login)
	if norm == "" {
		return &AuthError{Key: AuthErrInvalidLogin}
	}
	endpoint := "/auth/v2/confirmation/" + escapePathSegment(norm)

	payload := struct {
		OperatorID   int    `json:"operatorId"`
		AccountID    string `json:"accountId,omitempty"`
		Address      string `json:"address"`
		ProfileID    string `json:"profileId,omitempty"`
		SubscriberID string `json:"subscriberId,omitempty"`
		PlaceID      *int64 `json:"placeId,omitempty"`
	}{
		OperatorID:   contract.OperatorID,
		AccountID:    contract.AccountID,
		Address:      contract.Address,
		ProfileID:    contract.ProfileID,
		SubscriberID: contract.SubscriberID,
		PlaceID:      contract.PlaceID,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return &AuthError{Key: AuthErrUnknownStatus, Err: err}
	}

	opts := RequestOptions{}
	if creds := c.credsWithContractBrand(contract.OperatorID); creds != nil {
		opts.Credentials = creds
	}

	if _, err := c.Post(ctx, endpoint, body, opts); err != nil {
		return c.mapAuthError(err, "sms_request", endpoint, nil, nil)
	}
	return nil
}

// VerifySMSCode sends POST /auth/v3/auth/{login}/confirmation with confirm1 == confirm2 == code
// and string subscriberId, omitting null/empty optional fields (such as profileId).
func (c *Client) VerifySMSCode(ctx context.Context, login string, contract Contract, code string) (*AuthTokens, error) {
	norm := NormalizeLogin(login)
	if norm == "" {
		return nil, &AuthError{Key: AuthErrInvalidLogin}
	}
	if code == "" {
		return nil, &AuthError{Key: AuthErrInvalidCode}
	}
	endpoint := "/auth/v3/auth/" + escapePathSegment(norm) + "/confirmation"

	payload := struct {
		OperatorID   int    `json:"operatorId"`
		Login        string `json:"login"`
		AccountID    string `json:"accountId,omitempty"`
		ProfileID    string `json:"profileId,omitempty"`
		Confirm1     string `json:"confirm1"`
		Confirm2     string `json:"confirm2"`
		SubscriberID string `json:"subscriberId,omitempty"`
	}{
		OperatorID:   contract.OperatorID,
		Login:        norm,
		AccountID:    contract.AccountID,
		ProfileID:    contract.ProfileID,
		Confirm1:     code,
		Confirm2:     code,
		SubscriberID: contract.SubscriberID,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, &AuthError{Key: AuthErrUnknownStatus, Err: err}
	}

	opts := RequestOptions{}
	if creds := c.credsWithContractBrand(contract.OperatorID); creds != nil {
		opts.Credentials = creds
	}

	resp, err := c.Post(ctx, endpoint, body, opts)
	if err != nil {
		return nil, c.mapAuthError(err, "sms_confirm", endpoint, map[int]string{
			http.StatusBadRequest:    AuthErrInvalidLogin,
			http.StatusNotAcceptable: AuthErrInvalidCode,
		}, map[string]string{
			"3002": AuthErrInvalidCode,
		})
	}

	var tokens AuthTokens
	if err := json.Unmarshal(resp.Body, &tokens); err != nil {
		return nil, &AuthError{Key: AuthErrUnknownStatus, Status: resp.StatusCode, Err: err}
	}
	return &tokens, nil
}

// RefreshSession refreshes access and refresh tokens via GET /auth/v2/session/refresh
// using the full 9.13.0 client headers (account brand UA, device profile, traceparent,
// operator, gzip, ServicePipe WAF detection, and redacted errors).
// Returns ErrTokenExpired without making a network request when RefreshToken is empty
// or identical to AccessToken (e.g. password/SMS tokens that do not support refresh),
// or when the operator responds with HTTP 409 Conflict.
func (c *Client) RefreshSession(ctx context.Context, creds Credentials) (*AuthTokens, error) {
	refreshTok := strings.TrimSpace(creds.RefreshToken)
	if refreshTok == "" || refreshTok == creds.AccessToken {
		return nil, ErrTokenExpired
	}

	extraHeaders := make(http.Header)
	extraHeaders.Set("Bearer", refreshTok)

	resp, err := c.Get(ctx, refreshSessionPath, RequestOptions{
		Credentials: &creds,
		Headers:     extraHeaders,
	})
	if err != nil {
		if IsServicePipeBlock(err) {
			return nil, err
		}
		if ErrorStatus(err) == http.StatusConflict {
			return nil, ErrTokenExpired
		}
		return nil, err
	}

	var tokens AuthTokens
	if err := json.Unmarshal(resp.Body, &tokens); err != nil {
		return nil, errors.New("refresh session: invalid response payload")
	}
	if tokens.AccessToken == "" {
		return nil, errors.New("refresh session: empty access token")
	}
	if tokens.RefreshToken == "" {
		tokens.RefreshToken = refreshTok
	}
	return &tokens, nil
}

// QueryLoginSubscriber calls GET /rest/v3/subscriber-places (unfiltered) to resolve
// the token's single subscriber and infer the operator/brand from place.operatorId.
func (c *Client) QueryLoginSubscriber(ctx context.Context) (*LoginSubscriber, error) {
	resp, err := c.Get(ctx, subscriberPlacesPath, RequestOptions{})
	if err != nil {
		return nil, c.mapAuthError(err, "subscriber", subscriberPlacesPath, nil, nil)
	}

	var envelope struct {
		Data []SubscriberPlace `json:"data"`
	}
	if err := json.Unmarshal(resp.Body, &envelope); err != nil {
		return nil, &AuthError{Key: AuthErrUnknownStatus, Status: resp.StatusCode, Err: err}
	}

	subscribers := make(map[string]Subscriber)
	var firstKey string
	for _, sp := range envelope.Data {
		if sp.Subscriber == nil {
			continue
		}
		key := sp.Subscriber.ID
		if _, exists := subscribers[key]; !exists {
			if len(subscribers) == 0 {
				firstKey = key
			}
			subscribers[key] = *sp.Subscriber
		}
	}

	if len(subscribers) == 0 {
		return nil, &AuthError{Key: AuthErrNoContracts}
	}
	if len(subscribers) > 1 {
		c.warnf("Login step subscriber: %s returned %d subscribers, expected one", subscriberPlacesPath, len(subscribers))
		return nil, &AuthError{Key: AuthErrUnknownAccount}
	}

	res := &LoginSubscriber{
		Subscriber: subscribers[firstKey],
		Places:     envelope.Data,
	}
	if opID, ok := singleOperatorFromPlaces(envelope.Data); ok {
		res.OperatorID = opID
		if brand, ok := BrandForOperator(opID); ok {
			b := brand
			res.Brand = &b
		}
	}
	return res, nil
}

func (c *Client) credsWithContractBrand(operatorID int) *Credentials {
	brand, ok := BrandForOperator(operatorID)
	if !ok {
		return nil
	}
	cp := c.creds
	b := brand
	cp.Brand = &b
	return &cp
}

func (c *Client) mapAuthError(
	err error,
	step string,
	endpoint string,
	statuses map[int]string,
	errorCodes map[string]string,
) *AuthError {
	if IsServicePipeBlock(err) {
		status := ErrorStatus(err)
		c.logRefusal(step, endpoint, status, "servicepipe")
		return &AuthError{Key: AuthErrWAFBlocked, Status: status, ErrorCode: "servicepipe", Err: err}
	}

	status := ErrorStatus(err)
	if status == 0 {
		c.warnf("Login step %s failed: %s (%T)", step, RedactPath(endpoint), err)
		return &AuthError{Key: AuthErrCannotConnect, Err: err}
	}

	errorCode, operatorMsg := readRefusalBody(err)
	c.logRefusal(step, endpoint, status, errorCode)

	key := refusalKey(status, errorCode, statuses, errorCodes)
	out := &AuthError{
		Key:       key,
		Status:    status,
		ErrorCode: errorCode,
		Err:       err,
	}
	if (key == AuthErrOperatorRefused || key == AuthErrContractProblem) && operatorMsg != "" {
		out.OperatorMessage = operatorMsg
	}
	return out
}

func (c *Client) logRefusal(step, path string, status int, errorCode string) {
	safeCode := "unknown"
	if isSafeErrorCode(errorCode) {
		safeCode = errorCode
		if len(safeCode) > errorCodeLogLimit {
			safeCode = safeCode[:errorCodeLogLimit]
		}
	}
	c.warnf("Login step %s refused by operator: %s [%d] errorCode=%s", step, RedactPath(path), status, safeCode)
}

func readRefusalBody(err error) (errorCode string, operatorMsg string) {
	errorCode = "unknown"
	var opErr *OperatorResponseError
	if !errors.As(err, &opErr) || opErr.ErrorBody == nil {
		return errorCode, ""
	}
	if rawCode, ok := opErr.ErrorBody["errorCode"]; ok && rawCode != nil {
		errorCode = formatScalar(rawCode)
	}
	if rawMsg, ok := opErr.ErrorBody["errorMessage"]; ok {
		if s, ok := rawMsg.(string); ok {
			operatorMsg = sanitizeOperatorText(s)
		}
	}
	return errorCode, operatorMsg
}

func refusalKey(status int, errorCode string, statuses map[int]string, errorCodes map[string]string) string {
	if status >= 502 && status <= 504 {
		return AuthErrPlannedWork
	}
	if key, ok := errorCodes[errorCode]; ok {
		return key
	}
	if key, ok := statuses[status]; ok {
		return key
	}
	switch status {
	case http.StatusUnauthorized:
		return AuthErrUnauthorized
	case http.StatusForbidden:
		return AuthErrOperatorRefused
	case http.StatusConflict:
		return AuthErrContractProblem
	case http.StatusTooManyRequests:
		return AuthErrLimitExceeded
	default:
		return AuthErrUnknownStatus
	}
}

func sanitizeOperatorText(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if unicode.IsPrint(r) {
			b.WriteRune(r)
		} else {
			b.WriteByte(' ')
		}
	}
	collapsed := strings.Join(strings.Fields(b.String()), " ")
	runes := []rune(collapsed)
	if len(runes) > operatorTextLimit {
		return string(runes[:operatorTextLimit])
	}
	return collapsed
}

func isSafeErrorCode(code string) bool {
	if code == "" {
		return false
	}
	for i := 0; i < len(code); i++ {
		c := code[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '.' {
			continue
		}
		return false
	}
	return true
}

func formatScalar(v any) string {
	switch tv := v.(type) {
	case string:
		return tv
	case float64:
		if tv == float64(int64(tv)) {
			return strconv.FormatInt(int64(tv), 10)
		}
		return strconv.FormatFloat(tv, 'f', -1, 64)
	default:
		return fmt.Sprint(tv)
	}
}

func parseStrictJSONInt(raw json.RawMessage) (int, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, errors.New("null or empty")
	}
	if trimmed[0] == '"' || trimmed[0] == 't' || trimmed[0] == 'f' {
		return 0, errors.New("not a JSON integer")
	}
	var num json.Number
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&num); err != nil {
		return 0, err
	}
	i, err := strconv.Atoi(num.String())
	if err != nil {
		return 0, err
	}
	return i, nil
}

func parseStrictJSONString(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", errors.New("not a JSON string")
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return "", err
	}
	return s, nil
}

func parseOptionalFlexString(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", err
		}
		return s, nil
	}
	if trimmed[0] == 't' || trimmed[0] == 'f' || trimmed[0] == '{' || trimmed[0] == '[' {
		return "", errors.New("unexpected JSON type")
	}
	var num json.Number
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&num); err != nil {
		return "", err
	}
	return num.String(), nil
}

func parseOptionalInt64(raw json.RawMessage) (*int64, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] == '"' || trimmed[0] == 't' || trimmed[0] == 'f' {
		return nil, errors.New("not an integer")
	}
	var num json.Number
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&num); err != nil {
		return nil, err
	}
	v, err := strconv.ParseInt(num.String(), 10, 64)
	if err != nil {
		return nil, err
	}
	return &v, nil
}
