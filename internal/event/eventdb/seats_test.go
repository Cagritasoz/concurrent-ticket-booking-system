package eventdb_test

import (
	"errors"
	"fmt"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/platform/postgres"
)

// seatSpec is one seat for seatRows, with the defaults of a standard seat.
type seatSpec struct {
	row, seat         string
	rowPos, seatPos   int32
	typ               string // "" means standard
	restricted, aisle bool
	viewNote          string // "" means none
}

// seatRows builds CreateSeats' column arrays from seat specs, the way the service will.
func seatRows(sectionID uuid.UUID, seats ...seatSpec) eventdb.CreateSeatsParams {
	p := eventdb.CreateSeatsParams{SectionID: sectionID}
	for _, s := range seats {
		typ := s.typ
		if typ == "" {
			typ = "standard"
		}
		p.RowLabels = append(p.RowLabels, s.row)
		p.SeatLabels = append(p.SeatLabels, s.seat)
		p.RowPositions = append(p.RowPositions, s.rowPos)
		p.SeatPositions = append(p.SeatPositions, s.seatPos)
		p.Types = append(p.Types, typ)
		p.RestrictedViews = append(p.RestrictedViews, s.restricted)
		p.ViewNotes = append(p.ViewNotes, s.viewNote)
		p.Aisles = append(p.Aisles, s.aisle)
	}
	return p
}

// row returns the specs of a row of n standard seats labelled 1..n, at row position pos.
func row(label string, pos int32, n int) []seatSpec {
	seats := make([]seatSpec, n)
	for i := range n {
		seats[i] = seatSpec{row: label, seat: fmt.Sprint(i + 1), rowPos: pos, seatPos: int32(i + 1)}
	}
	return seats
}

// newSeatedSection stores a venue, a hall, a draft layout and a seated section, and returns the
// section.
func newSeatedSection(t *testing.T, pool *pgxpool.Pool) eventdb.Section {
	t.Helper()
	return createSection(t, eventdb.New(pool), seated(newDraftLayout(t, pool).ID, "Block 101", 1))
}

// createSeats stores the seats and returns them.
func createSeats(t *testing.T, q *eventdb.Queries, params eventdb.CreateSeatsParams) []eventdb.Seat {
	t.Helper()
	seats, err := q.CreateSeats(t.Context(), params)
	if err != nil {
		t.Fatalf("CreateSeats: %v", err)
	}
	return seats
}

// countSeats returns how many seats the section has.
func countSeats(t *testing.T, q *eventdb.Queries, sectionID uuid.UUID) int {
	t.Helper()
	seats, err := q.ListSeats(t.Context(), sectionID)
	if err != nil {
		t.Fatalf("ListSeats: %v", err)
	}
	return len(seats)
}

func TestCreateSeats_StoresEverySeatWithEveryColumn(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	section := newSeatedSection(t, pool)

	seats := createSeats(t, q, seatRows(section.ID,
		seatSpec{row: "A", seat: "1", rowPos: 1, seatPos: 1, aisle: true},
		seatSpec{row: "A", seat: "2", rowPos: 1, seatPos: 2, typ: "wheelchair"},
		seatSpec{row: "A", seat: "3", rowPos: 1, seatPos: 4, typ: "companion", restricted: true, viewNote: "Pillar"},
	))

	if len(seats) != 3 {
		t.Fatalf("got %d seats, want 3", len(seats))
	}
	keys := map[uuid.UUID]bool{}
	for _, s := range seats {
		if s.SectionID != section.ID || s.SectionKind != "seated" || s.Version != 1 || s.CreatedAt.IsZero() {
			t.Errorf("seat %s%s: %+v; want the section, kind seated, version 1, a creation time", s.RowLabel, s.SeatLabel, s)
		}
		keys[s.PhysicalSeatKey] = true
	}
	if len(keys) != 3 {
		t.Errorf("physical seat keys: got %d different ones, want one per seat", len(keys))
	}

	// Read back separately, in the list's order: what RETURNING gave is what is stored.
	stored, err := q.ListSeats(t.Context(), section.ID)
	if err != nil {
		t.Fatalf("ListSeats: %v", err)
	}
	got := fmt.Sprintf("%s%s %d %s %t %v %t | %s%s %d %s | %s%s %d %s %t %s",
		stored[0].RowLabel, stored[0].SeatLabel, stored[0].SeatPosition, stored[0].Type, stored[0].RestrictedView, stored[0].ViewNote, stored[0].Aisle,
		stored[1].RowLabel, stored[1].SeatLabel, stored[1].SeatPosition, stored[1].Type,
		stored[2].RowLabel, stored[2].SeatLabel, stored[2].SeatPosition, stored[2].Type, stored[2].RestrictedView, *stored[2].ViewNote)
	if want := "A1 1 standard false <nil> true | A2 2 wheelchair | A3 4 companion true Pillar"; got != want {
		t.Errorf("stored seats:\ngot  %s\nwant %s", got, want)
	}
}

