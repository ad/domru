package handlers

import (
	"bytes"
	"encoding/json"
	"image/jpeg"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ad/domru/config"
	"github.com/ad/domru/go2rtc"
	"github.com/ad/domru/proptech"
	"github.com/fogleman/gg"
	"github.com/golang/freetype/truetype"
	"golang.org/x/image/font/gofont/goregular"
)

type v2PlaceItem struct {
	proptech.SubscriberPlace
	AccountID   string `json:"account_id,omitempty"`
	AccountName string `json:"account_name,omitempty"`
}

type v2CameraItem struct {
	proptech.AggregatedCamera
	AccountID    string `json:"account_id,omitempty"`
	AccountName  string `json:"account_name,omitempty"`
	Go2RTCStream string `json:"go2rtc_stream,omitempty"`
	RTSPURL      string `json:"rtsp_url,omitempty"`
}

func (h *Handler) v2PlacesHandler(w http.ResponseWriter, r *http.Request) {
	placeFilter := strings.TrimSpace(r.URL.Query().Get("placeID"))

	if wantsAllAccounts(r) {
		accounts := h.Store.Enabled()
		perAccount := make([][]v2PlaceItem, len(accounts))
		errs := make([]error, len(accounts))

		var wg sync.WaitGroup
		for i, acc := range accounts {
			wg.Add(1)
			go func(idx int, a config.Account) {
				defer wg.Done()
				places, err := withProptechRefresh(r.Context(), h, a, func(creds proptech.Credentials) ([]proptech.SubscriberPlace, error) {
					return h.ProptechClient().QueryPlaces(r.Context(), creds, placeFilter)
				})
				if err != nil {
					errs[idx] = err
					return
				}
				if placeFilter == "" {
					h.recordV2Places(a.ID, places)
				}
				items := make([]v2PlaceItem, 0, len(places))
				for _, p := range places {
					items = append(items, v2PlaceItem{
						SubscriberPlace: p,
						AccountID:       a.ID,
						AccountName:     a.Name,
					})
				}
				perAccount[idx] = items
			}(i, acc)
		}
		wg.Wait()

		out := make([]v2PlaceItem, 0)
		var firstErr error
		for i := range accounts {
			if errs[i] != nil && firstErr == nil {
				firstErr = errs[i]
			}
			out = append(out, perAccount[i]...)
		}
		if len(out) == 0 && firstErr != nil {
			writeProptechError(w, firstErr)
			return
		}
		writeJSONPayload(w, http.StatusOK, map[string]any{"data": out})
		return
	}

	acc, err := h.resolveV2Account(r, placeFilter, "", "")
	if err != nil {
		writeProptechError(w, err)
		return
	}
	places, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) ([]proptech.SubscriberPlace, error) {
		return h.ProptechClient().QueryPlaces(r.Context(), creds, placeFilter)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}
	if placeFilter == "" {
		h.recordV2Places(acc.ID, places)
	}
	items := make([]v2PlaceItem, 0, len(places))
	for _, p := range places {
		items = append(items, v2PlaceItem{
			SubscriberPlace: p,
			AccountID:       acc.ID,
			AccountName:     acc.Name,
		})
	}
	writeJSONPayload(w, http.StatusOK, map[string]any{"data": items})
}

func (h *Handler) v2PlaceFinancesHandler(w http.ResponseWriter, r *http.Request) {
	placeID := strings.TrimSpace(r.PathValue("placeID"))
	if placeID == "" {
		writeJSONError(w, http.StatusBadRequest, "placeID is required")
		return
	}

	acc, err := h.resolveV2Account(r, placeID, "", "")
	if err != nil {
		writeProptechError(w, err)
		return
	}

	balance, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) (*proptech.BalanceInfo, error) {
		return h.ProptechClient().QueryBalance(r.Context(), creds, placeID)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}
	writeJSONPayload(w, http.StatusOK, map[string]any{"data": balance})
}

