package event_test

import (
	"bytes"
	"errors"
	"reflect"
	"slices"
	"testing"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
)

// Listing an event's tickets (M1 step 10): what the event offers, in the layout's order, page by
// page.

// listTree is a ticketTree whose event sells Block 101 in Stalls, Block 102 in VIP and 3 places of
// the Floor in Pit: 10 tickets.
func newListTree(t *testing.T) ticketTree {
	t.Helper()
	tt := newTicketTree(t)
	tt.add(t, tt.stalls, sections(tt.b101), false)
	tt.add(t, tt.vip, sections(tt.b102), false)
	tt.setPlaces(t, tt.pit, tt.floor, 3)
	return tt
}

// ticketKey names a ticket for a test: "Block 101 A-1", or "Floor" for a standing place.
func ticketKey(tk event.Ticket) string {
	if tk.SeatID == nil {
		return tk.SectionName
	}
	return tk.SectionName + " " + *tk.RowLabel + "-" + *tk.SeatLabel
}

// listAll pages through the event's tickets with this filter and limit, and returns them in order
// with the size of each page.
func listAll(t *testing.T, tt ticketTree, filter event.TicketFilter, limit int) ([]event.Ticket, []int) {
	t.Helper()
	var all []event.Ticket
	var sizes []int
	var after *event.TicketCursor
	for range 20 { // more pages than any test needs, so a cursor that never ends fails the test
		page, err := tt.tickets.ListTickets(t.Context(), tt.event.ID, filter, after, limit)
		if err != nil {
			t.Fatalf("ListTickets: %v", err)
		}
		all, sizes = append(all, page.Tickets...), append(sizes, len(page.Tickets))
		if page.Next == nil {
			return all, sizes
		}
		after = page.Next
	}
	t.Fatalf("ListTickets: still a next page after 20 pages")
	return nil, nil
}

func keys(tickets []event.Ticket) []string {
	var k []string
	for _, tk := range tickets {
		k = append(k, ticketKey(tk))
	}
	return k
}

func TestTicketServiceListTickets_PagesInTheLayoutsOrder(t *testing.T) {
	tt := newListTree(t)
	// An admin can't reorder an active layout, so plain SQL sets up an order the names and labels
	// don't give: Block 101 after the Floor, its row B before row A, and row A's seats right to
	// left.
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tt.pool.Exec(t.Context(), sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`UPDATE sections SET position = 4 WHERE id = $1`, tt.b101.ID)
	exec(`UPDATE seats SET row_position = 3, seat_position = 10 - seat_position
		WHERE section_id = $1 AND row_label = 'A'`, tt.b101.ID)

	want := []string{
		"Block 102 A-1", "Block 102 A-2",
		"Floor", "Floor", "Floor",
		"Block 101 B-1", "Block 101 B-2", "Block 101 A-3", "Block 101 A-2", "Block 101 A-1",
	}
	got, sizes := listAll(t, tt, event.TicketFilter{}, 3)
	if !slices.Equal(keys(got), want) {
		t.Errorf("tickets:\n got  %v\n want %v", keys(got), want)
	}
	if !slices.Equal(sizes, []int{3, 3, 3, 1}) {
		t.Errorf("page sizes: got %v, want [3 3 3 1]", sizes)
	}
	// The Floor's places have no seat: their ids decide, across the page boundary at the third.
	floor := got[2:5]
	if !slices.IsSortedFunc(floor, func(a, b event.Ticket) int { return bytes.Compare(a.ID[:], b.ID[:]) }) {
		t.Errorf("Floor's places: not by id: %v, %v, %v", floor[0].ID, floor[1].ID, floor[2].ID)
	}

	// A last page that is exactly full has no next page, and one page can hold them all.
	if _, sizes := listAll(t, tt, event.TicketFilter{}, 5); !slices.Equal(sizes, []int{5, 5}) {
		t.Errorf("limit 5: page sizes %v, want [5 5]", sizes)
	}
	if _, sizes := listAll(t, tt, event.TicketFilter{}, event.MaxTicketPageSize); !slices.Equal(sizes, []int{10}) {
		t.Errorf("limit %d: page sizes %v, want [10]", event.MaxTicketPageSize, sizes)
	}
}

func TestTicketServiceListTickets_EachTicketsFields(t *testing.T) {
	tt := newListTree(t)
	// Killed is the status an admin gives a seat that can't be sold (M1 step 11); SQL sets it here.
	if _, err := tt.pool.Exec(t.Context(), `UPDATE tickets SET status = 'killed' WHERE seat_id = $1`,
		tt.seats["102 A-2"].ID); err != nil {
		t.Fatalf("kill 102 A-2: %v", err)
	}
	got, _ := listAll(t, tt, event.TicketFilter{}, event.DefaultTicketPageSize)
	if len(got) != 10 {
		t.Fatalf("got %d tickets, want 10", len(got))
	}

	seat := tt.seats["101 B-2"]
	seated := got[4]
	want := event.Ticket{ID: seated.ID, Kind: event.TierSeated, Status: event.TicketAvailable,
		TierID: tt.stalls.ID, TierName: "Stalls", SectionID: tt.b101.ID, SectionName: "Block 101",
		SeatID: &seat.ID, RowLabel: new("B"), SeatLabel: new("2")}
	if !reflect.DeepEqual(seated, want) {
		t.Errorf("101 B-2:\n got  %+v\n want %+v", seated, want)
	}
	if killed := got[6]; ticketKey(killed) != "Block 102 A-2" || killed.Status != event.TicketKilled ||
		killed.TierName != "VIP" {
		t.Errorf("102 A-2: got %s in %s, %s; want killed in VIP", ticketKey(killed), killed.TierName, killed.Status)
	}
	standing := got[9]
	want = event.Ticket{ID: standing.ID, Kind: event.TierStanding, Status: event.TicketAvailable,
		TierID: tt.pit.ID, TierName: "Pit", SectionID: tt.floor.ID, SectionName: "Floor"}
	if !reflect.DeepEqual(standing, want) {
		t.Errorf("a Floor place:\n got  %+v\n want %+v", standing, want)
	}
}

