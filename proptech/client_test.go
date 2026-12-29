package proptech

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func sampleCreds() Credentials {
	b := BrandMyHome
	return Credentials{
		AccessToken:  "MHAT-super-secret-access-token",
		RefreshToken: "MHAT-super-secret-refresh-token",
		AccountID:    "acc-987654",
		OperatorID:   1,
		UUID:         "11111111-2222-3333-4444-555555555555",
		Brand:        &b,
		Device:       DeviceProfile{Manufacturer: "Google", Model: "Pixel 9"},
	}
}

func assertUAPlaceID(t *testing.T, ua, wantPlaceID string) {
	t.Helper()
	parts := strings.Split(ua, " | ")
	if len(parts) != 8 {
		t.Fatalf("unexpected User-Agent format (want 8 pipe segments): %q", ua)
	}
	if parts[7] != wantPlaceID {
		t.Fatalf("UA place_id = %q, want %q (full UA: %q)", parts[7], wantPlaceID, ua)
	}
}

func TestQueryPlacesAndBalance(t *testing.T) {
	creds := sampleCreds()
	var gotPaths []string
	var gotUAPlaces []string

	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPaths = append(gotPaths, r.URL.RequestURI())
		parts := strings.Split(r.Header.Get("User-Agent"), " | ")
		gotUAPlaces = append(gotUAPlaces, parts[len(parts)-1])

		if r.Header.Get("Authorization") != "Bearer "+creds.AccessToken {
			t.Errorf("missing Bearer header on %s", r.URL.Path)
		}

		switch r.URL.Path {
		case "/rest/v3/subscriber-places":
			if r.URL.Query().Get("placeId") == "42" {
				_, _ = w.Write([]byte(`{
					"data": [
						{"id": 10, "subscriberType": "owner", "place": {"id": 42, "operatorId": 1}, "subscriber": {"id": 1001, "name": "Owner", "accountId": "acc-987654", "nickName": "Home"}},
						{"id": 11, "subscriberType": "guest", "place": {"id": 42, "operatorId": 1}, "subscriber": {"id": "1002", "name": "Guest", "accountId": null}}
					]
				}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"data": [
					{
						"id": 10,
						"subscriberType": "owner",
						"subscriberState": "out",
						"provider": "NTK",
						"blocked": false,
						"guardCallOut": {"active": true, "phoneNumber": "+7000"},
						"payment": {"useLink": true},
						"place": {
							"id": 42,
							"operatorId": 1,
							"address": {
								"city": "Novosibirsk",
								"street": "Lenina",
								"house": "1",
								"apartment": "12",
								"visibleAddress": "Lenina 1, apt 12"
							},
							"location": {"longitude": 82.92, "latitude": 55.03},
							"autoArmingState": true,
							"autoArmingRadius": 150
						},
						"subscriber": {"id": 1001, "name": "Owner", "accountId": "acc-987654"}
					}
				]
			}`))
		case "/api/mh-payment/mobile/v1/finance":
			pid := r.URL.Query().Get("placeId")
			if pid == "42" {
				// Nullable amountSum = null (observed in 9.11.0+)
				_, _ = w.Write([]byte(`{
					"data": {
						"balance": 1234.5,
						"blockType": "NOT_BLOCKED",
						"amountSum": null,
						"targetDate": "2026-01-31T00:00:00Z",
						"paymentLink": "https://2090000.ru/oplata/",
						"daysToBlock": null,
						"daysToWarning": null,
						"company": null,
						"blocked": false
					}
				}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"data": {
					"balance": -50.25,
					"blockType": "SOFT_BLOCK",
					"amountSum": 500.1,
					"daysToBlock": 3,
					"blocked": true
				}
			}`))
		default:
			http.NotFound(w, r)
		}
	}))

	ctx := context.Background()

	places, err := client.QueryPlaces(ctx, creds, "")
	if err != nil {
		t.Fatalf("QueryPlaces() error = %v", err)
	}
	if len(places) != 1 || places[0].Place.ID != 42 || places[0].Place.Address.VisibleAddress != "Lenina 1, apt 12" {
		t.Fatalf("unexpected places: %+v", places)
	}
	if places[0].GuardCallOut == nil || !places[0].GuardCallOut.Active || places[0].Payment == nil || !places[0].Payment.UseLink {
		t.Fatalf("expected extended v3 fields parsed: %+v", places[0])
	}

	residents, err := client.QueryPlaces(ctx, creds, "42")
	if err != nil {
		t.Fatalf("QueryPlaces(42) error = %v", err)
	}
	if len(residents) != 2 || residents[1].Subscriber.ID != "1002" || residents[1].Subscriber.AccountID != "" {
		t.Fatalf("unexpected residents: %+v", residents)
	}

	balNull, err := client.QueryBalance(ctx, creds, "42")
	if err != nil {
		t.Fatalf("QueryBalance(42) error = %v", err)
	}
	if balNull == nil || balNull.Balance == nil || *balNull.Balance != 1234.5 || balNull.AmountSum != nil || balNull.Blocked {
		t.Fatalf("unexpected nullable balance: %+v", balNull)
	}

	balNum, err := client.QueryBalance(ctx, creds, "99")
	if err != nil {
		t.Fatalf("QueryBalance(99) error = %v", err)
	}
	if balNum == nil || balNum.AmountSum == nil || *balNum.AmountSum != 500.1 || balNum.DaysToBlock == nil || *balNum.DaysToBlock != 3 || !balNum.Blocked {
		t.Fatalf("unexpected numeric balance: %+v", balNum)
	}

	wantPaths := []string{
		"/rest/v3/subscriber-places",
		"/rest/v3/subscriber-places?placeId=42",
		"/api/mh-payment/mobile/v1/finance?placeId=42",
		"/api/mh-payment/mobile/v1/finance?placeId=99",
	}
	if strings.Join(gotPaths, ",") != strings.Join(wantPaths, ",") {
		t.Fatalf("paths = %v, want %v", gotPaths, wantPaths)
	}
	wantUA := []string{"null", "42", "42", "99"}
	if strings.Join(gotUAPlaces, ",") != strings.Join(wantUA, ",") {
		t.Fatalf("UA place_ids = %v, want %v", gotUAPlaces, wantUA)
	}
}

