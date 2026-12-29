package proptech

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Camera source identifiers and deduplication priority constants.
// Lower rank wins: intercom (0) < place (1) < public (2) < neighbor (3).
const (
	CameraSourceIntercom = "intercom"
	CameraSourcePlace    = "place"
	CameraSourcePublic   = "public"
	CameraSourceNeighbor = "neighbor"
)

// Screen section and screen settings type constants.
const (
	SectionTypeAccessControlCamera    = "ACCESS_CONTROL_CAMERA"
	ScreenTypeAccessControls          = "ACCESS_CONTROLS"
	ScreenTypePublicCameras           = "PUBLIC_CAMERAS"
	ScreenTypeFavorites               = "FAVORITES"
	ScreenTypeNeighborCameras         = "NEIGHBOR_CAMERAS"
	ScreenItemTypeNeighboringEntrance = "NEIGHBORING_ENTRANCE"
)

// Do Not Disturb setting type constants.
const (
	DNDTypeRoot                   = "DO_NOT_DISTURB_ROOT"
	DNDTypeIntercomCalls          = "INTERCOM_CALLS"
	DNDTypeManagementCompanyCalls = "MANAGEMENT_COMPANY_CALLS"
)

// Default snapshot dimensions matching coordinator.py.
const (
	DefaultSnapshotWidth  = 320
	DefaultSnapshotHeight = 180
)

// Sentinel errors for typed REST failure branches.
var (
	// ErrTemporalCodeUnavailable indicates the panel has no emergency code
	// (including HTTP 500 with errorCode "6000" or an empty/missing code).
	ErrTemporalCodeUnavailable = errors.New("temporal code unavailable")

	// ErrTempPassUnavailable indicates the TEMP_PASS service is not enabled on
	// the place (HTTP 404 from mh-temp-pass).
	ErrTempPassUnavailable = errors.New("temporary pass service unavailable")

	// ErrArchiveOutOfRange indicates the requested archive timestamp is outside
	// the camera's retention window (Forpost errorCode "11005").
	ErrArchiveOutOfRange = errors.New("forpost archive out of range")

	// ErrStreamUnavailable indicates a stream request returned no usable URL.
	ErrStreamUnavailable = errors.New("forpost stream unavailable")
)

// ForpostDownloadError represents a parsed Forpost event-download business error
// (e.g. HTTP 423 ErrorCode 102 while preparing, or errorCode 11005).
type ForpostDownloadError struct {
	ErrorCode string
	Status    int
	Err       error
}

func (e *ForpostDownloadError) Error() string {
	code := "unknown"
	if e != nil && isSafeErrorCode(e.ErrorCode) {
		code = e.ErrorCode
	}
	return "forpost_download_failed_" + code
}

