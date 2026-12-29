package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestLoadStore_MissingAndEmptyFile(t *testing.T) {
	dir := t.TempDir()

	// Missing file -> empty store without error.
	s, migrated, err := LoadStore(filepath.Join(dir, "nonexistent.json"))
	if err != nil {
		t.Fatalf("unexpected error for missing file: %v", err)
	}
	if migrated {
		t.Fatalf("expected migrated=false for missing file")
	}
	if s.Port() != DefaultPort || len(s.List()) != 0 {
		t.Fatalf("unexpected initial store state: port=%d accounts=%d", s.Port(), len(s.List()))
	}

	// 0-byte file (like Dockerfile touch) -> empty store without error.
	emptyPath := filepath.Join(dir, "account.json")
	if err := os.WriteFile(emptyPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	s, migrated, err = LoadStore(emptyPath)
	if err != nil {
		t.Fatalf("unexpected error for empty file: %v", err)
	}
	if migrated || len(s.List()) != 0 {
		t.Fatalf("expected empty non-migrated store, got migrated=%v len=%d", migrated, len(s.List()))
	}
}

func TestLoadStore_LegacyV1Migration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "account.json")

	// Legacy config without UUID (like older installs / example.accounts.json).
	legacyJSON := `{"token":"tok1","refresh":"ref1","login":79123456789,"operator":2,"port":19000}`
	if err := os.WriteFile(path, []byte(legacyJSON), 0644); err != nil {
		t.Fatal(err)
	}

	s, migrated, err := LoadStore(path)
	if err != nil {
		t.Fatalf("LoadStore legacy failed: %v", err)
	}
	if !migrated {
		t.Fatalf("expected migrated=true")
	}
	if s.Port() != 19000 {
		t.Fatalf("expected port 19000, got %d", s.Port())
	}

	acc, ok := s.Primary()
	if !ok {
		t.Fatalf("expected primary account after migration")
	}
	if acc.Login != 79123456789 || acc.Operator != 2 || acc.Token != "tok1" || acc.RefreshToken != "ref1" {
		t.Fatalf("unexpected migrated account: %+v", acc)
	}
	if acc.UUID == "" || acc.ID == "" {
		t.Fatalf("expected generated ID and UUID, got id=%q uuid=%q", acc.ID, acc.UUID)
	}

	if err := s.Save(); err != nil {
		t.Fatalf("save migrated store: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Fatalf("expected 0600 permissions, got %o", perm)
	}

	// Reload as v2 -> migrated=false and same account preserved.
	s2, migrated2, err := LoadStore(path)
	if err != nil {
		t.Fatalf("reload v2 failed: %v", err)
	}
	if migrated2 {
		t.Fatalf("expected migrated=false on v2 reload")
	}
	acc2, ok := s2.Primary()
	if !ok || acc2.ID != acc.ID || acc2.UUID != acc.UUID || s2.Port() != 19000 {
		t.Fatalf("reloaded account mismatch: %+v vs %+v", acc2, acc)
	}
}

