package proptech

import (
	"strconv"
	"strings"
)

// OperatorIDElektronnyGorod is the operatorId of Novotelecom ("Электронный город").
// All other positive operator IDs belong to Dom.ru branches.
const OperatorIDElektronnyGorod = 1

// AppBrand atomically binds all network-visible parameters that distinguish
// the two official mobile app builds ("Мой Дом" vs "Умный Дом.ру").
//
// Firebase identifiers are public client configuration constants (not secrets),
// matching brand.py in the reference 9.13.0 implementation.
type AppBrand struct {
	Code          string
	AppID         int
	SIPPushAppID  string
	FCMProjectID  string
	FCMAppID      string
	FCMAPIKey     string
	FCMSenderID   string
	FCMBundleID   string
}

// BrandMyHome is the "Мой Дом" (Электронный город / Новотелеком) app brand.
var BrandMyHome = AppBrand{
	Code:         "ntk",
	AppID:        2,
	SIPPushAppID: "com.novotelecom.domophone",
	FCMProjectID: "ntk-myhome",
	FCMAppID:     "1:369367231553:android:323a999f9f228a40",
	FCMAPIKey:    "AIzaSyB_26K8ZB7iu7qZBpBf5c4NLgvTC3Yrgpk",
	FCMSenderID:  "369367231553",
	FCMBundleID:  "ru.inetra.intercom",
}

// BrandSmartDomru is the "Умный Дом.ру" (ER-Telecom / Дом.ру) app brand.
var BrandSmartDomru = AppBrand{
	Code:         "erth",
	AppID:        4,
	SIPPushAppID: "erth",
	FCMProjectID: "myhome-3b9cc",
	FCMAppID:     "1:1024394110794:android:aeead8f4e9e57a23",
	FCMAPIKey:    "AIzaSyDzAFxlGvy2IUkW896Kxpq3CZ-SqlUBy9s",
	FCMSenderID:  "1024394110794",
	FCMBundleID:  "com.ertelecom.smarthome",
}

// BrandByCode returns the AppBrand matching code ("ntk" or "erth").
func BrandByCode(code string) (AppBrand, bool) {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case BrandMyHome.Code:
		return BrandMyHome, true
	case BrandSmartDomru.Code:
		return BrandSmartDomru, true
	default:
		return AppBrand{}, false
	}
}

// BrandForOperator selects the app brand for a numeric operator ID.
// Unknown/unset operator IDs (<= 0) return false instead of guessing.
func BrandForOperator(operatorID int) (AppBrand, bool) {
	if operatorID <= 0 {
		return AppBrand{}, false
	}
	if operatorID == OperatorIDElektronnyGorod {
		return BrandMyHome, true
	}
	return BrandSmartDomru, true
}

// BrandForOperatorString parses a string operator ID (such as "1", "74", or "null")
// and returns the corresponding AppBrand when valid.
func BrandForOperatorString(raw string) (AppBrand, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "null") {
		return AppBrand{}, false
	}
	id, err := strconv.Atoi(trimmed)
	if err != nil {
		return AppBrand{}, false
	}
	return BrandForOperator(id)
}

// BrandForPlaces infers the app brand from subscriber-places items.
// A brand is resolved only when every place carrying an operatorId belongs
// to the same single operator; empty lists or mixed operators return false.
func BrandForPlaces(places []SubscriberPlace) (AppBrand, bool) {
	opID, ok := singleOperatorFromPlaces(places)
	if !ok {
		return AppBrand{}, false
	}
	return BrandForOperator(opID)
}

func singleOperatorFromPlaces(places []SubscriberPlace) (int, bool) {
	var found int
	hasFound := false
	for _, sp := range places {
		if sp.Place == nil || sp.Place.OperatorID == nil {
			continue
		}
		op := *sp.Place.OperatorID
		if !hasFound {
			found = op
			hasFound = true
			continue
		}
		if op != found {
			return 0, false
		}
	}
	if !hasFound {
		return 0, false
	}
	return found, true
}