func (e *ForpostDownloadError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ForpostStreamError represents a Forpost video stream business error (either on
// HTTP 200 with Error/ErrorCode or on non-2xx such as HTTP 500 errorCode "11005").
// Signed URLs and raw operator payloads are never included in Error().
type ForpostStreamError struct {
	ErrorCode string
	Message   string
	Status    int
	Err       error
}

func (e *ForpostStreamError) Error() string {
	code := "unknown"
	if e != nil && isSafeErrorCode(e.ErrorCode) {
		code = e.ErrorCode
	}
	return "forpost_stream_failed_" + code
}

func (e *ForpostStreamError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Is allows errors.Is(err, ErrArchiveOutOfRange) when ErrorCode == "11005".
func (e *ForpostStreamError) Is(target error) bool {
	if e == nil {
		return false
	}
	if target == ErrArchiveOutOfRange {
		return e.ErrorCode == "11005"
	}
	if target == ErrStreamUnavailable {
		return true
	}
	return false
}

// --- Places & Finances DTOs ------------------------------------------------ //

// Subscriber represents the subscriber object nested inside /rest/v3/subscriber-places.
type Subscriber struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	AccountID string `json:"accountId,omitempty"`
	NickName  string `json:"nickName,omitempty"`
}

// UnmarshalJSON parses Subscriber accepting integer or string for id and accountId.
func (s *Subscriber) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw == nil {
		return nil
	}
	id, err := parseOptionalFlexString(raw["id"])
	if err != nil {
		return err
	}
	name, err := parseOptionalFlexString(raw["name"])
	if err != nil {
		return err
	}
	accountID, err := parseOptionalFlexString(raw["accountId"])
	if err != nil {
		return err
	}
	nickName, err := parseOptionalFlexString(raw["nickName"])
	if err != nil {
		return err
	}
	*s = Subscriber{
		ID:        id,
		Name:      name,
		AccountID: accountID,
		NickName:  nickName,
	}
	return nil
}

// PlaceLocation holds geographic coordinates of a place.
type PlaceLocation struct {
	Longitude *float64 `json:"longitude,omitempty"`
	Latitude  *float64 `json:"latitude,omitempty"`
}

// PlaceAddress holds the structured address fields of a place.
type PlaceAddress struct {
	Index          string `json:"index,omitempty"`
	Region         string `json:"region,omitempty"`
	District       string `json:"district,omitempty"`
	City           string `json:"city,omitempty"`
	Locality       string `json:"locality,omitempty"`
	Street         string `json:"street,omitempty"`
	House          string `json:"house,omitempty"`
	Building       string `json:"building,omitempty"`
	Apartment      string `json:"apartment,omitempty"`
	VisibleAddress string `json:"visibleAddress,omitempty"`
	GroupName      string `json:"groupName,omitempty"`
}

// PlaceRef holds the core place fields returned by /rest/v3/subscriber-places.
type PlaceRef struct {
	ID               int64          `json:"id"`
	OperatorID       *int           `json:"operatorId,omitempty"`
	Address          *PlaceAddress  `json:"address,omitempty"`
	Location         *PlaceLocation `json:"location,omitempty"`
	AutoArmingState  bool           `json:"autoArmingState,omitempty"`
	AutoArmingRadius *int           `json:"autoArmingRadius,omitempty"`
}

// GuardCallOut holds optional security guard call-out metadata on a subscriber place.
type GuardCallOut struct {
	Active      bool   `json:"active"`
	PhoneNumber string `json:"phoneNumber,omitempty"`
}

// PlacePayment holds payment feature flags on a subscriber place.
type PlacePayment struct {
	UseLink bool `json:"useLink"`
}

// SubscriberPlace represents one item in /rest/v3/subscriber-places data[].
type SubscriberPlace struct {
	ID              int64         `json:"id"`
	SubscriberType  string        `json:"subscriberType,omitempty"`
	SubscriberState string        `json:"subscriberState,omitempty"`
	Place           *PlaceRef     `json:"place,omitempty"`
	Subscriber      *Subscriber   `json:"subscriber,omitempty"`
	GuardCallOut    *GuardCallOut `json:"guardCallOut,omitempty"`
	Payment         *PlacePayment `json:"payment,omitempty"`
	Provider        string        `json:"provider,omitempty"`
	Blocked         bool          `json:"blocked,omitempty"`
}

// BalanceInfo represents the data object returned by GET /api/mh-payment/mobile/v1/finance.
// AmountSum is nullable (observed as null in 9.11.0+ captures).
type BalanceInfo struct {
	Balance       *float64 `json:"balance,omitempty"`
	BlockType     string   `json:"blockType,omitempty"`
	AmountSum     *float64 `json:"amountSum"`
	TargetDate    string   `json:"targetDate,omitempty"`
	PaymentLink   string   `json:"paymentLink,omitempty"`
	DaysToBlock   *int     `json:"daysToBlock,omitempty"`
	DaysToWarning *int     `json:"daysToWarning,omitempty"`
	Company       string   `json:"company,omitempty"`
	Blocked       bool     `json:"blocked"`
}

// --- Access Controls DTOs -------------------------------------------------- //

// Entrance represents a single door/gate entrance under an AccessControl.
type Entrance struct {
	ID                     int64  `json:"id"`
	Name                   string `json:"name,omitempty"`
	ForpostGroupID         string `json:"forpostGroupId,omitempty"`
	AllowOpen              bool   `json:"allowOpen"`
	OpenMethod             string `json:"openMethod,omitempty"`
	AllowVideo             bool   `json:"allowVideo"`
	AllowCallMobile        bool   `json:"allowCallMobile"`
	AllowSlideshow         bool   `json:"allowSlideshow"`
	PreviewAvailable       bool   `json:"previewAvailable"`
	VideoDownloadAvailable bool   `json:"videoDownloadAvailable"`
	TimeZone               int    `json:"timeZone"`
	Quota                  *int   `json:"quota,omitempty"`
	ExternalCameraID       string `json:"externalCameraId,omitempty"`
	ExternalDeviceID       string `json:"externalDeviceId,omitempty"`
}

// UnmarshalJSON accepts flexible string/number encodings for name and external IDs.
func (e *Entrance) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw == nil {
		return errors.New("entrance must be a JSON object")
	}
	type alias Entrance
	var tmp struct {
		ID                     int64  `json:"id"`
		ForpostGroupID         string `json:"forpostGroupId"`
		AllowOpen              bool   `json:"allowOpen"`
		OpenMethod             string `json:"openMethod"`
		AllowVideo             bool   `json:"allowVideo"`
		AllowCallMobile        bool   `json:"allowCallMobile"`
		AllowSlideshow         bool   `json:"allowSlideshow"`
		PreviewAvailable       bool   `json:"previewAvailable"`
		VideoDownloadAvailable bool   `json:"videoDownloadAvailable"`
		TimeZone               int    `json:"timeZone"`
		Quota                  *int   `json:"quota"`
	}
	_ = alias{}
	if err := json.Unmarshal(data, &tmp); err != nil {
		return err
	}
	*e = Entrance{
		ID:                     tmp.ID,
		Name:                   parseRowName(raw["name"]),
		ForpostGroupID:         tmp.ForpostGroupID,
		AllowOpen:              tmp.AllowOpen,
		OpenMethod:             tmp.OpenMethod,
		AllowVideo:             tmp.AllowVideo,
		AllowCallMobile:        tmp.AllowCallMobile,
		AllowSlideshow:         tmp.AllowSlideshow,
		PreviewAvailable:       tmp.PreviewAvailable,
		VideoDownloadAvailable: tmp.VideoDownloadAvailable,
		TimeZone:               tmp.TimeZone,
		Quota:                  tmp.Quota,
		ExternalCameraID:       parseFlexID(raw["externalCameraId"]),
		ExternalDeviceID:       parseFlexID(raw["externalDeviceId"]),
	}
	return nil
}