func TestLoadStore_V2MapFormat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "accounts.json")

	raw := `{
		"version": "2.0",
		"primary_account": "b-id",
		"accounts": {
			"b-id": {"id": "b-id", "name": "Second", "login": 79000000002, "operator": 2, "token": "tb", "refresh": "rb", "uuid": "u-b", "enabled": true},
			"a-id": {"id": "a-id", "name": "First", "login": 79000000001, "operator": 1, "token": "ta", "refresh": "ra", "uuid": "u-a", "enabled": true}
		}
	}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}

	s, migrated, err := LoadStore(path)
	if err != nil {
		t.Fatalf("LoadStore v2 map failed: %v", err)
	}
	if migrated {
		t.Fatalf("expected migrated=false for v2 map")
	}
	list := s.List()
	if len(list) != 2 || list[0].ID != "a-id" || list[1].ID != "b-id" {
		t.Fatalf("expected deterministic sorted list [a-id, b-id], got %+v", list)
	}
	primary, ok := s.Primary()
	if !ok || primary.ID != "b-id" {
		t.Fatalf("expected primary b-id, got %+v", primary)
	}
}

func TestStore_CRUDPrimaryAndAtomicRename(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account.json")
	s := NewStore(path)

	if _, err := s.Add(Account{Login: 0}); !errors.Is(err, ErrInvalidAccount) {
		t.Fatalf("expected ErrInvalidAccount for login=0, got %v", err)
	}

	a1, err := s.Add(Account{Name: "Home", Login: 79111111111, Operator: 2, Token: "t1", RefreshToken: "r1", Enabled: true})
	if err != nil {
		t.Fatalf("Add a1: %v", err)
	}
	a2, err := s.Add(Account{Name: "Office", Login: 79222222222, Operator: 3, Token: "t2", RefreshToken: "r2", Enabled: true})
	if err != nil {
		t.Fatalf("Add a2: %v", err)
	}

	if s.PrimaryID() != a1.ID {
		t.Fatalf("expected a1 as primary, got %s", s.PrimaryID())
	}

	// Renaming primary must preserve primary status and ID.
	newName := "Home Updated"
	updated, err := s.Update(a1.ID, AccountPatch{Name: &newName})
	if err != nil {
		t.Fatalf("Update name: %v", err)
	}
	if updated.Name != newName || s.PrimaryID() != a1.ID {
		t.Fatalf("rename broke primary or name: updated=%+v primary=%s", updated, s.PrimaryID())
	}

	// Disabling primary promotes a2 deterministically.
	disabled := false
	if _, err := s.Update(a1.ID, AccountPatch{Enabled: &disabled}); err != nil {
		t.Fatalf("disable a1: %v", err)
	}
	if s.PrimaryID() != a2.ID {
		t.Fatalf("expected a2 promoted to primary, got %s", s.PrimaryID())
	}

	// Cannot set disabled account as primary.
	if err := s.SetPrimary(a1.ID); !errors.Is(err, ErrAccountDisabled) {
		t.Fatalf("expected ErrAccountDisabled, got %v", err)
	}

	// Re-enable a1 and set as primary.
	enabled := true
	if _, err := s.Update(a1.ID, AccountPatch{Enabled: &enabled, Primary: &enabled}); err != nil {
		t.Fatalf("re-enable primary a1: %v", err)
	}
	if s.PrimaryID() != a1.ID {
		t.Fatalf("expected a1 primary again, got %s", s.PrimaryID())
	}

	// Delete a1 promotes a2.
	if err := s.Delete(a1.ID); err != nil {
		t.Fatalf("delete a1: %v", err)
	}
	if s.PrimaryID() != a2.ID || len(s.List()) != 1 {
		t.Fatalf("expected only a2 remaining as primary, got primary=%s len=%d", s.PrimaryID(), len(s.List()))
	}
}

func TestStore_UpsertFromLogin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account.json")
	s := NewStore(path)

	// 1st contract on phone 79111111111.
	acc1, err := s.UpsertFromLogin(Account{
		Name:         "ул. Ленина, д. 1",
		ContractID:   "contract-1",
		Login:        79111111111,
		Operator:     2,
		Token:        "tok-1",
		RefreshToken: "ref-1",
		UUID:         "uuid-1",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Re-auth same contract updates in place (no duplicate).
	acc1Updated, err := s.UpsertFromLogin(Account{
		Name:         "ул. Ленина, д. 1",
		ContractID:   "contract-1",
		Login:        79111111111,
		Operator:     2,
		Token:        "tok-1-new",
		RefreshToken: "ref-1-new",
		UUID:         "uuid-1b",
	})
	if err != nil {
		t.Fatal(err)
	}
	if acc1Updated.ID != acc1.ID || acc1Updated.Token != "tok-1-new" || len(s.List()) != 1 {
		t.Fatalf("expected in-place upsert, got %+v list=%d", acc1Updated, len(s.List()))
	}

	// 2nd contract on the SAME phone creates a separate account.
	acc2, err := s.UpsertFromLogin(Account{
		Name:         "ул. Мира, д. 5",
		ContractID:   "contract-2",
		Login:        79111111111,
		Operator:     2,
		Token:        "tok-2",
		RefreshToken: "ref-2",
		UUID:         "uuid-2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if acc2.ID == acc1.ID || len(s.List()) != 2 {
		t.Fatalf("expected 2 distinct accounts for different contracts, got %d", len(s.List()))
	}
}

func TestInitStoreFromArgs_FlagsAndEnv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "account.json")

	t.Setenv("DOMRU_PORT", "18123")
	t.Setenv("DOMRU_TOKEN", "env-token")
	t.Setenv("DOMRU_REFRESH", "env-refresh")
	t.Setenv("DOMRU_LOGIN", "79333333333")
	t.Setenv("DOMRU_OPERATOR", "5")

	// CLI -port overrides DOMRU_PORT.
	s, err := InitStoreFromArgs([]string{"-config=" + path, "-port=18999"})
	if err != nil {
		t.Fatalf("InitStoreFromArgs: %v", err)
	}
	if s.Port() != 18999 {
		t.Fatalf("expected port 18999, got %d", s.Port())
	}
	acc, ok := s.Primary()
	if !ok || acc.Login != 79333333333 || acc.Operator != 5 || acc.Token != "env-token" || acc.RefreshToken != "env-refresh" {
		t.Fatalf("unexpected primary from env/flags: %+v", acc)
	}

	// Verify persisted JSON is valid v2.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var sf StoreFile
	if err := json.Unmarshal(data, &sf); err != nil {
		t.Fatalf("invalid saved JSON: %v", err)
	}
	if sf.Port != 18999 || len(sf.Accounts) != 1 {
		t.Fatalf("unexpected saved StoreFile: %+v", sf)
	}
}

func TestStore_ConcurrentAccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account.json")
	s := NewStore(path)

	a, err := s.Add(Account{Name: "A", Login: 79000000001, Operator: 2, Token: "t0", RefreshToken: "r0", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := range 10 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_ = s.List()
			_ = s.Enabled()
			_, _ = s.Primary()
			_ = s.UpdateTokens(a.ID, "tok", "ref")
			if n%2 == 0 {
				_, _ = s.Add(Account{Login: 79000000100 + n, Operator: 2, Enabled: true})
			}
		}(i)
	}
	wg.Wait()

	if len(s.List()) < 1 {
		t.Fatalf("expected accounts after concurrent ops")
	}
}

func TestAccount_DefaultsAndV2MetadataPersistence(t *testing.T) {
	dir := t.TempDir()

	// 1. Legacy v1 file defaults fcm_enabled, sip_enabled, and ha_events_enabled to true.
	legacyPath := filepath.Join(dir, "legacy.json")
	if err := os.WriteFile(legacyPath, []byte(`{"token":"t","refresh":"r","login":79111111111,"operator":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	sLegacy, migrated, err := LoadStore(legacyPath)
	if err != nil || !migrated {
		t.Fatalf("LoadStore legacy: migrated=%v err=%v", migrated, err)
	}
	accLegacy, ok := sLegacy.Primary()
	if !ok {
		t.Fatal("expected primary account from legacy file")
	}
	if !accLegacy.IsFCMEnabled() || !accLegacy.IsSIPEnabled() {
		t.Fatalf("expected legacy defaults fcm=true sip=true, got fcm=%v sip=%v", accLegacy.IsFCMEnabled(), accLegacy.IsSIPEnabled())
	}
	if !sLegacy.Settings().Notifications.IsHAEventsEnabled() {
		t.Fatalf("expected default ha_events_enabled=true")
	}

	// 2. Existing v2 file without new fields loads cleanly with defaults=true.
	v2Path := filepath.Join(dir, "v2_minimal.json")
	v2Minimal := `{
		"version": "2.0",
		"port": 18000,
		"primary_account": "acc-1",
		"accounts": [
			{"id": "acc-1", "name": "Existing", "login": 79111111111, "operator": 2, "token": "t1", "refresh": "r1", "uuid": "u1", "enabled": true}
		]
	}`
	if err := os.WriteFile(v2Path, []byte(v2Minimal), 0600); err != nil {
		t.Fatal(err)
	}
	sMin, migrated, err := LoadStore(v2Path)
	if err != nil || migrated {
		t.Fatalf("LoadStore v2 minimal: migrated=%v err=%v", migrated, err)
	}
	accMin, ok := sMin.Get("acc-1")
	if !ok || accMin.Token != "t1" || !accMin.IsFCMEnabled() || !accMin.IsSIPEnabled() {
		t.Fatalf("unexpected v2 minimal account: %+v", accMin)
	}

	// 3. Full v2 metadata + settings round-trip.
	fullPath := filepath.Join(dir, "v2_full.json")
	s := NewStore(fullPath)
	fcmOff := false
	sipOn := true
	haOff := false

	added, err := s.Add(Account{
		ID:                 "acc-full",
		Name:               "My Home",
		ContractID:         "c-100",
		Login:              79222222222,
		Operator:           1,
		Token:              "tok",
		RefreshToken:       "ref",
		UUID:               "uuid-full",
		Enabled:            true,
		Brand:              "ntk",
		SubscriberID:       "sub-42",
		DeviceManufacturer: "Google",
		DeviceModel:        "Pixel 8",
		FCMEnabled:         &fcmOff,
		FCMCredentials: &FCMCredentials{
			ProjectID: "ntk-myhome",
			Data:      json.RawMessage(`{"android_id":12345,"token":"fcm-tok"}`),
		},
		SIPEnabled: &sipOn,
	})
	if err != nil {
		t.Fatalf("Add full account: %v", err)
	}
	if added.IsFCMEnabled() || !added.IsSIPEnabled() {
		t.Fatalf("unexpected flags on added account: fcm=%v sip=%v", added.IsFCMEnabled(), added.IsSIPEnabled())
	}

	updatedSettings, err := s.UpdateSettings(func(st *Settings) {
		st.APIKey = "super-secret-key"
		st.Go2RTC = Go2RTCSettings{
			Enabled:        true,
			BaseURL:        "http://go2rtc:1984",
			RTSPHost:       "192.168.1.50:8554",
			Username:       "admin",
			Password:       "pass",
			KeepWarm:       true,
			KeepWarmHidden: true,
		}
		st.Notifications = NotificationSettings{
			WebhookURL:      "https://hooks.example.com/domru",
			WebhookSecret:   "hmac-sec",
			HAEventsEnabled: &haOff,
		}
	})
	if err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}
	if updatedSettings.Notifications.IsHAEventsEnabled() {
		t.Fatalf("expected ha_events_enabled=false")
	}

	// Reload from disk and verify every single field.
	reloaded, migrated, err := LoadStore(fullPath)
	if err != nil || migrated {
		t.Fatalf("reload full store: migrated=%v err=%v", migrated, err)
	}
	st := reloaded.Settings()
	if st.APIKey != "super-secret-key" ||
		!st.Go2RTC.Enabled ||
		st.Go2RTC.BaseURL != "http://go2rtc:1984" ||
		st.Go2RTC.RTSPHost != "192.168.1.50:8554" ||
		st.Go2RTC.Username != "admin" ||
		st.Go2RTC.Password != "pass" ||
		!st.Go2RTC.KeepWarm ||
		!st.Go2RTC.KeepWarmHidden ||
		st.Notifications.WebhookURL != "https://hooks.example.com/domru" ||
		st.Notifications.WebhookSecret != "hmac-sec" ||
		st.Notifications.IsHAEventsEnabled() {
		t.Fatalf("reloaded settings mismatch: %+v", st)
	}

	accReloaded, ok := reloaded.Get("acc-full")
	if !ok {
		t.Fatal("expected acc-full after reload")
	}
	if accReloaded.Brand != "ntk" ||
		accReloaded.SubscriberID != "sub-42" ||
		accReloaded.DeviceManufacturer != "Google" ||
		accReloaded.DeviceModel != "Pixel 8" ||
		accReloaded.IsFCMEnabled() ||
		!accReloaded.IsSIPEnabled() ||
		accReloaded.FCMCredentials == nil ||
		accReloaded.FCMCredentials.ProjectID != "ntk-myhome" ||
		string(accReloaded.FCMCredentials.Data) == "" {
		t.Fatalf("reloaded account metadata mismatch: %+v", accReloaded)
	}

	// Verify deep-copy isolation: mutating returned structs does not affect Store.
	accReloaded.FCMCredentials.ProjectID = "mutated"
	accReloaded.FCMCredentials.Data[0] = 'X'
	*st.Notifications.HAEventsEnabled = true

	accCheck, _ := reloaded.Get("acc-full")
	if accCheck.FCMCredentials.ProjectID != "ntk-myhome" || accCheck.FCMCredentials.Data[0] == 'X' {
		t.Fatalf("store account was mutated via returned copy: %+v", accCheck.FCMCredentials)
	}
	if reloaded.Settings().Notifications.IsHAEventsEnabled() {
		t.Fatalf("store settings were mutated via returned copy")
	}

	// Verify UpsertFromLogin preserves existing metadata when omitted on re-login.
	reauthed, err := reloaded.UpsertFromLogin(Account{
		Name:         "My Home",
		ContractID:   "c-100",
		Login:        79222222222,
		Operator:     1,
		Token:        "tok-2",
		RefreshToken: "ref-2",
		UUID:         "uuid-full",
	})
	if err != nil {
		t.Fatalf("UpsertFromLogin re-auth: %v", err)
	}
	if reauthed.ID != "acc-full" || reauthed.Brand != "ntk" || reauthed.SubscriberID != "sub-42" ||
		reauthed.DeviceModel != "Pixel 8" || reauthed.IsFCMEnabled() || reauthed.FCMCredentials == nil ||
		reauthed.FCMCredentials.ProjectID != "ntk-myhome" {
		t.Fatalf("UpsertFromLogin clobbered existing metadata: %+v", reauthed)
	}
}

