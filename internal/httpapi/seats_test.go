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

// These tests go through the whole stack, like the section tests (see newVenueRouter).

// seatsOf returns the path to create, list and delete rows of the seats of this section.
func seatsOf(sectionID string) string { return sectionsPath + "/" + sectionID + "/seats" }

// seatPath is the URL of one seat.
func seatPath(id uuid.UUID) string { return seatsPath + "/" + id.String() }

const seatsPath = "/api/v1/admin/seats"

// newSeatSection stores a venue, a hall, a draft layout and a seated section, and returns the
// section.
func newSeatSection(t *testing.T, pool *pgxpool.Pool) eventdb.Section {
	t.Helper()
	return insertSectionRow(t, pool, eventdb.CreateSectionParams{
		LayoutID: newSectionLayout(t, pool).ID, Name: "Block 101", Kind: "seated", Position: 1,
	})
}

// seatsBody decodes a {"seats": [...]} response into "A1", "A2", ... and the seats themselves.
func seatsBody(t *testing.T, rec *httptest.ResponseRecorder) ([]string, []map[string]any) {
	t.Helper()
	var body struct {
		Seats []map[string]any `json:"seats"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v\n%s", err, rec.Body)
	}
	if body.Seats == nil {
		t.Fatalf("seats is null or missing, want a list:\n%s", rec.Body)
	}
	names := make([]string, len(body.Seats))
	for i, s := range body.Seats {
		names[i] = fmt.Sprint(s["row_label"], s["seat_label"])
	}
	return names, body.Seats
}

func TestCreateSeatRows_Returns201WithTheSeatsInOrder(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	section := newSeatSection(t, pool)
	path := seatsOf(section.ID.String())

	rec := post(t, router, path, "application/json", `{"rows": [
		{"label": "B", "position": 2, "seats": [
			{"label": "1", "position": 1, "type": "wheelchair"},
			{"label": "4", "position": 4, "restricted_view": true, "view_note": "Pillar"}
		]},
		{"label": "A", "position": 1, "range": {"from": 1, "to": 3}, "aisle": [1]}
	]}`)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status: got %d, want 201\n%s", rec.Code, rec.Body)
	}
	names, seats := seatsBody(t, rec)
	if strings.Join(names, ",") != "A1,A2,A3,B1,B4" {
		t.Errorf("seats: got %q, want A1, A2, A3, B1, B4", names)
	}
	// One seat in full: every field, the view note null where there is none.
	id := seats[0]["id"]
	checkJSON(t, mustJSON(t, seats[0]), fmt.Sprintf(`{
		"id": "%s", "section_id": "%s", "row_label": "A", "seat_label": "1", "row_position": 1,
		"seat_position": 1, "type": "standard", "restricted_view": false, "view_note": null,
		"aisle": true, "version": 1, "created_at": "%s", "updated_at": "%s"
	}`, id, section.ID, seats[0]["created_at"], seats[0]["updated_at"]))
	if seats[3]["type"] != "wheelchair" || seats[4]["view_note"] != "Pillar" {
		t.Errorf("B1 type %v, B4 view note %v; want wheelchair and Pillar", seats[3]["type"], seats[4]["view_note"])
	}

	// They are stored, and listed in the same order.
	listed, _ := seatsBody(t, get(t, router, path))
	if strings.Join(listed, ",") != strings.Join(names, ",") {
		t.Errorf("listed %q, want %q", listed, names)
	}
}

func TestCreateSeatRows_InvalidRowsAre400WithEveryProblem(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	section := newSeatSection(t, pool)
	path := seatsOf(section.ID.String())

	rec := post(t, router, path, "application/json", `{"rows": [
		{"label": "A", "position": 1, "range": {"from": 5, "to": 2}},
		{"label": "", "position": 2, "seats": [{"label": "1", "position": 1, "type": "vip"}]}
	]}`)

	checkProblem(t, rec, http.StatusBadRequest, fmt.Sprintf(`{
		"type": "about:blank", "title": "Bad Request", "status": 400,
		"detail": "the request has invalid fields; see errors", "instance": "%s",
		"errors": [
			{"field": "rows[0].range.to", "message": "must not be less than from"},
			{"field": "rows[1].label", "message": "is required"},
			{"field": "rows[1].seats[0].type", "message": "must be standard, wheelchair or companion"}
		]
	}`, path))
	if names, _ := seatsBody(t, get(t, router, path)); len(names) != 0 {
		t.Errorf("seats stored: %q, want none", names)
	}
}

func TestCreateSeatRows_Refusals(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	section := newSeatSection(t, pool)
	path := seatsOf(section.ID.String())
	body := `{"rows": [{"label": "A", "position": 1, "range": {"from": 1, "to": 3}}]}`

	for _, p := range []string{seatsOf(uuid.New().String()), seatsOf("not-a-uuid")} {
		checkProblem(t, post(t, router, p, "application/json", body), http.StatusNotFound, problemJSON(404, "section not found", p))
	}

	standing := insertSectionRow(t, pool, eventdb.CreateSectionParams{
		LayoutID: section.LayoutID, Name: "Floor", Kind: "standing", Capacity: new(int32(500)), Position: 2,
	})
	standingPath := seatsOf(standing.ID.String())
	checkProblem(t, post(t, router, standingPath, "application/json", body), http.StatusConflict,
		problemJSON(409, "section is standing: it has a capacity, not seats", standingPath))

	if rec := post(t, router, path, "application/json", body); rec.Code != http.StatusCreated {
		t.Fatalf("first create: got %d\n%s", rec.Code, rec.Body)
	}
	checkProblem(t, post(t, router, path, "application/json", body), http.StatusConflict,
		problemJSON(409, "another seat of this section is already at this row and seat position", path))
	checkProblem(t, post(t, router, path, "application/json",
		`{"rows": [{"label": "a", "position": 2, "seats": [{"label": "1", "position": 1}]}]}`), http.StatusConflict,
		problemJSON(409, "another seat of this section already has this row and seat label", path))

	// An active layout's seats don't change.
	activateThroughAPI(t, router, section.LayoutID)
	checkProblem(t, post(t, router, path, "application/json",
		`{"rows": [{"label": "Z", "position": 9, "range": {"from": 1, "to": 2}}]}`), http.StatusConflict,
		problemJSON(409, "layout is active: deactivate it first", path))
}

func TestCreateSeatRows_UnusableBodies(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	path := seatsOf(newSeatSection(t, pool).ID.String())

	tests := []struct {
		name   string
		body   string
		detail string
	}{
		{"range as a number", `{"rows": [{"label": "A", "position": 1, "range": 20}]}`, "rows[0].range must be an object"},
		{"unknown field in a row", `{"rows": [{"label": "A", "position": 1, "range": {"from": 1, "to": 2}, "kind": "x"}]}`,
			`unknown field "kind"`},
		{"seats as an object", `{"rows": [{"label": "A", "position": 1, "seats": {"from": 1, "to": 2}}]}`, "rows[0].seats must be an array"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkProblem(t, post(t, router, path, "application/json", tt.body), http.StatusBadRequest,
				problemJSON(400, tt.detail, path))
		})
	}
}

// A request can create 2,000 seats given one by one, which is larger than the usual 64 KiB, so
// this route has its own limit of 512 KiB.
func TestCreateSeatRows_HasItsOwnBodySizeLimit(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	path := seatsOf(newSeatSection(t, pool).ID.String())

	// 20 rows of 100 seats, each given with a type and a view note: about 190 KB.
	var rows []string
	for r := 1; r <= 20; r++ {
		var seats []string
		for s := 1; s <= 100; s++ {
			seats = append(seats, fmt.Sprintf(
				`{"label": "%d", "position": %d, "type": "standard", "restricted_view": true, "view_note": "Partial view of the stage"}`, s, s))
		}
		rows = append(rows, fmt.Sprintf(`{"label": "R%d", "position": %d, "seats": [%s]}`, r, r, strings.Join(seats, ",")))
	}
	body := `{"rows": [` + strings.Join(rows, ",") + `]}`
	if len(body) <= maxRequestBodyBytes {
		t.Fatalf("the body is %d bytes; the test needs one over the usual limit", len(body))
	}

	rec := post(t, router, path, "application/json", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("2,000 seats in %d bytes: got %d, want 201\n%.300s", len(body), rec.Code, rec.Body)
	}
	if names, _ := seatsBody(t, rec); len(names) != 2000 {
		t.Errorf("got %d seats, want 2000", len(names))
	}

	huge := `{"rows": [{"label": "A", "position": 1, "seats": [], "x": "` + strings.Repeat("a", maxSeatRowsBodyBytes) + `"}]}`
	checkProblem(t, post(t, router, path, "application/json", huge), http.StatusRequestEntityTooLarge,
		problemJSON(413, fmt.Sprintf("the request body must be at most %d bytes", maxSeatRowsBodyBytes), path))
}

func TestListSeats_Refusals(t *testing.T) {
	router, pool, _ := newVenueRouter(t)

	for _, p := range []string{seatsOf(uuid.New().String()), seatsOf("not-a-uuid")} {
		checkProblem(t, get(t, router, p), http.StatusNotFound, problemJSON(404, "section not found", p))
	}

	// A standing section can never have seats, so its list is a 409, not an empty list that
	// would invite a POST.
	standing := insertSectionRow(t, pool, eventdb.CreateSectionParams{
		LayoutID: newSectionLayout(t, pool).ID, Name: "Floor", Kind: "standing", Capacity: new(int32(500)), Position: 1,
	})
	path := seatsOf(standing.ID.String())
	checkProblem(t, get(t, router, path), http.StatusConflict,
		problemJSON(409, "section is standing: it has a capacity, not seats", path))
}

func TestGetSeat_ReturnsTheSeatWithItsETagOr404(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	seat := insertSeat(t, pool, newSeatSection(t, pool).ID)

	rec := get(t, router, seatPath(seat.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200\n%s", rec.Code, rec.Body)
	}
	checkETag(t, rec, `"1"`)
	if !strings.Contains(rec.Body.String(), `"row_label":"A"`) {
		t.Errorf("body: %s", rec.Body)
	}

	for _, p := range []string{seatPath(uuid.New()), seatsPath + "/not-a-uuid"} {
		checkProblem(t, get(t, router, p), http.StatusNotFound, problemJSON(404, "seat not found", p))
	}
}

func TestPatchSeat_ChangesOnlyTheSentFields(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	seat := insertSeat(t, pool, newSeatSection(t, pool).ID)

	rec := patch(t, router, seatPath(seat.ID), `"1"`, `{"type": "companion", "restricted_view": true, "view_note": "Pillar"}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200\n%s", rec.Code, rec.Body)
	}
	checkETag(t, rec, `"2"`)
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if got["row_label"] != "A" || got["seat_label"] != "1" || got["type"] != "companion" ||
		got["restricted_view"] != true || got["view_note"] != "Pillar" || got["version"] != float64(2) {
		t.Errorf("got %v; want A1 kept, companion, restricted with the note, version 2", got)
	}

	// view_note is the one field null clears.
	rec = patch(t, router, seatPath(seat.ID), `"2"`, `{"view_note": null}`)
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("clear the note: got %d\n%s", rec.Code, rec.Body)
	}
	if got["view_note"] != nil || got["restricted_view"] != true {
		t.Errorf("got %v; want no note, still restricted", got)
	}
}