// The seat service turns these errors into its own by the constraint's name, so the names are
// checked here, next to the query that breaks them. Any of them stores none of the seats.
func TestCreateSeats_RefusalsStoreNone(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	section := newSeatedSection(t, pool)
	createSeats(t, q, seatRows(section.ID, row("A", 1, 3)...))
	floor := createSection(t, q, standing(section.LayoutID, "Floor", 2))

	tests := []struct {
		name      string
		params    eventdb.CreateSeatsParams
		violation func(error) bool
		want      string
	}{
		{"unknown section", seatRows(uuid.New(), row("B", 2, 2)...),
			func(err error) bool { return postgres.IsForeignKeyViolation(err, "seats_section_id_fkey") }, "seats_section_id_fkey"},
		// Seats reference the section with its kind, always seated: a standing section has none.
		{"standing section", seatRows(floor.ID, row("B", 2, 2)...),
			func(err error) bool { return postgres.IsForeignKeyViolation(err, "seats_section_id_fkey") }, "seats_section_id_fkey"},
		{"a position the section has", seatRows(section.ID, append(row("B", 2, 2), seatSpec{row: "C", seat: "9", rowPos: 1, seatPos: 2})...),
			func(err error) bool { return postgres.IsUniqueViolation(err, "seats_section_id_position_key") }, "seats_section_id_position_key"},
		{"labels the section has, other case", seatRows(section.ID, seatSpec{row: "a", seat: "1", rowPos: 9, seatPos: 1}),
			func(err error) bool { return postgres.IsUniqueViolation(err, "seats_section_id_label_key") }, "seats_section_id_label_key"},
		{"a position twice in one call", seatRows(section.ID,
			seatSpec{row: "D", seat: "1", rowPos: 4, seatPos: 1}, seatSpec{row: "D", seat: "2", rowPos: 4, seatPos: 1}),
			func(err error) bool { return postgres.IsUniqueViolation(err, "seats_section_id_position_key") }, "seats_section_id_position_key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := q.CreateSeats(t.Context(), tt.params)
			if !tt.violation(err) {
				t.Errorf("got %v, want a violation of %s", err, tt.want)
			}
			if n := countSeats(t, q, section.ID); n != 3 {
				t.Errorf("seats stored: got %d, want the first 3 only", n)
			}
		})
	}
}

func TestCreateSeats_BrokenRuleIsACheckViolation(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	section := newSeatedSection(t, pool)

	tests := []struct {
		name       string
		seat       seatSpec
		constraint string
	}{
		// The service checks these first; the CHECKs are the last line.
		{"blank row label", seatSpec{row: " ", seat: "1", rowPos: 1, seatPos: 1}, "seats_row_label_check"},
		{"seat label over 10 characters", seatSpec{row: "A", seat: "12345678901", rowPos: 1, seatPos: 1}, "seats_seat_label_check"},
		{"row position 0", seatSpec{row: "A", seat: "1", rowPos: 0, seatPos: 1}, "seats_row_position_check"},
		{"unknown type", seatSpec{row: "A", seat: "1", rowPos: 1, seatPos: 1, typ: "vip"}, "seats_type_check"},
		{"view note without a restricted view", seatSpec{row: "A", seat: "1", rowPos: 1, seatPos: 1, viewNote: "Pillar"},
			"seats_view_note_only_restricted"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := q.CreateSeats(t.Context(), seatRows(section.ID, tt.seat))
			if !postgres.IsCheckViolation(err, tt.constraint) {
				t.Errorf("got %v, want a violation of %s", err, tt.constraint)
			}
		})
	}
}