func TestQueryAccessControlsAndOpenDoor(t *testing.T) {
	creds := sampleCreds()
	var openPaths []string
	var openBodies []string

	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertUAPlaceID(t, r.Header.Get("User-Agent"), "42")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/rest/v1/places/42/accesscontrols":
			_, _ = w.Write([]byte(`{
				"data": [
					{
						"id": 500,
						"operatorId": 1,
						"name": "Main Panel",
						"type": "SIP",
						"recordType": "MOTION_WITH_BUFFERING",
						"allowOpen": true,
						"allowVideo": true,
						"allowCallMobile": true,
						"previewAvailable": true,
						"videoDownloadAvailable": true,
						"timeZone": 25200,
						"quota": 14,
						"externalCameraId": "ac-cam-wrong",
						"entrances": [
							{
								"id": 501,
								"name": "Entrance 1",
								"allowOpen": true,
								"allowVideo": true,
								"allowCallMobile": true,
								"previewAvailable": true,
								"videoDownloadAvailable": true,
								"timeZone": 25200,
								"quota": 14,
								"externalCameraId": "ent-cam-1"
							},
							{
								"id": 502,
								"name": 2,
								"allowOpen": false,
								"allowVideo": false,
								"allowCallMobile": false,
								"previewAvailable": false,
								"videoDownloadAvailable": false,
								"timeZone": 25200,
								"externalCameraId": ""
							}
						]
					}
				]
			}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/actions"):
			if ct := r.Header.Get("Content-Type"); ct != "application/json; charset=UTF-8" {
				t.Errorf("unexpected Content-Type: %q", ct)
			}
			b, _ := io.ReadAll(r.Body)
			openPaths = append(openPaths, r.URL.Path)
			openBodies = append(openBodies, string(b))
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))

	ctx := context.Background()
	acs, err := client.QueryAccessControls(ctx, creds, "42")
	if err != nil {
		t.Fatalf("QueryAccessControls() error = %v", err)
	}
	if len(acs) != 1 || acs[0].RecordType != "MOTION_WITH_BUFFERING" || len(acs[0].Entrances) != 2 {
		t.Fatalf("unexpected access controls: %+v", acs)
	}
	if acs[0].Entrances[0].ExternalCameraID != "ent-cam-1" || !acs[0].Entrances[0].AllowCallMobile || !acs[0].Entrances[0].PreviewAvailable || !acs[0].Entrances[0].VideoDownloadAvailable || acs[0].Entrances[0].TimeZone != 25200 || *acs[0].Entrances[0].Quota != 14 {
		t.Fatalf("unexpected entrance[0]: %+v", acs[0].Entrances[0])
	}
	if acs[0].Entrances[1].Name != "2" {
		t.Fatalf("expected numeric entrance name '2', got %q", acs[0].Entrances[1].Name)
	}

	if err := client.OpenDoor(ctx, creds, "42", "500", ""); err != nil {
		t.Fatalf("OpenDoor(AC) error = %v", err)
	}
	if err := client.OpenDoor(ctx, creds, "42", "500", "501"); err != nil {
		t.Fatalf("OpenDoor(entrance) error = %v", err)
	}

	wantPaths := []string{
		"/rest/v1/places/42/accesscontrols/500/actions",
		"/rest/v1/places/42/accesscontrols/500/entrances/501/actions",
	}
	if strings.Join(openPaths, ",") != strings.Join(wantPaths, ",") {
		t.Fatalf("openPaths = %v, want %v", openPaths, wantPaths)
	}
	for i, body := range openBodies {
		if body != `{"name":"accessControlOpen"}` {
			t.Fatalf("openBodies[%d] = %q, want accessControlOpen", i, body)
		}
	}
}

func TestCameraDiscoveryVisibilityAndPriorityDedup(t *testing.T) {
	creds := sampleCreds()
	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertUAPlaceID(t, r.Header.Get("User-Agent"), "42")
		switch r.URL.Path {
		case "/rest/v1/places/42/accesscontrols":
			_, _ = w.Write([]byte(`{
				"data": [
					{
						"id": 100,
						"name": "Multi Entrance AC",
						"recordType": "MOTION_WITH_BUFFERING",
						"externalCameraId": "ac-level-must-not-be-used",
						"entrances": [
							{"id": 101, "name": "Front Door", "externalCameraId": "cam-intercom-1", "previewAvailable": true, "videoDownloadAvailable": true, "timeZone": 25200, "quota": 14},
							{"id": 102, "name": "Hidden Gate", "externalCameraId": "cam-intercom-hidden", "previewAvailable": true, "videoDownloadAvailable": false},
							{"id": 103, "name": "No Cam Entrance", "externalCameraId": ""}
						]
					},
					{
						"id": 200,
						"name": "Legacy Single AC",
						"recordType": "MOTION_WITH_BUFFERING",
						"externalCameraId": "cam-ac-fallback",
						"entrances": []
					}
				]
			}`))
		case "/rest/v1/places/42/cameras":
			_, _ = w.Write([]byte(`{
				"data": [
					{"id": "cam-place-1", "name": "Balcony", "videoDownloadAvailable": true},
					{"id": "cam-intercom-1", "name": "Place Dup Of Intercom"},
					{"id": "cam-place-vs-public", "name": "Place Wins Public"}
				]
			}`))
		case "/rest/v2/places/42/public/cameras":
			_, _ = w.Write([]byte(`{
				"data": [
					{"id": "cam-public-1", "name": "Yard", "recordType": "CONTINUOUS", "videoDownloadAvailable": true},
					{"id": "cam-public-hidden", "name": "City Cam", "recordType": "CONTINUOUS"},
					{"id": "cam-place-vs-public", "name": "Public Loses To Place"},
					{"id": "cam-public-vs-neighbor", "name": "Public Wins Neighbor"}
				]
			}`))
		case "/rest/v1/places/42/screen-sections":
			_, _ = w.Write([]byte(`{
				"sections": [
					{"order": 1, "title": "Other", "type": "OTHER_SECTION", "entities": [{"foo": "bar"}]},
					{
						"order": 2,
						"title": "Соседние подъезды",
						"type": "ACCESS_CONTROL_CAMERA",
						"entities": [
							{"accessControlId": 901, "name": "Neighbor Visible", "externalCameraId": "cam-neighbor-1", "allowVideo": true, "serviceActivated": true, "videoDownloadAvailable": true, "previewAvailable": true, "timeZone": 25200, "quota": 7, "recordType": "CONTINUOUS"},
							{"accessControlId": 902, "name": "Neighbor Hidden", "externalCameraId": "cam-neighbor-hidden", "allowVideo": true, "serviceActivated": true, "videoDownloadAvailable": false},
							{"accessControlId": 903, "name": "No Video", "externalCameraId": "cam-skip-1", "allowVideo": false, "serviceActivated": true},
							{"accessControlId": 904, "name": "Paywall", "externalCameraId": "cam-skip-2", "allowVideo": true, "serviceActivated": false},
							{"accessControlId": 905, "name": "No Cam", "externalCameraId": null, "allowVideo": true, "serviceActivated": true},
							{"accessControlId": 906, "name": "Dup Of Public", "externalCameraId": "cam-public-vs-neighbor", "allowVideo": true, "serviceActivated": true},
							{"accessControlId": 907, "name": "Dup Of Intercom", "externalCameraId": "cam-intercom-1", "allowVideo": true, "serviceActivated": true}
						]
					}
				]
			}`))
		case "/api/mh-customer/mobile/v1/customers/places/42/settings/screens":
			// Also verifies NEIGHBORING_ENTRANCE inside ACCESS_CONTROLS does NOT hide owned entrance 902.
			_, _ = w.Write([]byte(`{
				"screens": [
					{
						"type": "ACCESS_CONTROLS",
						"entities": [{"id": 101, "type": "ACCESS_CONTROL_ENTRANCE", "order": 0}],
						"hidden": [
							{"id": 102, "type": "ACCESS_CONTROL_ENTRANCE"},
							{"id": 902, "type": "NEIGHBORING_ENTRANCE"}
						]
					},
					{
						"type": "PUBLIC_CAMERAS",
						"entities": [{"id": "cam-public-1", "type": "PUBLIC_CAMERA", "order": 0}],
						"hidden": [{"id": "cam-public-hidden", "type": "PUBLIC_CAMERA"}]
					}
				]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))

	ctx := context.Background()
	acs, err := client.QueryAccessControls(ctx, creds, "42")
	if err != nil {
		t.Fatalf("QueryAccessControls: %v", err)
	}
	placeCams, err := client.QueryPlaceCameras(ctx, creds, "42")
	if err != nil {
		t.Fatalf("QueryPlaceCameras: %v", err)
	}
	publicCams, err := client.QueryPublicCameras(ctx, creds, "42")
	if err != nil {
		t.Fatalf("QueryPublicCameras: %v", err)
	}
	sections, err := client.QueryScreenSections(ctx, creds, "42")
	if err != nil {
		t.Fatalf("QueryScreenSections: %v", err)
	}
	screens, err := client.QueryScreenSettings(ctx, creds, "42")
	if err != nil {
		t.Fatalf("QueryScreenSettings: %v", err)
	}
	if !screens.HiddenSets.Usable {
		t.Fatalf("expected ScreenSettings.HiddenSets.Usable=true")
	}
	if _, ok := screens.HiddenSets.AccessControls["902"]; ok {
		t.Fatalf("NEIGHBORING_ENTRANCE id 902 leaked into AccessControls hidden set")
	}
	if _, ok := screens.HiddenSets.NeighboringEntrances["902"]; !ok {
		t.Fatalf("expected 902 in NeighboringEntrances hidden set")
	}

	cams := AggregatePlaceCameras("42", acs, placeCams, publicCams, sections, screens)
	byID := make(map[string]AggregatedCamera, len(cams))
	for _, c := range cams {
		byID[c.ID] = c
	}

	// Must NOT include AC-level externalCameraId when entrances is non-empty.
	if _, exists := byID["ac-level-must-not-be-used"]; exists {
		t.Fatalf("AC-level externalCameraId must not be used when entrances is non-empty")
	}
	// Must include AC-level fallback when entrances is empty.
	if c, ok := byID["cam-ac-fallback"]; !ok || c.Source != CameraSourceIntercom || c.EntranceID != nil || c.AccessControlID == nil || *c.AccessControlID != 200 {
		t.Fatalf("unexpected AC fallback camera: %+v", c)
	}
	// Intercom wins over place and neighbor.
	if c, ok := byID["cam-intercom-1"]; !ok || c.Source != CameraSourceIntercom || c.Hidden || c.AccessControlID == nil || *c.AccessControlID != 100 || c.EntranceID == nil || *c.EntranceID != 101 || c.NeighborAccessControlID != nil {
		t.Fatalf("unexpected cam-intercom-1: %+v", c)
	}
	// Hidden intercom entrance.
	if c, ok := byID["cam-intercom-hidden"]; !ok || !c.Hidden {
		t.Fatalf("expected cam-intercom-hidden to be hidden: %+v", c)
	}
	// Place wins over public.
	if c, ok := byID["cam-place-vs-public"]; !ok || c.Source != CameraSourcePlace || c.Name != "Place Wins Public" {
		t.Fatalf("expected place to win over public: %+v", c)
	}
	// Public wins over neighbor.
	if c, ok := byID["cam-public-vs-neighbor"]; !ok || c.Source != CameraSourcePublic || c.Name != "Public Wins Neighbor" {
		t.Fatalf("expected public to win over neighbor: %+v", c)
	}
	// Public hidden flag.
	if c, ok := byID["cam-public-hidden"]; !ok || !c.Hidden {
		t.Fatalf("expected cam-public-hidden to be hidden: %+v", c)
	}
	// Neighbor visible & hidden + separate NeighborAccessControlID (AccessControlID must be nil).
	if c, ok := byID["cam-neighbor-1"]; !ok || c.Source != CameraSourceNeighbor || c.Hidden || c.AccessControlID != nil || c.NeighborAccessControlID == nil || *c.NeighborAccessControlID != 901 || !c.Archive {
		t.Fatalf("unexpected cam-neighbor-1: %+v", c)
	}
	if c, ok := byID["cam-neighbor-hidden"]; !ok || c.Source != CameraSourceNeighbor || !c.Hidden || c.AccessControlID != nil || c.NeighborAccessControlID == nil || *c.NeighborAccessControlID != 902 {
		t.Fatalf("unexpected cam-neighbor-hidden: %+v", c)
	}
	// Filtered neighbor items must be absent.
	for _, skipped := range []string{"cam-skip-1", "cam-skip-2"} {
		if _, exists := byID[skipped]; exists {
			t.Fatalf("neighbor camera %s should have been filtered out", skipped)
		}
	}

	// Verify order-independent priority dedup when lower-priority appears first.
	rev := DedupeCameras([]AggregatedCamera{
		{ID: "dup", Source: CameraSourceNeighbor, Name: "N"},
		{ID: "dup", Source: CameraSourcePublic, Name: "Pub"},
		{ID: "dup", Source: CameraSourcePlace, Name: "Pl"},
		{ID: "dup", Source: CameraSourceIntercom, Name: "IC"},
	})
	if len(rev) != 1 || rev[0].Source != CameraSourceIntercom {
		t.Fatalf("DedupeCameras reverse priority failed: %+v", rev)
	}

	// Verify malformed non-empty entrances does NOT fall back to AC-level externalCameraId.
	var malformedAC AccessControl
	if err := json.Unmarshal([]byte(`{"id":300,"name":"Bad","externalCameraId":"must-not-appear","entrances":[null,"bad"]}`), &malformedAC); err != nil {
		t.Fatalf("unmarshal malformedAC: %v", err)
	}
	malformedCams := AggregatePlaceCameras("42", []AccessControl{malformedAC}, nil, nil, nil, nil)
	if len(malformedCams) != 0 {
		t.Fatalf("malformed entrances must not fall back to AC-level camera, got %+v", malformedCams)
	}
}

func TestParseScreenSettingsEmptyAndDrift(t *testing.T) {
	empty, err := ParseScreenSettings([]byte(`{}`))
	if err != nil || !empty.HiddenSets.Usable || len(empty.HiddenSets.PublicCameras) != 0 {
		t.Fatalf("empty {} should be usable with no hidden items: %+v, err=%v", empty, err)
	}

	drift, err := ParseScreenSettings([]byte(`{"screens": [{"type": "PUBLIC_CAMERAS", "hidden": "not-a-list"}]}`))
	if err != nil || drift.HiddenSets.Usable {
		t.Fatalf("expected schema drift Usable=false: %+v, err=%v", drift, err)
	}
}

func TestSnapshotsAndBinaryTimeout(t *testing.T) {
	creds := sampleCreds()
	var gotURIs []string

	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertUAPlaceID(t, r.Header.Get("User-Agent"), "42")
		gotURIs = append(gotURIs, r.URL.RequestURI())

		deadline, ok := r.Context().Deadline()
		if !ok {
			t.Errorf("expected request deadline on binary snapshot")
		} else if rem := time.Until(deadline); rem < 50*time.Second {
			t.Errorf("expected ~60s binary timeout, got remaining %s", rem)
		}

		if r.URL.Path == "/rest/v1/forpost/cameras/cam-err/snapshots" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"errorCode":"-1","errorMessage":"Произошла техническая ошибка"}`))
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte{0xFF, 0xD8, 0xFF, 0xD9})
	}))

	ctx := context.Background()
	jpeg, err := client.QueryCameraSnapshot(ctx, creds, "42", "cam-1", 0, 0)
	if err != nil || len(jpeg) != 4 {
		t.Fatalf("QueryCameraSnapshot() = %v, %v", jpeg, err)
	}
	jpegAC, err := client.QueryAccessControlSnapshot(ctx, creds, "42", "500", "501", 640, 360)
	if err != nil || len(jpegAC) != 4 {
		t.Fatalf("QueryAccessControlSnapshot() = %v, %v", jpegAC, err)
	}
	_, err = client.QueryCameraSnapshot(ctx, creds, "42", "cam-err", 320, 180)
	var opErr *OperatorResponseError
	if !errors.As(err, &opErr) || opErr.Status != 500 || opErr.ErrorBody["errorCode"] != "-1" {
		t.Fatalf("expected parsed JSON error on snapshot 500, got %v", err)
	}

	wantURIs := []string{
		"/rest/v1/forpost/cameras/cam-1/snapshots?width=320&height=180",
		"/rest/v1/places/42/accesscontrols/500/snapshots?entranceId=501&width=640&height=360",
		"/rest/v1/forpost/cameras/cam-err/snapshots?width=320&height=180",
	}
	if strings.Join(gotURIs, ",") != strings.Join(wantURIs, ",") {
		t.Fatalf("snapshot URIs = %v, want %v", gotURIs, wantURIs)
	}
}

func TestQueryAndUpdateDND(t *testing.T) {
	creds := sampleCreds()
	var postedBody string

	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertUAPlaceID(t, r.Header.Get("User-Agent"), "42")
		if r.URL.Path != "/api/mh-customer/mobile/v1/customers/places/42/settings/do_not_disturb" {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{
				"do_not_disturb": [
					{"type": "DO_NOT_DISTURB_ROOT", "name": "Не беспокоить", "status": false, "hint": "", "editable": true},
					{"type": "INTERCOM_CALLS", "name": "Звонки с домофона", "status": false, "hint": "", "editable": true},
					{"type": "MANAGEMENT_COMPANY_CALLS", "name": "УК", "status": false, "hint": "Новости", "editable": true}
				]
			}`))
			return
		}
		if r.Method == http.MethodPost {
			b, _ := io.ReadAll(r.Body)
			postedBody = string(b)
			w.WriteHeader(http.StatusOK)
		}
	}))

	ctx := context.Background()
	items, err := client.QueryDND(ctx, creds, "42")
	if err != nil || len(items) != 3 || items[0].Type != DNDTypeRoot {
		t.Fatalf("QueryDND() = %+v, err=%v", items, err)
	}
	items[0].Status = true
	items[1].Status = true
	if err := client.UpdateDND(ctx, creds, "42", items); err != nil {
		t.Fatalf("UpdateDND() error = %v", err)
	}
	// Must post bare array (no {do_not_disturb:...} wrapper).
	if !strings.HasPrefix(postedBody, "[") {
		t.Fatalf("UpdateDND must send bare JSON array, got: %s", postedBody)
	}
	var roundTrip []DNDItem
	if err := json.Unmarshal([]byte(postedBody), &roundTrip); err != nil || len(roundTrip) != 3 || !roundTrip[0].Status || !roundTrip[1].Status {
		t.Fatalf("unexpected UpdateDND payload: %s", postedBody)
	}
}

