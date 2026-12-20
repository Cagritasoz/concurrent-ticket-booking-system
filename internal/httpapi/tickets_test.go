package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// These tests go through the whole stack, like the tiers' (see newVenueRouter).

// seatedEvent is a draft event in an active layout with a seated section "Block 101" (row A,
// seats 1 to 3) and a standing "Floor", and its seated tiers Stalls and VIP.
type seatedEvent struct {
	eventID               string
	layout                eventdb.Layout // as inserted, a draft before activateThroughAPI
	block, floor          eventdb.Section
	seats                 []uuid.UUID // A-1, A-2, A-3
	stallsSeats, vipSeats string      // the URLs to put seats in each tier
	standingSeats         string      // the same for a standing tier "Pit"
}

func newSeatedEvent(t *testing.T, router http.Handler, pool *pgxpool.Pool) seatedEvent {
	t.Helper()
	layout := newSectionLayout(t, pool)
	e := seatedEvent{layout: layout}
	e.block = insertSectionRow(t, pool, eventdb.CreateSectionParams{LayoutID: layout.ID, Name: "Block 101", Kind: "seated", Position: 1})
	e.floor = insertSectionRow(t, pool, eventdb.CreateSectionParams{
		LayoutID: layout.ID, Name: "Floor", Kind: "standing", Capacity: new(int32(500)), Position: 2})
	rows, err := pool.Query(t.Context(), `INSERT INTO seats (section_id, row_label, seat_label, row_position, seat_position)
		SELECT $1, 'A', n::text, 1, n FROM generate_series(1, 3) AS n RETURNING id`, e.block.ID)
	if err != nil {
		t.Fatalf("insert seats: %v", err)
	}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan seat: %v", err)
		}
		e.seats = append(e.seats, id)
	}
	rows.Close()
	activateThroughAPI(t, router, layout.ID)

	e.eventID = postEvent(t, router, eventJSON(layout.ID, "Duman", 14))
	tiersURL := eventPath(e.eventID) + "/tiers"
	e.stallsSeats = postTier(t, router, tiersURL, `{"name": "Stalls", "kind": "seated"}`) + "/seats"
	e.vipSeats = postTier(t, router, tiersURL, `{"name": "VIP", "kind": "seated"}`) + "/seats"
	e.standingSeats = postTier(t, router, tiersURL, `{"name": "Pit", "kind": "standing"}`) + "/seats"
	return e
}

// ticketTiers returns how many tickets each tier of the event has, by tier name.
func ticketTiers(t *testing.T, pool *pgxpool.Pool, eventID string) map[string]int {
	t.Helper()
	rows, err := pool.Query(t.Context(), `SELECT tr.name, count(*) FROM tickets tk
		JOIN ticket_tiers tr ON tr.id = tk.tier_id WHERE tk.event_id = $1 GROUP BY tr.name`, eventID)
	if err != nil {
		t.Fatalf("count tickets: %v", err)
	}
	defer rows.Close()
	got := map[string]int{}
	for rows.Next() {
		var name string
		var n int
		if err := rows.Scan(&name, &n); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got[name] = n
	}
	return got
}

