package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ad/domru/config"
	"github.com/ad/domru/fcm"
	"github.com/ad/domru/go2rtc"
	"github.com/ad/domru/proptech"
	"github.com/ad/domru/sip"
)

type v2AccountStatus struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Brand      string      `json:"brand"`
	Operator   int         `json:"operator"`
	Enabled    bool        `json:"enabled"`
	Primary    bool        `json:"primary"`
	FCMEnabled bool        `json:"fcm_enabled"`
	SIPEnabled bool        `json:"sip_enabled"`
	FCM        *fcm.Status `json:"fcm,omitempty"`
}

type v2NotificationStatus struct {
	HAEventsEnabled   bool `json:"ha_events_enabled"`
	WebhookConfigured bool `json:"webhook_configured"`
	Subscribers       int  `json:"subscribers"`
}

type v2StatusResponse struct {
	Version          string                `json:"version"`
	APIKeyEnabled    bool                  `json:"api_key_enabled"`
	PrimaryAccountID string                `json:"primary_account_id,omitempty"`
	Accounts         []v2AccountStatus     `json:"accounts"`
	Go2RTC           go2rtc.ManagerStatus  `json:"go2rtc"`
	Call             sip.CallStateSnapshot `json:"call"`
	Notifications    v2NotificationStatus  `json:"notifications"`
}

type v2Go2RTCSettingsResponse struct {
	Enabled        bool   `json:"enabled"`
	BaseURL        string `json:"base_url,omitempty"`
	RTSPHost       string `json:"rtsp_host,omitempty"`
	Username       string `json:"username,omitempty"`
	Password       string `json:"password,omitempty"`
	PasswordSet    bool   `json:"password_set"`
	KeepWarm       bool   `json:"keep_warm"`
	KeepWarmHidden bool   `json:"keep_warm_hidden"`
}

type v2NotificationSettingsResponse struct {
	WebhookURL       string `json:"webhook_url,omitempty"`
	WebhookSecret    string `json:"webhook_secret,omitempty"`
	WebhookSecretSet bool   `json:"webhook_secret_set"`
	HAEventsEnabled  bool   `json:"ha_events_enabled"`
}

type v2SettingsResponse struct {
	APIKey        string                         `json:"api_key,omitempty"`
	APIKeySet     bool                           `json:"api_key_set"`
	Go2RTC        v2Go2RTCSettingsResponse       `json:"go2rtc"`
	Notifications v2NotificationSettingsResponse `json:"notifications"`
}

type v2SettingsUpdateRequest struct {
	APIKey *string `json:"api_key"`
	Go2RTC *struct {
		Enabled        *bool   `json:"enabled"`
		BaseURL        *string `json:"base_url"`
		RTSPHost       *string `json:"rtsp_host"`
		Username       *string `json:"username"`
		Password       *string `json:"password"`
		KeepWarm       *bool   `json:"keep_warm"`
		KeepWarmHidden *bool   `json:"keep_warm_hidden"`
	} `json:"go2rtc"`
	Notifications *struct {
		WebhookURL      *string `json:"webhook_url"`
		WebhookSecret   *string `json:"webhook_secret"`
		HAEventsEnabled *bool   `json:"ha_events_enabled"`
	} `json:"notifications"`
}

func maskSecret(v string) (masked string, isSet bool) {
	if v == "" {
		return "", false
	}
	return proptech.Redacted, true
}

// Exclude embedded HTTP credentials from both the API and the dashboard.
func publicSettingsURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	u.User = nil
	return u.String()
}

func buildMaskedSettingsResponse(s config.Settings) v2SettingsResponse {
	apiKey, apiKeySet := maskSecret(s.APIKey)
	go2rtcPass, go2rtcPassSet := maskSecret(s.Go2RTC.Password)
	webhookSecret, webhookSecretSet := maskSecret(s.Notifications.WebhookSecret)

	return v2SettingsResponse{
		APIKey:    apiKey,
		APIKeySet: apiKeySet,
		Go2RTC: v2Go2RTCSettingsResponse{
			Enabled:        s.Go2RTC.Enabled,
			BaseURL:        publicSettingsURL(s.Go2RTC.BaseURL),
			RTSPHost:       s.Go2RTC.RTSPHost,
			Username:       s.Go2RTC.Username,
			Password:       go2rtcPass,
			PasswordSet:    go2rtcPassSet,
			KeepWarm:       s.Go2RTC.KeepWarm,
			KeepWarmHidden: s.Go2RTC.KeepWarmHidden,
		},
		Notifications: v2NotificationSettingsResponse{
			WebhookURL:       publicSettingsURL(s.Notifications.WebhookURL),
			WebhookSecret:    webhookSecret,
			WebhookSecretSet: webhookSecretSet,
			HAEventsEnabled:  s.Notifications.IsHAEventsEnabled(),
		},
	}
}

