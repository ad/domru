package fcm

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ad/domru/config"
	"github.com/ad/domru/proptech"
)

const (
	DefaultCheckinURL            = "https://android.clients.google.com/checkin"
	DefaultGCMRegisterURL        = "https://android.clients.google.com/c2dm/register3"
	DefaultFISBaseURL            = "https://firebaseinstallations.googleapis.com/v1"
	DefaultFCMRegBaseURL         = "https://fcmregistrations.googleapis.com/v1"
	DefaultFCMSendEndpointPrefix = "https://fcm.googleapis.com/fcm/send/"

	// Public Chrome sender key from firebase-messaging 0.4.5.
	gcmServerKey            = "BDOU99-h67HcA6JeFXHbSNMu7e2yNNu3RzoMj8TM4W88jITfq7ZmPvIM1Iv-4_l2LxQcYwhqby2xGpWwzjfAnG4"
	defaultChromeAppPackage = "org.chromium.linux"
	maxRegResponseBytes     = 1 << 20 // 1 MiB
)

var (
	ErrCheckinFailed     = errors.New("fcm: checkin failed")
	ErrGCMRegisterFailed = errors.New("fcm: gcm register failed")
	ErrFISFailed         = errors.New("fcm: firebase installation failed")
	ErrFCMRegisterFailed = errors.New("fcm: fcm web push registration failed")
	ErrInvalidCreds      = errors.New("fcm: invalid credentials")
)

// Credentials holds the complete Google Checkin / GCM / FIS / FCM Web Push
// registration state persisted as JSON inside config.FCMCredentials.Data.
type Credentials struct {
	ProjectID     string `json:"project_id"`
	AndroidID     uint64 `json:"android_id"`
	SecurityToken uint64 `json:"security_token"`
	FCMToken      string `json:"fcm_token"`
	FID           string `json:"fid"`
	AuthToken     string `json:"auth_token"`
	PrivateKeyB64 string `json:"private_key_b64"`
	PublicKeyB64  string `json:"public_key_b64"`
	AuthSecretB64 string `json:"auth_secret_b64"`
	GcmToken      string `json:"gcm_token"`
}

// ValidForProject reports whether c contains usable credentials matching projectID.
func (c *Credentials) ValidForProject(projectID string) bool {
	if c == nil || projectID == "" {
		return false
	}
	if c.ProjectID != projectID {
		return false
	}
	if c.AndroidID == 0 || c.SecurityToken == 0 || c.FCMToken == "" {
		return false
	}
	if c.PrivateKeyB64 == "" || c.AuthSecretB64 == "" {
		return false
	}
	if _, err := c.PrivateKeyBytes(); err != nil {
		return false
	}
	if auth, err := c.AuthSecretBytes(); err != nil || len(auth) != webPushAuthSecretSize {
		return false
	}
	return true
}

// PrivateKeyBytes decodes the persisted P-256 private key bytes.
func (c *Credentials) PrivateKeyBytes() ([]byte, error) {
	if c == nil || c.PrivateKeyB64 == "" {
		return nil, ErrInvalidCreds
	}
	b, err := decodeBase64URLFlexible(c.PrivateKeyB64)
	if err != nil {
		return nil, ErrInvalidCreds
	}
	if _, err := parseP256PrivateKey(b); err != nil {
		return nil, ErrInvalidCreds
	}
	return b, nil
}

// PublicKeyBytes decodes the persisted 65-byte uncompressed P-256 public key.
func (c *Credentials) PublicKeyBytes() ([]byte, error) {
	if c == nil || c.PublicKeyB64 == "" {
		return nil, ErrInvalidCreds
	}
	b, err := decodeBase64URLFlexible(c.PublicKeyB64)
	if err != nil || len(b) != p256UncompressedSize {
		return nil, ErrInvalidCreds
	}
	return b, nil
}

// AuthSecretBytes decodes the persisted 16-byte Web Push auth secret.
func (c *Credentials) AuthSecretBytes() ([]byte, error) {
	if c == nil || c.AuthSecretB64 == "" {
		return nil, ErrInvalidCreds
	}
	b, err := decodeBase64URLFlexible(c.AuthSecretB64)
	if err != nil || len(b) != webPushAuthSecretSize {
		return nil, ErrInvalidCreds
	}
	return b, nil
}

