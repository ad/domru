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

// Account represents a single Dom.ru account in the multi-account store.
type Account struct {
	ID           string `json:"id"`
	Name         string `json:"name,omitempty"`
	ContractID   string `json:"contract_id,omitempty"`
	Login        int    `json:"login"`
	Operator     int    `json:"operator"`
	Token        string `json:"token"`
	RefreshToken string `json:"refresh"`
	UUID         string `json:"uuid"`
	Enabled      bool   `json:"enabled"`
}

// AccountPatch describes optional fields to update atomically on an Account.
type AccountPatch struct {
	Name         *string
	Token        *string
	RefreshToken *string
	Operator     *int
	Enabled      *bool
	Primary      *bool
}

// StoreFile is the persisted v2 multi-account JSON structure.
type StoreFile struct {
	Version        string    `json:"version"`
	Port           int       `json:"port"`
	PrimaryAccount string    `json:"primary_account"`
	Accounts       []Account `json:"accounts"`
}

// Store manages multi-account configuration with thread-safe in-memory state
// and crash-safe persistence to a single JSON file.
type Store struct {
	mu        sync.RWMutex
	path      string
	port      int
	primaryID string
	accounts  []Account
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
		flagConfig   string
		flagToken    string
		flagRefresh  string
		flagLogin    int
		flagOperator int
		flagPort     int
		flagUUID     string
	)

	fs.StringVar(&flagConfig, "config", configPath, "path to config file")
	fs.StringVar(&flagToken, "token", "", "dom.ru token")
	fs.StringVar(&flagRefresh, "refresh", "", "dom.ru refresh token")
	fs.IntVar(&flagLogin, "login", 0, "dom.ru login (or phone in format 71231234567)")
	fs.IntVar(&flagOperator, "operator", 0, "dom.ru operator")
	fs.IntVar(&flagPort, "port", 0, "listen port")
	fs.StringVar(&flagUUID, "uuid", "", "dom.ru device uuid")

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
	} else if migrated || portChanged {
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

	if accRaw, hasAccounts := raw["accounts"]; hasAccounts {
		if err := store.loadV2(trimmed, accRaw); err != nil {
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
		Version        string `json:"version"`
		Port           int    `json:"port"`
		PrimaryAccount string `json:"primary_account"`
	}
	var hdr v2Header
	if err := json.Unmarshal(fullData, &hdr); err != nil {
		return fmt.Errorf("parse v2 config header: %w", err)
	}

	if hdr.Port > 0 {
		s.port = hdr.Port
	}
	s.primaryID = hdr.PrimaryAccount

	trimmedAcc := bytes.TrimSpace(accRaw)
	var accounts []Account
	switch {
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
	case bytes.Equal(trimmedAcc, []byte("null")):
		accounts = make([]Account, 0)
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
	out := make([]Account, len(s.accounts))
	copy(out, s.accounts)
	return out
}

// Enabled returns copies of all enabled accounts in deterministic order.
func (s *Store) Enabled() []Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Account, 0, len(s.accounts))
	for _, acc := range s.accounts {
		if acc.Enabled {
			out = append(out, acc)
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
			return acc, true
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
				return acc, true
			}
		}
	}
	for _, acc := range s.accounts {
		if acc.Enabled {
			return acc, true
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

	prevAccounts := cloneAccounts(s.accounts)
	prevPrimary := s.primaryID

	s.accounts = append(s.accounts, acc)
	s.ensurePrimaryLocked()

	if err := s.saveLocked(); err != nil {
		s.accounts = prevAccounts
		s.primaryID = prevPrimary
		return Account{}, err
	}

	return acc, nil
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
		s.accounts[matchIdx] = existing
		saved = existing
	} else {
		if acc.ID == "" || s.indexByIDLocked(acc.ID) >= 0 {
			acc.ID = uuid.New().String()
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

	return saved, nil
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

	acc := s.accounts[idx]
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

	return s.accounts[idx], nil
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
		acc := s.accounts[idx]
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
			ID:      uuid.New().String(),
			UUID:    uuid.New().String(),
			Enabled: true,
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
		Accounts:       s.accounts,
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

func cloneAccounts(src []Account) []Account {
	dst := make([]Account, len(src))
	copy(dst, src)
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
