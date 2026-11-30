package event_test

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"uuid"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event"
)

// seatTree is a venue, a hall, a draft layout and a seated section "Block 101" in it.
type seatTree struct {
	sectionTree
	seats   *event.SeatService
	section event.Section
}

func newSeatTree(t *testing.T) seatTree {
	t.Helper()
	tree := newSectionTree(t)
	section := createSection(t, tree, block("Block 101"))
	return seatTree{sectionTree: tree, seats: event.NewSeatService(tree.pool), section: section}
}

// rangeRow is a row of standard seats numbered from to to.
func rangeRow(label string, position, from, to int) event.SeatRowInput {
	return event.SeatRowInput{Label: label, Position: position, Range: &event.SeatRange{From: from, To: to}}
}

// createRows creates the rows in the tree's section.
func createRows(t *testing.T, tree seatTree, rows ...event.SeatRowInput) []event.Seat {
	t.Helper()
	seats, err := tree.seats.CreateRows(t.Context(), tree.section.ID, rows)
	if err != nil {
		t.Fatalf("CreateRows: %v", err)
	}
	return seats
}

// seatNames returns "A1", "A2", ... for the seats, in order.
func seatNames(seats []event.Seat) []string {
	names := make([]string, len(seats))
	for i, s := range seats {
		names[i] = s.RowLabel + s.SeatLabel
	}
	return names
}

// countAllSeats returns how many seats are stored.
func countAllSeats(t *testing.T, tree seatTree) int {
	t.Helper()
	var n int
	if err := tree.pool.QueryRow(t.Context(), "SELECT count(*) FROM seats").Scan(&n); err != nil {
		t.Fatalf("count seats: %v", err)
	}
	return n
}

// checkSeatUnchanged fails the test unless the stored seat is still want.
func checkSeatUnchanged(t *testing.T, service *event.SeatService, want event.Seat) {
	t.Helper()
	got, err := service.Get(t.Context(), want.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("stored seat:\n got  %+v\n want %+v", got, want)
	}
}

func TestSeatServiceCreateRows_StoresRangesAndSeatsGivenOneByOne(t *testing.T) {
	tree := newSeatTree(t)

	seats, err := tree.seats.CreateRows(t.Context(), tree.section.ID, []event.SeatRowInput{
		{Label: " B ", Position: 2, Seats: []event.RowSeatInput{
			{Label: "1", Position: 1, Type: event.SeatWheelchair, Aisle: true},
			{Label: "2", Position: 2, Type: event.SeatCompanion},
			{Label: "4", Position: 4, RestrictedView: true, ViewNote: new(" Pillar ")},
		}},
		{Label: "A", Position: 1, Range: &event.SeatRange{From: 1, To: 3}, Aisle: []int{1}},
	})
	if err != nil {
		t.Fatalf("CreateRows: %v", err)
	}

	// The section's order, row by row, whatever order the rows came in.
	if got, want := seatNames(seats), []string{"A1", "A2", "A3", "B1", "B2", "B4"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("seats: got %q, want %q", got, want)
	}
	for i, want := range []struct {
		pos        int
		typ        event.SeatType
		aisle      bool
		restricted bool
		note       string
	}{
		{1, event.SeatStandard, true, false, ""},
		{2, event.SeatStandard, false, false, ""},
		{3, event.SeatStandard, false, false, ""},
		{1, event.SeatWheelchair, true, false, ""},
		{2, event.SeatCompanion, false, false, ""},
		{4, event.SeatStandard, false, true, "Pillar"},
	} {
		s := seats[i]
		note := ""
		if s.ViewNote != nil {
			note = *s.ViewNote
		}
		if s.SeatPosition != want.pos || s.Type != want.typ || s.Aisle != want.aisle ||
			s.RestrictedView != want.restricted || note != want.note || s.Version != 1 || s.SectionID != tree.section.ID {
			t.Errorf("seat %s: %+v; want position %d, %s, aisle %t, restricted %t, note %q, version 1",
				seatNames(seats)[i], s, want.pos, want.typ, want.aisle, want.restricted, want.note)
		}
	}

	// Stored as returned, and the section's version doesn't change: a seat has its own.
	listed, err := tree.seats.List(t.Context(), tree.section.ID)
	if err != nil || !reflect.DeepEqual(listed, seats) {
		t.Errorf("List: got %+v, %v; want the created seats", listed, err)
	}
	if section, err := tree.sections.Get(t.Context(), tree.section.ID); err != nil || section.Version != 1 {
		t.Errorf("section after seats were added: %+v, %v; want version 1", section, err)
	}
}