func (h *Handler) v2PlaceAccessControlsHandler(w http.ResponseWriter, r *http.Request) {
	placeID := strings.TrimSpace(r.PathValue("placeID"))
	if placeID == "" {
		writeJSONError(w, http.StatusBadRequest, "placeID is required")
		return
	}

	acc, err := h.resolveV2Account(r, placeID, "", "")
	if err != nil {
		writeProptechError(w, err)
		return
	}

	controls, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) ([]proptech.AccessControl, error) {
		return h.ProptechClient().QueryAccessControls(r.Context(), creds, placeID)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}
	h.recordV2AccessControls(acc.ID, placeID, controls)
	writeJSONPayload(w, http.StatusOK, map[string]any{"data": controls})
}

func (h *Handler) enrichV2Cameras(acc config.Account, cams []proptech.AggregatedCamera) []v2CameraItem {
	var g2Client *go2rtc.Client
	if h.isGo2RTCEnabled() {
		g2Client = h.StreamManager().Client()
	}

	out := make([]v2CameraItem, 0, len(cams))
	for _, cam := range cams {
		item := v2CameraItem{
			AggregatedCamera: cam,
			AccountID:        acc.ID,
			AccountName:      acc.Name,
		}
		if g2Client != nil && cam.ID != "" {
			sname := go2rtc.StreamName(cam.ID)
			item.Go2RTCStream = sname
			item.RTSPURL = g2Client.SanitizedRTSPURL(sname)
		}
		out = append(out, item)
	}
	return out
}

func (h *Handler) v2PlaceCamerasHandler(w http.ResponseWriter, r *http.Request) {
	placeID := strings.TrimSpace(r.PathValue("placeID"))
	if placeID == "" {
		writeJSONError(w, http.StatusBadRequest, "placeID is required")
		return
	}

	acc, err := h.resolveV2Account(r, placeID, "", "")
	if err != nil {
		writeProptechError(w, err)
		return
	}

	cams, err := h.discoverPlaceCameras(r.Context(), acc, placeID)
	if err != nil {
		writeProptechError(w, err)
		return
	}
	writeJSONPayload(w, http.StatusOK, map[string]any{"data": h.enrichV2Cameras(acc, cams)})
}

func (h *Handler) v2CamerasHandler(w http.ResponseWriter, r *http.Request) {
	var targetAccounts []config.Account
	if wantsAllAccounts(r) {
		targetAccounts = h.Store.Enabled()
	} else {
		acc, err := h.resolveV2Account(r, "", "", "")
		if err != nil {
			writeProptechError(w, err)
			return
		}
		targetAccounts = []config.Account{acc}
	}

	perAccount := make([][]v2CameraItem, len(targetAccounts))
	errs := make([]error, len(targetAccounts))

	var wg sync.WaitGroup
	for i, acc := range targetAccounts {
		wg.Add(1)
		go func(idx int, a config.Account) {
			defer wg.Done()
			places, err := withProptechRefresh(r.Context(), h, a, func(creds proptech.Credentials) ([]proptech.SubscriberPlace, error) {
				return h.ProptechClient().QueryPlaces(r.Context(), creds, "")
			})
			if err != nil {
				errs[idx] = err
				return
			}
			h.recordV2Places(a.ID, places)

			var combined []proptech.AggregatedCamera
			var placeFirstErr error
			for _, sp := range places {
				if sp.Place == nil || sp.Place.ID <= 0 {
					continue
				}
				pid := strconv.FormatInt(sp.Place.ID, 10)
				cams, err := h.discoverPlaceCameras(r.Context(), a, pid)
				if err != nil {
					if placeFirstErr == nil {
						placeFirstErr = err
					}
					continue
				}
				combined = append(combined, cams...)
			}
			if len(combined) == 0 && placeFirstErr != nil {
				errs[idx] = placeFirstErr
				return
			}
			deduped := proptech.DedupeCameras(combined)
			perAccount[idx] = h.enrichV2Cameras(a, deduped)
		}(i, acc)
	}
	wg.Wait()

	out := make([]v2CameraItem, 0)
	var firstErr error
	for i := range targetAccounts {
		if errs[i] != nil && firstErr == nil {
			firstErr = errs[i]
		}
		out = append(out, perAccount[i]...)
	}
	if len(out) == 0 && firstErr != nil {
		writeProptechError(w, firstErr)
		return
	}
	writeJSONPayload(w, http.StatusOK, map[string]any{"data": out})
}