func TestPatchSeat_Refusals(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	section := newSeatSection(t, pool)
	seat := insertSeat(t, pool, section.ID)
	if rec := post(t, router, seatsOf(section.ID.String()), "application/json",
		`{"rows": [{"label": "B", "position": 2, "range": {"from": 1, "to": 1}}]}`); rec.Code != http.StatusCreated {
		t.Fatalf("create B1: got %d\n%s", rec.Code, rec.Body)
	}
	path := seatPath(seat.ID)
	unknown := seatPath(uuid.New())

	tests := []struct {
		name    string
		path    string
		ifMatch string
		body    string
		status  int
		want    string
	}{
		{"without If-Match", path, "", `{"aisle": true}`, http.StatusPreconditionRequired, problemJSON(428,
			`this request must have an If-Match header with the ETag of your last read, e.g. If-Match: "3"; GET the resource to get it`, path)},
		{"stale If-Match", path, `"7"`, `{"aisle": true}`, http.StatusPreconditionFailed, problemJSON(412, versionMismatchDetail, path)},
		{"unknown seat", unknown, `"1"`, `{"aisle": true}`, http.StatusNotFound, problemJSON(404, "seat not found", unknown)},
		{"position of seat B1", path, `"1"`, `{"row_position": 2}`, http.StatusConflict,
			problemJSON(409, "another seat of this section is already at this row and seat position", path)},
		{"section_id can't change", path, `"1"`, `{"section_id": "x"}`, http.StatusBadRequest,
			problemJSON(400, `unknown field "section_id"`, path)},
		{"a note without a restricted view", path, `"1"`, `{"view_note": "Pillar"}`, http.StatusBadRequest, fmt.Sprintf(`{
			"type": "about:blank", "title": "Bad Request", "status": 400,
			"detail": "the request has invalid fields; see errors", "instance": "%s",
			"errors": [{"field": "view_note", "message": "must be left out unless restricted_view is true"}]
		}`, path)},
		// null would be read as the zero value, changing the seat silently; only view_note can
		// be cleared.
		{"null for fields that can't be empty", path, `"1"`, `{"type": null, "aisle": null, "row_position": null}`,
			http.StatusBadRequest, fmt.Sprintf(`{
			"type": "about:blank", "title": "Bad Request", "status": 400,
			"detail": "the request has invalid fields; see errors", "instance": "%s",
			"errors": [
				{"field": "row_position", "message": "must not be null; leave it out to keep it"},
				{"field": "type", "message": "must not be null; leave it out to keep it"},
				{"field": "aisle", "message": "must not be null; leave it out to keep it"}
			]
		}`, path)},
		{"an empty type", path, `"1"`, `{"type": ""}`, http.StatusBadRequest, fmt.Sprintf(`{
			"type": "about:blank", "title": "Bad Request", "status": 400,
			"detail": "the request has invalid fields; see errors", "instance": "%s",
			"errors": [{"field": "type", "message": "must be standard, wheelchair or companion"}]
		}`, path)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkProblem(t, patch(t, router, tt.path, tt.ifMatch, tt.body), tt.status, tt.want)
		})
	}
	if rec := get(t, router, path); !strings.Contains(rec.Body.String(), `"version":1`) {
		t.Errorf("the seat changed: %s", rec.Body)
	}
}