func TestAddSeats_CreatesAndMovesTickets(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	e := newSeatedEvent(t, router, pool)

	rec := post(t, router, e.stallsSeats, "application/json", fmt.Sprintf(`{"section_ids": [%q]}`, e.block.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("Block 101 in Stalls: got %d\n%s", rec.Code, rec.Body)
	}
	checkJSON(t, rec.Body.String(), `{"created": 3, "moved": 0}`)
	// Again: nothing new.
	checkJSON(t, post(t, router, e.stallsSeats, "application/json", fmt.Sprintf(`{"section_ids": [%q]}`, e.block.ID)).Body.String(),
		`{"created": 0, "moved": 0}`)

	// A-1 to VIP: refused without move, naming the seat...
	body := fmt.Sprintf(`{"seat_ids": [%q]}`, e.seats[0])
	checkProblem(t, post(t, router, e.vipSeats, "application/json", body), http.StatusConflict, problemJSON(409,
		`1 seats are in other tiers: Block 101 A-1 (Stalls): send "move": true to move them to this tier`, e.vipSeats))
	// ...and moved with it.
	rec = post(t, router, e.vipSeats, "application/json", fmt.Sprintf(`{"seat_ids": [%q], "move": true}`, e.seats[0]))
	checkJSON(t, rec.Body.String(), `{"created": 0, "moved": 1}`)
	if got := ticketTiers(t, pool, e.eventID); got["Stalls"] != 2 || got["VIP"] != 1 || len(got) != 2 {
		t.Errorf("tickets per tier: got %v, want Stalls 2, VIP 1", got)
	}
}

func TestRemoveSeats_TakesSeatsOutOfTheTier(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	e := newSeatedEvent(t, router, pool)
	post(t, router, e.stallsSeats, "application/json", fmt.Sprintf(`{"section_ids": [%q]}`, e.block.ID))

	// A-1 and A-2 out of Stalls, then again: nothing left to remove.
	body := fmt.Sprintf(`{"seat_ids": [%q, %q]}`, e.seats[0], e.seats[1])
	rec := post(t, router, e.stallsSeats+"/remove", "application/json", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("remove: got %d\n%s", rec.Code, rec.Body)
	}
	checkJSON(t, rec.Body.String(), `{"removed": 2}`)
	checkJSON(t, post(t, router, e.stallsSeats+"/remove", "application/json", body).Body.String(), `{"removed": 0}`)
	// A seat in another tier is left alone: VIP has none of Block 101.
	checkJSON(t, post(t, router, e.vipSeats+"/remove", "application/json", fmt.Sprintf(`{"section_ids": [%q]}`, e.block.ID)).Body.String(),
		`{"removed": 0}`)
	if got := ticketTiers(t, pool, e.eventID); got["Stalls"] != 1 || len(got) != 1 {
		t.Errorf("tickets per tier: got %v, want Stalls 1", got)
	}
}

func TestRemoveSeats_Refusals(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	e := newSeatedEvent(t, router, pool)
	post(t, router, e.stallsSeats, "application/json", fmt.Sprintf(`{"section_ids": [%q]}`, e.block.ID))
	remove := e.stallsSeats + "/remove"
	standing := e.standingSeats + "/remove"
	unknownTier := tiersPath + "/" + uuid.New().String() + "/seats/remove"
	block := fmt.Sprintf(`{"section_ids": [%q]}`, e.block.ID)

	for _, tt := range []struct {
		name, path, body string
		status           int
		want             string
	}{
		{"nothing selected", remove, `{}`, 400,
			fieldProblems(remove, "section_ids", "name at least one section or seat (section_ids or seat_ids)")},
		{"a standing section", remove, fmt.Sprintf(`{"section_ids": [%q]}`, e.floor.ID), 400,
			fieldProblems(remove, "section_ids", "not seated sections of the event's layout: "+e.floor.ID.String())},
		{"move isn't a field of removing", remove, `{"move": true}`, 400, problemJSON(400, `unknown field "move"`, remove)},
		{"a standing tier", standing, block, 409, problemJSON(409, "tier is standing: it is given places, not seats", standing)},
		{"an unknown tier", unknownTier, block, 404, problemJSON(404, "tier not found", unknownTier)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checkProblem(t, post(t, router, tt.path, "application/json", tt.body), tt.status, tt.want)
		})
	}
	if got := ticketTiers(t, pool, e.eventID); got["Stalls"] != 3 || len(got) != 1 {
		t.Errorf("tickets after refusals: got %v, want Stalls 3", got)
	}
}