func (h *Handler) v2DoorHandler(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	placeID := firstNonEmpty(q.Get("placeID"), q.Get("place_id"))
	acID := firstNonEmpty(q.Get("accessControlID"), q.Get("access_control_id"))
	entranceID := firstNonEmpty(q.Get("entranceID"), q.Get("entrance_id"), q.Get("entranceId"))

	if r.Method == http.MethodPost && r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, maxV2RequestBytes)
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_request_body")
			return
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 {
			var body struct {
				PlaceID         json.RawMessage `json:"place_id"`
				PlaceIDCamel    json.RawMessage `json:"placeID"`
				ACID            json.RawMessage `json:"access_control_id"`
				ACIDCamel       json.RawMessage `json:"accessControlID"`
				EntranceID      json.RawMessage `json:"entrance_id"`
				EntranceIDCamel json.RawMessage `json:"entranceID"`
			}
			if err := json.Unmarshal(trimmed, &body); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid_json")
				return
			}
			if placeID == "" {
				placeID = firstNonEmpty(jsonScalarString(body.PlaceID), jsonScalarString(body.PlaceIDCamel))
			}
			if acID == "" {
				acID = firstNonEmpty(jsonScalarString(body.ACID), jsonScalarString(body.ACIDCamel))
			}
			if entranceID == "" {
				entranceID = firstNonEmpty(jsonScalarString(body.EntranceID), jsonScalarString(body.EntranceIDCamel))
			}
		}
	}

	if placeID == "" || acID == "" {
		writeJSONError(w, http.StatusBadRequest, "placeID and accessControlID are required")
		return
	}

	acc, err := h.resolveV2Account(r, placeID, "", acID)
	if err != nil {
		writeProptechError(w, err)
		return
	}

	_, err = withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) (struct{}, error) {
		return struct{}{}, h.ProptechClient().OpenDoor(r.Context(), creds, placeID, acID, entranceID)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}

	// Notify SIP CallController so any ringing/active call on this panel hangs up immediately.
	h.v2.mu.Lock()
	cc := h.v2.callController
	h.v2.mu.Unlock()
	if cc != nil {
		cc.OnDoorOpened(r.Context(), acc.ID, acID)
	}

	resp := map[string]any{
		"status":            "ok",
		"account_id":        acc.ID,
		"place_id":          placeID,
		"access_control_id": acID,
	}
	if entranceID != "" {
		resp["entrance_id"] = entranceID
	}
	writeJSONPayload(w, http.StatusOK, resp)
}

func (h *Handler) v2CameraSnapshotHandler(w http.ResponseWriter, r *http.Request) {
	cameraID := strings.TrimSpace(r.PathValue("cameraID"))
	if cameraID == "" {
		writeJSONError(w, http.StatusBadRequest, "cameraID is required")
		return
	}
	q := r.URL.Query()
	placeID := firstNonEmpty(q.Get("placeID"), q.Get("place_id"), h.placeForCamera(cameraID))
	width, _ := strconv.Atoi(q.Get("width"))
	height, _ := strconv.Atoi(q.Get("height"))
	placeholder := q.Get("placeholder") == "1" || strings.EqualFold(q.Get("placeholder"), "true")

	acc, err := h.resolveV2Account(r, placeID, cameraID, "")
	if err != nil {
		writeSnapshotFailure(w, err, placeholder)
		return
	}

	data, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) ([]byte, error) {
		return h.ProptechClient().QueryCameraSnapshot(r.Context(), creds, placeID, cameraID, width, height)
	})
	if err != nil {
		writeSnapshotFailure(w, err, placeholder)
		return
	}
	writeSnapshotBytes(w, data, placeholder)
}