// ToConfig serializes Credentials into config.FCMCredentials.
func (c *Credentials) ToConfig() (*config.FCMCredentials, error) {
	if c == nil {
		return nil, nil
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	return &config.FCMCredentials{
		ProjectID: c.ProjectID,
		Data:      raw,
	}, nil
}

// CredentialsFromConfig decodes config.FCMCredentials into Credentials.
func CredentialsFromConfig(cfg *config.FCMCredentials) (*Credentials, error) {
	if cfg == nil || len(bytes.TrimSpace(cfg.Data)) == 0 {
		return nil, ErrInvalidCreds
	}
	var creds Credentials
	if err := json.Unmarshal(cfg.Data, &creds); err != nil {
		return nil, ErrInvalidCreds
	}
	if creds.ProjectID == "" {
		creds.ProjectID = cfg.ProjectID
	}
	return &creds, nil
}

// Registrar executes the 4-step Google Checkin / GCM / FIS / FCM Web Push
// registration flow with injectable HTTP client and overridable endpoints.
type Registrar struct {
	HTTPClient            *http.Client
	CheckinURL            string
	GCMRegisterURL        string
	FISBaseURL            string
	FCMRegBaseURL         string
	FCMSendEndpointPrefix string
}

// NewRegistrar returns a Registrar configured with Google's production endpoints.
func NewRegistrar(client *http.Client) *Registrar {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &Registrar{
		HTTPClient:            client,
		CheckinURL:            DefaultCheckinURL,
		GCMRegisterURL:        DefaultGCMRegisterURL,
		FISBaseURL:            DefaultFISBaseURL,
		FCMRegBaseURL:         DefaultFCMRegBaseURL,
		FCMSendEndpointPrefix: DefaultFCMSendEndpointPrefix,
	}
}

func (r *Registrar) httpClient() *http.Client {
	if r != nil && r.HTTPClient != nil {
		return r.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (r *Registrar) checkinURL() string {
	if r != nil && r.CheckinURL != "" {
		return r.CheckinURL
	}
	return DefaultCheckinURL
}

func (r *Registrar) gcmRegisterURL() string {
	if r != nil && r.GCMRegisterURL != "" {
		return r.GCMRegisterURL
	}
	return DefaultGCMRegisterURL
}

func (r *Registrar) fisBaseURL() string {
	if r != nil && r.FISBaseURL != "" {
		return strings.TrimRight(r.FISBaseURL, "/")
	}
	return DefaultFISBaseURL
}

func (r *Registrar) fcmRegBaseURL() string {
	if r != nil && r.FCMRegBaseURL != "" {
		return strings.TrimRight(r.FCMRegBaseURL, "/")
	}
	return DefaultFCMRegBaseURL
}

func (r *Registrar) fcmSendPrefix() string {
	if r != nil && r.FCMSendEndpointPrefix != "" {
		return r.FCMSendEndpointPrefix
	}
	return DefaultFCMSendEndpointPrefix
}

// CheckinOrRegister returns valid FCM credentials for brand, reusing persisted
// credentials (with an Android re-checkin) when their ProjectID matches
// brand.FCMProjectID, or performing a fresh 4-step registration otherwise.
func (r *Registrar) CheckinOrRegister(ctx context.Context, brand proptech.AppBrand, store CredentialsStore) (*Credentials, error) {
	if brand.FCMProjectID == "" {
		return nil, fmt.Errorf("%w: missing brand firebase project_id", ErrFCMRegisterFailed)
	}

	if store != nil {
		if stored := store.Load(); stored != nil && stored.ProjectID == brand.FCMProjectID {
			if creds, err := CredentialsFromConfig(stored); err == nil && creds.ValidForProject(brand.FCMProjectID) {
				androidID, secToken, err := r.Checkin(ctx, creds.AndroidID, creds.SecurityToken)
				if err != nil {
					return nil, err
				}
				changed := false
				if androidID != 0 && androidID != creds.AndroidID {
					creds.AndroidID = androidID
					changed = true
				}
				if secToken != 0 && secToken != creds.SecurityToken {
					creds.SecurityToken = secToken
					changed = true
				}
				if changed {
					if cfg, err := creds.ToConfig(); err == nil {
						_ = store.Save(cfg)
					}
				}
				return creds, nil
			}
		}
	}

	// Brand mismatch or no valid persisted credentials: register fresh.
	privKey, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("%w: keygen failed", ErrFCMRegisterFailed)
	}
	authSecret := make([]byte, webPushAuthSecretSize)
	if _, err := rand.Read(authSecret); err != nil {
		return nil, fmt.Errorf("%w: auth secret generation failed", ErrFCMRegisterFailed)
	}

	androidID, secToken, err := r.Checkin(ctx, 0, 0)
	if err != nil {
		return nil, err
	}

	gcmToken, err := r.GCMRegister(ctx, brand, androidID, secToken)
	if err != nil {
		return nil, err
	}

	fid, authToken, err := r.CreateInstallation(ctx, brand)
	if err != nil {
		return nil, err
	}

	pubKey := privKey.PublicKey().Bytes()
	fcmToken, err := r.RegisterFCM(ctx, brand, gcmToken, authToken, pubKey, authSecret)
	if err != nil {
		return nil, err
	}

	creds := &Credentials{
		ProjectID:     brand.FCMProjectID,
		AndroidID:     androidID,
		SecurityToken: secToken,
		FCMToken:      fcmToken,
		FID:           fid,
		AuthToken:     authToken,
		PrivateKeyB64: base64.RawURLEncoding.EncodeToString(privKey.Bytes()),
		PublicKeyB64:  base64.RawURLEncoding.EncodeToString(pubKey),
		AuthSecretB64: base64.RawURLEncoding.EncodeToString(authSecret),
		GcmToken:      gcmToken,
	}

	if store != nil {
		cfg, err := creds.ToConfig()
		if err != nil {
			return nil, err
		}
		if err := store.Save(cfg); err != nil {
			return nil, err
		}
	}
	return creds, nil
}

// Checkin performs step 1: POST AndroidCheckinRequest protobuf to Google Checkin.
func (r *Registrar) Checkin(ctx context.Context, existingAndroidID, existingSecurityToken uint64) (androidID, securityToken uint64, err error) {
	reqMsg := AndroidCheckinRequest{
		ID: existingAndroidID,
		Checkin: AndroidCheckinProto{
			Type: DeviceTypeChromeBrowser,
			ChromeBuild: &ChromeBuildProto{
				Platform:      ChromePlatformLinux,
				ChromeVersion: DefaultChromeVersion,
				Channel:       ChromeChannelStable,
			},
		},
		SecurityToken: existingSecurityToken,
		Version:       3,
	}
	reqBody := reqMsg.Marshal()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.checkinURL(), bytes.NewReader(reqBody))
	if err != nil {
		return 0, 0, fmt.Errorf("%w: build request", ErrCheckinFailed)
	}
	req.Header.Set("Content-Type", "application/x-protobuf")

	resp, err := r.httpClient().Do(req)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: transport error", ErrCheckinFailed)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRegResponseBytes))
	if err != nil {
		return 0, 0, fmt.Errorf("%w: read body", ErrCheckinFailed)
	}
	if resp.StatusCode != http.StatusOK {
		return 0, 0, fmt.Errorf("%w: http %d", ErrCheckinFailed, resp.StatusCode)
	}

	var respMsg AndroidCheckinResponse
	if err := respMsg.Unmarshal(body); err != nil {
		return 0, 0, fmt.Errorf("%w: decode response", ErrCheckinFailed)
	}
	if respMsg.AndroidID == 0 || respMsg.SecurityToken == 0 {
		return 0, 0, fmt.Errorf("%w: missing identifiers", ErrCheckinFailed)
	}
	return respMsg.AndroidID, respMsg.SecurityToken, nil
}

// GCMRegister performs step 2: POST form to c2dm/register3 with AidLogin header.
func (r *Registrar) GCMRegister(ctx context.Context, brand proptech.AppBrand, androidID, securityToken uint64) (string, error) {
	// firebase-messaging 0.4.5 retries once with the same app ID and checkin.
	form := "app=" + defaultChromeAppPackage +
		"&X-subtype=" + url.QueryEscape("wp:"+brand.FCMBundleID+"#"+uuid.NewString()) +
		"&device=" + strconv.FormatUint(androidID, 10) + "&sender=" + url.QueryEscape(gcmServerKey)
	auth := fmt.Sprintf("AidLogin %d:%d", androidID, securityToken)
	token, err := r.gcmAttempt(ctx, form, auth)
	if err == nil {
		return token, nil
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(time.Second):
		return r.gcmAttempt(ctx, form, auth)
	}
}

func (r *Registrar) gcmAttempt(ctx context.Context, form, auth string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.gcmRegisterURL(), strings.NewReader(form))
	if err != nil {
		return "", fmt.Errorf("%w: build request", ErrGCMRegisterFailed)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", auth)

	resp, err := r.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: transport error", ErrGCMRegisterFailed)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRegResponseBytes))
	if err != nil {
		return "", fmt.Errorf("%w: read body", ErrGCMRegisterFailed)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: http %d", ErrGCMRegisterFailed, resp.StatusCode)
	}

	text := strings.TrimSpace(string(body))
	if strings.HasPrefix(text, "token=") {
		tok := strings.TrimSpace(strings.TrimPrefix(text, "token="))
		if tok != "" {
			return tok, nil
		}
	}
	return "", fmt.Errorf("%w: unexpected response", ErrGCMRegisterFailed)
}

// CreateInstallation performs step 3: POST to Firebase Installations API.
func (r *Registrar) CreateInstallation(ctx context.Context, brand proptech.AppBrand) (fid, authToken string, err error) {
	genFID, err := generateFID()
	if err != nil {
		return "", "", fmt.Errorf("%w: fid generation failed", ErrFISFailed)
	}
	payload := struct {
		FID         string `json:"fid"`
		AppID       string `json:"appId"`
		AuthVersion string `json:"authVersion"`
		SDKVersion  string `json:"sdkVersion"`
	}{
		FID:         genFID,
		AppID:       brand.FCMAppID,
		AuthVersion: "FIS_v2",
		SDKVersion:  "w:0.6.6",
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", "", fmt.Errorf("%w: marshal request", ErrFISFailed)
	}

	endpoint := fmt.Sprintf("%s/projects/%s/installations", r.fisBaseURL(), url.PathEscape(brand.FCMProjectID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", "", fmt.Errorf("%w: build request", ErrFISFailed)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-goog-api-key", brand.FCMAPIKey)
	req.Header.Set("x-firebase-client", base64.StdEncoding.EncodeToString([]byte(`{"heartbeats": [], "version": 2}`)))

	resp, err := r.httpClient().Do(req)
	if err != nil {
		return "", "", fmt.Errorf("%w: transport error", ErrFISFailed)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxRegResponseBytes))
	if err != nil {
		return "", "", fmt.Errorf("%w: read body", ErrFISFailed)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", "", fmt.Errorf("%w: http %d", ErrFISFailed, resp.StatusCode)
	}

	var parsed struct {
		FID       string `json:"fid"`
		AuthToken struct {
			Token string `json:"token"`
		} `json:"authToken"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", "", fmt.Errorf("%w: decode response", ErrFISFailed)
	}
	if parsed.AuthToken.Token == "" {
		return "", "", fmt.Errorf("%w: missing auth token", ErrFISFailed)
	}
	if parsed.FID == "" {
		parsed.FID = genFID
	}
	return parsed.FID, parsed.AuthToken.Token, nil
}

// RegisterFCM performs step 4: POST Web Push subscription to FCM Registrations API.
func (r *Registrar) RegisterFCM(ctx context.Context, brand proptech.AppBrand, gcmToken, authToken string, pubKey, authSecret []byte) (string, error) {
	payload := struct {
		Web struct {
			ApplicationPubKey *string `json:"applicationPubKey"`
			Endpoint          string  `json:"endpoint"`
			Auth              string  `json:"auth"`
			P256DH            string  `json:"p256dh"`
		} `json:"web"`
	}{}
	payload.Web.Endpoint = r.fcmSendPrefix() + gcmToken
	payload.Web.Auth = base64.URLEncoding.EncodeToString(authSecret)
	payload.Web.P256DH = base64.URLEncoding.EncodeToString(pubKey)

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("%w: marshal request", ErrFCMRegisterFailed)
	}

	endpoint := fmt.Sprintf("%s/projects/%s/registrations", r.fcmRegBaseURL(), url.PathEscape(brand.FCMProjectID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", fmt.Errorf("%w: build request", ErrFCMRegisterFailed)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-goog-api-key", brand.FCMAPIKey)
	req.Header.Set("x-goog-firebase-installations-auth", authToken)

	resp, err := r.httpClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: transport error", ErrFCMRegisterFailed)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxRegResponseBytes))
	if err != nil {
		return "", fmt.Errorf("%w: read body", ErrFCMRegisterFailed)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("%w: http %d", ErrFCMRegisterFailed, resp.StatusCode)
	}

	var parsed struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", fmt.Errorf("%w: decode response", ErrFCMRegisterFailed)
	}
	if parsed.Token == "" {
		return "", fmt.Errorf("%w: missing fcm token", ErrFCMRegisterFailed)
	}
	return parsed.Token, nil
}

// generateFID generates a base64 Firebase Installation ID
// (17 random bytes with top 4 bits fixed to 0b0111, per Firebase FIS spec).
func generateFID() (string, error) {
	var raw [17]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	raw[0] = 0x70 | (raw[0] & 0x0f)
	return base64.StdEncoding.EncodeToString(raw[:]), nil
}