// AccessControl represents an intercom/access-control device returned by
// GET /rest/v1/places/{placeID}/accesscontrols.
type AccessControl struct {
	ID                     int64      `json:"id"`
	OperatorID             int        `json:"operatorId,omitempty"`
	Name                   string     `json:"name,omitempty"`
	ForpostGroupID         string     `json:"forpostGroupId,omitempty"`
	ForpostAccountID       string     `json:"forpostAccountId,omitempty"`
	Type                   string     `json:"type,omitempty"`
	RecordType             string     `json:"recordType,omitempty"`
	AllowOpen              bool       `json:"allowOpen"`
	OpenMethod             string     `json:"openMethod,omitempty"`
	AllowVideo             bool       `json:"allowVideo"`
	AllowCallMobile        bool       `json:"allowCallMobile"`
	AllowSlideshow         bool       `json:"allowSlideshow"`
	PreviewAvailable       bool       `json:"previewAvailable"`
	VideoDownloadAvailable bool       `json:"videoDownloadAvailable"`
	TimeZone               int        `json:"timeZone"`
	Quota                  *int       `json:"quota,omitempty"`
	ExternalCameraID       string     `json:"externalCameraId,omitempty"`
	ExternalDeviceID       string     `json:"externalDeviceId,omitempty"`
	Entrances              []Entrance `json:"entrances,omitempty"`

	// hadMalformedEntrances records that raw "entrances" was present and non-empty
	// but contained zero valid object entries; prevents false AC-level fallback.
	hadMalformedEntrances bool
}