func TestSearchEventsAndCameraEvents(t *testing.T) {
	creds := sampleCreds()
	var searchURI, searchBody, camURI string

	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/v1/events/search":
			searchURI = r.URL.RequestURI()
			b, _ := io.ReadAll(r.Body)
			searchBody = string(b)
			_, _ = w.Write([]byte(`{
				"content": [
					{
						"id": "ev-1",
						"placeId": 42,
						"eventTypeName": "accessControlCallAccepted",
						"timestamp": "1767225600",
						"message": "Вызов с домофона Private Name",
						"source": {"type": "accessControl", "id": 500}
					}
				],
				"number": 1,
				"last": false,
				"first": false,
				"size": 20,
				"numberOfElements": 1
			}`))
		case "/rest/v2/forpost/cameras/cam-1/events":
			assertUAPlaceID(t, r.Header.Get("User-Agent"), "42")
			camURI = r.URL.RequestURI()
			_, _ = w.Write([]byte(`{
				"data": [
					{
						"isAvailable": true,
						"ID": 10000000001,
						"Time": 1767225600,
						"Duration": 44,
						"EventSubjectID": 126,
						"Message": "► 07:00:00 - 07:00:44",
						"IsGotoEnabled": 1,
						"CameraID": 3000003
					}
				]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))

	ctx := context.Background()
	page, err := client.SearchEvents(ctx, creds, []int{42, 43}, 1)
	if err != nil {
		t.Fatalf("SearchEvents() error = %v", err)
	}
	if searchURI != "/rest/v1/events/search?page=1&sort=occurredAt%2CDESC" {
		t.Fatalf("searchURI = %q", searchURI)
	}
	if searchBody != `{"placeIds":[42,43]}` {
		t.Fatalf("searchBody = %q", searchBody)
	}
	if len(page.Events) != 1 || page.Events[0].ID != "ev-1" || page.Events[0].Timestamp != 1767225600 || page.Events[0].SourceType != "accessControl" || page.Events[0].SourceID != "500" || page.Number != 1 || page.Last {
		t.Fatalf("unexpected page: %+v", page)
	}

	camEvents, err := client.QueryCameraEvents(ctx, creds, "42", "cam-1", "2026-01-01T00:00:00Z", "2026-01-01T01:00:00Z", 0, "")
	if err != nil {
		t.Fatalf("QueryCameraEvents() error = %v", err)
	}
	q, err := url.Parse(camURI)
	if err != nil {
		t.Fatalf("parse camURI: %v", err)
	}
	if q.Query().Get("Count") != "100" || q.Query().Get("orderByTime") != "DESC" || q.Query().Get("LowerDate") != "2026-01-01T00:00:00Z" || q.Query().Get("UpperDate") != "2026-01-01T01:00:00Z" {
		t.Fatalf("unexpected camera events query: %s", camURI)
	}
	if len(camEvents) != 1 || camEvents[0].ID != "10000000001" || camEvents[0].CameraID != "cam-1" || camEvents[0].BackendCameraID != "3000003" || !camEvents[0].GotoEnabled || !camEvents[0].Available || camEvents[0].Duration != 44 {
		t.Fatalf("unexpected camera events: %+v", camEvents)
	}
}

func TestCameraStreamsAndEventDownload(t *testing.T) {
	creds := sampleCreds()
	logger := &captureLogger{}
	const secretStreamURL = "https://forpost-15.novotelecom.ru:18081/rtsp/stream-id/super-secret-stream-token/d=1"
	const secretDownloadURL = "https://myhome-savevideo.ertelecom.ru/?deadbeef=secretclip.mp4"

	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertUAPlaceID(t, r.Header.Get("User-Agent"), "42")
		switch r.URL.Path {
		case "/rest/v1/forpost/cameras/cam-live/video":
			if r.URL.RawQuery != "LightStream=0&Format=H264" {
				t.Errorf("unexpected live query: %q", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"data":{"URL":"` + secretStreamURL + `","Error":null,"ErrorCode":null,"Status":null}}`))
		case "/rest/v1/forpost/cameras/cam-arch/video":
			if r.URL.RawQuery != "TS=1767225600&TZ=25200&LightStream=0&Format=H264&Speed=-1.0" {
				t.Errorf("unexpected archive query: %q", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"data":{"URL":"` + secretStreamURL + `","Error":null,"ErrorCode":null}}`))
		case "/rest/v1/forpost/cameras/cam-200-err/video":
			_, _ = w.Write([]byte(`{"data":{"URL":"` + secretStreamURL + `","Error":"Stream fault","ErrorCode":55}}`))
		case "/rest/v1/forpost/cameras/cam-11005/video":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"errorCode":"11005","errorMessage":"Архив доступен с 01.01.2026 00:00:00"}`))
		case "/rest/v1/forpost/events/ev-ok/downloads":
			if r.URL.RawQuery != "container=mp4" {
				t.Errorf("unexpected download query: %q", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"data":"` + secretDownloadURL + `"}`))
		case "/rest/v1/forpost/events/ev-423/downloads":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusLocked)
			_, _ = w.Write([]byte(`{"Error":"Файл не готов для загрузки","ErrorCode":102,"status":423}`))
		case "/rest/v1/forpost/events/ev-500-code/downloads":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"errorCode":"11005","errorMessage":"expired"}`))
		case "/rest/v1/forpost/events/ev-503-html/downloads":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`<html>503</html>`))
		default:
			http.NotFound(w, r)
		}
	}), WithLogger(logger), WithRetryDelays(nil))

	ctx := context.Background()

	liveURL, err := client.QueryCameraStream(ctx, creds, "42", "cam-live")
	if err != nil || liveURL != secretStreamURL {
		t.Fatalf("QueryCameraStream() = %q, %v", liveURL, err)
	}

	archURL, err := client.QueryCameraArchiveStream(ctx, creds, "42", "cam-arch", 1767225600, 25200)
	if err != nil || archURL != secretStreamURL {
		t.Fatalf("QueryCameraArchiveStream() = %q, %v", archURL, err)
	}

	// HTTP 200 with business Error/ErrorCode must fail without leaking URL.
	_, err = client.QueryCameraStream(ctx, creds, "42", "cam-200-err")
	var streamErr *ForpostStreamError
	if !errors.As(err, &streamErr) || streamErr.ErrorCode != "55" {
		t.Fatalf("expected ForpostStreamError(55), got %v", err)
	}
	if strings.Contains(err.Error(), "super-secret-stream-token") {
		t.Fatalf("stream error leaked secret URL: %s", err.Error())
	}

	// HTTP 500 errorCode 11005 must match ErrArchiveOutOfRange.
	_, err = client.QueryCameraArchiveStream(ctx, creds, "42", "cam-11005", 100, 25200)
	if !errors.Is(err, ErrArchiveOutOfRange) || ErrorStatus(err) != 500 {
		t.Fatalf("expected ErrArchiveOutOfRange with status 500, got %v", err)
	}

	// Downloads: success, HTTP 423 ErrorCode 102, HTTP 500 errorCode 11005, and non-JSON 503.
	dlURL, err := client.QueryEventDownload(ctx, creds, "42", "ev-ok")
	if err != nil || dlURL != secretDownloadURL {
		t.Fatalf("QueryEventDownload(ok) = %q, %v", dlURL, err)
	}

	_, err = client.QueryEventDownload(ctx, creds, "42", "ev-423")
	var dlErr *ForpostDownloadError
	if !errors.As(err, &dlErr) || dlErr.ErrorCode != "102" || dlErr.Status != 423 || dlErr.Error() != "forpost_download_failed_102" {
		t.Fatalf("expected ForpostDownloadError(102, 423), got %v", err)
	}

	_, err = client.QueryEventDownload(ctx, creds, "42", "ev-500-code")
	if !errors.As(err, &dlErr) || dlErr.ErrorCode != "11005" {
		t.Fatalf("expected ForpostDownloadError(11005), got %v", err)
	}

	_, err = client.QueryEventDownload(ctx, creds, "42", "ev-503-html")
	if errors.As(err, &dlErr) {
		t.Fatalf("non-JSON 503 must NOT wrap as ForpostDownloadError, got %v", err)
	}
	if ErrorStatus(err) != 503 {
		t.Fatalf("expected HTTP 503 OperatorResponseError, got %v", err)
	}

	// Zero secret URLs in logs.
	logText := logger.Text()
	for _, secret := range []string{secretStreamURL, secretDownloadURL, creds.AccessToken} {
		if strings.Contains(logText, secret) {
			t.Fatalf("logger leaked secret %q in:\n%s", secret, logText)
		}
	}
}

