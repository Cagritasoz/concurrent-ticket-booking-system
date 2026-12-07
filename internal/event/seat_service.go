package event

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/event/eventdb"
	"github.com/Cagritasoz/concurrent-ticket-booking-system/internal/platform/postgres"
)

// SeatService holds the rules for seats, like SectionService for sections. It is safe for
// concurrent use; one instance serves every request.
//
// Seats are part of their layout's definition, like sections, so every change to them (creating
// rows, changing a seat, deleting a seat or a row) needs the layout to be a draft and the section
// to be seated. Each change locks the venue, the hall, the layout and the section with shared
// locks (FOR SHARE), the parent before the child; the layout's lock keeps it a draft until the
// commit (activating it waits, and checks then that every seated section has seats), and the
// section's keeps it from being deleted meanwhile. Changes in one section don't block each other.
type SeatService struct {
	pool    *pgxpool.Pool
	queries *eventdb.Queries
}

// NewSeatService creates the service on a connection pool. cmd/ticketing calls it once at
// startup.
func NewSeatService(pool *pgxpool.Pool) *SeatService {
	return &SeatService{pool: pool, queries: eventdb.New(pool)}
}

// Get returns the seat with this id, or ErrSeatNotFound.
func (s *SeatService) Get(ctx context.Context, id uuid.UUID) (Seat, error) {
	row, err := s.queries.GetSeat(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Seat{}, ErrSeatNotFound
	}
	if err != nil {
		return Seat{}, fmt.Errorf("get seat %s: %w", id, err)
	}
	return toSeat(row), nil
}