func TestDeleteSeat_Returns204AndTheSeatIsGone(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	path := seatPath(insertSeat(t, pool, newSeatSection(t, pool).ID).ID)

	checkProblem(t, sendIfMatch(t, router, http.MethodDelete, path, `"2"`, "", ""), http.StatusPreconditionFailed,
		problemJSON(412, versionMismatchDetail, path))
	if rec := sendIfMatch(t, router, http.MethodDelete, path, `"1"`, "", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE: got %d, want 204\n%s", rec.Code, rec.Body)
	}
	checkProblem(t, get(t, router, path), http.StatusNotFound, problemJSON(404, "seat not found", path))
}

func TestDeleteSeatRow_Returns204AndOnlyThatRowIsGone(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	section := newSeatSection(t, pool)
	path := seatsOf(section.ID.String())
	if rec := post(t, router, path, "application/json", `{"rows": [
		{"label": "A", "position": 1, "range": {"from": 1, "to": 3}},
		{"label": "B", "position": 2, "range": {"from": 1, "to": 2}}
	]}`); rec.Code != http.StatusCreated {
		t.Fatalf("create: got %d\n%s", rec.Code, rec.Body)
	}

	// No If-Match: a row isn't one seat's version.
	if rec := send(t, router, http.MethodDelete, path+"?row=a", "", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE row a: got %d, want 204\n%s", rec.Code, rec.Body)
	}
	if names, _ := seatsBody(t, get(t, router, path)); strings.Join(names, ",") != "B1,B2" {
		t.Errorf("seats left: got %q, want B1, B2", names)
	}

	checkProblem(t, send(t, router, http.MethodDelete, path+"?row=A", "", ""), http.StatusNotFound,
		problemJSON(404, "row not found in this section", path))
	checkProblem(t, send(t, router, http.MethodDelete, path, "", ""), http.StatusBadRequest, fmt.Sprintf(`{
		"type": "about:blank", "title": "Bad Request", "status": 400,
		"detail": "the request has invalid fields; see errors", "instance": "%s",
		"errors": [{"field": "row", "message": "is required"}]
	}`, path))
}