func TestGetSeat_UnknownIDIsErrNoRows(t *testing.T) {
	q := eventdb.New(newPool(t))

	for name, get := range map[string]func(*eventdb.Queries) error{
		"GetSeat":          func(q *eventdb.Queries) error { _, err := q.GetSeat(t.Context(), uuid.New()); return err },
		"GetSeatForUpdate": func(q *eventdb.Queries) error { _, err := q.GetSeatForUpdate(t.Context(), uuid.New()); return err },
	} {
		t.Run(name, func(t *testing.T) {
			if err := get(q); !errors.Is(err, pgx.ErrNoRows) {
				t.Errorf("got %v, want pgx.ErrNoRows", err)
			}
		})
	}
}

func TestListSeats_RowByRowSeatBySeat(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	section := newSeatedSection(t, pool)
	other := createSection(t, q, seated(section.LayoutID, "Block 102", 2))
	// Labels don't sort ("10" before "9", "AA" after "Z"), so the positions give the order.
	createSeats(t, q, seatRows(section.ID,
		seatSpec{row: "AA", seat: "10", rowPos: 2, seatPos: 2},
		seatSpec{row: "Z", seat: "9", rowPos: 1, seatPos: 2},
		seatSpec{row: "AA", seat: "9", rowPos: 2, seatPos: 1},
		seatSpec{row: "Z", seat: "10", rowPos: 1, seatPos: 1},
	))
	createSeats(t, q, seatRows(other.ID, row("A", 1, 2)...))

	seats, err := q.ListSeats(t.Context(), section.ID)
	if err != nil {
		t.Fatalf("ListSeats: %v", err)
	}
	var got []string
	for _, s := range seats {
		got = append(got, s.RowLabel+"-"+s.SeatLabel)
	}
	if want := []string{"Z-10", "Z-9", "AA-9", "AA-10"}; !equalNames(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}

	for name, sectionID := range map[string]uuid.UUID{
		"section without seats": createSection(t, q, seated(section.LayoutID, "Balcony", 3)).ID,
		"unknown section":       uuid.New(),
	} {
		if seats, err := q.ListSeats(t.Context(), sectionID); err != nil || seats == nil || len(seats) != 0 {
			t.Errorf("%s: got %#v, %v; want an empty slice, not nil", name, seats, err)
		}
	}
}

func TestUpdateSeat_ReplacesColumnsAndBumpsVersion(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	created := createSeats(t, q, seatRows(newSeatedSection(t, pool).ID, row("A", 1, 1)...))[0]

	updated, err := q.UpdateSeat(t.Context(), eventdb.UpdateSeatParams{
		ID: created.ID, Version: created.Version, RowLabel: "B", SeatLabel: "12A", RowPosition: 2, SeatPosition: 7,
		Type: "wheelchair", RestrictedView: true, ViewNote: new("Speaker tower"), Aisle: true,
	})
	if err != nil {
		t.Fatalf("UpdateSeat: %v", err)
	}
	if updated.RowLabel != "B" || updated.SeatLabel != "12A" || updated.RowPosition != 2 || updated.SeatPosition != 7 ||
		updated.Type != "wheelchair" || !updated.RestrictedView || *updated.ViewNote != "Speaker tower" || !updated.Aisle {
		t.Errorf("got %+v, want every new value", updated)
	}
	if updated.Version != created.Version+1 || updated.PhysicalSeatKey != created.PhysicalSeatKey ||
		updated.SectionID != created.SectionID || !updated.UpdatedAt.After(created.UpdatedAt) {
		t.Errorf("got %+v; want version %d, the same physical seat key and section, a later updated_at",
			updated, created.Version+1)
	}

	// No match is ErrNoRows: an unknown id or another version.
	for name, params := range map[string]eventdb.UpdateSeatParams{
		"unknown id":    {ID: uuid.New(), Version: 1, RowLabel: "A", SeatLabel: "1", RowPosition: 1, SeatPosition: 1, Type: "standard"},
		"other version": {ID: created.ID, Version: created.Version, RowLabel: "A", SeatLabel: "1", RowPosition: 1, SeatPosition: 1, Type: "standard"},
	} {
		if _, err := q.UpdateSeat(t.Context(), params); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("%s: got %v, want pgx.ErrNoRows", name, err)
		}
	}
}