func TestAddSeats_Refusals(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	e := newSeatedEvent(t, router, pool)
	unknownSeat := uuid.New()
	unknownTier := tiersPath + "/" + uuid.New().String() + "/seats"
	malformedTier := tiersPath + "/not-a-uuid/seats"
	block := fmt.Sprintf(`{"section_ids": [%q]}`, e.block.ID)

	for _, tt := range []struct {
		name, path, body string
		status           int
		want             string
	}{
		{"nothing selected", e.stallsSeats, `{}`, 400,
			fieldProblems(e.stallsSeats, "section_ids", "name at least one section or seat (section_ids or seat_ids)")},
		{"a standing section and an unknown seat", e.stallsSeats,
			fmt.Sprintf(`{"section_ids": [%q], "seat_ids": [%q]}`, e.floor.ID, unknownSeat), 400,
			fieldProblems(e.stallsSeats, "section_ids", "not seated sections of the event's layout: "+e.floor.ID.String(),
				"seat_ids", "not seats of the event's layout: "+unknownSeat.String())},
		{"an id that isn't a UUID", e.stallsSeats, `{"seat_ids": ["A-1"]}`, 400, ""},
		{"an unknown field", e.stallsSeats, `{"seats": []}`, 400, problemJSON(400, `unknown field "seats"`, e.stallsSeats)},
		{"a standing tier", e.standingSeats, block, 409,
			problemJSON(409, "tier is standing: it is given places, not seats", e.standingSeats)},
		{"an unknown tier", unknownTier, block, 404, problemJSON(404, "tier not found", unknownTier)},
		{"a malformed tier", malformedTier, block, 404, problemJSON(404, "tier not found", malformedTier)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := post(t, router, tt.path, "application/json", tt.body)
			if tt.want == "" {
				if rec.Code != tt.status {
					t.Errorf("got %d, want %d\n%s", rec.Code, tt.status, rec.Body)
				}
				return
			}
			checkProblem(t, rec, tt.status, tt.want)
		})
	}
	if got := ticketTiers(t, pool, e.eventID); len(got) != 0 {
		t.Errorf("tickets after refusals: got %v, want none", got)
	}
}

func TestTickets_LockedOnceAnnounced(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	e := newSeatedEvent(t, router, pool)
	if _, err := pool.Exec(t.Context(), `UPDATE events SET status = 'announced', submitted_at = now(),
		confirmed_at = now(), announced_at = now() WHERE id = $1`, e.eventID); err != nil {
		t.Fatalf("announce: %v", err)
	}
	const locked = "event has been announced: its tiers, ticket types, prices and tickets can't change"
	for _, path := range []string{e.stallsSeats, e.stallsSeats + "/remove"} {
		checkProblem(t, post(t, router, path, "application/json", fmt.Sprintf(`{"section_ids": [%q]}`, e.block.ID)),
			http.StatusConflict, problemJSON(409, locked, path))
	}
	places := strings.TrimSuffix(e.standingSeats, "/seats") + "/places/" + e.floor.ID.String()
	checkProblem(t, put(t, router, places, `{"places": 1}`), http.StatusConflict, problemJSON(409, locked, places))
}

func TestTickets_DatabaseFailureIs500WithoutDetails(t *testing.T) {
	router, pool, logs := newVenueRouter(t)
	e := newSeatedEvent(t, router, pool)
	pool.Close() // every query now fails; Close may be called again by the cleanup

	pit := strings.TrimSuffix(e.standingSeats, "/seats")
	block := fmt.Sprintf(`{"section_ids": [%q]}`, e.block.ID)
	for _, tt := range []struct {
		path string
		rec  *httptest.ResponseRecorder
	}{
		{e.stallsSeats, post(t, router, e.stallsSeats, "application/json", block)},
		{e.stallsSeats + "/remove", post(t, router, e.stallsSeats+"/remove", "application/json", block)},
		{pit + "/places/" + e.floor.ID.String(), put(t, router, pit+"/places/"+e.floor.ID.String(), `{"places": 1}`)},
		{pit + "/places", get(t, router, pit+"/places")},
		{eventPath(e.eventID) + "/tickets", get(t, router, eventPath(e.eventID)+"/tickets")},
	} {
		checkProblem(t, tt.rec, http.StatusInternalServerError, fmt.Sprintf(`{
			"type": "about:blank", "title": "Internal Server Error", "status": 500, "instance": %q
		}`, tt.path))
	}
	if !strings.Contains(logs.String(), "request failed") {
		t.Errorf("the error isn't logged:\n%s", logs.String())
	}
}

