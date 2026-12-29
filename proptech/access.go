package proptech

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

const (
	deviceInstallationsPath    = "/api/mh-customer-device/mobile/public/v1/customers/device-installations"
	subscriberNotificationsPath = "/rest/v1/subscriberNotifications"
	tempPassesBasePath         = "/api/mh-temp-pass/mobile/v1/rest/v1/temp-passes"
)

// DeviceID derives the deterministic 16-hex deviceId from installationID (creds.UUID),
// matching Python uuid.uuid5(uuid.NAMESPACE_DNS, f"eg-fcm-{installation_id}").hex[:16].
func DeviceID(installationID string) string {
	u := uuid.NewSHA1(uuid.NameSpaceDNS, []byte("eg-fcm-"+installationID))
	return hex.EncodeToString(u[:8])
}

// QueryAccessControls fetches intercoms and entrances for a place via
// GET /rest/v1/places/{placeID}/accesscontrols.
func (c *Client) QueryAccessControls(ctx context.Context, creds Credentials, placeID string) ([]AccessControl, error) {
	endpoint := fmt.Sprintf("/rest/v1/places/%s/accesscontrols", escapePathSegment(placeID))
	resp, err := c.Get(ctx, endpoint, reqOpts(creds, placeID, false))
	if err != nil {
		return nil, err
	}
	rawItems, err := unmarshalDataArray(resp.Body)
	if err != nil {
		return nil, err
	}
	out := make([]AccessControl, 0, len(rawItems))
	for _, raw := range rawItems {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			continue
		}
		var ac AccessControl
		if err := json.Unmarshal(trimmed, &ac); err != nil {
			continue
		}
		out = append(out, ac)
	}
	return out, nil
}

// OpenDoor opens an intercom door via
// POST /rest/v1/places/{placeID}/accesscontrols/{accessControlID}[/entrances/{entranceID}]/actions
// with {"name":"accessControlOpen"}.
func (c *Client) OpenDoor(ctx context.Context, creds Credentials, placeID, accessControlID, entranceID string) error {
	var endpoint string
	if entranceID == "" {
		endpoint = fmt.Sprintf(
			"/rest/v1/places/%s/accesscontrols/%s/actions",
			escapePathSegment(placeID), escapePathSegment(accessControlID),
		)
	} else {
		endpoint = fmt.Sprintf(
			"/rest/v1/places/%s/accesscontrols/%s/entrances/%s/actions",
			escapePathSegment(placeID), escapePathSegment(accessControlID), escapePathSegment(entranceID),
		)
	}
	body := []byte(`{"name":"accessControlOpen"}`)
	_, err := c.Post(ctx, endpoint, body, reqOpts(creds, placeID, false))
	return err
}

// QueryTemporalCode fetches the emergency keypad code for a single access control via
// GET /rest/v1/temporal-codes?accessControlIds={single}.
// Accepts bare JSON array or {"data": [...]} wrapper. Maps HTTP 500 + errorCode "6000"
// (and empty/missing code) to ErrTemporalCodeUnavailable. Never includes the code in errors or logs.
func (c *Client) QueryTemporalCode(ctx context.Context, creds Credentials, placeID, accessControlID string) (*TemporalCode, error) {
	targetID := strings.TrimSpace(accessControlID)
	if targetID == "" || strings.Contains(targetID, ",") {
		return nil, ErrTemporalCodeUnavailable
	}
	endpoint := "/rest/v1/temporal-codes?accessControlIds=" + url.QueryEscape(targetID)
	resp, err := c.Get(ctx, endpoint, reqOpts(creds, placeID, false))
	if err != nil {
		if isTemporalCodeUnavailableError(err) {
			return nil, ErrTemporalCodeUnavailable
		}
		return nil, err
	}

	rawItems, err := unmarshalBareOrDataArray(resp.Body)
	if err != nil {
		return nil, ErrTemporalCodeUnavailable
	}
	for _, raw := range rawItems {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			continue
		}
		var item map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &item); err != nil {
			continue
		}
		acID := parseFlexID(item["accessControlId"])
		if acID != targetID {
			continue
		}
		var code string
		if rawCode, ok := item["code"]; ok {
			_ = json.Unmarshal(rawCode, &code)
		}
		if strings.TrimSpace(code) == "" {
			return nil, ErrTemporalCodeUnavailable
		}
		var panelType, updateDate string
		if rawType, ok := item["type"]; ok {
			_ = json.Unmarshal(rawType, &panelType)
		}
		if rawDate, ok := item["updateDate"]; ok {
			_ = json.Unmarshal(rawDate, &updateDate)
		}
		return &TemporalCode{
			AccessControlID: acID,
			Code:            code,
			Type:            panelType,
			UpdateDate:      updateDate,
		}, nil
	}
	return nil, ErrTemporalCodeUnavailable
}

