package proptech

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// CameraSourceRank returns the deduplication priority rank of a camera source.
// Lower rank wins: intercom (0) < place (1) < public (2) < neighbor (3).
func CameraSourceRank(source string) int {
	switch source {
	case CameraSourceIntercom:
		return 0
	case CameraSourcePlace:
		return 1
	case CameraSourcePublic:
		return 2
	case CameraSourceNeighbor:
		return 3
	default:
		return 4
	}
}

// QueryPlaceCameras fetches personal/place cameras via
// GET /rest/v1/places/{placeID}/cameras.
func (c *Client) QueryPlaceCameras(ctx context.Context, creds Credentials, placeID string) ([]PlaceCamera, error) {
	endpoint := fmt.Sprintf("/rest/v1/places/%s/cameras", escapePathSegment(placeID))
	return c.queryCameraList(ctx, creds, placeID, endpoint)
}

// QueryPublicCameras fetches public/courtyard/elevator cameras via
// GET /rest/v2/places/{placeID}/public/cameras.
func (c *Client) QueryPublicCameras(ctx context.Context, creds Credentials, placeID string) ([]PlaceCamera, error) {
	endpoint := fmt.Sprintf("/rest/v2/places/%s/public/cameras", escapePathSegment(placeID))
	return c.queryCameraList(ctx, creds, placeID, endpoint)
}

func (c *Client) queryCameraList(ctx context.Context, creds Credentials, placeID, endpoint string) ([]PlaceCamera, error) {
	resp, err := c.Get(ctx, endpoint, reqOpts(creds, placeID, false))
	if err != nil {
		return nil, err
	}
	rawItems, err := unmarshalDataArray(resp.Body)
	if err != nil {
		return nil, err
	}
	out := make([]PlaceCamera, 0, len(rawItems))
	for _, raw := range rawItems {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			continue
		}
		var cam PlaceCamera
		if err := json.Unmarshal(trimmed, &cam); err != nil {
			continue
		}
		out = append(out, cam)
	}
	return out, nil
}

// QueryScreenSections fetches screen sections (including ACCESS_CONTROL_CAMERA
// neighbor entrance cameras) via GET /rest/v1/places/{placeID}/screen-sections.
func (c *Client) QueryScreenSections(ctx context.Context, creds Credentials, placeID string) (*ScreenSectionsResponse, error) {
	endpoint := fmt.Sprintf("/rest/v1/places/%s/screen-sections", escapePathSegment(placeID))
	resp, err := c.Get(ctx, endpoint, reqOpts(creds, placeID, false))
	if err != nil {
		return nil, err
	}
	return ParseScreenSections(resp.Body)
}

// ParseScreenSections decodes the JSON envelope of /rest/v1/places/{p}/screen-sections.
func ParseScreenSections(body []byte) (*ScreenSectionsResponse, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("{}")) {
		return &ScreenSectionsResponse{Sections: []ScreenSection{}}, nil
	}
	if trimmed[0] != '{' {
		return nil, errors.New("screen-sections response must be a JSON object")
	}

	var env map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return nil, err
	}
	rawSections, ok := env["sections"]
	if !ok {
		return &ScreenSectionsResponse{Sections: []ScreenSection{}}, nil
	}
	secTrimmed := bytes.TrimSpace(rawSections)
	if len(secTrimmed) == 0 || secTrimmed[0] != '[' {
		return nil, errors.New("screen-sections field 'sections' is not a JSON array")
	}

	var rawItems []json.RawMessage
	if err := json.Unmarshal(secTrimmed, &rawItems); err != nil {
		return nil, err
	}

	sections := make([]ScreenSection, 0, len(rawItems))
	for _, raw := range rawItems {
		it := bytes.TrimSpace(raw)
		if len(it) == 0 || it[0] != '{' {
			continue
		}
		var sec ScreenSection
		if err := json.Unmarshal(it, &sec); err != nil {
			continue
		}
		if sec.Type == SectionTypeAccessControlCamera {
			neighbors := make([]NeighborCamera, 0, len(sec.Entities))
			for _, entRaw := range sec.Entities {
				et := bytes.TrimSpace(entRaw)
				if len(et) == 0 || et[0] != '{' {
					continue
				}
				var nc NeighborCamera
				if err := json.Unmarshal(et, &nc); err == nil {
					neighbors = append(neighbors, nc)
				}
			}
			sec.NeighborCameras = neighbors
		}
		sections = append(sections, sec)
	}
	return &ScreenSectionsResponse{Sections: sections}, nil
}