func (h *Handler) v2StatusHandler(w http.ResponseWriter, r *http.Request) {
	settings := h.Store.Settings()
	primaryID := h.Store.PrimaryID()
	allAccounts := h.Store.List()

	accountStatuses := make([]v2AccountStatus, 0, len(allAccounts))
	for _, acc := range allAccounts {
		brand := h.brandForAccount(acc)
		accountStatuses = append(accountStatuses, v2AccountStatus{
			ID:         acc.ID,
			Name:       acc.Name,
			Brand:      brand.Code,
			Operator:   acc.Operator,
			Enabled:    acc.Enabled,
			Primary:    acc.ID != "" && acc.ID == primaryID,
			FCMEnabled: acc.IsFCMEnabled(),
			SIPEnabled: acc.IsSIPEnabled(),
			FCM:        h.fcmStatusForAccount(acc.ID),
		})
	}

	statusCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	var go2rtcStatus go2rtc.ManagerStatus
	if sm := h.v2.getStreamManagerIfInit(); sm != nil {
		go2rtcStatus = sm.Status(statusCtx)
	} else {
		go2rtcStatus = h.StreamManager().Status(statusCtx)
	}

	var callSnap sip.CallStateSnapshot
	h.v2.mu.Lock()
	cc := h.v2.callController
	hub := h.v2.eventHub
	h.v2.mu.Unlock()
	if cc != nil {
		callSnap = cc.State()
	} else {
		callSnap = sip.CallStateSnapshot{Phase: sip.PhaseIdle}
	}

	subs := 0
	if hub != nil {
		subs = hub.SubscriberCount()
	}

	resp := v2StatusResponse{
		Version:          appVersion,
		APIKeyEnabled:    settings.APIKey != "",
		PrimaryAccountID: primaryID,
		Accounts:         accountStatuses,
		Go2RTC:           go2rtcStatus,
		Call:             callSnap,
		Notifications: v2NotificationStatus{
			HAEventsEnabled:   settings.Notifications.IsHAEventsEnabled(),
			WebhookConfigured: strings.TrimSpace(settings.Notifications.WebhookURL) != "",
			Subscribers:       subs,
		},
	}
	writeJSONPayload(w, http.StatusOK, resp)
}

func (h *Handler) v2GetSettingsHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSONPayload(w, http.StatusOK, buildMaskedSettingsResponse(h.Store.Settings()))
}

func (h *Handler) v2PutSettingsHandler(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxV2RequestBytes)
	var req v2SettingsUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_json")
		return
	}

	if req.APIKey == nil && req.Go2RTC == nil && req.Notifications == nil {
		writeJSONError(w, http.StatusBadRequest, "no_fields_provided")
		return
	}

	// Build candidate settings for validation before saving.
	candidate := h.Store.Settings()
	applySettingsPatch(&candidate, req)

	if err := validateV2Settings(candidate); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	updated, err := h.Store.UpdateSettings(func(s *config.Settings) {
		applySettingsPatch(s, req)
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed_to_save_settings")
		return
	}

	// Live-update active managers.
	h.v2.mu.Lock()
	sm := h.v2.streamManager
	hub := h.v2.eventHub
	h.v2.mu.Unlock()

	if sm != nil {
		_ = sm.UpdateConfig(r.Context(), updated.Go2RTC)
	}
	if hub != nil {
		hub.UpdateSettings(updated.Notifications)
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSONPayload(w, http.StatusOK, buildMaskedSettingsResponse(updated))
}

func applySettingsPatch(dst *config.Settings, req v2SettingsUpdateRequest) {
	if req.APIKey != nil && *req.APIKey != proptech.Redacted {
		dst.APIKey = strings.TrimSpace(*req.APIKey)
	}

	if req.Go2RTC != nil {
		if req.Go2RTC.Enabled != nil {
			dst.Go2RTC.Enabled = *req.Go2RTC.Enabled
		}
		// The form posts back the public URL even if the user did not edit it.
		if req.Go2RTC.BaseURL != nil && *req.Go2RTC.BaseURL != publicSettingsURL(dst.Go2RTC.BaseURL) {
			dst.Go2RTC.BaseURL = go2rtc.NormalizeBaseURL(*req.Go2RTC.BaseURL)
		}
		if req.Go2RTC.RTSPHost != nil {
			dst.Go2RTC.RTSPHost = strings.TrimSpace(*req.Go2RTC.RTSPHost)
		}
		if req.Go2RTC.Username != nil {
			dst.Go2RTC.Username = strings.TrimSpace(*req.Go2RTC.Username)
		}
		if req.Go2RTC.Password != nil && *req.Go2RTC.Password != proptech.Redacted {
			dst.Go2RTC.Password = *req.Go2RTC.Password
		}
		if req.Go2RTC.KeepWarm != nil {
			dst.Go2RTC.KeepWarm = *req.Go2RTC.KeepWarm
		}
		if req.Go2RTC.KeepWarmHidden != nil {
			dst.Go2RTC.KeepWarmHidden = *req.Go2RTC.KeepWarmHidden
		}
	}

	if req.Notifications != nil {
		if req.Notifications.WebhookURL != nil && *req.Notifications.WebhookURL != publicSettingsURL(dst.Notifications.WebhookURL) {
			dst.Notifications.WebhookURL = strings.TrimSpace(*req.Notifications.WebhookURL)
		}
		if req.Notifications.WebhookSecret != nil && *req.Notifications.WebhookSecret != proptech.Redacted {
			dst.Notifications.WebhookSecret = *req.Notifications.WebhookSecret
		}
		if req.Notifications.HAEventsEnabled != nil {
			v := *req.Notifications.HAEventsEnabled
			dst.Notifications.HAEventsEnabled = &v
		}
	}
}

func validateV2Settings(s config.Settings) error {
	if s.Go2RTC.Enabled && strings.TrimSpace(s.Go2RTC.BaseURL) == "" {
		return errValidation("go2rtc.base_url is required when go2rtc is enabled")
	}
	if s.Go2RTC.BaseURL != "" {
		if err := validateHTTPURL(s.Go2RTC.BaseURL, "go2rtc.base_url"); err != nil {
			return err
		}
	}
	if s.Notifications.WebhookURL != "" {
		if err := validateHTTPURL(s.Notifications.WebhookURL, "notifications.webhook_url"); err != nil {
			return err
		}
	}
	return nil
}

type validationError string

func (e validationError) Error() string { return string(e) }

func errValidation(msg string) error { return validationError(msg) }

func validateHTTPURL(raw, field string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errValidation(field + " must be a valid http(s) URL")
	}
	return nil
}