// UnmarshalJSON parses AccessControl tolerating flexible name/externalCameraId
// encodings and filtering malformed entrance rows without falsely falling back
// to AC-level externalCameraId.
func (a *AccessControl) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw == nil {
		return errors.New("access control must be a JSON object")
	}
	var tmp struct {
		ID                     int64  `json:"id"`
		OperatorID             int    `json:"operatorId"`
		ForpostGroupID         string `json:"forpostGroupId"`
		ForpostAccountID       string `json:"forpostAccountId"`
		Type                   string `json:"type"`
		RecordType             string `json:"recordType"`
		AllowOpen              bool   `json:"allowOpen"`
		OpenMethod             string `json:"openMethod"`
		AllowVideo             bool   `json:"allowVideo"`
		AllowCallMobile        bool   `json:"allowCallMobile"`
		AllowSlideshow         bool   `json:"allowSlideshow"`
		PreviewAvailable       bool   `json:"previewAvailable"`
		VideoDownloadAvailable bool   `json:"videoDownloadAvailable"`
		TimeZone               int    `json:"timeZone"`
		Quota                  *int   `json:"quota"`
	}
	if err := json.Unmarshal(data, &tmp); err != nil {
		return err
	}

	var entrances []Entrance
	malformedEntrances := false
	if entRaw, ok := raw["entrances"]; ok {
		trimmed := bytes.TrimSpace(entRaw)
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			var items []json.RawMessage
			if err := json.Unmarshal(trimmed, &items); err != nil {
				// Non-list non-null entrances value (e.g. string/object)
				malformedEntrances = true
			} else if len(items) > 0 {
				for _, item := range items {
					it := bytes.TrimSpace(item)
					if len(it) == 0 || it[0] != '{' {
						continue
					}
					var e Entrance
					if err := json.Unmarshal(it, &e); err == nil {
						entrances = append(entrances, e)
					}
				}
				if len(entrances) == 0 {
					malformedEntrances = true
				}
			}
		}
	}

	*a = AccessControl{
		ID:                     tmp.ID,
		OperatorID:             tmp.OperatorID,
		Name:                   parseRowName(raw["name"]),
		ForpostGroupID:         tmp.ForpostGroupID,
		ForpostAccountID:       tmp.ForpostAccountID,
		Type:                   tmp.Type,
		RecordType:             tmp.RecordType,
		AllowOpen:              tmp.AllowOpen,
		OpenMethod:             tmp.OpenMethod,
		AllowVideo:             tmp.AllowVideo,
		AllowCallMobile:        tmp.AllowCallMobile,
		AllowSlideshow:         tmp.AllowSlideshow,
		PreviewAvailable:       tmp.PreviewAvailable,
		VideoDownloadAvailable: tmp.VideoDownloadAvailable,
		TimeZone:               tmp.TimeZone,
		Quota:                  tmp.Quota,
		ExternalCameraID:       parseFlexID(raw["externalCameraId"]),
		ExternalDeviceID:       parseFlexID(raw["externalDeviceId"]),
		Entrances:              entrances,
		hadMalformedEntrances:  malformedEntrances,
	}
	return nil
}

// --- Cameras, Screen Sections & Screen Settings DTOs ----------------------- //

// PlaceCamera represents a camera returned by /rest/v1/places/{p}/cameras or
// /rest/v2/places/{p}/public/cameras.
type PlaceCamera struct {
	ID                     string `json:"id"`
	ExternalCameraID       string `json:"externalCameraId,omitempty"`
	Name                   string `json:"name,omitempty"`
	Type                   string `json:"type,omitempty"`
	Status                 string `json:"status,omitempty"`
	RecordType             string `json:"recordType,omitempty"`
	PreviewAvailable       bool   `json:"previewAvailable"`
	VideoDownloadAvailable bool   `json:"videoDownloadAvailable"`
	Quota                  *int   `json:"quota,omitempty"`
	TimeZone               int    `json:"timeZone"`
	Blocked                bool   `json:"blocked,omitempty"`
	IsSound                bool   `json:"isSound,omitempty"`
	Recording              bool   `json:"recording,omitempty"`
}