func TestSeatServiceCreateRows_InvalidRowsAreAValidationErrorAndStoreNothing(t *testing.T) {
	tree := newSeatTree(t)

	tests := []struct {
		name string
		rows []event.SeatRowInput
		want []event.FieldError
	}{
		{"no rows", nil, []event.FieldError{{Field: "rows", Message: "must have at least one row"}}},
		{"blank label, position 0", []event.SeatRowInput{rangeRow(" ", 0, 1, 2)}, []event.FieldError{
			{Field: "rows[0].label", Message: "is required"},
			{Field: "rows[0].position", Message: "must be between 1 and 10000"},
		}},
		{"neither range nor seats", []event.SeatRowInput{{Label: "A", Position: 1}},
			[]event.FieldError{{Field: "rows[0]", Message: "must have a range or seats"}}},
		{"both range and seats", []event.SeatRowInput{{Label: "A", Position: 1, Range: &event.SeatRange{From: 1, To: 2},
			Seats: []event.RowSeatInput{{Label: "9", Position: 9}}}},
			[]event.FieldError{{Field: "rows[0]", Message: "must have a range or seats, not both"}}},
		{"range backwards, aisle outside it", []event.SeatRowInput{{Label: "A", Position: 1,
			Range: &event.SeatRange{From: 5, To: 2}, Aisle: []int{7}}}, []event.FieldError{
			{Field: "rows[0].range.to", Message: "must not be less than from"},
			{Field: "rows[0].aisle[0]", Message: "must be a seat of the range"},
		}},
		{"aisle with seats given one by one", []event.SeatRowInput{{Label: "A", Position: 1, Aisle: []int{1},
			Seats: []event.RowSeatInput{{Label: "1", Position: 1}}}},
			[]event.FieldError{{Field: "rows[0].aisle", Message: "is only for a range; mark seats given one by one with their own aisle"}}},
		{"a seat's own mistakes", []event.SeatRowInput{{Label: "A", Position: 1, Seats: []event.RowSeatInput{
			{Label: "12345678901", Position: 0, Type: "vip", ViewNote: new("Pillar")}}}}, []event.FieldError{
			{Field: "rows[0].seats[0].label", Message: "must be at most 10 characters"},
			{Field: "rows[0].seats[0].position", Message: "must be between 1 and 10000"},
			{Field: "rows[0].seats[0].type", Message: "must be standard, wheelchair or companion"},
			{Field: "rows[0].seats[0].view_note", Message: "must be left out unless restricted_view is true"},
		}},
		// A range far over the limit is counted and refused without its seats being built.
		{"a range past the highest position", []event.SeatRowInput{rangeRow("A", 1, 1, 2_000_000_000)},
			[]event.FieldError{{Field: "rows[0].range.to", Message: "must be between 1 and 10000"}}},
		{"over 2,000 seats in one request", []event.SeatRowInput{rangeRow("A", 1, 1, 1500), rangeRow("B", 2, 1, 600)},
			[]event.FieldError{{Field: "rows", Message: "must create at most 2000 seats at once; these rows have 2100"}}},
		// The database would refuse these too, but without saying which seats.
		{"two seats of the request at one place", []event.SeatRowInput{
			rangeRow("A", 1, 1, 3),
			{Label: "AA", Position: 1, Seats: []event.RowSeatInput{{Label: "9", Position: 2}}},
		}, []event.FieldError{{Field: "rows[1].seats[0]", Message: "is at the same row and seat position as rows[0].range (seat 2)"}}},
		{"two seats of the request with one label", []event.SeatRowInput{
			rangeRow("A", 1, 1, 3),
			{Label: "a", Position: 2, Seats: []event.RowSeatInput{{Label: "2", Position: 1}}},
		}, []event.FieldError{{Field: "rows[1].seats[0]", Message: "has the same row and seat label as rows[0].range (seat 2)"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tree.seats.CreateRows(t.Context(), tree.section.ID, tt.rows)
			var invalid *event.ValidationError
			if !errors.As(err, &invalid) {
				t.Fatalf("got %v, want a *event.ValidationError", err)
			}
			if !reflect.DeepEqual(invalid.Fields, tt.want) {
				t.Errorf("problems:\ngot  %v\nwant %v", invalid.Fields, tt.want)
			}
		})
	}
	if n := countAllSeats(t, tree); n != 0 {
		t.Errorf("seats stored: got %d, want 0", n)
	}
}

// Seats are created only in a seated section of a draft layout of an active hall and venue. The
// topmost refusal wins.
func TestSeatServiceCreateRows_Refusals(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, tree seatTree) uuid.UUID // returns the section to create in
		want  error
	}{
		{"unknown section", func(*testing.T, seatTree) uuid.UUID { return uuid.New() }, event.ErrSectionNotFound},
		{"standing section", func(t *testing.T, tree seatTree) uuid.UUID {
			return createSection(t, tree.sectionTree, floor("Floor")).ID
		}, event.ErrSectionNotSeated},
		{"active layout", func(t *testing.T, tree seatTree) uuid.UUID {
			createRows(t, tree, rangeRow("A", 1, 1, 1))
			activate(t, tree.sectionTree)
			return tree.section.ID
		}, event.ErrLayoutNotDraft},
		{"archived layout", func(t *testing.T, tree seatTree) uuid.UUID {
			if _, err := tree.layouts.Archive(t.Context(), tree.layout.ID, tree.layout.Version); err != nil {
				t.Fatalf("Archive: %v", err)
			}
			return tree.section.ID
		}, event.ErrLayoutArchived},
		{"archived hall", func(t *testing.T, tree seatTree) uuid.UUID {
			archiveHall(t, tree.halls, tree.hall)
			return tree.section.ID
		}, event.ErrHallArchived},
		{"archived venue", func(t *testing.T, tree seatTree) uuid.UUID {
			archiveVenue(t, tree.venues, tree.hall.VenueID)
			return tree.section.ID
		}, event.ErrVenueArchived},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tree := newSeatTree(t)
			sectionID := tt.setup(t, tree)
			before := countAllSeats(t, tree)

			_, err := tree.seats.CreateRows(t.Context(), sectionID, []event.SeatRowInput{rangeRow("B", 2, 1, 5)})
			if !errors.Is(err, tt.want) {
				t.Errorf("got %v, want %v", err, tt.want)
			}
			if n := countAllSeats(t, tree); n != before {
				t.Errorf("seats stored: got %d, want %d", n, before)
			}
		})
	}
}