func isTemporalCodeUnavailableError(err error) bool {
	var opErr *OperatorResponseError
	if !errors.As(err, &opErr) || opErr.Status != http.StatusInternalServerError || opErr.ErrorBody == nil {
		return false
	}
	rawCode, ok := opErr.ErrorBody["errorCode"]
	if !ok || rawCode == nil {
		return false
	}
	return formatScalar(rawCode) == "6000"
}

// CreateHomeInvite creates a home invitation link via
// POST /api/mh-auth/mobile/v1/guests/link?placeId={placeID}&app={brand.AppID}
// with nil body (no Content-Type header). Safe on HTTP 401 text/plain responses.
// Never logs the returned link or message.
func (c *Client) CreateHomeInvite(ctx context.Context, creds Credentials, placeID string) (*HomeInvite, error) {
	brand := creds.EffectiveBrand()
	endpoint := fmt.Sprintf(
		"/api/mh-auth/mobile/v1/guests/link?placeId=%s&app=%d",
		url.QueryEscape(placeID), brand.AppID,
	)
	resp, err := c.Post(ctx, endpoint, nil, reqOpts(creds, placeID, false))
	if err != nil {
		return nil, err
	}

	trimmed := bytes.TrimSpace(resp.Body)
	if len(trimmed) == 0 {
		return &HomeInvite{}, nil
	}
	var root any
	if err := json.Unmarshal(trimmed, &root); err != nil {
		return nil, err
	}
	rootMap, ok := root.(map[string]any)
	if !ok {
		return &HomeInvite{}, nil
	}
	dataMap, ok := rootMap["data"].(map[string]any)
	if !ok {
		return &HomeInvite{}, nil
	}
	link, _ := dataMap["link"].(string)
	msg, _ := dataMap["message"].(string)
	return &HomeInvite{
		Link:    link,
		Message: msg,
	}, nil
}

// --- mh-temp-pass methods -------------------------------------------------- //

// QueryTempAccessControls fetches doors eligible for temporary access passes via
// GET /api/mh-temp-pass/mobile/v1/rest/v1/temp-passes/access-controls?placeId={placeID}.
func (c *Client) QueryTempAccessControls(ctx context.Context, creds Credentials, placeID string) ([]TempAccessControl, error) {
	endpoint := tempPassesBasePath + "/access-controls?placeId=" + url.QueryEscape(placeID)
	rawItems, err := c.queryTempPassList(ctx, creds, placeID, endpoint)
	if err != nil {
		return nil, err
	}
	out := make([]TempAccessControl, 0, len(rawItems))
	for _, raw := range rawItems {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			continue
		}
		var item TempAccessControl
		if err := json.Unmarshal(trimmed, &item); err == nil {
			out = append(out, item)
		}
	}
	return out, nil
}

// QueryTempAccessTTLs fetches server-allowed TTL values (in seconds) via
// GET /api/mh-temp-pass/mobile/v1/rest/v1/temp-passes/time-to-life?placeId={placeID}.
func (c *Client) QueryTempAccessTTLs(ctx context.Context, creds Credentials, placeID string) ([]int, error) {
	endpoint := tempPassesBasePath + "/time-to-life?placeId=" + url.QueryEscape(placeID)
	rawItems, err := c.queryTempPassList(ctx, creds, placeID, endpoint)
	if err != nil {
		return nil, err
	}
	out := make([]int, 0, len(rawItems))
	for _, raw := range rawItems {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] == 't' || trimmed[0] == 'f' || trimmed[0] == '"' || trimmed[0] == '{' || trimmed[0] == '[' {
			continue
		}
		if v, err := parseFlexInt64(trimmed); err == nil {
			out = append(out, int(v))
		}
	}
	return out, nil
}