// EffectiveID returns ExternalCameraID if non-empty, otherwise ID.
func (c PlaceCamera) EffectiveID() string {
	if c.ExternalCameraID != "" {
		return c.ExternalCameraID
	}
	return c.ID
}

// UnmarshalJSON parses PlaceCamera accepting integer or string IDs and flexible names.
func (c *PlaceCamera) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw == nil {
		return errors.New("camera must be a JSON object")
	}
	var tmp struct {
		Type                   string `json:"type"`
		Status                 string `json:"status"`
		RecordType             string `json:"recordType"`
		PreviewAvailable       bool   `json:"previewAvailable"`
		VideoDownloadAvailable bool   `json:"videoDownloadAvailable"`
		Quota                  *int   `json:"quota"`
		TimeZone               int    `json:"timeZone"`
		Blocked                bool   `json:"blocked"`
		IsSound                bool   `json:"isSound"`
		Recording              bool   `json:"recording"`
	}
	if err := json.Unmarshal(data, &tmp); err != nil {
		return err
	}
	*c = PlaceCamera{
		ID:                     parseFlexID(raw["id"]),
		ExternalCameraID:       parseFlexID(raw["externalCameraId"]),
		Name:                   parseRowName(raw["name"]),
		Type:                   tmp.Type,
		Status:                 tmp.Status,
		RecordType:             tmp.RecordType,
		PreviewAvailable:       tmp.PreviewAvailable,
		VideoDownloadAvailable: tmp.VideoDownloadAvailable,
		Quota:                  tmp.Quota,
		TimeZone:               tmp.TimeZone,
		Blocked:                tmp.Blocked,
		IsSound:                tmp.IsSound,
		Recording:              tmp.Recording,
	}
	return nil
}

// NeighborCamera represents an item in an ACCESS_CONTROL_CAMERA section of
// GET /rest/v1/places/{placeID}/screen-sections.
type NeighborCamera struct {
	AccessControlID        *int64 `json:"accessControlId,omitempty"`
	Name                   string `json:"name,omitempty"`
	PreviewAvailable       bool   `json:"previewAvailable"`
	VideoDownloadAvailable bool   `json:"videoDownloadAvailable"`
	AllowSlideshow         bool   `json:"allowSlideshow"`
	AllowVideo             bool   `json:"allowVideo"`
	Quota                  *int   `json:"quota,omitempty"`
	TimeZone               int    `json:"timeZone"`
	ExternalCameraID       string `json:"externalCameraId,omitempty"`
	ServiceActivated       bool   `json:"serviceActivated"`
	RecordType             string `json:"recordType,omitempty"`
}

// UnmarshalJSON parses NeighborCamera handling flexible ID/name encodings.
func (n *NeighborCamera) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw == nil {
		return errors.New("neighbor camera must be a JSON object")
	}
	var tmp struct {
		PreviewAvailable       bool   `json:"previewAvailable"`
		VideoDownloadAvailable bool   `json:"videoDownloadAvailable"`
		AllowSlideshow         bool   `json:"allowSlideshow"`
		AllowVideo             bool   `json:"allowVideo"`
		Quota                  *int   `json:"quota"`
		TimeZone               int    `json:"timeZone"`
		ServiceActivated       bool   `json:"serviceActivated"`
		RecordType             string `json:"recordType"`
	}
	if err := json.Unmarshal(data, &tmp); err != nil {
		return err
	}
	acID, _ := parseOptionalInt64(raw["accessControlId"])
	*n = NeighborCamera{
		AccessControlID:        acID,
		Name:                   parseRowName(raw["name"]),
		PreviewAvailable:       tmp.PreviewAvailable,
		VideoDownloadAvailable: tmp.VideoDownloadAvailable,
		AllowSlideshow:         tmp.AllowSlideshow,
		AllowVideo:             tmp.AllowVideo,
		Quota:                  tmp.Quota,
		TimeZone:               tmp.TimeZone,
		ExternalCameraID:       parseFlexID(raw["externalCameraId"]),
		ServiceActivated:       tmp.ServiceActivated,
		RecordType:             tmp.RecordType,
	}
	return nil
}

