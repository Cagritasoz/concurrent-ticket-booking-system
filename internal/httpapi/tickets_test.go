package httpapi

import (
	"fmt"
	"net/http"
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
	block, floor          eventdb.Section
	seats                 []uuid.UUID // A-1, A-2, A-3
	stallsSeats, vipSeats string      // the URLs to put seats in each tier
	standingSeats         string      // the same for a standing tier "Pit"
}

func newSeatedEvent(t *testing.T, router http.Handler, pool *pgxpool.Pool) seatedEvent {
	t.Helper()
	layout := newSectionLayout(t, pool)
	var e seatedEvent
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

func TestAddSeats_LockedOnceAnnounced(t *testing.T) {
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
}

func TestAddSeats_DatabaseFailureIs500WithoutDetails(t *testing.T) {
	router, pool, logs := newVenueRouter(t)
	e := newSeatedEvent(t, router, pool)
	pool.Close() // every query now fails; Close may be called again by the cleanup

	for _, path := range []string{e.stallsSeats, e.stallsSeats + "/remove"} {
		checkProblem(t, post(t, router, path, "application/json", fmt.Sprintf(`{"section_ids": [%q]}`, e.block.ID)),
			http.StatusInternalServerError, fmt.Sprintf(`{
				"type": "about:blank", "title": "Internal Server Error", "status": 500, "instance": %q
			}`, path))
	}
	if !strings.Contains(logs.String(), "request failed") {
		t.Errorf("the error isn't logged:\n%s", logs.String())
	}
}
