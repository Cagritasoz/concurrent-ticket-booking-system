package event_test

import (
	"errors"
	"maps"
	"reflect"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
)

// ticketTree is an active layout with two seated sections and a standing one, a draft event in
// it with seated tiers Stalls and VIP and standing tier Pit, and the services to work on them:
//
//	Block 101   row A: 1 2 3   row B: 1 2
//	Block 102   row A: 1 2
//	Floor       standing
type ticketTree struct {
	eventTree
	tiers            *event.TierService
	tickets          *event.TicketService
	event            event.Event
	b101, b102       event.Section
	floor            event.Section
	seats            map[string]event.Seat // by "101 A-1"
	stalls, vip, pit event.Tier
}

func newTicketTree(t *testing.T) ticketTree {
	t.Helper()
	st := newSectionTree(t)
	tt := ticketTree{seats: map[string]event.Seat{}}
	tt.b101 = createSection(t, st, block("Block 101"))
	tt.b102 = createSection(t, st, block("Block 102"))
	tt.floor = createSection(t, st, floor("Floor"))
	seatService := event.NewSeatService(st.pool)
	for prefix, rows := range map[string]struct {
		section event.Section
		rows    []event.SeatRowInput
	}{
		"101": {tt.b101, []event.SeatRowInput{rangeRow("A", 1, 1, 3), rangeRow("B", 2, 1, 2)}},
		"102": {tt.b102, []event.SeatRowInput{rangeRow("A", 1, 1, 2)}},
	} {
		seats, err := seatService.CreateRows(t.Context(), rows.section.ID, rows.rows)
		if err != nil {
			t.Fatalf("CreateRows in %s: %v", rows.section.Name, err)
		}
		for _, s := range seats {
			tt.seats[prefix+" "+s.RowLabel+"-"+s.SeatLabel] = s
		}
	}
	st.layout = activate(t, st)

	tt.eventTree = eventTree{sectionTree: st, events: event.NewEventService(st.pool)}
	tt.tiers, tt.tickets = event.NewTierService(st.pool), event.NewTicketService(st.pool)
	tt.event = addEvent(t, tt.eventTree, show(st.layout.ID, "Duman", 14))
	tt.stalls = tt.addTier(t, "Stalls", event.TierSeated)
	tt.vip = tt.addTier(t, "VIP", event.TierSeated)
	tt.pit = tt.addTier(t, "Pit", event.TierStanding)
	return tt
}

func (tt ticketTree) addTier(t *testing.T, name string, kind event.TierKind) event.Tier {
	t.Helper()
	tier, err := tt.tiers.Create(t.Context(), tt.event.ID, event.TierInput{Name: name, Kind: kind, SoldAs: event.SoldAsSeat})
	if err != nil {
		t.Fatalf("Create tier %q: %v", name, err)
	}
	return tier
}

// ids returns the ids of the seats with these keys ("101 A-1").
func (tt ticketTree) ids(keys ...string) []uuid.UUID {
	ids := make([]uuid.UUID, len(keys))
	for i, k := range keys {
		ids[i] = tt.seats[k].ID
	}
	return ids
}

// sections is a selection of whole sections.
func sections(s ...event.Section) event.SeatSelection {
	var sel event.SeatSelection
	for _, section := range s {
		sel.SectionIDs = append(sel.SectionIDs, section.ID)
	}
	return sel
}

// add puts the selected seats in the tier and fails the test on an error.
func (tt ticketTree) add(t *testing.T, tier event.Tier, sel event.SeatSelection, move bool) event.AddedSeats {
	t.Helper()
	added, err := tt.tickets.AddSeats(t.Context(), tier.ID, sel, move)
	if err != nil {
		t.Fatalf("AddSeats to %s: %v", tier.Name, err)
	}
	return added
}

// remove takes the selected seats out of the tier and fails the test on an error.
func (tt ticketTree) remove(t *testing.T, tier event.Tier, sel event.SeatSelection) int {
	t.Helper()
	removed, err := tt.tickets.RemoveSeats(t.Context(), tier.ID, sel)
	if err != nil {
		t.Fatalf("RemoveSeats from %s: %v", tier.Name, err)
	}
	return removed
}