// ScreenSection represents one section in /rest/v1/places/{placeID}/screen-sections.
type ScreenSection struct {
	Order           int               `json:"order,omitempty"`
	Title           string            `json:"title,omitempty"`
	Type            string            `json:"type"`
	Entities        []json.RawMessage `json:"entities,omitempty"`
	NeighborCameras []NeighborCamera  `json:"-"`
}

// ScreenSectionsResponse is the parsed envelope of /rest/v1/places/{placeID}/screen-sections.
type ScreenSectionsResponse struct {
	Sections []ScreenSection `json:"sections"`
}

// ScreenEntity represents one visible or hidden entity entry inside /settings/screens.
type ScreenEntity struct {
	ID    string `json:"id"`
	Type  string `json:"type,omitempty"`
	Order *int   `json:"order,omitempty"`
}

// ScreenConfig represents one screen section inside /settings/screens.
type ScreenConfig struct {
	Type     string         `json:"type"`
	Entities []ScreenEntity `json:"entities,omitempty"`
	Hidden   []ScreenEntity `json:"hidden,omitempty"`
}

// ScreenHiddenSets holds the extracted user-hidden IDs from /settings/screens.
type ScreenHiddenSets struct {
	AccessControls       map[string]struct{}
	PublicCameras        map[string]struct{}
	NeighboringEntrances map[string]struct{}
	Usable               bool
}

// ScreenSettings is the parsed result of
// GET /api/mh-customer/mobile/v1/customers/places/{placeID}/settings/screens.
type ScreenSettings struct {
	Screens    []ScreenConfig   `json:"screens,omitempty"`
	HiddenSets ScreenHiddenSets `json:"-"`
}

// AggregatedCamera is a unified camera entry produced by AggregatePlaceCameras.
// NeighborAccessControlID is kept strictly separate from owned AccessControlID.
type AggregatedCamera struct {
	ID                      string `json:"id"`
	Name                    string `json:"name,omitempty"`
	PlaceID                 string `json:"place_id"`
	Source                  string `json:"source"`
	AccessControlID         *int64 `json:"access_control_id,omitempty"`
	EntranceID              *int64 `json:"entrance_id,omitempty"`
	NeighborAccessControlID *int64 `json:"neighbor_access_control_id,omitempty"`
	Hidden                  bool   `json:"hidden"`
	Archive                 bool   `json:"archive,omitempty"`
	PreviewAvailable        bool   `json:"preview_available,omitempty"`
	VideoDownloadAvailable  bool   `json:"video_download_available,omitempty"`
	RecordType              string `json:"record_type,omitempty"`
	TimeZone                int    `json:"time_zone,omitempty"`
	Quota                   *int   `json:"quota,omitempty"`
}

// --- DND DTOs -------------------------------------------------------------- //

// DNDItem represents one Do Not Disturb toggle item from settings/do_not_disturb.
type DNDItem struct {
	Type     string `json:"type"`
	Name     string `json:"name"`
	Status   bool   `json:"status"`
	Hint     string `json:"hint"`
	Editable bool   `json:"editable"`
}

// --- Event History DTOs ---------------------------------------------------- //

// HistoryEvent is a sanitized durable event from POST /rest/v1/events/search
// (localized message/PII fields are omitted at the parser boundary).
type HistoryEvent struct {
	ID         string `json:"id"`
	PlaceID    string `json:"place_id"`
	EventType  string `json:"event_type"`
	Timestamp  int64  `json:"timestamp"`
	SourceType string `json:"source_type"`
	SourceID   string `json:"source_id"`
}

