package handlers

import (
	"encoding/json"
	"os"
	"testing"
)

func TestAppVersionMatchesAddon(t *testing.T) {
	data, err := os.ReadFile("../domofon/config.json")
	if err != nil {
		t.Fatal(err)
	}
	var addon struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &addon); err != nil {
		t.Fatal(err)
	}
	if addon.Version == "" || addon.Version != appVersion {
		t.Fatalf("add-on version %q, app version %q", addon.Version, appVersion)
	}
}