// put sends a PUT with a JSON body, as a client does.
func put(t *testing.T, router http.Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return sendIfMatch(t, router, http.MethodPut, path, "", "application/json", body)
}

func TestPlaces_SetAndList(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	e := newSeatedEvent(t, router, pool)
	pit := strings.TrimSuffix(e.standingSeats, "/seats")
	floor := pit + "/places/" + e.floor.ID.String()

	for _, step := range []struct{ body, want string }{
		{`{"places": 300}`, `{"places": 300, "created": 300, "deleted": 0}`},
		{`{"places": 300}`, `{"places": 300, "created": 0, "deleted": 0}`},
		{`{"places": 100}`, `{"places": 100, "created": 0, "deleted": 200}`},
	} {
		rec := put(t, router, floor, step.body)
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT %s: got %d\n%s", step.body, rec.Code, rec.Body)
		}
		checkJSON(t, rec.Body.String(), fmt.Sprintf(`{"section_id": %q, %s`, e.floor.ID, strings.TrimPrefix(step.want, "{")))
	}
	checkJSON(t, get(t, router, pit+"/places").Body.String(), fmt.Sprintf(
		`{"places": [{"section_id": %q, "section_name": "Floor", "capacity": 500, "places": 100}]}`, e.floor.ID))
	if got := ticketTiers(t, pool, e.eventID); got["Pit"] != 100 || len(got) != 1 {
		t.Errorf("tickets per tier: got %v, want Pit 100", got)
	}
}

func TestPlaces_Refusals(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	e := newSeatedEvent(t, router, pool)
	pit := strings.TrimSuffix(e.standingSeats, "/seats")
	stalls := strings.TrimSuffix(e.stallsSeats, "/seats")
	floor := pit + "/places/" + e.floor.ID.String()
	ga := postTier(t, router, eventPath(e.eventID)+"/tiers", `{"name": "General Admission", "kind": "standing"}`)
	put(t, router, ga+"/places/"+e.floor.ID.String(), `{"places": 300}`)
	paths := map[string]string{
		"seated tier":       stalls + "/places/" + e.floor.ID.String(),
		"seated section":    pit + "/places/" + e.block.ID.String(),
		"unknown section":   pit + "/places/" + uuid.New().String(),
		"malformed section": pit + "/places/not-a-uuid",
		"unknown tier":      tiersPath + "/" + uuid.New().String() + "/places/" + e.floor.ID.String(),
		"malformed tier":    tiersPath + "/not-a-uuid/places/" + e.floor.ID.String(),
	}

	for _, tt := range []struct {
		name, method, path, body string
		status                   int
		want                     string
	}{
		{"no places", http.MethodPut, floor, `{}`, 400, fieldProblems(floor, "places", "is required")},
		{"negative places", http.MethodPut, floor, `{"places": -1}`, 400, fieldProblems(floor, "places", "must be 0 or more")},
		{"an unknown field", http.MethodPut, floor, `{"seats": 1}`, 400, problemJSON(400, `unknown field "seats"`, floor)},
		{"over the capacity", http.MethodPut, floor, `{"places": 201}`, 409, problemJSON(409,
			"Floor holds 500: other tiers have 300 places in it, so this tier can have at most 200", floor)},
		{"a seated tier", http.MethodPut, paths["seated tier"], `{"places": 1}`, 409,
			problemJSON(409, "tier is seated: it is given seats, not places", paths["seated tier"])},
		{"a seated section", http.MethodPut, paths["seated section"], `{"places": 1}`, 409,
			problemJSON(409, "section is seated: it has seats, not places", paths["seated section"])},
		{"an unknown section", http.MethodPut, paths["unknown section"], `{"places": 1}`, 404,
			problemJSON(404, "section not found", paths["unknown section"])},
		{"a malformed section", http.MethodPut, paths["malformed section"], `{"places": 1}`, 404,
			problemJSON(404, "section not found", paths["malformed section"])},
		{"an unknown tier", http.MethodPut, paths["unknown tier"], `{"places": 1}`, 404,
			problemJSON(404, "tier not found", paths["unknown tier"])},
		{"a malformed tier", http.MethodPut, paths["malformed tier"], `{"places": 1}`, 404,
			problemJSON(404, "tier not found", paths["malformed tier"])},
		{"list a seated tier", http.MethodGet, stalls + "/places", "", 409,
			problemJSON(409, "tier is seated: it is given seats, not places", stalls+"/places")},
		{"list an unknown tier", http.MethodGet, tiersPath + "/" + e.eventID + "/places", "", 404,
			problemJSON(404, "tier not found", tiersPath+"/"+e.eventID+"/places")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checkProblem(t, sendIfMatch(t, router, tt.method, tt.path, "", "application/json", tt.body), tt.status, tt.want)
		})
	}
	if got := ticketTiers(t, pool, e.eventID); got["General Admission"] != 300 || len(got) != 1 {
		t.Errorf("tickets after refusals: got %v, want General Admission 300", got)
	}
}

