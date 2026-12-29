package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"
)

const (
	DefaultPort    = 18000
	ConfigVersion  = "2.0"
	DefaultFileDir = "/share/domofon"
)

var ConfigFileName = "/share/domofon/account.json"

var (
	ErrAccountNotFound = errors.New("account not found")
	ErrAccountDisabled = errors.New("account disabled")
	ErrInvalidAccount  = errors.New("invalid account")
	ErrNoAccounts      = errors.New("no enabled accounts")
)

// Config represents the legacy single-account JSON configuration format.
type Config struct {
	Token        string `json:"token"`
	RefreshToken string `json:"refresh"`
	Login        int    `json:"login"`
	Operator     int    `json:"operator"`
	Port         int    `json:"port"`
	UUID         string `json:"uuid"`
}

// FCMCredentials holds persisted FCM/MTalk registration credentials for an
// account. ProjectID is stored alongside the opaque credentials JSON payload so
// callers can detect brand/Firebase project mismatches and re-register cleanly.
type FCMCredentials struct {
	ProjectID string          `json:"project_id,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
}

// Go2RTCSettings configures optional integration with an external or HA go2rtc
// instance.
type Go2RTCSettings struct {
	Enabled        bool   `json:"enabled,omitempty"`
	BaseURL        string `json:"base_url,omitempty"`
	RTSPHost       string `json:"rtsp_host,omitempty"`
	Username       string `json:"username,omitempty"`
	Password       string `json:"password,omitempty"`
	KeepWarm       bool   `json:"keep_warm,omitempty"`
	KeepWarmHidden bool   `json:"keep_warm_hidden,omitempty"`
}

// NotificationSettings configures doorbell event delivery targets.
type NotificationSettings struct {
	WebhookURL      string `json:"webhook_url,omitempty"`
	WebhookSecret   string `json:"webhook_secret,omitempty"`
	HAEventsEnabled *bool  `json:"ha_events_enabled,omitempty"`
}

// IsHAEventsEnabled reports whether Home Assistant Supervisor event forwarding
// is enabled (defaults to true when unset).
func (n NotificationSettings) IsHAEventsEnabled() bool {
	if n.HAEventsEnabled == nil {
		return true
	}
	return *n.HAEventsEnabled
}

// Settings stores global runtime settings persisted in account.json.
type Settings struct {
	APIKey        string               `json:"api_key,omitempty"`
	Go2RTC        Go2RTCSettings       `json:"go2rtc,omitzero"`
	Notifications NotificationSettings `json:"notifications,omitzero"`
}

// Account represents a single Dom.ru account in the multi-account store.
type Account struct {
	ID                 string          `json:"id"`
	Name               string          `json:"name,omitempty"`
	ContractID         string          `json:"contract_id,omitempty"`
	Login              int             `json:"login"`
	Operator           int             `json:"operator"`
	Token              string          `json:"token"`
	RefreshToken       string          `json:"refresh"`
	UUID               string          `json:"uuid"`
	Enabled            bool            `json:"enabled"`
	Brand              string          `json:"brand,omitempty"`
	SubscriberID       string          `json:"subscriber_id,omitempty"`
	DeviceManufacturer string          `json:"device_manufacturer,omitempty"`
	DeviceModel        string          `json:"device_model,omitempty"`
	FCMEnabled         *bool           `json:"fcm_enabled,omitempty"`
	FCMCredentials     *FCMCredentials `json:"fcm_credentials,omitempty"`
	SIPEnabled         *bool           `json:"sip_enabled,omitempty"`
}

// IsFCMEnabled reports whether FCM push reception is enabled for the account
// (defaults to true when unset).
func (a Account) IsFCMEnabled() bool {
	if a.FCMEnabled == nil {
		return true
	}
	return *a.FCMEnabled
}

// IsSIPEnabled reports whether SIP two-way audio is enabled for the account
// (defaults to true when unset).
func (a Account) IsSIPEnabled() bool {
	if a.SIPEnabled == nil {
		return true
	}
	return *a.SIPEnabled
}

// AccountPatch describes optional fields to update atomically on an Account.
type AccountPatch struct {
	Name               *string
	Token              *string
	RefreshToken       *string
	Operator           *int
	Enabled            *bool
	Primary            *bool
	Brand              *string
	SubscriberID       *string
	DeviceManufacturer *string
	DeviceModel        *string
	FCMEnabled         *bool
	FCMCredentials     *FCMCredentials
	SIPEnabled         *bool
}

// StoreFile is the persisted v2 multi-account JSON structure.
type StoreFile struct {
	Version        string    `json:"version"`
	Port           int       `json:"port"`
	PrimaryAccount string    `json:"primary_account"`
	Settings       Settings  `json:"settings,omitzero"`
	Accounts       []Account `json:"accounts"`
}

// Store manages multi-account configuration with thread-safe in-memory state
// and crash-safe persistence to a single JSON file.
type Store struct {
	mu                sync.RWMutex
	path              string
	port              int
	primaryID         string
	settings          Settings
	accounts          []Account
	defaultFCMEnabled *bool
	defaultSIPEnabled *bool
}

// InitStore parses CLI flags and environment variables, loads (or migrates) the
// configuration file, applies any explicit overrides, and returns a ready Store.
func InitStore() *Store {
	store, err := InitStoreFromArgs(os.Args[1:])
	if err != nil {
		log.Printf("config init warning: %v", err)
	}
	return store
}

// InitStoreFromArgs initializes a Store from the provided CLI argument slice
// and current process environment. Separated from InitStore for testability.
func InitStoreFromArgs(args []string) (*Store, error) {
	fs := flag.NewFlagSet("domru", flag.ContinueOnError)

	configPath := lookupEnvOrString("DOMRU_CONFIG", ConfigFileName)
	var (
		flagConfig         string
		flagToken          string
		flagRefresh        string
		flagLogin          int
		flagOperator       int
		flagPort           int
		flagUUID           string
		flagAPIKey         string
		flagWebhookURL     string
		flagWebhookSecret  string
		flagGo2RTCURL      string
		flagGo2RTCRTSPHost string
		flagGo2RTCUsername string
		flagGo2RTCPassword string
		flagGo2RTCKeepWarm bool
		flagFCMEnabled     bool
		flagSIPEnabled     bool
	)

	fs.StringVar(&flagConfig, "config", configPath, "path to config file")
	fs.StringVar(&flagToken, "token", "", "dom.ru token")
	fs.StringVar(&flagRefresh, "refresh", "", "dom.ru refresh token")
	fs.IntVar(&flagLogin, "login", 0, "dom.ru login (or phone in format 71231234567)")
	fs.IntVar(&flagOperator, "operator", 0, "dom.ru operator")
	fs.IntVar(&flagPort, "port", 0, "listen port")
	fs.StringVar(&flagUUID, "uuid", "", "dom.ru device uuid")
	fs.StringVar(&flagAPIKey, "api-key", "", "API key required for /v2 endpoints")
	fs.StringVar(&flagWebhookURL, "webhook-url", "", "webhook URL for doorbell events")
	fs.StringVar(&flagWebhookSecret, "webhook-secret", "", "HMAC secret for webhook signatures")
	fs.StringVar(&flagGo2RTCURL, "go2rtc-url", "", "go2rtc HTTP API base URL")
	fs.StringVar(&flagGo2RTCRTSPHost, "go2rtc-rtsp-host", "", "go2rtc RTSP host[:port]")
	fs.StringVar(&flagGo2RTCUsername, "go2rtc-username", "", "go2rtc HTTP Basic Auth username")
	fs.StringVar(&flagGo2RTCPassword, "go2rtc-password", "", "go2rtc HTTP Basic Auth password")
	fs.BoolVar(&flagGo2RTCKeepWarm, "go2rtc-keep-warm", false, "keep go2rtc camera streams warm via preload")
	fs.BoolVar(&flagFCMEnabled, "fcm-enabled", true, "enable FCM push listener")
	fs.BoolVar(&flagSIPEnabled, "sip-enabled", true, "enable SIP two-way audio")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})

	store, migrated, err := LoadStore(flagConfig)
	if err != nil {
		log.Printf("error loading config %s: %v; starting with empty store", flagConfig, err)
		store = NewStore(flagConfig)
	}

	// Apply port override from env or flag (flag wins over env, env wins over file).
	portChanged := false
	if envPort, ok := lookupEnvInt("DOMRU_PORT"); ok && envPort > 0 {
		store.SetPort(envPort)
		portChanged = true
	}
	if visited["port"] && flagPort > 0 {
		store.SetPort(flagPort)
		portChanged = true
	}

	// Collect global settings overrides from env and flags (flag wins over env).
	var (
		ovAPIKey         *string
		ovWebhookURL     *string
		ovWebhookSecret  *string
		ovGo2RTCURL      *string
		ovGo2RTCRTSPHost *string
		ovGo2RTCUsername *string
		ovGo2RTCPassword *string
		ovGo2RTCKeepWarm *bool
		ovFCMEnabled     *bool
		ovSIPEnabled     *bool
	)

	if v, ok := os.LookupEnv("DOMRU_API_KEY"); ok && v != "" {
		ovAPIKey = &v
	}
	if v, ok := os.LookupEnv("DOMRU_WEBHOOK_URL"); ok && v != "" {
		ovWebhookURL = &v
	}
	if v, ok := os.LookupEnv("DOMRU_WEBHOOK_SECRET"); ok && v != "" {
		ovWebhookSecret = &v
	}
	if v, ok := os.LookupEnv("DOMRU_GO2RTC_URL"); ok && v != "" {
		ovGo2RTCURL = &v
	}
	if v, ok := os.LookupEnv("DOMRU_GO2RTC_RTSP_HOST"); ok && v != "" {
		ovGo2RTCRTSPHost = &v
	}
	if v, ok := os.LookupEnv("DOMRU_GO2RTC_USERNAME"); ok && v != "" {
		ovGo2RTCUsername = &v
	}
	if v, ok := os.LookupEnv("DOMRU_GO2RTC_PASSWORD"); ok && v != "" {
		ovGo2RTCPassword = &v
	}
	if b, ok := lookupEnvBool("DOMRU_GO2RTC_KEEP_WARM"); ok {
		ovGo2RTCKeepWarm = &b
	}
	if b, ok := lookupEnvBool("DOMRU_FCM_ENABLED"); ok {
		ovFCMEnabled = &b
	}
	if b, ok := lookupEnvBool("DOMRU_SIP_ENABLED"); ok {
		ovSIPEnabled = &b
	}

	if visited["api-key"] {
		ovAPIKey = &flagAPIKey
	}
	if visited["webhook-url"] {
		ovWebhookURL = &flagWebhookURL
	}
	if visited["webhook-secret"] {
		ovWebhookSecret = &flagWebhookSecret
	}
	if visited["go2rtc-url"] {
		ovGo2RTCURL = &flagGo2RTCURL
	}
	if visited["go2rtc-rtsp-host"] {
		ovGo2RTCRTSPHost = &flagGo2RTCRTSPHost
	}
	if visited["go2rtc-username"] {
		ovGo2RTCUsername = &flagGo2RTCUsername
	}
	if visited["go2rtc-password"] {
		ovGo2RTCPassword = &flagGo2RTCPassword
	}
	if visited["go2rtc-keep-warm"] {
		ovGo2RTCKeepWarm = &flagGo2RTCKeepWarm
	}
	if visited["fcm-enabled"] {
		ovFCMEnabled = &flagFCMEnabled
	}
	if visited["sip-enabled"] {
		ovSIPEnabled = &flagSIPEnabled
	}

	settingsChanged := store.applySettingsOverrides(
		ovAPIKey,
		ovWebhookURL,
		ovWebhookSecret,
		ovGo2RTCURL,
		ovGo2RTCRTSPHost,
		ovGo2RTCUsername,
		ovGo2RTCPassword,
		ovGo2RTCKeepWarm,
	)
	accountFlagsChanged := store.applyAccountFlagOverrides(ovFCMEnabled, ovSIPEnabled)

	// Collect explicit credential overrides from env and flags.
	var (
		hasOverride bool
		ovToken     *string
		ovRefresh   *string
		ovLogin     *int
		ovOperator  *int
		ovUUID      *string
	)

	if v, ok := os.LookupEnv("DOMRU_TOKEN"); ok && v != "" {
		ovToken = &v
		hasOverride = true
	}
	if v, ok := os.LookupEnv("DOMRU_REFRESH"); ok && v != "" {
		ovRefresh = &v
		hasOverride = true
	}
	if v, ok := lookupEnvInt("DOMRU_LOGIN"); ok && v > 0 {
		ovLogin = &v
		hasOverride = true
	}
	if v, ok := lookupEnvInt("DOMRU_OPERATOR"); ok && v > 0 {
		ovOperator = &v
		hasOverride = true
	}
	if v, ok := os.LookupEnv("DOMRU_UUID"); ok && v != "" {
		ovUUID = &v
		hasOverride = true
	}

	if visited["token"] {
		ovToken = &flagToken
		hasOverride = true
	}
	if visited["refresh"] {
		ovRefresh = &flagRefresh
		hasOverride = true
	}
	if visited["login"] {
		ovLogin = &flagLogin
		hasOverride = true
	}
	if visited["operator"] {
		ovOperator = &flagOperator
		hasOverride = true
	}
	if visited["uuid"] {
		ovUUID = &flagUUID
		hasOverride = true
	}

	if hasOverride {
		if err := store.applyPrimaryOverride(ovLogin, ovOperator, ovToken, ovRefresh, ovUUID); err != nil {
			log.Printf("error applying credential overrides: %v", err)
		}
	} else if migrated || portChanged || settingsChanged || accountFlagsChanged {
		if err := store.Save(); err != nil {
			log.Printf("error saving config %s: %v", flagConfig, err)
		}
	}

	return store, nil
}

// NewStore returns an empty in-memory Store bound to path.
func NewStore(path string) *Store {
	return &Store{
		path:     path,
		port:     DefaultPort,
		accounts: make([]Account, 0),
	}
}

// LoadStore reads either a v2 multi-account file or a legacy v1 single-account
// file from path. An absent or 0-byte file produces an empty Store without error.
// The second return value reports whether a legacy v1 file was migrated in memory.
func LoadStore(path string) (*Store, bool, error) {
	store := NewStore(path)

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return store, false, nil
		}
		return store, false, fmt.Errorf("read config: %w", err)
	}

	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return store, false, nil
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return store, false, fmt.Errorf("parse config JSON: %w", err)
	}

	_, hasAccounts := raw["accounts"]
	_, hasSettings := raw["settings"]
	_, hasVersion := raw["version"]
	if hasAccounts || hasSettings || hasVersion {
		if err := store.loadV2(trimmed, raw["accounts"]); err != nil {
			return store, false, err
		}
		return store, false, nil
	}

	// Legacy v1 single-account format.
	var legacy Config
	if err := json.Unmarshal(trimmed, &legacy); err != nil {
		return store, false, fmt.Errorf("parse legacy config: %w", err)
	}

	if legacy.Port > 0 {
		store.port = legacy.Port
	}

	if legacy.Login > 0 || legacy.Token != "" || legacy.RefreshToken != "" {
		accUUID := legacy.UUID
		if accUUID == "" {
			accUUID = uuid.New().String()
		}
		name := "Primary account"
		if legacy.Login > 0 {
			name = fmt.Sprintf("Account %d", legacy.Login)
		}
		acc := Account{
			ID:           uuid.New().String(),
			Name:         name,
			Login:        legacy.Login,
			Operator:     legacy.Operator,
			Token:        legacy.Token,
			RefreshToken: legacy.RefreshToken,
			UUID:         accUUID,
			Enabled:      true,
		}
		store.accounts = []Account{acc}
		store.primaryID = acc.ID
		return store, true, nil
	}

	return store, false, nil
}

func (s *Store) loadV2(fullData []byte, accRaw json.RawMessage) error {
	type v2Header struct {
		Version        string   `json:"version"`
		Port           int      `json:"port"`
		PrimaryAccount string   `json:"primary_account"`
		Settings       Settings `json:"settings"`
	}
	var hdr v2Header
	if err := json.Unmarshal(fullData, &hdr); err != nil {
		return fmt.Errorf("parse v2 config header: %w", err)
	}

	if hdr.Port > 0 {
		s.port = hdr.Port
	}
	s.primaryID = hdr.PrimaryAccount
	s.settings = cloneSettings(hdr.Settings)

	trimmedAcc := bytes.TrimSpace(accRaw)
	var accounts []Account
	switch {
	case len(trimmedAcc) == 0 || bytes.Equal(trimmedAcc, []byte("null")):
		accounts = make([]Account, 0)
	case bytes.HasPrefix(trimmedAcc, []byte("[")):
		if err := json.Unmarshal(trimmedAcc, &accounts); err != nil {
			return fmt.Errorf("parse v2 accounts list: %w", err)
		}
	case bytes.HasPrefix(trimmedAcc, []byte("{")):
		var accMap map[string]Account
		if err := json.Unmarshal(trimmedAcc, &accMap); err != nil {
			return fmt.Errorf("parse v2 accounts map: %w", err)
		}
		keys := make([]string, 0, len(accMap))
		for k := range accMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		accounts = make([]Account, 0, len(keys))
		for _, k := range keys {
			acc := accMap[k]
			if acc.ID == "" {
				acc.ID = k
			}
			accounts = append(accounts, acc)
		}
	default:
		return fmt.Errorf("invalid v2 accounts field")
	}

	seen := make(map[string]bool, len(accounts))
	cleaned := make([]Account, 0, len(accounts))
	for _, acc := range accounts {
		if acc.ID == "" || seen[acc.ID] {
			acc.ID = uuid.New().String()
		}
		seen[acc.ID] = true
		if acc.UUID == "" {
			acc.UUID = uuid.New().String()
		}
		if acc.Name == "" {
			if acc.Login > 0 {
				acc.Name = fmt.Sprintf("Account %d", acc.Login)
			} else {
				acc.Name = "Account " + acc.ID[:8]
			}
		}
		cleaned = append(cleaned, acc)
	}

	s.accounts = cleaned
	s.ensurePrimaryLocked()
	return nil
}

// Path returns the backing config file path.
func (s *Store) Path() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.path
}

// Port returns the configured HTTP listen port.
func (s *Store) Port() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.port <= 0 {
		return DefaultPort
	}
	return s.port
}

// SetPort updates the listen port in memory.
func (s *Store) SetPort(port int) {
	if port <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.port = port
}

// Settings returns a deep copy of the global runtime settings.
func (s *Store) Settings() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneSettings(s.settings)
}

// UpdateSettings atomically applies fn to a copy of the global settings and
// persists the store, rolling back on save failure.
func (s *Store) UpdateSettings(fn func(*Settings)) (Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	prev := cloneSettings(s.settings)
	next := cloneSettings(s.settings)
	if fn != nil {
		fn(&next)
	}
	s.settings = cloneSettings(next)

	if err := s.saveLocked(); err != nil {
		s.settings = prev
		return Settings{}, err
	}

	return cloneSettings(s.settings), nil
}

// UpdateFCMCredentials atomically replaces (or clears when creds is nil) the
// persisted FCM credentials for the given account, rolling back on save error.
func (s *Store) UpdateFCMCredentials(accountID string, creds *FCMCredentials) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	idx := s.indexByIDLocked(accountID)
	if idx < 0 {
		return ErrAccountNotFound
	}

	prevAccounts := cloneAccounts(s.accounts)
	s.accounts[idx].FCMCredentials = cloneFCMCredentials(creds)

	if err := s.saveLocked(); err != nil {
		s.accounts = prevAccounts
		return err
	}

	return nil
}

// PrimaryID returns the current primary account ID, or "" if none.
func (s *Store) PrimaryID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.primaryID
}

// List returns copies of all accounts in deterministic order.
func (s *Store) List() []Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneAccounts(s.accounts)
}

// Enabled returns copies of all enabled accounts in deterministic order.
func (s *Store) Enabled() []Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Account, 0, len(s.accounts))
	for _, acc := range s.accounts {
		if acc.Enabled {
			out = append(out, cloneAccount(acc))
		}
	}
	return out
}

// Get returns a copy of the account with the given ID.
func (s *Store) Get(id string) (Account, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, acc := range s.accounts {
		if acc.ID == id {
			return cloneAccount(acc), true
		}
	}
	return Account{}, false
}

// Primary returns a copy of the primary enabled account.
func (s *Store) Primary() (Account, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.primaryID != "" {
		for _, acc := range s.accounts {
			if acc.ID == s.primaryID && acc.Enabled {
				return cloneAccount(acc), true
			}
		}
	}
	for _, acc := range s.accounts {
		if acc.Enabled {
			return cloneAccount(acc), true
		}
	}
	return Account{}, false
}

// HasEnabled returns true if at least one enabled account is configured.
func (s *Store) HasEnabled() bool {
	_, ok := s.Primary()
	return ok
}

// Add validates and appends a new account, persisting the store to disk.
func (s *Store) Add(acc Account) (Account, error) {
	if acc.Login <= 0 {
		return Account{}, fmt.Errorf("%w: login must be positive", ErrInvalidAccount)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	acc = cloneAccount(acc)
	if acc.ID == "" || s.indexByIDLocked(acc.ID) >= 0 {
		acc.ID = uuid.New().String()
	}
	if acc.UUID == "" {
		acc.UUID = uuid.New().String()
	}
	acc.Name = strings.TrimSpace(acc.Name)
	if acc.Name == "" {
		acc.Name = fmt.Sprintf("Account %d", acc.Login)
	}
	if acc.FCMEnabled == nil && s.defaultFCMEnabled != nil {
		acc.FCMEnabled = cloneBoolPtr(s.defaultFCMEnabled)
	}
	if acc.SIPEnabled == nil && s.defaultSIPEnabled != nil {
		acc.SIPEnabled = cloneBoolPtr(s.defaultSIPEnabled)
	}

	prevAccounts := cloneAccounts(s.accounts)
	prevPrimary := s.primaryID

	s.accounts = append(s.accounts, acc)
	s.ensurePrimaryLocked()

	if err := s.saveLocked(); err != nil {
		s.accounts = prevAccounts
		s.primaryID = prevPrimary
		return Account{}, err
	}

	return cloneAccount(acc), nil
}

// UpsertFromLogin updates an existing matching account (by Login + Operator +
// ContractID, or Login + Operator when ContractID is empty and Name matches) or
// adds a new enabled account if none matches.
func (s *Store) UpsertFromLogin(acc Account) (Account, error) {
	if acc.Login <= 0 {
		return Account{}, fmt.Errorf("%w: login must be positive", ErrInvalidAccount)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	prevAccounts := cloneAccounts(s.accounts)
	prevPrimary := s.primaryID

	acc = cloneAccount(acc)
	acc.Name = strings.TrimSpace(acc.Name)
	if acc.Name == "" {
		acc.Name = fmt.Sprintf("Account %d", acc.Login)
	}
	if acc.UUID == "" {
		acc.UUID = uuid.New().String()
	}
	acc.Enabled = true

	matchIdx := -1
	for i, existing := range s.accounts {
		if existing.Login != acc.Login || existing.Operator != acc.Operator {
			continue
		}
		if acc.ContractID != "" && existing.ContractID == acc.ContractID {
			matchIdx = i
			break
		}
		if acc.ContractID == "" && existing.ContractID == "" && existing.Name == acc.Name {
			matchIdx = i
			break
		}
	}

	var saved Account
	if matchIdx >= 0 {
		existing := s.accounts[matchIdx]
		existing.Token = acc.Token
		existing.RefreshToken = acc.RefreshToken
		existing.UUID = acc.UUID
		existing.Enabled = true
		if acc.Name != "" {
			existing.Name = acc.Name
		}
		if acc.ContractID != "" {
			existing.ContractID = acc.ContractID
		}
		if acc.Brand != "" {
			existing.Brand = acc.Brand
		}
		if acc.SubscriberID != "" {
			existing.SubscriberID = acc.SubscriberID
		}
		if acc.DeviceManufacturer != "" {
			existing.DeviceManufacturer = acc.DeviceManufacturer
		}
		if acc.DeviceModel != "" {
			existing.DeviceModel = acc.DeviceModel
		}
		if acc.FCMEnabled != nil {
			existing.FCMEnabled = cloneBoolPtr(acc.FCMEnabled)
		}
		if acc.FCMCredentials != nil {
			existing.FCMCredentials = cloneFCMCredentials(acc.FCMCredentials)
		}
		if acc.SIPEnabled != nil {
			existing.SIPEnabled = cloneBoolPtr(acc.SIPEnabled)
		}
		s.accounts[matchIdx] = existing
		saved = existing
	} else {
		if acc.ID == "" || s.indexByIDLocked(acc.ID) >= 0 {
			acc.ID = uuid.New().String()
		}
		if acc.FCMEnabled == nil && s.defaultFCMEnabled != nil {
			acc.FCMEnabled = cloneBoolPtr(s.defaultFCMEnabled)
		}
		if acc.SIPEnabled == nil && s.defaultSIPEnabled != nil {
			acc.SIPEnabled = cloneBoolPtr(s.defaultSIPEnabled)
		}
		s.accounts = append(s.accounts, acc)
		saved = acc
	}

	s.ensurePrimaryLocked()

	if err := s.saveLocked(); err != nil {
		s.accounts = prevAccounts
		s.primaryID = prevPrimary
		return Account{}, err
	}

	return cloneAccount(saved), nil
}

// Update atomically applies patch to the account with the given ID and persists.
func (s *Store) Update(id string, patch AccountPatch) (Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	idx := s.indexByIDLocked(id)
	if idx < 0 {
		return Account{}, ErrAccountNotFound
	}

	prevAccounts := cloneAccounts(s.accounts)
	prevPrimary := s.primaryID

	acc := cloneAccount(s.accounts[idx])
	if patch.Name != nil {
		name := strings.TrimSpace(*patch.Name)
		if name == "" {
			return Account{}, fmt.Errorf("%w: name cannot be empty", ErrInvalidAccount)
		}
		acc.Name = name
	}
	if patch.Token != nil {
		acc.Token = *patch.Token
	}
	if patch.RefreshToken != nil {
		acc.RefreshToken = *patch.RefreshToken
	}
	if patch.Operator != nil {
		if *patch.Operator < 0 {
			return Account{}, fmt.Errorf("%w: operator cannot be negative", ErrInvalidAccount)
		}
		acc.Operator = *patch.Operator
	}
	if patch.Enabled != nil {
		acc.Enabled = *patch.Enabled
	}
	if patch.Brand != nil {
		acc.Brand = strings.TrimSpace(*patch.Brand)
	}
	if patch.SubscriberID != nil {
		acc.SubscriberID = strings.TrimSpace(*patch.SubscriberID)
	}
	if patch.DeviceManufacturer != nil {
		acc.DeviceManufacturer = strings.TrimSpace(*patch.DeviceManufacturer)
	}
	if patch.DeviceModel != nil {
		acc.DeviceModel = strings.TrimSpace(*patch.DeviceModel)
	}
	if patch.FCMEnabled != nil {
		acc.FCMEnabled = cloneBoolPtr(patch.FCMEnabled)
	}
	if patch.FCMCredentials != nil {
		acc.FCMCredentials = cloneFCMCredentials(patch.FCMCredentials)
	}
	if patch.SIPEnabled != nil {
		acc.SIPEnabled = cloneBoolPtr(patch.SIPEnabled)
	}

	s.accounts[idx] = acc

	if patch.Primary != nil && *patch.Primary {
		if !acc.Enabled {
			s.accounts = prevAccounts
			s.primaryID = prevPrimary
			return Account{}, fmt.Errorf("%w: cannot set disabled account as primary", ErrAccountDisabled)
		}
		s.primaryID = acc.ID
	}

	s.ensurePrimaryLocked()

	if err := s.saveLocked(); err != nil {
		s.accounts = prevAccounts
		s.primaryID = prevPrimary
		return Account{}, err
	}

	return cloneAccount(s.accounts[idx]), nil
}

// UpdateTokens atomically updates access and refresh tokens for an account.
func (s *Store) UpdateTokens(id, token, refreshToken string) error {
	_, err := s.Update(id, AccountPatch{
		Token:        &token,
		RefreshToken: &refreshToken,
	})
	return err
}

// SetPrimary designates an enabled account as the primary account.
func (s *Store) SetPrimary(id string) error {
	primary := true
	_, err := s.Update(id, AccountPatch{Primary: &primary})
	return err
}

// Delete removes an account by ID and persists the store.
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	idx := s.indexByIDLocked(id)
	if idx < 0 {
		return ErrAccountNotFound
	}

	prevAccounts := cloneAccounts(s.accounts)
	prevPrimary := s.primaryID

	s.accounts = append(s.accounts[:idx], s.accounts[idx+1:]...)
	s.ensurePrimaryLocked()

	if err := s.saveLocked(); err != nil {
		s.accounts = prevAccounts
		s.primaryID = prevPrimary
		return err
	}

	return nil
}

// Save writes the current store state to disk.
func (s *Store) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked()
}

func (s *Store) applySettingsOverrides(
	apiKey, webhookURL, webhookSecret *string,
	go2rtcURL, go2rtcRTSPHost, go2rtcUsername, go2rtcPassword *string,
	go2rtcKeepWarm *bool,
) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	changed := false
	if apiKey != nil {
		s.settings.APIKey = *apiKey
		changed = true
	}
	if webhookURL != nil {
		s.settings.Notifications.WebhookURL = *webhookURL
		changed = true
	}
	if webhookSecret != nil {
		s.settings.Notifications.WebhookSecret = *webhookSecret
		changed = true
	}
	if go2rtcURL != nil {
		s.settings.Go2RTC.BaseURL = *go2rtcURL
		if *go2rtcURL != "" {
			s.settings.Go2RTC.Enabled = true
		}
		changed = true
	}
	if go2rtcRTSPHost != nil {
		s.settings.Go2RTC.RTSPHost = *go2rtcRTSPHost
		changed = true
	}
	if go2rtcUsername != nil {
		s.settings.Go2RTC.Username = *go2rtcUsername
		changed = true
	}
	if go2rtcPassword != nil {
		s.settings.Go2RTC.Password = *go2rtcPassword
		changed = true
	}
	if go2rtcKeepWarm != nil {
		s.settings.Go2RTC.KeepWarm = *go2rtcKeepWarm
		changed = true
	}
	return changed
}

func (s *Store) applyAccountFlagOverrides(fcmEnabled, sipEnabled *bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	changed := false
	if fcmEnabled != nil {
		s.defaultFCMEnabled = cloneBoolPtr(fcmEnabled)
		for i := range s.accounts {
			s.accounts[i].FCMEnabled = cloneBoolPtr(fcmEnabled)
			changed = true
		}
	}
	if sipEnabled != nil {
		s.defaultSIPEnabled = cloneBoolPtr(sipEnabled)
		for i := range s.accounts {
			s.accounts[i].SIPEnabled = cloneBoolPtr(sipEnabled)
			changed = true
		}
	}
	return changed
}

func (s *Store) applyPrimaryOverride(login, operator *int, token, refresh, devUUID *string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	prevAccounts := cloneAccounts(s.accounts)
	prevPrimary := s.primaryID

	idx := -1
	if s.primaryID != "" {
		idx = s.indexByIDLocked(s.primaryID)
	}
	if idx < 0 && len(s.accounts) > 0 {
		idx = 0
	}

	if idx >= 0 {
		acc := cloneAccount(s.accounts[idx])
		if login != nil {
			acc.Login = *login
		}
		if operator != nil {
			acc.Operator = *operator
		}
		if token != nil {
			acc.Token = *token
		}
		if refresh != nil {
			acc.RefreshToken = *refresh
		}
		if devUUID != nil && *devUUID != "" {
			acc.UUID = *devUUID
		}
		if acc.UUID == "" {
			acc.UUID = uuid.New().String()
		}
		acc.Enabled = true
		s.accounts[idx] = acc
	} else {
		acc := Account{
			ID:         uuid.New().String(),
			UUID:       uuid.New().String(),
			Enabled:    true,
			FCMEnabled: cloneBoolPtr(s.defaultFCMEnabled),
			SIPEnabled: cloneBoolPtr(s.defaultSIPEnabled),
		}
		if login != nil {
			acc.Login = *login
		}
		if operator != nil {
			acc.Operator = *operator
		}
		if token != nil {
			acc.Token = *token
		}
		if refresh != nil {
			acc.RefreshToken = *refresh
		}
		if devUUID != nil && *devUUID != "" {
			acc.UUID = *devUUID
		}
		if acc.Login > 0 {
			acc.Name = fmt.Sprintf("Account %d", acc.Login)
		} else {
			acc.Name = "Primary account"
		}
		s.accounts = append(s.accounts, acc)
		s.primaryID = acc.ID
	}

	s.ensurePrimaryLocked()

	if err := s.saveLocked(); err != nil {
		s.accounts = prevAccounts
		s.primaryID = prevPrimary
		return err
	}
	return nil
}

func (s *Store) indexByIDLocked(id string) int {
	for i, acc := range s.accounts {
		if acc.ID == id {
			return i
		}
	}
	return -1
}

func (s *Store) ensurePrimaryLocked() {
	if s.primaryID != "" {
		for _, acc := range s.accounts {
			if acc.ID == s.primaryID && acc.Enabled {
				return
			}
		}
	}
	s.primaryID = ""
	for _, acc := range s.accounts {
		if acc.Enabled {
			s.primaryID = acc.ID
			return
		}
	}
}

func (s *Store) saveLocked() error {
	if s.path == "" {
		return nil
	}

	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		// Directory may not be creatable if only the target file is bind-mounted;
		// continue to see if direct write succeeds.
		log.Printf("config mkdir %s warning: %v", dir, err)
	}

	payload := StoreFile{
		Version:        ConfigVersion,
		Port:           s.port,
		PrimaryAccount: s.primaryID,
		Settings:       cloneSettings(s.settings),
		Accounts:       cloneAccounts(s.accounts),
	}
	if payload.Accounts == nil {
		payload.Accounts = make([]Account, 0)
	}

	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	data = append(data, '\n')

	if err := writeAtomic(s.path, data, 0600); err != nil {
		// Fall back to direct write for single-file Docker bind mounts where
		// rename over the mountpoint fails with EBUSY/EXDEV.
		if directErr := os.WriteFile(s.path, data, 0600); directErr != nil {
			return fmt.Errorf("write config %s: %w (direct fallback: %v)", s.path, err, directErr)
		}
	}
	return nil
}

func writeAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".account-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func cloneBoolPtr(b *bool) *bool {
	if b == nil {
		return nil
	}
	v := *b
	return &v
}

func cloneFCMCredentials(c *FCMCredentials) *FCMCredentials {
	if c == nil {
		return nil
	}
	cp := &FCMCredentials{
		ProjectID: c.ProjectID,
	}
	if len(c.Data) > 0 {
		cp.Data = append(json.RawMessage(nil), c.Data...)
	}
	return cp
}

func cloneSettings(s Settings) Settings {
	cp := s
	cp.Notifications.HAEventsEnabled = cloneBoolPtr(s.Notifications.HAEventsEnabled)
	return cp
}

func cloneAccount(acc Account) Account {
	cp := acc
	cp.FCMEnabled = cloneBoolPtr(acc.FCMEnabled)
	cp.FCMCredentials = cloneFCMCredentials(acc.FCMCredentials)
	cp.SIPEnabled = cloneBoolPtr(acc.SIPEnabled)
	return cp
}

func cloneAccounts(src []Account) []Account {
	dst := make([]Account, len(src))
	for i, acc := range src {
		dst[i] = cloneAccount(acc)
	}
	return dst
}

func lookupEnvOrString(key, defaultVal string) string {
	if val, ok := os.LookupEnv(key); ok {
		return val
	}
	return defaultVal
}

func lookupEnvInt(key string) (int, bool) {
	val, ok := os.LookupEnv(key)
	if !ok {
		return 0, false
	}
	x, err := strconv.Atoi(val)
	if err != nil {
		return 0, false
	}
	return x, true
}

func lookupEnvBool(key string) (bool, bool) {
	val, ok := os.LookupEnv(key)
	if !ok {
		return false, false
	}
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "1", "true", "t", "yes", "y", "on":
		return true, true
	case "0", "false", "f", "no", "n", "off":
		return false, true
	default:
		return false, false
	}
}