// Seats already stored are only seen by the database's unique indexes; either clash refuses the
// whole request.
func TestSeatServiceCreateRows_APositionOrLabelsOfAStoredSeatStoreNothing(t *testing.T) {
	tree := newSeatTree(t)
	createRows(t, tree, rangeRow("A", 1, 1, 3))

	tests := []struct {
		name string
		row  event.SeatRowInput
		want error
	}{
		{"position", event.SeatRowInput{Label: "AA", Position: 1, Seats: []event.RowSeatInput{
			{Label: "4", Position: 4}, {Label: "9", Position: 3}}}, event.ErrSeatPositionTaken},
		{"labels, other case", event.SeatRowInput{Label: "a", Position: 2, Seats: []event.RowSeatInput{
			{Label: "1", Position: 1}}}, event.ErrSeatLabelTaken},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := tree.seats.CreateRows(t.Context(), tree.section.ID, []event.SeatRowInput{tt.row}); !errors.Is(err, tt.want) {
				t.Errorf("got %v, want %v", err, tt.want)
			}
			if n := countAllSeats(t, tree); n != 3 {
				t.Errorf("seats stored: got %d, want the first 3 only", n)
			}
		})
	}

	// Adding seats to an existing row is fine when they don't clash.
	if _, err := tree.seats.CreateRows(t.Context(), tree.section.ID, []event.SeatRowInput{rangeRow("A", 1, 4, 6)}); err != nil {
		t.Errorf("seats 4 to 6 of row A: %v", err)
	}
}