// UnmarshalJSON parses a raw Spring Pageable event content entry into a sanitized HistoryEvent.
func (e *HistoryEvent) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw == nil {
		return errors.New("history event must be a JSON object")
	}
	id := parseFlexID(raw["id"])
	if id == "" {
		return errors.New("history event missing id")
	}
	placeID := parseFlexID(raw["placeId"])
	if placeID == "" {
		return errors.New("history event missing placeId")
	}
	eventType, err := parseOptionalFlexString(raw["eventTypeName"])
	if err != nil || eventType == "" {
		return errors.New("history event missing eventTypeName")
	}
	ts, err := parseFlexInt64(raw["timestamp"])
	if err != nil {
		return fmt.Errorf("history event invalid timestamp: %w", err)
	}
	var src map[string]json.RawMessage
	if rawSrc, ok := raw["source"]; ok && len(bytes.TrimSpace(rawSrc)) > 0 && !bytes.Equal(bytes.TrimSpace(rawSrc), []byte("null")) {
		if err := json.Unmarshal(rawSrc, &src); err != nil {
			return fmt.Errorf("history event invalid source: %w", err)
		}
	}
	srcType, _ := parseOptionalFlexString(src["type"])
	srcID := parseFlexID(src["id"])

	*e = HistoryEvent{
		ID:         id,
		PlaceID:    placeID,
		EventType:  eventType,
		Timestamp:  ts,
		SourceType: srcType,
		SourceID:   srcID,
	}
	return nil
}

// HistoryPage represents one Spring Pageable response page from POST /rest/v1/events/search.
type HistoryPage struct {
	Events           []HistoryEvent `json:"events"`
	Number           int            `json:"number"`
	Last             bool           `json:"last"`
	First            bool           `json:"first,omitempty"`
	Size             int            `json:"size,omitempty"`
	NumberOfElements int            `json:"number_of_elements,omitempty"`
}

// CameraHistoryEvent is a sanitized Forpost camera event from
// GET /rest/v2/forpost/cameras/{id}/events (Message is dropped at parser boundary).
type CameraHistoryEvent struct {
	ID              string `json:"id"`
	CameraID        string `json:"camera_id"`
	BackendCameraID string `json:"backend_camera_id"`
	Timestamp       int64  `json:"timestamp"`
	Duration        int    `json:"duration"`
	EventSubjectID  int    `json:"event_subject_id"`
	Available       bool   `json:"available"`
	GotoEnabled     bool   `json:"goto_enabled"`
}

// --- Security-Sensitive Action & Device DTOs ------------------------------- //

// TemporalCode holds the emergency keypad code returned by GET /rest/v1/temporal-codes.
// Callers must never log or persist Code in diagnostic dumps.
type TemporalCode struct {
	AccessControlID string `json:"accessControlId"`
	Code            string `json:"code"`
	Type            string `json:"type,omitempty"`
	UpdateDate      string `json:"updateDate,omitempty"`
}

// HomeInvite holds the one-shot home invitation returned by POST /api/mh-auth/mobile/v1/guests/link.
// Callers must never log or persist Link or Message.
type HomeInvite struct {
	Link    string `json:"link"`
	Message string `json:"message"`
}

// TempAccessControl represents an eligible door/object from mh-temp-pass/access-controls.
type TempAccessControl struct {
	ID         int64  `json:"id"`
	Name       string `json:"name,omitempty"`
	RoleName   string `json:"roleName,omitempty"`
	ExternalID string `json:"externalId,omitempty"`
}

// TempPassOpenCount represents the optional 9.12.0+ openCount object on a TempPass.
type TempPassOpenCount struct {
	Left int `json:"left"`
	Max  int `json:"max"`
}

// TempPass represents an active or newly created temporary access pass from mh-temp-pass.
// SharedLinkMessage is a bearer secret; list endpoints should strip it via Redacted().
type TempPass struct {
	ID                     int64               `json:"id"`
	SharedLinkMessage      string              `json:"sharedLinkMessage,omitempty"`
	Status                 string              `json:"status,omitempty"`
	ExpiredAt              string              `json:"expiredAt,omitempty"`
	AvailableAccessControl []TempAccessControl `json:"availableAccessControl,omitempty"`
	OpenCount              *TempPassOpenCount  `json:"openCount,omitempty"`
}

// Redacted returns a shallow copy of TempPass with SharedLinkMessage cleared.
func (p TempPass) Redacted() TempPass {
	p.SharedLinkMessage = ""
	return p
}