func TestTickets_WholeSections(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	e := newSeatedEvent(t, router, pool)
	tiersURL := eventPath(e.eventID) + "/tiers"
	boxes := postTier(t, router, tiersURL, `{"name": "Boxes", "kind": "seated", "sold_as": "section"}`) + "/seats"
	block := fmt.Sprintf(`{"section_ids": [%q]}`, e.block.ID)

	// Single seats, in or out: a field error.
	single := fmt.Sprintf(`{"seat_ids": [%q]}`, e.seats[0])
	const wholeOnly = "the tier is sold as whole sections: name its sections in section_ids, not single seats"
	for _, path := range []string{boxes, boxes + "/remove"} {
		checkProblem(t, post(t, router, path, "application/json", single), http.StatusBadRequest,
			fieldProblems(path, "seat_ids", wholeOnly))
	}

	// The whole section: fine. One of its seats to VIP, even with move: the box would be split.
	checkJSON(t, post(t, router, boxes, "application/json", block).Body.String(), `{"created": 3, "moved": 0}`)
	checkProblem(t, post(t, router, e.vipSeats, "application/json", fmt.Sprintf(`{"seat_ids": [%q], "move": true}`, e.seats[0])),
		http.StatusConflict, problemJSON(409,
			"a section sold whole can't be shared with another tier: Block 101 (Boxes, VIP)", e.vipSeats))

	// A standing box, after Pit has places in the Floor.
	pit := strings.TrimSuffix(e.standingSeats, "/seats") + "/places/" + e.floor.ID.String()
	put(t, router, pit, `{"places": 10}`)
	box := postTier(t, router, tiersURL, `{"name": "Standing box", "kind": "standing", "sold_as": "section"}`) +
		"/places/" + e.floor.ID.String()
	checkProblem(t, put(t, router, box, `{"places": 5}`), http.StatusConflict, problemJSON(409,
		"a section sold whole can't be shared with another tier: Floor (Pit, Standing box)", box))

	if got := ticketTiers(t, pool, e.eventID); got["Boxes"] != 3 || got["Pit"] != 10 || len(got) != 2 {
		t.Errorf("tickets per tier: got %v, want Boxes 3, Pit 10", got)
	}
}

