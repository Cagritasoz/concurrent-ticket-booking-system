package event_test

import (
	"errors"
	"maps"
	"math"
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
	tier, err := tt.tiers.Create(t.Context(), tt.event.ID, event.TierInput{Name: name, Kind: kind, SoldAs: event.SoldAsSeat, SoldVia: event.SoldViaSingle})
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
		"set places": func(tt ticketTree) error {
			places := 10
			_, err := tt.tickets.SetPlaces(t.Context(), tt.pit.ID, tt.floor.ID, &places)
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
			for _, tier := range []event.Tier{tt.vip, tt.pit} { // the seated and the standing tier
				if n, err := q.DeleteTier(t.Context(), eventdb.DeleteTierParams{ID: tier.ID, Version: 1}); n != 1 || err != nil {
					t.Fatalf("delete %s: %d, %v", tier.Name, n, err)
				}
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

func TestTicketService_DatabaseFailureIsNoneOfTheModulesErrors(t *testing.T) {
	tt := newTicketTree(t)
	tt.pool.Close() // every query now fails; Close may be called again by the cleanup

	_, addErr := tt.tickets.AddSeats(t.Context(), tt.stalls.ID, sections(tt.b101), false)
	_, removeErr := tt.tickets.RemoveSeats(t.Context(), tt.stalls.ID, sections(tt.b101))
	places := 10
	_, setErr := tt.tickets.SetPlaces(t.Context(), tt.pit.ID, tt.floor.ID, &places)
	_, listErr := tt.tickets.ListPlaces(t.Context(), tt.pit.ID)
	_, ticketsErr := tt.tickets.ListTickets(t.Context(), tt.event.ID, event.TicketFilter{}, nil, 10)
	for name, err := range map[string]error{"add": addErr, "remove": removeErr, "set places": setErr, "list places": listErr,
		"list tickets": ticketsErr} {
		var invalid *event.ValidationError
		if err == nil || errors.As(err, &invalid) || errors.Is(err, event.ErrTierNotFound) ||
			errors.Is(err, event.ErrTicketSetupLocked) || errors.Is(err, event.ErrEventNotFound) ||
			strings.Contains(err.Error(), "other tiers") {
			t.Errorf("%s: got %v, want a database error", name, err)
		}
	}
}

// setPlaces sets the standing tier's places in the section and fails the test on an error.
func (tt ticketTree) setPlaces(t *testing.T, tier event.Tier, section event.Section, places int) event.PlacesChange {
	t.Helper()
	change, err := tt.tickets.SetPlaces(t.Context(), tier.ID, section.ID, &places)
	if err != nil {
		t.Fatalf("SetPlaces %d of %s in %s: %v", places, section.Name, tier.Name, err)
	}
	return change
}

// placesOf returns the tier's places by section name, through ListPlaces.
func (tt ticketTree) placesOf(t *testing.T, tier event.Tier) map[string]int {
	t.Helper()
	list, err := tt.tickets.ListPlaces(t.Context(), tier.ID)
	if err != nil {
		t.Fatalf("ListPlaces of %s: %v", tier.Name, err)
	}
	got := map[string]int{}
	for _, p := range list {
		if p.Capacity != 500 {
			t.Errorf("%s: capacity %d, want 500", p.SectionName, p.Capacity)
		}
		got[p.SectionName] = p.Places
	}
	return got
}

// Setting a number creates or deletes the difference; the same number again changes nothing.
func TestTicketServiceSetPlaces_RaisesAndLowers(t *testing.T) {
	tt := newTicketTree(t)
	for _, step := range []struct {
		places int
		want   event.PlacesChange
	}{
		{300, event.PlacesChange{Places: 300, Created: 300}},
		{300, event.PlacesChange{Places: 300}},
		{250, event.PlacesChange{Places: 250, Deleted: 50}},
		{400, event.PlacesChange{Places: 400, Created: 150}},
	} {
		if got := tt.setPlaces(t, tt.pit, tt.floor, step.places); got != step.want {
			t.Errorf("set %d: got %+v, want %+v", step.places, got, step.want)
		}
	}
	if got := tt.placesOf(t, tt.pit); !maps.Equal(got, map[string]int{"Floor": 400}) {
		t.Errorf("ListPlaces: got %v, want Floor 400", got)
	}
	if got := tt.setPlaces(t, tt.pit, tt.floor, 0); got != (event.PlacesChange{Deleted: 400}) {
		t.Errorf("set 0: got %+v, want 400 deleted", got)
	}
	if got := tt.placesOf(t, tt.pit); len(got) != 0 {
		t.Errorf("ListPlaces after 0: got %v, want none", got)
	}
}

// The event's tiers share a section's capacity.
func TestTicketServiceSetPlaces_TiersShareTheCapacity(t *testing.T) {
	tt := newTicketTree(t)
	ga := tt.addTier(t, "General Admission", event.TierStanding)
	tt.setPlaces(t, tt.pit, tt.floor, 300)
	tt.setPlaces(t, ga, tt.floor, 200) // exactly full

	ga201 := 201
	_, err := tt.tickets.SetPlaces(t.Context(), ga.ID, tt.floor.ID, &ga201)
	var over *event.OverCapacityError
	if !errors.As(err, &over) || *over != (event.OverCapacityError{Section: "Floor", Capacity: 500, Taken: 300}) {
		t.Fatalf("GA 201: got %v, want Floor 500 with 300 taken", err)
	}
	if want := "Floor holds 500: other tiers have 300 places in it, so this tier can have at most 200"; err.Error() != want {
		t.Errorf("message: got %q, want %q", err.Error(), want)
	}
	// A huge number is over the capacity too, not an overflow.
	huge := math.MaxInt
	if _, err := tt.tickets.SetPlaces(t.Context(), ga.ID, tt.floor.ID, &huge); !errors.As(err, &over) {
		t.Errorf("a huge number: got %v, want an OverCapacityError", err)
	}
	// Places one tier frees, another can take.
	tt.setPlaces(t, tt.pit, tt.floor, 100)
	tt.setPlaces(t, ga, tt.floor, 400)
	if got := tt.placesOf(t, ga); !maps.Equal(got, map[string]int{"Floor": 400}) {
		t.Errorf("GA: got %v, want Floor 400", got)
	}
}

func TestTicketServiceSetPlaces_Refusals(t *testing.T) {
	tt := newTicketTree(t)
	// A standing section of another layout of the same hall, in the same database (each tree has
	// its own database, so another tree's section would only be unknown here).
	var otherFloor uuid.UUID
	if err := tt.pool.QueryRow(t.Context(), `WITH l AS (INSERT INTO layouts (hall_id, name) VALUES ($1, 'Theatre') RETURNING id)
		INSERT INTO sections (layout_id, name, kind, capacity, position) SELECT id, 'Floor', 'standing', 500, 1 FROM l
		RETURNING id`, tt.layout.HallID).Scan(&otherFloor); err != nil {
		t.Fatalf("insert another layout's section: %v", err)
	}
	set := func(tierID, sectionID uuid.UUID, places *int) error {
		_, err := tt.tickets.SetPlaces(t.Context(), tierID, sectionID, places)
		return err
	}
	list := func(tierID uuid.UUID) error {
		_, err := tt.tickets.ListPlaces(t.Context(), tierID)
		return err
	}
	ten, negative := 10, -1

	for _, c := range []struct {
		name string
		err  error
		want error
	}{
		{"an unknown tier", set(uuid.New(), tt.floor.ID, &ten), event.ErrTierNotFound},
		{"a seated tier", set(tt.stalls.ID, tt.floor.ID, &ten), event.ErrTierNotStanding},
		{"an unknown section", set(tt.pit.ID, uuid.New(), &ten), event.ErrSectionNotFound},
		{"a section of another layout", set(tt.pit.ID, otherFloor, &ten), event.ErrSectionNotFound},
		{"a seated section", set(tt.pit.ID, tt.b101.ID, &ten), event.ErrSectionNotStanding},
		{"list an unknown tier", list(uuid.New()), event.ErrTierNotFound},
		{"list a seated tier", list(tt.stalls.ID), event.ErrTierNotStanding},
	} {
		if !errors.Is(c.err, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, c.err, c.want)
		}
	}
	for name, c := range map[string]struct {
		places *int
		msg    string
	}{"no places": {nil, "is required"}, "negative places": {&negative, "must be 0 or more"}} {
		var invalid *event.ValidationError
		if err := set(tt.pit.ID, tt.floor.ID, c.places); !errors.As(err, &invalid) ||
			!reflect.DeepEqual(invalid.Fields, []event.FieldError{{Field: "places", Message: c.msg}}) {
			t.Errorf("%s: got %v, want places %q", name, err, c.msg)
		}
	}
	if got := tt.placesOf(t, tt.pit); len(got) != 0 {
		t.Errorf("places after refusals: got %v, want none", got)
	}
}

// Raising needs an active layout, lowering doesn't; neither once the event is announced.
func TestTicketServiceSetPlaces_LayoutAndAnnouncing(t *testing.T) {
	tt := newTicketTree(t)
	tt.setPlaces(t, tt.pit, tt.floor, 300)
	if _, err := tt.layouts.Deactivate(t.Context(), tt.layout.ID, tt.layout.Version); err != nil {
		t.Fatalf("Deactivate: %v", err)
	}
	more, fewer := 400, 200
	if _, err := tt.tickets.SetPlaces(t.Context(), tt.pit.ID, tt.floor.ID, &more); !errors.Is(err, event.ErrLayoutNotActive) {
		t.Errorf("raise in a draft layout: got %v, want ErrLayoutNotActive", err)
	}
	if got := tt.setPlaces(t, tt.pit, tt.floor, fewer); got != (event.PlacesChange{Places: 200, Deleted: 100}) {
		t.Errorf("lower in a draft layout: got %+v, want 100 deleted", got)
	}

	setStatus(t, tt.eventTree, tt.event.ID, event.EventAnnounced)
	if _, err := tt.tickets.SetPlaces(t.Context(), tt.pit.ID, tt.floor.ID, &fewer); !errors.Is(err, event.ErrTicketSetupLocked) {
		t.Errorf("once announced: got %v, want ErrTicketSetupLocked", err)
	}
}

// At most MaxTicketsPerRequest places are created or deleted in one request.
func TestTicketServiceSetPlaces_AtMostMaxTicketsPerRequest(t *testing.T) {
	tt := newTicketTree(t)
	if _, err := tt.pool.Exec(t.Context(), `UPDATE sections SET capacity = 100000 WHERE id = $1`, tt.floor.ID); err != nil {
		t.Fatalf("raise the Floor's capacity: %v", err)
	}
	tooMany := func(places int) {
		t.Helper()
		_, err := tt.tickets.SetPlaces(t.Context(), tt.pit.ID, tt.floor.ID, &places)
		var e *event.TooManyPlacesError
		if !errors.As(err, &e) || e.Places != event.MaxTicketsPerRequest+1 {
			t.Errorf("set %d: got %v, want TooManyPlacesError for %d", places, err, event.MaxTicketsPerRequest+1)
		}
	}
	tooMany(event.MaxTicketsPerRequest + 1)
	tt.setPlaces(t, tt.pit, tt.floor, event.MaxTicketsPerRequest)
	tt.setPlaces(t, tt.pit, tt.floor, event.MaxTicketsPerRequest+1)
	tooMany(0)
}

// Two tiers ask for 300 of the Floor's 500 places at once. The event's lock makes one wait for
// the other, which then counts the winner's places: never more than the capacity.
func TestTicketServiceSetPlaces_ConcurrentTiersNeverOverfillASection(t *testing.T) {
	tt := newTicketTree(t)
	tiers := []event.Tier{tt.pit, tt.addTier(t, "General Admission", event.TierStanding)}
	errs := make([]error, len(tiers))
	var wg sync.WaitGroup
	for i, tier := range tiers {
		wg.Go(func() {
			places := 300
			_, errs[i] = tt.tickets.SetPlaces(t.Context(), tier.ID, tt.floor.ID, &places)
		})
	}
	wg.Wait()

	wins := 0
	for i, err := range errs {
		var over *event.OverCapacityError
		switch {
		case err == nil:
			wins++
		case errors.As(err, &over):
		default:
			t.Errorf("%s: got %v, want success or OverCapacityError", tiers[i].Name, err)
		}
	}
	var total int
	if err := tt.pool.QueryRow(t.Context(), `SELECT count(*) FROM tickets WHERE section_id = $1`, tt.floor.ID).Scan(&total); err != nil {
		t.Fatalf("count: %v", err)
	}
	if wins != 1 || total != 300 {
		t.Errorf("got %d winners and %d places, want 1 and 300", wins, total)
	}
}

// The section's capacity is read again once the layout is locked: a capacity lowered while the
// request waited (the layout deactivated, changed and activated again) is the one checked.
func TestTicketServiceSetPlaces_ChecksTheCapacityOfTheLockedLayout(t *testing.T) {
	tt := newTicketTree(t)
	change, err := tt.pool.Begin(t.Context())
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = change.Rollback(t.Context()) }()
	// Hold the hall, as a change of the venue tree does: SetPlaces waits for it in lockActiveLayout,
	// after it has read the section once.
	if _, err := change.Exec(t.Context(), `SELECT 1 FROM halls WHERE id = $1 FOR UPDATE`, tt.layout.HallID); err != nil {
		t.Fatalf("lock hall: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		places := 300
		_, err := tt.tickets.SetPlaces(t.Context(), tt.pit.ID, tt.floor.ID, &places)
		done <- err
	}()
	waitForALockWait(t, tt.pool)
	for _, sql := range []string{
		`UPDATE layouts SET status = 'draft' WHERE id = $1`,
		`UPDATE sections SET capacity = 100 WHERE layout_id = $1 AND kind = 'standing'`,
		`UPDATE layouts SET status = 'active' WHERE id = $1`,
	} {
		if _, err := change.Exec(t.Context(), sql, tt.layout.ID); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	if err := change.Commit(t.Context()); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	var over *event.OverCapacityError
	if err := <-done; !errors.As(err, &over) || over.Capacity != 100 {
		t.Errorf("got %v, want an OverCapacityError for a capacity of 100", err)
	}
}

// Tiers sold as whole sections.

// addWholeSectionTier creates a tier sold as whole sections (boxes, tables).
func (tt ticketTree) addWholeSectionTier(t *testing.T, name string, kind event.TierKind) event.Tier {
	t.Helper()
	tier, err := tt.tiers.Create(t.Context(), tt.event.ID, event.TierInput{Name: name, Kind: kind, SoldAs: event.SoldAsSection, SoldVia: event.SoldViaSingle})
	if err != nil {
		t.Fatalf("Create tier %q: %v", name, err)
	}
	return tier
}

// wantSplit fails the test unless err is a *SplitSectionsError naming these sections.
func wantSplit(t *testing.T, what string, err error, sections ...string) {
	t.Helper()
	var split *event.SplitSectionsError
	if !errors.As(err, &split) || split.Total != len(sections) || !reflect.DeepEqual(split.Sections, sections) {
		t.Errorf("%s: got %v, want a SplitSectionsError naming %v", what, err, sections)
	}
}

// A tier sold as whole sections is given, and gives back, sections only, never single seats.
func TestTicketServiceWholeSections_NoSingleSeats(t *testing.T) {
	tt := newTicketTree(t)
	boxes := tt.addWholeSectionTier(t, "Boxes", event.TierSeated)
	tt.add(t, boxes, sections(tt.b101), false)

	single := sections(tt.b102)
	single.SeatIDs = tt.ids("102 A-1")
	_, addErr := tt.tickets.AddSeats(t.Context(), boxes.ID, single, false)
	_, removeErr := tt.tickets.RemoveSeats(t.Context(), boxes.ID, event.SeatSelection{SeatIDs: tt.ids("101 A-1")})
	for name, err := range map[string]error{"add": addErr, "remove": removeErr} {
		var invalid *event.ValidationError
		if !errors.As(err, &invalid) || len(invalid.Fields) != 1 || invalid.Fields[0].Field != "seat_ids" {
			t.Errorf("%s single seats: got %v, want a field error on seat_ids", name, err)
		}
	}
	all101 := map[string]string{"101 A-1": "Boxes", "101 A-2": "Boxes", "101 A-3": "Boxes", "101 B-1": "Boxes", "101 B-2": "Boxes"}
	tt.checkTickets(t, all101)

	if got := tt.remove(t, boxes, sections(tt.b101)); got != 5 {
		t.Errorf("remove the whole section: got %d, want 5", got)
	}
}

// A section sold whole isn't shared with another tier, whichever tier comes second and even with
// move; a tier that takes the whole section takes it from the other.
func TestTicketServiceWholeSections_NeverSplit(t *testing.T) {
	tt := newTicketTree(t)
	boxes := tt.addWholeSectionTier(t, "Boxes", event.TierSeated)
	tt.add(t, boxes, sections(tt.b101), false)
	all101 := map[string]string{"101 A-1": "Boxes", "101 A-2": "Boxes", "101 A-3": "Boxes", "101 B-1": "Boxes", "101 B-2": "Boxes"}

	// A seat of the box, moved to VIP: the box would be split.
	_, err := tt.tickets.AddSeats(t.Context(), tt.vip.ID, event.SeatSelection{SeatIDs: tt.ids("101 A-1")}, true)
	wantSplit(t, "move one seat of the box", err, "Block 101 (Boxes, VIP)")
	tt.checkTickets(t, all101) // rolled back

	// Boxes takes Block 102, where Stalls has a seat: moved, the whole section is Boxes'.
	tt.add(t, tt.stalls, event.SeatSelection{SeatIDs: tt.ids("102 A-1")}, false)
	if got := tt.add(t, boxes, sections(tt.b102), true); got != (event.AddedSeats{Created: 1, Moved: 1}) {
		t.Errorf("Boxes takes Block 102: got %+v, want 1 created and 1 moved", got)
	}

	// A seat with no ticket in a box (added after the box was given, while the layout was a draft
	// again; inserted here with plain SQL) can't go to another tier either.
	var newSeat uuid.UUID
	if err := tt.pool.QueryRow(t.Context(), `INSERT INTO seats (section_id, row_label, seat_label, row_position, seat_position)
		VALUES ($1, 'A', '3', 1, 3) RETURNING id`, tt.b102.ID).Scan(&newSeat); err != nil {
		t.Fatalf("insert seat: %v", err)
	}
	_, err = tt.tickets.AddSeats(t.Context(), tt.stalls.ID, event.SeatSelection{SeatIDs: []uuid.UUID{newSeat}}, false)
	wantSplit(t, "a free seat of a box", err, "Block 102 (Boxes, Stalls)")

	// VIP takes all of Block 101 with move: no longer a box, nothing is split.
	if got := tt.add(t, tt.vip, sections(tt.b101), true); got != (event.AddedSeats{Moved: 5}) {
		t.Errorf("VIP takes Block 101: got %+v, want 5 moved", got)
	}
	tt.checkTickets(t, map[string]string{"101 A-1": "VIP", "101 A-2": "VIP", "101 A-3": "VIP", "101 B-1": "VIP",
		"101 B-2": "VIP", "102 A-1": "Boxes", "102 A-2": "Boxes"})
}

// Only the event's own tickets count: another event in the same layout sells Block 101 per seat
// while this one sells it whole.
func TestTicketServiceWholeSections_PerEvent(t *testing.T) {
	tt := newTicketTree(t)
	other := addEvent(t, tt.eventTree, show(tt.layout.ID, "Duman, second night", 15))
	seats, err := tt.tiers.Create(t.Context(), other.ID, event.TierInput{Name: "Stalls", Kind: event.TierSeated, SoldAs: event.SoldAsSeat, SoldVia: event.SoldViaSingle})
	if err != nil {
		t.Fatalf("Create tier: %v", err)
	}
	tt.add(t, seats, event.SeatSelection{SeatIDs: tt.ids("101 A-1")}, false)

	boxes := tt.addWholeSectionTier(t, "Boxes", event.TierSeated)
	if got := tt.add(t, boxes, sections(tt.b101), false); got != (event.AddedSeats{Created: 5}) {
		t.Errorf("Boxes takes Block 101: got %+v, want 5 created", got)
	}
}

// A standing section sold whole (a box for 10) has places of that one tier only.
func TestTicketServiceWholeSections_StandingPlaces(t *testing.T) {
	tt := newTicketTree(t)
	box := tt.addWholeSectionTier(t, "Standing box", event.TierStanding)
	set := func(tier event.Tier, places int) error {
		_, err := tt.tickets.SetPlaces(t.Context(), tier.ID, tt.floor.ID, &places)
		return err
	}

	tt.setPlaces(t, tt.pit, tt.floor, 10)
	wantSplit(t, "the box after Pit", set(box, 5), "Floor (Pit, Standing box)")
	tt.setPlaces(t, tt.pit, tt.floor, 0)
	tt.setPlaces(t, box, tt.floor, 5)
	wantSplit(t, "Pit after the box", set(tt.pit, 1), "Floor (Pit, Standing box)")
	if got := tt.setPlaces(t, box, tt.floor, 3); got != (event.PlacesChange{Places: 3, Deleted: 2}) {
		t.Errorf("lower the box: got %+v, want 2 deleted", got)
	}
	if got := tt.placesOf(t, box); !maps.Equal(got, map[string]int{"Floor": 3}) {
		t.Errorf("box: got %v, want Floor 3", got)
	}
	if got := tt.placesOf(t, tt.pit); len(got) != 0 {
		t.Errorf("Pit: got %v, want none", got)
	}
}

// sold_as can change while a tier has no tickets, so it is read again under the event's lock: a
// tier switched to whole sections while the request waited refuses single seats.
func TestTicketServiceWholeSections_SoldAsChangedMeanwhile(t *testing.T) {
	tt := newTicketTree(t)
	change, err := tt.pool.Begin(t.Context())
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = change.Rollback(t.Context()) }()
	q := eventdb.New(change)
	if _, err := q.GetEventForUpdate(t.Context(), tt.event.ID); err != nil { // as TierService.Update does
		t.Fatalf("lock event: %v", err)
	}
	if _, err := q.UpdateTier(t.Context(), eventdb.UpdateTierParams{ID: tt.vip.ID, Version: 1, Name: "VIP", SoldAs: "section", SoldVia: "single"}); err != nil {
		t.Fatalf("update VIP: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := tt.tickets.AddSeats(t.Context(), tt.vip.ID, event.SeatSelection{SeatIDs: tt.ids("101 A-1")}, false)
		done <- err
	}()
	waitForALockWait(t, tt.pool)
	if err := change.Commit(t.Context()); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	var invalid *event.ValidationError
	if err := <-done; !errors.As(err, &invalid) || invalid.Fields[0].Field != "seat_ids" {
		t.Errorf("got %v, want a field error on seat_ids", err)
	}
	tt.checkTickets(t, map[string]string{})
}

// What tickets block elsewhere.

// A section, seat or row with tickets of a draft event can't be deleted from its layout (a draft
// again): the tickets' foreign keys refuse it, named as the module's errors. Once the tickets are
// taken out of their tiers, the deletes go through.
func TestTicketService_TicketsBlockDeletesInTheLayout(t *testing.T) {
	tt := newTicketTree(t)
	tt.add(t, tt.stalls, event.SeatSelection{SeatIDs: tt.ids("101 A-1", "101 A-2")}, false)
	tt.setPlaces(t, tt.pit, tt.floor, 10)
	if _, err := tt.layouts.Deactivate(t.Context(), tt.layout.ID, tt.layout.Version); err != nil {
		t.Fatalf("Deactivate: %v", err)
	}
	seats := event.NewSeatService(tt.pool)
	deleteRow := func(label string) error {
		_, err := seats.DeleteRow(t.Context(), tt.b101.ID, label)
		return err
	}

	for _, c := range []struct {
		name string
		err  error
		want error
	}{
		{"a seated section", tt.sections.Delete(t.Context(), tt.b101.ID, tt.b101.Version), event.ErrSectionHasTickets},
		{"a standing section", tt.sections.Delete(t.Context(), tt.floor.ID, tt.floor.Version), event.ErrSectionHasTickets},
		{"a seat", seats.Delete(t.Context(), tt.seats["101 A-1"].ID, tt.seats["101 A-1"].Version), event.ErrSeatHasTickets},
		{"a row", deleteRow("A"), event.ErrSeatHasTickets},
	} {
		if !errors.Is(c.err, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, c.err, c.want)
		}
	}
	tt.checkTickets(t, map[string]string{"101 A-1": "Stalls", "101 A-2": "Stalls"})

	// Without tickets: a row, a section, and the same row once its seats are out of Stalls.
	if err := deleteRow("B"); err != nil {
		t.Errorf("delete row B, without tickets: %v", err)
	}
	if err := tt.sections.Delete(t.Context(), tt.b102.ID, tt.b102.Version); err != nil {
		t.Errorf("delete Block 102, without tickets: %v", err)
	}
	tt.remove(t, tt.stalls, sections(tt.b101))
	if err := deleteRow("A"); err != nil {
		t.Errorf("delete row A once out of Stalls: %v", err)
	}
	tt.setPlaces(t, tt.pit, tt.floor, 0)
	if err := tt.sections.Delete(t.Context(), tt.floor.ID, tt.floor.Version); err != nil {
		t.Errorf("delete the Floor once Pit has no places: %v", err)
	}
}

// otherActiveLayout inserts a second active layout of the event's hall, with a standing section,
// for an event to move to.
func (tt ticketTree) otherActiveLayout(t *testing.T) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := tt.pool.QueryRow(t.Context(), `WITH l AS (INSERT INTO layouts (hall_id, name, status) VALUES ($1, 'Theatre', 'active') RETURNING id)
		INSERT INTO sections (layout_id, name, kind, capacity, position) SELECT id, 'Floor', 'standing', 500, 1 FROM l
		RETURNING layout_id`, tt.layout.HallID).Scan(&id); err != nil {
		t.Fatalf("insert another layout: %v", err)
	}
	return id
}

// moveTo moves the event to the layout through EventService.Update.
func (tt ticketTree) moveTo(t *testing.T, layoutID uuid.UUID) error {
	t.Helper()
	ev, err := tt.events.Get(t.Context(), tt.event.ID)
	if err != nil {
		t.Fatalf("Get event: %v", err)
	}
	_, err = tt.events.Update(t.Context(), ev.ID, ev.Version, func(in *event.EventInput) error {
		in.LayoutID = layoutID
		return nil
	})
	return err
}

// An event with tickets keeps its layout: they are in its sections. Without them it moves.
func TestTicketService_AnEventWithTicketsKeepsItsLayout(t *testing.T) {
	tt := newTicketTree(t)
	theatre := tt.otherActiveLayout(t)
	tt.setPlaces(t, tt.pit, tt.floor, 1)

	if err := tt.moveTo(t, theatre); !errors.Is(err, event.ErrEventHasTickets) {
		t.Fatalf("move with tickets: got %v, want ErrEventHasTickets", err)
	}
	// Other changes still go through.
	ev, err := tt.events.Update(t.Context(), tt.event.ID, tt.event.Version, func(in *event.EventInput) error {
		in.Name = "Duman, live"
		return nil
	})
	if err != nil || ev.LayoutID != tt.layout.ID {
		t.Fatalf("rename: got %+v, %v; want the same layout", ev, err)
	}

	// Without its own tickets it moves; another event's tickets in the layout don't count.
	tt.setPlaces(t, tt.pit, tt.floor, 0)
	other := addEvent(t, tt.eventTree, show(tt.layout.ID, "Duman, second night", 15))
	ga, err := tt.tiers.Create(t.Context(), other.ID, event.TierInput{Name: "GA", Kind: event.TierStanding, SoldAs: event.SoldAsSeat, SoldVia: event.SoldViaSingle})
	if err != nil {
		t.Fatalf("Create tier: %v", err)
	}
	tt.setPlaces(t, ga, tt.floor, 1)
	if err := tt.moveTo(t, theatre); err != nil {
		t.Errorf("move without tickets: %v", err)
	}
}

// The check runs with the event locked: tickets created while the move waits for the lock are seen.
func TestTicketService_TicketsCreatedWhileAMoveWaitsKeepTheLayout(t *testing.T) {
	tt := newTicketTree(t)
	theatre := tt.otherActiveLayout(t)

	tickets, err := tt.pool.Begin(t.Context())
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = tickets.Rollback(t.Context()) }()
	q := eventdb.New(tickets)
	if _, err := q.GetEventForUpdate(t.Context(), tt.event.ID); err != nil { // as TicketService does
		t.Fatalf("lock event: %v", err)
	}
	if _, err := q.CreateStandingTickets(t.Context(), eventdb.CreateStandingTicketsParams{
		EventID: tt.event.ID, TierID: tt.pit.ID, SectionID: tt.floor.ID, Places: 5,
	}); err != nil {
		t.Fatalf("create places: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := tt.events.Update(t.Context(), tt.event.ID, tt.event.Version, func(in *event.EventInput) error {
			in.LayoutID = theatre
			return nil
		})
		done <- err
	}()
	waitForALockWait(t, tt.pool)
	if err := tickets.Commit(t.Context()); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := <-done; !errors.Is(err, event.ErrEventHasTickets) {
		t.Errorf("got %v, want ErrEventHasTickets", err)
	}
}