// QueryScreenSettings fetches user visibility preferences via
// GET /api/mh-customer/mobile/v1/customers/places/{placeID}/settings/screens.
func (c *Client) QueryScreenSettings(ctx context.Context, creds Credentials, placeID string) (*ScreenSettings, error) {
	endpoint := fmt.Sprintf(
		"/api/mh-customer/mobile/v1/customers/places/%s/settings/screens",
		escapePathSegment(placeID),
	)
	resp, err := c.Get(ctx, endpoint, reqOpts(creds, placeID, false))
	if err != nil {
		return nil, err
	}
	return ParseScreenSettings(resp.Body)
}

// ParseScreenSettings parses /settings/screens JSON into ScreenSettings with
// extracted HiddenSets for ACCESS_CONTROLS, PUBLIC_CAMERAS, and NEIGHBORING_ENTRANCE.
// Empty object {} yields empty HiddenSets with Usable=true.
func ParseScreenSettings(body []byte) (*ScreenSettings, error) {
	hidden := ScreenHiddenSets{
		AccessControls:       make(map[string]struct{}),
		PublicCameras:        make(map[string]struct{}),
		NeighboringEntrances: make(map[string]struct{}),
		Usable:               true,
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return &ScreenSettings{HiddenSets: hidden}, nil
	}

	var root any
	if err := json.Unmarshal(trimmed, &root); err != nil {
		return nil, err
	}
	rootMap, ok := root.(map[string]any)
	if !ok {
		hidden.Usable = false
		return &ScreenSettings{HiddenSets: hidden}, nil
	}
	if len(rootMap) == 0 {
		// Empty {} means user has not configured visibility; everything is visible.
		return &ScreenSettings{HiddenSets: hidden}, nil
	}

	rawScreensVal, exists := rootMap["screens"]
	if !exists {
		hidden.Usable = false
		return &ScreenSettings{HiddenSets: hidden}, nil
	}
	rawScreens, ok := rawScreensVal.([]any)
	if !ok {
		hidden.Usable = false
		return &ScreenSettings{HiddenSets: hidden}, nil
	}

	screens := make([]ScreenConfig, 0, len(rawScreens))
	for _, entry := range rawScreens {
		screenMap, ok := entry.(map[string]any)
		if !ok {
			hidden.Usable = false
			continue
		}
		stype, ok := screenMap["type"].(string)
		if !ok || stype == "" {
			hidden.Usable = false
			continue
		}

		cfg := ScreenConfig{Type: stype}
		if entList, ok := screenMap["entities"].([]any); ok {
			for _, item := range entList {
				if se, valid := parseScreenEntity(item); valid {
					cfg.Entities = append(cfg.Entities, se)
				}
			}
		}

		rawHiddenVal, hasHidden := screenMap["hidden"]
		if hasHidden {
			hiddenList, isList := rawHiddenVal.([]any)
			if !isList {
				if stype == ScreenTypeAccessControls || stype == ScreenTypePublicCameras || stype == ScreenTypeNeighborCameras {
					hidden.Usable = false
				}
			} else {
				for _, item := range hiddenList {
					itemMap, isObj := item.(map[string]any)
					if !isObj {
						if stype == ScreenTypeAccessControls || stype == ScreenTypePublicCameras {
							hidden.Usable = false
						}
						continue
					}
					itemType, _ := itemMap["type"].(string)

					if itemType == ScreenItemTypeNeighboringEntrance {
						idStr, valid := extractScreenItemID(itemMap)
						if !valid {
							hidden.Usable = false
						} else {
							hidden.NeighboringEntrances[idStr] = struct{}{}
							cfg.Hidden = append(cfg.Hidden, ScreenEntity{ID: idStr, Type: itemType})
						}
						// Neighbor IDs live in a separate namespace; never add them
						// to ACCESS_CONTROLS or PUBLIC_CAMERAS hidden sets.
						continue
					}

					if stype == ScreenTypeAccessControls || stype == ScreenTypePublicCameras {
						idStr, valid := extractScreenItemID(itemMap)
						if !valid {
							hidden.Usable = false
							continue
						}
						cfg.Hidden = append(cfg.Hidden, ScreenEntity{ID: idStr, Type: itemType})
						if stype == ScreenTypeAccessControls {
							hidden.AccessControls[idStr] = struct{}{}
						} else {
							hidden.PublicCameras[idStr] = struct{}{}
						}
					}
				}
			}
		}

		screens = append(screens, cfg)
	}

	return &ScreenSettings{
		Screens:    screens,
		HiddenSets: hidden,
	}, nil
}