func TestQueryTemporalCodeAndSecretSafety(t *testing.T) {
	creds := sampleCreds()
	logger := &captureLogger{}
	const secretCode = "94827"

	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertUAPlaceID(t, r.Header.Get("User-Agent"), "42")
		if r.URL.Path != "/rest/v1/temporal-codes" {
			http.NotFound(w, r)
			return
		}
		acID := r.URL.Query().Get("accessControlIds")
		switch acID {
		case "500":
			// Bare JSON array (observed live 2026-12-27)
			_, _ = w.Write([]byte(`[{"accessControlId": 500, "code": "` + secretCode + `", "type": "BEWARD", "updateDate": "2026-11-01 10:00:00.000000"}]`))
		case "501":
			// {"data": [...]} wrapper also supported
			_, _ = w.Write([]byte(`{"data":[{"accessControlId": "501", "code": "` + secretCode + `", "type": "BEWARD"}]}`))
		case "502":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"errorCode": 6000, "errorMessage": "no code for ` + secretCode + `"}`))
		case "503":
			_, _ = w.Write([]byte(`[{"accessControlId": 503, "code": "   "}]`))
		default:
			http.NotFound(w, r)
		}
	}), WithLogger(logger))

	ctx := context.Background()

	tc, err := client.QueryTemporalCode(ctx, creds, "42", "500")
	if err != nil || tc.Code != secretCode || tc.Type != "BEWARD" || tc.AccessControlID != "500" {
		t.Fatalf("QueryTemporalCode(500) = %+v, err=%v", tc, err)
	}

	tcWrap, err := client.QueryTemporalCode(ctx, creds, "42", "501")
	if err != nil || tcWrap.Code != secretCode {
		t.Fatalf("QueryTemporalCode(501) = %+v, err=%v", tcWrap, err)
	}

	// HTTP 500 + errorCode 6000 -> ErrTemporalCodeUnavailable, never leaking server body/code.
	_, err = client.QueryTemporalCode(ctx, creds, "42", "502")
	if !errors.Is(err, ErrTemporalCodeUnavailable) {
		t.Fatalf("expected ErrTemporalCodeUnavailable on 500/6000, got %v", err)
	}
	if strings.Contains(err.Error(), secretCode) {
		t.Fatalf("temporal code error leaked secret: %s", err.Error())
	}

	// Blank code -> ErrTemporalCodeUnavailable.
	_, err = client.QueryTemporalCode(ctx, creds, "42", "503")
	if !errors.Is(err, ErrTemporalCodeUnavailable) {
		t.Fatalf("expected ErrTemporalCodeUnavailable on blank code, got %v", err)
	}

	// Multi-ID comma-separated must be rejected without calling server.
	_, err = client.QueryTemporalCode(ctx, creds, "42", "500,501")
	if !errors.Is(err, ErrTemporalCodeUnavailable) {
		t.Fatalf("expected ErrTemporalCodeUnavailable on multi-ID input, got %v", err)
	}

	if strings.Contains(logger.Text(), secretCode) {
		t.Fatalf("logger leaked temporal code:\n%s", logger.Text())
	}
}

func TestCreateHomeInvite(t *testing.T) {
	logger := &captureLogger{}
	const secretLink = "https://invite.example.test/guest-invite?invite=secret-invite-uuid"
	const secretMsg = "Приглашение действительно 30 мин. " + secretLink

	var gotApp string
	var gotContentType string
	var gotBodyLen int

	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/mh-auth/mobile/v1/guests/link" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") == "" {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("Unauthorized plain text"))
			return
		}
		gotApp = r.URL.Query().Get("app")
		gotContentType = r.Header.Get("Content-Type")
		if r.Body != nil {
			b, _ := io.ReadAll(r.Body)
			gotBodyLen = len(b)
		} else {
			gotBodyLen = 0
		}
		_, _ = w.Write([]byte(`{"data":{"link":"` + secretLink + `","message":"` + secretMsg + `"}}`))
	}), WithLogger(logger))

	ctx := context.Background()

	// BrandSmartDomru -> app=4, nil body -> no Content-Type.
	domruBrand := BrandSmartDomru
	domruCreds := sampleCreds()
	domruCreds.Brand = &domruBrand
	domruCreds.OperatorID = 74

	inv, err := client.CreateHomeInvite(ctx, domruCreds, "42")
	if err != nil {
		t.Fatalf("CreateHomeInvite() error = %v", err)
	}
	if inv.Link != secretLink || inv.Message != secretMsg {
		t.Fatalf("unexpected invite: %+v", inv)
	}
	if gotApp != strconv.Itoa(BrandSmartDomru.AppID) {
		t.Fatalf("app query = %q, want %d", gotApp, BrandSmartDomru.AppID)
	}
	if gotContentType != "" {
		t.Fatalf("expected empty Content-Type on nil POST body, got %q", gotContentType)
	}
	if gotBodyLen != 0 {
		t.Fatalf("expected 0-byte body, got %d", gotBodyLen)
	}

	// Safe handling of HTTP 401 text/plain.
	unauthCreds := domruCreds
	unauthCreds.AccessToken = ""
	_, err = client.CreateHomeInvite(ctx, unauthCreds, "42")
	if !IsUnauthorized(err) {
		t.Fatalf("expected IsUnauthorized on 401 text/plain, got %v", err)
	}

	logText := logger.Text()
	if strings.Contains(logText, secretLink) || strings.Contains(logText, "secret-invite-uuid") {
		t.Fatalf("logger leaked invite secret:\n%s", logText)
	}
}

func TestTempPassAllFiveMethodsAnd404(t *testing.T) {
	creds := sampleCreds()
	logger := &captureLogger{}
	const secretPassLink = "https://pass.example.test/open?token=secret-temp-pass-token"

	var deleteBody string
	var createBody string

	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("placeId") == "404" || strings.HasSuffix(r.URL.Path, "/999") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errorCode":"404"}`))
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/mh-temp-pass/mobile/v1/rest/v1/temp-passes/access-controls":
			// Bare JSON array
			_, _ = w.Write([]byte(`[{"id": 10, "name": "Front Door", "roleName": "ENTRANCE", "externalId": "ext-10"}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/mh-temp-pass/mobile/v1/rest/v1/temp-passes/time-to-life":
			// Wrapped {"data": [...]}
			_, _ = w.Write([]byte(`{"data": [3600, 14400, 43200, 86400, true, "bad"]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/mh-temp-pass/mobile/v1/rest/v1/temp-passes":
			_, _ = w.Write([]byte(`[
				{
					"id": 77,
					"sharedLinkMessage": "` + secretPassLink + `",
					"status": "ACTIVE",
					"expiredAt": "2026-12-30T12:00:00Z",
					"availableAccessControl": [{"id": 10, "name": "Front Door", "roleName": "ENTRANCE"}],
					"openCount": {"left": 2, "max": 5}
				}
			]`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/mh-temp-pass/mobile/v1/rest/v1/temp-passes":
			b, _ := io.ReadAll(r.Body)
			createBody = string(b)
			if strings.Contains(createBody, `"placeId":404`) {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{
				"id": 78,
				"sharedLinkMessage": "` + secretPassLink + `",
				"status": "ACTIVE",
				"expiredAt": "2026-12-30T16:00:00Z"
			}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/api/mh-temp-pass/mobile/v1/rest/v1/temp-passes/77":
			if ct := r.Header.Get("Content-Type"); ct != "application/json; charset=UTF-8" {
				t.Errorf("DELETE expected JSON Content-Type, got %q", ct)
			}
			b, _ := io.ReadAll(r.Body)
			deleteBody = string(b)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}), WithLogger(logger))

	ctx := context.Background()

	acs, err := client.QueryTempAccessControls(ctx, creds, "42")
	if err != nil || len(acs) != 1 || acs[0].ID != 10 || acs[0].RoleName != "ENTRANCE" || acs[0].ExternalID != "ext-10" {
		t.Fatalf("QueryTempAccessControls() = %+v, err=%v", acs, err)
	}

	ttls, err := client.QueryTempAccessTTLs(ctx, creds, "42")
	if err != nil || len(ttls) != 4 || ttls[0] != 3600 || ttls[3] != 86400 {
		t.Fatalf("QueryTempAccessTTLs() = %v, err=%v", ttls, err)
	}

	passes, err := client.QueryTempPasses(ctx, creds, "42")
	if err != nil || len(passes) != 1 || passes[0].ID != 77 || passes[0].OpenCount == nil || passes[0].OpenCount.Left != 2 {
		t.Fatalf("QueryTempPasses() = %+v, err=%v", passes, err)
	}
	if redacted := passes[0].Redacted(); redacted.SharedLinkMessage != "" || redacted.ID != 77 {
		t.Fatalf("TempPass.Redacted() failed: %+v", redacted)
	}

	created, err := client.CreateTempPass(ctx, creds, "42", 14400, []int64{10, 11})
	if err != nil || created.ID != 78 || created.SharedLinkMessage != secretPassLink {
		t.Fatalf("CreateTempPass() = %+v, err=%v", created, err)
	}
	if createBody != `{"placeId":42,"ttl":14400,"accessControlIds":[10,11]}` {
		t.Fatalf("createBody = %s", createBody)
	}

	if err := client.DeleteTempPass(ctx, creds, "42", 77); err != nil {
		t.Fatalf("DeleteTempPass() error = %v", err)
	}
	if deleteBody != `{"placeId":42}` {
		t.Fatalf("deleteBody = %s, want {\"placeId\":42}", deleteBody)
	}

	// 404 on any mh-temp-pass method maps to ErrTempPassUnavailable.
	if _, err := client.QueryTempAccessControls(ctx, creds, "404"); !errors.Is(err, ErrTempPassUnavailable) || ErrorStatus(err) != 404 {
		t.Fatalf("expected ErrTempPassUnavailable on GET 404, got %v", err)
	}
	if _, err := client.CreateTempPass(ctx, creds, "404", 3600, []int64{10}); !errors.Is(err, ErrTempPassUnavailable) {
		t.Fatalf("expected ErrTempPassUnavailable on POST 404, got %v", err)
	}
	if err := client.DeleteTempPass(ctx, creds, "42", 999); !errors.Is(err, ErrTempPassUnavailable) {
		t.Fatalf("expected ErrTempPassUnavailable on DELETE 404, got %v", err)
	}

	// Verify CreateTempPass also handles {"data": {...}} wrapper.
	wrappedClient := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"id":79,"sharedLinkMessage":"` + secretPassLink + `","status":"ACTIVE"}}`))
	}))
	wrapped, err := wrappedClient.CreateTempPass(ctx, creds, "42", 3600, []int64{10})
	if err != nil || wrapped.ID != 79 || wrapped.SharedLinkMessage != secretPassLink {
		t.Fatalf("CreateTempPass wrapped = %+v, err=%v", wrapped, err)
	}

	if strings.Contains(logger.Text(), secretPassLink) {
		t.Fatalf("logger leaked temp-pass secret:\n%s", logger.Text())
	}
}

func TestMintSipDeviceAndPushRegistration(t *testing.T) {
	creds := sampleCreds()
	logger := &captureLogger{}
	const fcmToken = "fcm-sender:super-secret-fcm-push-token"
	const sipPass = "deadbeefcafe"
	const sipRealm = "500.intercom.2090000.ru"

	type capturedReq struct {
		method string
		path   string
		auth   string
		body   map[string]any
	}
	var reqs []capturedReq

	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		reqs = append(reqs, capturedReq{
			method: r.Method,
			path:   r.URL.Path,
			auth:   r.Header.Get("Authorization"),
			body:   m,
		})

		if r.URL.Path == "/rest/v1/places/42/accesscontrols/500/sipdevices" {
			assertUAPlaceID(t, r.Header.Get("User-Agent"), "42")
			_, _ = w.Write([]byte(`{"data":{"id":"abcdef0123456789abcdef0123456789","realm":"` + sipRealm + `","login":"1234567890ab","password":"` + sipPass + `"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":{}}`))
	}), WithLogger(logger))

	ctx := context.Background()

	sipDev, err := client.MintSipDevice(ctx, creds, "42", "500")
	if err != nil {
		t.Fatalf("MintSipDevice() error = %v", err)
	}
	if sipDev.Realm != sipRealm || sipDev.Password != sipPass || sipDev.Login != "1234567890ab" {
		t.Fatalf("unexpected SipDevice: %+v", sipDev)
	}

	if err := client.RegisterPushDevice(ctx, creds, fcmToken); err != nil {
		t.Fatalf("RegisterPushDevice() error = %v", err)
	}
	if err := client.UnregisterPushDevice(ctx, creds); err != nil {
		t.Fatalf("UnregisterPushDevice() error = %v", err)
	}

	if len(reqs) != 4 {
		t.Fatalf("expected 4 requests, got %d", len(reqs))
	}

	// 0: MintSipDevice
	if reqs[0].body["installationId"] != creds.UUID || reqs[0].auth != "Bearer "+creds.AccessToken {
		t.Fatalf("unexpected MintSipDevice request: %+v", reqs[0])
	}

	// 1: device-installations (pre-auth NO Bearer, NO deviceType, HAS pushToken)
	devReq := reqs[1]
	if devReq.method != http.MethodPost || devReq.path != deviceInstallationsPath {
		t.Fatalf("unexpected device-installations req: %+v", devReq)
	}
	if devReq.auth != "" {
		t.Fatalf("device-installations MUST NOT send Authorization header, got %q", devReq.auth)
	}
	if _, hasDT := devReq.body["deviceType"]; hasDT {
		t.Fatalf("device-installations MUST NOT include deviceType: %+v", devReq.body)
	}
	if devReq.body["pushToken"] != fcmToken || devReq.body["platform"] != "google" || devReq.body["appVersion"] != AppVersionName || devReq.body["deviceId"] != DeviceID(creds.UUID) {
		t.Fatalf("unexpected device-installations payload: %+v", devReq.body)
	}

	// 2: POST subscriberNotifications (WITH Bearer, WITH deviceType=MOBILE_APPLICATION, WITH pushToken)
	subReq := reqs[2]
	if subReq.method != http.MethodPost || subReq.path != subscriberNotificationsPath {
		t.Fatalf("unexpected subscriberNotifications POST: %+v", subReq)
	}
	if subReq.auth != "Bearer "+creds.AccessToken {
		t.Fatalf("subscriberNotifications POST must include Bearer")
	}
	if subReq.body["deviceType"] != "MOBILE_APPLICATION" || subReq.body["pushToken"] != fcmToken {
		t.Fatalf("unexpected subscriberNotifications POST body: %+v", subReq.body)
	}

	// 3: DELETE subscriberNotifications (WITH Bearer, WITH deviceType=MOBILE_APPLICATION, WITHOUT pushToken)
	delReq := reqs[3]
	if delReq.method != http.MethodDelete || delReq.path != subscriberNotificationsPath {
		t.Fatalf("unexpected subscriberNotifications DELETE: %+v", delReq)
	}
	if delReq.auth != "Bearer "+creds.AccessToken {
		t.Fatalf("subscriberNotifications DELETE must include Bearer")
	}
	if delReq.body["deviceType"] != "MOBILE_APPLICATION" {
		t.Fatalf("DELETE must include deviceType: %+v", delReq.body)
	}
	if _, hasToken := delReq.body["pushToken"]; hasToken {
		t.Fatalf("DELETE subscriberNotifications MUST NOT include pushToken: %+v", delReq.body)
	}

	// Verify DeviceID matches Python uuid.uuid5(NAMESPACE_DNS, "eg-fcm-" + uuid).hex[:16] golden vector.
	devID := DeviceID(creds.UUID)
	if devID != "674227c1edf15407" {
		t.Fatalf("DeviceID(%q) = %q, want 674227c1edf15407", creds.UUID, devID)
	}

	// Zero secrets in logs.
	logText := logger.Text()
	for _, secret := range []string{fcmToken, sipPass, sipRealm, creds.AccessToken} {
		if strings.Contains(logText, secret) {
			t.Fatalf("logger leaked secret %q:\n%s", secret, logText)
		}
	}
}