func (h *Handler) v2AccessControlSnapshotHandler(w http.ResponseWriter, r *http.Request) {
	placeID := strings.TrimSpace(r.PathValue("placeID"))
	acID := strings.TrimSpace(r.PathValue("acID"))
	if placeID == "" || acID == "" {
		writeJSONError(w, http.StatusBadRequest, "placeID and acID are required")
		return
	}
	q := r.URL.Query()
	entranceID := firstNonEmpty(q.Get("entranceID"), q.Get("entranceId"), q.Get("entrance_id"))
	width, _ := strconv.Atoi(q.Get("width"))
	height, _ := strconv.Atoi(q.Get("height"))
	placeholder := q.Get("placeholder") == "1" || strings.EqualFold(q.Get("placeholder"), "true")

	acc, err := h.resolveV2Account(r, placeID, "", acID)
	if err != nil {
		writeSnapshotFailure(w, err, placeholder)
		return
	}

	data, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) ([]byte, error) {
		return h.ProptechClient().QueryAccessControlSnapshot(r.Context(), creds, placeID, acID, entranceID, width, height)
	})
	if err != nil {
		writeSnapshotFailure(w, err, placeholder)
		return
	}
	writeSnapshotBytes(w, data, placeholder)
}

func writeSnapshotBytes(w http.ResponseWriter, data []byte, placeholder bool) {
	// Detect Forpost JSON error payloads accidentally returned on HTTP 200.
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var errBody map[string]any
		if json.Unmarshal(trimmed, &errBody) == nil {
			opErr := &proptech.OperatorResponseError{
				Status:    http.StatusBadGateway,
				Method:    http.MethodGet,
				Endpoint:  "snapshot",
				ErrorBody: errBody,
			}
			writeSnapshotFailure(w, opErr, placeholder)
			return
		}
	}
	if len(data) == 0 {
		writeSnapshotFailure(w, errValidation("empty snapshot"), placeholder)
		return
	}

	ct := http.DetectContentType(data)
	if !strings.HasPrefix(ct, "image/") {
		writeSnapshotFailure(w, errValidation("unexpected snapshot content type: "+ct), placeholder)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func writeSnapshotFailure(w http.ResponseWriter, err error, placeholder bool) {
	if !placeholder {
		writeProptechError(w, err)
		return
	}
	img, encErr := renderSnapshotErrorJPEG("Snapshot unavailable")
	if encErr != nil {
		writeProptechError(w, err)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Content-Length", strconv.Itoa(len(img)))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(img)
}

func renderSnapshotErrorJPEG(msg string) ([]byte, error) {
	const width, height = 500, 281
	dc := gg.NewContext(width, height)
	if font, err := truetype.Parse(goregular.TTF); err == nil {
		dc.SetFontFace(truetype.NewFace(font, &truetype.Options{Size: 16}))
	}
	dc.SetHexColor("#000000")
	dc.DrawRectangle(0, 0, float64(width), float64(height))
	dc.Fill()
	dc.SetHexColor("#ffffff")
	dc.DrawStringWrapped(msg, float64(width/2), float64(height/2), 0.5, 0, float64(width/2), 1, gg.AlignCenter)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dc.Image(), &jpeg.Options{Quality: 75}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (h *Handler) v2GetDNDHandler(w http.ResponseWriter, r *http.Request) {
	placeID := strings.TrimSpace(r.PathValue("placeID"))
	if placeID == "" {
		writeJSONError(w, http.StatusBadRequest, "placeID is required")
		return
	}

	acc, err := h.resolveV2Account(r, placeID, "", "")
	if err != nil {
		writeProptechError(w, err)
		return
	}

	items, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) ([]proptech.DNDItem, error) {
		return h.ProptechClient().QueryDND(r.Context(), creds, placeID)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}
	writeJSONPayload(w, http.StatusOK, map[string]any{"do_not_disturb": items})
}

func (h *Handler) v2PostDNDHandler(w http.ResponseWriter, r *http.Request) {
	placeID := strings.TrimSpace(r.PathValue("placeID"))
	if placeID == "" {
		writeJSONError(w, http.StatusBadRequest, "placeID is required")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxV2RequestBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request_body")
		return
	}
	updates, err := parseDNDUpdates(raw)
	if err != nil || len(updates) == 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid_dnd_payload")
		return
	}

	acc, err := h.resolveV2Account(r, placeID, "", "")
	if err != nil {
		writeProptechError(w, err)
		return
	}

	// Serialize per-place DND read-merge-write to prevent concurrent toggles from
	// overwriting each other (matches switch.py PARALLEL_UPDATES = 1).
	lock := h.dndLockForPlace(acc.ID, placeID)
	lock.Lock()
	defer lock.Unlock()

	current, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) ([]proptech.DNDItem, error) {
		return h.ProptechClient().QueryDND(r.Context(), creds, placeID)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}

	merged := make([]proptech.DNDItem, len(current))
	matched := 0
	for i, item := range current {
		if nextStatus, ok := updates[item.Type]; ok {
			item.Status = nextStatus
			matched++
		}
		merged[i] = item
	}
	if matched == 0 {
		writeJSONError(w, http.StatusBadRequest, "unknown_dnd_type")
		return
	}

	_, err = withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) (struct{}, error) {
		return struct{}{}, h.ProptechClient().UpdateDND(r.Context(), creds, placeID, merged)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}

	writeJSONPayload(w, http.StatusOK, map[string]any{"do_not_disturb": merged})
}

