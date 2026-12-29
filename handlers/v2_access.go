package handlers

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/ad/domru/proptech"
)

func (h *Handler) v2TemporalCodeHandler(w http.ResponseWriter, r *http.Request) {
	acID := strings.TrimSpace(r.PathValue("acID"))
	if acID == "" || strings.Contains(acID, ",") {
		writeJSONError(w, http.StatusBadRequest, "single acID is required")
		return
	}
	q := r.URL.Query()
	placeID := firstNonEmpty(q.Get("placeID"), q.Get("place_id"), h.placeForAccessControl(acID))

	acc, err := h.resolveV2Account(r, placeID, "", acID)
	if err != nil {
		writeProptechError(w, err)
		return
	}

	code, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) (*proptech.TemporalCode, error) {
		return h.ProptechClient().QueryTemporalCode(r.Context(), creds, placeID, acID)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSONPayload(w, http.StatusOK, code)
}

func (h *Handler) v2CreateInviteHandler(w http.ResponseWriter, r *http.Request) {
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

	invite, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) (*proptech.HomeInvite, error) {
		return h.ProptechClient().CreateHomeInvite(r.Context(), creds, placeID)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSONPayload(w, http.StatusOK, invite)
}

func (h *Handler) v2TempPassesMetaHandler(w http.ResponseWriter, r *http.Request) {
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

	ttls, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) ([]int, error) {
		return h.ProptechClient().QueryTempAccessTTLs(r.Context(), creds, placeID)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}

	controls, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) ([]proptech.TempAccessControl, error) {
		return h.ProptechClient().QueryTempAccessControls(r.Context(), creds, placeID)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}

	writeJSONPayload(w, http.StatusOK, map[string]any{
		"ttls":            ttls,
		"access_controls": controls,
	})
}

func (h *Handler) v2ListTempPassesHandler(w http.ResponseWriter, r *http.Request) {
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

	passes, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) ([]proptech.TempPass, error) {
		return h.ProptechClient().QueryTempPasses(r.Context(), creds, placeID)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}

	// Security requirement (R4.8): strip sharedLinkMessage from list responses.
	redacted := make([]proptech.TempPass, 0, len(passes))
	for _, p := range passes {
		redacted = append(redacted, p.Redacted())
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSONPayload(w, http.StatusOK, map[string]any{
		"data": redacted,
	})
}

func (h *Handler) v2CreateTempPassHandler(w http.ResponseWriter, r *http.Request) {
	placeID := strings.TrimSpace(r.PathValue("placeID"))
	if placeID == "" {
		writeJSONError(w, http.StatusBadRequest, "placeID is required")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxV2RequestBytes)
	var req struct {
		TTL                   int     `json:"ttl"`
		AccessControlIDs      []int64 `json:"access_control_ids"`
		AccessControlIDsCamel []int64 `json:"accessControlIds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_json")
		return
	}
	if req.TTL <= 0 {
		writeJSONError(w, http.StatusBadRequest, "ttl must be positive")
		return
	}

	requestedIDs := req.AccessControlIDs
	if len(requestedIDs) == 0 && len(req.AccessControlIDsCamel) > 0 {
		requestedIDs = req.AccessControlIDsCamel
	}

	acc, err := h.resolveV2Account(r, placeID, "", "")
	if err != nil {
		writeProptechError(w, err)
		return
	}

	// Validate TTL and accessControlIds against server metadata before minting.
	allowedTTLs, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) ([]int, error) {
		return h.ProptechClient().QueryTempAccessTTLs(r.Context(), creds, placeID)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}

	ttlValid := false
	for _, t := range allowedTTLs {
		if t == req.TTL {
			ttlValid = true
			break
		}
	}
	if !ttlValid {
		writeJSONPayload(w, http.StatusBadRequest, map[string]any{
			"error":        "invalid_ttl",
			"allowed_ttls": allowedTTLs,
		})
		return
	}

	controls, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) ([]proptech.TempAccessControl, error) {
		return h.ProptechClient().QueryTempAccessControls(r.Context(), creds, placeID)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}

	eligibleSet := make(map[int64]struct{}, len(controls))
	allEligible := make([]int64, 0, len(controls))
	for _, c := range controls {
		if c.ID > 0 {
			eligibleSet[c.ID] = struct{}{}
			allEligible = append(allEligible, c.ID)
		}
	}

	var targetIDs []int64
	if len(requestedIDs) == 0 {
		targetIDs = allEligible
	} else {
		seen := make(map[int64]struct{}, len(requestedIDs))
		for _, id := range requestedIDs {
			if _, ok := eligibleSet[id]; !ok {
				writeJSONError(w, http.StatusBadRequest, "invalid_access_control_id")
				return
			}
			if _, dup := seen[id]; !dup {
				seen[id] = struct{}{}
				targetIDs = append(targetIDs, id)
			}
		}
	}
	if len(targetIDs) == 0 {
		writeJSONError(w, http.StatusBadRequest, "no_eligible_access_controls")
		return
	}

	created, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) (*proptech.TempPass, error) {
		return h.ProptechClient().CreateTempPass(r.Context(), creds, placeID, req.TTL, targetIDs)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSONPayload(w, http.StatusCreated, created)
}

func (h *Handler) v2DeleteTempPassHandler(w http.ResponseWriter, r *http.Request) {
	placeID := strings.TrimSpace(r.PathValue("placeID"))
	passIDStr := strings.TrimSpace(r.PathValue("passID"))
	if placeID == "" || passIDStr == "" {
		writeJSONError(w, http.StatusBadRequest, "placeID and passID are required")
		return
	}
	passID, err := strconv.ParseInt(passIDStr, 10, 64)
	if err != nil || passID <= 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid passID")
		return
	}

	acc, err := h.resolveV2Account(r, placeID, "", "")
	if err != nil {
		writeProptechError(w, err)
		return
	}

	_, err = withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) (struct{}, error) {
		return struct{}{}, h.ProptechClient().DeleteTempPass(r.Context(), creds, placeID, passID)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}

	// Confirm revocation by re-reading the active pass list (R4.8 / services.py).
	remaining, err := withProptechRefresh(r.Context(), h, acc, func(creds proptech.Credentials) ([]proptech.TempPass, error) {
		return h.ProptechClient().QueryTempPasses(r.Context(), creds, placeID)
	})
	if err != nil {
		writeProptechError(w, err)
		return
	}
	for _, p := range remaining {
		if p.ID == passID {
			writeJSONError(w, http.StatusBadGateway, "temp_pass_revoke_unconfirmed")
			return
		}
	}

	writeJSONPayload(w, http.StatusOK, map[string]any{
		"status": "revoked",
		"id":     passID,
	})
}