// QueryTempPasses lists active temporary passes for a place via
// GET /api/mh-temp-pass/mobile/v1/rest/v1/temp-passes?placeId={placeID}.
// Callers exposing list results should strip SharedLinkMessage via TempPass.Redacted().
func (c *Client) QueryTempPasses(ctx context.Context, creds Credentials, placeID string) ([]TempPass, error) {
	endpoint := tempPassesBasePath + "?placeId=" + url.QueryEscape(placeID)
	rawItems, err := c.queryTempPassList(ctx, creds, placeID, endpoint)
	if err != nil {
		return nil, err
	}
	out := make([]TempPass, 0, len(rawItems))
	for _, raw := range rawItems {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			continue
		}
		var item TempPass
		if err := json.Unmarshal(trimmed, &item); err == nil {
			out = append(out, item)
		}
	}
	return out, nil
}

// CreateTempPass creates a temporary access pass via
// POST /api/mh-temp-pass/mobile/v1/rest/v1/temp-passes with
// {"placeId": <int>, "ttl": ttl, "accessControlIds": [...]}.
// Accepts bare object or {"data": {...}} wrapper; maps 404 to ErrTempPassUnavailable.
func (c *Client) CreateTempPass(ctx context.Context, creds Credentials, placeID string, ttl int, accessControlIDs []int64) (*TempPass, error) {
	pid, err := strconv.ParseInt(strings.TrimSpace(placeID), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid placeId: %w", err)
	}
	if accessControlIDs == nil {
		accessControlIDs = []int64{}
	}
	body, err := json.Marshal(struct {
		PlaceID          int64   `json:"placeId"`
		TTL              int     `json:"ttl"`
		AccessControlIDs []int64 `json:"accessControlIds"`
	}{
		PlaceID:          pid,
		TTL:              ttl,
		AccessControlIDs: accessControlIDs,
	})
	if err != nil {
		return nil, err
	}
	resp, err := c.Post(ctx, tempPassesBasePath, body, reqOpts(creds, placeID, false))
	if err != nil {
		return nil, mapTempPassError(err)
	}

	trimmed := bytes.TrimSpace(resp.Body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return &TempPass{}, nil
	}
	var env map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return nil, err
	}
	target := trimmed
	if dataRaw, ok := env["data"]; ok {
		dt := bytes.TrimSpace(dataRaw)
		if len(dt) == 0 || dt[0] != '{' {
			return &TempPass{}, nil
		}
		target = dt
	}
	var pass TempPass
	if err := json.Unmarshal(target, &pass); err != nil {
		return nil, err
	}
	return &pass, nil
}

// DeleteTempPass revokes a temporary access pass via
// DELETE /api/mh-temp-pass/mobile/v1/rest/v1/temp-passes/{passID}
// sending JSON body {"placeId": <int>}. Maps 404 to ErrTempPassUnavailable.
func (c *Client) DeleteTempPass(ctx context.Context, creds Credentials, placeID string, passID int64) error {
	pid, err := strconv.ParseInt(strings.TrimSpace(placeID), 10, 64)
	if err != nil {
		return fmt.Errorf("invalid placeId: %w", err)
	}
	endpoint := fmt.Sprintf("%s/%d", tempPassesBasePath, passID)
	body, err := json.Marshal(struct {
		PlaceID int64 `json:"placeId"`
	}{PlaceID: pid})
	if err != nil {
		return err
	}
	_, err = c.Delete(ctx, endpoint, body, reqOpts(creds, placeID, false))
	return mapTempPassError(err)
}

func (c *Client) queryTempPassList(ctx context.Context, creds Credentials, placeID, endpoint string) ([]json.RawMessage, error) {
	resp, err := c.Get(ctx, endpoint, reqOpts(creds, placeID, false))
	if err != nil {
		return nil, mapTempPassError(err)
	}
	return unmarshalBareOrDataArray(resp.Body)
}

func mapTempPassError(err error) error {
	if err == nil {
		return nil
	}
	if ErrorStatus(err) == http.StatusNotFound {
		return fmt.Errorf("%w: %w", ErrTempPassUnavailable, err)
	}
	return err
}