func parseDNDUpdates(raw []byte) (map[string]bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errValidation("empty body")
	}

	type itemPatch struct {
		Type   string `json:"type"`
		Status *bool  `json:"status"`
	}

	updates := make(map[string]bool)
	if trimmed[0] == '[' {
		var list []itemPatch
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return nil, err
		}
		for _, it := range list {
			if it.Type != "" && it.Status != nil {
				updates[it.Type] = *it.Status
			}
		}
		return updates, nil
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return nil, errValidation("expected JSON object or array")
	}

	// Single item: {"type":"DO_NOT_DISTURB_ROOT","status":true}
	if rawType, hasType := obj["type"]; hasType {
		if rawStatus, hasStatus := obj["status"]; hasStatus {
			var t string
			var st bool
			if err := json.Unmarshal(rawType, &t); err == nil && t != "" {
				if err := json.Unmarshal(rawStatus, &st); err == nil {
					updates[t] = st
					return updates, nil
				}
			}
		}
	}

	// Wrapped array: {"items":[...]} or {"do_not_disturb":[...]}
	for _, key := range []string{"items", "do_not_disturb"} {
		if rawList, ok := obj[key]; ok {
			var list []itemPatch
			if err := json.Unmarshal(rawList, &list); err != nil {
				return nil, err
			}
			for _, it := range list {
				if it.Type != "" && it.Status != nil {
					updates[it.Type] = *it.Status
				}
			}
			return updates, nil
		}
	}

	// Direct map shorthand: {"DO_NOT_DISTURB_ROOT": true, "INTERCOM_CALLS": false}
	for k, v := range obj {
		var b bool
		if err := json.Unmarshal(v, &b); err == nil {
			updates[k] = b
		}
	}
	return updates, nil
}