// ticketsBySeat returns the tier name of every ticket of the event, by seat ("101 A-1").
func (tt ticketTree) ticketsBySeat(t *testing.T) map[string]string {
	t.Helper()
	rows, err := tt.pool.Query(t.Context(), `
		SELECT right(sec.name, 3) || ' ' || s.row_label || '-' || s.seat_label, tr.name
		FROM tickets tk
		JOIN seats s ON s.id = tk.seat_id
		JOIN sections sec ON sec.id = tk.section_id
		JOIN ticket_tiers tr ON tr.id = tk.tier_id
		WHERE tk.event_id = $1`, tt.event.ID)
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
func (tt ticketTree) checkTickets(t *testing.T, want map[string]string) {
	t.Helper()
	if got := tt.ticketsBySeat(t); !maps.Equal(got, want) {
		t.Errorf("tickets by seat:\n got  %v\n want %v", got, want)
	}
}

func TestTicketServiceAddSeats_OneTicketPerSeat(t *testing.T) {
	tt := newTicketTree(t)

	// A whole section and a single seat of another.
	sel := sections(tt.b101)
	sel.SeatIDs = tt.ids("102 A-1")
	if got := tt.add(t, tt.stalls, sel, false); got != (event.AddedSeats{Created: 6}) {
		t.Errorf("Block 101 and 102 A-1 in Stalls: got %+v, want 6 created", got)
	}
	// The same again changes nothing; a seat named twice counts once.
	sel.SeatIDs = tt.ids("102 A-1", "101 A-1")
	if got := tt.add(t, tt.stalls, sel, false); got != (event.AddedSeats{}) {
		t.Errorf("the same again: got %+v, want nothing", got)
	}
	tt.add(t, tt.vip, event.SeatSelection{SeatIDs: tt.ids("102 A-2")}, false)
	tt.checkTickets(t, map[string]string{"101 A-1": "Stalls", "101 A-2": "Stalls", "101 A-3": "Stalls",
		"101 B-1": "Stalls", "101 B-2": "Stalls", "102 A-1": "Stalls", "102 A-2": "VIP"})
}

// Without move, a seat in another tier refuses the whole request; with it, the seat moves.
func TestTicketServiceAddSeats_SeatsInOtherTiers(t *testing.T) {
	tt := newTicketTree(t)
	tt.add(t, tt.stalls, sections(tt.b101), false)

	sel := event.SeatSelection{SeatIDs: tt.ids("101 A-1", "101 A-2", "102 A-1")}
	_, err := tt.tickets.AddSeats(t.Context(), tt.vip.ID, sel, false)
	var conflict *event.SeatsInOtherTiersError
	if !errors.As(err, &conflict) || conflict.Total != 2 ||
		!reflect.DeepEqual(conflict.Seats, []string{"Block 101 A-1 (Stalls)", "Block 101 A-2 (Stalls)"}) {
		t.Fatalf("without move: got %v, want 101 A-1 and A-2 in Stalls", err)
	}
	// Refused as a whole: 102 A-1, free, wasn't added either.
	stallsOnly := map[string]string{"101 A-1": "Stalls", "101 A-2": "Stalls", "101 A-3": "Stalls",
		"101 B-1": "Stalls", "101 B-2": "Stalls"}
	tt.checkTickets(t, stallsOnly)

	if got := tt.add(t, tt.vip, sel, true); got != (event.AddedSeats{Created: 1, Moved: 2}) {
		t.Errorf("with move: got %+v, want 1 created and 2 moved", got)
	}
	tt.checkTickets(t, map[string]string{"101 A-1": "VIP", "101 A-2": "VIP", "101 A-3": "Stalls",
		"101 B-1": "Stalls", "101 B-2": "Stalls", "102 A-1": "VIP"})
}

func TestTicketServiceAddSeats_Refusals(t *testing.T) {
	tt := newTicketTree(t)
	unknown := uuid.New()
	bad := event.SeatSelection{SectionIDs: []uuid.UUID{tt.b101.ID, tt.floor.ID}, SeatIDs: []uuid.UUID{unknown}}

	add := func(tierID uuid.UUID, sel event.SeatSelection) error {
		_, err := tt.tickets.AddSeats(t.Context(), tierID, sel, false)
		return err
	}
	for _, c := range []struct {
		name string
		err  error
		want error
	}{
		{"an unknown tier", add(uuid.New(), sections(tt.b101)), event.ErrTierNotFound},
		{"a standing tier", add(tt.pit.ID, sections(tt.b101)), event.ErrTierNotSeated},
	} {
		if !errors.Is(c.err, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, c.err, c.want)
		}
	}

	var invalid *event.ValidationError
	if err := add(tt.stalls.ID, event.SeatSelection{}); !errors.As(err, &invalid) ||
		len(invalid.Fields) != 1 || invalid.Fields[0].Field != "section_ids" {
		t.Errorf("nothing selected: got %v, want a field error on section_ids", err)
	}
	// The standing section and the unknown seat are named, on both fields at once.
	err := add(tt.stalls.ID, bad)
	want := []event.FieldError{
		{Field: "section_ids", Message: "not seated sections of the event's layout: " + tt.floor.ID.String()},
		{Field: "seat_ids", Message: "not seats of the event's layout: " + unknown.String()},
	}
	if !errors.As(err, &invalid) || !reflect.DeepEqual(invalid.Fields, want) {
		t.Errorf("bad ids: got %v, want %v", err, want)
	}
	tt.checkTickets(t, map[string]string{})
}