func TestUpdateSeat_APositionOrLabelsOfAnotherSeatIsAUniqueViolation(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	seats := createSeats(t, q, seatRows(newSeatedSection(t, pool).ID, row("A", 1, 2)...))
	second := seats[1]
	update := func(seatLabel string, seatPos int32) error {
		_, err := q.UpdateSeat(t.Context(), eventdb.UpdateSeatParams{
			ID: second.ID, Version: second.Version, RowLabel: "A", SeatLabel: seatLabel,
			RowPosition: 1, SeatPosition: seatPos, Type: "standard",
		})
		return err
	}

	if err := update("2", 1); !postgres.IsUniqueViolation(err, "seats_section_id_position_key") {
		t.Errorf("position of seat A1: got %v, want a violation of seats_section_id_position_key", err)
	}
	if err := update("1", 2); !postgres.IsUniqueViolation(err, "seats_section_id_label_key") {
		t.Errorf("labels of seat A1: got %v, want a violation of seats_section_id_label_key", err)
	}
}

func TestDeleteSeat_DeletesOnlyTheExpectedVersion(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	created := createSeats(t, q, seatRows(newSeatedSection(t, pool).ID, row("A", 1, 1)...))[0]

	for _, step := range []struct {
		name    string
		version int32
		want    int64
	}{
		{"other version", created.Version + 1, 0},
		{"current version", created.Version, 1},
		{"already deleted", created.Version, 0},
	} {
		deleted, err := q.DeleteSeat(t.Context(), eventdb.DeleteSeatParams{ID: created.ID, Version: step.version})
		if err != nil {
			t.Fatalf("%s: DeleteSeat: %v", step.name, err)
		}
		if deleted != step.want {
			t.Errorf("%s: deleted %d rows, want %d", step.name, deleted, step.want)
		}
	}
}

func TestDeleteSeatRow_DeletesOneRowOfOneSection(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	section := newSeatedSection(t, pool)
	other := createSection(t, q, seated(section.LayoutID, "Block 102", 2))
	createSeats(t, q, seatRows(section.ID, append(row("A", 1, 3), row("B", 2, 4)...)...))
	createSeats(t, q, seatRows(other.ID, row("A", 1, 2)...))

	for _, step := range []struct {
		name string
		row  string
		want int64
	}{
		{"row A, by its label in another case", "a", 3},
		{"again", "A", 0},
		{"a row the section doesn't have", "Z", 0},
	} {
		deleted, err := q.DeleteSeatRow(t.Context(), eventdb.DeleteSeatRowParams{SectionID: section.ID, RowLabel: step.row})
		if err != nil {
			t.Fatalf("%s: DeleteSeatRow: %v", step.name, err)
		}
		if deleted != step.want {
			t.Errorf("%s: deleted %d seats, want %d", step.name, deleted, step.want)
		}
	}
	if n := countSeats(t, q, section.ID); n != 4 {
		t.Errorf("seats left in the section: got %d, want row B's 4", n)
	}
	if n := countSeats(t, q, other.ID); n != 2 {
		t.Errorf("seats of the other section: got %d, want 2", n)
	}
}