func TestTickets_BlockDeletesAndMoves(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	e := newSeatedEvent(t, router, pool)
	post(t, router, e.stallsSeats, "application/json", fmt.Sprintf(`{"seat_ids": [%q]}`, e.seats[0]))
	put(t, router, strings.TrimSuffix(e.standingSeats, "/seats")+"/places/"+e.floor.ID.String(), `{"places": 1}`)

	// Another active layout of the hall, for the event to move to.
	var theatre uuid.UUID
	if err := pool.QueryRow(t.Context(), `WITH l AS (INSERT INTO layouts (hall_id, name, status) VALUES ($1, 'Theatre', 'active') RETURNING id)
		INSERT INTO sections (layout_id, name, kind, capacity, position) SELECT id, 'Floor', 'standing', 500, 1 FROM l
		RETURNING layout_id`, e.layout.HallID).Scan(&theatre); err != nil {
		t.Fatalf("insert another layout: %v", err)
	}
	event := eventPath(e.eventID)
	checkProblem(t, patch(t, router, event, `"1"`, fmt.Sprintf(`{"layout_id": %q}`, theatre)), http.StatusConflict,
		problemJSON(409, "event has tickets: take them out of its tiers before moving it to another layout", event))

	// The layout a draft again, for its sections and seats to change.
	if _, err := pool.Exec(t.Context(), `UPDATE layouts SET status = 'draft' WHERE id = $1`, e.layout.ID); err != nil {
		t.Fatalf("deactivate: %v", err)
	}
	const sectionHas = "section has tickets: take its seats or places out of the events' tiers first"
	const seatsHave = "seats with tickets can't be deleted: take them out of the events' tiers first"
	rows := sectionPath(e.block.ID) + "/seats"
	for _, tt := range []struct {
		name, path, want string
		rec              *httptest.ResponseRecorder
	}{
		{"a seated section", sectionPath(e.block.ID), sectionHas,
			sendIfMatch(t, router, http.MethodDelete, sectionPath(e.block.ID), `"1"`, "", "")},
		{"a standing section", sectionPath(e.floor.ID), sectionHas,
			sendIfMatch(t, router, http.MethodDelete, sectionPath(e.floor.ID), `"1"`, "", "")},
		{"a seat", seatPath(e.seats[0]), seatsHave, sendIfMatch(t, router, http.MethodDelete, seatPath(e.seats[0]), `"1"`, "", "")},
		{"a row", rows, seatsHave, send(t, router, http.MethodDelete, rows+"?row=A", "", "")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checkProblem(t, tt.rec, http.StatusConflict, problemJSON(409, tt.want, tt.path))
		})
	}
	if got := ticketTiers(t, pool, e.eventID); got["Stalls"] != 1 || got["Pit"] != 1 || len(got) != 2 {
		t.Errorf("tickets after refusals: got %v, want Stalls 1, Pit 1", got)
	}
}

