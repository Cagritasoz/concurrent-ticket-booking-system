package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// These tests go through the whole stack, like the venue tree's (see newVenueRouter).

// eventPath is the URL of one event.
func eventPath(id string) string { return eventsPath + "/" + id }

// newActiveLayout stores a venue, a hall and a layout with a standing section, activates the
// layout through the API, and returns it.
func newActiveLayout(t *testing.T, router http.Handler, pool *pgxpool.Pool) eventdb.Layout {
	t.Helper()
	layout := newSectionLayout(t, pool)
	insertSectionRow(t, pool, eventdb.CreateSectionParams{
		LayoutID: layout.ID, Name: "Floor", Kind: "standing", Capacity: new(int32(500)), Position: 1,
	})
	activateThroughAPI(t, router, layout.ID)
	return layout
}

// eventJSON is a minimal valid request body for an event in the layout, 20:00 to 23:00 Istanbul
// time on the given day of March 2027.
func eventJSON(layoutID uuid.UUID, name string, day int) string {
	return fmt.Sprintf(`{"layout_id": "%s", "name": "%s", "starts_at": "2027-03-%02dT20:00:00+03:00",
		"ends_at": "2027-03-%02dT23:00:00+03:00", "currency": "TRY"}`, layoutID, name, day, day)
}

// postEvent creates an event through the API and returns its id.
func postEvent(t *testing.T, router http.Handler, body string) string {
	t.Helper()
	rec := post(t, router, eventsPath, "application/json", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create event: got %d\n%s", rec.Code, rec.Body)
	}
	var e struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return e.ID
}

// decodeMap decodes a JSON object response.
func decodeMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode body: %v\n%s", err, rec.Body)
	}
	return m
}

// fieldProblems is the 400 body listing these field errors (pairs of field and message).
func fieldProblems(instance string, pairs ...string) string {
	var errs []string
	for i := 0; i < len(pairs); i += 2 {
		errs = append(errs, fmt.Sprintf(`{"field": %q, "message": %q}`, pairs[i], pairs[i+1]))
	}
	return fmt.Sprintf(`{"type": "about:blank", "title": "Bad Request", "status": 400,
		"detail": "the request has invalid fields; see errors", "instance": %q, "errors": [%s]}`,
		instance, strings.Join(errs, ","))
}

func TestCreateEvent_Returns201WithTheDraftInUTC(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	layout := newActiveLayout(t, router, pool)

	rec := post(t, router, eventsPath, "application/json", fmt.Sprintf(`{
		"layout_id": "%s", "name": " Duman ", "description": "The 2027 tour.",
		"starts_at": "2027-03-14T20:00:00+03:00", "ends_at": "2027-03-14T23:00:00+03:00",
		"doors_open_at": "2027-03-14T19:00:00+03:00", "on_sale_at": "2027-03-01T10:00:00+03:00",
		"currency": "TRY", "per_customer_limit": 6
	}`, layout.ID))

	if rec.Code != http.StatusCreated {
		t.Fatalf("status: got %d, want 201\n%s", rec.Code, rec.Body)
	}
	body := decodeMap(t, rec)
	checkJSON(t, rec.Body.String(), fmt.Sprintf(`{
		"id": "%s", "layout_id": "%s", "hall_id": "%s", "series_id": null,
		"name": "Duman", "description": "The 2027 tour.",
		"starts_at": "2027-03-14T17:00:00Z", "ends_at": "2027-03-14T20:00:00Z",
		"doors_open_at": "2027-03-14T16:00:00Z", "hall_reserved_from": null, "hall_reserved_until": null,
		"on_sale_at": "2027-03-01T07:00:00Z", "off_sale_at": null,
		"currency": "TRY", "per_customer_limit": 6, "status": "draft",
		"submitted_at": null, "confirmed_at": null, "announced_at": null, "cancelled_at": null,
		"decline_reason": null, "rescheduled_at": null, "version": 1,
		"created_at": "%s", "updated_at": "%s"
	}`, body["id"], layout.ID, layout.HallID, body["created_at"], body["created_at"]))
	checkETag(t, rec, `"1"`)
	if got, want := rec.Header().Get("Location"), eventPath(fmt.Sprint(body["id"])); got != want {
		t.Errorf("Location: got %s, want %s", got, want)
	}
}