// Tickets are only created in an active layout, and only until the event is announced.
func TestTicketServiceAddSeats_NeedsAnActiveLayoutAndAnEventNotAnnounced(t *testing.T) {
	t.Run("layout deactivated", func(t *testing.T) {
		tt := newTicketTree(t)
		if _, err := tt.layouts.Deactivate(t.Context(), tt.layout.ID, tt.layout.Version); err != nil {
			t.Fatalf("Deactivate: %v", err)
		}
		if _, err := tt.tickets.AddSeats(t.Context(), tt.stalls.ID, sections(tt.b101), false); !errors.Is(err, event.ErrLayoutNotActive) {
			t.Errorf("got %v, want ErrLayoutNotActive", err)
		}
	})
	t.Run("event announced", func(t *testing.T) {
		tt := newTicketTree(t)
		setStatus(t, tt.eventTree, tt.event.ID, event.EventAnnounced)
		if _, err := tt.tickets.AddSeats(t.Context(), tt.stalls.ID, sections(tt.b101), false); !errors.Is(err, event.ErrTicketSetupLocked) {
			t.Errorf("got %v, want ErrTicketSetupLocked", err)
		}
	})
}

// CountSelectedSeats refuses a request over the limit, adding or removing, before anything is
// written.
func TestTicketService_AtMostMaxTicketsPerRequest(t *testing.T) {
	tt := newTicketTree(t)
	// A seated section of the active layout with one seat more than the limit, inserted with plain
	// SQL (the seat service creates rows of up to a few hundred seats).
	var big uuid.UUID
	if err := tt.pool.QueryRow(t.Context(), `INSERT INTO sections (layout_id, name, kind, position)
		VALUES ($1, 'Big', 'seated', 9) RETURNING id`, tt.layout.ID).Scan(&big); err != nil {
		t.Fatalf("insert section: %v", err)
	}
	if _, err := tt.pool.Exec(t.Context(), `INSERT INTO seats (section_id, row_label, seat_label, row_position, seat_position)
		SELECT $1, 'R' || n / 1000 + 1, (n % 1000 + 1)::text, n / 1000 + 1, n % 1000 + 1
		FROM generate_series(0, $2 - 1) AS n`, big, event.MaxTicketsPerRequest+1); err != nil {
		t.Fatalf("insert seats: %v", err)
	}

	sel := event.SeatSelection{SectionIDs: []uuid.UUID{big}}
	_, addErr := tt.tickets.AddSeats(t.Context(), tt.stalls.ID, sel, false)
	_, removeErr := tt.tickets.RemoveSeats(t.Context(), tt.stalls.ID, sel)
	for name, err := range map[string]error{"add": addErr, "remove": removeErr} {
		var tooMany *event.TooManyTicketsError
		if !errors.As(err, &tooMany) || tooMany.Seats != event.MaxTicketsPerRequest+1 {
			t.Errorf("%s: got %v, want TooManyTicketsError for %d seats", name, err, event.MaxTicketsPerRequest+1)
		}
	}
	tt.checkTickets(t, map[string]string{})
}

// Two admins put the same section in two tiers at once. The event's lock makes one wait for the
// other, so one wins and the other sees its tickets: never seats split between the two.
func TestTicketServiceAddSeats_ConcurrentRequestsForOneSection(t *testing.T) {
	tt := newTicketTree(t)
	tiers := []event.Tier{tt.stalls, tt.vip}
	errs := make([]error, len(tiers))
	var wg sync.WaitGroup
	for i, tier := range tiers {
		wg.Go(func() { _, errs[i] = tt.tickets.AddSeats(t.Context(), tier.ID, sections(tt.b101), false) })
	}
	wg.Wait()

	var winner string
	for i, err := range errs {
		var conflict *event.SeatsInOtherTiersError
		switch {
		case err == nil:
			winner = tiers[i].Name
		case !errors.As(err, &conflict) || conflict.Total != 5:
			t.Errorf("%s: got %v, want nil or all 5 seats in the other tier", tiers[i].Name, err)
		}
	}
	got := tt.ticketsBySeat(t)
	if winner == "" || len(got) != 5 {
		t.Fatalf("got winner %q and tickets %v, want one tier with all of Block 101", winner, got)
	}
	for seat, tier := range got {
		if tier != winner {
			t.Errorf("%s is in %s, want %s", seat, tier, winner)
		}
	}
}