func TestStore_SettingsAndFCMCredentialsRollback(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "account.json")
	s := NewStore(path)

	acc, err := s.Add(Account{
		Name:     "Primary",
		Login:    79111111111,
		Operator: 2,
		Token:    "tok",
		Enabled:  true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// UpdateFCMCredentials succeeds and persists.
	creds := &FCMCredentials{
		ProjectID: "myhome-3b9cc",
		Data:      json.RawMessage(`{"token":"push-1"}`),
	}
	if err := s.UpdateFCMCredentials(acc.ID, creds); err != nil {
		t.Fatalf("UpdateFCMCredentials: %v", err)
	}
	got, _ := s.Get(acc.ID)
	if got.FCMCredentials == nil || got.FCMCredentials.ProjectID != "myhome-3b9cc" {
		t.Fatalf("expected persisted FCM credentials, got %+v", got.FCMCredentials)
	}

	// Unknown account returns ErrAccountNotFound.
	if err := s.UpdateFCMCredentials("missing-id", creds); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("expected ErrAccountNotFound, got %v", err)
	}

	// Seed initial settings.
	if _, err := s.UpdateSettings(func(st *Settings) {
		st.APIKey = "initial-key"
	}); err != nil {
		t.Fatal(err)
	}

	// Point backing path through a regular file so every save fails reliably (ENOTDIR).
	blocker := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.path = filepath.Join(blocker, "account.json")
	s.mu.Unlock()

	// UpdateSettings failure must roll back in-memory state.
	if _, err := s.UpdateSettings(func(st *Settings) {
		st.APIKey = "should-rollback"
		st.Go2RTC.Enabled = true
	}); err == nil {
		t.Fatalf("expected save error for UpdateSettings on unwritable path")
	}
	if st := s.Settings(); st.APIKey != "initial-key" || st.Go2RTC.Enabled {
		t.Fatalf("UpdateSettings failed to roll back: %+v", st)
	}

	// UpdateFCMCredentials failure must roll back in-memory state.
	if err := s.UpdateFCMCredentials(acc.ID, &FCMCredentials{ProjectID: "other-project"}); err == nil {
		t.Fatalf("expected save error for UpdateFCMCredentials on unwritable path")
	}
	gotAfter, _ := s.Get(acc.ID)
	if gotAfter.FCMCredentials == nil || gotAfter.FCMCredentials.ProjectID != "myhome-3b9cc" {
		t.Fatalf("UpdateFCMCredentials failed to roll back: %+v", gotAfter.FCMCredentials)
	}

	// Restore writable path and verify clearing credentials with nil works.
	s.mu.Lock()
	s.path = path
	s.mu.Unlock()
	if err := s.UpdateFCMCredentials(acc.ID, nil); err != nil {
		t.Fatalf("clear FCM credentials: %v", err)
	}
	gotCleared, _ := s.Get(acc.ID)
	if gotCleared.FCMCredentials != nil {
		t.Fatalf("expected nil FCM credentials after clear, got %+v", gotCleared.FCMCredentials)
	}
}