// CreateRows creates the rows' seats in the section, all of them or none, and returns them in the
// section's order (row, then seat). It fails, storing nothing, with a *ValidationError for
// invalid rows (see expandRows), ErrSectionNotFound, ErrVenueArchived, ErrHallArchived,
// ErrLayoutArchived, ErrLayoutNotDraft, ErrSectionNotSeated, or ErrSeatPositionTaken or
// ErrSeatLabelTaken if a seat the section already has is at one of the positions or has one of
// the labels.
//
// The rows are checked before the database is asked anything. Then, in one transaction,
// lockSection checks the tree and the seats are inserted in one statement (CreateSeats), however
// many there are.
func (s *SeatService) CreateRows(ctx context.Context, sectionID uuid.UUID, rows []SeatRowInput) ([]Seat, error) {
	seats, err := expandRows(rows)
	if err != nil {
		return nil, err
	}
	params := eventdb.CreateSeatsParams{SectionID: sectionID}
	for _, seat := range seats {
		note := "" // '' is "no note" in CreateSeats' arrays
		if seat.ViewNote != nil {
			note = *seat.ViewNote
		}
		params.RowLabels = append(params.RowLabels, seat.RowLabel)
		params.SeatLabels = append(params.SeatLabels, seat.SeatLabel)
		params.RowPositions = append(params.RowPositions, int32(seat.RowPosition)) // expandRows checked the range
		params.SeatPositions = append(params.SeatPositions, int32(seat.SeatPosition))
		params.Types = append(params.Types, string(seat.Type))
		params.RestrictedViews = append(params.RestrictedViews, seat.RestrictedView)
		params.ViewNotes = append(params.ViewNotes, note)
		params.Aisles = append(params.Aisles, seat.Aisle)
	}

	var created []Seat
	err = postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		if err := lockSection(ctx, q, sectionID); err != nil {
			return err
		}
		rows, err := q.CreateSeats(ctx, params)
		if err := seatConflict(err); err != nil {
			return err
		}
		if err != nil {
			// seats_section_id_fkey can't break (the section is locked and seated), nor can the
			// CHECKs (expandRows checked them): either would be our bug.
			return fmt.Errorf("create seats in section %s: %w", sectionID, err)
		}
		created = make([]Seat, len(rows))
		for i, row := range rows {
			created[i] = toSeat(row)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// RETURNING gives the rows in no promised order; the caller gets the section's.
	slices.SortFunc(created, func(a, b Seat) int {
		return cmp.Or(cmp.Compare(a.RowPosition, b.RowPosition), cmp.Compare(a.SeatPosition, b.SeatPosition))
	})
	return created, nil
}

// List returns every seat of the section, row by row and seat by seat. There is no paging: a seat
// map needs a section's seats at once. An unknown section is ErrSectionNotFound, and a standing
// one ErrSectionNotSeated, as for the seat changes: an empty list would read as "no seats yet",
// but a standing section can never have any. The seats of any seated section can be listed,
// whatever its layout's status.
func (s *SeatService) List(ctx context.Context, sectionID uuid.UUID) ([]Seat, error) {
	section, err := s.queries.GetSection(ctx, sectionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrSectionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get section %s: %w", sectionID, err)
	}
	if SectionKind(section.Kind) != SectionSeated {
		return nil, ErrSectionNotSeated
	}

	rows, err := s.queries.ListSeats(ctx, sectionID)
	if err != nil {
		return nil, fmt.Errorf("list seats of section %s: %w", sectionID, err)
	}
	seats := make([]Seat, len(rows)) // [] in JSON when there are none, not null
	for i, row := range rows {
		seats[i] = toSeat(row)
	}
	return seats, nil
}

// Update changes the seat with this id and returns it as stored, like SectionService.Update:
// change gets the seat's current values while the row is locked, and the result is checked with
// SeatInput.clean. It fails, storing nothing, with ErrSeatNotFound, ErrVenueArchived,
// ErrHallArchived, ErrLayoutArchived, ErrLayoutNotDraft, ErrVersionMismatch, an error from
// change, a *ValidationError, ErrSeatPositionTaken or ErrSeatLabelTaken.
func (s *SeatService) Update(ctx context.Context, id uuid.UUID, version int, change func(in *SeatInput) error) (Seat, error) {
	var updated Seat
	err := s.change(ctx, id, version, func(q *eventdb.Queries, row eventdb.Seat) error {
		in := toSeat(row).input()
		if err := change(&in); err != nil {
			return err
		}
		in, err := in.clean()
		if err != nil {
			return err
		}
		stored, err := q.UpdateSeat(ctx, eventdb.UpdateSeatParams{
			ID:             id,
			Version:        row.Version,
			RowLabel:       in.RowLabel,
			SeatLabel:      in.SeatLabel,
			RowPosition:    int32(in.RowPosition), // clean checked the range
			SeatPosition:   int32(in.SeatPosition),
			Type:           string(in.Type),
			RestrictedView: in.RestrictedView,
			ViewNote:       in.ViewNote,
			Aisle:          in.Aisle,
		})
		if err := seatConflict(err); err != nil {
			return err
		}
		if err != nil {
			return fmt.Errorf("update seat %s: %w", id, err)
		}
		updated = toSeat(stored)
		return nil
	})
	if err != nil {
		return Seat{}, err
	}
	return updated, nil
}

// Delete removes the seat with this id. It fails with ErrSeatNotFound, ErrVenueArchived,
// ErrHallArchived, ErrLayoutArchived, ErrLayoutNotDraft, ErrVersionMismatch or ErrSeatHasTickets (a
// ticket of an event uses it: take it out of its tier first).
func (s *SeatService) Delete(ctx context.Context, id uuid.UUID, version int) error {
	return s.change(ctx, id, version, func(q *eventdb.Queries, row eventdb.Seat) error {
		deleted, err := q.DeleteSeat(ctx, eventdb.DeleteSeatParams{ID: id, Version: row.Version})
		if ticketsUse(err) {
			return ErrSeatHasTickets
		}
		if err != nil {
			return fmt.Errorf("delete seat %s: %w", id, err)
		}
		if deleted != 1 {
			// The row is locked and its version was just checked, so it can't be gone.
			return fmt.Errorf("delete seat %s: deleted %d rows, want 1", id, deleted)
		}
		return nil
	})
}

// DeleteRow removes every seat of the section's row with this label (ignoring case) and returns
// how many it removed: the opposite of CreateRows for one row. Like a bulk create it checks no
// seat versions. It fails with a *ValidationError for a blank label, ErrSectionNotFound,
// ErrVenueArchived, ErrHallArchived, ErrLayoutArchived, ErrLayoutNotDraft, ErrSectionNotSeated,
// ErrSeatRowNotFound if the section has no such row, or ErrSeatHasTickets if a seat of the row
// has a ticket (nothing is deleted then).
func (s *SeatService) DeleteRow(ctx context.Context, sectionID uuid.UUID, rowLabel string) (int, error) {
	rowLabel = strings.TrimSpace(rowLabel)
	if rowLabel == "" {
		return 0, &ValidationError{Fields: []FieldError{{Field: "row", Message: "is required"}}}
	}

	var deleted int64
	err := postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		if err := lockSection(ctx, q, sectionID); err != nil {
			return err
		}
		var err error
		deleted, err = q.DeleteSeatRow(ctx, eventdb.DeleteSeatRowParams{SectionID: sectionID, RowLabel: rowLabel})
		if ticketsUse(err) {
			return ErrSeatHasTickets
		}
		if err != nil {
			return fmt.Errorf("delete row %q of section %s: %w", rowLabel, sectionID, err)
		}
		if deleted == 0 {
			return ErrSeatRowNotFound
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return int(deleted), nil
}

// change runs the checks every change to an existing seat shares, in one transaction, and then
// fn, like SectionService.change one level down: read the seat to learn its section, lockSection,
// lock the seat (FOR UPDATE) and check its version. The tree's refusals come before the version,
// for the reason given at HallService.change.
func (s *SeatService) change(ctx context.Context, id uuid.UUID, version int,
	fn func(q *eventdb.Queries, row eventdb.Seat) error) error {
	expected := toVersion(version)
	return postgres.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)

		row, err := q.GetSeat(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrSeatNotFound
		}
		if err != nil {
			return fmt.Errorf("get seat %s: %w", id, err)
		}
		// As in SectionService.change: the section id comes from the seat, and the foreign key
		// keeps the section in existence as long as the seat exists, so a missing section was
		// deleted after the read above, and the seat with it.
		if err := lockSection(ctx, q, row.SectionID); errors.Is(err, ErrSectionNotFound) {
			return ErrSeatNotFound
		} else if err != nil {
			return err
		}

		row, err = q.GetSeatForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrSeatNotFound // deleted between the first read and the lock
		}
		if err != nil {
			return fmt.Errorf("lock seat %s: %w", id, err)
		}
		if row.Version != expected {
			return ErrVersionMismatch
		}
		return fn(q, row)
	})
}