func parseScreenEntity(raw any) (ScreenEntity, bool) {
	m, ok := raw.(map[string]any)
	if !ok {
		return ScreenEntity{}, false
	}
	id, valid := extractScreenItemID(m)
	if !valid {
		return ScreenEntity{}, false
	}
	t, _ := m["type"].(string)
	var order *int
	if ov, ok := m["order"].(float64); ok && ov == float64(int(ov)) {
		i := int(ov)
		order = &i
	}
	return ScreenEntity{ID: id, Type: t, Order: order}, true
}

func extractScreenItemID(m map[string]any) (string, bool) {
	rawID, exists := m["id"]
	if !exists || rawID == nil {
		return "", false
	}
	switch v := rawID.(type) {
	case string:
		if v == "" {
			return "", false
		}
		return v, true
	case float64:
		if v != float64(int64(v)) {
			return "", false
		}
		return strconv.FormatInt(int64(v), 10), true
	default:
		// bool, object, array are invalid IDs
		return "", false
	}
}

// AggregatePlaceCameras combines cameras from all 4 sources for a place:
//  1. Intercom (entrance-level ExternalCameraID preferred; AC-level fallback ONLY when Entrances is empty)
//  2. Place cameras (/rest/v1/places/{p}/cameras)
//  3. Public cameras (/rest/v2/places/{p}/public/cameras)
//  4. Neighbor entrance cameras (screen-sections ACCESS_CONTROL_CAMERA with non-empty ExternalCameraID,
//     AllowVideo == true, ServiceActivated == true, keeping NeighborAccessControlID separate from AccessControlID)
//
// Cameras are annotated with Hidden from ScreenSettings and deduplicated by camera ID
// using priority rank intercom (0) < place (1) < public (2) < neighbor (3).
func AggregatePlaceCameras(
	placeID string,
	accessControls []AccessControl,
	placeCameras []PlaceCamera,
	publicCameras []PlaceCamera,
	sections *ScreenSectionsResponse,
	screens *ScreenSettings,
) []AggregatedCamera {
	var hiddenEntrances, hiddenPublic, hiddenNeighbors map[string]struct{}
	if screens != nil {
		hiddenEntrances = screens.HiddenSets.AccessControls
		hiddenPublic = screens.HiddenSets.PublicCameras
		hiddenNeighbors = screens.HiddenSets.NeighboringEntrances
	}

	var cameras []AggregatedCamera

	// 1. Intercom cameras from access controls.
	for _, ac := range accessControls {
		if ac.hadMalformedEntrances {
			continue
		}
		acID := ac.ID
		if len(ac.Entrances) > 0 {
			for _, ent := range ac.Entrances {
				if ent.ExternalCameraID == "" {
					continue
				}
				entID := ent.ID
				tz := ent.TimeZone
				if tz == 0 {
					tz = ac.TimeZone
				}
				quota := ent.Quota
				if quota == nil {
					quota = ac.Quota
				}
				_, isHidden := hiddenEntrances[strconv.FormatInt(entID, 10)]
				cameras = append(cameras, AggregatedCamera{
					ID:                     ent.ExternalCameraID,
					Name:                   ent.Name,
					PlaceID:                placeID,
					Source:                 CameraSourceIntercom,
					AccessControlID:        &acID,
					EntranceID:             &entID,
					Hidden:                 isHidden,
					Archive:                ent.VideoDownloadAvailable,
					PreviewAvailable:       ent.PreviewAvailable,
					VideoDownloadAvailable: ent.VideoDownloadAvailable,
					RecordType:             ac.RecordType,
					TimeZone:               tz,
					Quota:                  copyIntPtr(quota),
				})
			}
		} else if ac.ExternalCameraID != "" {
			cameras = append(cameras, AggregatedCamera{
				ID:                     ac.ExternalCameraID,
				Name:                   ac.Name,
				PlaceID:                placeID,
				Source:                 CameraSourceIntercom,
				AccessControlID:        &acID,
				Hidden:                 false,
				Archive:                ac.VideoDownloadAvailable,
				PreviewAvailable:       ac.PreviewAvailable,
				VideoDownloadAvailable: ac.VideoDownloadAvailable,
				RecordType:             ac.RecordType,
				TimeZone:               ac.TimeZone,
				Quota:                  copyIntPtr(ac.Quota),
			})
		}
	}

	// 2. Place cameras.
	for _, cam := range placeCameras {
		cid := cam.EffectiveID()
		if cid == "" {
			continue
		}
		cameras = append(cameras, AggregatedCamera{
			ID:                     cid,
			Name:                   cam.Name,
			PlaceID:                placeID,
			Source:                 CameraSourcePlace,
			Hidden:                 false,
			Archive:                cam.VideoDownloadAvailable,
			PreviewAvailable:       cam.PreviewAvailable,
			VideoDownloadAvailable: cam.VideoDownloadAvailable,
			RecordType:             cam.RecordType,
			TimeZone:               cam.TimeZone,
			Quota:                  copyIntPtr(cam.Quota),
		})
	}

	// 3. Public cameras.
	for _, cam := range publicCameras {
		cid := cam.EffectiveID()
		if cid == "" {
			continue
		}
		_, isHidden := hiddenPublic[cid]
		cameras = append(cameras, AggregatedCamera{
			ID:                     cid,
			Name:                   cam.Name,
			PlaceID:                placeID,
			Source:                 CameraSourcePublic,
			Hidden:                 isHidden,
			Archive:                cam.VideoDownloadAvailable,
			PreviewAvailable:       cam.PreviewAvailable,
			VideoDownloadAvailable: cam.VideoDownloadAvailable,
			RecordType:             cam.RecordType,
			TimeZone:               cam.TimeZone,
			Quota:                  copyIntPtr(cam.Quota),
		})
	}

	// 4. Neighbor entrance cameras.
	if sections != nil {
		for _, sec := range sections.Sections {
			if sec.Type != SectionTypeAccessControlCamera {
				continue
			}
			for _, nc := range sec.NeighborCameras {
				if nc.ExternalCameraID == "" || !nc.AllowVideo || !nc.ServiceActivated {
					continue
				}
				var neighborACID *int64
				isHidden := false
				if nc.AccessControlID != nil {
					v := *nc.AccessControlID
					neighborACID = &v
					_, isHidden = hiddenNeighbors[strconv.FormatInt(v, 10)]
				}
				cameras = append(cameras, AggregatedCamera{
					ID:                      nc.ExternalCameraID,
					Name:                    nc.Name,
					PlaceID:                 placeID,
					Source:                  CameraSourceNeighbor,
					NeighborAccessControlID: neighborACID,
					Hidden:                  isHidden,
					Archive:                 nc.VideoDownloadAvailable,
					PreviewAvailable:        nc.PreviewAvailable,
					VideoDownloadAvailable:  nc.VideoDownloadAvailable,
					RecordType:              nc.RecordType,
					TimeZone:                nc.TimeZone,
					Quota:                   copyIntPtr(nc.Quota),
				})
			}
		}
	}

	return DedupeCameras(cameras)
}

// DedupeCameras keeps one camera per ID in the order of first appearance,
// letting the camera with the lowest CameraSourceRank win regardless of input order.
func DedupeCameras(cameras []AggregatedCamera) []AggregatedCamera {
	if len(cameras) == 0 {
		return []AggregatedCamera{}
	}
	order := make([]string, 0, len(cameras))
	best := make(map[string]AggregatedCamera, len(cameras))
	for _, cam := range cameras {
		if cam.ID == "" {
			continue
		}
		existing, ok := best[cam.ID]
		if !ok {
			order = append(order, cam.ID)
			best[cam.ID] = cam
			continue
		}
		if CameraSourceRank(cam.Source) < CameraSourceRank(existing.Source) {
			best[cam.ID] = cam
		}
	}
	out := make([]AggregatedCamera, 0, len(order))
	for _, id := range order {
		out = append(out, best[id])
	}
	return out
}

func copyIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
