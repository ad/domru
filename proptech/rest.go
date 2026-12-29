package proptech

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
)

const (
	financePath      = "/api/mh-payment/mobile/v1/finance"
	eventsSearchPath = "/rest/v1/events/search"
)

// SnapshotDimensions normalizes snapshot width and height to the dimensions sent
// to the operator (defaults to 320x180 or 16:9 from width).
func SnapshotDimensions(width, height int) (int, int) {
	w := width
	if w <= 0 {
		w = DefaultSnapshotWidth
	}
	h := height
	if h <= 0 {
		h = int(math.Round(float64(w) / 16.0 * 9.0))
	}
	return w, h
}

// QueryPlaces fetches subscriber places via GET /rest/v3/subscriber-places[?placeId={id}].
// When placeID is empty, returns all places of the subscriber; when non-empty,
// returns the residents/subscriber links for that place.
func (c *Client) QueryPlaces(ctx context.Context, creds Credentials, placeID string) ([]SubscriberPlace, error) {
	endpoint := subscriberPlacesPath
	if placeID != "" {
		endpoint += "?placeId=" + url.QueryEscape(placeID)
	}
	resp, err := c.Get(ctx, endpoint, reqOpts(creds, placeID, false))
	if err != nil {
		return nil, err
	}
	var env struct {
		Data []SubscriberPlace `json:"data"`
	}
	if err := json.Unmarshal(resp.Body, &env); err != nil {
		return nil, err
	}
	if env.Data == nil {
		return []SubscriberPlace{}, nil
	}
	return env.Data, nil
}

// QueryBalance fetches finance/balance details for a place via
// GET /api/mh-payment/mobile/v1/finance?placeId={placeID}.
// AmountSum is nullable and may be nil.
func (c *Client) QueryBalance(ctx context.Context, creds Credentials, placeID string) (*BalanceInfo, error) {
	endpoint := financePath + "?placeId=" + url.QueryEscape(placeID)
	resp, err := c.Get(ctx, endpoint, reqOpts(creds, placeID, false))
	if err != nil {
		return nil, err
	}
	var env struct {
		Data *BalanceInfo `json:"data"`
	}
	if err := json.Unmarshal(resp.Body, &env); err != nil {
		return nil, err
	}
	return env.Data, nil
}