func TestInitStoreFromArgs_SettingsAndAccountEnvOverrides(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "account.json")

	// Pre-populate account.json with persisted settings and account metadata
	// to verify env overrides do not clobber unrelated persisted fields.
	seed := NewStore(path)
	if _, err := seed.Add(Account{
		ID:                 "acc-1",
		Name:               "Home",
		Login:              79111111111,
		Operator:           1,
		Token:              "saved-token",
		RefreshToken:       "saved-refresh",
		UUID:               "saved-uuid",
		Enabled:            true,
		Brand:              "ntk",
		SubscriberID:       "sub-1",
		DeviceManufacturer: "Google",
		DeviceModel:        "Pixel 9",
		FCMCredentials:     &FCMCredentials{ProjectID: "ntk-myhome", Data: json.RawMessage(`{"k":"v"}`)},
	}); err != nil {
		t.Fatal(err)
	}
	haOff := false
	if _, err := seed.UpdateSettings(func(st *Settings) {
		st.Go2RTC.KeepWarmHidden = true
		st.Notifications.HAEventsEnabled = &haOff
	}); err != nil {
		t.Fatal(err)
	}

	t.Setenv("DOMRU_API_KEY", "env-api-key")
	t.Setenv("DOMRU_WEBHOOK_URL", "https://example.org/hook")
	t.Setenv("DOMRU_WEBHOOK_SECRET", "env-hook-secret")
	t.Setenv("DOMRU_GO2RTC_URL", "http://127.0.0.1:1984")
	t.Setenv("DOMRU_GO2RTC_RTSP_HOST", "127.0.0.1:8554")
	t.Setenv("DOMRU_GO2RTC_USERNAME", "rtcuser")
	t.Setenv("DOMRU_GO2RTC_PASSWORD", "rtcpass")
	t.Setenv("DOMRU_GO2RTC_KEEP_WARM", "true")
	t.Setenv("DOMRU_FCM_ENABLED", "false")
	t.Setenv("DOMRU_SIP_ENABLED", "false")

	s, err := InitStoreFromArgs([]string{"-config=" + path})
	if err != nil {
		t.Fatalf("InitStoreFromArgs: %v", err)
	}

	st := s.Settings()
	if st.APIKey != "env-api-key" ||
		st.Notifications.WebhookURL != "https://example.org/hook" ||
		st.Notifications.WebhookSecret != "env-hook-secret" ||
		st.Notifications.IsHAEventsEnabled() || // persisted false preserved
		!st.Go2RTC.Enabled ||
		st.Go2RTC.BaseURL != "http://127.0.0.1:1984" ||
		st.Go2RTC.RTSPHost != "127.0.0.1:8554" ||
		st.Go2RTC.Username != "rtcuser" ||
		st.Go2RTC.Password != "rtcpass" ||
		!st.Go2RTC.KeepWarm ||
		!st.Go2RTC.KeepWarmHidden { // persisted true preserved
		t.Fatalf("unexpected settings after env overrides: %+v", st)
	}

	acc, ok := s.Get("acc-1")
	if !ok {
		t.Fatal("expected acc-1 to remain present")
	}
	if acc.IsFCMEnabled() || acc.IsSIPEnabled() {
		t.Fatalf("expected fcm=false sip=false from env, got fcm=%v sip=%v", acc.IsFCMEnabled(), acc.IsSIPEnabled())
	}
	if acc.Token != "saved-token" || acc.Brand != "ntk" || acc.SubscriberID != "sub-1" ||
		acc.DeviceModel != "Pixel 9" || acc.FCMCredentials == nil || acc.FCMCredentials.ProjectID != "ntk-myhome" {
		t.Fatalf("unrelated account fields were clobbered: %+v", acc)
	}

	// Reload with only a single env override (DOMRU_API_KEY) and verify all other
	// persisted settings/account fields survive intact.
	t.Setenv("DOMRU_API_KEY", "rotated-key")
	t.Setenv("DOMRU_WEBHOOK_URL", "")
	t.Setenv("DOMRU_WEBHOOK_SECRET", "")
	t.Setenv("DOMRU_GO2RTC_URL", "")
	t.Setenv("DOMRU_GO2RTC_RTSP_HOST", "")
	t.Setenv("DOMRU_GO2RTC_USERNAME", "")
	t.Setenv("DOMRU_GO2RTC_PASSWORD", "")
	t.Setenv("DOMRU_GO2RTC_KEEP_WARM", "")
	t.Setenv("DOMRU_FCM_ENABLED", "")
	t.Setenv("DOMRU_SIP_ENABLED", "")

	s2, err := InitStoreFromArgs([]string{"-config=" + path})
	if err != nil {
		t.Fatalf("second InitStoreFromArgs: %v", err)
	}
	st2 := s2.Settings()
	if st2.APIKey != "rotated-key" ||
		st2.Notifications.WebhookURL != "https://example.org/hook" ||
		st2.Go2RTC.BaseURL != "http://127.0.0.1:1984" ||
		!st2.Go2RTC.KeepWarm {
		t.Fatalf("partial env override clobbered unrelated settings: %+v", st2)
	}
	acc2, _ := s2.Get("acc-1")
	if acc2.IsFCMEnabled() || acc2.IsSIPEnabled() {
		t.Fatalf("empty env strings clobbered persisted fcm/sip flags: fcm=%v sip=%v", acc2.IsFCMEnabled(), acc2.IsSIPEnabled())
	}
}