// Ten admins create the same row at once: the shared locks let them all through the checks, and
// the unique indexes let exactly one insert its seats.
func TestSeatServiceCreateRows_ConcurrentCreatesOfOneRowHaveOneWinner(t *testing.T) {
	tree := newSeatTree(t)

	const n = 10
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			_, errs[i] = tree.seats.CreateRows(t.Context(), tree.section.ID, []event.SeatRowInput{rangeRow("A", 1, 1, 20)})
		})
	}
	wg.Wait()

	var won int
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, event.ErrSeatPositionTaken) && !errors.Is(err, event.ErrSeatLabelTaken):
			t.Errorf("got %v, want nil or a seat conflict", err)
		}
	}
	if won != 1 || countAllSeats(t, tree) != 20 {
		t.Errorf("%d creates succeeded and %d seats stored, want 1 and 20", won, countAllSeats(t, tree))
	}
}

func TestSeatServiceList(t *testing.T) {
	tree := newSeatTree(t)
	createRows(t, tree, rangeRow("B", 2, 1, 2), rangeRow("A", 1, 1, 2))

	seats, err := tree.seats.List(t.Context(), tree.section.ID)
	if got, want := seatNames(seats), []string{"A1", "A2", "B1", "B2"}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, %v; want %q", got, err, want)
	}

	// A standing section can never have seats, so its list is refused, not empty; an unknown
	// section is an error too.
	standing := createSection(t, tree.sectionTree, floor("Floor"))
	if _, err := tree.seats.List(t.Context(), standing.ID); !errors.Is(err, event.ErrSectionNotSeated) {
		t.Errorf("standing section: got %v, want ErrSectionNotSeated", err)
	}
	empty := createSection(t, tree.sectionTree, block("Balcony"))
	if seats, err := tree.seats.List(t.Context(), empty.ID); err != nil || seats == nil || len(seats) != 0 {
		t.Errorf("seated section without seats: got %#v, %v; want an empty slice", seats, err)
	}
	if _, err := tree.seats.List(t.Context(), uuid.New()); !errors.Is(err, event.ErrSectionNotFound) {
		t.Errorf("unknown section: got %v, want ErrSectionNotFound", err)
	}
	if _, err := tree.seats.Get(t.Context(), uuid.New()); !errors.Is(err, event.ErrSeatNotFound) {
		t.Errorf("Get unknown: got %v, want ErrSeatNotFound", err)
	}
}

func TestSeatServiceUpdate_StoresTheCleanedValuesAndBumpsTheVersion(t *testing.T) {
	tree := newSeatTree(t)
	seat := createRows(t, tree, rangeRow("A", 1, 1, 1))[0]

	updated, err := tree.seats.Update(t.Context(), seat.ID, 1, func(in *event.SeatInput) error {
		in.SeatLabel = " 12A "
		in.SeatPosition = 12
		in.Type = event.SeatWheelchair
		in.RestrictedView = true
		in.ViewNote = new("Speaker tower")
		return nil
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.SeatLabel != "12A" || updated.SeatPosition != 12 || updated.Type != event.SeatWheelchair ||
		!updated.RestrictedView || *updated.ViewNote != "Speaker tower" || updated.Version != 2 {
		t.Errorf("got %+v; want the cleaned values, version 2", updated)
	}
	checkSeatUnchanged(t, tree.seats, updated)
}

func TestSeatServiceUpdate_RefusalsStoreNothing(t *testing.T) {
	tree := newSeatTree(t)
	seats := createRows(t, tree, rangeRow("A", 1, 1, 2))
	seat := seats[0]
	set := func(f func(in *event.SeatInput)) func(*event.SeatInput) error {
		return func(in *event.SeatInput) error { f(in); return nil }
	}

	tests := []struct {
		name    string
		id      uuid.UUID
		version int
		change  func(*event.SeatInput) error
		want    error
	}{
		{"unknown id", uuid.New(), 1, set(func(*event.SeatInput) {}), event.ErrSeatNotFound},
		{"other version", seat.ID, 2, set(func(*event.SeatInput) {}), event.ErrVersionMismatch},
		{"position of seat A2", seat.ID, 1, set(func(in *event.SeatInput) { in.SeatPosition = 2 }), event.ErrSeatPositionTaken},
		{"labels of seat A2", seat.ID, 1, set(func(in *event.SeatInput) { in.SeatLabel = "2" }), event.ErrSeatLabelTaken},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := tree.seats.Update(t.Context(), tt.id, tt.version, tt.change); !errors.Is(err, tt.want) {
				t.Errorf("got %v, want %v", err, tt.want)
			}
		})
	}

	_, err := tree.seats.Update(t.Context(), seat.ID, 1, set(func(in *event.SeatInput) {
		in.RowLabel = ""
		in.RowPosition = 0
		in.ViewNote = new("Pillar") // without a restricted view
	}))
	want := []event.FieldError{
		{Field: "row_label", Message: "is required"},
		{Field: "row_position", Message: "must be between 1 and 10000"},
		{Field: "view_note", Message: "must be left out unless restricted_view is true"},
	}
	// Unlike a new seat's, a changed seat's type doesn't default: emptying it is refused, not
	// silently made standard.
	_, typeErr := tree.seats.Update(t.Context(), seat.ID, 1, set(func(in *event.SeatInput) { in.Type = "" }))
	wantType := []event.FieldError{{Field: "type", Message: "must be standard, wheelchair or companion"}}
	var typeProblems *event.ValidationError
	if !errors.As(typeErr, &typeProblems) || !reflect.DeepEqual(typeProblems.Fields, wantType) {
		t.Errorf("empty type: got %v, want a *ValidationError with %v", typeErr, wantType)
	}
	var invalid *event.ValidationError
	if !errors.As(err, &invalid) || !reflect.DeepEqual(invalid.Fields, want) {
		t.Errorf("invalid values: got %v, want a *ValidationError with %v", err, want)
	}
	checkSeatUnchanged(t, tree.seats, seat)
}