// Deleting a section deletes its seats (ON DELETE CASCADE).
func TestDeleteSection_DeletesItsSeats(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	section := newSeatedSection(t, pool)
	createSeats(t, q, seatRows(section.ID, row("A", 1, 5)...))

	if _, err := q.DeleteSection(t.Context(), eventdb.DeleteSectionParams{ID: section.ID, Version: section.Version}); err != nil {
		t.Fatalf("DeleteSection: %v", err)
	}
	if n := countSeats(t, q, section.ID); n != 0 {
		t.Errorf("seats after the section was deleted: got %d, want 0", n)
	}
}

func TestListEmptySeatedSections_OnlySeatedSectionsWithoutSeats(t *testing.T) {
	pool := newPool(t)
	q := eventdb.New(pool)
	layout := newDraftLayout(t, pool)
	other := newDraftLayout(t, pool)
	full := createSection(t, q, seated(layout.ID, "Stalls", 1))
	createSeats(t, q, seatRows(full.ID, row("A", 1, 2)...))
	createSection(t, q, standing(layout.ID, "Floor", 2)) // a standing section sells its capacity
	createSection(t, q, seated(layout.ID, "Upper Balcony", 4))
	createSection(t, q, seated(layout.ID, "Balcony", 3))
	createSection(t, q, seated(other.ID, "Box", 1)) // another layout's

	names, err := q.ListEmptySeatedSections(t.Context(), layout.ID)
	if err != nil {
		t.Fatalf("ListEmptySeatedSections: %v", err)
	}
	if want := []string{"Balcony", "Upper Balcony"}; !equalNames(names, want) {
		t.Errorf("got %q, want %q", names, want)
	}
	if names, err := q.ListEmptySeatedSections(t.Context(), uuid.New()); err != nil || len(names) != 0 {
		t.Errorf("unknown layout: got %q, %v; want none", names, err)
	}
}

// GetSectionForShare is how a seat change checks its section: a second shared lock is granted
// at once (two seat changes in one section), but deleting the section waits until the first
// transaction ends.
func TestGetSectionForShare_DeletingWaitsUntilTheCommit(t *testing.T) {
	pool := newPool(t)
	section := newSeatedSection(t, pool)

	holder, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = holder.Rollback(t.Context()) }() // a no-op once committed
	if _, err := eventdb.New(holder).GetSectionForShare(t.Context(), section.ID); err != nil {
		t.Fatalf("GetSectionForShare: %v", err)
	}

	// other runs fn in its own transaction that waits at most 100 ms for a lock.
	other := func(fn func(q *eventdb.Queries) error) error {
		return postgres.WithTx(t.Context(), pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(t.Context(), `SET LOCAL lock_timeout = '100ms'`); err != nil {
				return err
			}
			return fn(eventdb.New(tx))
		})
	}
	deleteSection := func(q *eventdb.Queries) error {
		_, err := q.DeleteSection(t.Context(), eventdb.DeleteSectionParams{ID: section.ID, Version: section.Version})
		return err
	}

	if err := other(func(q *eventdb.Queries) error {
		_, err := q.GetSectionForShare(t.Context(), section.ID)
		return err
	}); err != nil {
		t.Errorf("a second shared lock: got %v, want it granted at once", err)
	}

	var pgErr *pgconn.PgError
	if err := other(deleteSection); !errors.As(err, &pgErr) || pgErr.Code != lockNotAvailable {
		t.Errorf("delete while the shared lock is held: got %v, want SQLSTATE %s (it has to wait)", err, lockNotAvailable)
	}

	if err := holder.Commit(t.Context()); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := other(deleteSection); err != nil {
		t.Errorf("delete after the commit: %v", err)
	}
}

func TestGetSectionForShare_UnknownIDIsErrNoRows(t *testing.T) {
	q := eventdb.New(newPool(t))

	if _, err := q.GetSectionForShare(t.Context(), uuid.New()); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("got %v, want pgx.ErrNoRows", err)
	}
}
