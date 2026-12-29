package proptech

import (
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
)

const (
	// AppVersionName is the emulated mobile app version string (protocol 9.13.0).
	AppVersionName = "9.13.0"
	// AppVersionCode is the emulated mobile app version code string.
	AppVersionCode = "91300000"
	// AppVersionCodeInt is the integer form of AppVersionCode.
	AppVersionCodeInt = 91300000
	// AndroidOSVersion is the emulated Android OS version.
	AndroidOSVersion = "16"
)

// DeviceProfile identifies the emulated Android device manufacturer and model.
type DeviceProfile struct {
	Manufacturer string
	Model        string
}

// DevicePool is the deterministic Pixel device pool matching const.py.
var DevicePool = []DeviceProfile{
	{Manufacturer: "Google", Model: "Pixel 6"},
	{Manufacturer: "Google", Model: "Pixel 6 Pro"},
	{Manufacturer: "Google", Model: "Pixel 6a"},
	{Manufacturer: "Google", Model: "Pixel 7"},
	{Manufacturer: "Google", Model: "Pixel 7 Pro"},
	{Manufacturer: "Google", Model: "Pixel 7a"},
	{Manufacturer: "Google", Model: "Pixel 8"},
	{Manufacturer: "Google", Model: "Pixel 8 Pro"},
	{Manufacturer: "Google", Model: "Pixel 8a"},
	{Manufacturer: "Google", Model: "Pixel 9"},
	{Manufacturer: "Google", Model: "Pixel 9 Pro"},
	{Manufacturer: "Google", Model: "Pixel 9 Pro XL"},
	{Manufacturer: "Google", Model: "Pixel 9a"},
	{Manufacturer: "Google", Model: "Pixel 10"},
	{Manufacturer: "Google", Model: "Pixel 10 Pro"},
	{Manufacturer: "Google", Model: "Pixel 10 Pro XL"},
}

// PickDevice deterministically selects a DeviceProfile from DevicePool based on seed.
func PickDevice(seed string) DeviceProfile {
	h := fnv.New32a()
	_, _ = h.Write([]byte(seed))
	idx := int(h.Sum32()) % len(DevicePool)
	return DevicePool[idx]
}

// FormatOperatorID formats a positive operator ID as a decimal string, or "null" when unset.
func FormatOperatorID(operatorID int) string {
	if operatorID <= 0 {
		return "null"
	}
	return strconv.Itoa(operatorID)
}

// FormatUserAgent formats the exact 9.13.0 Proptech User-Agent string:
//
//	<Manufacturer> <Model> | Android 16 | <brand> | 9.13.0 (91300000) | <account_id> | <operator_id> | <uuid> | <place_id>
func FormatUserAgent(
	device DeviceProfile,
	brand AppBrand,
	accountID string,
	operatorID string,
	uuid string,
	placeID string,
) string {
	if strings.TrimSpace(device.Manufacturer) == "" || strings.TrimSpace(device.Model) == "" {
		device = PickDevice(uuid)
	}
	brandCode := brand.Code
	if brandCode == "" {
		brandCode = BrandMyHome.Code
	}
	if strings.TrimSpace(operatorID) == "" {
		operatorID = "null"
	}
	if strings.TrimSpace(placeID) == "" {
		placeID = "null"
	}
	return fmt.Sprintf(
		"%s %s | Android %s | %s | %s (%s) | %s | %s | %s | %s",
		device.Manufacturer,
		device.Model,
		AndroidOSVersion,
		brandCode,
		AppVersionName,
		AppVersionCode,
		accountID,
		operatorID,
		uuid,
		placeID,
	)
}