// Activating a layout needs a seat in every seated section, and the 409 names the empty ones.
func TestActivateLayout_WithAnEmptySeatedSectionIs409(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	section := newSeatSection(t, pool)
	insertSectionRow(t, pool, eventdb.CreateSectionParams{LayoutID: section.LayoutID, Name: "Balcony", Kind: "seated", Position: 2})
	path := layoutPath(section.LayoutID)

	checkProblem(t, action(t, router, path, "activate", `"1"`), http.StatusConflict, problemJSON(409,
		"layout has seated sections without seats: add seats to Block 101, Balcony before activating it", path+"/activate"))
}

func TestSeat_DatabaseFailureIs500WithoutDetails(t *testing.T) {
	router, pool, logs := newVenueRouter(t)
	section := newSeatSection(t, pool)
	seat := insertSeat(t, pool, section.ID)
	rows, path := seatsOf(section.ID.String()), seatPath(seat.ID)
	pool.Close() // every query now fails; Close may be called again by the cleanup

	tests := []struct {
		name     string
		rec      *httptest.ResponseRecorder
		instance string
	}{
		{"POST rows", post(t, router, rows, "application/json", `{"rows": [{"label": "B", "position": 2, "range": {"from": 1, "to": 2}}]}`), rows},
		{"GET list", get(t, router, rows), rows},
		{"DELETE row", send(t, router, http.MethodDelete, rows+"?row=A", "", ""), rows},
		{"GET", get(t, router, path), path},
		{"PATCH", patch(t, router, path, `"1"`, `{"aisle": true}`), path},
		{"DELETE", sendIfMatch(t, router, http.MethodDelete, path, `"1"`, "", ""), path},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkProblem(t, tt.rec, http.StatusInternalServerError, fmt.Sprintf(`{
				"type": "about:blank", "title": "Internal Server Error", "status": 500, "instance": "%s"
			}`, tt.instance))
		})
	}
	if !strings.Contains(logs.String(), "request failed") {
		t.Errorf("the error isn't logged:\n%s", logs.String())
	}
}

// mustJSON encodes v as JSON, for comparing part of a response with checkJSON.
func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	return string(b)
}
