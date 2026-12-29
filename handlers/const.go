package handlers

import "fmt"

const (
	API_HOST = "myhome.proptech.ru"

	API_HA_NETWORK = "http://supervisor/network/info"

	API_AUTH_LOGIN            = "/auth/v2/login/%s"
	API_AUTH_CONFIRMATION     = "/auth/v2/confirmation/%s"
	API_AUTH_CONFIRMATION_SMS = "/auth/v2/auth/%s/confirmation"

	API_CAMERAS           = "/rest/v1/forpost/cameras"
	API_OPEN_DOOR         = "/rest/v1/places/%s/accesscontrols/%s/actions"
	API_FINANCES          = "/rest/v1/subscribers/profiles/finances"
	API_SUBSCRIBER_PLACES = "/rest/v1/subscriberplaces"
	API_VIDEO_SNAPSHOT    = "/rest/v1/places/%s/accesscontrols/%s/videosnapshots"
	API_CAMERA_GET_STREAM = "/rest/v1/forpost/cameras/%s/video"
	API_REFRESH_SESSION   = "/auth/v2/session/refresh"
	API_EVENTS            = "/rest/v1/places/%s/events?allowExtentedActions=true"
	API_OPERATORS         = "/public/v1/operators"
)

// GenerateUserAgent создает User-Agent с operatorID, UUID и placeID
func GenerateUserAgent(operatorID int, uuid string, placeID int64) string {
	// Если placeID не указан или равен 0, используем 1 по умолчанию
	if placeID == 0 {
		placeID = 1
	}
	return fmt.Sprintf("Google sdkgphone64x8664 | Android 14 | erth | 8.26.0 (82600010) | | %d | %s | %d", operatorID, uuid, placeID)
}

type Account struct {
	OperatorID   int64  `json:"operatorId"`
	SubscriberID int64  `json:"subscriberId"`
	AccountID    string `json:"accountId"`
	PlaceID      int64  `json:"placeId"`
	Address      string `json:"address"`
	ProfileID    string `json:"profileId"`
}

type ConfirmRequest struct {
	Confirm      string `json:"confirm1"`
	SubscriberID int64  `json:"subscriberId"`
	Login        string `json:"login"`
	OperatorID   int64  `json:"operatorId"`
	AccountID    string `json:"accountId"`
	ProfileID    string `json:"profileId"`
}

type ConfirmResponse struct {
	OperatorID   int64  `json:"operatorId"`
	TokenType    string `json:"tokenType"`
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
}

type AccountsPageData struct {
	Accounts      []Account
	Phone         string
	SessionID     string
	HassioIngress string
	LoginError    string
}

type LoginPageData struct {
	LoginError    string
	TokenError    string
	Phone         string
	ActiveTab     string
	HassioIngress string
}

type PasswordPageData struct {
	Phone         string
	SessionID     string
	HassioIngress string
	LoginError    string
}

type SMSPageData struct {
	Phone         string
	Index         string
	SessionID     string
	Address       string
	ContractID    string
	BrandLabel    string
	HassioIngress string
	LoginError    string
}

type AccessControl struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type PlaceItem struct {
	ID    int `json:"id"`
	Place struct {
		ID      int `json:"id"`
		Address struct {
			VisibleAddress string `json:"visibleAddress"`
		} `json:"address"`
		AccessControls []AccessControl `json:"accessControls"`
	} `json:"place"`
	Subscriber struct {
		ID        int    `json:"id"`
		Name      string `json:"name"`
		AccountID string `json:"accountId"`
	} `json:"subscriber"`
	Blocked bool `json:"blocked"`
}

type Places struct {
	Data []PlaceItem `json:"data"`
}

type CameraItem struct {
	ID       int    `json:"ID"`
	Name     string `json:"Name"`
	IsActive int    `json:"IsActive"`
}

type Cameras struct {
	Data []CameraItem `json:"data"`
}

// AccountSummary is the public, token-free representation of a configured account.
type AccountSummary struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ContractID string `json:"contract_id,omitempty"`
	Login      int    `json:"login"`
	Operator   int    `json:"operator"`
	UUID       string `json:"uuid"`
	Enabled    bool   `json:"enabled"`
	Primary    bool   `json:"primary"`
}

// AccountUISummary extends AccountSummary with non-secret UI status metadata.
type AccountUISummary struct {
	AccountSummary
	BrandCode     string
	BrandLabel    string
	FCMEnabled    bool
	FCMPhase      string
	FCMConnected  bool
	FCMBadgeClass string
	FCMBadgeLabel string
	SIPEnabled    bool
}

type DashboardEntrance struct {
	ID               int64
	Name             string
	AllowOpen        bool
	ExternalCameraID string
}

type DashboardAccessControl struct {
	ID               int64
	Name             string
	AllowOpen        bool
	ExternalCameraID string
	Entrances        []DashboardEntrance
}

type DashboardFinances struct {
	Available     bool
	Blocked       bool
	BlockType     string
	BalanceText   string
	AmountSumText string
	TargetDate    string
	Company       string
	DaysToBlock   *int
}

type DashboardDNDItem struct {
	Type     string
	Name     string
	Hint     string
	Status   bool
	Editable bool
	IsRoot   bool
}

type DashboardCamera struct {
	ID               string
	Name             string
	PlaceID          string
	Source           string
	SourceLabel      string
	Hidden           bool
	Archive          bool
	PreviewAvailable bool
	Go2RTCStream     string
	RTSPURL          string
}

type DashboardPlace struct {
	ID             int64
	Address        string
	Blocked        bool
	Provider       string
	Finances       DashboardFinances
	AccessControls []DashboardAccessControl
	DND            []DashboardDNDItem
	DNDRootOn      bool
	Legacy         bool
}

type AccountDashboard struct {
	Account           AccountSummary
	BrandCode         string
	BrandLabel        string
	FCMEnabled        bool
	FCMPhase          string
	FCMConnected      bool
	FCMBadgeClass     string
	FCMBadgeLabel     string
	SIPEnabled        bool
	IsPrimary         bool
	Slug              string
	Finances          DashboardFinances
	Places            []DashboardPlace
	Cameras           []DashboardCamera
	CamerasIncomplete bool
	FCMNotice         string
	FirstCameraID     string
	Error             string
}

type HomePageData struct {
	Version       string
	HassioIngress string
	IsIngress     bool
	HostIP        string
	Port          string
	LoginError    string
	APIKeyEnabled bool
	Settings      v2SettingsResponse
	Accounts      []AccountDashboard
	AllAccounts   []AccountUISummary
}

type AggregatedCamera struct {
	ID          int    `json:"ID"`
	Name        string `json:"Name"`
	IsActive    int    `json:"IsActive"`
	AccountID   string `json:"account_id"`
	AccountName string `json:"account_name"`
}

type AggregatedPlace struct {
	PlaceItem
	AccountID   string `json:"account_id"`
	AccountName string `json:"account_name"`
}

type AggregatedFinance struct {
	Finances
	AccountID   string `json:"account_id"`
	AccountName string `json:"account_name"`
}

type HAConfig struct {
	Result string `json:"result"`
	Data   struct {
		Interfaces []struct {
			Ipv4 struct {
				Address []string `json:"address"`
			} `json:"ipv4"`
		} `json:"interfaces"`
	} `json:"data"`
}