// lockSection is how every seat change checks the seat's section and the tree above it, in the
// transaction of q: lockLayout locks the venue, the hall and the layout, and the section is then
// locked too, all with shared locks (FOR SHARE), the parent before the child. It returns
// ErrSectionNotFound, ErrVenueArchived, ErrHallArchived, ErrLayoutArchived, ErrLayoutNotDraft or
// ErrSectionNotSeated, topmost first.
func lockSection(ctx context.Context, q *eventdb.Queries, sectionID uuid.UUID) error {
	section, err := q.GetSection(ctx, sectionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSectionNotFound
	}
	if err != nil {
		return fmt.Errorf("get section %s: %w", sectionID, err)
	}
	// As in SectionService.change: the layout id comes from the section, so a missing layout was
	// deleted after the read above, and the section with it.
	if err := lockLayout(ctx, q, section.LayoutID); errors.Is(err, ErrLayoutNotFound) {
		return ErrSectionNotFound
	} else if err != nil {
		return err
	}

	section, err = q.GetSectionForShare(ctx, sectionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSectionNotFound // deleted between the first read and the lock
	}
	if err != nil {
		return fmt.Errorf("lock section %s: %w", sectionID, err)
	}
	if SectionKind(section.Kind) != SectionSeated {
		return ErrSectionNotSeated
	}
	return nil
}

// seatConflict returns the seat error for a broken unique index of the seats table, or nil for
// any other error (or none). The indexes are the real check: a request's own seats were checked
// against each other, but only the database sees the seats already stored, and those another
// request is storing at the same moment.
func seatConflict(err error) error {
	switch {
	case postgres.IsUniqueViolation(err, "seats_section_id_position_key"):
		return ErrSeatPositionTaken
	case postgres.IsUniqueViolation(err, "seats_section_id_label_key"):
		return ErrSeatLabelTaken
	}
	return nil
}