// QueryCameraSnapshot downloads a JPEG snapshot for a Forpost camera via
// GET /rest/v1/forpost/cameras/{cameraID}/snapshots?width=&height= with 60s binary timeout.
func (c *Client) QueryCameraSnapshot(ctx context.Context, creds Credentials, placeID, cameraID string, width, height int) ([]byte, error) {
	w, h := SnapshotDimensions(width, height)
	endpoint := fmt.Sprintf(
		"/rest/v1/forpost/cameras/%s/snapshots?width=%d&height=%d",
		escapePathSegment(cameraID), w, h,
	)
	resp, err := c.Get(ctx, endpoint, reqOpts(creds, placeID, true))
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// QueryAccessControlSnapshot downloads a JPEG preview snapshot for an intercom access control via
// GET /rest/v1/places/{placeID}/accesscontrols/{acID}/snapshots?entranceId=&width=&height=
// with 60s binary timeout.
func (c *Client) QueryAccessControlSnapshot(ctx context.Context, creds Credentials, placeID, acID, entranceID string, width, height int) ([]byte, error) {
	w, h := SnapshotDimensions(width, height)
	var qs string
	if entranceID != "" {
		qs = fmt.Sprintf("entranceId=%s&width=%d&height=%d", url.QueryEscape(entranceID), w, h)
	} else {
		qs = fmt.Sprintf("width=%d&height=%d", w, h)
	}
	endpoint := fmt.Sprintf(
		"/rest/v1/places/%s/accesscontrols/%s/snapshots?%s",
		escapePathSegment(placeID), escapePathSegment(acID), qs,
	)
	resp, err := c.Get(ctx, endpoint, reqOpts(creds, placeID, true))
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// QueryDND retrieves Do Not Disturb settings for a place via
// GET /api/mh-customer/mobile/v1/customers/places/{placeID}/settings/do_not_disturb.
func (c *Client) QueryDND(ctx context.Context, creds Credentials, placeID string) ([]DNDItem, error) {
	endpoint := fmt.Sprintf(
		"/api/mh-customer/mobile/v1/customers/places/%s/settings/do_not_disturb",
		escapePathSegment(placeID),
	)
	resp, err := c.Get(ctx, endpoint, reqOpts(creds, placeID, false))
	if err != nil {
		return nil, err
	}
	var env struct {
		DoNotDisturb []DNDItem `json:"do_not_disturb"`
	}
	if err := json.Unmarshal(resp.Body, &env); err != nil {
		return nil, err
	}
	if env.DoNotDisturb == nil {
		return []DNDItem{}, nil
	}
	return env.DoNotDisturb, nil
}

// UpdateDND updates Do Not Disturb settings for a place via
// POST /api/mh-customer/mobile/v1/customers/places/{placeID}/settings/do_not_disturb
// sending the bare array of DNDItem objects (without wrapper).
func (c *Client) UpdateDND(ctx context.Context, creds Credentials, placeID string, items []DNDItem) error {
	endpoint := fmt.Sprintf(
		"/api/mh-customer/mobile/v1/customers/places/%s/settings/do_not_disturb",
		escapePathSegment(placeID),
	)
	if items == nil {
		items = []DNDItem{}
	}
	body, err := json.Marshal(items)
	if err != nil {
		return err
	}
	_, err = c.Post(ctx, endpoint, body, reqOpts(creds, placeID, false))
	return err
}

// SearchEvents queries one page of sanitized durable events via
// POST /rest/v1/events/search?page={page}&sort=occurredAt%2CDESC with {"placeIds":[...]}.
func (c *Client) SearchEvents(ctx context.Context, creds Credentials, placeIDs []int, page int) (*HistoryPage, error) {
	if page < 0 {
		page = 0
	}
	if placeIDs == nil {
		placeIDs = []int{}
	}
	endpoint := fmt.Sprintf("%s?page=%d&sort=occurredAt%%2CDESC", eventsSearchPath, page)
	body, err := json.Marshal(struct {
		PlaceIDs []int `json:"placeIds"`
	}{PlaceIDs: placeIDs})
	if err != nil {
		return nil, err
	}

	uaPlaceID := ""
	if len(placeIDs) > 0 {
		uaPlaceID = strconv.Itoa(placeIDs[0])
	}
	resp, err := c.Post(ctx, endpoint, body, reqOpts(creds, uaPlaceID, false))
	if err != nil {
		return nil, err
	}

	var payload struct {
		Content          []HistoryEvent `json:"content"`
		Number           int            `json:"number"`
		Last             bool           `json:"last"`
		First            bool           `json:"first"`
		Size             int            `json:"size"`
		NumberOfElements int            `json:"numberOfElements"`
	}
	if err := json.Unmarshal(resp.Body, &payload); err != nil {
		return nil, err
	}
	events := payload.Content
	if events == nil {
		events = []HistoryEvent{}
	}
	return &HistoryPage{
		Events:           events,
		Number:           payload.Number,
		Last:             payload.Last,
		First:            payload.First,
		Size:             payload.Size,
		NumberOfElements: payload.NumberOfElements,
	}, nil
}

// QueryCameraEvents queries sanitized Forpost camera motion events via
// GET /rest/v2/forpost/cameras/{cameraID}/events?UpperDate=&LowerDate=&Count=&orderByTime=.
func (c *Client) QueryCameraEvents(
	ctx context.Context,
	creds Credentials,
	placeID, cameraID, lowerDate, upperDate string,
	count int,
	order string,
) ([]CameraHistoryEvent, error) {
	if count <= 0 {
		count = 100
	}
	if strings.TrimSpace(order) == "" {
		order = "DESC"
	}
	query := fmt.Sprintf(
		"UpperDate=%s&LowerDate=%s&Count=%d&orderByTime=%s",
		url.QueryEscape(upperDate),
		url.QueryEscape(lowerDate),
		count,
		url.QueryEscape(order),
	)
	endpoint := fmt.Sprintf("/rest/v2/forpost/cameras/%s/events?%s", escapePathSegment(cameraID), query)
	resp, err := c.Get(ctx, endpoint, reqOpts(creds, placeID, false))
	if err != nil {
		return nil, err
	}

	var env struct {
		Data []map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(resp.Body, &env); err != nil {
		return nil, err
	}

	events := make([]CameraHistoryEvent, 0, len(env.Data))
	for _, item := range env.Data {
		if item == nil {
			continue
		}
		evID := parseFlexID(item["ID"])
		ts, err := parseFlexInt64(item["Time"])
		if evID == "" || err != nil {
			continue
		}
		dur, _ := parseFlexInt64(item["Duration"])
		subj, _ := parseFlexInt64(item["EventSubjectID"])
		events = append(events, CameraHistoryEvent{
			ID:              evID,
			CameraID:        cameraID,
			BackendCameraID: parseFlexID(item["CameraID"]),
			Timestamp:       ts,
			Duration:        int(dur),
			EventSubjectID:  int(subj),
			Available:       parseFlexBool(item["isAvailable"]),
			GotoEnabled:     parseFlexBool(item["IsGotoEnabled"]),
		})
	}
	return events, nil
}

// QueryCameraStream fetches a live Forpost video stream URL via
// GET /rest/v1/forpost/cameras/{cameraID}/video?LightStream=0&Format=H264.
// Checks business Error/ErrorCode even on HTTP 200 and handles HTTP 500 errorCode "11005".
func (c *Client) QueryCameraStream(ctx context.Context, creds Credentials, placeID, cameraID string) (string, error) {
	endpoint := fmt.Sprintf(
		"/rest/v1/forpost/cameras/%s/video?LightStream=0&Format=H264",
		escapePathSegment(cameraID),
	)
	return c.queryVideoStream(ctx, creds, placeID, endpoint)
}

// QueryCameraArchiveStream fetches an archive Forpost video stream URL via
// GET /rest/v1/forpost/cameras/{cameraID}/video?TS={ts}&TZ={tz}&LightStream=0&Format=H264&Speed=-1.0.
// Checks business Error/ErrorCode on HTTP 200 and maps errorCode "11005" to ErrArchiveOutOfRange.
func (c *Client) QueryCameraArchiveStream(
	ctx context.Context,
	creds Credentials,
	placeID, cameraID string,
	startTS int64,
	tzOffset int,
) (string, error) {
	endpoint := fmt.Sprintf(
		"/rest/v1/forpost/cameras/%s/video?TS=%d&TZ=%d&LightStream=0&Format=H264&Speed=-1.0",
		escapePathSegment(cameraID), startTS, tzOffset,
	)
	return c.queryVideoStream(ctx, creds, placeID, endpoint)
}

func (c *Client) queryVideoStream(ctx context.Context, creds Credentials, placeID, endpoint string) (string, error) {
	resp, err := c.Get(ctx, endpoint, reqOpts(creds, placeID, false))
	if err != nil {
		if IsServicePipeBlock(err) {
			return "", err
		}
		if code := parseForpostErrorCode(err); code != "" {
			return "", &ForpostStreamError{
				ErrorCode: code,
				Message:   parseForpostErrorMessage(err),
				Status:    ErrorStatus(err),
				Err:       err,
			}
		}
		return "", err
	}

	var env struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(resp.Body, &env); err != nil {
		return "", err
	}
	if env.Data == nil {
		return "", ErrStreamUnavailable
	}

	// Check HTTP 200 business Error / ErrorCode before trusting URL.
	errMsg := parseRowName(env.Data["Error"])
	errCode := ""
	if rawCode, ok := env.Data["ErrorCode"]; ok {
		trimmed := bytes.TrimSpace(rawCode)
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			errCode = parseFlexID(trimmed)
			if errCode == "" {
				errCode = "unknown"
			}
		}
	}
	if errMsg != "" || errCode != "" {
		return "", &ForpostStreamError{
			ErrorCode: errCode,
			Message:   sanitizeOperatorText(errMsg),
			Status:    resp.StatusCode,
		}
	}

	streamURL := ""
	if rawURL, ok := env.Data["URL"]; ok {
		_ = json.Unmarshal(rawURL, &streamURL)
	}
	if streamURL == "" {
		return "", ErrStreamUnavailable
	}
	return streamURL, nil
}

// QueryEventDownload fetches the signed MP4 download URL for a Forpost event via
// GET /rest/v1/forpost/events/{eventID}/downloads?container=mp4.
// Typed *ForpostDownloadError is returned when the operator responds with a JSON
// errorCode/ErrorCode (e.g. HTTP 423 ErrorCode 102) or an empty URL on HTTP 200.
// ServicePipe blocks and transport/non-JSON errors are returned unwrapped.
func (c *Client) QueryEventDownload(ctx context.Context, creds Credentials, placeID, eventID string) (string, error) {
	endpoint := fmt.Sprintf(
		"/rest/v1/forpost/events/%s/downloads?container=mp4",
		escapePathSegment(eventID),
	)
	resp, err := c.Get(ctx, endpoint, reqOpts(creds, placeID, false))
	if err != nil {
		if IsServicePipeBlock(err) {
			return "", err
		}
		if code := parseForpostErrorCode(err); code != "" {
			return "", &ForpostDownloadError{
				ErrorCode: code,
				Status:    ErrorStatus(err),
				Err:       err,
			}
		}
		return "", err
	}

	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(resp.Body, &env); err != nil {
		return "", &ForpostDownloadError{Status: resp.StatusCode, Err: err}
	}
	var dlURL string
	if len(bytes.TrimSpace(env.Data)) > 0 {
		if err := json.Unmarshal(env.Data, &dlURL); err != nil {
			return "", &ForpostDownloadError{Status: resp.StatusCode, Err: err}
		}
	}
	if dlURL == "" {
		return "", &ForpostDownloadError{Status: resp.StatusCode, Err: errors.New("empty download url")}
	}
	return dlURL, nil
}
