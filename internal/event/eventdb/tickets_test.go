package eventdb_test

import (
	"maps"
	"slices"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/platform/postgres"
)

// seatMap is a draft event in a layout with two seated sections and a standing one, its seated
// tiers Stalls and VIP and standing tier Pit, and a seat of another layout:
//
//	Block 101   row A: 1 2 3   row B: 1 2
//	Block 102   row A: 1 2
//	Floor       standing
type seatMap struct {
	pool              *pgxpool.Pool
	q                 *eventdb.Queries
	layout            eventdb.Layout
	event             eventdb.Event
	b101, b102, floor eventdb.Section
	seats             map[string]eventdb.Seat // by "101 A-1"
	stalls, vip, pit  eventdb.TicketTier
	foreignSection    eventdb.Section // a seated section of another layout
	foreignSeat       eventdb.Seat    // a seat of foreignSection
}

func newSeatMap(t *testing.T) seatMap {
	t.Helper()
	pool := newPool(t)
	q := eventdb.New(pool)
	m := seatMap{pool: pool, q: q, layout: newDraftLayout(t, pool), seats: map[string]eventdb.Seat{}}
	m.b101 = createSection(t, q, seated(m.layout.ID, "Block 101", 1))
	m.b102 = createSection(t, q, seated(m.layout.ID, "Block 102", 2))
	m.floor = createSection(t, q, standing(m.layout.ID, "Floor", 3))
	for _, s := range createSeats(t, q, seatRows(m.b101.ID, append(row("A", 1, 3), row("B", 2, 2)...)...)) {
		m.seats["101 "+s.RowLabel+"-"+s.SeatLabel] = s
	}
	for _, s := range createSeats(t, q, seatRows(m.b102.ID, row("A", 1, 2)...)) {
		m.seats["102 "+s.RowLabel+"-"+s.SeatLabel] = s
	}
	m.foreignSection = createSection(t, q, seated(newDraftLayout(t, pool).ID, "Elsewhere", 1))
	m.foreignSeat = createSeats(t, q, seatRows(m.foreignSection.ID, row("A", 1, 1)...))[0]

	m.event = createEvent(t, q, eventIn(m.layout, "Duman", 14))
	m.stalls = createTier(t, q, seatedTier(m.event.ID, "Stalls"))
	m.vip = createTier(t, q, seatedTier(m.event.ID, "VIP"))
	m.pit = createTier(t, q, tierIn(m.event.ID, "Pit")) // standing
	return m
}

// seatedTier returns the parameters of a minimal seated tier of the event.
func seatedTier(eventID uuid.UUID, name string) eventdb.CreateTierParams {
	p := tierIn(eventID, name)
	p.Kind = "seated"
	return p
}

// ids returns the ids of the seats with these keys ("101 A-1").
func (m seatMap) ids(keys ...string) []uuid.UUID {
	ids := make([]uuid.UUID, len(keys))
	for i, k := range keys {
		ids[i] = m.seats[k].ID
	}
	return ids
}

// create puts the seats of the sections and the single seats in the tier.
func (m seatMap) create(t *testing.T, tier eventdb.TicketTier, sections []uuid.UUID, seats []uuid.UUID) int64 {
	t.Helper()
	n, err := m.q.CreateSeatedTickets(t.Context(), eventdb.CreateSeatedTicketsParams{EventID: m.event.ID,
		TierID: tier.ID, LayoutID: m.layout.ID, SectionIds: sections, SeatIds: seats})
	if err != nil {
		t.Fatalf("CreateSeatedTickets in %s: %v", tier.Name, err)
	}
	return n
}