func TestTicketServiceListTickets_Filters(t *testing.T) {
	tt := newListTree(t)
	// Another event in the same layout, with a tier of its own that has Block 101 too.
	other := addEvent(t, tt.eventTree, show(tt.layout.ID, "Other", 20))
	otherTier, err := tt.tiers.Create(t.Context(), other.ID, event.TierInput{Name: "Stalls",
		Kind: event.TierSeated, SoldAs: event.SoldAsSeat, SoldVia: event.SoldViaSingle})
	if err != nil {
		t.Fatalf("Create the other event's tier: %v", err)
	}
	tt.add(t, otherTier, sections(tt.b101), false)

	for _, c := range []struct {
		name   string
		filter event.TicketFilter
		want   []string
	}{
		{"none: only this event's", event.TicketFilter{}, []string{
			"Block 101 A-1", "Block 101 A-2", "Block 101 A-3", "Block 101 B-1", "Block 101 B-2",
			"Block 102 A-1", "Block 102 A-2", "Floor", "Floor", "Floor"}},
		{"tier Stalls", event.TicketFilter{TierID: &tt.stalls.ID},
			[]string{"Block 101 A-1", "Block 101 A-2", "Block 101 A-3", "Block 101 B-1", "Block 101 B-2"}},
		{"section Block 102", event.TicketFilter{SectionID: &tt.b102.ID},
			[]string{"Block 102 A-1", "Block 102 A-2"}},
		{"tier Pit in the Floor", event.TicketFilter{TierID: &tt.pit.ID, SectionID: &tt.floor.ID},
			[]string{"Floor", "Floor", "Floor"}},
		{"tier VIP in Block 101", event.TicketFilter{TierID: &tt.vip.ID, SectionID: &tt.b101.ID}, nil},
		{"another event's tier", event.TicketFilter{TierID: &otherTier.ID}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, _ := listAll(t, tt, c.filter, 2) // pages of 2, so the filter holds on every page
			if !slices.Equal(keys(got), c.want) {
				t.Errorf("got %v, want %v", keys(got), c.want)
			}
		})
	}
}

func TestTicketServiceListTickets_ChangesBetweenPagesDontShiftThem(t *testing.T) {
	tt := newListTree(t)
	first, err := tt.tickets.ListTickets(t.Context(), tt.event.ID, event.TicketFilter{}, nil, 3)
	if err != nil || first.Next == nil {
		t.Fatalf("first page: %v, next %v", err, first.Next)
	}
	// The first page's last ticket (101 A-3) and its first one leave the tier before the next page
	// is read: the next page still starts right after A-3.
	tt.remove(t, tt.stalls, event.SeatSelection{SeatIDs: tt.ids("101 A-1", "101 A-3")})
	next, err := tt.tickets.ListTickets(t.Context(), tt.event.ID, event.TicketFilter{}, first.Next, 3)
	if err != nil {
		t.Fatalf("next page: %v", err)
	}
	if want := []string{"Block 101 B-1", "Block 101 B-2", "Block 102 A-1"}; !slices.Equal(keys(next.Tickets), want) {
		t.Errorf("next page: got %v, want %v", keys(next.Tickets), want)
	}
}

func TestTicketServiceListTickets_Refusals(t *testing.T) {
	tt := newListTree(t)
	for _, limit := range []int{0, event.MaxTicketPageSize + 1} {
		_, err := tt.tickets.ListTickets(t.Context(), tt.event.ID, event.TicketFilter{}, nil, limit)
		var invalid *event.ValidationError
		if !errors.As(err, &invalid) || len(invalid.Fields) != 1 || invalid.Fields[0].Field != "limit" {
			t.Errorf("limit %d: got %v, want a field error on limit", limit, err)
		}
	}
	if _, err := tt.tickets.ListTickets(t.Context(), uuid.New(), event.TicketFilter{}, nil, 10); !errors.Is(err, event.ErrEventNotFound) {
		t.Errorf("unknown event: got %v, want ErrEventNotFound", err)
	}

	// An event without tickets is an empty page, not an error.
	empty := addEvent(t, tt.eventTree, show(tt.layout.ID, "Empty", 20))
	page, err := tt.tickets.ListTickets(t.Context(), empty.ID, event.TicketFilter{}, nil, 10)
	if err != nil || len(page.Tickets) != 0 || page.Next != nil || page.Tickets == nil {
		t.Errorf("event without tickets: got %+v, %v; want an empty page", page, err)
	}
}