func TestCreateEvent_InvalidBodiesAre400(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	layout := newActiveLayout(t, router, pool)

	tests := []struct {
		name string
		body string
		want string
	}{
		{"times in the wrong order, lower-case currency", fmt.Sprintf(`{"layout_id": "%s", "name": "Duman",
			"starts_at": "2027-03-14T20:00:00+03:00", "ends_at": "2027-03-14T19:00:00+03:00", "currency": "try"}`, layout.ID),
			fieldProblems(eventsPath, "ends_at", "must be after starts_at",
				"currency", "must be a three-letter ISO 4217 code in capital letters, e.g. TRY")},
		{"in the past", fmt.Sprintf(`{"layout_id": "%s", "name": "Duman",
			"starts_at": "2020-03-14T20:00:00+03:00", "ends_at": "2020-03-14T23:00:00+03:00", "currency": "TRY"}`, layout.ID),
			fieldProblems(eventsPath, "starts_at", "must be in the future")},
		{"unknown layout", eventJSON(uuid.New(), "Duman", 14), fieldProblems(eventsPath, "layout_id", "no layout has this id")},
		// A time must carry its offset, or the instant would depend on the server's time zone.
		{"a time without an offset", fmt.Sprintf(`{"layout_id": "%s", "name": "Duman",
			"starts_at": "2027-03-14T20:00:00", "ends_at": "2027-03-14T23:00:00+03:00", "currency": "TRY"}`, layout.ID),
			fieldProblems(eventsPath, "starts_at", "must be a time like 2027-03-14T20:00:00+03:00 (RFC 3339, with its offset)")},
		{"a time as a number", fmt.Sprintf(`{"layout_id": "%s", "ends_at": 1800000000}`, layout.ID),
			problemJSON(400, "ends_at must be a string", eventsPath)},
		// The hall is the layout's, and the status changes only through the lifecycle.
		{"hall_id can't be sent", `{"hall_id": "x"}`, problemJSON(400, `unknown field "hall_id"`, eventsPath)},
		{"status can't be sent", `{"status": "announced"}`, problemJSON(400, `unknown field "status"`, eventsPath)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkProblem(t, post(t, router, eventsPath, "application/json", tt.body), http.StatusBadRequest, tt.want)
		})
	}
}

func TestCreateEvent_InALayoutThatIsntActiveIs409(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	draft := newSectionLayout(t, pool)

	checkProblem(t, post(t, router, eventsPath, "application/json", eventJSON(draft.ID, "Duman", 14)),
		http.StatusConflict, problemJSON(409, "layout is not active", eventsPath))

	active := newActiveLayout(t, router, pool)
	archiveThroughAPI(t, router, hallPath(active.HallID))
	checkProblem(t, post(t, router, eventsPath, "application/json", eventJSON(active.ID, "Duman", 14)),
		http.StatusConflict, problemJSON(409, "hall is archived: restore it first", eventsPath))
}

func TestGetAndListEvents(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	layout := newActiveLayout(t, router, pool)
	third := postEvent(t, router, eventJSON(layout.ID, "third", 20))
	first := postEvent(t, router, eventJSON(layout.ID, "first", 10))
	second := postEvent(t, router, eventJSON(layout.ID, "second", 15))

	rec := get(t, router, eventPath(first))
	if rec.Code != http.StatusOK || decodeMap(t, rec)["name"] != "first" {
		t.Errorf("GET: got %d\n%s", rec.Code, rec.Body)
	}
	checkETag(t, rec, `"1"`)
	for _, p := range []string{eventPath(uuid.New().String()), eventPath("not-a-uuid")} {
		checkProblem(t, get(t, router, p), http.StatusNotFound, problemJSON(404, "event not found", p))
	}

	// The default status is announced: there are none yet.
	checkJSON(t, get(t, router, eventsPath).Body.String(), `{"events": [], "next_cursor": null}`)

	// Drafts in pages of 2, by start time.
	var ids []string
	path := eventsPath + "?status=draft&limit=2"
	for range 3 {
		page := decodeMap(t, get(t, router, path))
		for _, e := range page["events"].([]any) {
			ids = append(ids, e.(map[string]any)["id"].(string))
		}
		if page["next_cursor"] == nil {
			break
		}
		path = eventsPath + "?status=draft&limit=2&cursor=" + page["next_cursor"].(string)
	}
	if want := []string{first, second, third}; strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Errorf("drafts: got %v, want %v", ids, want)
	}

	checkProblem(t, get(t, router, eventsPath+"?status=past&limit=x&cursor=!"), http.StatusBadRequest,
		fieldProblems(eventsPath, "limit", "must be a whole number between 1 and 100", "cursor", "must be the next_cursor of a previous page"))
	checkProblem(t, get(t, router, eventsPath+"?status=past"), http.StatusBadRequest,
		fieldProblems(eventsPath, "status", "must be draft, submitted, confirmed, announced or cancelled"))
}