func TestSeatServiceDelete(t *testing.T) {
	tree := newSeatTree(t)
	seat := createRows(t, tree, rangeRow("A", 1, 1, 1))[0]

	if err := tree.seats.Delete(t.Context(), seat.ID, 2); !errors.Is(err, event.ErrVersionMismatch) {
		t.Errorf("other version: got %v, want ErrVersionMismatch", err)
	}
	if err := tree.seats.Delete(t.Context(), seat.ID, 1); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := tree.seats.Delete(t.Context(), seat.ID, 1); !errors.Is(err, event.ErrSeatNotFound) {
		t.Errorf("delete again: got %v, want ErrSeatNotFound", err)
	}
}

func TestSeatServiceDeleteRow(t *testing.T) {
	tree := newSeatTree(t)
	createRows(t, tree, rangeRow("A", 1, 1, 3), rangeRow("B", 2, 1, 4))

	deleted, err := tree.seats.DeleteRow(t.Context(), tree.section.ID, " a ")
	if err != nil || deleted != 3 {
		t.Errorf("DeleteRow a: got %d, %v; want 3 seats", deleted, err)
	}
	if seats, _ := tree.seats.List(t.Context(), tree.section.ID); len(seats) != 4 {
		t.Errorf("seats left: got %d, want row B's 4", len(seats))
	}
	if _, err := tree.seats.DeleteRow(t.Context(), tree.section.ID, "A"); !errors.Is(err, event.ErrSeatRowNotFound) {
		t.Errorf("the deleted row again: got %v, want ErrSeatRowNotFound", err)
	}
	var invalid *event.ValidationError
	if _, err := tree.seats.DeleteRow(t.Context(), tree.section.ID, " "); !errors.As(err, &invalid) {
		t.Errorf("blank row: got %v, want a *ValidationError", err)
	}
	standing := createSection(t, tree.sectionTree, floor("Floor"))
	if _, err := tree.seats.DeleteRow(t.Context(), standing.ID, "A"); !errors.Is(err, event.ErrSectionNotSeated) {
		t.Errorf("standing section: got %v, want ErrSectionNotSeated", err)
	}
}