// --- SIP & Push Device endpoints ------------------------------------------- //

// MintSipDevice mints SIP credentials for incoming doorbell calls via
// POST /rest/v1/places/{placeID}/accesscontrols/{accessControlID}/sipdevices
// with {"installationId": creds.UUID}.
func (c *Client) MintSipDevice(ctx context.Context, creds Credentials, placeID, accessControlID string) (*SipDevice, error) {
	endpoint := fmt.Sprintf(
		"/rest/v1/places/%s/accesscontrols/%s/sipdevices",
		escapePathSegment(placeID), escapePathSegment(accessControlID),
	)
	body, err := json.Marshal(struct {
		InstallationID string `json:"installationId"`
	}{
		InstallationID: creds.UUID,
	})
	if err != nil {
		return nil, err
	}
	resp, err := c.Post(ctx, endpoint, body, reqOpts(creds, placeID, false))
	if err != nil {
		return nil, err
	}
	var env struct {
		Data *SipDevice `json:"data"`
	}
	if err := json.Unmarshal(resp.Body, &env); err != nil {
		return nil, err
	}
	if env.Data == nil {
		return &SipDevice{}, nil
	}
	return env.Data, nil
}

type pushDevicePayload struct {
	AppVersionCode     int    `json:"appVersionCode"`
	InstallationID     string `json:"installationId"`
	AppID              int    `json:"appId"`
	AppVersion         string `json:"appVersion"`
	Platform           string `json:"platform"`
	IsDevelop          bool   `json:"isDevelop"`
	DeviceManufacturer string `json:"deviceManufacturer"`
	DeviceModelName    string `json:"deviceModelName"`
	OSVersion          string `json:"osVersion"`
	DeviceID           string `json:"deviceId"`
	DeviceType         string `json:"deviceType,omitempty"`
	PushToken          string `json:"pushToken,omitempty"`
}

func buildPushDevicePayload(creds Credentials, fcmToken string, includeDeviceType bool) pushDevicePayload {
	dev := creds.EffectiveDevice()
	p := pushDevicePayload{
		AppVersionCode:     AppVersionCodeInt,
		InstallationID:     creds.UUID,
		AppID:              creds.EffectiveBrand().AppID,
		AppVersion:         AppVersionName,
		Platform:           "google",
		IsDevelop:          false,
		DeviceManufacturer: dev.Manufacturer,
		DeviceModelName:    dev.Model,
		OSVersion:          AndroidOSVersion,
		DeviceID:           DeviceID(creds.UUID),
		PushToken:          fcmToken,
	}
	if includeDeviceType {
		p.DeviceType = "MOBILE_APPLICATION"
	}
	return p
}

// RegisterPushDevice registers the FCM push token with the operator via:
//  1. POST /api/mh-customer-device/mobile/public/v1/customers/device-installations
//     (pre-auth without Bearer header, without deviceType)
//  2. POST /rest/v1/subscriberNotifications
//     (with Bearer header and deviceType: "MOBILE_APPLICATION")
func (c *Client) RegisterPushDevice(ctx context.Context, creds Credentials, fcmToken string) error {
	deviceBody, err := json.Marshal(buildPushDevicePayload(creds, fcmToken, false))
	if err != nil {
		return err
	}
	subscriberBody, err := json.Marshal(buildPushDevicePayload(creds, fcmToken, true))
	if err != nil {
		return err
	}
	opts := reqOpts(creds, "", false)
	if _, err := c.Post(ctx, deviceInstallationsPath, deviceBody, opts); err != nil {
		return err
	}
	if _, err := c.Post(ctx, subscriberNotificationsPath, subscriberBody, opts); err != nil {
		return err
	}
	return nil
}

// UnregisterPushDevice unregisters the device from push notifications via
// DELETE /rest/v1/subscriberNotifications with the device payload omitting pushToken.
func (c *Client) UnregisterPushDevice(ctx context.Context, creds Credentials) error {
	body, err := json.Marshal(buildPushDevicePayload(creds, "", true))
	if err != nil {
		return err
	}
	_, err = c.Delete(ctx, subscriberNotificationsPath, body, reqOpts(creds, "", false))
	return err
}
