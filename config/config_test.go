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