func TestPatchEvent_ChangesOnlyTheSentFields(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	layout := newActiveLayout(t, router, pool)
	id := postEvent(t, router, fmt.Sprintf(`{"layout_id": "%s", "name": "Duman",
		"starts_at": "2027-03-14T20:00:00+03:00", "ends_at": "2027-03-14T23:00:00+03:00",
		"doors_open_at": "2027-03-14T19:00:00+03:00", "currency": "TRY"}`, layout.ID))

	// null clears doors_open_at; ends_at moves; the rest stays.
	rec := patch(t, router, eventPath(id), `"1"`, `{"doors_open_at": null, "ends_at": "2027-03-15T00:30:00+03:00"}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200\n%s", rec.Code, rec.Body)
	}
	checkETag(t, rec, `"2"`)
	got := decodeMap(t, rec)
	if got["name"] != "Duman" || got["doors_open_at"] != nil || got["ends_at"] != "2027-03-14T21:30:00Z" ||
		got["starts_at"] != "2027-03-14T17:00:00Z" || got["version"] != float64(2) {
		t.Errorf("got %v; want the name and start kept, no door time, the new end, version 2", got)
	}
}

func TestPatchEvent_Refusals(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	layout := newActiveLayout(t, router, pool)
	id := postEvent(t, router, eventJSON(layout.ID, "Duman", 14))
	path := eventPath(id)
	submitted := postEvent(t, router, eventJSON(layout.ID, "Cem Adrian", 20))
	if _, err := pool.Exec(t.Context(),
		`UPDATE events SET status = 'submitted', submitted_at = now(), version = 2 WHERE id = $1`, submitted); err != nil {
		t.Fatalf("submit: %v", err)
	}
	unknown := eventPath(uuid.New().String())

	tests := []struct {
		name    string
		path    string
		ifMatch string
		body    string
		status  int
		want    string
	}{
		{"without If-Match", path, "", `{"name": "X"}`, http.StatusPreconditionRequired, problemJSON(428,
			`this request must have an If-Match header with the ETag of your last read, e.g. If-Match: "3"; GET the resource to get it`, path)},
		{"stale If-Match", path, `"7"`, `{"name": "X"}`, http.StatusPreconditionFailed, problemJSON(412, versionMismatchDetail, path)},
		{"unknown event", unknown, `"1"`, `{"name": "X"}`, http.StatusNotFound, problemJSON(404, "event not found", unknown)},
		{"not a draft", eventPath(submitted), `"2"`, `{"name": "X"}`, http.StatusConflict,
			problemJSON(409, "event is not a draft: once submitted it changes through its lifecycle", eventPath(submitted))},
		{"null name", path, `"1"`, `{"name": null}`, http.StatusBadRequest, fieldProblems(path, "name", "is required")},
		{"hall_id can't change", path, `"1"`, `{"hall_id": "x"}`, http.StatusBadRequest, problemJSON(400, `unknown field "hall_id"`, path)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkProblem(t, patch(t, router, tt.path, tt.ifMatch, tt.body), tt.status, tt.want)
		})
	}
	if got := decodeMap(t, get(t, router, path)); got["version"] != float64(1) {
		t.Errorf("the event changed: %v", got)
	}
}

func TestDeleteEvent(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	layout := newActiveLayout(t, router, pool)
	draft := eventPath(postEvent(t, router, eventJSON(layout.ID, "Duman", 14)))
	announcedID := postEvent(t, router, eventJSON(layout.ID, "Cem Adrian", 20))
	if _, err := pool.Exec(t.Context(), `UPDATE events SET status = 'announced', submitted_at = now(),
		confirmed_at = now(), announced_at = now(), version = 2 WHERE id = $1`, announcedID); err != nil {
		t.Fatalf("announce: %v", err)
	}
	announced := eventPath(announcedID)

	checkProblem(t, sendIfMatch(t, router, http.MethodDelete, draft, `"2"`, "", ""), http.StatusPreconditionFailed,
		problemJSON(412, versionMismatchDetail, draft))
	if rec := sendIfMatch(t, router, http.MethodDelete, draft, "", "", ""); rec.Code != http.StatusPreconditionRequired {
		t.Errorf("without If-Match: got %d, want 428", rec.Code)
	}
	if rec := sendIfMatch(t, router, http.MethodDelete, draft, `"1"`, "", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE: got %d, want 204\n%s", rec.Code, rec.Body)
	}
	checkProblem(t, get(t, router, draft), http.StatusNotFound, problemJSON(404, "event not found", draft))

	checkProblem(t, sendIfMatch(t, router, http.MethodDelete, announced, `"2"`, "", ""), http.StatusConflict,
		problemJSON(409, "event is announced: cancel it instead", announced))
}

func TestEvent_DatabaseFailureIs500WithoutDetails(t *testing.T) {
	router, pool, logs := newVenueRouter(t)
	layout := newActiveLayout(t, router, pool)
	path := eventPath(postEvent(t, router, eventJSON(layout.ID, "Duman", 14)))
	pool.Close() // every query now fails; Close may be called again by the cleanup

	tests := []struct {
		name     string
		rec      *httptest.ResponseRecorder
		instance string
	}{
		{"POST", post(t, router, eventsPath, "application/json", eventJSON(layout.ID, "X", 20)), eventsPath},
		{"GET list", get(t, router, eventsPath), eventsPath},
		{"GET", get(t, router, path), path},
		{"PATCH", patch(t, router, path, `"1"`, `{"name": "X"}`), path},
		{"DELETE", sendIfMatch(t, router, http.MethodDelete, path, `"1"`, "", ""), path},
		{"submit", sendIfMatch(t, router, http.MethodPost, path+"/submit", `"1"`, "", ""), path + "/submit"},
		{"withdraw", sendIfMatch(t, router, http.MethodPost, path+"/withdraw", `"1"`, "", ""), path + "/withdraw"},
		{"cancel", sendIfMatch(t, router, http.MethodPost, path+"/cancel", `"1"`, "", ""), path + "/cancel"},
		{"confirm", sendIfMatch(t, router, http.MethodPost, path+"/confirm", `"1"`, "", ""), path + "/confirm"},
		{"announce", sendIfMatch(t, router, http.MethodPost, path+"/announce", `"1"`, "", ""), path + "/announce"},
		{"reschedule", sendIfMatch(t, router, http.MethodPost, path+"/reschedule", `"1"`, "application/json", `{}`),
			path + "/reschedule"},
		{"decline", sendIfMatch(t, router, http.MethodPost, path+"/decline", `"1"`, "application/json", `{"reason": "No"}`),
			path + "/decline"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkProblem(t, tt.rec, http.StatusInternalServerError, fmt.Sprintf(`{
				"type": "about:blank", "title": "Internal Server Error", "status": 500, "instance": %q
			}`, tt.instance))
		})
	}
	if !strings.Contains(logs.String(), "request failed") {
		t.Errorf("the error isn't logged:\n%s", logs.String())
	}
}

// The rules events bring to the venue tree, through the whole stack: each refusal is a 409 that
// says what to do instead.
func TestTreeRules_AreConflictsWithAWayOut(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	layout := newActiveLayout(t, router, pool)
	id := postEvent(t, router, eventJSON(layout.ID, "Duman", 14))
	layoutURL, hallURL := layoutPath(layout.ID), hallPath(layout.HallID)
	venueURL := venuesPath + "/" + func() string {
		var venueID string
		if err := pool.QueryRow(t.Context(), "SELECT venue_id FROM halls WHERE id = $1", layout.HallID).Scan(&venueID); err != nil {
			t.Fatalf("venue of the hall: %v", err)
		}
		return venueID
	}()

	// Any event, a draft too, keeps what it is in from being deleted.
	checkProblem(t, sendIfMatch(t, router, http.MethodDelete, layoutURL, `"2"`, "", ""), http.StatusConflict,
		problemJSON(409, "events are in it: archive it instead, or delete its draft events first", layoutURL))

	// Once the venue confirmed it, the event blocks going back to a draft, archiving while it is
	// ahead, and moving the venue.
	if _, err := pool.Exec(t.Context(), `UPDATE events SET status = 'confirmed', submitted_at = now(),
		confirmed_at = now(), version = 2 WHERE id = $1`, id); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	checkProblem(t, action(t, router, layoutURL, "deactivate", `"2"`), http.StatusConflict,
		problemJSON(409, "layout has events past the draft stage: it can't go back to a draft", layoutURL+"/deactivate"))
	checkProblem(t, action(t, router, hallURL, "archive", `"1"`), http.StatusConflict,
		problemJSON(409, "it has upcoming events: they must take place or be cancelled first", hallURL+"/archive"))
	checkProblem(t, patch(t, router, venueURL, `"1"`, `{"address": {"city": "Ankara"}}`), http.StatusConflict,
		problemJSON(409, "venue's address, location and time zone can't change: confirmed events are in it (a venue that moves is a new venue)", venueURL))
	if rec := patch(t, router, venueURL, `"1"`, `{"name": "Zorlu PSM – Sponsor Stage"}`); rec.Code != http.StatusOK {
		t.Errorf("rename the venue: got %d, want 200\n%s", rec.Code, rec.Body)
	}
}