// Removing takes the selected seats out of this tier only: seats in another tier, or in none, are
// left alone, and a repeated request removes nothing. The freed seats can go to another tier.
func TestTicketServiceRemoveSeats_TakesSeatsOutOfTheTier(t *testing.T) {
	tt := newTicketTree(t)
	tt.add(t, tt.stalls, sections(tt.b101), false)
	tt.add(t, tt.vip, event.SeatSelection{SeatIDs: tt.ids("102 A-1")}, false)

	// Block 101 A row, and all of Block 102: 102 A-1 is in VIP and 102 A-2 in no tier.
	sel := sections(tt.b102)
	sel.SeatIDs = tt.ids("101 A-1", "101 A-2", "101 A-3")
	if got := tt.remove(t, tt.stalls, sel); got != 3 {
		t.Errorf("remove: got %d, want 3", got)
	}
	if got := tt.remove(t, tt.stalls, sel); got != 0 {
		t.Errorf("the same again: got %d, want 0", got)
	}
	tt.checkTickets(t, map[string]string{"101 B-1": "Stalls", "101 B-2": "Stalls", "102 A-1": "VIP"})

	// The freed seats are in no tier: VIP takes them without "move".
	if got := tt.add(t, tt.vip, event.SeatSelection{SeatIDs: tt.ids("101 A-1")}, false); got != (event.AddedSeats{Created: 1}) {
		t.Errorf("add a freed seat: got %+v, want 1 created", got)
	}
}

// Removing doesn't need an active layout: it frees a draft event's seats before the layout
// changes. Like every change, it stops once the event is announced.
func TestTicketServiceRemoveSeats_InADeactivatedLayoutButNotOnceAnnounced(t *testing.T) {
	tt := newTicketTree(t)
	tt.add(t, tt.stalls, sections(tt.b101, tt.b102), false)
	if _, err := tt.layouts.Deactivate(t.Context(), tt.layout.ID, tt.layout.Version); err != nil {
		t.Fatalf("Deactivate: %v", err)
	}
	if got := tt.remove(t, tt.stalls, sections(tt.b102)); got != 2 {
		t.Errorf("remove in a deactivated layout: got %d, want 2", got)
	}

	setStatus(t, tt.eventTree, tt.event.ID, event.EventAnnounced)
	if _, err := tt.tickets.RemoveSeats(t.Context(), tt.stalls.ID, sections(tt.b101)); !errors.Is(err, event.ErrTicketSetupLocked) {
		t.Errorf("once announced: got %v, want ErrTicketSetupLocked", err)
	}
	tt.checkTickets(t, map[string]string{"101 A-1": "Stalls", "101 A-2": "Stalls", "101 A-3": "Stalls",
		"101 B-1": "Stalls", "101 B-2": "Stalls"})
}

func TestTicketServiceRemoveSeats_Refusals(t *testing.T) {
	tt := newTicketTree(t)
	tt.add(t, tt.stalls, sections(tt.b101), false)
	unknown := uuid.New()
	remove := func(tierID uuid.UUID, sel event.SeatSelection) error {
		_, err := tt.tickets.RemoveSeats(t.Context(), tierID, sel)
		return err
	}

	for _, c := range []struct {
		name string
		err  error
		want error
	}{
		{"an unknown tier", remove(uuid.New(), sections(tt.b101)), event.ErrTierNotFound},
		{"a standing tier", remove(tt.pit.ID, sections(tt.b101)), event.ErrTierNotSeated},
	} {
		if !errors.Is(c.err, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, c.err, c.want)
		}
	}

	var invalid *event.ValidationError
	if err := remove(tt.stalls.ID, event.SeatSelection{}); !errors.As(err, &invalid) ||
		len(invalid.Fields) != 1 || invalid.Fields[0].Field != "section_ids" {
		t.Errorf("nothing selected: got %v, want a field error on section_ids", err)
	}
	// Refused as a whole: Block 101, fine, keeps its tickets.
	err := remove(tt.stalls.ID, event.SeatSelection{SectionIDs: []uuid.UUID{tt.b101.ID, tt.floor.ID}, SeatIDs: []uuid.UUID{unknown}})
	want := []event.FieldError{
		{Field: "section_ids", Message: "not seated sections of the event's layout: " + tt.floor.ID.String()},
		{Field: "seat_ids", Message: "not seats of the event's layout: " + unknown.String()},
	}
	if !errors.As(err, &invalid) || !reflect.DeepEqual(invalid.Fields, want) {
		t.Errorf("bad ids: got %v, want %v", err, want)
	}
	tt.checkTickets(t, map[string]string{"101 A-1": "Stalls", "101 A-2": "Stalls", "101 A-3": "Stalls",
		"101 B-1": "Stalls", "101 B-2": "Stalls"})
}