// tiersBySeat returns the tier name of every ticket of the event, by seat ("101 A-1").
func (m seatMap) tiersBySeat(t *testing.T, eventID uuid.UUID) map[string]string {
	t.Helper()
	rows, err := m.pool.Query(t.Context(), `
		SELECT right(sec.name, 3) || ' ' || s.row_label || '-' || s.seat_label, tt.name
		FROM tickets tk
		JOIN seats s ON s.id = tk.seat_id
		JOIN sections sec ON sec.id = tk.section_id
		JOIN ticket_tiers tt ON tt.id = tk.tier_id
		WHERE tk.event_id = $1`, eventID)
	if err != nil {
		t.Fatalf("read tickets: %v", err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var seat, tier string
		if err := rows.Scan(&seat, &tier); err != nil {
			t.Fatalf("scan ticket: %v", err)
		}
		got[seat] = tier
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read tickets: %v", err)
	}
	return got
}

// checkTickets fails the test unless the event's tickets are exactly want, tier name by seat.
func (m seatMap) checkTickets(t *testing.T, want map[string]string) {
	t.Helper()
	if got := m.tiersBySeat(t, m.event.ID); !maps.Equal(got, want) {
		t.Errorf("tickets by seat:\n got  %v\n want %v", got, want)
	}
}

// sortedIDs returns the ids sorted, to compare lists whose order doesn't matter.
func sortedIDs(ids []uuid.UUID) []string {
	s := make([]string, len(ids))
	for i, id := range ids {
		s[i] = id.String()
	}
	slices.Sort(s)
	return s
}

func TestListInvalidSeatedSections(t *testing.T) {
	m := newSeatMap(t)
	unknown := uuid.New()

	got, err := m.q.ListInvalidSeatedSections(t.Context(), eventdb.ListInvalidSeatedSectionsParams{
		LayoutID: m.layout.ID, SectionIds: []uuid.UUID{m.b101.ID, m.floor.ID, m.foreignSection.ID, unknown, m.b102.ID}})
	want := []uuid.UUID{m.floor.ID, m.foreignSection.ID, unknown} // standing, another layout's, none
	if err != nil || !slices.Equal(sortedIDs(got), sortedIDs(want)) {
		t.Errorf("got %v, %v; want %v", got, err, want)
	}
	if got, err := m.q.ListInvalidSeatedSections(t.Context(), eventdb.ListInvalidSeatedSectionsParams{
		LayoutID: m.layout.ID, SectionIds: []uuid.UUID{}}); err != nil || len(got) != 0 {
		t.Errorf("no sections: got %v, %v; want none", got, err)
	}
}

func TestListInvalidSeats(t *testing.T) {
	m := newSeatMap(t)
	unknown := uuid.New()

	got, err := m.q.ListInvalidSeats(t.Context(), eventdb.ListInvalidSeatsParams{
		LayoutID: m.layout.ID, SeatIds: []uuid.UUID{m.seats["101 A-1"].ID, m.foreignSeat.ID, unknown, m.seats["102 A-2"].ID}})
	want := []uuid.UUID{m.foreignSeat.ID, unknown}
	if err != nil || !slices.Equal(sortedIDs(got), sortedIDs(want)) {
		t.Errorf("got %v, %v; want %v", got, err, want)
	}
}

// A seat named both through its section and by itself counts once.
func TestCountSelectedSeats(t *testing.T) {
	m := newSeatMap(t)

	for _, tt := range []struct {
		name            string
		sections, seats []uuid.UUID
		want            int64
	}{
		{"a section", []uuid.UUID{m.b101.ID}, nil, 5},
		{"a section and seats, one of them in it", []uuid.UUID{m.b101.ID}, m.ids("101 A-1", "102 A-1"), 6},
		{"nothing", []uuid.UUID{}, []uuid.UUID{}, 0},
	} {
		got, err := m.q.CountSelectedSeats(t.Context(), eventdb.CountSelectedSeatsParams{SectionIds: tt.sections, SeatIds: tt.seats})
		if err != nil || got != tt.want {
			t.Errorf("%s: got %d, %v; want %d", tt.name, got, err, tt.want)
		}
	}
}

func TestCreateSeatedTickets(t *testing.T) {
	m := newSeatMap(t)

	if n := m.create(t, m.stalls, []uuid.UUID{m.b101.ID}, nil); n != 5 {
		t.Errorf("Block 101 in Stalls: created %d, want 5", n)
	}
	if n := m.create(t, m.stalls, []uuid.UUID{m.b101.ID}, nil); n != 0 {
		t.Errorf("the same again: created %d, want 0", n)
	}
	// 101 A-1 already has a ticket (in Stalls): skipped, not moved.
	if n := m.create(t, m.vip, nil, m.ids("101 A-1", "102 A-1")); n != 1 {
		t.Errorf("101 A-1 and 102 A-1 in VIP: created %d, want 1", n)
	}
	// Seats and sections of another layout are never selected.
	if n := m.create(t, m.vip, []uuid.UUID{m.foreignSection.ID}, []uuid.UUID{m.foreignSeat.ID}); n != 0 {
		t.Errorf("another layout's: created %d, want 0", n)
	}
	m.checkTickets(t, map[string]string{"101 A-1": "Stalls", "101 A-2": "Stalls", "101 A-3": "Stalls",
		"101 B-1": "Stalls", "101 B-2": "Stalls", "102 A-1": "VIP"})

	var kind, status string
	if err := m.pool.QueryRow(t.Context(), `SELECT kind, status FROM tickets WHERE seat_id = $1`,
		m.seats["102 A-1"].ID).Scan(&kind, &status); err != nil || kind != "seated" || status != "available" {
		t.Errorf("a new ticket: got %s, %s, %v; want seated, available", kind, status, err)
	}

	// A seat has one ticket per event, so another event in the layout gets its own.
	other := createEvent(t, m.q, eventIn(m.layout, "Duman, second night", 15))
	otherStalls := createTier(t, m.q, seatedTier(other.ID, "Stalls"))
	if n, err := m.q.CreateSeatedTickets(t.Context(), eventdb.CreateSeatedTicketsParams{EventID: other.ID,
		TierID: otherStalls.ID, LayoutID: m.layout.ID, SectionIds: []uuid.UUID{m.b101.ID}}); n != 5 || err != nil {
		t.Errorf("Block 101 in another event: created %d, %v; want 5", n, err)
	}
}

// The service checks the tier first; the foreign key is the last word.
func TestCreateSeatedTickets_TierMustBeSeatedAndTheEvents(t *testing.T) {
	m := newSeatMap(t)
	other := createEvent(t, m.q, eventIn(m.layout, "Duman, second night", 15))
	otherTier := createTier(t, m.q, seatedTier(other.ID, "Stalls"))

	for name, tier := range map[string]eventdb.TicketTier{"a standing tier": m.pit, "another event's tier": otherTier} {
		_, err := m.q.CreateSeatedTickets(t.Context(), eventdb.CreateSeatedTicketsParams{EventID: m.event.ID,
			TierID: tier.ID, LayoutID: m.layout.ID, SectionIds: []uuid.UUID{m.b101.ID}})
		if !postgres.IsForeignKeyViolation(err, "tickets_tier_id_fkey") {
			t.Errorf("%s: got %v, want a violation of tickets_tier_id_fkey", name, err)
		}
	}
}

func TestListSelectedSeatsInOtherTiers(t *testing.T) {
	m := newSeatMap(t)
	m.create(t, m.stalls, []uuid.UUID{m.b101.ID}, nil)
	m.create(t, m.vip, nil, m.ids("102 A-1"))

	list := func(tier eventdb.TicketTier, sections, seats []uuid.UUID, max int32) []eventdb.ListSelectedSeatsInOtherTiersRow {
		t.Helper()
		rows, err := m.q.ListSelectedSeatsInOtherTiers(t.Context(), eventdb.ListSelectedSeatsInOtherTiersParams{
			EventID: m.event.ID, TierID: tier.ID, SectionIds: sections, SeatIds: seats, MaxRows: max})
		if err != nil {
			t.Fatalf("ListSelectedSeatsInOtherTiers: %v", err)
		}
		return rows
	}

	// Block 101 for VIP: all 5 are in Stalls; the first 2 in seat-map order, with the total.
	got := list(m.vip, []uuid.UUID{m.b101.ID}, nil, 2)
	want := []eventdb.ListSelectedSeatsInOtherTiersRow{
		{SectionName: "Block 101", RowLabel: "A", SeatLabel: "1", TierName: "Stalls", Total: 5},
		{SectionName: "Block 101", RowLabel: "A", SeatLabel: "2", TierName: "Stalls", Total: 5},
	}
	if !slices.Equal(got, want) {
		t.Errorf("Block 101 for VIP:\n got  %+v\n want %+v", got, want)
	}
	// Seats in the requested tier itself, or in none, aren't conflicts.
	if got := list(m.stalls, []uuid.UUID{m.b101.ID}, m.ids("102 A-2"), 10); len(got) != 0 {
		t.Errorf("Block 101 and 102 A-2 for Stalls: got %+v, want none", got)
	}
	if got := list(m.stalls, nil, m.ids("102 A-1", "102 A-2"), 10); len(got) != 1 || got[0].TierName != "VIP" {
		t.Errorf("102 A-1 and A-2 for Stalls: got %+v, want 102 A-1 in VIP", got)
	}
}

func TestMoveSeatedTickets(t *testing.T) {
	m := newSeatMap(t)
	m.create(t, m.stalls, []uuid.UUID{m.b101.ID}, nil)

	move := func(tier eventdb.TicketTier, sections, seats []uuid.UUID) int64 {
		t.Helper()
		n, err := m.q.MoveSeatedTickets(t.Context(), eventdb.MoveSeatedTicketsParams{
			EventID: m.event.ID, TierID: tier.ID, SectionIds: sections, SeatIds: seats})
		if err != nil {
			t.Fatalf("MoveSeatedTickets: %v", err)
		}
		return n
	}
	// 102 A-1 has no ticket: moving creates nothing.
	if n := move(m.vip, nil, m.ids("101 A-1", "101 A-2", "102 A-1")); n != 2 {
		t.Errorf("to VIP: moved %d, want 2", n)
	}
	if n := move(m.vip, nil, m.ids("101 A-1", "101 A-2")); n != 0 {
		t.Errorf("to VIP again: moved %d, want 0", n)
	}
	if n := move(m.stalls, []uuid.UUID{m.b101.ID}, nil); n != 2 {
		t.Errorf("Block 101 back to Stalls: moved %d, want 2", n)
	}
	m.checkTickets(t, map[string]string{"101 A-1": "Stalls", "101 A-2": "Stalls", "101 A-3": "Stalls",
		"101 B-1": "Stalls", "101 B-2": "Stalls"})
}

func TestDeleteSeatedTickets_OnlyOfTheTier(t *testing.T) {
	m := newSeatMap(t)
	m.create(t, m.stalls, []uuid.UUID{m.b101.ID}, nil)
	m.create(t, m.vip, nil, m.ids("102 A-1"))
	if _, err := m.q.MoveSeatedTickets(t.Context(), eventdb.MoveSeatedTicketsParams{
		EventID: m.event.ID, TierID: m.vip.ID, SeatIds: m.ids("101 A-1")}); err != nil {
		t.Fatalf("MoveSeatedTickets: %v", err)
	}

	n, err := m.q.DeleteSeatedTickets(t.Context(), eventdb.DeleteSeatedTicketsParams{EventID: m.event.ID,
		TierID: m.stalls.ID, SectionIds: []uuid.UUID{m.b101.ID, m.b102.ID}})
	if err != nil || n != 4 {
		t.Errorf("Blocks 101 and 102 out of Stalls: deleted %d, %v; want 4", n, err)
	}
	m.checkTickets(t, map[string]string{"101 A-1": "VIP", "102 A-1": "VIP"})
}

// A tier or an event with tickets can only be deleted once its tickets are.
func TestDeleteTierAndEventTickets(t *testing.T) {
	m := newSeatMap(t)
	m.create(t, m.stalls, []uuid.UUID{m.b101.ID}, nil)
	m.create(t, m.vip, []uuid.UUID{m.b102.ID}, nil)
	other := createEvent(t, m.q, eventIn(m.layout, "Duman, second night", 15))
	otherStalls := createTier(t, m.q, seatedTier(other.ID, "Stalls"))
	if _, err := m.q.CreateSeatedTickets(t.Context(), eventdb.CreateSeatedTicketsParams{EventID: other.ID,
		TierID: otherStalls.ID, LayoutID: m.layout.ID, SectionIds: []uuid.UUID{m.b101.ID}}); err != nil {
		t.Fatalf("tickets of another event: %v", err)
	}

	if _, err := m.q.DeleteTier(t.Context(), eventdb.DeleteTierParams{ID: m.stalls.ID, Version: 1}); !postgres.IsForeignKeyViolation(err, "tickets_tier_id_fkey") {
		t.Fatalf("a tier with tickets: got %v, want a violation of tickets_tier_id_fkey", err)
	}
	if n, err := m.q.DeleteTierTickets(t.Context(), m.stalls.ID); n != 5 || err != nil {
		t.Errorf("DeleteTierTickets: got %d, %v; want 5", n, err)
	}
	if n, err := m.q.DeleteTier(t.Context(), eventdb.DeleteTierParams{ID: m.stalls.ID, Version: 1}); n != 1 || err != nil {
		t.Errorf("DeleteTier once empty: got %d, %v; want 1", n, err)
	}

	if n, err := m.q.DeleteEventTickets(t.Context(), m.event.ID); n != 2 || err != nil {
		t.Errorf("DeleteEventTickets: got %d, %v; want 2 (Block 102 in VIP)", n, err)
	}
	if n, err := m.q.DeleteEvent(t.Context(), eventdb.DeleteEventParams{ID: m.event.ID, Version: 1}); n != 1 || err != nil {
		t.Errorf("DeleteEvent once empty: got %d, %v; want 1", n, err)
	}
	if got := m.tiersBySeat(t, other.ID); len(got) != 5 {
		t.Errorf("the other event's tickets: got %v, want Block 101's 5", got)
	}
}