func (h *Handler) v2EventsHandler(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page := 0
	if rawPage := strings.TrimSpace(q.Get("page")); rawPage != "" {
		p, err := strconv.Atoi(rawPage)
		if err != nil || p < 0 {
			writeJSONError(w, http.StatusBadRequest, "invalid page parameter")
			return
		}
		page = p
	}

	rawPlaceParams := append([]string(nil), q["placeID"]...)
	rawPlaceParams = append(rawPlaceParams, q["place_id"]...)
	var placeIDs []int
	firstPlaceStr := ""
	for _, param := range rawPlaceParams {
		for _, part := range strings.Split(param, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			pid, err := strconv.Atoi(trimmed)
			if err != nil || pid <= 0 {
				writeJSONError(w, http.StatusBadRequest, "invalid placeID parameter")
				return
			}
			if firstPlaceStr == "" {
				firstPlaceStr = trimmed
			}
			placeIDs = append(placeIDs, pid)
		}
	}

	acc, err := h.resolveV2Account(r, firstPlaceStr, "", "")
	if err != nil {
		writeProptechError(w, err)
		return
	}

	// If no placeID specified, resolve all places for the account.
	if len(placeIDs) == 0 {
		places, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) ([]proptech.SubscriberPlace, error) {
			return h.ProptechClient().QueryPlaces(r.Context(), creds, "")
		})
		if err != nil {
			writeProptechError(w, err)
			return
		}
		h.recordV2Places(acc.ID, places)
		for _, sp := range places {
			if sp.Place != nil && sp.Place.ID > 0 {
				placeIDs = append(placeIDs, int(sp.Place.ID))
			}
		}
		if len(placeIDs) == 0 {
			writeJSONPayload(w, http.StatusOK, &proptech.HistoryPage{
				Events: []proptech.HistoryEvent{},
				Number: page,
				Last:   true,
			})
			return
		}
	}

	historyPage, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) (*proptech.HistoryPage, error) {
		return h.ProptechClient().SearchEvents(r.Context(), creds, placeIDs, page)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}
	writeJSONPayload(w, http.StatusOK, historyPage)
}

func (h *Handler) v2CameraEventsHandler(w http.ResponseWriter, r *http.Request) {
	cameraID := strings.TrimSpace(r.PathValue("cameraID"))
	if cameraID == "" {
		writeJSONError(w, http.StatusBadRequest, "cameraID is required")
		return
	}
	q := r.URL.Query()
	placeID := firstNonEmpty(q.Get("placeID"), q.Get("place_id"), h.placeForCamera(cameraID))
	lowerDate := firstNonEmpty(q.Get("lowerDate"), q.Get("lower_date"))
	upperDate := firstNonEmpty(q.Get("upperDate"), q.Get("upper_date"))
	order := firstNonEmpty(q.Get("order"), q.Get("orderByTime"), "DESC")

	count := 100
	if rawCount := strings.TrimSpace(q.Get("count")); rawCount != "" {
		c, err := strconv.Atoi(rawCount)
		if err != nil || c <= 0 {
			writeJSONError(w, http.StatusBadRequest, "invalid count parameter")
			return
		}
		count = c
	}

	if lowerDate == "" && upperDate == "" {
		now := time.Now().UTC()
		upperDate = now.Format(time.RFC3339)
		lowerDate = now.Add(-24 * time.Hour).Format(time.RFC3339)
	}

	acc, err := h.resolveV2Account(r, placeID, cameraID, "")
	if err != nil {
		writeProptechError(w, err)
		return
	}

	events, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) ([]proptech.CameraHistoryEvent, error) {
		return h.ProptechClient().QueryCameraEvents(r.Context(), creds, placeID, cameraID, lowerDate, upperDate, count, order)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}
	writeJSONPayload(w, http.StatusOK, map[string]any{"data": events})
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func jsonScalarString(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return strings.TrimSpace(s)
		}
		return ""
	}
	var num json.Number
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&num); err == nil {
		return num.String()
	}
	return ""
}