// SipDevice holds the SIP credentials minted by POST .../accesscontrols/{ac}/sipdevices.
// Password and Realm are secrets and must never be logged.
type SipDevice struct {
	ID       string `json:"id"`
	Realm    string `json:"realm"`
	Login    string `json:"login"`
	Password string `json:"password"`
}

// --- Shared JSON parsing helpers ------------------------------------------- //

func parseFlexID(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return ""
		}
		return s
	}
	if trimmed[0] == 't' || trimmed[0] == 'f' || trimmed[0] == '{' || trimmed[0] == '[' {
		return ""
	}
	var num json.Number
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&num); err != nil {
		return ""
	}
	return num.String()
}

func parseRowName(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return ""
		}
		return s
	}
	if trimmed[0] == 't' || trimmed[0] == 'f' || trimmed[0] == '{' || trimmed[0] == '[' {
		return ""
	}
	var num json.Number
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&num); err != nil {
		return ""
	}
	return num.String()
}

func parseFlexInt64(raw json.RawMessage) (int64, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, errors.New("null or empty")
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return 0, err
		}
		return strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	}
	if trimmed[0] == 't' || trimmed[0] == 'f' || trimmed[0] == '{' || trimmed[0] == '[' {
		return 0, errors.New("not an integer")
	}
	var num json.Number
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&num); err != nil {
		return 0, err
	}
	if i, err := strconv.ParseInt(num.String(), 10, 64); err == nil {
		return i, nil
	}
	f, err := strconv.ParseFloat(num.String(), 64)
	if err != nil {
		return 0, err
	}
	return int64(f), nil
}

func parseFlexBool(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	var b bool
	if err := json.Unmarshal(trimmed, &b); err == nil {
		return b
	}
	if i, err := parseFlexInt64(trimmed); err == nil {
		return i != 0
	}
	return false
}

func parseForpostErrorCode(err error) string {
	var opErr *OperatorResponseError
	if !errors.As(err, &opErr) || opErr.ErrorBody == nil {
		return ""
	}
	if rawCode, ok := opErr.ErrorBody["errorCode"]; ok && rawCode != nil {
		if s := formatScalar(rawCode); s != "" {
			return s
		}
	}
	if rawCode, ok := opErr.ErrorBody["ErrorCode"]; ok && rawCode != nil {
		if s := formatScalar(rawCode); s != "" {
			return s
		}
	}
	return ""
}

func parseForpostErrorMessage(err error) string {
	var opErr *OperatorResponseError
	if !errors.As(err, &opErr) || opErr.ErrorBody == nil {
		return ""
	}
	for _, key := range []string{"errorMessage", "Error"} {
		if rawMsg, ok := opErr.ErrorBody[key]; ok {
			if s, ok := rawMsg.(string); ok {
				return sanitizeOperatorText(s)
			}
		}
	}
	return ""
}

func reqOpts(creds Credentials, placeID string, binary bool) RequestOptions {
	c := creds
	return RequestOptions{
		PlaceID:     placeID,
		Binary:      binary,
		Credentials: &c,
	}
}

func unmarshalDataArray(body []byte) ([]json.RawMessage, error) {
	var env map[string]json.RawMessage
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, err
	}
	raw, ok := env["data"]
	if !ok {
		return nil, errors.New("operator response missing data array")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errors.New("operator response data is not a JSON array")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, err
	}
	return items, nil
}

func unmarshalBareOrDataArray(body []byte) ([]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if trimmed[0] == '[' {
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, err
		}
		return items, nil
	}
	if trimmed[0] == '{' {
		var env map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &env); err != nil {
			return nil, err
		}
		raw, ok := env["data"]
		if !ok {
			return nil, nil
		}
		inner := bytes.TrimSpace(raw)
		if len(inner) == 0 || inner[0] != '[' {
			return nil, nil
		}
		var items []json.RawMessage
		if err := json.Unmarshal(inner, &items); err != nil {
			return nil, err
		}
		return items, nil
	}
	return nil, nil
}