// Seats change only while their layout is a draft, and an archived parent refuses before the
// seat's version is checked.
func TestSeatServiceChanges_NeedADraftLayout(t *testing.T) {
	tree := newSeatTree(t)
	seat := createRows(t, tree, rangeRow("A", 1, 1, 2))[0]
	activate(t, tree.sectionTree)

	for _, version := range []int{1, 9} {
		t.Run(fmt.Sprintf("version %d", version), func(t *testing.T) {
			if _, err := tree.seats.Update(t.Context(), seat.ID, version, func(in *event.SeatInput) error {
				in.Aisle = true
				return nil
			}); !errors.Is(err, event.ErrLayoutNotDraft) {
				t.Errorf("update: got %v, want ErrLayoutNotDraft", err)
			}
			if err := tree.seats.Delete(t.Context(), seat.ID, version); !errors.Is(err, event.ErrLayoutNotDraft) {
				t.Errorf("delete: got %v, want ErrLayoutNotDraft", err)
			}
		})
	}
	if _, err := tree.seats.DeleteRow(t.Context(), tree.section.ID, "A"); !errors.Is(err, event.ErrLayoutNotDraft) {
		t.Errorf("delete row: got %v, want ErrLayoutNotDraft", err)
	}
	checkSeatUnchanged(t, tree.seats, seat)
}

// Activating a layout needs a seat in every seated section; the error names the empty ones.
func TestLayoutServiceActivate_NeedsASeatInEverySeatedSection(t *testing.T) {
	tree := newSeatTree(t)
	balcony := createSection(t, tree.sectionTree, block("Balcony"))
	createSection(t, tree.sectionTree, floor("Floor")) // a standing section needs no seats

	_, err := tree.layouts.Activate(t.Context(), tree.layout.ID, 1)
	var empty *event.EmptySeatedSectionsError
	if !errors.As(err, &empty) || !reflect.DeepEqual(empty.Sections, []string{"Block 101", "Balcony"}) {
		t.Fatalf("got %v, want an *EmptySeatedSectionsError naming Block 101 and Balcony", err)
	}

	createRows(t, tree, rangeRow("A", 1, 1, 10))
	if _, err := tree.seats.CreateRows(t.Context(), balcony.ID, []event.SeatRowInput{rangeRow("A", 1, 1, 5)}); err != nil {
		t.Fatalf("CreateRows in Balcony: %v", err)
	}
	if layout, err := tree.layouts.Activate(t.Context(), tree.layout.ID, 1); err != nil || layout.Status != event.LayoutActive {
		t.Errorf("activate with seats: got %+v, %v; want active", layout, err)
	}
}

// The race the layout lock is for, with seats: an activation is in progress (it holds the layout
// FOR UPDATE and has made it active) while the section's only row is deleted. The delete must
// wait, then see the layout active and refuse, so an active layout never ends up with an empty
// seated section.
func TestSeatServiceDeleteRow_WaitsForAnActivationInProgressAndIsRefused(t *testing.T) {
	tree := newSeatTree(t)
	ctx := t.Context()
	createRows(t, tree, rangeRow("A", 1, 1, 3))

	activation, err := tree.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = activation.Rollback(ctx) }() // a no-op once committed
	if _, err := activation.Exec(ctx, "SELECT 1 FROM layouts WHERE id = $1 FOR UPDATE", tree.layout.ID); err != nil {
		t.Fatalf("lock layout: %v", err)
	}
	if _, err := activation.Exec(ctx,
		"UPDATE layouts SET status = 'active', version = version + 1 WHERE id = $1", tree.layout.ID); err != nil {
		t.Fatalf("activate: %v", err)
	}

	done := make(chan error, 1) // buffered, so the goroutine never blocks on sending
	go func() {
		_, err := tree.seats.DeleteRow(ctx, tree.section.ID, "A")
		done <- err
	}()
	waitForALockWait(t, tree.pool)

	if err := activation.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := <-done; !errors.Is(err, event.ErrLayoutNotDraft) {
		t.Errorf("delete row after the activation: got %v, want ErrLayoutNotDraft", err)
	}
	if n := countAllSeats(t, tree); n != 3 {
		t.Errorf("seats: got %d, want all 3 kept", n)
	}
}