func TestInitStoreFromArgs_DefaultFlagsApplyToNewAccounts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.json")
	t.Setenv("DOMRU_FCM_ENABLED", "false")
	t.Setenv("DOMRU_SIP_ENABLED", "0")

	s, err := InitStoreFromArgs([]string{"-config=" + path})
	if err != nil {
		t.Fatalf("InitStoreFromArgs: %v", err)
	}
	acc, err := s.Add(Account{Name: "Fresh", Login: 79333333333, Operator: 2, Token: "t", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if acc.IsFCMEnabled() || acc.IsSIPEnabled() {
		t.Fatalf("expected env defaults applied to new account, got fcm=%v sip=%v", acc.IsFCMEnabled(), acc.IsSIPEnabled())
	}
}

func TestStore_ConcurrentSettingsAndCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account.json")
	s := NewStore(path)
	acc, err := s.Add(Account{Name: "A", Login: 79000000001, Operator: 2, Token: "t0", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_ = s.Settings()
			_, _ = s.UpdateSettings(func(st *Settings) {
				st.Go2RTC.KeepWarm = n%2 == 0
			})
			_ = s.UpdateFCMCredentials(acc.ID, &FCMCredentials{
				ProjectID: "myhome-3b9cc",
				Data:      json.RawMessage(`{"seq":1}`),
			})
			_, _ = s.Get(acc.ID)
		}(i)
	}
	wg.Wait()
}

func TestStartupPreservesAccounts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account.json")
	t.Setenv("DOMRU_PORT", "18000")
	t.Setenv("DOMRU_API_KEY", "test")
	for _, data := range []string{`{"accounts":[{"token":"saved"}`, `{"version":"1.0","login":1234567890,"token":"saved"}`} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := InitStoreFromArgs([]string{"-config", path})
		if !json.Valid([]byte(data)) {
			after, readErr := os.ReadFile(path)
			if err == nil || readErr != nil || string(after) != data {
				t.Error("invalid config must stop initialization without writing")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		store, _, err := LoadStore(path)
		if err != nil || len(store.List()) != 1 || store.List()[0].Token != "saved" {
			t.Fatal("lost legacy account on restart")
		}
	}
}