// A tier deleted while a change waits for the event's lock is ErrTierNotFound: not a database
// error (free seats would break the tickets' foreign key), a conflict about seats in other tiers,
// or "0 removed" as if the tier were there.
func TestTicketService_TierDeletedMeanwhileIsTierNotFound(t *testing.T) {
	for name, change := range map[string]func(tt ticketTree) error{
		"add free seats": func(tt ticketTree) error {
			_, err := tt.tickets.AddSeats(t.Context(), tt.vip.ID, sections(tt.b102), false)
			return err
		},
		"add seats in another tier too": func(tt ticketTree) error {
			_, err := tt.tickets.AddSeats(t.Context(), tt.vip.ID, sections(tt.b101, tt.b102), false)
			return err
		},
		"remove seats": func(tt ticketTree) error {
			_, err := tt.tickets.RemoveSeats(t.Context(), tt.vip.ID, sections(tt.b101, tt.b102))
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			tt := newTicketTree(t)
			tt.add(t, tt.stalls, sections(tt.b101), false)

			deletion, err := tt.pool.Begin(t.Context())
			if err != nil {
				t.Fatalf("Begin: %v", err)
			}
			defer func() { _ = deletion.Rollback(t.Context()) }()
			q := eventdb.New(deletion)
			if _, err := q.GetEventForUpdate(t.Context(), tt.event.ID); err != nil { // as TierService.Delete does
				t.Fatalf("lock event: %v", err)
			}
			if n, err := q.DeleteTier(t.Context(), eventdb.DeleteTierParams{ID: tt.vip.ID, Version: 1}); n != 1 || err != nil {
				t.Fatalf("delete tier: %d, %v", n, err)
			}

			done := make(chan error, 1)
			go func() { done <- change(tt) }()
			waitForALockWait(t, tt.pool)
			if err := deletion.Commit(t.Context()); err != nil {
				t.Fatalf("Commit: %v", err)
			}
			if err := <-done; !errors.Is(err, event.ErrTierNotFound) {
				t.Errorf("got %v, want ErrTierNotFound", err)
			}
		})
	}
}

// A tier or a draft event with tickets can be deleted: their tickets go first.
func TestTicketService_TiersAndEventsWithTicketsCanBeDeleted(t *testing.T) {
	tt := newTicketTree(t)
	tt.add(t, tt.stalls, sections(tt.b101), false)
	tt.add(t, tt.vip, sections(tt.b102), false)

	if err := tt.tiers.Delete(t.Context(), tt.stalls.ID, tt.stalls.Version); err != nil {
		t.Fatalf("delete a tier with tickets: %v", err)
	}
	tt.checkTickets(t, map[string]string{"102 A-1": "VIP", "102 A-2": "VIP"})
	if err := tt.events.Delete(t.Context(), tt.event.ID, tt.event.Version); err != nil {
		t.Fatalf("delete an event with tickets: %v", err)
	}
	tt.checkTickets(t, map[string]string{})
}

func TestTicketServiceAddSeats_DatabaseFailureIsNoneOfTheModulesErrors(t *testing.T) {
	tt := newTicketTree(t)
	tt.pool.Close() // every query now fails; Close may be called again by the cleanup

	_, addErr := tt.tickets.AddSeats(t.Context(), tt.stalls.ID, sections(tt.b101), false)
	_, removeErr := tt.tickets.RemoveSeats(t.Context(), tt.stalls.ID, sections(tt.b101))
	for name, err := range map[string]error{"add": addErr, "remove": removeErr} {
		var invalid *event.ValidationError
		if err == nil || errors.As(err, &invalid) || errors.Is(err, event.ErrTierNotFound) ||
			errors.Is(err, event.ErrTicketSetupLocked) || strings.Contains(err.Error(), "other tiers") {
			t.Errorf("%s: got %v, want a database error", name, err)
		}
	}
}