// A seat change locks the venue, the hall, the layout, the section and then the seat, for the
// reason given at TestHallServiceChange_LocksTheVenueBeforeTheHall: another transaction holds one
// level, as a delete in progress would, and the change must wait without holding anything below.
func TestSeatServiceChange_LocksTheTreeFromTheTop(t *testing.T) {
	tests := []struct {
		held string
		free []string
	}{
		{"venues", []string{"halls", "layouts", "sections", "seats"}},
		{"halls", []string{"layouts", "sections", "seats"}},
		{"layouts", []string{"sections", "seats"}},
		{"sections", []string{"seats"}},
	}
	for _, tt := range tests {
		t.Run(tt.held+" held", func(t *testing.T) {
			tree := newSeatTree(t)
			ctx := t.Context()
			seat := createRows(t, tree, rangeRow("A", 1, 1, 1))[0]
			idOf := map[string]uuid.UUID{
				"venues": tree.hall.VenueID, "halls": tree.hall.ID, "layouts": tree.layout.ID,
				"sections": tree.section.ID, "seats": seat.ID,
			}

			held, err := tree.pool.Begin(ctx)
			if err != nil {
				t.Fatalf("Begin: %v", err)
			}
			defer func() { _ = held.Rollback(ctx) }() // a no-op once rolled back below
			// The table names are the test's own constants, never input, so Sprintf is safe here.
			if _, err := held.Exec(ctx, fmt.Sprintf("SELECT 1 FROM %s WHERE id = $1 FOR UPDATE", tt.held), idOf[tt.held]); err != nil {
				t.Fatalf("hold %s: %v", tt.held, err)
			}

			done := make(chan error, 1)
			go func() {
				_, err := tree.seats.Update(ctx, seat.ID, seat.Version, func(in *event.SeatInput) error {
					in.Aisle = true
					return nil
				})
				done <- err
			}()
			waitForALockWait(t, tree.pool)

			// NOWAIT fails at once (SQLSTATE 55P03) instead of waiting if anyone holds the row.
			for _, table := range tt.free {
				query := fmt.Sprintf("SELECT 1 FROM %s WHERE id = $1 FOR UPDATE NOWAIT", table)
				if _, err := tree.pool.Exec(ctx, query, idOf[table]); err != nil {
					t.Errorf("%s: locked while the change waits above it: %v", table, err)
				}
			}

			if err := held.Rollback(ctx); err != nil {
				t.Fatalf("Rollback: %v", err)
			}
			if err := <-done; err != nil {
				t.Errorf("Update after the lock was released: %v", err)
			}
		})
	}
}

func TestSeatService_DatabaseFailureIsNoneOfTheModulesErrors(t *testing.T) {
	tree := newSeatTree(t)
	seat := createRows(t, tree, rangeRow("A", 1, 1, 1))[0]
	tree.pool.Close() // every query now fails; Close may be called again by the cleanup

	calls := map[string]func() error{
		"Get": func() error { _, err := tree.seats.Get(t.Context(), seat.ID); return err },
		"CreateRows": func() error {
			_, err := tree.seats.CreateRows(t.Context(), tree.section.ID, []event.SeatRowInput{rangeRow("B", 2, 1, 2)})
			return err
		},
		"List": func() error { _, err := tree.seats.List(t.Context(), tree.section.ID); return err },
		"Update": func() error {
			_, err := tree.seats.Update(t.Context(), seat.ID, 1, func(*event.SeatInput) error { return nil })
			return err
		},
		"Delete":    func() error { return tree.seats.Delete(t.Context(), seat.ID, 1) },
		"DeleteRow": func() error { _, err := tree.seats.DeleteRow(t.Context(), tree.section.ID, "A"); return err },
	}
	moduleErrors := []error{
		event.ErrSeatNotFound, event.ErrSeatRowNotFound, event.ErrSectionNotSeated, event.ErrSeatPositionTaken,
		event.ErrSeatLabelTaken, event.ErrSectionNotFound, event.ErrLayoutNotDraft, event.ErrLayoutArchived,
		event.ErrHallArchived, event.ErrVenueArchived, event.ErrVersionMismatch,
	}
	for name, call := range calls {
		err := call()
		var invalid *event.ValidationError
		if err == nil || errors.As(err, &invalid) {
			t.Errorf("%s: got %v, want a database error", name, err)
			continue
		}
		for _, moduleErr := range moduleErrors {
			if errors.Is(err, moduleErr) {
				t.Errorf("%s: got %v, want a database error", name, err)
			}
		}
	}
}