func TestEventTickets_ListsInPages(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	e := newSeatedEvent(t, router, pool)
	post(t, router, e.stallsSeats, "application/json", fmt.Sprintf(`{"section_ids": [%q]}`, e.block.ID))
	pit := strings.TrimSuffix(e.standingSeats, "/seats")
	put(t, router, pit+"/places/"+e.floor.ID.String(), `{"places": 2}`)
	stallsID := strings.TrimSuffix(strings.TrimPrefix(e.stallsSeats, tiersPath+"/"), "/seats")
	ticketsURL := eventPath(e.eventID) + "/tickets"

	// The first page in full: Block 101's seats in order, then the Floor, which has no seats.
	rec := get(t, router, ticketsURL+"?limit=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("first page: got %d\n%s", rec.Code, rec.Body)
	}
	page := decodeMap(t, rec)
	tickets := page["tickets"].([]any)
	seated := func(i int) string {
		return fmt.Sprintf(`{"id": %q, "kind": "seated", "status": "available", "tier_id": %q,
			"tier_name": "Stalls", "section_id": %q, "section_name": "Block 101", "seat_id": %q,
			"row_label": "A", "seat_label": "%d"}`,
			tickets[i].(map[string]any)["id"], stallsID, e.block.ID, e.seats[i], i+1)
	}
	checkJSON(t, rec.Body.String(), fmt.Sprintf(`{"tickets": [%s, %s], "next_cursor": %q}`,
		seated(0), seated(1), page["next_cursor"]))

	// The next pages, with the cursor: A-3 and a Floor place, then the last place.
	rec = get(t, router, ticketsURL+"?limit=2&cursor="+page["next_cursor"].(string))
	page = decodeMap(t, rec)
	tickets = page["tickets"].([]any)
	third, floor := tickets[0].(map[string]any), tickets[1].(map[string]any)
	if len(tickets) != 2 || third["seat_label"] != "3" || floor["section_name"] != "Floor" || page["next_cursor"] == nil {
		t.Fatalf("second page: got %s", rec.Body)
	}
	checkJSON(t, mustJSON(t, floor), fmt.Sprintf(`{"id": %q, "kind": "standing", "status": "available",
		"tier_id": %q, "tier_name": "Pit", "section_id": %q, "section_name": "Floor", "seat_id": null,
		"row_label": null, "seat_label": null}`, floor["id"], strings.TrimPrefix(pit, tiersPath+"/"), e.floor.ID))
	rec = get(t, router, ticketsURL+"?limit=2&cursor="+page["next_cursor"].(string))
	page = decodeMap(t, rec)
	if len(page["tickets"].([]any)) != 1 || page["next_cursor"] != nil {
		t.Errorf("last page: got %s, want one ticket and no next_cursor", rec.Body)
	}

	// Filters: a tier, a section, and one without tickets, which is an empty list.
	countOf := func(query string) int {
		t.Helper()
		rec := get(t, router, ticketsURL+"?"+query)
		if rec.Code != http.StatusOK {
			t.Fatalf("?%s: got %d\n%s", query, rec.Code, rec.Body)
		}
		return len(decodeMap(t, rec)["tickets"].([]any))
	}
	if n := countOf("tier_id=" + stallsID); n != 3 {
		t.Errorf("Stalls: got %d tickets, want 3", n)
	}
	if n := countOf("section_id=" + e.floor.ID.String()); n != 2 {
		t.Errorf("Floor: got %d tickets, want 2", n)
	}
	vipID := strings.TrimSuffix(strings.TrimPrefix(e.vipSeats, tiersPath+"/"), "/seats")
	checkJSON(t, get(t, router, ticketsURL+"?tier_id="+vipID).Body.String(), `{"tickets": [], "next_cursor": null}`)
}

func TestEventTickets_Refusals(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	e := newSeatedEvent(t, router, pool)
	ticketsURL := eventPath(e.eventID) + "/tickets"

	// Every unreadable parameter at once.
	checkProblem(t, get(t, router, ticketsURL+"?limit=x&cursor=!&tier_id=a&section_id=b"), http.StatusBadRequest,
		fieldProblems(ticketsURL, "limit", "must be a whole number between 1 and 500",
			"cursor", "must be the next_cursor of a previous page", "tier_id", "must be a UUID", "section_id", "must be a UUID"))
	checkProblem(t, get(t, router, ticketsURL+"?limit=501"), http.StatusBadRequest,
		fieldProblems(ticketsURL, "limit", "must be between 1 and 500"))
	for _, path := range []string{eventPath(uuid.New().String()) + "/tickets", eventPath("not-a-uuid") + "/tickets"} {
		checkProblem(t, get(t, router, path), http.StatusNotFound, problemJSON(404, "event not found", path))
	}
}

func TestEventTickets_DefaultPageIs100(t *testing.T) {
	router, pool, _ := newVenueRouter(t)
	e := newSeatedEvent(t, router, pool)
	put(t, router, strings.TrimSuffix(e.standingSeats, "/seats")+"/places/"+e.floor.ID.String(), `{"places": 101}`)

	page := decodeMap(t, get(t, router, eventPath(e.eventID)+"/tickets"))
	if n := len(page["tickets"].([]any)); n != 100 || page["next_cursor"] == nil {
		t.Errorf("without a limit: got %d tickets, next_cursor %v; want 100 and a next page", n, page["next_cursor"])
	}
}
